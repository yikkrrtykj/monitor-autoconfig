package players

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

type fakeARPLookup struct {
	rows []collect.ARPEvidenceEntry
	err  error
}

func (f fakeARPLookup) LookupARPEvidence(context.Context, string, time.Time) ([]collect.ARPEvidenceEntry, error) {
	return f.rows, f.err
}

type fakeSeatLookup struct {
	rows []collect.DeviceSeatPort
	err  error
}

func (f fakeSeatLookup) LookupDeviceSeatPorts(context.Context, string) ([]collect.DeviceSeatPort, error) {
	return f.rows, f.err
}

type fakeFDBEvidence struct {
	byMAC map[string][]collect.FDBEvidenceLocation
}

func (f fakeFDBEvidence) LookupFDBEvidence(_ context.Context, _ string, mac string, _ inventory.FDBEvidencePolicy, _ time.Time) ([]collect.FDBEvidenceLocation, error) {
	return f.byMAC[mac], nil
}

type fakePromPing struct {
	byIP map[string]float64
}

func (f fakePromPing) QueryRawSamples(_ context.Context, q string, at time.Time) ([]prom.RawSeries, error) {
	var out []prom.RawSeries
	for ip, rttSec := range f.byIP {
		if strings.Contains(q, strings.ReplaceAll(ip, ".", `\\.`)) || strings.Contains(q, strings.ReplaceAll(ip, ".", `\.`)) || strings.Contains(q, ip) {
			var upSamples, succSamples, rttSamples []prom.Sample
			for i := 54; i >= 0; i-- {
				ts := float64(at.Add(-time.Duration(i*5+1) * time.Second).Unix())
				upSamples = append(upSamples, prom.Sample{T: ts, V: 1})
				succSamples = append(succSamples, prom.Sample{T: ts, V: 1})
				rttSamples = append(rttSamples, prom.Sample{T: ts, V: rttSec})
			}
			out = append(out,
				prom.RawSeries{Labels: map[string]string{"__name__": "up", "job": "player-ping", "instance": ip}, Samples: upSamples},
				prom.RawSeries{Labels: map[string]string{"__name__": "probe_success", "job": "player-ping", "instance": ip}, Samples: succSamples},
				prom.RawSeries{Labels: map[string]string{"__name__": "probe_icmp_duration_seconds", "phase": "rtt", "job": "player-ping", "instance": ip}, Samples: rttSamples},
			)
		}
	}
	return out, nil
}

