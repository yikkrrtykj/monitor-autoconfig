package prom

import (
	"fmt"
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
// recording rules backfilled by tools/v2/prometheus_isolated.sh (rules
// evaluated until 11:30 only). It needs MONITOR_V2_PROMETHEUS_URL; CI
// asserts that it PASSes, not skips.
//
// Isolation is asserted with zero tolerance: no returned point may have a
// source window reaching before its binding start, and wherever the source
// window is entirely the current holder's, the value is the exact value of
// that holder's data.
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
	// The client sends the service's lookback on every request, as New
	// wires it (B0-R09): Prometheus' own --query.lookback-delta is never
	// relied on.
	client.lookback = e.svc.opts.LookbackDelta
	e.svc.client = client
	reuse := T0.Add(2 * time.Hour)
	portMove := reuse.Add(30 * time.Minute)
	e.device(t, "ws-old", "old", "192.0.2.80", T0, ptr(reuse))
	e.port(t, "ws-old", "old", "old-p5", 5, T0, nil)
	e.device(t, "ws-new", "new", "192.0.2.80", reuse, nil)
	e.port(t, "ws-new", "new", "new-p5", 5, reuse, nil)
	e.device(t, "ws-x", "dup", "192.0.2.90", T0, nil)
	e.port(t, "ws-x", "dup", "dup-p1", 1, T0, nil)
	e.device(t, "ws-old", "g-old", "192.0.2.88", T0, ptr(reuse))
	e.device(t, "ws-new", "g-new", "192.0.2.88", reuse, nil)
	newViewer := e.user(t, "viewer-new", auth.RoleViewer, "ws-new")
	oldViewer := e.user(t, "viewer-old", auth.RoleViewer, "ws-old")
	xViewer := e.user(t, "viewer-x", auth.RoleViewer, "ws-x")
	at := func(p Point) time.Time { v, _ := timefmt.Parse(p.T); return v }
	query := func(p auth.Principal, ws, tpl, device, port string, start, end time.Time) *Result {
		t.Helper()
		r, err := e.svc.Query(ctx, p, ws, Request{Template: tpl, DeviceID: device, PortID: port, Start: start, End: end, Step: time.Minute})
		if err != nil {
			t.Fatalf("%s %s%s %s..%s: %v", tpl, device, port, timefmt.Format(start), timefmt.Format(end), err)
		}
		return r
	}
	violations := 0
	check := func(label string, pts []Point, notBefore, before time.Time, want float64) {
		t.Helper()
		for _, p := range pts {
			if at(p).Before(notBefore) || !at(p).Before(before) {
				violations++
				t.Errorf("%s: point %s outside the attributable range [%s, %s)", label, p.T, timefmt.Format(notBefore), timefmt.Format(before))
			}
			if !math.IsNaN(want) && math.Abs(p.V-want) > 1e-6 {
				violations++
				t.Errorf("%s: value %v at %s, want exactly %v (only this holder's samples)", label, p.V, p.T, want)
			}
		}
	}

	// R-01: queries starting at, across and after the binding start. The
	// earlier holder's samples end at 09:59 and the counter restarts at
	// 10:00; a 5-minute rate is attributable from 10:05 on.
	gapStart := T0.Add(3 * time.Hour) // the later holder's scrape gap starts at 11:00
	for _, offset := range []time.Duration{-30 * time.Minute, 0, time.Minute, 2 * time.Minute, 4 * time.Minute, 6 * time.Minute} {
		start := reuse.Add(offset)
		r := query(newViewer, "ws-new", "interface_traffic", "", "new-p5", start, gapStart)
		label := fmt.Sprintf("raw rate from %s", timefmt.Format(start))
		safe := reuse.Add(5 * time.Minute)
		if start.After(safe) {
			safe = start
		}
		if len(r.Series[0].Points) == 0 || at(r.Series[0].Points[0]) != safe {
			t.Fatalf("%s: first point %v, want %s", label, r.Series[0].Points, timefmt.Format(safe))
		}
		check(label+" in", r.Series[0].Points, reuse.Add(5*time.Minute), gapStart.Add(time.Second), 24000)
		check(label+" out", r.Series[1].Points, reuse.Add(5*time.Minute), gapStart.Add(time.Second), 0)
	}
	// The earlier holder: its own exact rate, nothing at or after 10:00.
	r := query(oldViewer, "ws-old", "interface_traffic", "", "old-p5", T0, T0.Add(4*time.Hour))
	check("earlier holder", r.Series[0].Points, T0.Add(5*time.Minute), reuse, 8000)
	// Gauge lookback: before the later holder's first sample (10:03), an
	// instant selector would return the earlier holder's 0.
	r = query(newViewer, "ws-new", "device_scrape_up", "g-new", "", reuse, reuse.Add(30*time.Minute))
	check("gauge later holder", r.Series[0].Points, reuse.Add(5*time.Minute), reuse.Add(31*time.Minute), 1)
	r = query(oldViewer, "ws-old", "device_scrape_up", "g-old", "", T0, reuse.Add(30*time.Minute))
	check("gauge earlier holder", r.Series[0].Points, T0.Add(5*time.Minute), reuse, 0)
	// A service lookback different from Prometheus' default (2m, not 5m):
	// the gauge is attributable from 10:02, and with the explicit
	// lookback_delta the 10:02 instant finds nothing (the earlier holder's
	// last sample is 09:59) instead of repeating its 0 for 5 minutes.
	short := newTestEnv(t, limits)
	short.svc.opts.LookbackDelta = 2 * time.Minute
	shortClient, err := NewClient(base, limits)
	if err != nil {
		t.Fatal(err)
	}
	shortClient.lookback = 2 * time.Minute
	short.svc.client = shortClient
	short.device(t, "ws-old", "g-old", "192.0.2.88", T0, ptr(reuse))
	short.device(t, "ws-new", "g-new", "192.0.2.88", reuse, nil)
	sv := short.user(t, "viewer-new", auth.RoleViewer, "ws-new")
	sr, err := short.svc.Query(ctx, sv, "ws-new", Request{Template: "device_scrape_up", DeviceID: "g-new", Start: reuse, End: reuse.Add(30 * time.Minute), Step: time.Minute})
	if err != nil || len(sr.Series[0].Points) == 0 {
		t.Fatalf("gauge with a 2m lookback: %+v %v", sr, err)
	}
	if first := at(sr.Series[0].Points[0]); first != reuse.Add(3*time.Minute) {
		violations++
		t.Errorf("gauge with a 2m lookback: first point %s, want the later holder's first sample at %s", sr.Series[0].Points[0].T, timefmt.Format(reuse.Add(3*time.Minute)))
	}
	check("gauge later holder, 2m lookback", sr.Series[0].Points, reuse.Add(2*time.Minute), reuse.Add(31*time.Minute), 1)
	// ifIndex reuse inside one device (separate database): ifIndex 5 moves
	// from port A to port B at 10:30; port B is attributable from 10:35.
	e2 := newTestEnv(t, limits)
	e2.svc.client = client
	e2.device(t, "ws-new", "new", "192.0.2.80", reuse, nil)
	e2.port(t, "ws-new", "new", "new-a", 5, reuse, portMove)
	e2.port(t, "ws-new", "new", "new-b", 5, portMove, nil)
	v2 := e2.user(t, "viewer-new", auth.RoleViewer, "ws-new")
	for _, c := range []struct {
		port      string
		notBefore time.Time
		before    time.Time
	}{{"new-b", portMove.Add(5 * time.Minute), gapStart.Add(time.Second)}, {"new-a", reuse.Add(5 * time.Minute), portMove}} {
		res, err := e2.svc.Query(ctx, v2, "ws-new", Request{Template: "interface_traffic", PortID: c.port, Start: reuse, End: gapStart, Step: time.Minute})
		if err != nil || len(res.Series[0].Points) == 0 {
			t.Fatalf("%s: %+v %v", c.port, res, err)
		}
		check("ifIndex move "+c.port, res.Series[0].Points, c.notBefore, c.before, 24000)
	}
	// Recorded series: the rule's own window plus the lookback (10:10),
	// whatever the rule's evaluation schedule.
	for _, offset := range []time.Duration{0, 2 * time.Minute, 7 * time.Minute} {
		r = query(newViewer, "ws-new", "interface_traffic_recorded", "", "new-p5", reuse.Add(offset), gapStart)
		check(fmt.Sprintf("recorded from +%s", offset), r.Series[0].Points, reuse.Add(10*time.Minute), gapStart.Add(time.Second), 24000)
		if len(r.Series[0].Points) == 0 {
			t.Fatal("recorded template returned nothing")
		}
	}
	// B0-R09: A holds the address throughout while B (another Workspace)
	// held it 09:58-10:01. Queries whose source windows reach B are refused
	// even when the query range starts after B; later ones are exact.
	e3 := newTestEnv(t, limits)
	e3.svc.client = client
	e3.device(t, "ws-new", "a", "192.0.2.80", T0, nil)
	e3.port(t, "ws-new", "a", "a5", 5, T0, nil)
	e3.device(t, "ws-x", "b", "192.0.2.80", reuse.Add(-2*time.Minute), ptr(reuse.Add(time.Minute)))
	v3 := e3.user(t, "viewer-a", auth.RoleViewer, "ws-new")
	for _, c := range []struct {
		tpl, device, port string
		start             time.Duration
		refused           bool
		want              float64
	}{
		{"interface_traffic", "", "a5", 2 * time.Minute, true, 0},
		{"interface_traffic", "", "a5", 4 * time.Minute, true, 0},
		{"interface_traffic", "", "a5", 6 * time.Minute, false, 24000},
		{"device_scrape_up", "a", "", 2 * time.Minute, true, 0},
		{"device_scrape_up", "a", "", 6 * time.Minute, false, 1},
		{"interface_traffic_recorded", "", "a5", 6 * time.Minute, true, 0},
		{"interface_traffic_recorded", "", "a5", 11 * time.Minute, false, 24000},
	} {
		res, err := e3.svc.Query(ctx, v3, "ws-new", Request{Template: c.tpl, DeviceID: c.device, PortID: c.port, Start: reuse.Add(c.start), End: gapStart, Step: time.Minute})
		label := fmt.Sprintf("overlapping holder: %s from +%s", c.tpl, c.start)
		if c.refused {
			if err == nil {
				violations++
				t.Errorf("%s: returned %d points", label, len(res.Series[0].Points))
			}
			continue
		}
		if err != nil || len(res.Series[0].Points) == 0 {
			t.Fatalf("%s: %+v %v", label, res, err)
		}
		check(label, res.Series[0].Points, reuse.Add(c.start), gapStart.Add(time.Second), c.want)
	}
	// B0-R12: the binding that holds at the end decides current health.
	// Device sw moves from 192.0.2.80 to 192.0.2.88 at 10:00 (gauge), and
	// port sw-p5 on 192.0.2.80 is frozen 09:40-10:00 then resumes (rate
	// and recorded). Before the current binding is attributable, the
	// earlier values are history (historical / pending), never fresh / ok.
	e4 := newTestEnv(t, limits)
	e4.svc.client = client
	e4.device(t, "ws-new", "sw", "192.0.2.80", T0, ptr(reuse))
	e4.exec(t, `INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from, valid_to) VALUES ('ws-new', 'sw', '192.0.2.88', 'test', ?, NULL)`, timefmt.Format(reuse))
	v4 := e4.user(t, "viewer-sw", auth.RoleViewer, "ws-new")
	// A separate database for the port: in e4 both devices would hold
	// 192.0.2.80 and the query would correctly be refused.
	e5 := newTestEnv(t, limits)
	e5.svc.client = client
	e5.device(t, "ws-new", "pd", "192.0.2.80", T0, nil)
	e5.port(t, "ws-new", "pd", "sw-p5", 5, T0, reuse.Add(-20*time.Minute), 5, reuse, nil)
	v5 := e5.user(t, "viewer-sw", auth.RoleViewer, "ws-new")
	for _, c := range []struct {
		tpl, device, port string
		end               time.Duration
		currentFrom       time.Duration // 0: current data expected from firstCurrent
		firstCurrent      time.Duration
		history, current  float64
	}{
		{"device_scrape_up", "sw", "", 2 * time.Minute, 5 * time.Minute, 0, 1, 0},
		{"device_scrape_up", "sw", "", 10 * time.Minute, 0, 5 * time.Minute, 1, 1},
		{"interface_traffic", "", "sw-p5", 2 * time.Minute, 5 * time.Minute, 0, 8000, 0},
		{"interface_traffic", "", "sw-p5", 10 * time.Minute, 0, 5 * time.Minute, 8000, 24000},
		{"interface_traffic_recorded", "", "sw-p5", 8 * time.Minute, 10 * time.Minute, 0, 8000, 0},
		{"interface_traffic_recorded", "", "sw-p5", 15 * time.Minute, 0, 10 * time.Minute, 8000, 24000},
	} {
		start, env, viewer := reuse.Add(-30*time.Minute), e4, v4
		if c.port != "" {
			start, env, viewer = reuse.Add(-40*time.Minute), e5, v5 // inside the window before the freeze
		}
		res, err := env.svc.Query(ctx, viewer, "ws-new", Request{Template: c.tpl, DeviceID: c.device, PortID: c.port, Start: start, End: reuse.Add(c.end), Step: time.Minute})
		label := fmt.Sprintf("current binding: %s to +%s", c.tpl, c.end)
		if err != nil || len(res.Series[0].Points) == 0 {
			t.Fatalf("%s: %+v %v", label, res, err)
		}
		s := res.Series[0]
		var hist, cur []Point
		for _, p := range s.Points {
			if at(p).Before(reuse) {
				hist = append(hist, p)
			} else {
				cur = append(cur, p)
			}
		}
		check(label+" history", hist, start, reuse, c.history)
		if c.currentFrom != 0 {
			if !res.BindingCurrent || res.CurrentFrom != timefmt.Format(reuse.Add(c.currentFrom)) || s.Quality != "historical" || s.Freshness != "pending" || len(cur) != 0 {
				violations++
				t.Errorf("%s: binding_current=%t current_from=%q quality=%s freshness=%s current points=%d, want pending history only",
					label, res.BindingCurrent, res.CurrentFrom, s.Quality, s.Freshness, len(cur))
			}
			continue
		}
		check(label+" current", cur, reuse.Add(c.firstCurrent), reuse.Add(c.end+time.Second), c.current)
		if res.CurrentFrom != "" || s.Quality != "ok" || s.Freshness != "fresh" || len(cur) == 0 || cur[0].T != timefmt.Format(reuse.Add(c.firstCurrent)) {
			violations++
			t.Errorf("%s: current_from=%q quality=%s freshness=%s current=%v", label, res.CurrentFrom, s.Quality, s.Freshness, cur)
		}
	}
	if violations != 0 {
		t.Fatalf("%d attribution violations", violations)
	}

	// Counter reset (11:40) inside the later holder: never negative.
	r = query(newViewer, "ws-new", "interface_traffic", "", "new-p5", T0.Add(3*time.Hour+30*time.Minute), T0.Add(3*time.Hour+55*time.Minute))
	for _, p := range r.Series[0].Points {
		if p.V < 0 || p.V > 24000*1.1 {
			t.Fatalf("rate across the counter reset: %v at %s", p.V, p.T)
		}
	}
	// A gap stays a gap: no point from 11:05 to 11:20.
	r = query(newViewer, "ws-new", "interface_traffic", "", "new-p5", reuse, T0.Add(3*time.Hour+40*time.Minute))
	for _, p := range r.Series[0].Points {
		if t0 := at(p); t0.After(gapStart.Add(4*time.Minute+59*time.Second)) && t0.Before(gapStart.Add(20*time.Minute+time.Second)) {
			t.Fatalf("point %s inside the scrape gap", p.T)
		}
	}

	// R-06 freshness: evaluation instants are not collection times.
	upEnd := T0.Add(3*time.Hour + 49*time.Minute) // the up series' last sample is 11:49
	for _, c := range []struct {
		end       time.Time
		freshness string
		sampleAt  string
	}{
		{upEnd.Add(time.Minute), "fresh", "2026-11-20T11:49:00.000000000Z"},
		{upEnd.Add(3 * time.Minute), "stale", "2026-11-20T11:49:00.000000000Z"}, // lookback still repeats 11:49
		{upEnd.Add(10 * time.Minute), "stale", ""},                              // nothing within the lookback
	} {
		r = query(newViewer, "ws-new", "device_scrape_up", "new", "", reuse, c.end)
		s := r.Series[0]
		if s.Freshness != c.freshness || s.SourceSampleAt != c.sampleAt || (c.freshness == "fresh") != (s.Quality == "ok") {
			t.Fatalf("freshness at %s: %+v", timefmt.Format(c.end), s)
		}
	}
	// A real zero is a value with fresh quality, not missing data.
	r = query(newViewer, "ws-new", "interface_traffic", "", "new-p5", reuse, T0.Add(3*time.Hour+59*time.Minute))
	if out := r.Series[1]; out.Quality != "ok" || len(out.Points) == 0 || out.Points[len(out.Points)-1].V != 0 {
		t.Fatalf("flat counter: %+v", out)
	}
	// The recording rule stopped at 11:30 while the counter continues.
	r = query(newViewer, "ws-new", "interface_traffic_recorded", "", "new-p5", reuse, T0.Add(3*time.Hour+50*time.Minute))
	if s := r.Series[0]; s.Freshness != "stale" || s.SourceSampleAt == "" {
		t.Fatalf("stopped recording rule must be stale while the raw source is current: %+v", s)
	}
	r = query(newViewer, "ws-new", "interface_traffic_recorded", "", "new-p5", reuse, T0.Add(3*time.Hour+25*time.Minute))
	if s := r.Series[0]; s.Freshness != "fresh" || s.RuleEvaluatedAt == "" {
		t.Fatalf("recorded series while the rule runs: %+v", s)
	}

	// Two SNMP jobs scrape the same interface: refused, not merged.
	r = query(xViewer, "ws-x", "interface_traffic", "", "dup-p1", T0, T0.Add(4*time.Hour))
	if r.Status != "error" || !strings.Contains(strings.Join(r.Errors, " "), "ambiguous") {
		t.Fatalf("ambiguous selector: %+v", r)
	}
}
