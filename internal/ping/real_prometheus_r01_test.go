package ping

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// startRealProm backfills series into an isolated loopback Prometheus of
// release rel and returns a client of it.
func startRealProm(t *testing.T, rel string, series []infra.Series) *prom.Client {
	t.Helper()
	dir := t.TempDir()
	om := filepath.Join(dir, "r01.om")
	f, err := os.Create(om)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	byName := map[string][]string{}
	for _, s := range series {
		name := s.Labels["__name__"]
		keys := make([]string, 0, len(s.Labels))
		for k := range s.Labels {
			if k != "__name__" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%q", k, s.Labels[k]))
		}
		for _, p := range s.Samples {
			byName[name] = append(byName[name], fmt.Sprintf("%s{%s} %g %.3f", name, strings.Join(parts, ","), p.V, float64(p.At.UnixMilli())/1000))
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "# TYPE %s gauge\n", n)
		for _, l := range byName[n] {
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
	ready := false
	for k := 0; k < 120 && !ready; k++ {
		if resp, err := http.Get(base + "/-/ready"); err == nil {
			resp.Body.Close()
			ready = resp.StatusCode == 200
		}
		if !ready {
			time.Sleep(250 * time.Millisecond)
		}
	}
	if !ready {
		t.Fatal("prometheus not ready")
	}
	client, err := prom.NewClient(base, infra.ClientLimits())
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func mergeSeries(parts ...[]infra.Series) []infra.Series {
	out := make([]infra.Series, len(parts[0]))
	for i := range parts[0] {
		out[i] = infra.Series{Labels: parts[0][i].Labels}
		for _, p := range parts {
			out[i].Samples = append(out[i].Samples, p[i].Samples...)
		}
	}
	return out
}

// TestRealPrometheusB3R01 runs the B3-R01 attribution scenarios against a
// real, isolated Prometheus (MONITOR_V2_PROM_RELEASE): the same address
// held by another Workspace before the current owner, an unverified
// device, addresses held by another Workspace (AP, ISP, extra claim),
// custom IPv4 A->B->A with another Workspace holding A in between, DNS
// A->B->A with late samples of an old generation, and a retired device
// whose address another Workspace took over. Every sample outside the
// target's trusted windows counts as a violation.
func TestRealPrometheusB3R01(t *testing.T) {
	rel := os.Getenv("MONITOR_V2_PROM_RELEASE")
	if rel == "" {
		t.Skip("MONITOR_V2_PROM_RELEASE not set")
	}
	ctx := context.Background()
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")
	violations := 0
	violate := func(format string, args ...any) {
		violations++
		t.Errorf(format, args...)
	}

	// Part 1 (runtime): now = rbase + 40 min.
	rbase := time.Date(2026, 11, 2, 11, 0, 0, 0, time.UTC)
	now := rbase.Add(40 * time.Minute)
	endOld, startNew := now.Add(-45*time.Second), now.Add(-30*time.Second)
	seedDeviceB0(t, st, "ws-b", "dev-core-b", "router", "core", "verified", "active", "192.0.2.10", rbase, &endOld)
	seedDeviceB0(t, st, "ws-a", "dev-core-a", "router", "core", "verified", "active", "192.0.2.10", startNew, nil)
	seedDeviceB0(t, st, "ws-a", "dev-prov-a", "switch", "stage", "provisional", "active", "192.0.2.11", rbase, nil)
	seedDeviceB0(t, st, "ws-b", "dev-other-holder", "server", "server", "verified", "active", "192.0.2.20", rbase, nil)
	var all []infra.Series
	all = append(all, mergeSeries(
		probes(map[string]string{"job": "infra-core-ping", "target_ip": "192.0.2.10", "instance": "192.0.2.10"},
			now.Add(-56*time.Second), now.Add(-46*time.Second), 2*time.Second, func(time.Time) float64 { return 0 }, nil, 0),
		probes(map[string]string{"job": "infra-core-ping", "target_ip": "192.0.2.10", "instance": "192.0.2.10"},
			now.Add(-26*time.Second), now, 2*time.Second, always(1), nil, 5))...)
	all = append(all, probes(map[string]string{"job": "infra-dist-ping", "target_ip": "192.0.2.11", "instance": "192.0.2.11"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)...)
	all = append(all, probes(map[string]string{"job": "infra-ap-ping", "target_ip": "192.0.2.20", "instance": "192.0.2.20"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)...)
	all = append(all, probes(map[string]string{"job": "infra-isp-ping", "target_ip": "192.0.2.20", "instance": "192.0.2.20"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)...)
	all = append(all, probes(map[string]string{"job": "infra-srv-ping", "target_ip": "192.0.2.30", "instance": "192.0.2.30"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)...)

	// Part 2 (history): hbase .. hbase + 40 min.
	hbase := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	clk := hbase
	cs := &CustomStore{Store: st, Now: func() time.Time { return clk }}
	pol := func(netip.Addr) (string, string) { return PolicyOK, "" }
	ct, err := cs.Create(ctx, &allowGuard{}, "ws-a", CustomChange{Name: ptr("match-srv"), Group: ptr("Server"), Kind: ptr(KindIPv4), Address: ptr("198.51.100.10"), Enabled: ptr(true)}, pol)
	if err != nil {
		t.Fatal(err)
	}
	clk = hbase.Add(10 * time.Minute)
	if ct, err = cs.Update(ctx, &allowGuard{}, "ws-a", ct.ID, ct.Revision, CustomChange{Kind: ptr(KindIPv4), Address: ptr("198.51.100.20")}, pol); err != nil {
		t.Fatal(err)
	}
	gStart, gEnd := hbase.Add(12*time.Minute), hbase.Add(18*time.Minute)
	seedDeviceB0(t, st, "ws-b", "other-b", "server", "server", "verified", "active", "198.51.100.10", gStart, &gEnd)
	clk = hbase.Add(20 * time.Minute)
	if ct, err = cs.Update(ctx, &allowGuard{}, "ws-a", ct.ID, ct.Revision, CustomChange{Kind: ptr(KindIPv4), Address: ptr("198.51.100.10")}, pol); err != nil {
		t.Fatal(err)
	}
	clk = hbase.Add(30 * time.Minute)
	if err := cs.Delete(ctx, &allowGuard{}, "ws-a", ct.ID, ct.Revision); err != nil {
		t.Fatal(err)
	}
	clk = hbase
	dnsCT, err := cs.Create(ctx, &allowGuard{}, "ws-a", CustomChange{Name: ptr("dns-aba"), Group: ptr("Remote"), Kind: ptr(KindDNS), Address: ptr("aba.example.test"), Enabled: ptr(true)}, pol)
	if err != nil {
		t.Fatal(err)
	}
	for i, ip := range []string{"8.8.4.4", "8.8.8.8", "8.8.4.4"} {
		clk = hbase.Add(time.Duration(i*10) * time.Minute)
		tks, err := cs.Due(ctx, "ws-a", clk, 10)
		if err != nil || len(tks) != 1 {
			t.Fatalf("due %d: %+v %v", i, tks, err)
		}
		if _, oc, err := cs.Commit(ctx, tks[0], Answer{IPs: []netip.Addr{netip.MustParseAddr(ip)}, TTL: 600, StartedAt: clk}, AddressPolicy{}); err != nil || oc != CommitApplied {
			t.Fatalf("commit %d: %s %v", i, oc, err)
		}
	}
	cl := func(ip, id string) map[string]string {
		return map[string]string{"job": "custom-ping", "target_ip": ip, "instance": id, "custom_id": id}
	}
	m := time.Minute
	all = append(all, mergeSeries(
		probes(cl("198.51.100.10", ct.ID), hbase.Add(m), hbase.Add(9*m), m, always(1), nil, 2),
		probes(cl("198.51.100.10", ct.ID), hbase.Add(13*m), hbase.Add(17*m), m, always(1), nil, 99),
		probes(cl("198.51.100.10", ct.ID), hbase.Add(21*m), hbase.Add(29*m), m, always(1), nil, 8),
		probes(cl("198.51.100.10", ct.ID), hbase.Add(32*m), hbase.Add(35*m), m, always(1), nil, 77))...)
	all = append(all, probes(cl("198.51.100.20", ct.ID), hbase.Add(11*m), hbase.Add(19*m), m, always(1), nil, 5)...)
	all = append(all, mergeSeries(
		probes(cl("8.8.4.4", dnsCT.ID), hbase.Add(m), hbase.Add(9*m), m, always(1), nil, 3),
		probes(cl("8.8.4.4", dnsCT.ID), hbase.Add(12*m), hbase.Add(15*m), m, always(1), nil, 66),
		probes(cl("8.8.4.4", dnsCT.ID), hbase.Add(21*m), hbase.Add(29*m), m, always(1), nil, 9))...)
	all = append(all, probes(cl("8.8.8.8", dnsCT.ID), hbase.Add(11*m), hbase.Add(19*m), m, always(1), nil, 6)...)
	dEnd, bStart := hbase.Add(15*m), hbase.Add(18*m)
	seedDeviceB0(t, st, "ws-a", "dev-ret", "router", "core", "verified", "retired", "198.51.100.50", hbase, &dEnd)
	seedDeviceB0(t, st, "ws-b", "dev-b-takeover", "router", "core", "verified", "active", "198.51.100.50", bStart, nil)
	dl := map[string]string{"job": "infra-core-ping", "target_ip": "198.51.100.50", "instance": "198.51.100.50"}
	all = append(all, mergeSeries(
		probes(dl, hbase.Add(m), hbase.Add(14*m), m, always(1), nil, 3),
		probes(dl, hbase.Add(20*m), hbase.Add(30*m), m, always(1), nil, 55))...)

	client := startRealProm(t, rel, all)

	// Runtime.
	cfgA, err := Validate("ws-a", WorkspaceFile{Targets: []TargetFile{
		{Job: "infra-core-ping", Address: "192.0.2.10", Name: "core"},
		{Job: "infra-dist-ping", Address: "192.0.2.11", Name: "stage-sw"},
		{Job: "infra-ap-ping", Address: "192.0.2.20", Name: "ap-held"},
		{Job: "infra-isp-ping", Address: "192.0.2.20", Name: "isp-held"},
		{Job: "infra-srv-ping", Address: "192.0.2.30", Name: "srv-claim"},
	}, Custom: CustomFile{Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	rclk := now
	rt := NewRuntime(Options{Reader: client, Custom: &CustomStore{Store: st, Now: func() time.Time { return rclk }},
		Attributor: infra.StoreAttributor{Store: st}, ActiveWorkspace: activeWSCheck(st),
		ExtraClaims: func() map[string]map[string]bool { return map[string]map[string]bool{"192.0.2.30": {"ws-b": true}} },
		Now:         func() time.Time { return rclk }})
	rt.Apply([]Config{cfgA})
	rt.Refresh(ctx, "ws-a")
	v, ok := rt.Get("ws-a")
	if !ok {
		t.Fatal("no ws-a view")
	}
	by := map[string]Result{}
	for _, r := range v.Targets {
		by[r.Key] = r
	}
	core := by["infra-core-ping|192.0.2.10"]
	if core.Scope != "ok" || core.DeviceID != "dev-core-a" || core.State != "up" {
		violate("core attribution: %+v", core)
	}
	for _, pt := range core.Trend {
		if at, err := timefmt.Parse(pt.At); err != nil || at.Before(startNew) {
			violate("pre-ownership sample in the core trend: %s", pt.At)
		}
	}
	if r := by["infra-dist-ping|192.0.2.11"]; r.Scope == "ok" || r.State != "unknown" {
		violate("unverified device attributed: %+v", r)
	}
	for _, k := range []string{"infra-ap-ping|192.0.2.20", "infra-isp-ping|192.0.2.20", "infra-srv-ping|192.0.2.30"} {
		if r := by[k]; r.Scope != "held_by_other_workspace" || r.State != "unknown" || len(r.Trend) != 0 {
			violate("%s held by another Workspace not isolated: %+v", k, r)
		}
	}

	// History.
	qnow := hbase.Add(40 * m)
	h := &Historian{Reader: client, Windows: cs, Custom: cs, Attributor: infra.StoreAttributor{Store: st}, Store: st,
		Retention: MaxHistorySpan, Timeout: 10 * time.Second, Now: func() time.Time { return qnow }}
	h.Init()
	iv := func(string) time.Duration { return m }
	read := func(key string, want ...float64) {
		t.Helper()
		res, err := h.Read(ctx, "ws-a", nil, HistoryRequest{Keys: []string{key}, Start: hbase, End: hbase.Add(38 * m)}, iv)
		if err != nil {
			violate("%s: %v", key, err)
			return
		}
		segs := res.Series[0].Segments
		if len(segs) != len(want) {
			violate("%s: %d segments, want %d: %+v", key, len(segs), len(want), segs)
			return
		}
		for i, s := range segs {
			if s.Stats.RTTAvgMs == nil || *s.Stats.RTTAvgMs != want[i] || (s.Stats.RTTMaxMs != nil && *s.Stats.RTTMaxMs != want[i]) {
				violate("%s segment %d: avg %v max %v, want %v (foreign samples?)", key, i, s.Stats.RTTAvgMs, s.Stats.RTTMaxMs, want[i])
			}
			for _, p := range s.Points {
				if p.RTTms != nil && *p.RTTms != want[i] {
					violate("%s segment %d point %s rtt %v", key, i, p.At, *p.RTTms)
				}
			}
		}
	}
	read("custom:"+ct.ID, 2, 5, 8)
	read("custom:"+dnsCT.ID, 3, 6, 9)
	read("custom:"+ct.ID+":r2", 5)
	read("device:dev-ret:infra-core-ping", 3)
	if _, err := h.Read(ctx, "ws-a", nil, HistoryRequest{Keys: []string{"custom:" + ct.ID}, Start: hbase.Add(31 * m), End: hbase.Add(38 * m)}, iv); err == nil {
		violate("history after the target was deleted was served")
	}
	fmt.Printf("B3-R01 real Prometheus isolation violations: %d\n", violations)
}
