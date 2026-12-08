package infra

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// v1Rate evaluates the V1 bigscreen expression rate(x[1m])*8 in the
// isolated Prometheus itself (nil when the result is empty).
func v1Rate(t *testing.T, base, selector string, at time.Time) *float64 {
	t.Helper()
	q := url.Values{"query": {"rate(" + selector + "[1m])*8"}, "time": {strconv.FormatInt(at.Unix(), 10)}}
	resp, err := http.Get(base + "/api/v1/query?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Data struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Data.Result) != 1 {
		return nil
	}
	v, err := strconv.ParseFloat(body.Data.Result[0].Value[1].(string), 64)
	if err != nil {
		t.Fatal(err)
	}
	return &v
}

func pointAt(ps []Point, at time.Time) *float64 {
	for _, p := range ps {
		if p.T == stamp(at) {
			return p.BPS
		}
	}
	return nil
}

func fmtRate(v *float64) string {
	if v == nil {
		return "null"
	}
	return fmt.Sprintf("%.6g", *v)
}

// seedRealB0 seeds the B0 identity of the synthetic fixture: both
// Workspaces' devices, ports and ifIndex windows, and one address held by
// both Workspaces at once.
func seedRealB0(t *testing.T) StoreAttributor {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	testutil.Workspace(t, s, "ws-b")
	db := b0{t, s}
	dev := func(ws, id, addr string, ports map[int]string) {
		db.device(ws, id, "verified", "active")
		db.address(ws, id, addr, epoch0, time.Time{})
		for idx, name := range ports {
			p := fmt.Sprintf("%s-p%d", id, idx)
			db.port(ws, id, p, "present")
			db.index(ws, id, p, idx, "b1", epoch0, time.Time{})
			if name != "" {
				db.name(ws, p, name, epoch0, time.Time{})
			}
		}
	}
	dev("ws-a", "fw", "192.0.2.1", map[int]string{1: "", 2: "", 3: "", 4: "", 6: "", 12: "tunnel1"})
	dev("ws-a", "fw-a", "192.0.2.11", map[int]string{5: ""})
	dev("ws-a", "fw-b", "192.0.2.12", nil)
	dev("ws-a", "sw", "192.0.2.5", map[int]string{120: "Vl20"})
	dev("ws-a", "r7", "192.0.2.7", map[int]string{1: ""})
	dev("ws-a", "both", "192.0.2.8", map[int]string{1: ""})
	dev("ws-b", "fw", "198.51.100.1", map[int]string{1: ""})
	dev("ws-b", "both", "192.0.2.8", map[int]string{1: ""})
	return StoreAttributor{Store: s}
}

