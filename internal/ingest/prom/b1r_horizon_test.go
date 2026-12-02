package prom

import (
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/counter"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// B1-R01: a template mixing a range rate (2m) with raw instant selectors
// draws on the longest source window of its expressions: an instant
// selector returns the newest sample within the lookback (5m), so the
// template's horizon is the lookback, not the rate window.
func TestMixedTemplateHorizonIsTheLargestExpressionWindow(t *testing.T) {
	const lb = 5 * time.Minute
	tpl := Templates["switch_port_traffic"]
	if got := tpl.Horizon(lb); got != lb {
		t.Fatalf("switch_port_traffic horizon %s, want the lookback %s (raw counter selectors)", got, lb)
	}
	for _, c := range []struct {
		e    Expression
		want time.Duration
	}{
		{tpl.Expressions[0], 2 * time.Minute},
		{tpl.Expressions[2], lb},
	} {
		if got := tpl.exprHorizon(c.e, lb); got != c.want {
			t.Errorf("%s: %s, want %s", c.e.Name, got, c.want)
		}
	}
	// A lookback shorter than the rate window: the rate window dominates.
	if got := tpl.Horizon(time.Minute); got != 2*time.Minute {
		t.Fatalf("horizon with a 1m lookback: %s", got)
	}
	if got := Templates["interface_traffic_recorded"].Horizon(lb); got != lb+5*time.Minute {
		t.Fatalf("recorded horizon %s", got)
	}
	if got := Templates["firewall_interface_traffic"].Horizon(lb); got != time.Minute {
		t.Fatalf("pure rate template horizon %s", got)
	}
}

// The service refuses and attributes switch_port_traffic by its real
// source window: address reuse, ifIndex reuse, an overlapping earlier
// holder, and a new holder without samples yet.
func TestMixedTemplateAttribution(t *testing.T) {
	e := newTestEnv(t, testLimits())
	reuse := T0.Add(2 * time.Hour)
	// Address reuse: old holds 192.0.2.84 until 10:00, new from 10:00 (first
	// sample 10:03: the new holder has no samples yet at 10:00-10:02).
	e.device(t, "ws-old", "old", "192.0.2.84", T0, ptr(reuse))
	e.port(t, "ws-old", "old", "old-p7", 7, T0, nil)
	e.device(t, "ws-new", "new", "192.0.2.84", reuse, nil)
	e.port(t, "ws-new", "new", "new-p7", 7, reuse, reuse.Add(30*time.Minute))
	// ifIndex reuse inside the new device: ifIndex 7 moves to new-q7.
	e.port(t, "ws-new", "new", "new-q7", 7, reuse.Add(30*time.Minute), nil)
	lab := func(m string) map[string]string {
		return map[string]string{"__name__": m, "target_ip": "192.0.2.84", "ifIndex": "7", "job": "infra-switch-ifmib"}
	}
	for _, m := range []string{"ifHCInOctets", "ifHCOutOctets"} {
		e.fake.add(lab(m), T0, reuse.Add(-time.Minute), time.Minute, func(time.Time) string { return "111" })
		e.fake.add(lab(m), reuse.Add(3*time.Minute), e.now, time.Minute, func(time.Time) string { return "222" })
	}
	v := e.user(t, "viewer-new", auth.RoleViewer, "ws-new")
	vo := e.user(t, "viewer-old", auth.RoleViewer, "ws-old")
	q := func(p auth.Principal, ws, port string, start, end time.Time) (*Result, error) {
		return e.svc.Query(ctx, p, ws, Request{Template: "switch_port_traffic", PortID: port, Start: start, End: end, Step: time.Minute})
	}
	at := func(p Point) time.Time { v, _ := timefmt.Parse(p.T); return v }
	for _, start := range []time.Duration{0, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 10 * time.Minute} {
		r, err := q(v, "ws-new", "new-p7", reuse.Add(start), reuse.Add(20*time.Minute))
		if err != nil {
			t.Fatalf("from +%s: %v", start, err)
		}
		for i, s := range r.Series {
			for _, p := range s.Points {
				if at(p).Before(reuse.Add(5*time.Minute)) || p.V == 111 {
					t.Errorf("from +%s: %s point %s=%v reaches the earlier holder", start, r.Series[i].Name, p.T, p.V)
				}
			}
		}
		if r.HorizonSeconds != 300 {
			t.Fatalf("horizon %d", r.HorizonSeconds)
		}
	}
	// The new holder without samples yet is pending, not the old value.
	r, err := q(v, "ws-new", "new-p7", reuse, reuse.Add(4*time.Minute))
	if err != nil || r.CurrentFrom != timefmt.Format(reuse.Add(5*time.Minute)) {
		t.Fatalf("new holder before its horizon: %+v %v", r, err)
	}
	for _, s := range r.Series {
		if len(s.Points) != 0 {
			t.Fatalf("%s returned %v before the horizon", s.Name, s.Points)
		}
	}
	// The earlier holder keeps its history, never past 10:00.
	r, err = q(vo, "ws-old", "old-p7", T0, reuse.Add(20*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r.Series {
		for _, p := range s.Points {
			if !at(p).Before(reuse) || p.V != 111 {
				t.Fatalf("earlier holder %s point %s=%v", s.Name, p.T, p.V)
			}
		}
	}
	// ifIndex reuse: new-q7 is attributable from 10:35 only.
	r, err = q(v, "ws-new", "new-q7", reuse.Add(30*time.Minute), reuse.Add(50*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if p := r.Series[2].Points; len(p) == 0 || at(p[0]) != reuse.Add(35*time.Minute) {
		t.Fatalf("ifIndex reuse: raw points %v", p)
	}
	// Overlapping holder: B held the address 10:58-11:01 in another
	// Workspace. A query whose raw lookback reaches B is refused even
	// though the 2m rate window would not.
	e.device(t, "ws-x", "b", "192.0.2.84", reuse.Add(58*time.Minute), ptr(reuse.Add(61*time.Minute)))
	for _, c := range []struct {
		start   time.Duration
		refused bool
	}{{64 * time.Minute, true}, {65 * time.Minute, true}, {66 * time.Minute, false}} {
		_, err := q(v, "ws-new", "new-q7", reuse.Add(c.start), reuse.Add(80*time.Minute))
		if c.refused {
			wantCode(t, err, apperr.CodeConflict)
		} else if err != nil {
			t.Fatalf("from +%s: %v", c.start, err)
		}
	}
}

// Raw counter points repeated by the lookback are one source sample: no
// zero increment is invented across missing polls, and a decrease without
// a known epoch is never traffic.
func TestCounterSamplesUseSourceSampleTimes(t *testing.T) {
	ts := func(m int) string { return timefmt.Format(T0.Add(time.Duration(m) * time.Minute)) }
	sec := func(m int) float64 { return float64(T0.Add(time.Duration(m) * time.Minute).Unix()) }
	values := []Point{{ts(0), 100}, {ts(1), 160}, {ts(2), 160}, {ts(3), 160}, {ts(9), 520}, {ts(10), 10}, {ts(11), 70}, {ts(12), 1.5}}
	times := []Point{{ts(0), sec(0)}, {ts(1), sec(1)}, {ts(2), sec(1)}, {ts(3), sec(1)}, {ts(9), sec(9)}, {ts(10), sec(10)}, {ts(11), sec(11)}, {ts(12), sec(12)}}
	got, invalid := CounterSamples(values, times, "")
	if len(got) != 5 || invalid != 1 {
		t.Fatalf("samples %+v invalid %d", got, invalid)
	}
	var kinds []counter.Kind
	for _, st := range counter.Series(got, counter.Rules{Bits: 64, MaxGap: 150 * time.Second}) {
		kinds = append(kinds, st.Kind)
		if st.HasDelta && st.Prev.At.Equal(st.Cur.At) {
			t.Fatal("a repeated sample produced a step")
		}
	}
	want := []counter.Kind{counter.Normal, counter.Gap, counter.Undetermined, counter.Normal}
	if len(kinds) != len(want) {
		t.Fatalf("kinds %v", kinds)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("kinds %v, want %v", kinds, want)
		}
	}
	// A value without its sample time, or a sample time after the
	// evaluation instant, is invalid.
	if s, inv := CounterSamples([]Point{{ts(0), 1}, {ts(1), 2}}, []Point{{ts(1), sec(2)}}, ""); len(s) != 0 || inv != 2 {
		t.Fatalf("%+v %d", s, inv)
	}
}
