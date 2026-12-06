package ping

import (
	"bytes"
	"context"
	"encoding/csv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
)

// rangeFake serves raw reads from in-memory series by exact label match
// (job, address label, custom_id) and records queries.
type rangeFake struct {
	mu     sync.Mutex
	series []infra.Series
	ranges []string
}

func (f *rangeFake) QueryRawSamples(_ context.Context, q string, at time.Time) ([]prom.RawSeries, error) {
	f.mu.Lock()
	f.ranges = append(f.ranges, q)
	f.mu.Unlock()
	var out []prom.RawSeries
	for _, s := range f.series {
		ok := true
		for _, l := range []string{"job", "target_ip", "instance", "custom_id"} {
			if v, has := s.Labels[l]; has && strings.Contains(q, l+"=") && !strings.Contains(q, l+`="`+v+`"`) {
				ok = false
			}
		}
		if !ok {
			continue
		}
		rs := prom.RawSeries{Labels: s.Labels}
		for _, p := range s.Samples {
			if !p.At.After(at) {
				rs.Samples = append(rs.Samples, prom.Sample{T: float64(p.At.UnixMilli()) / 1000, V: p.V})
			}
		}
		out = append(out, rs)
	}
	return out, nil
}

func (f *rangeFake) QueryRange(_ context.Context, q string, start, end time.Time, step time.Duration) ([]prom.RawSeries, error) {
	f.ranges = append(f.ranges, q)
	rs := prom.RawSeries{Labels: map[string]string{}}
	for at := start; !at.After(end); at = at.Add(step) {
		v := 10.0
		switch {
		case strings.HasPrefix(q, "sum_over_time(probe_success"):
			v = 9
		case strings.HasPrefix(q, "sum_over_time(up"):
			v = 10
		case strings.HasPrefix(q, "count_over_time(up"):
			v = 11
		case strings.HasPrefix(q, "min_over_time"):
			v = 0.001
		case strings.HasPrefix(q, "max_over_time"):
			v = 0.004
		case strings.HasPrefix(q, "sum_over_time(probe_icmp"):
			v = 0.018 // 9 successful probes, mean 2 ms
		}
		rs.Samples = append(rs.Samples, prom.Sample{T: float64(at.UnixMilli()) / 1000, V: v})
	}
	return []prom.RawSeries{rs}, nil
}

type winFake []Segment

func (w winFake) Windows(context.Context, string, string, time.Time, time.Time) ([]Segment, error) {
	return w, nil
}

func viewOf(rs ...Result) *View {
	v := &View{Targets: rs, byKey: map[string]int{}}
	for i, r := range rs {
		v.byKey[r.Key] = i
	}
	return v
}

func TestParseHistoryBounds(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if r, err := ParseHistory([]string{"a"}, "6h", "", "", now); err != nil || r.End.Sub(r.Start) != 6*time.Hour {
		t.Fatalf("preset: %+v %v", r, err)
	}
	bad := []struct {
		keys             []string
		preset, from, to string
	}{
		{nil, "1h", "", ""},
		{[]string{"a", "b", "c", "d", "e"}, "1h", "", ""},
		{[]string{"a", "a"}, "1h", "", ""},
		{[]string{"a"}, "2h", "", ""},
		{[]string{"a"}, "1h", "2026-12-06T10:00:00Z", "2026-12-06T11:00:00Z"},
		{[]string{"a"}, "", "2026-12-06T11:00:00Z", "2026-12-06T10:00:00Z"},
		{[]string{"a"}, "", "2026-11-20T10:00:00Z", "2026-11-21T10:00:00Z"},
		{[]string{"a"}, "", "2026-12-06T11:00:00Z", "2026-12-06T13:00:00Z"},
		{[]string{"a"}, "", "2026-11-28T10:00:00Z", "2026-12-06T11:00:00Z"},
	}
	for _, b := range bad {
		if _, err := ParseHistory(b.keys, b.preset, b.from, b.to, now); apperr.As(err).Code != apperr.CodeBadRequest {
			t.Errorf("%+v accepted: %v", b, err)
		}
	}
}