// TestRealPrometheusInfra runs the B2 refresher against a real, isolated
// Prometheus (tools/v2/infra_prometheus_isolated.sh, synthetic
// fixtures/v2/b2-infra/metrics.om). Skipped without
// MONITOR_V2_PROMETHEUS_URL; CI runs it for 2.53.1 and 3.5.0.
func TestRealPrometheusInfra(t *testing.T) {
	url := os.Getenv("MONITOR_V2_PROMETHEUS_URL")
	if url == "" {
		t.Skip("MONITOR_V2_PROMETHEUS_URL not set")
	}
	client, err := prom.NewClient(url, ClientLimits())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC)
	plan, err := ParseFile(strings.NewReader(`{"workspaces":[
	 {"workspace_id":"ws-a",
	  "isp":{"auto_discovery":false,"lines":[
	    {"name":"电信","metric_target":"192.0.2.1","metric_ifindex":1,"gateway":"100.64.1.1"},
	    {"name":"联通","metric_target":"192.0.2.1","metric_ifindex":2},
	    {"name":"dup","metric_target":"192.0.2.1","metric_ifindex":3},
	    {"name":"gap","metric_target":"192.0.2.1","metric_ifindex":4},
	    {"name":"big","metric_target":"192.0.2.1","metric_ifindex":6},
	    {"name":"reboot","metric_target":"192.0.2.7","metric_ifindex":1},
	    {"name":"shared","metric_target":"192.0.2.8","metric_ifindex":1}],
	   "capacity":[{"isp":"电信","down_mbps":100,"up_mbps":20,"source":"contract"}]},
	  "firewall":{"name":"fw","vip":"192.0.2.1","ha_mode":"active_standby","units":[{"name":"fw-a","address":"192.0.2.11"},{"name":"fw-b","address":"192.0.2.12"}]},
	  "tunnels":[{"name":"OB","target":"192.0.2.1","interface":"tunnel1"}],
	  "business_vlans":[{"name":"选手","purpose":"player","target":"192.0.2.5","vlan":20}],
	  "gateways":[{"name":"core","kind":"core","address":"192.0.2.50"}]},
	 {"workspace_id":"ws-b","isp":{"auto_discovery":false,"lines":[{"name":"B","metric_target":"198.51.100.1","metric_ifindex":1},
	   {"name":"shared","metric_target":"192.0.2.8","metric_ifindex":1}]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: client, Attributor: seedRealB0(t), Now: func() time.Time { return at }})
	rt.Apply(plan)
	for _, ws := range []string{"ws-a", "ws-b"} {
		if err := rt.Refresh(context.Background(), ws); err != nil {
			t.Fatal(err)
		}
	}
	va, _ := rt.Get("ws-a", true)
	a := va.Snapshot
	line := map[string]WANLine{}
	for _, l := range a.WAN.Lines {
		line[l.MetricTarget+"#"+strconv.Itoa(l.MetricIfIndex)] = l
	}
	check := func(cond bool, f string, args ...any) {
		t.Helper()
		if !cond {
			t.Errorf(f, args...)
		}
	}
	t.Logf("sources %+v", a.Sources)
	l1 := line["192.0.2.1#1"]
	if l1.In.SampleAt == nil {
		t.Fatalf("no WAN rate: %+v", a.Sources)
	}
	check(near(l1.In.BPS, 50e6) && near(l1.Out.BPS, 10e6) && near(l1.InUtilization, 0.5) && near(l1.OutUtilization, 0.5), "Counter64 line: %+v", l1)
	check(l1.Binding == BindingBound && l1.DeviceID == "fw" && l1.PortID == "fw-p1" && l1.In.Continuity == "confirmed", "attribution/continuity: %s %s %s %s",
		l1.Binding, l1.DeviceID, l1.PortID, l1.In.Continuity)
	// B2-R02: a fast reboot with the counter restarting higher is a break
	// (sysUpTime), never traffic; V1 rate() reads it as a spike.
	r7 := line["192.0.2.7#1"]
	for _, p := range r7.In.Points {
		check(p.BPS == nil || near(p.BPS, 20e6), "reboot spike %s %v", p.T, fmtRate(p.BPS))
	}
	check(near(r7.In.BPS, 20e6) && r7.In.Steps["reboot"] >= 1, "after reboot: %+v", r7.In)
	spikeAt := time.Date(2026, 11, 20, 10, 57, 30, 0, time.UTC)
	v1Spike := v1Rate(t, url, `ifHCInOctets{job="firewall-snmp",instance="192.0.2.7",ifIndex="1"}`, spikeAt)
	check(v1Spike != nil && *v1Spike > 1e9 && pointAt(r7.In.Points, spikeAt) == nil, "V1 spike %s / V2 %s", fmtRate(v1Spike), fmtRate(pointAt(r7.In.Points, spikeAt)))
	// B2-R01: an address held by both Workspaces is attributed to neither.
	shared := line["192.0.2.8#1"]
	check(shared.In.BPS == nil && shared.Quality == "no_device_binding", "shared address attributed in A: %s %s", shared.Quality, fmtRate(shared.In.BPS))
	// V1 comparison table (rate([1m])*8 evaluated by Prometheus vs V2).
	for _, c := range []struct {
		name, sel string
		l         WANLine
		at        time.Time
	}{
		{"constant", `ifHCInOctets{job="firewall-snmp",instance="192.0.2.1",ifIndex="1"}`, l1, at},
		{"constant_grid", `ifHCInOctets{job="firewall-snmp",instance="192.0.2.1",ifIndex="1"}`, l1, at.Add(-90 * time.Second)},
		{"reset", `ifHCInOctets{job="firewall-snmp",instance="192.0.2.1",ifIndex="2"}`, line["192.0.2.1#2"], time.Date(2026, 11, 20, 10, 55, 30, 0, time.UTC)},
		{"after_gap", `ifHCInOctets{job="firewall-snmp",instance="192.0.2.1",ifIndex="4"}`, line["192.0.2.1#4"], time.Date(2026, 11, 20, 10, 57, 0, 0, time.UTC)},
		{"in_gap", `ifHCInOctets{job="firewall-snmp",instance="192.0.2.1",ifIndex="4"}`, line["192.0.2.1#4"], time.Date(2026, 11, 20, 10, 53, 0, 0, time.UTC)},
		{"reboot_higher", `ifHCInOctets{job="firewall-snmp",instance="192.0.2.7",ifIndex="1"}`, r7, spikeAt},
	} {
		v2 := pointAt(c.l.In.Points, c.at)
		if c.at.Equal(at) {
			v2 = c.l.In.BPS
		}
		t.Logf("V1-vs-V2 %-14s at %s: V1 rate([1m])*8 = %s, V2 = %s", c.name, c.at.Format("15:04:05"), fmtRate(v1Rate(t, url, c.sel, c.at)), fmtRate(v2))
	}
	check(near(v1Rate(t, url, `ifHCInOctets{job="firewall-snmp",instance="192.0.2.1",ifIndex="1"}`, at), 50e6), "V1 constant rate differs")
	check(*l1.In.SampleAt == "2026-11-20T11:00:00.000000000Z", "sample time from the scrape, not evaluation: %v", *l1.In.SampleAt)
	l2 := line["192.0.2.1#2"]
	for _, p := range l2.In.Points {
		check(p.BPS == nil || near(p.BPS, 30e6), "reset spike %s %v", p.T, p.BPS)
	}
	check(near(l2.In.BPS, 30e6) && l2.In.Steps["reset"] == 1 && l2.In.Steps["undetermined"] == 0, "after reset: %v %v", fmtRate(l2.In.BPS), l2.In.Steps)
	check(line["192.0.2.1#3"].Quality == "duplicate_series", "duplicate: %s", line["192.0.2.1#3"].Quality)
	gapNull := 0
	for _, p := range line["192.0.2.1#4"].In.Points {
		ts := parseStamp(p.T)
		// Points whose whole 1 m window lies inside the 10:50:00..10:56:00
		// gap (V1 rate() is empty there too).
		if !ts.Before(at.Add(-9*time.Minute)) && !ts.After(at.Add(-4*time.Minute)) {
			check(p.BPS == nil, "gap filled at %s", p.T)
			gapNull++
		}
	}
	check(gapNull > 0, "no gap points examined")
	check(line["192.0.2.1#6"].In.BPS == nil && line["192.0.2.1#6"].In.Steps["invalid"] > 0, "beyond 2^53: %+v", line["192.0.2.1#6"].In)
	check(!a.WAN.Total.Complete && a.WAN.Total.InBPS == nil, "partial total shown: %+v", a.WAN.Total)
	check(a.HA.Status == "normal" && a.HA.Active == "fw-a", "ha %+v", a.HA)
	ob := a.RemoteOB.Items[0]
	check(near(ob.RX.BPS, 8e6) && ob.RX.Steps["reboot"] == 1 && ob.InterfaceStatus == "up" && ob.SAStatus == "unverified" && ob.RX.Continuity == "confirmed", "ob %+v", ob)
	for _, p := range ob.RX.Points {
		check(p.BPS == nil || near(p.BPS, 8e6), "ob spike %s", p.T)
	}
	svi := a.VLANs.Items[0]
	check(near(svi.RX.BPS, 100e6) && near(svi.TX.BPS, 60e6) && svi.Kind == "svi_l3" && svi.RX.Continuity == "unverified", "svi %+v", svi)
	var core, isp GatewayResult
	for _, g := range a.Gateways {
		switch g.Address {
		case "192.0.2.50":
			core = g
		case "100.64.1.1":
			isp = g
		}
	}
	check(core.Loss != nil && math.Abs(*core.Loss-0.1) < 0.02 && core.ValidSamples == 30 && core.RTTSamples == 27 && core.RTTStddevMs == nil && core.Quality == "unknown", "core icmp (27 RTTs < V1 minimum 30: STDDEV N/A) %+v", core)
	check(isp.State == "up" && near(isp.RTTms, 5) && isp.Origin == "isp_inventory", "isp icmp %+v", isp)
	check(a.Summary.ISPOnline == 1, "isp online %d", a.Summary.ISPOnline)
	vb, _ := rt.Get("ws-b", true)
	bl := map[string]WANLine{}
	for _, l := range vb.Snapshot.WAN.Lines {
		bl[l.ID] = l
	}
	check(near(bl["wan:198.51.100.1#1"].In.BPS, 999e6) && bl["wan:192.0.2.8#1"].In.BPS == nil, "ws-b lines: %s / shared %s",
		fmtRate(bl["wan:198.51.100.1#1"].In.BPS), fmtRate(bl["wan:192.0.2.8#1"].In.BPS))
	// Isolation: zero violations — no ws-b device or traffic in ws-a.
	violations := 0
	for _, l := range a.WAN.Lines {
		if l.MetricTarget == "198.51.100.1" || l.In.BPS != nil && *l.In.BPS > 900e6 || l.DeviceID != "" && l.MetricTarget == "192.0.2.8" {
			violations++
		}
	}
	for _, l := range vb.Snapshot.WAN.Lines {
		if strings.HasPrefix(l.MetricTarget, "192.0.2.") && l.In.BPS != nil {
			violations++
		}
	}
	check(violations == 0, "isolation violations: %d", violations)
	t.Logf("B2 real Prometheus isolation violations: %d", violations)
	for _, l := range a.WAN.Lines {
		check(l.MetricTarget != "198.51.100.1", "workspace B line in A")
		check(l.In.BPS == nil || *l.In.BPS < 900e6, "workspace B traffic in A: %s", l.ID)
	}
	red, _ := rt.Get("ws-a", false)
	check(red.AddressesRedacted && !strings.Contains(string(red.Body), "192.0.2.") && !strings.Contains(string(red.Body), "100.64.1.1"), "redacted view leaks an address")
	if out := os.Getenv("MONITOR_V2_B2_SAMPLE_OUT"); out != "" {
		if err := os.WriteFile(out, red.Body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("B2 real Prometheus: requests ws-a=%d ws-b=%d build_ms=%.1f", a.Requests, vb.Snapshot.Requests, a.BuildMillis)
}

// TestRealPrometheusPortMetrics runs the C-R01 Inspector port reader
// against the same isolated Prometheus (switch ports of the synthetic
// fixture): an address reused by another Workspace, an ifIndex re-assigned
// to another port and a fast reboot without a failed scrape never lend a
// sample to the current port; without sysUpTime the continuity is
// "unverified"; the capacity comes from ifHighSpeed.
func TestRealPrometheusPortMetrics(t *testing.T) {
	url := os.Getenv("MONITOR_V2_PROMETHEUS_URL")
	if url == "" {
		t.Skip("MONITOR_V2_PROMETHEUS_URL not set")
	}
	client, err := prom.NewClient(url, ClientLimits())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC)
	ev := time.Date(2026, 11, 20, 10, 58, 5, 0, time.UTC)
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	testutil.Workspace(t, s, "ws-b")
	db := b0{t, s}
	dev := func(ws, id, addr string, from, to time.Time) {
		db.device(ws, id, "verified", "active")
		db.address(ws, id, addr, from, to)
	}
	port := func(ws, d, p string, idx int, from, to time.Time) {
		db.port(ws, d, p, "present")
		db.index(ws, d, p, idx, "b1", from, to)
	}
	dev("ws-a", "s30", "192.0.2.30", epoch0, time.Time{})
	port("ws-a", "s30", "s30-p3", 3, epoch0, time.Time{})
	dev("ws-b", "s31b", "192.0.2.31", epoch0, ev)
	port("ws-b", "s31b", "s31b-p1", 1, epoch0, time.Time{})
	dev("ws-a", "s31", "192.0.2.31", ev, time.Time{})
	port("ws-a", "s31", "s31-p1", 1, ev, time.Time{})
	dev("ws-a", "s32", "192.0.2.32", epoch0, time.Time{})
	db.port("ws-a", "s32", "s32-x", "present")
	db.index("ws-a", "s32", "s32-x", 7, "b1", epoch0, ev)
	db.index("ws-a", "s32", "s32-x", 8, "b1", ev, time.Time{})
	port("ws-a", "s32", "s32-y", 7, ev, time.Time{})
	dev("ws-a", "s33", "192.0.2.33", epoch0, time.Time{})
	port("ws-a", "s33", "s33-p1", 1, epoch0, time.Time{})
	dev("ws-a", "s34", "192.0.2.34", epoch0, time.Time{})
	port("ws-a", "s34", "s34-p1", 1, epoch0, time.Time{})

	pr := PortReader{Reader: client, Attributor: StoreAttributor{Store: s}}
	sub := func(d, p, addr string, idx int) PortSubject {
		return PortSubject{Key: d + "|" + p, DeviceID: d, PortID: p, Address: addr, IfIndex: idx}
	}
	a, err := pr.Read(context.Background(), "ws-a", []PortSubject{
		sub("s30", "s30-p3", "192.0.2.30", 3), sub("s31", "s31-p1", "192.0.2.31", 1),
		sub("s32", "s32-y", "192.0.2.32", 7), sub("s32", "s32-x", "192.0.2.32", 8),
		sub("s33", "s33-p1", "192.0.2.33", 1), sub("s34", "s34-p1", "192.0.2.34", 1),
	}, at)
	if err != nil {
		t.Fatal(err)
	}
	b, err := pr.Read(context.Background(), "ws-b", []PortSubject{sub("s31b", "s31b-p1", "192.0.2.31", 1)}, at)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range a {
		t.Logf("ws-a %s in=%s out=%s cap=%s util=%s cont=%s validity=%s reasons=%v", k, fmtRate(v.InBPS), fmtRate(v.OutBPS), fmtRate(v.CapacityBPS), fmtRate(v.InUtilization), v.Continuity, v.Validity, v.Reasons)
	}
	t.Logf("ws-b s31b in=%s reasons=%v", fmtRate(b["s31b|s31b-p1"].InBPS), b["s31b|s31b-p1"].Reasons)
	near := func(v *float64, want float64) bool { return v != nil && math.Abs(*v-want) <= want*0.001 }

	p30 := a["s30|s30-p3"]
	if !near(p30.InBPS, 200e6) || !near(p30.OutBPS, 20e6) || !near(p30.InErrors, 3) || !near(p30.CapacityBPS, 1e9) ||
		!near(p30.InUtilization, 0.2) || p30.Continuity != "confirmed" || p30.Validity != "valid" || p30.Status != "up" {
		t.Fatalf("normal port: %+v", p30)
	}
	if v := a["s31|s31-p1"]; !near(v.InBPS, 10e6) {
		t.Fatalf("address reuse leaked the other Workspace's samples: %s %v", fmtRate(v.InBPS), v.Reasons)
	}
	if v := b["s31b|s31b-p1"]; v.InBPS != nil {
		t.Fatalf("the previous holder reads the new holder's samples: %s", fmtRate(v.InBPS))
	}
	if v := a["s32|s32-y"]; !near(v.InBPS, 10e6) {
		t.Fatalf("re-assigned ifIndex leaked the old port's samples: %s %v", fmtRate(v.InBPS), v.Reasons)
	}
	if v := a["s32|s32-x"]; !near(v.InBPS, 300e6) {
		t.Fatalf("moved port: %s %v", fmtRate(v.InBPS), v.Reasons)
	}
	if v := a["s33|s33-p1"]; !near(v.InBPS, 20e6) || v.Continuity != "confirmed" {
		t.Fatalf("fast reboot: %s %q %v", fmtRate(v.InBPS), v.Continuity, v.Reasons)
	}
	if v := a["s34|s34-p1"]; !near(v.InBPS, 50e6) || v.Continuity != "unverified" {
		t.Fatalf("no boot evidence: %s %q", fmtRate(v.InBPS), v.Continuity)
	}
}

// TestRealPrometheusWANHistory runs the WAN history read (D-F01) against
// the same isolated Prometheus: the strict rate query must drop the reset
// window that V1 rate() repairs into a value, keep the constant line, and
// never serve an address held by two Workspaces.
func TestRealPrometheusWANHistory(t *testing.T) {
	url := os.Getenv("MONITOR_V2_PROMETHEUS_URL")
	if url == "" {
		t.Skip("MONITOR_V2_PROMETHEUS_URL not set")
	}
	client, err := prom.NewClient(url, ClientLimits())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC)
	from := stamp(at.Add(-24 * time.Hour))
	line := func(ifIndex int, target, dev, port string) Line {
		return Line{ID: fmt.Sprintf("wan:%s#%d", target, ifIndex), Generation: 1, Name: fmt.Sprint(ifIndex), MetricTarget: target, MetricIfIndex: ifIndex,
			DeviceID: dev, PortID: port, Observation: ObservationLogical, State: LineCurrent, ValidFrom: from}
	}
	inv := Inventory{Lines: []Line{line(1, "192.0.2.1", "fw", "fw-p1"), line(2, "192.0.2.1", "fw", "fw-p2"), line(1, "192.0.2.8", "", "")}}
	rt := NewRuntime(Options{Store: memInventory{inv}, Attributor: seedRealB0(t), History: client})
	req := WANHistoryRequest{LineIDs: []string{"wan:192.0.2.1#1", "wan:192.0.2.1#2", "wan:192.0.2.8#1"}, Start: at.Add(-15 * time.Minute), End: at}
	raw, err := rt.WANHistory(context.Background(), "ws-a", req, true)
	if err != nil {
		t.Fatal(err)
	}
	res := decodeHistory(t, raw)
	byID := map[string]WANHistoryLine{}
	for _, l := range res.Lines {
		byID[l.ID] = l
	}
	l1, l2, shared := byID["wan:192.0.2.1#1"], byID["wan:192.0.2.1#2"], byID["wan:192.0.2.8#1"]
	if res.Partial || l1.InPoints < 50 {
		t.Fatalf("constant line: partial=%v in=%d gaps=%v err=%s", res.Partial, l1.InPoints, l1.Gaps, l1.Error)
	}
	for _, p := range l1.Points {
		if p.InBPS != nil && !near(p.InBPS, 50e6) || p.OutBPS != nil && !near(p.OutBPS, 10e6) {
			t.Fatalf("constant line point %s: %s / %s", p.T, fmtRate(p.InBPS), fmtRate(p.OutBPS))
		}
	}
	resetAt := time.Date(2026, 11, 20, 10, 55, 30, 0, time.UTC)
	v1 := v1Rate(t, url, `ifHCInOctets{job="firewall-snmp",instance="192.0.2.1",ifIndex="2"}`, resetAt)
	var atReset *float64
	for _, p := range l2.Points {
		if p.T == stamp(resetAt) {
			atReset = p.InBPS
		}
		if p.InBPS != nil && !near(p.InBPS, 30e6) {
			t.Fatalf("reset line point %s: %s", p.T, fmtRate(p.InBPS))
		}
	}
	if v1 == nil || near(v1, 30e6) || atReset != nil || l2.InPoints == 0 || l2.Gaps["no_rate"] == 0 {
		t.Fatalf("reset window: V1 %s, V2 %s, in=%d gaps=%v", fmtRate(v1), fmtRate(atReset), l2.InPoints, l2.Gaps)
	}
	if shared.InPoints != 0 || shared.OutPoints != 0 {
		t.Fatalf("shared address served: %+v", shared)
	}
	t.Logf("WAN history: step %ds window %ds; constant %d/%d points; reset V1 %s vs V2 %s; shared %v",
		res.StepSeconds, res.RateWindowSeconds, l1.InPoints, len(l1.Points), fmtRate(v1), fmtRate(atReset), shared.Gaps)
}
