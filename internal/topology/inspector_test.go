package topology

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// B3-R06: the Inspector carries the device and port detail of the B3-6
// contract from the inventory and the B2 snapshot, states what has no
// trusted source as unknown, and keeps serials to identity readers.
func TestB3R06InspectorDetail(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "w")
	now := testutil.Clock(100)
	ts := timefmt.Format(testutil.Clock(1))
	device(t, s, "sw1", "switch", "core")
	device(t, s, "sw2", "switch", "access")
	link(t, s, "L1", "sw1-p1", "sw2-p1", testutil.Clock(300), "lldp")
	// sw1: p2 is a LAG of member p3; p1 has ifIndex 10101 on stack member 1;
	// p2 carries a business VLAN binding; one stack member, one live view.
	exec(t, s, `UPDATE ports SET kind='lag' WHERE workspace_id='w' AND id='sw1-p2'`)
	exec(t, s, `INSERT INTO lag_members (workspace_id, device_id, lag_port_id, member_port_id, valid_from) VALUES ('w', 'sw1', 'sw1-p2', 'sw1-p3', ?)`, ts)
	exec(t, s, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('w', 'sw1', 'sw1-p1', 10101, 'boot-1', ?)`, ts)
	exec(t, s, `INSERT INTO port_components (workspace_id, port_id, class, slot, scope, serial, valid_from) VALUES ('w', 'sw1-p1', 'stack_member', '1', 'stack', 'SER-M1', ?)`, ts)
	exec(t, s, `INSERT INTO device_components (workspace_id, device_id, class, slot, scope, serial, model, role, source, valid_from) VALUES ('w', 'sw1', 'stack_member', '1', 'stack', 'SER-M1', 'C9300', 'active', 'snmp', ?)`, ts)
	exec(t, s, `INSERT INTO business_services (workspace_id, id, name, kind, redundancy, created_at) VALUES ('w', 'vlan-prod', 'Production', 'business_vlan', 'none', ?)`, ts)
	exec(t, s, `INSERT INTO port_bindings (workspace_id, service_id, device_id, port_id, role, source, valid_from) VALUES ('w', 'vlan-prod', 'sw1', 'sw1-p2', 'primary', 'config', ?)`, ts)
	exec(t, s, `INSERT INTO device_live_view (workspace_id, device_id, observation_seq, observed_at, received_at, source, boot_epoch, continuity, complete_interfaces, interfaces, last_success_at)
		VALUES ('w', 'sw1', 1, ?, ?, 'snmp', 'boot-1', 'strong', 1, '[]', ?)`, ts, ts, ts)

	up := "2026-01-01T00:01:00Z"
	cpu := 12.5
	snap := &infra.Snapshot{BuiltAt: "2026-01-01T00:01:30Z", ConfigGeneration: 4,
		Resources: []infra.DeviceResources{{DeviceID: "sw1", Source: "snmp"}, {DeviceID: "sw2"}},
		WAN:       infra.WANResult{Lines: []infra.WANLine{{Line: infra.Line{ID: "isp-a", DeviceID: "sw1", PortID: "sw1-p1"}}}},
		VLANs:     infra.BCResult{Items: []infra.BCItem{{ID: "svi-10", DeviceID: "sw1", PortID: "sw1-p2", InterfaceStatus: "up", InterfaceSampleAt: &up, Source: "infra-switch-ifmib", Kind: "svi_l3"}}},
		RemoteOB:  infra.BCResult{Items: []infra.BCItem{{ID: "tun-x", DeviceID: "sw2"}}},
	}
	snap.Resources[0].ErrorPorts = infra.Value{Value: &cpu, State: "ok"}
	var b2 *infra.Snapshot
	rt := &Runtime{Store: s, Recorder: &Recorder{Store: s, CheckpointChanges: 50, CheckpointInterval: time.Hour, Retention: 24 * time.Hour},
		Now: func() time.Time { return now }, RedactKey: []byte("0123456789abcdef0123456789abcdef"),
		Infra: func(string) (*infra.Snapshot, bool) { return b2, b2 != nil }}
	rt.Apply(map[string]Config{"w": {Enabled: true, RefreshSeconds: 15}})
	inspect := func(id string, identity bool) (Inspector, string) {
		t.Helper()
		if err := rt.RefreshOne(ctx, "w"); err != nil {
			t.Fatal(err)
		}
		p, _ := rt.Get("w")
		raw, ok := p.Inspect(id, identity)
		if !ok {
			t.Fatalf("inspect %s", id)
		}
		var in Inspector
		if err := json.Unmarshal(raw, &in); err != nil {
			t.Fatal(err)
		}
		return in, string(raw)
	}

	// Without B2: the excerpt is explicitly unavailable, ports unknown.
	in, _ := inspect("sw1", true)
	if in.Infra == nil || in.Infra.Available || in.Infra.Resources != nil {
		t.Fatalf("infra without B2: %+v", in.Infra)
	}
	ports := map[string]InspectorPort{}
	for _, p := range in.Ports {
		ports[p.ID] = p
	}
	p1, p2, p3 := ports["sw1-p1"], ports["sw1-p2"], ports["sw1-p3"]
	if p1.Index == nil || p1.Index.IfIndex != 10101 || p1.Index.BootEpoch != "boot-1" || p1.Component == nil || p1.Component.Slot != "1" {
		t.Fatalf("p1 index / component: %+v", p1)
	}
	if p3.Index != nil || p3.LAG != "sw1-p2" || len(p2.Members) != 1 || p2.Members[0] != "sw1-p3" {
		t.Fatalf("lag: p2 %+v p3 %+v", p2, p3)
	}
	if len(p2.Bindings) != 1 || p2.Bindings[0].Kind != "business_vlan" || p2.Bindings[0].Role != "primary" {
		t.Fatalf("bindings: %+v", p2.Bindings)
	}
	if p1.Operational.Status != OperUnknown || p1.Operational.Reason != ReasonNotPublished || p1.Operational.SpeedBPS != nil || p1.Operational.Errors != nil {
		t.Fatalf("operational without a source must be unknown: %+v", p1.Operational)
	}
	if len(p1.History) != 2 || !strings.Contains(p1.History[1].Path, "/metrics/interface_errors?device=sw1&port=sw1-p1") {
		t.Fatalf("port history: %+v", p1.History)
	}
	if len(in.Components) != 1 || in.Components[0].Serial != "SER-M1" || in.Components[0].Model != "C9300" {
		t.Fatalf("components: %+v", in.Components)
	}
	if in.Freshness == nil || in.Freshness.Source != "snmp" || !in.Freshness.CompleteInterfaces || in.Freshness.Continuity != "strong" {
		t.Fatalf("freshness: %+v", in.Freshness)
	}
	if len(in.History) == 0 || in.History[0].Template != "device_scrape_up" {
		t.Fatalf("device history: %+v", in.History)
	}

	// With B2: the device's resources, WAN line and SVI; the SVI port takes
	// the B2 interface state; another device's tunnel is not included.
	b2 = snap
	in, _ = inspect("sw1", true)
	x := in.Infra
	if !x.Available || x.ConfigGeneration != 4 || x.Resources == nil || x.Resources.DeviceID != "sw1" || len(x.WANLines) != 1 || len(x.SVIs) != 1 || len(x.Tunnels) != 0 {
		t.Fatalf("infra excerpt: %+v", x)
	}
	for _, p := range in.Ports {
		if p.ID == "sw1-p2" && (p.Operational.Status != "up" || p.Operational.Reason != ReasonB2Interface || p.Operational.SampledAt == nil) {
			t.Fatalf("svi port overlay: %+v", p.Operational)
		}
		if p.ID == "sw1-p1" && p.Operational.Status != OperUnknown {
			t.Fatalf("non-svi port must stay unknown: %+v", p.Operational)
		}
	}
	if in2, _ := inspect("sw2", true); len(in2.Infra.Tunnels) != 1 || in2.Infra.Resources == nil || len(in2.Infra.SVIs) != 0 || len(in2.Infra.History) != 0 {
		t.Fatalf("sw2 excerpt (tunnel without a port has no history link): %+v", in2.Infra)
	}
	// B2 items with a port link to their interface history.
	hist := map[string]ItemHistory{}
	for _, h := range x.History {
		hist[h.Kind+"/"+h.ID] = h
	}
	wan, svi := hist["wan_line/isp-a"], hist["svi/svi-10"]
	if len(x.History) != 2 || wan.Port != "sw1-p1" || len(wan.Links) != 2 || wan.Links[0].Template != "firewall_interface_traffic" ||
		!strings.Contains(wan.Links[0].Path, "/metrics/firewall_interface_traffic?device=sw1&port=sw1-p1") ||
		svi.Port != "sw1-p2" || len(svi.Links) != 2 || svi.Links[1].Template != "switch_port_health" ||
		!strings.Contains(svi.Links[1].Path, "/metrics/switch_port_health?device=sw1&port=sw1-p2") {
		t.Fatalf("B2 item history links: %+v", x.History)
	}

	// Without identity values: no serials anywhere in the body.
	red, raw := inspect("sw1", false)
	if strings.Contains(raw, "SER-M1") || red.Components[0].Serial != "" || red.Components[0].Model != "C9300" {
		t.Fatalf("serial leaked to a reader without identity values: %s", raw)
	}
}
