package infra

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
)

// fakeRange answers range queries from a function of (promql, t).
type fakeRange struct {
	mu      sync.Mutex
	queries []string
	value   func(q string, t time.Time) (float64, bool)
	err     error
	dup     bool
}

func (f *fakeRange) QueryRange(_ context.Context, q string, start, end time.Time, step time.Duration) ([]prom.RawSeries, error) {
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	s := prom.RawSeries{Labels: map[string]string{"job": WANJob}}
	for t := start; !t.After(end); t = t.Add(step) {
		if v, ok := f.value(q, t); ok {
			s.Samples = append(s.Samples, prom.Sample{T: float64(t.Unix()), V: v})
		}
	}
	if f.dup {
		return []prom.RawSeries{s, s}, nil
	}
	return []prom.RawSeries{s}, nil
}

type fakeAttr struct{ by map[string]Binding }

func (f fakeAttr) Resolve(_ context.Context, _ string, subjects []Subject, _ []string, _, _ time.Time) (Bindings, error) {
	out := Bindings{Active: true, By: map[string]Binding{}}
	for _, s := range subjects {
		if b, ok := f.by[s.Key]; ok {
			out.By[s.Key] = b
		}
	}
	return out, nil
}

type memInventory struct{ inv Inventory }

func (m memInventory) Load(context.Context, string) (Inventory, error) { return m.inv, nil }
func (m memInventory) Save(context.Context, string, Inventory, time.Time) (int64, bool, error) {
	return 1, false, nil
}

func TestParseWANHistory(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	r, err := ParseWANHistory([]string{"a"}, "6h", "", "", now)
	if err != nil || r.End.Sub(r.Start) != 6*time.Hour {
		t.Fatalf("%+v %v", r, err)
	}
	for _, c := range []struct {
		ids                []string
		preset, start, end string
	}{
		{nil, "1h", "", ""},
		{[]string{"a", "b", "c", "d", "e"}, "1h", "", ""},
		{[]string{"a", "a"}, "1h", "", ""},
		{[]string{"a"}, "2d", "", ""},
		{[]string{"a"}, "1h", "2026-12-01T10:00:00Z", ""},
		{[]string{"a"}, "", "2026-12-01T11:00:00Z", "2026-12-01T10:00:00Z"},
		{[]string{"a"}, "", "2026-11-20T10:00:00Z", "2026-12-01T10:00:00Z"},
		{[]string{"a"}, "", "2026-12-01T11:00:00Z", "2026-12-01T13:00:00Z"},
	} {
		if _, err := ParseWANHistory(c.ids, c.preset, c.start, c.end, now); !apperr.Is(err, apperr.CodeBadRequest) {
			t.Fatalf("accepted %+v: %v", c, err)
		}
	}
	if step, w := wanHistoryStep(5 * time.Minute); step != 15*time.Second || w != time.Minute {
		t.Fatalf("5m: %v %v", step, w)
	}
	if step, w := wanHistoryStep(24 * time.Hour); step != 6*time.Minute || w != step {
		t.Fatalf("24h: %v %v", step, w)
	}
}