func TestHistoryRawStatsAndGenerationSplit(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	cid := "6f1c2a3b-1111-4222-8333-444455556666"
	f := &rangeFake{}
	// Generation 1 on 1.1.1.1 until 20 min ago (always failing), then
	// generation 2 on 9.9.9.9 (RTT 1..10 ms cycling).
	f.series = append(f.series, probes(map[string]string{"job": "custom-ping", "target_ip": "1.1.1.1", "instance": cid, "custom_id": cid},
		now.Add(-30*time.Minute), now.Add(-20*time.Minute), 2*time.Second, func(time.Time) float64 { return 0 }, nil, 0)...)
	i := 0
	ok := probes(map[string]string{"job": "custom-ping", "target_ip": "9.9.9.9", "instance": cid, "custom_id": cid},
		now.Add(-20*time.Minute).Add(2*time.Second), now, 2*time.Second, always(1), func(time.Time) bool { i++; return i%50 != 0 }, 1)
	for k := range ok[2].Samples {
		ok[2].Samples[k].V = float64(k%10+1) / 1000
	}
	f.series = append(f.series, ok...)
	end20 := now.Add(-20 * time.Minute)
	w := winFake{{Generation: 1, IP: "1.1.1.1", start: now.Add(-2 * time.Hour), end: end20}, {Generation: 2, IP: "9.9.9.9", start: end20}}
	h := NewHistorian(f, w)
	tgt := Result{Target: Target{Key: "custom:" + cid + ":2", Job: "custom-ping", CustomID: cid, Generation: 2, Address: "9.9.9.9", Scope: "ok", Name: "=cmd"}}
	req, _ := ParseHistory([]string{tgt.Key}, "30m", "", "", now)
	res, err := h.Read(context.Background(), "w1", viewOf(tgt), req, func(string) time.Duration { return 2 * time.Second })
	if err != nil {
		t.Fatal(err)
	}
	segs := res.Series[0].Segments
	if len(segs) != 2 || segs[0].Generation != 1 || segs[1].Generation != 2 {
		t.Fatalf("segments: %+v", segs)
	}
	g1, g2 := segs[0].Stats, segs[1].Stats
	if g1.Probes == 0 || g1.Failures != g1.Probes || g1.RTTSamples != 0 || g1.RTTP95Ms != nil {
		t.Fatalf("gen1 stats must be its own: %+v", g1)
	}
	if g2.Failures != 0 || g2.ScrapeFailures == 0 || g2.RTTSamples != g2.Probes {
		t.Fatalf("gen2 stats (no inherited failures; scrape failures separate): %+v", g2)
	}
	if *g2.RTTMinMs != 1 || *g2.RTTMaxMs != 10 || *g2.RTTP95Ms != 10 || g2.PercentileSource != "raw" {
		t.Fatalf("gen2 rtt: min %v max %v p95 %v", *g2.RTTMinMs, *g2.RTTMaxMs, *g2.RTTP95Ms)
	}
	for _, p := range segs[1].Points {
		if p.At <= segs[1].From {
			t.Fatalf("sample at or before the generation start: %s <= %s", p.At, segs[1].From)
		}
	}
	// CSV: header + one row per point, formula neutralised.
	var buf bytes.Buffer
	if err := WriteCSV(&buf, res); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&buf).ReadAll()
	if err != nil || len(rows) != 1+len(segs[0].Points)+len(segs[1].Points) || rows[1][1] != "'=cmd" {
		t.Fatalf("csv: %d rows %v", len(rows), rows[1])
	}
}

