package players

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// promTape is an in-memory Prometheus holding player-ping samples of one
// address; a query at t sees only samples at or before t.
type promTape struct {
	mu  sync.Mutex
	ip  string
	pts []struct {
		at  time.Time
		rtt float64
	}
}

func (p *promTape) add(from, to time.Time, step time.Duration, rttMs float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for at := from; !at.After(to); at = at.Add(step) {
		p.pts = append(p.pts, struct {
			at  time.Time
			rtt float64
		}{at, rttMs})
	}
}

func (p *promTape) QueryRawSamples(_ context.Context, q string, at time.Time) ([]prom.RawSeries, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !strings.Contains(q, "player-ping") || !(strings.Contains(q, p.ip) || strings.Contains(q, strings.ReplaceAll(p.ip, ".", `\\.`)) || strings.Contains(q, strings.ReplaceAll(p.ip, ".", `\.`))) {
		return nil, nil
	}
	l := func(name string) map[string]string {
		m := map[string]string{"__name__": name, "job": "player-ping", "instance": p.ip}
		if name == "probe_icmp_duration_seconds" {
			m["phase"] = "rtt"
		}
		return m
	}
	var up, ok, rtt []prom.Sample
	for _, s := range p.pts {
		if s.at.After(at) {
			continue
		}
		ts := float64(s.at.UnixMilli()) / 1000
		up, ok, rtt = append(up, prom.Sample{T: ts, V: 1}), append(ok, prom.Sample{T: ts, V: 1}), append(rtt, prom.Sample{T: ts, V: s.rtt / 1000})
	}
	return []prom.RawSeries{{Labels: l("up"), Samples: up}, {Labels: l("probe_success"), Samples: ok}, {Labels: l("probe_icmp_duration_seconds"), Samples: rtt}}, nil
}

// QueryRange is not used: the history reads here are short (raw mode).
func (p *promTape) QueryRange(context.Context, string, time.Time, time.Time, time.Duration) ([]prom.RawSeries, error) {
	return nil, errors.New("range queries not expected")
}

