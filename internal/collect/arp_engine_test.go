package collect

import (
	"context"
	"database/sql"
	"net/netip"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
)

func TestARPEvidenceAndDeviceSeatPortsThroughEngine(t *testing.T) {
	r := setup(t, time.Second)
	tbl := loadFixture(t, "synthetic-cisco-access.snmprec")
	// Add ifAlias seat mapping and IP-MIB ARP row on access switch fixture.
	tbl["1.3.6.1.2.1.31.1.1.1.18.10101"] = str("team 01-2")
	tbl["1.3.6.1.2.1.4.22.1.2.10101.10.10.1.11"] = snmptest.Value{Type: gosnmp.OctetString, Value: []byte{0x00, 0x00, 0x5e, 0x00, 0x53, 0x1f}}
	tbl["1.3.6.1.2.1.4.22.1.4.10101.10.10.1.11"] = snmptest.Value{Type: gosnmp.Integer, Value: 3}
	r.access.SetTable(tbl)

	ap := netip.MustParseAddrPort(r.access.Addr().String())
	caps, err := snmp.ParseCapabilities([]string{snmp.CapIfMIB, snmp.CapLAG, snmp.CapEntity, snmp.CapStackWise, snmp.CapLLDP, snmp.CapCDP, snmp.CapFDB, snmp.CapARP})
	if err != nil {
		t.Fatal(err)
	}
	tg := Target{
		Address: ap.Addr(), Port: ap.Port(), Kind: "switch", Role: "stage",
		Credential: snmp.Credentials{Version: "2c", Community: community}, CredentialName: "c",
		Capabilities: caps, InventoryPeriod: 10 * time.Minute, FDBPeriod: 10 * time.Minute, ARPPeriod: 10 * time.Minute,
	}

	ctx := context.Background()
	// 1. Collect inventory + ARP -> confirmed ARP + confirmed ifAlias seat port.
	r.inventoryOnce(t, tg)
	if out := r.engine.runARP(ctx, sched.RunInfo{}, "ws-a", tg); out.Status != sched.StatusOK && out.Status != sched.StatusPartial {
		t.Fatalf("arp run: %+v", out)
	}
	arpRows, err := r.engine.LookupARPEvidence(ctx, "ws-a", time.Now())
	if err != nil || len(arpRows) != 1 || !arpRows[0].Confirmed || arpRows[0].IP != "10.10.1.11" || arpRows[0].MAC != "00:00:5e:00:53:1f" || arpRows[0].DeviceID == "" {
		t.Fatalf("unexpected arp evidence: %+v err=%v", arpRows, err)
	}
	devID := arpRows[0].DeviceID

	seatPorts, err := r.engine.LookupDeviceSeatPorts(ctx, "ws-a")
	if err != nil || len(seatPorts) != 1 || seatPorts[0].Team != 1 || seatPorts[0].Seat != 2 || seatPorts[0].IfIndex != 10101 || seatPorts[0].PortID == "" {
		t.Fatalf("unexpected discovered seat ports: %+v err=%v", seatPorts, err)
	}

	// 2. Freezing port mapping drops the seat port at lookup without waiting for next inventory.
	if err := r.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE port_index_map SET valid_to=valid_from WHERE workspace_id='ws-a' AND device_id=? AND if_index=10101`, devID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	seatPorts, err = r.engine.LookupDeviceSeatPorts(ctx, "ws-a")
	if err != nil || len(seatPorts) != 0 {
		t.Fatalf("expected frozen port mapping to drop seat port, got %+v err=%v", seatPorts, err)
	}

	// 3. Marking device in conflict downgrades cached ARP evidence to Confirmed=false.
	if err := r.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE devices SET identity_state='conflict' WHERE workspace_id='ws-a' AND id=?`, devID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	arpRows, err = r.engine.LookupARPEvidence(ctx, "ws-a", time.Now())
	if err != nil || len(arpRows) != 1 || arpRows[0].Confirmed || arpRows[0].DeviceID != "" {
		t.Fatalf("expected unconfirmed arp after identity conflict: %+v err=%v", arpRows, err)
	}

	// 4. Scheduler dispatches ClassARP and workspace deactivation forgets cached ARP.
	tg.InventoryPeriod, tg.FDBPeriod, tg.ARPPeriod = 50*time.Millisecond, 10*time.Minute, 50*time.Millisecond
	if err := r.engine.Apply(ctx, Plan{Workspaces: []Workspace{{ID: "ws-a", Targets: []Target{tg}}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "arp scheduled collection", func() bool {
		return r.engine.Status().ARP.Entries > 0
	})
	if err := r.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.engine.LookupARPEvidence(ctx, "ws-a", time.Now()); err != nil || got != nil {
		t.Fatalf("inactive ws returned arp: %+v err=%v", got, err)
	}
	if st := r.engine.Status(); st.ARP.Entries != 0 {
		t.Fatalf("inactive ws arp cache not cleared: %+v", st.ARP)
	}
}
