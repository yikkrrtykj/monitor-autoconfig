package collect

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
)

// B1-R02: FDB identity and history isolation through the real engine path
// (SNMP agent → collector → attribution from the database → cache).

const fdbMAC = "00:00:5e:00:53:1f" // access fixture: VLAN 40, bridge port 1, ifIndex 10101

const (
	oidSysName   = "1.3.6.1.2.1.1.5.0"
	oidSysUpTime = "1.3.6.1.2.1.1.3.0"
	oidSerial    = "1.3.6.1.2.1.47.1.1.1.1.11.1"
	oidFDBStatus = "1.3.6.1.2.1.17.7.1.2.2.1.3.40.0.0.94.0.83.31"
)

func (r *rig) accessFDB(t *testing.T) Target {
	t.Helper()
	return target(r.access, "access", 10*time.Minute)
}

func (r *rig) inventoryOnce(t *testing.T, tg Target) {
	t.Helper()
	caps := map[string]bool{}
	for c := range tg.Capabilities {
		if c != snmp.CapFDB {
			caps[c] = true
		}
	}
	if out := r.engine.runInventory(context.Background(), sched.RunInfo{}, "ws-a", tg, caps); out.Status != sched.StatusOK && out.Status != sched.StatusPartial {
		t.Fatalf("inventory run: %+v", out)
	}
}

func (r *rig) fdbOnce(t *testing.T, tg Target) {
	t.Helper()
	if out := r.engine.runFDB(context.Background(), sched.RunInfo{}, "ws-a", tg); out.Status != sched.StatusOK && out.Status != sched.StatusPartial {
		t.Fatalf("fdb run: %+v", out)
	}
}

