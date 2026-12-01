package prom

import (
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// TestRealPrometheus runs the query base against a real, isolated
// Prometheus (loopback only) loaded with fixtures/v2/b0-prometheus and the
// recording rules backfilled by tools/v2/prometheus_isolated.sh. It needs
// MONITOR_V2_PROMETHEUS_URL; CI asserts that it PASSes, not skips.
func TestRealPrometheus(t *testing.T) {
	base := os.Getenv("MONITOR_V2_PROMETHEUS_URL")
	if base == "" {
		t.Skip("isolated Prometheus not provided")
	}
	limits := DefaultLimits()
	limits.Timeout = 5 * time.Second
	e := newTestEnv(t, limits)
	client, err := NewClient(base, limits)
	if err != nil {
		t.Fatal(err)
	}
	e.svc.client = client
	reuse := T0.Add(2 * time.Hour)
	e.device(t, "ws-old", "old", "192.0.2.80", T0, ptr(reuse))
	e.port(t, "ws-old", "old", "old-p5", 5, T0, nil)
	e.device(t, "ws-new", "new", "192.0.2.80", reuse, nil)
	e.port(t, "ws-new", "new", "new-p5", 5, reuse, nil)
	e.device(t, "ws-x", "dup", "192.0.2.90", T0, nil)
	e.port(t, "ws-x", "dup", "dup-p1", 1, T0, nil)
	newViewer := e.user(t, "viewer-new", auth.RoleViewer, "ws-new")
	oldViewer := e.user(t, "viewer-old", auth.RoleViewer, "ws-old")
	xViewer := e.user(t, "viewer-x", auth.RoleViewer, "ws-x")
	full := func(tpl, port, device string) Request {
		return Request{Template: tpl, PortID: port, DeviceID: device, Start: T0, End: T0.Add(4 * time.Hour), Step: time.Minute}
	}
	at := func(p Point) time.Time { v, _ := timefmt.Parse(p.T); return v }

	// Later event: only its own window; rate points whose window crosses
	// the reuse instant are dropped; a gap stays a gap (no zeros); a
	// counter reset does not produce negative or inflated rates; flat
	// counters are real zeros.
	r, err := e.svc.Query(ctx, newViewer, "ws-new", full("interface_traffic", "new-p5", ""))
	if err != nil || r.Status != "ok" || len(r.Segments) != 1 {
		t.Fatalf("new event: %+v %v", r, err)
	}
	in, out := r.Series[0], r.Series[1]
	if in.BoundaryDropped == 0 {
		t.Fatal("no rate point crossed the binding start: the boundary rule was not exercised")
	}
	// The scrape gap is 11:00-11:20; a 5-minute rate stays defined while its
	// window still holds two samples (until about 11:03), so 11:05..11:20
	// must have no points at all: missing data stays missing, never zero.
	gapStart, gapEnd := T0.Add(3*time.Hour+4*time.Minute+59*time.Second), T0.Add(3*time.Hour+20*time.Minute+time.Second)
	close := 0
	for _, p := range in.Points {
		ts := at(p)
		if ts.Before(reuse.Add(5 * time.Minute)) {
			t.Fatalf("point %s inside the boundary window", p.T)
		}
		if ts.After(gapStart) && ts.Before(gapEnd) {
			t.Fatalf("point %s inside the 20-minute gap: missing data must stay missing", p.T)
		}
		// Never negative (counter reset) and never inflated; Prometheus
		// extrapolates partial windows at gap edges, so a few points are
		// lower.
		if p.V < 0 || p.V > 24000*1.1 {
			t.Fatalf("in rate %v at %s outside 0..26400 bit/s", p.V, p.T)
		}
		if math.Abs(p.V-24000) <= 2400 {
			close++
		}
	}
	if len(in.Points) < 60 || close*10 < len(in.Points)*8 {
		t.Fatalf("only %d of %d in points near 24000 bit/s", close, len(in.Points))
	}
	if len(out.Points) == 0 || out.Quality != "ok" {
		t.Fatalf("out series: %+v", out)
	}
	for _, p := range out.Points {
		if p.V != 0 {
			t.Fatalf("flat counter must be a real zero, got %v at %s", p.V, p.T)
		}
	}
	// Earlier event: its own window only, its own rate.
	r, err = e.svc.Query(ctx, oldViewer, "ws-old", full("interface_traffic", "old-p5", ""))
	if err != nil || r.Status != "ok" {
		t.Fatalf("old event: %+v %v", r, err)
	}
	for _, p := range r.Series[0].Points {
		if !at(p).Before(reuse) || math.Abs(p.V-8000) > 800 {
			t.Fatalf("old event point %+v", p)
		}
	}
	// Scrape state: real zeros during the outage; the blackbox job for the
	// same instance is never read (else the result would be ambiguous).
	r, err = e.svc.Query(ctx, oldViewer, "ws-old", full("device_scrape_up", "", "old"))
	zeros := 0
	for _, p := range r.Series[0].Points {
		if p.V == 0 {
			zeros++
		}
	}
	if err != nil || r.Status != "ok" || zeros < 25 {
		t.Fatalf("old event scrape state: %d zeros, %+v %v", zeros, r, err)
	}
	r, err = e.svc.Query(ctx, newViewer, "ws-new", full("device_scrape_up", "", "new"))
	if err != nil || r.Series[0].Quality != "stale" {
		t.Fatalf("a series that stopped must be stale: %+v %v", r, err)
	}
	// Two SNMP jobs scrape the same interface: refused, not merged.
	r, err = e.svc.Query(ctx, xViewer, "ws-x", full("interface_traffic", "dup-p1", ""))
	if err != nil || r.Status != "error" || !strings.Contains(strings.Join(r.Errors, " "), "ambiguous") {
		t.Fatalf("ambiguous selector: %+v %v", r, err)
	}
	// Recording rules: same values as the raw template at the same instants.
	raw, err := e.svc.Query(ctx, newViewer, "ws-new", full("interface_traffic", "new-p5", ""))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := e.svc.Query(ctx, newViewer, "ws-new", full("interface_traffic_recorded", "new-p5", ""))
	if err != nil || rec.Status != "ok" || len(rec.Series[0].Points) == 0 {
		t.Fatalf("recorded template: %+v %v", rec, err)
	}
	rawAt := map[string]float64{}
	for _, p := range raw.Series[0].Points {
		rawAt[p.T] = p.V
	}
	compared, agree := 0, 0
	for _, p := range rec.Series[0].Points {
		if v, ok := rawAt[p.T]; ok {
			compared++
			// Rule evaluation is aligned to its own schedule, so values at a
			// counter reset or gap edge may differ; elsewhere they agree.
			if math.Abs(v-p.V) <= 0.05*math.Max(v, 1) {
				agree++
			}
		}
	}
	if agree*10 < compared*9 {
		t.Fatalf("recorded and raw agree on %d of %d points", agree, compared)
	}
	if compared < 30 {
		t.Fatalf("only %d recorded points comparable", compared)
	}
}
