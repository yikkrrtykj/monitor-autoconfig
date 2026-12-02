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

// wanBind binds every line with a target to an open segment of its port.
func wanBind(lines []Line) Bindings {
	b := bindings()
	for _, l := range lines {
		if l.MetricTarget != "" {
			b = b.with(l.ID, seg("dev:"+l.MetricTarget, "port:"+l.ID, l.MetricIfIndex))
		}
	}
	return b
}

// evidenceSeries returns up / ifCounterDiscontinuityTime / sysUpTime for
// one WAN interface (continuity evidence), with the boot at bootAt.
func evidenceSeries(target string, ifIndex int, from, to, bootAt time.Time) []Series {
	up := Series{Labels: map[string]string{"__name__": "up", "job": WANJob, "instance": target}, Samples: constant(1, from, to)}
	disc := counterSeries("ifCounterDiscontinuityTime", target, ifIndex, constant(0, from, to))
	var upt []Sample
	for at := from; !at.After(to); at = at.Add(10 * time.Minute) {
		upt = append(upt, Sample{At: at, V: at.Sub(bootAt).Seconds() * 100})
	}
	return []Series{up, disc, {Labels: map[string]string{"__name__": "sysUpTime", "job": WANUptimeJob, "target_ip": target}, Samples: upt}}
}

func near(p *float64, want float64) bool {
	return p != nil && math.Abs(*p-want) < 1e-6*math.Max(1, want)
}

func TestWANNoDoubleCountAndUtilization(t *testing.T) {
	lines, series := wanFixture()
	res := ComputeWAN(lines, series, "", wanBind(lines), 10*time.Second, end, end)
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
	res := ComputeWAN(lines, series, "", wanBind(lines), 10*time.Second, end, end)
	for _, l := range res.Lines {
		if l.ID == "wan:192.0.2.1#2" && (l.Quality != "duplicate_series" || l.In.BPS != nil) {
			t.Fatalf("duplicate: %+v", l)
		}
	}
	if res.Total.Complete || res.Total.InBPS != nil || res.Total.ValidLines != 1 {
		t.Fatalf("a partial sum is shown as the total: %+v", res.Total)
	}
	// A source error: every line unknown, nothing is zero.
	res = ComputeWAN(lines, nil, "timeout", wanBind(lines), 10*time.Second, end, end)
	for _, l := range res.Lines {
		if l.Quality != "source_error" || l.In.BPS != nil || len(l.In.Points) != 31 {
			t.Fatalf("source error: %+v", l)
		}
	}
	if res.Total.InBPS != nil || res.Total.InPoints[30].BPS != nil {
		t.Fatal("total during a source error")
	}
}

