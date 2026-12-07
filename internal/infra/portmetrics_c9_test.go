package infra

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// portSeries builds one series of the switch ifmib job.
func portSeries(name, target, idx string, start time.Time, step time.Duration, vals ...float64) Series {
	s := Series{Labels: map[string]string{"__name__": name, "job": PortJob, "target_ip": target, "ifIndex": idx}}
	for i, v := range vals {
		s.Samples = append(s.Samples, Sample{At: start.Add(time.Duration(i) * step), V: v})
	}
	return s
}

func deref(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

// selectorReader runs every request through the selector-evaluating
// fakeReader (label matchers and range as Prometheus applies them) and
// records the requests; onQuery runs before the n-th request.
type selectorReader struct {
	fakeReader
	mu      sync.Mutex
	queries []string
	onQuery func(n int)
}

func (r *selectorReader) QueryRawSamples(ctx context.Context, q string, at time.Time) ([]prom.RawSeries, error) {
	r.mu.Lock()
	r.queries = append(r.queries, q)
	n, hook := len(r.queries), r.onQuery
	r.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return r.fakeReader.QueryRawSamples(ctx, q, at)
}

func (r *selectorReader) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queries)
}

func uptimeSeries(target string, boot time.Time, at ...time.Time) Series {
	s := Series{Labels: map[string]string{"__name__": "sysUpTime", "job": UptimeJob, "target_ip": target}}
	for _, t := range at {
		s.Samples = append(s.Samples, Sample{At: t, V: float64(t.Sub(boot) / (10 * time.Millisecond))})
	}
	return s
}

// rebooted is one sysUpTime series: the old boot at before, the new boot
// (at reboot) at after.
func rebooted(target string, boot, reboot, before, after time.Time) Series {
	s := uptimeSeries(target, boot, before)
	s.Samples = append(s.Samples, uptimeSeries(target, reboot, after).Samples...)
	return s
}

func portUp(target string, start time.Time, step time.Duration, n int) Series {
	s := Series{Labels: map[string]string{"__name__": "up", "job": PortJob, "target_ip": target}}
	for i := 0; i < n; i++ {
		s.Samples = append(s.Samples, Sample{At: start.Add(time.Duration(i) * step), V: 1})
	}
	return s
}

func ramp(n int, base, per float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = base + per*float64(i)
	}
	return out
}