// historyFixture: line wan:192.0.2.1#1, generation 1 on fw-a/p1 until
// 11:00 (device replaced), generation 2 on fw-b/p1 since. The address
// carries 100 Mbps on fw-a and 200 Mbps on fw-b.
func historyFixture(t *testing.T) (*Runtime, *fakeRange, time.Time) {
	t.Helper()
	cut := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	id := "wan:192.0.2.1#1"
	g1 := Line{ID: id, Generation: 1, Name: "电信", MetricTarget: "192.0.2.1", MetricIfIndex: 1, DeviceID: "fw-a", PortID: "fw-a-p1",
		Observation: ObservationLogical, Role: "primary", State: LineHistorical, StateReason: "device_replaced",
		ValidFrom: stamp(cut.Add(-48 * time.Hour)), ValidTo: stamp(cut)}
	g2 := g1
	g2.Generation, g2.DeviceID, g2.PortID, g2.State, g2.StateReason, g2.ValidFrom, g2.ValidTo = 2, "fw-b", "fw-b-p1", LineCurrent, "", stamp(cut), ""
	other := Line{ID: "wan:192.0.2.1#2", Generation: 1, Name: "联通", MetricTarget: "192.0.2.1", MetricIfIndex: 2, DeviceID: "fw-b", PortID: "fw-b-p2",
		Observation: ObservationLogical, State: LineCurrent, ValidFrom: stamp(cut.Add(-time.Hour))}
	inv := Inventory{Lines: []Line{g2, other}, History: []Line{g1}}
	attr := fakeAttr{by: map[string]Binding{
		id: {State: BindingBound, Segments: []Seg{
			{From: cut.Add(-48 * time.Hour), To: cut, DeviceID: "fw-a", PortID: "fw-a-p1", IfIndex: 1, Epoch: "e1"},
			{From: cut, DeviceID: "fw-b", PortID: "fw-b-p1", IfIndex: 1, Epoch: "e2"}}},
		// The other key's address/ifIndex points at another port of the
		// device than its generation names: never served.
		"wan:192.0.2.1#2": {State: BindingBound, Segments: []Seg{{From: cut.Add(-48 * time.Hour), DeviceID: "fw-b", PortID: "fw-b-p9", IfIndex: 2, Epoch: "e2"}}},
	}}
	fr := &fakeRange{value: func(q string, at time.Time) (float64, bool) {
		if at.Before(cut) {
			return 100e6, true
		}
		return 200e6, true
	}}
	rt := NewRuntime(Options{Store: memInventory{inv}, Attributor: attr, History: fr})
	return rt, fr, cut
}

