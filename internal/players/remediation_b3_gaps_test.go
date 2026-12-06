package players

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// B3-R04: only confirmed ARP entries within arp_max_age feed discovery, even
// when the MAC has confirmed FDB evidence on a seat port.
func TestB3R04UnconfirmedAndStaleARPNotDiscovered(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-p")
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	td, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	arp := &fakeARPLookup{rows: []collect.ARPEvidenceEntry{
		{Address: "192.0.2.2", IP: "10.10.1.21", MAC: "02:00:00:00:02:01", ObservedAt: now.Add(-20 * time.Second), Confirmed: true},
		{Address: "192.0.2.2", IP: "10.10.1.22", MAC: "02:00:00:00:02:02", ObservedAt: now.Add(-20 * time.Second), Confirmed: false},
		{Address: "192.0.2.2", IP: "10.10.1.23", MAC: "02:00:00:00:02:03", ObservedAt: now.Add(-10 * time.Minute), Confirmed: true},
	}}
	seats := &fakeSeatLookup{rows: []collect.DeviceSeatPort{
		{Team: 1, Seat: 1, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10101, PortID: "p-10101", PortName: "Gi1/0/1"},
		{Team: 1, Seat: 2, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10102, PortID: "p-10102", PortName: "Gi1/0/2"},
		{Team: 1, Seat: 3, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10103, PortID: "p-10103", PortName: "Gi1/0/3"},
	}}
	loc := func(ifIndex int) []collect.FDBEvidenceLocation {
		return []collect.FDBEvidenceLocation{{
			FDBLocation: snmp.FDBLocation{Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: ifIndex, PortID: "p-" + strconv.Itoa(ifIndex), PortMapped: true, ObservedAt: now.Add(-15 * time.Second)},
			Evidence:    inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge, IdentityEvidence: "physical_identity"},
		}}
	}
	fdb := fakeFDBEvidence{byMAC: map[string][]collect.FDBEvidenceLocation{
		"02:00:00:00:02:01": loc(10101), "02:00:00:00:02:02": loc(10102), "02:00:00:00:02:03": loc(10103),
	}}
	pr := &fakePromPing{byIP: map[string]float64{"10.10.1.21": 0.004, "10.10.1.22": 0.004, "10.10.1.23": 0.004}}
	clock := func() time.Time { return now }
	pl := &Runtime{FDB: fdb, ARP: arp, SeatPorts: seats, Store: st, TargetDir: &td,
		ActiveWorkspace: func(context.Context, string) (bool, error) { return true, nil }, Now: clock}
	prt := ping.NewRuntime(ping.Options{Reader: pr, Players: pl, Now: clock})
	pl.Ping = prt
	pcfg, err := ping.Validate("ws-p", ping.WorkspaceFile{Players: json.RawMessage(`{
		"enabled": true, "layout": "match-5v5", "wired_cidrs": ["10.10.0.0/16"]}`)})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(pcfg.Players)
	if err != nil {
		t.Fatal(err)
	}
	pl.Apply(map[string]Config{"ws-p": cfg})
	prt.Apply([]ping.Config{pcfg})
	pl.Refresh(ctx)
	prt.Refresh(ctx, "ws-p")
	pl.Refresh(ctx)

	pub, ok := pl.Get("ws-p")
	if !ok {
		t.Fatal("no view")
	}
	seat := pub.Teams[0].Seats
	if len(seat[0].Entries) != 1 || seat[0].Entries[0].Address != "10.10.1.21" {
		t.Fatalf("confirmed fresh ARP not discovered: %+v", seat[0])
	}
	for i, why := range map[int]string{1: "unconfirmed", 2: "stale"} {
		if len(seat[i].Entries) != 0 {
			t.Fatalf("%s ARP discovered: %+v", why, seat[i])
		}
	}
	b, err := os.ReadFile(td.Path("ws-p"))
	if err != nil {
		t.Fatal(err)
	}
	if text := string(b); !strings.Contains(text, "10.10.1.21") || strings.Contains(text, "10.10.1.22") || strings.Contains(text, "10.10.1.23") {
		t.Fatalf("published targets:\n%s", text)
	}
}
