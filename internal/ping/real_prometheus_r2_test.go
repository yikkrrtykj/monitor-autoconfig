package ping

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// TestRealPrometheusB3R2PlayerAddressReuse reads player history from a real,
// isolated Prometheus (MONITOR_V2_PROM_RELEASE) where the same player-ping
// address served three events: ws-a (event 1), ws-b (event 2) and ws-a
// again (event 3), with the next holder's first sample exactly on each
// binding end. Every returned sample outside the reader's seat binding
// windows, and every in-window sample lost, counts as a violation.
func TestRealPrometheusB3R2PlayerAddressReuse(t *testing.T) {
	rel := os.Getenv("MONITOR_V2_PROM_RELEASE")
	if rel == "" {
		t.Skip("MONITOR_V2_PROM_RELEASE not set")
	}
	ctx := context.Background()
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")
	base := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
	m := time.Minute
	e1End, e2End := base.Add(20*m), base.Add(40*m)
	seedSeatBinding(t, st, "ws-a", 1, "10.10.7.7", base, &e1End)
	seedSeatBinding(t, st, "ws-b", 3, "10.10.7.7", e1End, &e2End)
	seedSeatBinding(t, st, "ws-a", 2, "10.10.7.7", e2End, nil)
	l := map[string]string{"job": "player-ping", "instance": "10.10.7.7"}
	series := mergeSeries(
		probes(l, base, e1End.Add(-10*time.Second), 10*time.Second, always(1), nil, 3),
		probes(l, e1End, e2End.Add(-10*time.Second), 10*time.Second, always(1), nil, 90),
		probes(l, e2End, base.Add(59*m), 10*time.Second, always(1), nil, 4))
	client := startRealProm(t, rel, series)
	qnow := base.Add(60 * m)
	violations := 0
	for _, c := range []struct {
		ws      string
		windows [][2]time.Time
	}{
		{"ws-a", [][2]time.Time{{base, e1End}, {e2End, qnow}}},
		{"ws-b", [][2]time.Time{{e1End, e2End}}},
	} {
		h := &Historian{Reader: client, Attributor: infra.StoreAttributor{Store: st}, Store: st, Retention: MaxHistorySpan,
			Timeout: 10 * time.Second, Now: func() time.Time { return qnow }}
		h.Init()
		tgt := Result{Target: Target{Key: "player-ping|10.10.7.7", Job: "player-ping", Category: CategoryPlayer, Address: "10.10.7.7", Origin: OriginPlayer, Scope: "ok"}}
		res, err := h.Read(ctx, c.ws, viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: base, End: qnow},
			func(string) time.Duration { return 10 * time.Second })
		if err != nil {
			t.Fatal(err)
		}
		got := 0
		for _, sg := range res.Series[0].Segments {
			from, _ := timefmt.Parse(sg.From)
			to, _ := timefmt.Parse(sg.To)
			inside := false
			for _, w := range c.windows {
				inside = inside || !from.Before(w[0]) && !to.After(w[1])
			}
			if !inside {
				violations++
				t.Errorf("%s: segment %s..%s outside its bindings", c.ws, sg.From, sg.To)
			}
			for _, p := range sg.Points {
				if p.RTTms != nil && (c.ws == "ws-b") != (*p.RTTms == 90) {
					violations++
					t.Errorf("%s: sample %s rtt %v of another holder", c.ws, p.At, *p.RTTms)
				}
			}
			got += sg.Stats.Probes
		}
		// 120 samples per 20 min binding at 10 s; ws-a holds two bindings
		// (event 3 ends at 59 min: 115 samples + the open end).
		want := 120
		if c.ws == "ws-a" {
			want = 120 + 115
		}
		if got != want {
			violations++
			t.Errorf("%s: %d probes read, want %d", c.ws, got, want)
		}
	}
	t.Logf("B3-R2 real Prometheus player reuse violations: %d", violations)
}
