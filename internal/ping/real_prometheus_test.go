package ping

import (
	"bufio"
	"context"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
)

// TestRealPrometheusPing runs the Ping runtime and the history reads
// against a real, isolated Prometheus (loopback only; synthetic data
// backfilled with promtool). It runs only when MONITOR_V2_PROM_RELEASE
// names an unpacked Prometheus release directory.
//
// Fixture (T0 = the read time): infra-core-ping 10.0.0.1 every 2 s for
// 25 h, every 17th probe failed (rtt 0, as Blackbox emits), every 97th
// scrape failed (up 0, no probe); RTT cycles 1..7 ms. custom-ping with
// two generations (1.1.1.1 failing, then 9.9.9.9 healthy). player-ping
// with the address in instance. Samples sit 500 ms off the second so no
// sample falls on a bucket boundary (Prometheus 2.x ranges are closed on
// the left, 3.x open).
func TestRealPrometheusPing(t *testing.T) {
	rel := os.Getenv("MONITOR_V2_PROM_RELEASE")
	if rel == "" {
		t.Skip("MONITOR_V2_PROM_RELEASE not set")
	}
	t0 := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	om := filepath.Join(dir, "ping.om")
	f, err := os.Create(om)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	type core struct {
		at          time.Time
		up, ok      bool
		rttSeconds  float64
		scrapeIndex int
	}
	var coreTruth []core
	lines := map[string][]string{}
	emit := func(name, labels string, at time.Time, v float64) {
		lines[name] = append(lines[name], fmt.Sprintf("%s{%s} %g %.3f", name, labels, v, float64(at.UnixMilli())/1000))
	}
	coreL := `job="infra-core-ping",target_ip="10.0.0.1",instance="core-1"`
	i := 0
	for at := t0.Add(-25 * time.Hour).Add(500 * time.Millisecond); at.Before(t0); at = at.Add(2 * time.Second) {
		i++
		c := core{at: at, up: i%97 != 0, ok: i%17 != 0, scrapeIndex: i}
		if !c.up {
			emit("up", coreL, at, 0)
		} else {
			emit("up", coreL, at, 1)
			r := 0.0
			if c.ok {
				r = float64(i%7+1) / 1000
				emit("probe_success", coreL, at, 1)
			} else {
				emit("probe_success", coreL, at, 0)
			}
			c.rttSeconds = r
			emit("probe_icmp_duration_seconds", coreL+`,phase="rtt"`, at, r)
		}
		coreTruth = append(coreTruth, c)
	}
	cid := "6f1c2a3b-1111-4222-8333-444455556666"
	gen2 := t0.Add(-time.Hour)
	for at := t0.Add(-2 * time.Hour).Add(500 * time.Millisecond); at.Before(t0); at = at.Add(2 * time.Second) {
		ip, ok := "9.9.9.9", 1.0
		if at.Before(gen2) {
			ip, ok = "1.1.1.1", 0
		}
		l := fmt.Sprintf(`job="custom-ping",target_ip=%q,instance=%q,custom_id=%q`, ip, cid, cid)
		emit("up", l, at, 1)
		emit("probe_success", l, at, ok)
		emit("probe_icmp_duration_seconds", l+`,phase="rtt"`, at, ok*0.02)
	}
	for at := t0.Add(-10 * time.Minute).Add(500 * time.Millisecond); at.Before(t0); at = at.Add(5 * time.Second) {
		l := `job="player-ping",instance="10.9.1.11",team="1",seat="1"`
		emit("up", l, at, 1)
		emit("probe_success", l, at, 1)
		emit("probe_icmp_duration_seconds", l+`,phase="rtt"`, at, 0.012)
	}
	names := make([]string, 0, len(lines))
	for n := range lines {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "# TYPE %s gauge\n", n)
		for _, l := range lines[n] {
			fmt.Fprintln(w, l)
		}
	}
	fmt.Fprintln(w, "# EOF")
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if out, err := exec.Command(filepath.Join(rel, "promtool"), "tsdb", "create-blocks-from", "openmetrics", om, filepath.Join(dir, "data")).CombinedOutput(); err != nil {
		t.Fatalf("promtool: %v %s", err, out)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	cfg := filepath.Join(dir, "prometheus.yml")
	if err := os.WriteFile(cfg, []byte("global:\n  scrape_interval: 1m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(rel, "prometheus"), "--config.file="+cfg, "--storage.tsdb.path="+filepath.Join(dir, "data"),
		"--storage.tsdb.retention.time=100y", "--web.listen-address="+addr, "--log.level=warn")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	base := "http://" + addr
	for k := 0; k < 120; k++ {
		if resp, err := http.Get(base + "/-/ready"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	client, err := prom.NewClient(base, infra.ClientLimits())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Runtime view.
	rt := NewRuntime(Options{Reader: client, Now: func() time.Time { return t0 }})
	c, err := Validate("w1", WorkspaceFile{Targets: []TargetFile{{Job: "infra-core-ping", Address: "10.0.0.1", Name: "core-1"}}})
	if err != nil {
		t.Fatal(err)
	}
	rt.Apply([]Config{c})
	rt.Refresh(ctx, "w1")
	v, ok := rt.Get("w1")
	if !ok {
		t.Fatal("no view")
	}
	r, _ := v.Target("infra-core-ping|10.0.0.1")
	// Window 60 s: compute the expected loss from the truth.
	var probes, fails int
	for _, ct := range coreTruth {
		if ct.at.After(t0.Add(-time.Minute)) && ct.up {
			probes++
			if !ct.ok {
				fails++
			}
		}
	}
	if r.Loss == nil || math.Abs(*r.Loss-float64(fails)/float64(probes)) > 1e-9 || r.ValidSamples != probes {
		t.Fatalf("core view: loss %v valid %d, want %d/%d (%+v)", r.Loss, r.ValidSamples, fails, probes, r)
	}
	// Player: address in instance.
	pt := Target{Key: "player-ping|10.9.1.11", Job: "player-ping", Category: CategoryPlayer, Group: GroupPlayer, Address: "10.9.1.11", Scope: "ok"}
	series := []infra.Series{}
	for _, q := range infra.ICMPQueries("ping", "player-ping", "instance", []string{"10.9.1.11"}) {
		s, e := infra.Fetch(ctx, client, q, t0)
		if e != "" {
			t.Fatal(e)
		}
		series = append(series, s...)
	}
	pr := Compute(Input{Targets: []Target{pt}, Series: series, LossPct: 5, RTTMs: 50}, t0)[0]
	if pr.State != "up" || pr.RTTms == nil || math.Abs(*pr.RTTms-12) > 1e-6 {
		t.Fatalf("player: %+v", pr)
	}

	// 2. History: aggregate 24 h against the truth, bucket by bucket.
	h := NewHistorian(client, nil)
	req, _ := ParseHistory([]string{r.Key}, "24h", "", "", t0)
	interval := func(string) time.Duration { return 2 * time.Second }
	res, err := h.Read(ctx, "w1", v, req, interval)
	if err != nil {
		t.Fatal(err)
	}
	seg := res.Series[0].Segments[0]
	step := time.Duration(seg.StepSecond) * time.Second
	violations := 0
	for bi, b := range seg.Buckets {
		to := req.End.Add(-time.Duration(len(seg.Buckets)-1-bi) * step)
		from := to.Add(-step)
		var n, fl, sf, okN int
		var mn, mx, sum float64
		mn = math.Inf(1)
		for _, ct := range coreTruth {
			if !ct.at.After(from) || ct.at.After(to) {
				continue
			}
			if !ct.up {
				sf++
				continue
			}
			n++
			if !ct.ok {
				fl++
				continue
			}
			okN++
			ms := ct.rttSeconds * 1000
			sum += ms
			mn, mx = math.Min(mn, ms), math.Max(mx, ms)
		}
		bad := b.Probes != n || b.Failures != fl || b.ScrapeFailures != sf || b.RTTSamples != okN
		if okN > 0 {
			bad = bad || b.RTTMinMs == nil || math.Abs(*b.RTTMinMs-mn) > 1e-6 || math.Abs(*b.RTTMaxMs-mx) > 1e-6 || math.Abs(*b.RTTAvgMs-sum/float64(okN)) > 1e-6
		}
		if bad {
			violations++
			if violations < 4 {
				t.Errorf("bucket %d (%s..%s): got %+v min %v avg %v, want n=%d f=%d sf=%d ok=%d min=%v max=%v avg=%v",
					bi, b.From, b.To, b, num(b.RTTMinMs), num(b.RTTAvgMs), n, fl, sf, okN, mn, mx, sum/float64(okN))
			}
		}
	}
	// 3. Raw 1 h: percentiles from raw samples equal the truth.
	reqRaw, _ := ParseHistory([]string{r.Key}, "1h", "", "", t0)
	raw, err := h.Read(ctx, "w1", v, reqRaw, interval)
	if err != nil {
		t.Fatal(err)
	}
	var rtts []float64
	var rn, rf int
	for _, ct := range coreTruth {
		if ct.at.After(reqRaw.Start) && ct.up {
			rn++
			if ct.ok {
				rtts = append(rtts, ct.rttSeconds*1000)
			} else {
				rf++
			}
		}
	}
	sort.Float64s(rtts)
	rs := raw.Series[0].Segments[0].Stats
	if rs.Probes != rn || rs.Failures != rf || *rs.RTTP95Ms != percentile(rtts, 0.95) || rs.PercentileSource != "raw" {
		violations++
		t.Errorf("raw stats %+v, want n=%d f=%d p95=%v", rs, rn, rf, percentile(rtts, 0.95))
	}
	// 4. Custom generations: generation 2 never contains generation 1.
	w2 := winFake{{Generation: 1, IP: "1.1.1.1", start: t0.Add(-2 * time.Hour), end: gen2}, {Generation: 2, IP: "9.9.9.9", start: gen2}}
	h2 := NewHistorian(client, w2)
	ct := Result{Target: Target{Key: "custom:" + cid + ":2", Job: "custom-ping", CustomID: cid, Generation: 2, Address: "9.9.9.9", Scope: "ok"}}
	creq, _ := ParseHistory([]string{ct.Key}, "6h", "", "", t0)
	cres, err := h2.Read(ctx, "w1", viewOf(ct), creq, interval)
	if err != nil {
		t.Fatal(err)
	}
	g := cres.Series[0].Segments
	if len(g) != 2 || g[0].Stats.Failures != g[0].Stats.Probes || g[1].Stats.Failures != 0 || g[1].Stats.Probes != 1800 {
		violations++
		t.Errorf("generation split: %+v", g)
	}
	// 5. Latency of common reads (P95 <= 1 s).
	var lat []time.Duration
	for k := 0; k < 20; k++ {
		for _, p := range []string{"5m", "1h", "6h", "24h"} {
			q, _ := ParseHistory([]string{r.Key}, p, "", "", t0)
			s := time.Now()
			if _, err := h.Read(ctx, "w1", v, q, interval); err != nil {
				t.Fatal(err)
			}
			lat = append(lat, time.Since(s))
		}
	}
	sort.Slice(lat, func(a, b int) bool { return lat[a] < lat[b] })
	p95 := lat[int(math.Ceil(0.95*float64(len(lat))))-1]
	t.Logf("B3 history read p95 %v (n=%d)", p95, len(lat))
	if p95 > time.Second {
		violations++
		t.Errorf("history p95 %v > 1 s", p95)
	}
	fmt.Printf("B3 real Prometheus ping violations: %d\n", violations)
}