func openPlayerWindows(t *testing.T, st *storage.Store, ws string) []string {
	t.Helper()
	var out []string
	if err := st.Read(context.Background(), func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT address FROM ping_target_windows WHERE workspace_id=? AND target_key LIKE 'player-ping|%' AND valid_to IS NULL ORDER BY address`, ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func histMax(t *testing.T, res ping.HistoryResult) (maxRTT float64, first time.Time) {
	t.Helper()
	for _, s := range res.Series[0].Segments {
		if s.Stats.RTTMaxMs != nil && *s.Stats.RTTMaxMs > maxRTT {
			maxRTT = *s.Stats.RTTMaxMs
		}
		if f, err := timefmt.Parse(s.From); err == nil && (first.IsZero() || f.Before(first)) {
			first = f
		}
	}
	return maxRTT, first
}

// B3-R3: the real players and Ping runtimes open and close the player
// probe authorization windows; the address reused by another Workspace is
// unknown until its own samples exist, and both Workspaces' history
// follows their own windows.
func TestB3R3PlayerAddressReuseEndToEnd(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")
	ctx := context.Background()
	const ip = "10.10.1.11"
	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	now := base
	clock := func() time.Time { return now }
	tape := &promTape{ip: ip}
	pl := &Runtime{Store: st, Now: clock}
	prt := ping.NewRuntime(ping.Options{Reader: tape, Players: pl, Store: st, Now: clock})
	pl.Ping = prt
	raw := `{"enabled":true,"layout":"match-5v5","static":["1-1=` + ip + `"],"wired_cidrs":["10.10.0.0/16"]}`
	pa, ca := parsePlayers(t, "ws-a", raw)
	pb, cb := parsePlayers(t, "ws-b", raw)
	key := infra.PlayerPingJob + "|" + ip

	// Event 1: ws-a probes the address.
	pl.Apply(map[string]Config{"ws-a": ca})
	prt.Apply([]ping.Config{pa, pb})
	// C-R02: Apply offers nothing; the first refresh validates the static
	// target and writes its window before offering it.
	if got := openPlayerWindows(t, st, "ws-a"); len(got) != 0 || len(pl.PingTargets("ws-a")) != 0 {
		t.Fatalf("Apply offered an unvalidated static target: %v", got)
	}
	pl.Refresh(ctx)
	if got := openPlayerWindows(t, st, "ws-a"); len(got) != 1 || got[0] != ip {
		t.Fatalf("ws-a probe window not opened by the runtime: %v", got)
	}
	tape.add(base.Add(2*time.Second), base.Add(30*time.Minute-2*time.Second), 2*time.Second, 3)
	now = base.Add(30 * time.Minute)
	pl.Refresh(ctx)
	prt.Refresh(ctx, "ws-a")
	va, _ := prt.Get("ws-a")
	if r, _ := va.Target(key); r.State != "up" {
		t.Fatalf("ws-a live result: %+v", r)
	}

	// ws-a releases the address, ws-b takes it: no new sample yet.
	pl.Apply(map[string]Config{"ws-b": cb})
	if got := openPlayerWindows(t, st, "ws-a"); len(got) != 0 {
		t.Fatalf("ws-a probe window still open after the revocation: %v", got)
	}
	now = base.Add(30*time.Minute + 1*time.Second)
	pl.Refresh(ctx)
	prt.Refresh(ctx, "ws-a")
	prt.Refresh(ctx, "ws-b")
	vb, ok := prt.Get("ws-b")
	if !ok {
		t.Fatal("no ws-b view")
	}
	if r, _ := vb.Target(key); r.State == "up" || r.RTTms != nil || len(r.Trend) > 0 && r.Trend[len(r.Trend)-1].Valid {
		t.Fatalf("ws-b reads ws-a's samples before its own: %+v", r)
	}

	// ws-b's own samples arrive.
	tape.add(base.Add(30*time.Minute+2*time.Second), base.Add(40*time.Minute), 2*time.Second, 90)
	now = base.Add(40 * time.Minute)
	pl.Refresh(ctx)
	prt.Refresh(ctx, "ws-b")
	vb, _ = prt.Get("ws-b")
	// 90 ms is over the RTT threshold: degraded, with ws-b's own RTT.
	if r, _ := vb.Target(key); r.State != "degraded" || r.RTTms == nil || *r.RTTms != 90 {
		t.Fatalf("ws-b live result after its own samples: %+v", r)
	}

	h := &ping.Historian{Reader: tape, Store: st, Claims: prt.TargetClaims, Retention: ping.MaxHistorySpan, Timeout: 5 * time.Second, Now: clock}
	h.Init()
	iv := func(string) time.Duration { return 2 * time.Second }
	req := ping.HistoryRequest{Keys: []string{key}, Start: base, End: now}
	va, _ = prt.Get("ws-a")
	ra, err := h.Read(ctx, "ws-a", va, req, iv)
	if err != nil {
		t.Fatalf("ws-a history: %v", err)
	}
	if m, _ := histMax(t, ra); m != 3 {
		t.Fatalf("ws-a history max rtt %v, want only its own 3 ms", m)
	}
	rb, err := h.Read(ctx, "ws-b", vb, req, iv)
	if err != nil {
		t.Fatalf("ws-b history: %v", err)
	}
	if m, first := histMax(t, rb); m != 90 || first.Before(base.Add(30*time.Minute)) {
		t.Fatalf("ws-b history max rtt %v from %s, want only its own window", m, first)
	}
}

// B3-R3: the probe authorization window follows the offered target set,
// independent of the physical seat pin: disable, removal and address
// change close it.
func TestB3R3PlayerWindowLifecycle(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	pl := &Runtime{Store: st, Ping: noPing{}, Now: func() time.Time { return now }}
	_, c1 := parsePlayers(t, "ws-a", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11"],"wired_cidrs":["10.10.0.0/16"]}`)
	_, c2 := parsePlayers(t, "ws-a", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.12"],"wired_cidrs":["10.10.0.0/16"]}`)
	pl.Apply(map[string]Config{"ws-a": c1})
	pl.Refresh(context.Background())
	if got := openPlayerWindows(t, st, "ws-a"); len(got) != 1 || got[0] != "10.10.1.11" {
		t.Fatalf("open windows %v", got)
	}
	now = now.Add(time.Minute)
	pl.Apply(map[string]Config{"ws-a": c2})
	pl.Refresh(context.Background())
	if got := openPlayerWindows(t, st, "ws-a"); len(got) != 1 || got[0] != "10.10.1.12" {
		t.Fatalf("address change: open windows %v", got)
	}
	now = now.Add(time.Minute)
	c2.Enabled = false
	pl.Apply(map[string]Config{"ws-a": c2})
	if got := openPlayerWindows(t, st, "ws-a"); len(got) != 0 {
		t.Fatalf("disabled: open windows %v", got)
	}
}