// locate is the served path: the cache checked against the database.
func (r *rig) locate(t *testing.T) []snmp.FDBLocation {
	t.Helper()
	locs, err := r.engine.LookupFDB(context.Background(), "ws-a", fdbMAC, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return locs
}

func (r *rig) setAccess(t *testing.T, change map[string]snmptest.Value, drop ...string) {
	t.Helper()
	table := loadFixture(t, "synthetic-cisco-access.snmprec")
	for k, v := range change {
		table[k] = v
	}
	for _, k := range drop {
		delete(table, k)
	}
	r.access.SetTable(table)
}

func str(s string) snmptest.Value { return snmptest.Value{Type: gosnmp.OctetString, Value: []byte(s)} }

func (r *rig) confirmedBaseline(t *testing.T) (Target, string) {
	t.Helper()
	tg := r.accessFDB(t)
	r.inventoryOnce(t, tg)
	r.fdbOnce(t, tg)
	got := r.locate(t)
	if len(got) != 1 || got[0].Attribution != snmp.FDBConfirmed || got[0].DeviceID == "" || !got[0].PortMapped || got[0].PortID == "" ||
		got[0].IfIndex != 10101 || got[0].BootEpoch == "" {
		t.Fatalf("confirmed baseline: %+v", got)
	}
	return tg, got[0].DeviceID
}

func wantUnconfirmed(t *testing.T, what string, got []snmp.FDBLocation) {
	t.Helper()
	if len(got) != 1 || got[0].Attribution != snmp.FDBUnconfirmed || got[0].DeviceID != "" || got[0].PortID != "" ||
		got[0].PortMapped || got[0].BootEpoch != "" {
		t.Fatalf("%s: want one unconfirmed observation, got %+v", what, got)
	}
}

func TestFDBAttributionThroughTheEngine(t *testing.T) {
	t.Run("replacement read before inventory", func(t *testing.T) {
		r := setup(t)
		tg, _ := r.confirmedBaseline(t)
		// Device A is replaced by B at the same address; B's FDB is read
		// before any inventory run saw B.
		r.setAccess(t, map[string]snmptest.Value{oidSysName: str("synthetic-access-b"), oidSerial: str("SYN0000B999")})
		r.fdbOnce(t, tg)
		wantUnconfirmed(t, "replacement before inventory", r.locate(t))
		if st := r.fdb.Stats(); st.Counters.AttributionDropped == 0 || st.Unconfirmed != 1 {
			t.Fatalf("A's entries must be dropped, not inherited: %+v", st)
		}
		// Inventory then sees B (different serial at the address): A's
		// identity is not B's, so the FDB stays unconfirmed for A.
		r.inventoryOnce(t, tg)
		r.fdbOnce(t, tg)
		for _, loc := range r.locate(t) {
			if loc.Attribution == snmp.FDBConfirmed {
				var serial string
				if err := r.store.Reader().QueryRow(`SELECT value FROM device_evidence WHERE workspace_id='ws-a' AND device_id=? AND kind='serial' AND valid_to IS NULL`, loc.DeviceID).Scan(&serial); err != nil || serial != "SYN0000B999" {
					t.Fatalf("FDB attributed to a device that is not B: %+v serial=%q err=%v", loc, serial, err)
				}
			}
		}
	})
	t.Run("same name and model rebooted", func(t *testing.T) {
		r := setup(t)
		tg, dev := r.confirmedBaseline(t)
		epoch := r.locate(t)[0].BootEpoch
		r.setAccess(t, map[string]snmptest.Value{oidSysUpTime: {Type: gosnmp.TimeTicks, Value: uint32(100)}})
		r.fdbOnce(t, tg)
		wantUnconfirmed(t, "new boot epoch before inventory", r.locate(t))
		// Inventory accepts the new epoch; the FDB is confirmed again in it,
		// with no entry carried over from the old epoch.
		r.inventoryOnce(t, tg)
		r.fdbOnce(t, tg)
		got := r.locate(t)
		if len(got) != 1 || got[0].Attribution != snmp.FDBConfirmed || got[0].DeviceID != dev || got[0].BootEpoch == epoch {
			t.Fatalf("after reboot: %+v (old epoch %s)", got, epoch)
		}
	})
	t.Run("human decision and conflict", func(t *testing.T) {
		r := setup(t)
		tg, dev := r.confirmedBaseline(t)
		if err := r.store.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE devices SET identity_state='conflict' WHERE workspace_id='ws-a' AND id=?`, dev)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		r.fdbOnce(t, tg)
		wantUnconfirmed(t, "device in conflict", r.locate(t))
	})
	t.Run("frozen or ended port mapping", func(t *testing.T) {
		r := setup(t)
		tg, dev := r.confirmedBaseline(t)
		if err := r.store.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE port_index_map SET valid_to=valid_from WHERE workspace_id='ws-a' AND device_id=? AND if_index=10101`, dev)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		r.fdbOnce(t, tg)
		got := r.locate(t)
		if len(got) != 1 || got[0].Attribution != snmp.FDBConfirmed || got[0].PortMapped || got[0].PortID != "" || got[0].IfIndex != 10101 {
			t.Fatalf("unmapped ifIndex must keep no port: %+v", got)
		}
	})
	t.Run("status other than learned", func(t *testing.T) {
		r := setup(t)
		tg, _ := r.confirmedBaseline(t)
		r.setAccess(t, map[string]snmptest.Value{oidFDBStatus: {Type: gosnmp.Integer, Value: 4}}) // self
		r.fdbOnce(t, tg)
		if got := r.locate(t); len(got) != 0 {
			t.Fatalf("status self kept as a learned MAC: %+v", got)
		}
		r.setAccess(t, nil, oidFDBStatus)
		r.fdbOnce(t, tg)
		if got := r.locate(t); len(got) != 0 {
			t.Fatalf("missing status kept as a learned MAC: %+v", got)
		}
		if g := r.engine.Status().Gaps; g["fdb_not_learned"] == 0 || g["fdb_status_missing"] == 0 {
			t.Fatalf("gaps %+v", g)
		}
	})
}

// Revocation while an FDB read is publishing: Apply returns only after the
// publish ended and then forgets the target, so no entry survives it.
func TestFDBRevocationDuringPublish(t *testing.T) {
	r := setup(t)
	tg := r.accessFDB(t)
	r.inventoryOnce(t, tg)
	g := installGate(t, "before_fdb_publish")
	p := r.promptPeriodFor(ClassFDB)
	tg.InventoryPeriod, tg.FDBPeriod = 7*24*time.Hour+time.Minute, p
	if err := r.engine.Apply(context.Background(), Plan{Workspaces: []Workspace{{ID: "ws-a", Targets: []Target{tg}}}}); err != nil {
		t.Fatal(err)
	}
	g.wait(t)
	done := make(chan error, 1)
	go func() { done <- r.engine.Apply(context.Background(), Plan{Workspaces: []Workspace{{ID: "ws-a"}}}) }()
	select {
	case err := <-done:
		t.Fatalf("Apply returned during an FDB publish: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	g.open()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := r.locate(t); len(got) != 0 {
		t.Fatalf("revoked target's FDB survived: %+v", got)
	}
	if st := r.fdb.Stats(); st.Entries != 0 || st.Devices != 0 {
		t.Fatalf("cache after revocation: %+v", st)
	}
}
