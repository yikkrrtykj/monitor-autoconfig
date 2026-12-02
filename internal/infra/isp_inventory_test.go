package infra

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func fp(v float64) *float64 { return &v }

func baseConfig() Config {
	return Config{WorkspaceID: "ws", ISP: ISPConfig{AutoDiscovery: true, DiscoveryTargets: []string{"192.0.2.1", "192.0.2.11"},
		DiscoveryMaxAge: 30 * time.Minute, WANKeywords: DefaultWANKeywords},
		Firewall: &Firewall{Name: "fw", VIP: "192.0.2.1", HAMode: "active_standby",
			Units: []UnitFile{{Name: "fw-a", Address: "192.0.2.11"}, {Name: "fw-b", Address: "192.0.2.12"}}}}
}

func dline(target string, ifIndex int, name, wanIP, gw string) DiscoveredLine {
	return DiscoveredLine{Name: name, MetricName: name, MetricTarget: target, MetricIfIndex: ifIndex, WANIP: wanIP, Gateway: gw,
		Source: sourceGateway, Evidence: EvidenceRouteIfIndexWANFilter, GatewayEvidence: GatewayFromRoute}
}

func discover(inv Inventory, target string, at time.Time, complete bool, ports map[int]string, device string, lines ...DiscoveredLine) Inventory {
	return ApplyDiscovery(inv, Discovery{Target: target, At: at, Complete: complete, Lines: lines, Ports: ports, DeviceID: device})
}

func byID(inv Inventory) map[string]Line {
	out := map[string]Line{}
	for _, l := range inv.Lines {
		out[l.ID] = l
	}
	return out
}

func TestInventoryHADedupAndCounting(t *testing.T) {
	cfg := baseConfig()
	inv := discover(Inventory{}, "192.0.2.1", t0, true, nil, "", dline("192.0.2.1", 1, "电信", "100.64.1.2", "100.64.1.1"),
		dline("192.0.2.1", 2, "联通", "100.65.1.2", "100.65.1.1"))
	// The same WANs seen through physical member 192.0.2.11.
	inv = discover(inv, "192.0.2.11", t0, true, nil, "", dline("192.0.2.11", 5, "电信", "100.64.1.2", "100.64.1.1"))
	inv = Reconcile(cfg, inv, t0)
	lines := byID(inv)
	if len(lines) != 3 {
		t.Fatalf("lines %+v", inv.Lines)
	}
	counted := 0
	for _, l := range inv.Lines {
		if l.Counted() {
			counted++
		}
	}
	if counted != 2 {
		t.Fatalf("counted %d, want 2 (member view never summed)", counted)
	}
	m := lines["wan:192.0.2.11#5"]
	if m.Observation != ObservationMember || m.Counted() {
		t.Fatalf("member line: %+v", m)
	}
}

func TestInventoryDuplicateWANIPOnTwoLogicalTargets(t *testing.T) {
	cfg := baseConfig()
	cfg.Firewall = nil
	cfg.ISP.DiscoveryTargets = []string{"192.0.2.1", "192.0.2.2"}
	inv := discover(Inventory{}, "192.0.2.1", t0, true, nil, "", dline("192.0.2.1", 1, "a", "100.64.1.2", "100.64.1.1"))
	inv = discover(inv, "192.0.2.2", t0, true, nil, "", dline("192.0.2.2", 9, "a", "100.64.1.2", "100.64.1.1"))
	inv = Reconcile(cfg, inv, t0)
	if n := len(inv.Lines); n != 2 {
		t.Fatalf("lines %d", n)
	}
	dups := 0
	for _, l := range inv.Lines {
		if l.DuplicateOf != "" {
			dups++
			if l.Counted() {
				t.Fatal("duplicate counted")
			}
		}
	}
	if dups != 1 {
		t.Fatalf("duplicates %d", dups)
	}
}