// C-R01: any port's values come only from samples attributable to that
// port of that Workspace in the current segment of its binding (B0/B2
// windows): an address reused by another event, an ifIndex re-assigned to
// another port, a fast reboot or a binding changed during the request
// never lends a sample; continuity is confirmed only with discontinuity,
// scrape and boot evidence; capacity comes from the current ifHighSpeed.
func TestCR01PortMetricsAttribution(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC)
	const n = 11
	step := 15 * time.Second
	start := now.Add(-time.Duration(n-1) * step)
	boot := now.Add(-24 * time.Hour)

	s := testutil.Store(t)
	for _, ws := range []string{"ws-a", "ws-b", "ws-off"} {
		testutil.Workspace(t, s, ws)
	}
	db := b0{t, s}
	db.exec(`UPDATE workspaces SET status='inactive' WHERE id='ws-off'`)
	dev := func(ws, id, addr string, from, to time.Time) {
		db.device(ws, id, "verified", "active")
		db.address(ws, id, addr, from, to)
	}
	port := func(ws, d, p string, idx int, epoch string, from, to time.Time) {
		db.port(ws, d, d+"."+p, "present")
		db.index(ws, d, d+"."+p, idx, epoch, from, to)
	}
	// sw1: steady port p5 with capacity; p6 counter cleared; ifIndex 7
	// re-assigned from p7 to p7b 115 s ago.
	dev("ws-a", "sw1", "10.0.0.1", epoch0, time.Time{})
	port("ws-a", "sw1", "p5", 5, "b1", epoch0, time.Time{})
	port("ws-a", "sw1", "p6", 6, "b1", epoch0, time.Time{})
	reassign := now.Add(-115 * time.Second)
	port("ws-a", "sw1", "p7", 7, "b1", epoch0, reassign)
	port("ws-a", "sw1", "p7b", 7, "b1", reassign, time.Time{})
	// sw2: no sysUpTime at all (continuity cannot be confirmed).
	dev("ws-a", "sw2", "10.0.0.2", epoch0, time.Time{})
	port("ws-a", "sw2", "p1", 1, "b1", epoch0, time.Time{})
	// sw3: fast reboot 115 s ago: no failed scrape, discontinuity stays 0,
	// the counter restarts ABOVE its previous value; only sysUpTime shows
	// the boot.
	dev("ws-a", "sw3", "10.0.0.3", epoch0, time.Time{})
	port("ws-a", "sw3", "p1", 1, "b1", epoch0, time.Time{})
	// Address reuse: ws-b's device held 10.0.0.9 until 50 s ago, ws-a's
	// device since then (another event on the same address).
	handover := now.Add(-50 * time.Second)
	dev("ws-b", "old", "10.0.0.9", epoch0, handover)
	port("ws-b", "old", "q1", 1, "b1", epoch0, time.Time{})
	dev("ws-a", "sw9", "10.0.0.9", handover, time.Time{})
	port("ws-a", "sw9", "p1", 1, "b1", handover, time.Time{})
	// Overlap: both Workspaces' devices hold 10.0.0.8 at once.
	dev("ws-a", "both", "10.0.0.8", epoch0, time.Time{})
	port("ws-a", "both", "p1", 1, "b1", epoch0, time.Time{})
	dev("ws-b", "both", "10.0.0.8", epoch0, time.Time{})
	// sw4: stale samples; ws-off: inactive Workspace.
	dev("ws-a", "sw4", "10.0.0.4", epoch0, time.Time{})
	port("ws-a", "sw4", "p1", 1, "b1", epoch0, time.Time{})
	dev("ws-off", "sw", "10.0.0.5", epoch0, time.Time{})
	port("ws-off", "sw", "p1", 1, "b1", epoch0, time.Time{})

	c := func(v float64) []float64 { return ramp(n, v, 0) }
	series := []Series{
		// p5: 1000 octets/s in (8000 bps), 2000 out; 3 errors per 15 s.
		portSeries("ifHCInOctets", "10.0.0.1", "5", start, step, ramp(n, 1e6, 15000)...),
		portSeries("ifHCOutOctets", "10.0.0.1", "5", start, step, ramp(n, 1e6, 30000)...),
		portSeries("ifInErrors", "10.0.0.1", "5", start, step, ramp(n, 100, 3)...),
		portSeries("ifOutErrors", "10.0.0.1", "5", start, step, c(0)...),
		portSeries("ifInDiscards", "10.0.0.1", "5", start, step, c(7)...),
		portSeries("ifOutDiscards", "10.0.0.1", "5", start, step, c(7)...),
		portSeries("ifOperStatus", "10.0.0.1", "5", start, step, c(1)...),
		portSeries("ifHighSpeed", "10.0.0.1", "5", start, step, c(1000)...),
		portSeries("ifCounterDiscontinuityTime", "10.0.0.1", "5", start, step, c(0)...),
		// p6: in counter cleared in the window, out keeps counting.
		portSeries("ifHCInOctets", "10.0.0.1", "6", start, step, 5e9, 5.0001e9, 5.0002e9, 5.0003e9, 5.0004e9, 5.0005e9, 5.0006e9, 5.0007e9, 5.0008e9, 10, 20),
		portSeries("ifHCOutOctets", "10.0.0.1", "6", start, step, ramp(n, 100, 150)...),
		portSeries("ifCounterDiscontinuityTime", "10.0.0.1", "6", start, step, c(0)...),
		portSeries("ifOperStatus", "10.0.0.1", "6", start, step, c(2)...),
		// ifIndex 7: p7's heavy traffic before the re-assignment, p7b's
		// counter (80 bps) after it.
		portSeries("ifHCInOctets", "10.0.0.1", "7", start, step, 1e9, 2e9, 3e9, 1000, 1150, 1300, 1450, 1600, 1750, 1900, 2050),
		portSeries("ifCounterDiscontinuityTime", "10.0.0.1", "7", start, step, c(0)...),
		portUp("10.0.0.1", start, step, n),
		uptimeSeries("10.0.0.1", boot, now.Add(-10*time.Minute), now),
		// sw2: no sysUpTime.
		portSeries("ifHCInOctets", "10.0.0.2", "1", start, step, ramp(n, 0, 150)...),
		portSeries("ifCounterDiscontinuityTime", "10.0.0.2", "1", start, step, c(0)...),
		portUp("10.0.0.2", start, step, n),
		// sw3: reboot 115 s ago, counter restarts higher (80 bps after).
		portSeries("ifHCInOctets", "10.0.0.3", "1", start, step, 1000, 1150, 1300, 9e12, 9e12+150, 9e12+300, 9e12+450, 9e12+600, 9e12+750, 9e12+900, 9e12+1050),
		portSeries("ifCounterDiscontinuityTime", "10.0.0.3", "1", start, step, c(0)...),
		portUp("10.0.0.3", start, step, n),
		rebooted("10.0.0.3", boot, now.Add(-115*time.Second), now.Add(-10*time.Minute), now),
		// 10.0.0.9: one continuous series across the hand-over (Prometheus
		// cannot tell the devices apart): 9e9 per step, then 150 per step.
		portSeries("ifHCInOctets", "10.0.0.9", "1", start, step, 0, 9e9, 18e9, 27e9, 36e9, 45e9, 54e9, 54e9+150, 54e9+300, 54e9+450, 54e9+600),
		portSeries("ifCounterDiscontinuityTime", "10.0.0.9", "1", start, step, c(0)...),
		portUp("10.0.0.9", start, step, n),
		uptimeSeries("10.0.0.9", boot, now.Add(-10*time.Minute), now),
		portSeries("ifHCInOctets", "10.0.0.8", "1", start, step, ramp(n, 0, 9e9)...),
		portUp("10.0.0.8", start, step, n),
		// sw4: older than the max age.
		portSeries("ifHCInOctets", "10.0.0.4", "1", start.Add(-2*time.Minute), step, ramp(n, 0, 100)...),
		portSeries("ifOperStatus", "10.0.0.4", "1", start.Add(-2*time.Minute), step, c(1)...),
		portUp("10.0.0.4", start.Add(-2*time.Minute), step, n),
		portSeries("ifHCInOctets", "10.0.0.5", "1", start, step, ramp(n, 0, 150)...),
		portUp("10.0.0.5", start, step, n),
	}
	rd := &selectorReader{fakeReader: fakeReader{series: series}}
	pr := PortReader{Reader: rd, Attributor: StoreAttributor{Store: s}}
	sub := func(d, p, addr string, idx int) PortSubject {
		return PortSubject{Key: d + "|" + p, DeviceID: d, PortID: d + "." + p, Address: addr, IfIndex: idx}
	}
	subjects := []PortSubject{
		sub("sw1", "p5", "10.0.0.1", 5), sub("sw1", "p6", "10.0.0.1", 6), sub("sw1", "p7b", "10.0.0.1", 7), sub("sw1", "p7", "10.0.0.1", 7),
		sub("sw2", "p1", "10.0.0.2", 1), sub("sw3", "p1", "10.0.0.3", 1), sub("sw9", "p1", "10.0.0.9", 1),
		sub("both", "p1", "10.0.0.8", 1), sub("sw4", "p1", "10.0.0.4", 1), sub("sw1", "p99", "10.0.0.1", 99),
	}
	got, err := pr.Read(context.Background(), "ws-a", subjects, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(subjects) {
		t.Fatalf("every subject gets an entry: %d", len(got))
	}
	if q := rd.count(); q != 3 {
		t.Fatalf("bounded batch requests: %d %v", q, rd.queries)
	}
	near := func(v *float64, want float64) bool { return v != nil && *v > want*0.999 && *v < want*1.001 }

	p5 := got["sw1|p5"]
	if p5.Status != "up" || p5.Validity != "valid" || p5.Continuity != "confirmed" || p5.Binding != "bound" || p5.IfIndex != 5 || p5.Epoch != "b1" {
		t.Fatalf("p5: %+v", p5)
	}
	if !near(p5.InBPS, 8000) || !near(p5.OutBPS, 16000) || !near(p5.InErrors, 0.2) || p5.OutErrors == nil || *p5.OutErrors != 0 || p5.InDiscards == nil || *p5.InDiscards != 0 {
		t.Fatalf("p5 rates: in %v out %v err %v", deref(p5.InBPS), deref(p5.OutBPS), deref(p5.InErrors))
	}
	if !near(p5.CapacityBPS, 1e9) || !near(p5.InUtilization, 8e-6) || !near(p5.OutUtilization, 16e-6) {
		t.Fatalf("p5 capacity: %v %v %v", deref(p5.CapacityBPS), deref(p5.InUtilization), deref(p5.OutUtilization))
	}
	if p5.FieldSampledAt["in_bps"] != stamp(now) || p5.FieldSampledAt["status"] != stamp(now) || p5.FieldSampledAt["in_errors_per_s"] != stamp(now) ||
		p5.ValidUntil == nil || *p5.ValidUntil != stamp(now.Add(PortMaxAge)) {
		t.Fatalf("p5 sample times / validity: %v %v", p5.FieldSampledAt, p5.ValidUntil)
	}

	p6 := got["sw1|p6"]
	if p6.Status != "down" || p6.InBPS != nil || p6.Reasons["in_bps"] != "reset" || !near(p6.OutBPS, 80) || p6.Validity != "partial" {
		t.Fatalf("p6 counter reset: in %v out %v %+v", deref(p6.InBPS), deref(p6.OutBPS), p6.Reasons)
	}
	if p6.CapacityBPS != nil || p6.Reasons["capacity_bps"] != "capacity_unknown" || p6.OutUtilization != nil {
		t.Fatalf("p6 capacity must be unknown without ifHighSpeed: %+v", p6)
	}

	// ifIndex 7 re-assigned: the new port gets only its own samples; the
	// old port (as a stale topology still names it) gets nothing.
	if p7b := got["sw1|p7b"]; !near(p7b.InBPS, 80) || p7b.Binding != "bound" {
		t.Fatalf("p7b after re-assignment: %v %+v", deref(p7b.InBPS), p7b)
	}
	if p7 := got["sw1|p7"]; p7.InBPS != nil || p7.Reasons["binding"] == "" {
		t.Fatalf("p7 (old port on a re-assigned ifIndex): %v %+v", deref(p7.InBPS), p7.Reasons)
	}
	// No boot evidence: a rate, never "confirmed".
	if sw2 := got["sw2|p1"]; !near(sw2.InBPS, 80) || sw2.Continuity != "unverified" {
		t.Fatalf("sw2 without sysUpTime: %v %q", deref(sw2.InBPS), sw2.Continuity)
	}
	// Fast reboot: the pre-boot samples never pair with the post-boot ones
	// (the restart above the old value is not traffic).
	if sw3 := got["sw3|p1"]; !near(sw3.InBPS, 80) || sw3.Continuity != "confirmed" {
		t.Fatalf("sw3 after a fast reboot: %v %q %+v", deref(sw3.InBPS), sw3.Continuity, sw3.Reasons)
	}
	// Address reuse: the 9e9-per-step samples of ws-b's device never
	// become ws-a's rate (no pair crosses the hand-over).
	if sw9 := got["sw9|p1"]; !near(sw9.InBPS, 80) {
		t.Fatalf("sw9 after the address hand-over: %v %+v", deref(sw9.InBPS), sw9.Reasons)
	}
	if bo := got["both|p1"]; bo.InBPS != nil || bo.Reasons["binding"] == "" {
		t.Fatalf("an address held by two Workspaces: %v %+v", deref(bo.InBPS), bo.Reasons)
	}
	if sw4 := got["sw4|p1"]; sw4.InBPS != nil || sw4.Validity != "stale" || sw4.ValidUntil != nil {
		t.Fatalf("stale port: %+v", sw4)
	}
	if np := got["sw1|p99"]; np.InBPS != nil || np.Reasons["binding"] == "" {
		t.Fatalf("unmapped ifIndex: %+v", np)
	}

	// ws-b: its old device on the reused address gets nothing now.
	gotB, err := pr.Read(context.Background(), "ws-b", []PortSubject{sub("old", "q1", "10.0.0.9", 1)}, now)
	if err != nil {
		t.Fatal(err)
	}
	if v := gotB["old|q1"]; v.InBPS != nil || v.Reasons["binding"] == "" {
		t.Fatalf("ws-b must not read ws-a's current samples: %+v", v)
	}
	// Inactive Workspace: nothing is bound, nothing is requested.
	before := rd.count()
	gotOff, err := pr.Read(context.Background(), "ws-off", []PortSubject{sub("sw", "p1", "10.0.0.5", 1)}, now)
	if err != nil || gotOff["sw|p1"].Reasons["binding"] != "binding_inactive_ws" || rd.count() != before {
		t.Fatalf("inactive Workspace: %+v %v requests %d", gotOff, err, rd.count()-before)
	}

	// A binding that changes while the requests run is not current.
	rd.onQuery = func(k int) {
		if k == before+1 {
			db.exec(`UPDATE port_index_map SET valid_to=? WHERE workspace_id='ws-a' AND port_id='sw1.p5'`, ts(now.Add(-time.Second)))
		}
	}
	gotChg, err := pr.Read(context.Background(), "ws-a", []PortSubject{sub("sw1", "p5", "10.0.0.1", 5)}, now)
	rd.onQuery = nil
	if err != nil || gotChg["sw1|p5"].InBPS != nil || gotChg["sw1|p5"].Reasons["binding"] != "binding_changed" {
		t.Fatalf("binding changed during the request: %+v %v", gotChg["sw1|p5"], err)
	}
}

