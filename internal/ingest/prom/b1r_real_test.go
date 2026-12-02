package prom

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/counter"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// TestRealPrometheusMixedTemplate (B1-R01) runs switch_port_traffic — a
// 2m rate mixed with raw counter selectors and their sample times —
// against the isolated Prometheus of tools/v2/prometheus_isolated.sh
// (fixture 192.0.2.84 ifIndex 7, V1 infra-switch-ifmib labels). Isolation
// is asserted with zero tolerance: no point of any series may come from
// the earlier holder or lie before the binding start plus the template
// horizon; reboot, reset and missing polls never become traffic.
func TestRealPrometheusMixedTemplate(t *testing.T) {
	base := os.Getenv("MONITOR_V2_PROMETHEUS_URL")
	if base == "" {
		t.Skip("isolated Prometheus not provided")
	}
	limits := DefaultLimits()
	limits.Timeout = 5 * time.Second
	newEnv := func() *testEnv {
		e := newTestEnv(t, limits)
		client, err := NewClient(base, limits)
		if err != nil {
			t.Fatal(err)
		}
		client.lookback = e.svc.opts.LookbackDelta
		e.svc.client = client
		return e
	}
	reuse := T0.Add(2 * time.Hour)
	reboot := T0.Add(3 * time.Hour)
	gapFrom, gapTo := reboot.Add(20*time.Minute), reboot.Add(30*time.Minute) // no sample in [gapFrom, gapTo)
	e := newEnv()
	e.device(t, "ws-old", "old", "192.0.2.84", T0, ptr(reuse))
	e.port(t, "ws-old", "old", "old-p7", 7, T0, nil)
	e.device(t, "ws-new", "new", "192.0.2.84", reuse, nil)
	e.port(t, "ws-new", "new", "new-p7", 7, reuse, reuse.Add(30*time.Minute))
	e.port(t, "ws-new", "new", "new-q7", 7, reuse.Add(30*time.Minute), nil)
	nv := e.user(t, "viewer-new", auth.RoleViewer, "ws-new")
	ov := e.user(t, "viewer-old", auth.RoleViewer, "ws-old")
	at := func(p Point) time.Time { v, _ := timefmt.Parse(p.T); return v }
	query := func(env *testEnv, p auth.Principal, ws, tpl, device, port string, start, end time.Time) (*Result, error) {
		return env.svc.Query(ctx, p, ws, Request{Template: tpl, DeviceID: device, PortID: port, Start: start, End: end, Step: time.Minute})
	}
	must := func(r *Result, err error) *Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	series := func(r *Result, name string) SeriesResult {
		for _, s := range r.Series {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("no series %s", name)
		return SeriesResult{}
	}
	violations := 0
	bad := func(format string, args ...any) {
		t.Helper()
		violations++
		t.Errorf(format, args...)
	}
	const oldBase = 8_000_000_000 // every earlier-holder raw value is above this

	// Address reuse with a new holder that has no sample until 10:03: from
	// every query start, nothing before 10:05 (lookback horizon) and no
	// earlier-holder value in any series.
	for _, offset := range []time.Duration{-10 * time.Minute, 0, time.Minute, 2 * time.Minute, 3 * time.Minute, 4 * time.Minute, 5 * time.Minute, 6 * time.Minute} {
		start := reuse.Add(offset)
		r, err := query(e, nv, "ws-new", "switch_port_traffic", "", "new-p7", start, reuse.Add(29*time.Minute))
		if err != nil {
			t.Fatalf("from %s: %v", timefmt.Format(start), err)
		}
		if r.HorizonSeconds != 300 {
			bad("horizon %d, want 300", r.HorizonSeconds)
		}
		points := 0
		for _, s := range r.Series {
			for _, p := range s.Points {
				points++
				if at(p).Before(reuse.Add(5 * time.Minute)) {
					bad("from %s: %s point %s before the attributable instant", timefmt.Format(start), s.Name, p.T)
				}
				switch s.Name {
				case "in_raw", "out_raw":
					if p.V >= oldBase {
						bad("from %s: %s=%v at %s is the earlier holder's counter", timefmt.Format(start), s.Name, p.V, p.T)
					}
				case "in_raw_at", "out_raw_at":
					if p.V < float64(reuse.Add(3*time.Minute).Unix()) {
						bad("from %s: %s sample time %v precedes the later holder", timefmt.Format(start), s.Name, p.V)
					}
				case "in":
					if p.V != 16000 {
						bad("from %s: in rate %v at %s, want exactly 16000", timefmt.Format(start), p.V, p.T)
					}
				case "out":
					if p.V != 4000 {
						bad("from %s: out rate %v at %s, want exactly 4000", timefmt.Format(start), p.V, p.T)
					}
				}
			}
		}
		if points == 0 {
			t.Fatalf("from %s: no points", timefmt.Format(start))
		}
	}
	// Before the horizon the new holder is pending: no points at all.
	r := must(query(e, nv, "ws-new", "switch_port_traffic", "", "new-p7", reuse, reuse.Add(4*time.Minute)))
	if r.CurrentFrom != timefmt.Format(reuse.Add(5*time.Minute)) {
		bad("pending new holder: current_from %q", r.CurrentFrom)
	}
	for _, s := range r.Series {
		if len(s.Points) != 0 {
			bad("pending new holder: %s has %d points", s.Name, len(s.Points))
		}
	}
	// The earlier holder: only its own values, nothing at or after 10:00.
	r = must(query(e, ov, "ws-old", "switch_port_traffic", "", "old-p7", T0, reuse.Add(20*time.Minute)))
	for _, s := range r.Series {
		for _, p := range s.Points {
			if !at(p).Before(reuse) {
				bad("earlier holder %s point %s after the reuse", s.Name, p.T)
			}
			if (s.Name == "in_raw" || s.Name == "out_raw") && p.V < oldBase {
				bad("earlier holder %s=%v is the later holder's", s.Name, p.V)
			}
		}
	}
	// ifIndex reuse inside the device: new-q7 from 10:35 only.
	r = must(query(e, nv, "ws-new", "switch_port_traffic", "", "new-q7", reuse.Add(30*time.Minute), reuse.Add(50*time.Minute)))
	for _, s := range r.Series {
		if len(s.Points) == 0 || at(s.Points[0]) != reuse.Add(35*time.Minute) {
			bad("ifIndex reuse: %s first point %v", s.Name, s.Points)
		}
	}

	// Reboot at 11:00 and missing polls 11:20-11:29 inside the holder.
	r = must(query(e, nv, "ws-new", "switch_port_traffic", "", "new-q7", reboot.Add(-20*time.Minute), reboot.Add(59*time.Minute)))
	// Prometheus 2.x windows are closed on the left ([t-W, t]) and 3.x
	// windows open ((t-W, t]); each version may therefore return one more
	// boundary instant inside the same holder. Attribution is conservative
	// for both (binding.go overlaps). The checks below allow that instant.
	for _, p := range series(r, "in").Points {
		if p.V < 0 || p.V > 16000 {
			bad("rate across reboot/gap %v at %s", p.V, p.T)
		}
		if at(p).After(gapFrom) && !at(p).After(gapTo) {
			bad("rate point %s inside the missing polls", p.T)
		}
	}
	for _, p := range series(r, "in_raw").Points {
		// The lookback repeats 11:19 until 11:23 (11:24 on 2.x); nothing
		// is filled after.
		if at(p).After(gapFrom.Add(4*time.Minute)) && at(p).Before(gapTo) {
			bad("raw point %s=%v inside the missing polls", p.T, p.V)
		}
	}
	samples, invalid := CounterSamples(series(r, "in_raw").Points, series(r, "in_raw_at").Points, "")
	if invalid != 0 || len(samples) == 0 {
		bad("raw counter samples: %d invalid of %d", invalid, len(samples))
	}
	// The boot epoch comes from the device's raw sysUpTime: it restarts at
	// the reboot.
	up := must(query(e, nv, "ws-new", "switch_uptime_raw", "new", "", reboot.Add(-20*time.Minute), reboot.Add(59*time.Minute)))
	var restart time.Time
	ups := series(up, "uptime").Points
	for i := 1; i < len(ups); i++ {
		if ups[i].V < ups[i-1].V {
			restart = at(ups[i])
		}
	}
	if restart != reboot {
		bad("sysUpTime restart at %s, want %s", timefmt.Format(restart), timefmt.Format(reboot))
	}
	for i := range samples {
		samples[i].Epoch = "e1"
		if !samples[i].At.Before(restart) {
			samples[i].Epoch = "e2"
		}
	}
	kinds := map[counter.Kind]int{}
	for _, st := range counter.Series(samples, counter.Rules{Bits: 64, MaxGap: 150 * time.Second, MaxRate: 1.25e9}) {
		kinds[st.Kind]++
		if st.HasDelta && st.Rate != 2000 {
			bad("counter step %s..%s rate %v, want exactly 2000 B/s", timefmt.Format(st.Prev.At), timefmt.Format(st.Cur.At), st.Rate)
		}
		if (st.Prev.At.Before(reboot) && !st.Cur.At.Before(reboot)) && st.Kind != counter.Reboot {
			bad("step across the reboot is %s", st.Kind)
		}
		if st.Cur.At.Sub(st.Prev.At) > 150*time.Second && st.Kind != counter.Gap {
			bad("step across the missing polls is %s", st.Kind)
		}
	}
	if kinds[counter.Reboot] != 1 || kinds[counter.Gap] != 1 || kinds[counter.Normal] == 0 {
		bad("counter kinds %v", kinds)
	}
	// Without the epoch the decrease is Undetermined, never traffic.
	for i := range samples {
		samples[i].Epoch = ""
	}
	for _, st := range counter.Series(samples, counter.Rules{Bits: 64, MaxGap: 150 * time.Second}) {
		if st.Prev.Value > st.Cur.Value && (st.HasDelta || st.Kind != counter.Undetermined) {
			bad("decrease without epoch: %s", st.Kind)
		}
	}

	// An overlapping holder in another Workspace (11:40-11:43): refused
	// while the raw lookback reaches it, although the 2m rate would not.
	e2 := newEnv()
	e2.device(t, "ws-new", "a", "192.0.2.84", reuse, nil)
	e2.port(t, "ws-new", "a", "a7", 7, reuse, nil)
	e2.device(t, "ws-x", "b", "192.0.2.84", reboot.Add(40*time.Minute), ptr(reboot.Add(43*time.Minute)))
	av := e2.user(t, "viewer-a", auth.RoleViewer, "ws-new")
	for _, c := range []struct {
		start   time.Duration
		refused bool
	}{{44 * time.Minute, true}, {46 * time.Minute, true}, {47 * time.Minute, true}, {48 * time.Minute, false}} {
		res, err := query(e2, av, "ws-new", "switch_port_traffic", "", "a7", reboot.Add(c.start), reboot.Add(59*time.Minute))
		label := fmt.Sprintf("overlapping holder from +%s", c.start)
		if c.refused {
			if !apperr.Is(err, apperr.CodeConflict) {
				bad("%s: %v (want conflict)", label, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if s := series(res, "in"); len(s.Points) == 0 || s.Points[0].V != 16000 || at(s.Points[0]) != reboot.Add(c.start) {
			bad("%s: %+v", label, s.Points)
		}
	}
	t.Logf("B1-R01 isolation violations: %d", violations)
	if violations != 0 {
		t.Fatalf("%d attribution violations", violations)
	}
}