func TestInventoryFrozenIdentityGenerations(t *testing.T) {
	cfg := baseConfig()
	l := dline("192.0.2.1", 7, "电信", "100.64.1.2", "100.64.1.1")
	inv := Reconcile(cfg, discover(Inventory{}, "192.0.2.1", t0, true, map[int]string{7: "port-a"}, "dev-1", l), t0)
	first := byID(inv)["wan:192.0.2.1#7"]
	if first.Generation != 1 || first.PortID != "port-a" || first.ValidFrom == "" {
		t.Fatalf("first %+v", first)
	}
	// Unchanged: same generation and start.
	t1 := t0.Add(time.Minute)
	inv = Reconcile(cfg, discover(inv, "192.0.2.1", t1, true, map[int]string{7: "port-a"}, "dev-1", l), t1)
	if got := byID(inv)["wan:192.0.2.1#7"]; got.Generation != 1 || got.ValidFrom != first.ValidFrom {
		t.Fatalf("unchanged moved: %+v", got)
	}
	// ifIndex 7 reused for another port (module swap): new generation.
	t2 := t0.Add(2 * time.Minute)
	inv = Reconcile(cfg, discover(inv, "192.0.2.1", t2, true, map[int]string{7: "port-b"}, "dev-1", l), t2)
	got := byID(inv)["wan:192.0.2.1#7"]
	if got.Generation != 2 || got.ValidFrom == first.ValidFrom || len(inv.History) != 1 || inv.History[0].StateReason != "port_changed" {
		t.Fatalf("port change: %+v history %+v", got, inv.History)
	}
	// Device replaced.
	t3 := t0.Add(3 * time.Minute)
	inv = Reconcile(cfg, discover(inv, "192.0.2.1", t3, true, map[int]string{7: "port-c"}, "dev-2", l), t3)
	if got := byID(inv)["wan:192.0.2.1#7"]; got.Generation != 3 || inv.History[0].StateReason != "device_replaced" {
		t.Fatalf("replacement: %+v %+v", got, inv.History[0])
	}
	// ifIndex renumbered: a new key; the old one ends (never stitched).
	t4 := t0.Add(4 * time.Minute)
	moved := dline("192.0.2.1", 8, "电信", "100.64.1.2", "100.64.1.1")
	inv = Reconcile(cfg, discover(inv, "192.0.2.1", t4, true, map[int]string{8: "port-c"}, "dev-2", moved), t4)
	if _, ok := byID(inv)["wan:192.0.2.1#7"]; ok || byID(inv)["wan:192.0.2.1#8"].Generation != 1 || inv.History[0].StateReason != "removed" {
		t.Fatalf("ifIndex change: %+v %+v", inv.Lines, inv.History[0])
	}
}

func TestInventoryPartialTimeoutAndStaleDiscovery(t *testing.T) {
	cfg := baseConfig()
	// First failure: no inventory, error status, no invented success.
	inv := ApplyDiscovery(Inventory{}, Discovery{Target: "192.0.2.1", At: t0, Error: "timeout"})
	inv = Reconcile(cfg, inv, t0)
	if len(inv.Lines) != 0 || inv.Discovery[0].Status != "error" || inv.Discovery[0].LastSuccess != "" {
		t.Fatalf("first failure: %+v", inv)
	}
	l := dline("192.0.2.1", 1, "电信", "100.64.1.2", "100.64.1.1")
	inv = Reconcile(cfg, discover(inv, "192.0.2.1", t0, true, nil, "", l), t0)
	// Partial walk: the last known good stays, stale, last success unchanged.
	t1 := t0.Add(time.Minute)
	inv = Reconcile(cfg, discover(inv, "192.0.2.1", t1, false, nil, ""), t1)
	got := byID(inv)["wan:192.0.2.1#1"]
	if got.State != LineStale || got.StateReason != "discovery_incomplete" || inv.Discovery[0].Status != "partial" ||
		inv.Discovery[0].LastSuccess != "2026-11-20T10:00:00.000000000Z" {
		t.Fatalf("partial: %+v %+v", got, inv.Discovery[0])
	}
	// A complete run later restores; one older than the max age is stale.
	t2 := t0.Add(2 * time.Minute)
	inv = Reconcile(cfg, discover(inv, "192.0.2.1", t2, true, nil, "", l), t2)
	if byID(inv)["wan:192.0.2.1#1"].State != LineCurrent {
		t.Fatal("not restored")
	}
	inv = Reconcile(cfg, inv, t2.Add(31*time.Minute))
	if got := byID(inv)["wan:192.0.2.1#1"]; got.State != LineStale || got.StateReason != "discovery_too_old" {
		t.Fatalf("too old: %+v", got)
	}
	// A complete empty run is authoritative: the line ends.
	t3 := t2.Add(32 * time.Minute)
	inv = Reconcile(cfg, discover(inv, "192.0.2.1", t3, true, nil, ""), t3)
	if len(inv.Lines) != 0 || inv.History[0].StateReason != "removed" {
		t.Fatalf("complete zero: %+v", inv)
	}
}