// failingAttributor fails every read.
type failingAttributor struct{}

func (failingAttributor) Resolve(context.Context, string, []Subject, []string, time.Time, time.Time) (Bindings, error) {
	return Bindings{}, sql.ErrConnDone
}

// C-R01: the per-refresh budget keeps a stable selection and states the
// rest; selectors carry only validated addresses and integer ifIndex
// values; a failed binding read is an error, never a value.
func TestCR01PortMetricsBudgetAndFailures(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC)
	var subjects []PortSubject
	for _, k := range []string{"d|4", "a|1", "c|3", "b|2"} {
		subjects = append(subjects, PortSubject{Key: k, DeviceID: k[:1], PortID: k[2:], Address: "10.0.0.1", IfIndex: 1})
	}
	kept, over := SelectPortSubjects(subjects, 2)
	if len(kept) != 2 || kept[0].Key != "a|1" || kept[1].Key != "b|2" || len(over) != 2 || over[0].Key != "c|3" {
		t.Fatalf("stable budget selection: %+v %+v", kept, over)
	}
	rd := &selectorReader{}
	got, err := PortReader{Reader: rd, Attributor: failingAttributor{}, Budget: 2}.Read(context.Background(), "ws", subjects, now)
	if err == nil || !strings.Contains(err.Error(), ErrPortBindingRead.Error()) || rd.count() != 0 {
		t.Fatalf("binding read failure must be an error before any request: %v %v %d", got, err, rd.count())
	}
	got, err = PortReader{Reader: rd, Budget: 2}.Read(context.Background(), "ws", subjects, now)
	if err != nil || got["c|3"].Reasons["budget"] != "port_budget_exceeded" || got["d|4"].Reasons["budget"] != "port_budget_exceeded" ||
		got["a|1"].Reasons["binding"] != "attribution_unavailable" || rd.count() != 0 {
		t.Fatalf("budget / no attributor: %+v %v", got, err)
	}
	qs := PortMetricsQueries([]string{"10.0.0.1", `10.0.0.1"}`, "fe80::1"}, []int{5, 0, -1, 6})
	if len(qs) != 3 {
		t.Fatalf("queries: %v", qs)
	}
	if !strings.Contains(qs[0], `job="infra-switch-ifmib"`) || strings.Contains(qs[0], "fe80") || strings.Count(qs[0], `0\\.1`) != 1 ||
		!strings.Contains(qs[0], "[180s]") || !strings.Contains(qs[2], `job="infra-switch-snmp"`) {
		t.Fatalf("selectors: %v", qs)
	}
	if PortMetricsQueries([]string{"fe80::1"}, []int{1}) != nil {
		t.Fatal("no valid target must not query")
	}
}
