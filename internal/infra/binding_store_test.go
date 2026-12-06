package infra

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// b0 seeds B0 identity rows directly (the attribution reads them only).
type b0 struct {
	t *testing.T
	s *storage.Store
}

func (b b0) exec(q string, args ...any) {
	b.t.Helper()
	if err := b.s.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(q, args...)
		return err
	}); err != nil {
		b.t.Fatal(err)
	}
}

func ts(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return timefmt.Format(t)
}

func (b b0) device(ws, id, identity, lifecycle string) {
	b.exec(`INSERT INTO devices (workspace_id,id,kind,role,identity_state,lifecycle,display_name,created_at,updated_at)
		VALUES (?,?,'firewall','firewall',?,?,?,?,?)`, ws, id, identity, lifecycle, id, ts(epoch0), ts(epoch0))
}

func (b b0) address(ws, dev, addr string, from, to time.Time) {
	b.exec(`INSERT INTO management_addresses (workspace_id,device_id,address,source,valid_from,valid_to) VALUES (?,?,?,'test',?,?)`,
		ws, dev, addr, ts(from), ts(to))
}

func (b b0) port(ws, dev, id, state string) {
	b.exec(`INSERT INTO ports (workspace_id,device_id,id,name_key,display_name,kind,state,created_at,updated_at)
		VALUES (?,?,?,?,?,'physical',?,?,?)`, ws, dev, id, id, id, state, ts(epoch0), ts(epoch0))
}

func (b b0) index(ws, dev, port string, idx int, epoch string, from, to time.Time) {
	b.exec(`INSERT INTO port_index_map (workspace_id,device_id,port_id,if_index,boot_epoch,valid_from,valid_to) VALUES (?,?,?,?,?,?,?)`,
		ws, dev, port, idx, epoch, ts(from), ts(to))
}

func (b b0) name(ws, port, name string, from, to time.Time) {
	b.exec(`INSERT INTO port_names (workspace_id,port_id,name,valid_from,valid_to) VALUES (?,?,?,?,?)`, ws, port, name, ts(from), ts(to))
}

