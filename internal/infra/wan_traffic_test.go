package infra

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

func counterSeries(metric, target string, ifIndex int, samples []Sample) Series {
	return Series{Labels: map[string]string{"__name__": metric, "job": WANJob, "instance": target, "ifIndex": strconv.Itoa(ifIndex)},
		Samples: samples}
}

// mbps generates a counter growing at m Mbit/s.
func mbpsCounter(m float64, from, to time.Time) []Sample {
	return gen(from, to, 10*time.Second, func(at time.Time) (float64, bool) { return 1e9 + at.Sub(t0).Seconds()*m*125000, true })
}

func wanFixture() ([]Line, []Series) {
	cfg := baseConfig()
	cfg.ISP.Capacity = []CapacityFile{{ISP: "电信", DownMbps: fp(100), UpMbps: fp(20), Source: "contract"}}
	inv := discover(Inventory{}, "192.0.2.1", end.Add(-time.Hour), true, nil, "", dline("192.0.2.1", 1, "电信", "100.64.1.2", "100.64.1.1"),
		dline("192.0.2.1", 2, "联通", "100.65.1.2", "100.65.1.1"))
	inv = discover(inv, "192.0.2.11", end.Add(-time.Hour), true, nil, "", dline("192.0.2.11", 5, "电信", "100.64.1.2", "100.64.1.1"))
	inv = Reconcile(cfg, inv, end.Add(-time.Hour))
	from := end.Add(-20 * time.Minute)
	series := []Series{
		counterSeries("ifHCInOctets", "192.0.2.1", 1, mbpsCounter(50, from, end)),
		counterSeries("ifHCOutOctets", "192.0.2.1", 1, mbpsCounter(10, from, end)),
		counterSeries("ifHCInOctets", "192.0.2.1", 2, mbpsCounter(30, from, end)),
		counterSeries("ifHCOutOctets", "192.0.2.1", 2, mbpsCounter(5, from, end)),
		// The member view of 电信 carries the same traffic.
		counterSeries("ifHCInOctets", "192.0.2.11", 5, mbpsCounter(50, from, end)),
		counterSeries("ifHCOutOctets", "192.0.2.11", 5, mbpsCounter(10, from, end)),
		// Cross-product series of the regex selector that no line owns.
		counterSeries("ifHCInOctets", "192.0.2.1", 5, mbpsCounter(999, from, end)),
	}
	return inv.Lines, series
}

func near(p *float64, want float64) bool {
	return p != nil && math.Abs(*p-want) < 1e-6*math.Max(1, want)
}

func TestWANNoDoubleCountAndUtilization(t *testing.T) {
	lines, series := wanFixture()
	res := ComputeWAN(lines, series, "", 10*time.Second, end, end)
	if !res.Total.Complete || !near(res.Total.InBPS, 80e6) || !near(res.Total.OutBPS, 15e6) || res.Total.CountedLines != 2 {
		t.Fatalf("total %+v", res.Total)
	}
	for _, p := range res.Total.InPoints[len(res.Total.InPoints)-5:] {
		if !near(p.BPS, 80e6) {
			t.Fatalf("trend total %v", p)
		}
	}
	for _, l := range res.Lines {
		switch l.ID {
		case "wan:192.0.2.1#1":
			if !near(l.InUtilization, 0.5) || !near(l.OutUtilization, 0.5) || l.Quality != "ok" {
				t.Fatalf("utilization: %+v", l)
			}
		case "wan:192.0.2.1#2":
			if l.InUtilization != nil || l.UtilizationReason != "capacity_unknown" || !near(l.In.BPS, 30e6) {
				t.Fatalf("unknown capacity keeps traffic: %+v", l)
			}
		case "wan:192.0.2.11#5":
			if l.Counted() || !near(l.In.BPS, 50e6) {
				t.Fatalf("member line: %+v", l)
			}
		}
	}
}

func TestWANDuplicateSeriesAndPartialTotal(t *testing.T) {
	lines, series := wanFixture()
	series = append(series, counterSeries("ifHCInOctets", "192.0.2.1", 2, mbpsCounter(30, end.Add(-20*time.Minute), end)))
	res := ComputeWAN(lines, series, "", 10*time.Second, end, end)
	for _, l := range res.Lines {
		if l.ID == "wan:192.0.2.1#2" && (l.Quality != "duplicate_series" || l.In.BPS != nil) {
			t.Fatalf("duplicate: %+v", l)
		}
	}
	if res.Total.Complete || res.Total.InBPS != nil || res.Total.ValidLines != 1 {
		t.Fatalf("a partial sum is shown as the total: %+v", res.Total)
	}
	// A source error: every line unknown, nothing is zero.
	res = ComputeWAN(lines, nil, "timeout", 10*time.Second, end, end)
	for _, l := range res.Lines {
		if l.Quality != "source_error" || l.In.BPS != nil || len(l.In.Points) != 31 {
			t.Fatalf("source error: %+v", l)
		}
	}
	if res.Total.InBPS != nil || res.Total.InPoints[30].BPS != nil {
		t.Fatal("total during a source error")
	}
}

func TestWANGenerationAttribution(t *testing.T) {
	lines, series := wanFixture()
	// The line's current generation started 5 minutes ago (port changed):
	// earlier points belong to the previous port.
	lines[0].ValidFrom = stamp(end.Add(-5 * time.Minute))
	res := ComputeWAN(lines, series, "", 10*time.Second, end, end)
	l := res.Lines[0]
	for _, p := range l.In.Points {
		if parseStamp(p.T).Before(end.Add(-4*time.Minute)) && p.BPS != nil {
			t.Fatalf("point before the generation: %s", p.T)
		}
	}
	if !near(l.In.BPS, 50e6) {
		t.Fatalf("current: %+v", l.In)
	}
}

func TestWANQueryIsBoundedAndExact(t *testing.T) {
	lines, _ := wanFixture()
	q, ok := WANQuery(lines)
	if !ok || strings.Count(q.PromQL, "{") != 1 || !strings.Contains(q.PromQL, `job="firewall-snmp"`) || !strings.HasSuffix(q.PromQL, "[960s]") {
		t.Fatalf("query %s", q.PromQL)
	}
	if _, ok := WANQuery([]Line{{ID: "manual:x", State: LineUnbound}}); ok {
		t.Fatal("query for an unbound line")
	}
}
