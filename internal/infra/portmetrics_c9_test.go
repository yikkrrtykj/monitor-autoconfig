package infra

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
)

// portSeries builds one series of the switch ifmib job.
func portSeries(name, target, idx string, start time.Time, step time.Duration, vals ...float64) Series {
	s := Series{Labels: map[string]string{"__name__": name, "job": PortJob, "target_ip": target, "ifIndex": idx}}
	for i, v := range vals {
		s.Samples = append(s.Samples, Sample{At: start.Add(time.Duration(i) * step), V: v})
	}
	return s
}

// TestC9PortMetrics: any port's traffic, error and discard rates come from
// its own counters; a counter reset, a discontinuity change or stale
// samples yield no rate with an explicit reason (never a negative or huge
// "rate", never zero); another device's same ifIndex never leaks in.
func TestC9PortMetrics(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC)
	start := now.Add(-150 * time.Second)
	step := 15 * time.Second
	ramp := func(base, per float64) []float64 {
		out := make([]float64, 11)
		for i := range out {
			out[i] = base + per*float64(i)
		}
		return out
	}
	const10 := func(v float64) []float64 { return ramp(v, 0) }
	series := []Series{
		// sw1 ifIndex 5: steady 1000 octets/s in (8000 bps), 2000 out;
		// 3 errors per 15 s in; no discards.
		portSeries("ifHCInOctets", "10.0.0.1", "5", start, step, ramp(1e6, 15000)...),
		portSeries("ifHCOutOctets", "10.0.0.1", "5", start, step, ramp(1e6, 30000)...),
		portSeries("ifInErrors", "10.0.0.1", "5", start, step, ramp(100, 3)...),
		portSeries("ifOutErrors", "10.0.0.1", "5", start, step, const10(0)...),
		portSeries("ifInDiscards", "10.0.0.1", "5", start, step, const10(7)...),
		portSeries("ifOutDiscards", "10.0.0.1", "5", start, step, const10(7)...),
		portSeries("ifOperStatus", "10.0.0.1", "5", start, step, const10(1)...),
		portSeries("ifCounterDiscontinuityTime", "10.0.0.1", "5", start, step, const10(42)...),
		// sw1 ifIndex 6: the in counter is cleared (same discontinuity
		// value) in the newest window; out keeps counting.
		portSeries("ifHCInOctets", "10.0.0.1", "6", start, step, 5e9, 5.0001e9, 5.0002e9, 5.0003e9, 5.0004e9, 5.0005e9, 5.0006e9, 5.0007e9, 5.0008e9, 10, 20),
		portSeries("ifHCOutOctets", "10.0.0.1", "6", start, step, ramp(100, 150)...),
		portSeries("ifCounterDiscontinuityTime", "10.0.0.1", "6", start, step, const10(1)...),
		portSeries("ifOperStatus", "10.0.0.1", "6", start, step, const10(2)...),
		// sw1 ifIndex 7: out jumps up across a discontinuity change (an
		// interface re-created with a counter restarting higher).
		portSeries("ifHCOutOctets", "10.0.0.1", "7", start, step, 100, 200, 300, 400, 500, 600, 700, 800, 900, 9e12, 9e12+100),
		portSeries("ifCounterDiscontinuityTime", "10.0.0.1", "7", start, step, 1, 1, 1, 1, 1, 1, 1, 1, 1, 99, 99),
		// sw2 has the same ifIndex 5 with a huge rate: never attributed to sw1.
		portSeries("ifHCInOctets", "10.0.0.2", "5", start, step, ramp(0, 9e9)...),
		// sw3 ifIndex 1: samples older than the max age.
		portSeries("ifHCInOctets", "10.0.0.3", "1", start.Add(-10*time.Minute), step, ramp(0, 100)...),
		portSeries("ifOperStatus", "10.0.0.3", "1", start.Add(-10*time.Minute), step, const10(1)...),
	}
	subjects := []PortSubject{{Key: "sw1|p5", Target: "10.0.0.1", IfIndex: "5"}, {Key: "sw1|p6", Target: "10.0.0.1", IfIndex: "6"}, {Key: "sw1|p7", Target: "10.0.0.1", IfIndex: "7"},
		{Key: "sw3|p1", Target: "10.0.0.3", IfIndex: "1"}, {Key: "sw4|p1", Target: "10.0.0.4", IfIndex: "1"}}
	got := ComputePortMetrics(series, subjects, now)

	p5 := got["sw1|p5"]
	if p5.Status != "up" || p5.Validity != "valid" || p5.Continuity != "confirmed" || p5.SampledAt == nil {
		t.Fatalf("p5: %+v", p5)
	}
	near := func(v *float64, want float64) bool { return v != nil && *v > want*0.999 && *v < want*1.001 }
	if !near(p5.InBPS, 8000) || !near(p5.OutBPS, 16000) || !near(p5.InErrors, 0.2) || p5.OutErrors == nil || *p5.OutErrors != 0 || *p5.InDiscards != 0 {
		t.Fatalf("p5 rates: in %v out %v err %v", deref(p5.InBPS), deref(p5.OutBPS), deref(p5.InErrors))
	}

	p6 := got["sw1|p6"]
	if p6.Status != "down" || p6.InBPS != nil || p6.Reasons["in_bps"] != "reset" || !near(p6.OutBPS, 80) || p6.Validity != "partial" {
		t.Fatalf("p6 counter reset: in %v out %v %+v", deref(p6.InBPS), deref(p6.OutBPS), p6.Reasons)
	}
	p7 := got["sw1|p7"]
	if p7.OutBPS != nil || p7.Reasons["out_bps"] != "discontinuity" {
		t.Fatalf("p7 discontinuity produced a rate: %v %+v", deref(p7.OutBPS), p7.Reasons)
	}
	p3 := got["sw3|p1"]
	if p3.Status != "unknown" || p3.InBPS != nil || p3.Reasons["status"] != "stale" || p3.Validity != "stale" {
		t.Fatalf("stale port: %+v", p3)
	}
	p4 := got["sw4|p1"]
	if p4.Status != "unknown" || p4.Validity != "unknown" || p4.Reasons["in_bps"] != "no_samples" {
		t.Fatalf("unmeasured port: %+v", p4)
	}
}