func decodeHistory(t *testing.T, raw json.RawMessage) WANHistoryResult {
	t.Helper()
	var r WANHistoryResult
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestWANHistoryGenerationsAndAttribution(t *testing.T) {
	rt, fr, cut := historyFixture(t)
	req := WANHistoryRequest{LineIDs: []string{"wan:192.0.2.1#1", "wan:192.0.2.1#2"}, Start: cut.Add(-30 * time.Minute), End: cut.Add(30 * time.Minute)}
	raw, err := rt.WANHistory(context.Background(), "ws", req, true)
	if err != nil {
		t.Fatal(err)
	}
	res := decodeHistory(t, raw)
	if res.StepSeconds != 15 || res.RateWindowSeconds != 60 || len(res.Lines) != 2 || res.Partial {
		t.Fatalf("result: %+v", res)
	}
	l := res.Lines[0]
	if len(l.Generations) != 2 || l.Generations[0].EndReason != "device_replaced" || l.Generations[1].DeviceID != "fw-b" {
		t.Fatalf("generations: %+v", l.Generations)
	}
	for _, p := range l.Points {
		at := parseStamp(p.T)
		switch {
		case !at.After(cut.Add(-time.Second)) && at.Before(cut):
			if p.InBPS == nil || *p.InBPS != 100e6 {
				t.Fatalf("gen 1 point %s: %v", p.T, p.InBPS)
			}
		case at.Equal(cut) || at.After(cut) && at.Before(cut.Add(time.Minute)):
			// The rate window straddles the replacement: no point.
			if p.InBPS != nil {
				t.Fatalf("straddling point %s served: %v", p.T, *p.InBPS)
			}
		case !at.Before(cut.Add(time.Minute)):
			if p.InBPS == nil || *p.InBPS != 200e6 || p.OutBPS == nil {
				t.Fatalf("gen 2 point %s: %v", p.T, p.InBPS)
			}
		}
	}
	if l.Gaps["not_attributed"] == 0 || l.InPoints == 0 || l.InPoints+l.Gaps["not_attributed"] != len(l.Points) {
		t.Fatalf("coverage: in=%d gaps=%v of %d", l.InPoints, l.Gaps, len(l.Points))
	}
	// The other key: its address and ifIndex now name another port; the
	// current ifIndex never borrows that port's traffic.
	o := res.Lines[1]
	if o.InPoints != 0 || o.OutPoints != 0 || o.Gaps["not_attributed"] == 0 {
		t.Fatalf("port mismatch served: %+v", o)
	}
	// Strict rate: windows with a counter reset or a discontinuity change
	// are removed by the query itself, label-exact.
	q := fr.queries[0]
	for _, want := range []string{`rate({__name__=~"ifHCInOctets",job="firewall-snmp",instance="192.0.2.1",ifIndex="1"}[60s]) * 8`,
		`unless on(instance,ifIndex) (resets(`, `unless on(instance,ifIndex) (changes({__name__=~"ifCounterDiscontinuityTime"`} {
		if !strings.Contains(q, want) {
			t.Fatalf("query %s lacks %s", q, want)
		}
	}
	if len(fr.queries) != 4 { // two directions of the two generations of line 1; line 2 never attributed
		t.Fatalf("queries: %d", len(fr.queries))
	}
}

func TestWANHistoryFailuresAndRedaction(t *testing.T) {
	rt, fr, cut := historyFixture(t)
	req := WANHistoryRequest{LineIDs: []string{"wan:192.0.2.1#1"}, Start: cut.Add(time.Hour), End: cut.Add(2 * time.Hour)}
	// A failed query: the line is partial, never zeros.
	fr.err = &prom.QueryError{Kind: "timeout"}
	res := decodeHistory(t, must(rt.WANHistory(context.Background(), "ws", req, true)))
	l := res.Lines[0]
	if !res.Partial || l.Error != "timeout" || l.InPoints != 0 || l.Gaps["source_error"] == 0 {
		t.Fatalf("source error: %+v", l)
	}
	// Two series for one interface are not summed.
	fr.err, fr.dup = nil, true
	res = decodeHistory(t, must(rt.WANHistory(context.Background(), "ws", req, true)))
	if res.Lines[0].Error != "duplicate_series" || res.Lines[0].InPoints != 0 {
		t.Fatalf("duplicate: %+v", res.Lines[0])
	}
	// Missing samples are gaps.
	fr.dup = false
	fr.value = func(_ string, at time.Time) (float64, bool) { return 5e6, at.Minute()%2 == 0 }
	res = decodeHistory(t, must(rt.WANHistory(context.Background(), "ws", req, true)))
	if l := res.Lines[0]; l.Gaps["no_rate"] == 0 || l.InPoints == 0 || l.Error != "" {
		t.Fatalf("missing samples: %+v", l)
	}
	// A reader without identity values names lines by their redacted key
	// and gets no address back.
	full := rt.mustRedacted("wan:192.0.2.1#1")
	raw, err := rt.WANHistory(context.Background(), "ws", WANHistoryRequest{LineIDs: []string{full}, Start: req.Start, End: req.End}, false)
	if err != nil || strings.Contains(string(raw), "192.0.2.1") || !strings.Contains(string(raw), full) {
		t.Fatalf("redacted read: %v %s", err, raw)
	}
	if _, err := rt.WANHistory(context.Background(), "ws", WANHistoryRequest{LineIDs: []string{"wan:192.0.2.1#1"}, Start: req.Start, End: req.End}, false); !apperr.Is(err, apperr.CodeNotFound) {
		t.Fatalf("raw key accepted from a redacted reader: %v", err)
	}
	if _, err := rt.WANHistory(context.Background(), "ws", WANHistoryRequest{LineIDs: []string{"wan:203.0.113.9#1"}, Start: req.Start, End: req.End}, true); !apperr.Is(err, apperr.CodeNotFound) {
		t.Fatalf("unknown line: %v", err)
	}
	// Disabled: no fake data.
	off := NewRuntime(Options{Store: memInventory{}})
	if _, err := off.WANHistory(context.Background(), "ws", req, true); !apperr.Is(err, apperr.CodeUnavailable) {
		t.Fatalf("disabled: %v", err)
	}
}

func must(raw json.RawMessage, err error) json.RawMessage {
	if err != nil {
		panic(err)
	}
	return raw
}

func (r *Runtime) mustRedacted(id string) string { return redactString(id, r.redactKey, true) }