func TestHistoryAggregateWeightedAndNoPercentiles(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	labelsUp := map[string]string{"__name__": "up", "job": "infra-core-ping", "target_ip": "10.0.0.1", "instance": "10.0.0.1"}
	labelsSucc := map[string]string{"__name__": "probe_success", "job": "infra-core-ping", "target_ip": "10.0.0.1", "instance": "10.0.0.1"}
	labelsRTT := map[string]string{"__name__": "probe_icmp_duration_seconds", "job": "infra-core-ping", "target_ip": "10.0.0.1", "instance": "10.0.0.1", "phase": "rtt"}
	var upPts, succPts, rttPts []infra.Sample
	start24 := now.Add(-24 * time.Hour)
	for bi := 0; bi < HistoryBuckets; bi++ {
		bStart := start24.Add(time.Duration(bi) * 6 * time.Minute)
		for si := 0; si < 11; si++ {
			at := bStart.Add(time.Duration(si+1) * 30 * time.Second)
			switch {
			case si < 6:
				upPts = append(upPts, infra.Sample{At: at, V: 1})
				succPts = append(succPts, infra.Sample{At: at, V: 1})
				rttPts = append(rttPts, infra.Sample{At: at, V: 0.001})
			case si < 9:
				upPts = append(upPts, infra.Sample{At: at, V: 1})
				succPts = append(succPts, infra.Sample{At: at, V: 1})
				rttPts = append(rttPts, infra.Sample{At: at, V: 0.004})
			case si == 9:
				upPts = append(upPts, infra.Sample{At: at, V: 1})
				succPts = append(succPts, infra.Sample{At: at, V: 0})
			default:
				upPts = append(upPts, infra.Sample{At: at, V: 0})
				succPts = append(succPts, infra.Sample{At: at, V: 0})
			}
		}
	}
	f := &rangeFake{series: []infra.Series{
		{Labels: labelsUp, Samples: upPts},
		{Labels: labelsSucc, Samples: succPts},
		{Labels: labelsRTT, Samples: rttPts},
	}}
	h := NewHistorian(f, nil)
	tgt := Result{Target: Target{Key: "infra-core-ping|10.0.0.1", Job: "infra-core-ping", Address: "10.0.0.1", Scope: "ok"}}
	req, _ := ParseHistory([]string{tgt.Key}, "24h", "", "", now)
	res, err := h.Read(context.Background(), "w1", viewOf(tgt), req, func(string) time.Duration { return 2 * time.Second })
	if err != nil {
		t.Fatal(err)
	}
	seg := res.Series[0].Segments[0]
	if seg.Mode != "aggregate" || len(seg.Buckets) != HistoryBuckets || seg.StepSecond != 360 {
		t.Fatalf("buckets: %s %d step %d", seg.Mode, len(seg.Buckets), seg.StepSecond)
	}
	st := seg.Stats
	if st.PercentileSource != "unavailable" || st.RTTP50Ms != nil || st.RTTP95Ms != nil || st.RTTP99Ms != nil {
		t.Fatalf("percentiles must be unavailable for aggregates: %+v", st)
	}
	if st.Probes != 2400 || st.Failures != 240 || st.ScrapeFailures != 240 || *st.RTTAvgMs != 2 || *st.RTTMinMs != 1 || *st.RTTMaxMs != 4 {
		t.Fatalf("aggregate stats: %+v avg %v", st, *st.RTTAvgMs)
	}
	for _, q := range f.ranges {
		if !strings.Contains(q, `job="infra-core-ping",target_ip="10.0.0.1"`) {
			t.Fatalf("query not bound to the target: %s", q)
		}
	}
	// Unknown / unattributable targets are refused.
	if _, err := h.Read(context.Background(), "w1", viewOf(tgt), HistoryRequest{Keys: []string{"nope"}, Start: req.Start, End: req.End}, nil); apperr.As(err).Code != apperr.CodeNotFound {
		t.Fatalf("unknown: %v", err)
	}
	shared := tgt
	shared.Scope = "held_by_other_workspace"
	if _, err := h.Read(context.Background(), "w1", viewOf(shared), req, nil); apperr.As(err).Code != apperr.CodeConflict {
		t.Fatalf("shared: %v", err)
	}
}