func deref(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

type countingReader struct {
	n   int
	q   string
	err error
}

func (c *countingReader) QueryRawSamples(_ context.Context, q string, _ time.Time) ([]prom.RawSeries, error) {
	c.n++
	c.q = q
	return nil, c.err
}

// TestC9PortMetricsQueryBounded: one request per refresh with a selector
// built only from validated addresses and integer ifIndex values.
func TestC9PortMetricsQueryBounded(t *testing.T) {
	r := &countingReader{}
	subjects := []PortSubject{{Key: "a", Target: "10.0.0.1", IfIndex: "5"}, {Key: "b", Target: `10.0.0.1"}`, IfIndex: "6"}, {Key: "c", Target: "10.0.0.2", IfIndex: "x|.*"}}
	if _, err := ReadPortMetrics(context.Background(), r, subjects, time.Now()); err != nil || r.n != 1 {
		t.Fatalf("queries: %d %v", r.n, err)
	}
	if !strings.Contains(r.q, `job="infra-switch-ifmib"`) || strings.Contains(r.q, `"}`+"\"") || strings.Contains(r.q, "x|") || !strings.Contains(r.q, "[180s]") {
		t.Fatalf("selector: %s", r.q)
	}
	r2 := &countingReader{}
	if got, err := ReadPortMetrics(context.Background(), r2, []PortSubject{{Key: "z", Target: "fe80::1", IfIndex: "1"}}, time.Now()); err != nil || r2.n != 0 || len(got) != 0 {
		t.Fatalf("no valid subject must not query: %d %v", r2.n, err)
	}
}
