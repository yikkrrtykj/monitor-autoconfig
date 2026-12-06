package topology

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

type fakeTopologyARP struct {
	rows []collect.ARPEvidenceEntry
	err  error
}

func (f fakeTopologyARP) LookupARPEvidence(_ context.Context, _ string, _ time.Time) ([]collect.ARPEvidenceEntry, error) {
	return f.rows, f.err
}

type fakeTopologyFDB struct {
	byMAC map[string][]collect.FDBEvidenceLocation
	err   error
}

func (f fakeTopologyFDB) LookupFDBEvidence(_ context.Context, _ string, mac string, _ inventory.FDBEvidencePolicy, _ time.Time) ([]collect.FDBEvidenceLocation, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.byMAC[mac], nil
}

func TestB3R06AbsentPortsAttachServersFenceAndInspector(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "w")
	now := testutil.Clock(100)
	ts := timefmt.Format(now)

	// Switch + core + verified server + provisional server + AP.
	device(t, s, "sw1", "switch", "access")
	device(t, s, "sw2", "switch", "core")
	device(t, s, "srv-ok", "server", "server")
	device(t, s, "srv-unconf-arp", "server", "server")
	device(t, s, "srv-conflict-ip", "server", "server")
	device(t, s, "srv-trunk", "server", "server")
	device(t, s, "srv-ambig", "server", "server")
	device(t, s, "ap1", "ap", "ap")
	exec(t, s, `INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
		VALUES ('w', 'srv-prov', 'server', 'server', 'provisional', 'active', 'srv-prov', ?, ?)`, ts, ts)

	// Mark sw2-p3 absent: link referencing absent port must NOT load.
	link(t, s, "L-present", "sw1-p1", "sw2-p1", testutil.Clock(300), "lldp")
	link(t, s, "L-absent", "sw1-p2", "sw2-p3", testutil.Clock(300), "lldp")
	exec(t, s, `UPDATE ports SET state='absent' WHERE workspace_id='w' AND id='sw2-p3'`)

	// Management addresses & port_index_map for sw1, sw2, servers, ap1.
	addMgmt := func(dev, addr string) {
		exec(t, s, `INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from) VALUES ('w', ?, ?, 'config', ?)`, dev, addr, ts)
	}
	addMgmt("sw1", "10.0.1.1")
	addMgmt("sw2", "10.0.1.2")
	addMgmt("srv-ok", "10.0.2.10")
	addMgmt("srv-unconf-arp", "10.0.2.11")
	addMgmt("srv-conflict-ip", "10.0.2.12")
	addMgmt("srv-trunk", "10.0.2.13")
	addMgmt("srv-ambig", "10.0.2.14")
	addMgmt("srv-prov", "10.0.2.15")
	addMgmt("ap1", "10.0.2.16")

	// sw1 port 3 -> ifIndex 103, sw2 port 2 -> ifIndex 202.
	exec(t, s, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('w', 'sw1', 'sw1-p3', 103, 'ep1', ?)`, ts)
	exec(t, s, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('w', 'sw2', 'sw2-p2', 202, 'ep1', ?)`, ts)

	// Evidence for Inspector (Serial/ChassisID/SysObjectID).
	exec(t, s, `INSERT INTO device_evidence (workspace_id, device_id, kind, scope, value, confidence, source, valid_from) VALUES
		('w', 'sw1', 'serial', '', 'SN-SECRET-123', 'strong', 'snmp', ?),
		('w', 'sw1', 'chassis_id', '', '00:11:22:33:44:55', 'strong', 'snmp', ?),
		('w', 'sw1', 'sys_object_id', '', '1.3.6.1.4.1.9.1', 'weak', 'snmp', ?)`, ts, ts, ts)

	arp := fakeTopologyARP{
		rows: []collect.ARPEvidenceEntry{
			{Address: "10.0.1.1", IP: "10.0.2.10", MAC: "02:00:00:00:00:10", Confirmed: true},
			{Address: "10.0.1.1", IP: "10.0.2.11", MAC: "02:00:00:00:00:11", Confirmed: false},
			{Address: "10.0.1.1", IP: "10.0.2.12", MAC: "02:00:00:00:00:12", Confirmed: true},
			{Address: "10.0.1.2", IP: "10.0.2.12", MAC: "02:00:00:00:00:99", Confirmed: true},
			{Address: "10.0.1.1", IP: "10.0.2.13", MAC: "02:00:00:00:00:13", Confirmed: true},
			{Address: "10.0.1.1", IP: "10.0.2.14", MAC: "02:00:00:00:00:14", Confirmed: true},
			{Address: "10.0.1.1", IP: "10.0.2.15", MAC: "02:00:00:00:00:15", Confirmed: true},
			{Address: "10.0.1.1", IP: "10.0.2.16", MAC: "02:00:00:00:00:16", Confirmed: true},
		},
	}
	fdb := fakeTopologyFDB{
		byMAC: map[string][]collect.FDBEvidenceLocation{
			"02:00:00:00:00:10": {{
				FDBLocation: snmp.FDBLocation{Address: "10.0.1.1", IfIndex: 103},
				Evidence:    inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge},
			}},
			"02:00:00:00:00:11": {{
				FDBLocation: snmp.FDBLocation{Address: "10.0.1.1", IfIndex: 103},
				Evidence:    inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge},
			}},
			"02:00:00:00:00:13": {{
				FDBLocation: snmp.FDBLocation{Address: "10.0.1.1", IfIndex: 103},
				Evidence:    inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleShared},
			}},
			"02:00:00:00:00:14": {
				{FDBLocation: snmp.FDBLocation{Address: "10.0.1.1", IfIndex: 103}, Evidence: inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge}},
				{FDBLocation: snmp.FDBLocation{Address: "10.0.1.2", IfIndex: 202}, Evidence: inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge}},
			},
			"02:00:00:00:00:15": {{
				FDBLocation: snmp.FDBLocation{Address: "10.0.1.1", IfIndex: 103},
				Evidence:    inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge},
			}},
			"02:00:00:00:00:16": {{
				FDBLocation: snmp.FDBLocation{Address: "10.0.1.1", IfIndex: 103},
				Evidence:    inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge},
			}},
		},
	}

	rec := &Recorder{Store: s, CheckpointChanges: 50, CheckpointInterval: time.Hour, Retention: 24 * time.Hour}
	rt := &Runtime{
		Store: s, Recorder: rec, ARP: arp, FDB: fdb,
		Now:       func() time.Time { return now },
		RedactKey: []byte("0123456789abcdef0123456789abcdef"),
	}
	rt.Apply(map[string]Config{"w": {Enabled: true, RefreshSeconds: 15}})
	if err := rt.RefreshOne(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	pub, ok := rt.Get("w")
	if !ok {
		t.Fatal("expected published topology")
	}

	// Verify L-absent excluded, L-present included, and ONLY srv-ok attached via arp_fdb.
	var foundPresent, foundAbsent, foundAttach int
	for _, e := range pub.Edges {
		switch e.ID {
		case "L-present":
			foundPresent++
		case "L-absent":
			foundAbsent++
		case "attach:srv-ok:sw1:sw1-p3":
			foundAttach++
			if len(e.Sources) != 1 || e.Sources[0] != "arp_fdb" || e.Validity != EvidenceValid || e.A.Device != "srv-ok" || e.B.Port != "sw1-p3" {
				t.Fatalf("unexpected attach edge: %+v", e)
			}
		default:
			if strings.HasPrefix(e.ID, "attach:") {
				t.Fatalf("unexpected attach edge created (must fail closed): %+v", e)
			}
		}
	}
	if foundPresent != 1 || foundAbsent != 0 || foundAttach != 1 {
		t.Fatalf("edge counts present=%d absent=%d attach=%d", foundPresent, foundAbsent, foundAttach)
	}

	// Verify preloaded Inspector full (operator) vs redacted (viewer, hiding Serial/ChassisID and redacting IPv4s).
	fullRaw, ok := pub.Inspect("sw1", true)
	if !ok {
		t.Fatal("Inspect full sw1 failed")
	}
	var fullIns Inspector
	if err := json.Unmarshal(fullRaw, &fullIns); err != nil {
		t.Fatal(err)
	}
	if len(fullIns.ManagementAddresses) != 1 || fullIns.ManagementAddresses[0] != "10.0.1.1" ||
		fullIns.Serial != "SN-SECRET-123" || fullIns.ChassisID != "00:11:22:33:44:55" ||
		fullIns.SysObjectID != "1.3.6.1.4.1.9.1" || len(fullIns.Ports) != 3 {
		t.Fatalf("unexpected full inspector metadata: %+v", fullIns)
	}

	redRaw, ok := pub.Inspect("sw1", false)
	if !ok {
		t.Fatal("Inspect redacted sw1 failed")
	}
	redText := string(redRaw)
	if strings.Contains(redText, "10.0.1.1") || strings.Contains(redText, "SN-SECRET-123") || strings.Contains(redText, "00:11:22:33:44:55") {
		t.Fatalf("redacted inspector leaked sensitive identity values: %s", redText)
	}
	var redIns Inspector
	if err := json.Unmarshal(redRaw, &redIns); err != nil {
		t.Fatal(err)
	}
	if redIns.Serial != "" || redIns.ChassisID != "" || len(redIns.ManagementAddresses) != 1 || redIns.ManagementAddresses[0] == "10.0.1.1" || len(redIns.Ports) != 3 {
		t.Fatalf("unexpected redacted inspector: %+v", redIns)
	}

	// Verify RecordFenced aborts cleanly when fence returns false and writes 0 rows.
	var seqBefore int64
	if err := s.Reader().QueryRow(`SELECT last_seq FROM topology_meta WHERE workspace_id='w'`).Scan(&seqBefore); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	gMod := NewGraph()
	gMod.Nodes["extra"] = Node{ID: "extra", Kind: "switch", Role: "core", Name: "extra", IdentityState: "verified", Lifecycle: "active"}
	if _, err := rec.RecordFenced(ctx, "w", gMod, now.Add(time.Minute), func() bool { return false }); !errors.Is(err, ErrFenced) {
		t.Fatalf("expected ErrFenced, got %v", err)
	}
	var seqAfter int64
	if err := s.Reader().QueryRow(`SELECT last_seq FROM topology_meta WHERE workspace_id='w'`).Scan(&seqAfter); err != nil {
		t.Fatal(err)
	}
	if seqAfter != seqBefore {
		t.Fatalf("fenced RecordFenced modified DB seq from %d to %d", seqBefore, seqAfter)
	}
}
