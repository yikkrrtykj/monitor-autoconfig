package infra

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
)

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
	    {"name":"big","metric_target":"192.0.2.1","metric_ifindex":6}],
	   "capacity":[{"isp":"电信","down_mbps":100,"up_mbps":20,"source":"contract"}]},
	  "firewall":{"name":"fw","vip":"192.0.2.1","ha_mode":"active_standby","units":[{"name":"fw-a","address":"192.0.2.11"},{"name":"fw-b","address":"192.0.2.12"}]},
	  "tunnels":[{"name":"OB","target":"192.0.2.1","interface":"tunnel1"}],
	  "business_vlans":[{"name":"选手","purpose":"player","target":"192.0.2.5","vlan":20}],
	  "gateways":[{"name":"core","kind":"core","address":"192.0.2.50"}]},
	 {"workspace_id":"ws-b","isp":{"auto_discovery":false,"lines":[{"name":"B","metric_target":"198.51.100.1","metric_ifindex":1}]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: client, Now: func() time.Time { return at }})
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
	check(*l1.In.SampleAt == "2026-11-20T11:00:00.000000000Z", "sample time from the scrape, not evaluation: %v", *l1.In.SampleAt)
	l2 := line["192.0.2.1#2"]
	for _, p := range l2.In.Points {
		check(p.BPS == nil || near(p.BPS, 30e6), "reset spike %s %v", p.T, p.BPS)
	}
	check(near(l2.In.BPS, 30e6) && l2.In.Steps["undetermined"] == 1, "after reset: %+v", l2.In)
	check(line["192.0.2.1#3"].Quality == "duplicate_series", "duplicate: %s", line["192.0.2.1#3"].Quality)
	gapNull := 0
	for _, p := range line["192.0.2.1#4"].In.Points {
		ts := parseStamp(p.T)
		if ts.After(at.Add(-10*time.Minute)) && ts.Before(at.Add(-4*time.Minute)) {
			check(p.BPS == nil, "gap filled at %s", p.T)
			gapNull++
		}
	}
	check(gapNull > 0, "no gap points examined")
	check(line["192.0.2.1#6"].In.BPS == nil && line["192.0.2.1#6"].In.Steps["invalid"] > 0, "beyond 2^53: %+v", line["192.0.2.1#6"].In)
	check(!a.WAN.Total.Complete && a.WAN.Total.InBPS == nil, "partial total shown: %+v", a.WAN.Total)
	check(a.HA.Status == "normal" && a.HA.Active == "fw-a", "ha %+v", a.HA)
	ob := a.RemoteOB.Items[0]
	check(near(ob.RX.BPS, 8e6) && ob.RX.Steps["reboot"] == 1 && ob.InterfaceStatus == "up" && ob.SAStatus == "unverified", "ob %+v", ob)
	for _, p := range ob.RX.Points {
		check(p.BPS == nil || near(p.BPS, 8e6), "ob spike %s", p.T)
	}
	svi := a.VLANs.Items[0]
	check(near(svi.RX.BPS, 100e6) && near(svi.TX.BPS, 60e6) && svi.Kind == "svi_l3", "svi %+v", svi)
	var core, isp GatewayResult
	for _, g := range a.Gateways {
		switch g.Address {
		case "192.0.2.50":
			core = g
		case "100.64.1.1":
			isp = g
		}
	}
	check(core.Loss != nil && math.Abs(*core.Loss-0.1) < 0.02 && core.ValidSamples == 30 && core.RTTStddevMs != nil, "core icmp %+v", core)
	check(isp.State == "up" && near(isp.RTTms, 5) && isp.Origin == "isp_inventory", "isp icmp %+v", isp)
	check(a.Summary.ISPOnline == 1, "isp online %d", a.Summary.ISPOnline)
	vb, _ := rt.Get("ws-b", true)
	check(near(vb.Snapshot.WAN.Total.InBPS, 999e6), "ws-b %+v", vb.Snapshot.WAN.Total)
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