func TestB3R04DynamicWiredWirelessBindingsAndTargetDir(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-p")
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	dir := t.TempDir()
	for _, bad := range []string{"relative", "/etc/prometheus/targets/custom", "/etc/prometheus/targets/topology"} {
		if _, err := OpenTargetDir(bad); err == nil {
			t.Fatalf("expected invalid TargetDir rejected: %q", bad)
		}
	}
	td, err := OpenTargetDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Plant an orphan managed file and ensure Apply cleans it up.
	orphan := filepath.Join(dir, "v2-player-ping-0123456789abcdef.json")
	if err := os.WriteFile(orphan, []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	arp := &fakeARPLookup{
		rows: []collect.ARPEvidenceEntry{
			// Seat 1-1 confirmed wired + paired wireless
			{Address: "192.0.2.2", IP: "10.10.1.11", MAC: "02:00:00:00:01:01", ObservedAt: now.Add(-30 * time.Second), Confirmed: true},
			{Address: "192.0.2.2", IP: "10.20.1.11", MAC: "02:00:00:00:01:01", ObservedAt: now.Add(-20 * time.Second), Confirmed: true},
			// Seat 1-2 suspected wired (continuity_only FDB -> discovered_unconfirmed)
			{Address: "192.0.2.2", IP: "10.10.1.12", MAC: "02:00:00:00:01:02", ObservedAt: now.Add(-15 * time.Second), Confirmed: true},
			// Unconfirmed ARP must NEVER be discovered
			{Address: "192.0.2.3", IP: "10.10.1.13", MAC: "02:00:00:00:01:03", ObservedAt: now.Add(-15 * time.Second), Confirmed: false},
			// Conflicting ARP IP (two MACs on 10.10.1.99)
			{Address: "192.0.2.2", IP: "10.10.1.99", MAC: "02:00:00:00:01:91", ObservedAt: now.Add(-10 * time.Second), Confirmed: true},
			{Address: "192.0.2.3", IP: "10.10.1.99", MAC: "02:00:00:00:01:92", ObservedAt: now.Add(-10 * time.Second), Confirmed: true},
		},
	}
	seats := &fakeSeatLookup{
		rows: []collect.DeviceSeatPort{
			{Team: 1, Seat: 1, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10101, PortID: "p-10101", PortName: "Gi1/0/1"},
			{Team: 1, Seat: 2, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10102, PortID: "p-10102", PortName: "Gi1/0/2"},
			// Conflicts with static seat port 2-1 below -> must warn and not overwrite
			{Team: 2, Seat: 1, Address: "192.0.2.11", DeviceID: "sw-2", BootEpoch: "ep-1", IfIndex: 10105, PortID: "p-10105", PortName: "Gi1/0/5"},
		},
	}
	fdb := fakeFDBEvidence{
		byMAC: map[string][]collect.FDBEvidenceLocation{
			"02:00:00:00:01:01": {{
				FDBLocation: snmp.FDBLocation{Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10101, PortID: "p-10101", PortMapped: true, ObservedAt: now.Add(-25 * time.Second)},
				Evidence:    inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge, IdentityEvidence: "physical_identity"},
			}},
			"02:00:00:00:01:02": {{
				FDBLocation: snmp.FDBLocation{Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10102, PortID: "p-10102", PortMapped: true, ObservedAt: now.Add(-25 * time.Second)},
				Evidence:    inventory.FDBEvidence{Level: inventory.FDBSuspected, PortRole: inventory.PortRoleEdge, IdentityEvidence: "continuity_only"},
			}},
		},
	}
	pr := &fakePromPing{byIP: map[string]float64{"10.10.1.11": 0.004, "10.20.1.11": 0.006, "10.10.1.12": 0.005, "10.10.2.1": 0.003}}

	pl := &Runtime{
		FDB: fdb, ARP: arp, SeatPorts: seats, Store: st, TargetDir: &td,
		ActiveWorkspace: func(context.Context, string) (bool, error) { return true, nil },
		Now:             clock,
	}
	prt := ping.NewRuntime(ping.Options{Reader: pr, Players: pl, Now: clock})
	pl.Ping = prt

	rawPlayers := json.RawMessage(`{
		"enabled": true,
		"layout": "match-5v5",
		"static": ["2-1=10.10.2.1:wired"],
		"wired_cidrs": ["10.10.0.0/16"],
		"wireless_cidrs": ["10.20.0.0/16"],
		"seat_ports": [{"team": 2, "seat": 1, "device": "192.0.2.12", "if_index": 10101}]
	}`)
	pcfg, err := ping.Validate("ws-p", ping.WorkspaceFile{Players: rawPlayers})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(pcfg.Players)
	if err != nil {
		t.Fatal(err)
	}

	pl.Apply(map[string]Config{"ws-p": cfg})
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan player target file not revoked on Apply")
	}
	prt.Apply([]ping.Config{pcfg})

	// Initial Refresh discovers wired+wireless targets; then Ping picks them up; second Refresh publishes full status.
	pl.Refresh(ctx)
	prt.Refresh(ctx, "ws-p")
	pl.Refresh(ctx)

	pub, ok := pl.Get("ws-p")
	if !ok || pub.Discovery != "arp_fdb_wireless" {
		t.Fatalf("expected arp_fdb_wireless view, got ok=%v view=%+v", ok, pub)
	}
	if len(pub.Warnings) < 2 {
		t.Fatalf("expected seat_port_conflict & arp_ip_conflict warnings, got %+v", pub.Warnings)
	}

	// Verify Seat 1-1 has confirmed wired + declared wireless, Seat 1-2 has discovered_unconfirmed.
	s11 := pub.Teams[0].Seats[0]
	if s11.Status != StatusOnline || len(s11.Entries) != 2 {
		t.Fatalf("seat 1-1 unexpected: %+v", s11)
	}
	if s11.Entries[0].Network != NetworkWired || s11.Entries[0].Source != "arp_fdb" || s11.Entries[0].Position != PositionConfirmed {
		t.Fatalf("seat 1-1 wired entry: %+v", s11.Entries[0])
	}
	if s11.Entries[1].Network != NetworkWireless || s11.Entries[1].Source != "wireless_scan" || s11.Entries[1].Position != PositionDeclared {
		t.Fatalf("seat 1-1 wireless entry: %+v", s11.Entries[1])
	}
	s12 := pub.Teams[0].Seats[1]
	if s12.Status != StatusDiscoveredUnconfirmed || len(s12.Entries) != 1 || s12.Entries[0].Source != "arp_fdb" {
		t.Fatalf("seat 1-2 unexpected: %+v", s12)
	}

	// Verify file_sd written on disk contains only player-ping targets (no AP targets!).
	b, err := os.ReadFile(td.Path("ws-p"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	if !strings.Contains(text, `"10.10.1.11"`) || !strings.Contains(text, `"10.20.1.11"`) || !strings.Contains(text, `"player-ping"`) || strings.Contains(text, "ap-ping") || strings.Contains(text, "10.10.1.13") {
		t.Fatalf("unexpected file_sd content:\n%s", text)
	}

	// Verify player_seat_bindings persisted cleanly.
	var openCount int
	if err := st.Reader().QueryRow(`SELECT count(*) FROM player_seat_bindings WHERE workspace_id='ws-p' AND valid_to IS NULL`).Scan(&openCount); err != nil || openCount != 4 {
		t.Fatalf("expected 4 open player_seat_bindings, got %d err=%v", openCount, err)
	}

	// Preserving unchanged config on Apply (B3-R06) must retain pub pointer & version.
	pl.Apply(map[string]Config{"ws-p": cfg})
	if pub2, ok := pl.Get("ws-p"); !ok || pub2 != pub {
		t.Fatalf("unchanged Apply cleared published view: %v", pub2)
	}

	// Change seat 1-1 wired IP -> closes previous binding row and inserts new active one.
	now = now.Add(20 * time.Second)
	arp.rows[0].IP = "10.10.1.55"
	arp.rows[0].ObservedAt = now
	arp.rows[1].ObservedAt = now
	arp.rows[2].ObservedAt = now
	fdb.byMAC["02:00:00:00:01:01"][0].ObservedAt = now
	fdb.byMAC["02:00:00:00:01:02"][0].ObservedAt = now
	pr.byIP["10.10.1.55"] = 0.004

	pl.Refresh(ctx)
	prt.Refresh(ctx, "ws-p")
	pl.Refresh(ctx)

	var closedCount int
	if err := st.Reader().QueryRow(`SELECT count(*) FROM player_seat_bindings WHERE workspace_id='ws-p' AND valid_to IS NOT NULL`).Scan(&closedCount); err != nil || closedCount < 1 {
		t.Fatalf("expected superseded binding closed in DB, got %d err=%v", closedCount, err)
	}

	// Disabling workspace revokes player target file.
	pl.Apply(map[string]Config{})
	if _, err := os.Stat(td.Path("ws-p")); !os.IsNotExist(err) {
		t.Fatal("disabled workspace player target file not removed")
	}
}