// B2-R01 / R02: samples are attributed per segment; current value, trend
// and total follow the same rule.
func TestWANSegmentAttributionAndReplacement(t *testing.T) {
	lines, series := wanFixture()
	// R02-a: the device behind the line was replaced 30 s ago. The 1 m
	// window of the current value still spans the old device's samples:
	// no current rate, and the trend never mixes the two.
	repl := end.Add(-30 * time.Second)
	old, cur := seg("dev-old", "port-a", 1), seg("dev-new", "port-b", 1)
	old.To, cur.From = repl, repl
	b := wanBind(lines).with(lines[0].ID, old, cur)
	res := ComputeWAN(lines, series, "", b, 10*time.Second, end, end)
	l := res.Lines[0]
	if l.In.BPS != nil || l.DeviceID != "dev-new" || l.PortID != "port-b" {
		t.Fatalf("R02-a current spans the old device: %+v", l.In)
	}
	for _, p := range l.In.Points {
		at := parseStamp(p.T)
		if p.BPS != nil && at.After(repl.Add(-time.Second)) && at.Before(repl.Add(time.Minute)) {
			t.Fatalf("trend point spanning the replacement at %s", p.T)
		}
	}
	if res.Total.Complete || res.Total.InBPS != nil || res.Total.InPoints[30].BPS != nil {
		t.Fatalf("total uses the line: %+v", res.Total)
	}
	// One minute later the new device alone fills the window.
	at := end.Add(70 * time.Second)
	more := append([]Series{}, series...)
	for i := range more {
		more[i].Samples = mbpsCounter(map[int]float64{0: 50, 1: 10, 2: 30, 3: 5, 4: 50, 5: 10, 6: 999}[i], end.Add(-20*time.Minute), at)
	}
	if l := ComputeWAN(lines, more, "", b, 10*time.Second, at, at).Lines[0]; !near(l.In.BPS, 50e6) {
		t.Fatalf("new device: %+v", l.In)
	}
	// Another holder of the address (another Workspace's device) until 10
	// minutes ago: its samples are never this line's.
	other := wanBind(lines)
	bb := other.By[lines[0].ID]
	bb.Others = []Interval{{From: epoch0, To: end.Add(-10 * time.Minute)}}
	other.By[lines[0].ID] = bb
	l = ComputeWAN(lines, series, "", other, 10*time.Second, end, end).Lines[0]
	for _, p := range l.In.Points {
		if parseStamp(p.T).Before(end.Add(-9*time.Minute)) && p.BPS != nil {
			t.Fatalf("point of the other holder at %s", p.T)
		}
	}
	if !near(l.In.BPS, 50e6) {
		t.Fatalf("current after the other holder: %+v", l.In)
	}
	// No trusted binding (unbound, untrusted, changed during the query):
	// no rate, the line says why, the total is not complete.
	for _, st := range []string{BindingUnbound, BindingUntrusted, BindingChanged, BindingNoPort} {
		res := ComputeWAN(lines, series, "", wanBind(lines).state(lines[0].ID, st), 10*time.Second, end, end)
		if l := res.Lines[0]; l.In.BPS != nil || l.Quality != "no_device_binding" || l.Binding != st || res.Total.Complete {
			t.Fatalf("%s: %+v", st, l)
		}
	}
	// The inventory names another device than the trusted binding.
	lines[0].DeviceID = "dev-x"
	if l := ComputeWAN(lines, series, "", wanBind(lines), 10*time.Second, end, end).Lines[0]; l.Quality != "binding_mismatch" || l.In.BPS != nil {
		t.Fatalf("mismatch: %+v", l)
	}
	// An inactive Workspace binds nothing.
	inactive := wanBind(lines)
	inactive.Active = false
	if l := ComputeWAN(lines, series, "", inactive, 10*time.Second, end, end).Lines[1]; l.Quality != "workspace_inactive" || l.In.BPS != nil {
		t.Fatalf("inactive: %+v", l)
	}
}