func TestInventoryManualAndDiscoveredConflict(t *testing.T) {
	cfg := baseConfig()
	cfg.ISP.Lines = []ISPLineFile{
		{Name: "Telecom-1G", MetricTarget: "192.0.2.1", MetricIfIndex: 1, WANIP: "100.64.9.9", Role: "active", Order: 2},
		{Name: "Backup", Role: "standby", Order: 1}, // metadata only, not bound
	}
	inv := discover(Inventory{}, "192.0.2.1", t0, true, nil, "", dline("192.0.2.1", 1, "电信", "100.64.1.2", "100.64.1.1"))
	inv = Reconcile(cfg, inv, t0)
	if len(inv.Lines) != 2 || inv.Lines[0].ID != "manual:Backup" || inv.Lines[0].State != LineUnbound || inv.Lines[0].Counted() {
		t.Fatalf("order/unbound: %+v", inv.Lines)
	}
	got := inv.Lines[1]
	if got.Origin != OriginBoth || got.Name != "Telecom-1G" || got.Role != "active" || !got.MetadataConflict || got.WANIP != "100.64.1.2" {
		t.Fatalf("merge: %+v", got)
	}
}

func TestCapacityResolution(t *testing.T) {
	l := Line{ID: "wan:192.0.2.1#1", Name: "Telecom"}
	cases := []struct {
		name    string
		entries []CapacityFile
		state   string
		down    *float64
		up      *float64
	}{
		{"none", nil, "unknown", nil, nil},
		{"asymmetric", []CapacityFile{{ISP: "telecom", DownMbps: fp(1000), UpMbps: fp(100), Source: "contract"}}, "configured", fp(1e9), fp(1e8)},
		{"down only", []CapacityFile{{ISP: "Telecom", DownMbps: fp(500), Source: "contract"}}, "partial", fp(5e8), nil},
		{"by id", []CapacityFile{{ISP: "wan:192.0.2.1#1", DownMbps: fp(300), UpMbps: fp(300), Source: "contract"}}, "configured", fp(3e8), fp(3e8)},
		{"conflict", []CapacityFile{{ISP: "Telecom", DownMbps: fp(1000), UpMbps: fp(100), Source: "a"},
			{ISP: "wan:192.0.2.1#1", DownMbps: fp(500), UpMbps: fp(100), Source: "b"}}, "conflict", nil, nil},
		{"wildcard", []CapacityFile{{ISP: "*", DownMbps: fp(1000), UpMbps: fp(1000), Source: "default"}}, "untrusted", fp(1e9), fp(1e9)},
		{"same name other line", []CapacityFile{{ISP: "Unicom", DownMbps: fp(1000), Source: "x"}}, "unknown", nil, nil},
	}
	for _, c := range cases {
		got := resolveCapacity(c.entries, l)
		if got.State != c.state || !samePtr(got.DownBps, c.down) || !samePtr(got.UpBps, c.up) {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
}