// B2-R01: every binding comes from the B0 tables of the Workspace, and
// samples are attributed only inside a window the subject's device and
// port held without another holder.
func TestStoreAttributorB0Bindings(t *testing.T) {
	s := testutil.Store(t)
	for _, ws := range []string{"ws-a", "ws-b", "ws-off"} {
		testutil.Workspace(t, s, ws)
	}
	db := b0{t, s}
	db.exec(`UPDATE workspaces SET status='inactive' WHERE id='ws-off'`)
	from, now := end.Add(-17*time.Minute), end
	mid := end.Add(-8 * time.Minute)

	// ws-a fw: verified, WAN on ifIndex 1; ifIndex 5 reused by another port
	// at mid; port p-frozen lost its mapping at mid (hardware freeze).
	db.device("ws-a", "fw", "verified", "active")
	db.address("ws-a", "fw", "192.0.2.1", epoch0, time.Time{})
	db.port("ws-a", "fw", "p-wan", "present")
	db.index("ws-a", "fw", "p-wan", 1, "b1", epoch0, time.Time{})
	db.port("ws-a", "fw", "p-old", "present")
	db.port("ws-a", "fw", "p-new", "present")
	db.index("ws-a", "fw", "p-old", 5, "b1", epoch0, mid)
	db.index("ws-a", "fw", "p-new", 5, "b2", mid, time.Time{})
	db.port("ws-a", "fw", "p-frozen", "present")
	db.index("ws-a", "fw", "p-frozen", 7, "b1", epoch0, mid)
	db.port("ws-a", "fw", "p-conflict", "conflict")
	db.index("ws-a", "fw", "p-conflict", 9, "b1", epoch0, time.Time{})
	// Tunnel by name, and a name carried by two ports at once.
	db.port("ws-a", "fw", "p-tun", "present")
	db.index("ws-a", "fw", "p-tun", 12, "b1", epoch0, time.Time{})
	db.name("ws-a", "p-tun", "tunnel1", epoch0, time.Time{})
	db.port("ws-a", "fw", "p-dup1", "present")
	db.port("ws-a", "fw", "p-dup2", "present")
	db.index("ws-a", "fw", "p-dup1", 20, "b1", epoch0, time.Time{})
	db.index("ws-a", "fw", "p-dup2", 21, "b1", epoch0, time.Time{})
	db.name("ws-a", "p-dup1", "vlan20", epoch0, time.Time{})
	db.name("ws-a", "p-dup2", "Vlan20", epoch0, time.Time{})
	// Address replaced: old device held .2 until mid, new device after.
	db.device("ws-a", "old", "verified", "retired")
	db.device("ws-a", "new", "verified", "active")
	db.address("ws-a", "old", "192.0.2.2", epoch0, mid)
	db.address("ws-a", "new", "192.0.2.2", mid, time.Time{})
	db.port("ws-a", "new", "n-wan", "present")
	db.index("ws-a", "new", "n-wan", 1, "b1", epoch0, time.Time{})
	// Unconfirmed holders.
	db.device("ws-a", "prov", "provisional", "active")
	db.address("ws-a", "prov", "192.0.2.3", epoch0, time.Time{})
	db.device("ws-a", "gone", "verified", "retired")
	db.address("ws-a", "gone", "192.0.2.4", epoch0, time.Time{})
	// The same address held by both Workspaces at once (overlap), and an
	// address ws-b held until mid before ws-a took it.
	db.device("ws-b", "fw", "verified", "active")
	db.address("ws-b", "fw", "192.0.2.1", end.Add(-3*time.Minute), time.Time{})
	db.device("ws-a", "moved", "verified", "active")
	db.device("ws-b", "moved", "verified", "active")
	db.address("ws-b", "moved", "192.0.2.6", epoch0, mid)
	db.address("ws-a", "moved", "192.0.2.6", mid, time.Time{})

	subjects := []Subject{
		{Key: "wan", Address: "192.0.2.1", IfIndex: 1},
		{Key: "reuse", Address: "192.0.2.1", IfIndex: 5},
		{Key: "frozen", Address: "192.0.2.1", IfIndex: 7},
		{Key: "conflict", Address: "192.0.2.1", IfIndex: 9},
		{Key: "noport", Address: "192.0.2.1", IfIndex: 99},
		{Key: "tunnel", Address: "192.0.2.1", PortNames: []string{"tunnel1"}},
		{Key: "dupname", Address: "192.0.2.1", PortNames: []string{"vlan20"}},
		{Key: "replaced", Address: "192.0.2.2", IfIndex: 1},
		{Key: "prov", Address: "192.0.2.3"},
		{Key: "retired", Address: "192.0.2.4"},
		{Key: "unknown", Address: "192.0.2.5"},
		{Key: "moved", Address: "192.0.2.6"},
	}
	a := StoreAttributor{Store: s}
	b, err := a.Resolve(context.Background(), "ws-a", subjects, []string{"192.0.2.1", "192.0.2.50"}, from, now)
	if err != nil {
		t.Fatal(err)
	}
	at := func(key string, t0 time.Time) (Seg, bool) { return b.Get(key).SegmentAt(t0) }
	early, late := end.Add(-10*time.Minute), end.Add(-time.Minute)
	if !b.Active {
		t.Fatal("active workspace inactive")
	}
	// Overlap with ws-b from -3 m: attributable before, never after.
	if sg, ok := at("wan", early); !ok || sg.DeviceID != "fw" || sg.PortID != "p-wan" {
		t.Fatalf("wan before the overlap: %+v %v", sg, ok)
	}
	if _, ok := at("wan", late); ok {
		t.Fatal("sample attributed while another Workspace holds the address")
	}
	if h := b.Holders["192.0.2.1"]; len(h) != 2 || b.Holders["192.0.2.50"] != nil {
		t.Fatalf("holders %v", b.Holders)
	}
	// ifIndex reuse: each sample maps to the port holding the index then.
	if sg, _ := b.Get("reuse").Current(early); sg.PortID != "p-old" {
		t.Fatalf("reuse before %+v", sg)
	}
	if sg, _ := b.Get("reuse").Current(end.Add(-5 * time.Minute)); sg.PortID != "p-new" || sg.Epoch != "b2" {
		t.Fatalf("reuse after %+v", sg)
	}
	if _, ok := b.Get("frozen").Current(late); ok {
		t.Fatal("frozen port attributed after its mapping closed")
	}
	if _, ok := b.Get("frozen").Current(early); !ok {
		t.Fatal("frozen port lost its earlier window")
	}
	for key, want := range map[string]string{"conflict": BindingNoPort, "noport": BindingNoPort, "dupname": BindingAmbiguous,
		"prov": BindingUntrusted, "retired": BindingUntrusted, "unknown": BindingUnbound, "tunnel": BindingBound, "replaced": BindingBound} {
		if got := b.Get(key).State; got != want {
			t.Errorf("%s: state %s, want %s", key, got, want)
		}
	}
	if sg, ok := b.Get("tunnel").Current(late); !ok || sg.IfIndex != 12 || sg.PortID != "p-tun" {
		t.Fatalf("tunnel by name %+v", sg)
	}
	// Replacement: the new device only from mid; the old device's samples
	// are another holder's.
	if _, ok := at("replaced", early); ok {
		t.Fatal("old device's samples attributed to the replacement")
	}
	if sg, ok := at("replaced", late); !ok || sg.DeviceID != "new" {
		t.Fatalf("replacement %+v", sg)
	}
	// Moved between Workspaces: only after ws-a took it.
	if _, ok := at("moved", early); ok {
		t.Fatal("another Workspace's samples attributed")
	}
	if _, ok := at("moved", late); !ok {
		t.Fatal("moved address not attributed after the move")
	}
	// ws-b sees its own address only from its window and never ws-a's.
	bb, err := a.Resolve(context.Background(), "ws-b", []Subject{{Key: "wan", Address: "192.0.2.1", IfIndex: 1}, {Key: "moved", Address: "192.0.2.6"}}, nil, from, now)
	if err != nil {
		t.Fatal(err)
	}
	if bb.Get("wan").State != BindingNoPort {
		t.Fatalf("ws-b bound ws-a's port: %+v", bb.Get("wan"))
	}
	if _, ok := bb.Get("moved").SegmentAt(late); ok {
		t.Fatal("ws-b attributed after the address moved")
	}
	// Inactive Workspace: nothing bound.
	off, err := a.Resolve(context.Background(), "ws-off", subjects, nil, from, now)
	if err != nil || off.Active || len(off.By) != 0 {
		t.Fatalf("inactive workspace %+v %v", off, err)
	}
	// Cache invalidation: a binding change changes the fingerprint.
	fp := b.Get("wan").Fingerprint
	db.exec(`UPDATE port_index_map SET valid_to=? WHERE workspace_id='ws-a' AND port_id='p-wan'`, ts(late))
	b2, _ := a.Resolve(context.Background(), "ws-a", subjects, nil, from, now)
	if b2.Get("wan").Fingerprint == fp {
		t.Fatal("fingerprint unchanged after the binding changed")
	}
}