// B2-R02: a reboot whose counter restarts above its previous value is a
// break when the discontinuity time or the boot instant changes; without
// that evidence the rate is stated with continuity unverified.
func TestWANRebootContinuity(t *testing.T) {
	lines, _ := wanFixture()
	lines = lines[:1]
	from := end.Add(-20 * time.Minute)
	reboot := end.Add(-5 * time.Minute)
	// Counter jumps up by 3e10 at the reboot (restart above the old value).
	in := gen(from, end, 10*time.Second, func(at time.Time) (float64, bool) {
		v := 1e9 + at.Sub(t0).Seconds()*50*125000
		if !at.Before(reboot) {
			v += 3e10
		}
		return v, true
	})
	out := mbpsCounter(10, from, end)
	base := []Series{counterSeries("ifHCInOctets", "192.0.2.1", 1, in), counterSeries("ifHCOutOctets", "192.0.2.1", 1, out)}
	// No evidence: the spike is read as traffic by a naive rate; here the
	// current value is valid but unverified.
	l := ComputeWAN(lines, base, "", wanBind(lines), 10*time.Second, end, end).Lines[0]
	if l.In.Continuity != "unverified" {
		t.Fatalf("no evidence: %+v", l.In)
	}
	// Boot evidence from sysUpTime (no discontinuity change): broken.
	ev := evidenceSeries("192.0.2.1", 1, from, end, reboot)
	ev[2].Samples = []Sample{{At: from, V: from.Sub(t0.Add(-time.Hour)).Seconds() * 100}, {At: end, V: end.Sub(reboot).Seconds() * 100}}
	l = ComputeWAN(lines, append(base, ev...), "", wanBind(lines), 10*time.Second, end, end).Lines[0]
	for _, p := range l.In.Points {
		if p.BPS != nil && *p.BPS > 60e6 {
			t.Fatalf("R02-b reboot read as traffic at %s: %v", p.T, *p.BPS)
		}
	}
	if !near(l.In.BPS, 50e6) || l.In.Continuity != "confirmed" || l.In.Steps["reboot"] != 1 {
		t.Fatalf("after reboot: %+v", l.In)
	}
	// Discontinuity time change alone also breaks.
	ev = evidenceSeries("192.0.2.1", 1, from, end, t0.Add(-time.Hour))
	ev[1].Samples = gen(from, end, 10*time.Second, func(at time.Time) (float64, bool) {
		return map[bool]float64{true: 0, false: 77}[at.Before(reboot)], true
	})
	l = ComputeWAN(lines, append(base, ev...), "", wanBind(lines), 10*time.Second, end, end).Lines[0]
	if l.In.Steps["reboot"] != 1 || !near(l.In.BPS, 50e6) {
		t.Fatalf("discontinuity: %+v", l.In)
	}
	// A failed scrape (up = 0) at a sample breaks it (V1 requires up).
	ev = evidenceSeries("192.0.2.1", 1, from, end, t0.Add(-time.Hour))
	ev[0].Samples[len(ev[0].Samples)-1].V = 0
	if l := ComputeWAN(lines, append(base, ev...), "", wanBind(lines), 10*time.Second, end, end).Lines[0]; l.In.BPS != nil {
		t.Fatalf("scrape down: %+v", l.In)
	}
	// Genuine zero with full evidence: valid 0, confirmed.
	flat := []Series{counterSeries("ifHCInOctets", "192.0.2.1", 1, constant(5e9, from, end)), counterSeries("ifHCOutOctets", "192.0.2.1", 1, constant(7e9, from, end))}
	res := ComputeWAN(lines, append(flat, evidenceSeries("192.0.2.1", 1, from, end, t0.Add(-time.Hour))...), "", wanBind(lines), 10*time.Second, end, end)
	if l := res.Lines[0]; l.In.BPS == nil || *l.In.BPS != 0 || l.In.Continuity != "confirmed" || res.Total.InBPS == nil || *res.Total.InBPS != 0 ||
		res.Total.Continuity != "confirmed" {
		t.Fatalf("genuine zero: %+v %+v", l.In, res.Total)
	}
}

func TestWANQueryIsBoundedAndExact(t *testing.T) {
	lines, _ := wanFixture()
	qs := WANQueries(lines)
	if len(qs) != 3 || !strings.Contains(qs[0].PromQL, `job="firewall-snmp"`) || !strings.HasSuffix(qs[0].PromQL, "[960s]") ||
		!strings.Contains(qs[0].PromQL, "ifCounterDiscontinuityTime") || !strings.Contains(qs[1].PromQL, `__name__=~"up"`) ||
		!strings.Contains(qs[2].PromQL, `job="infra-fw-snmp"`) || !strings.Contains(qs[2].PromQL, "sysUpTime") {
		t.Fatalf("queries %+v", qs)
	}
	for _, q := range qs {
		if strings.Count(q.PromQL, "{") != 1 {
			t.Fatalf("query %s", q.PromQL)
		}
	}
	if qs := WANQueries([]Line{{ID: "manual:x", State: LineUnbound}}); len(qs) != 0 {
		t.Fatal("query for an unbound line")
	}
}
