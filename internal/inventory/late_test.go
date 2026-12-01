package inventory_test

import (
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func minute(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }

func strongAt(m int, address, serial string) identity.Observation {
	o := vendorObs(0, address, "cisco", "", serial)
	o.ObservedAt = minute(m)
	o.Hostname = "sw-" + serial
	return o
}

func timefmtFormat(t time.Time) string { return timefmt.Format(t) }

func activeAddr(t *testing.T, repo *inventory.Repository, id string) string {
	t.Helper()
	for _, a := range device(t, repo, "ws-a", id).Addresses {
		if a.To == nil {
			return a.Address
		}
	}
	return ""
}

// R-09, the review scenario: A holds X at 10:00 and moves to Y at 10:05; B
// holds X from 10:10 and confirms it at 10:20; a strong observation of A at
// X from 10:15 then arrives late. It is logged (evidence kept) but does not
// take X back; B keeps X, A keeps Y. A newer observation still moves it.
func TestLateStrongObservationNeverTakesBackAnAddress(t *testing.T) {
	repo, store := setup(t)
	a := ingest(t, repo, "ws-a", strongAt(0, "192.0.2.10", "FOCAAAA0001")).Decision.DeviceID
	ingest(t, repo, "ws-a", strongAt(5, "192.0.2.20", "FOCAAAA0001"))
	b := ingest(t, repo, "ws-a", strongAt(10, "192.0.2.10", "FOCBBBB0002")).Decision.DeviceID
	ingest(t, repo, "ws-a", strongAt(20, "192.0.2.10", "FOCBBBB0002"))
	late := ingest(t, repo, "ws-a", strongAt(15, "192.0.2.10", "FOCAAAA0001"))
	if late.Disposition != inventory.DispositionLate || late.AddressClosed {
		t.Fatalf("late observation must not apply: %+v", late)
	}
	if activeAddr(t, repo, a) != "192.0.2.20" || activeAddr(t, repo, b) != "192.0.2.10" {
		t.Fatalf("address ownership rolled back: A=%q B=%q", activeAddr(t, repo, a), activeAddr(t, repo, b))
	}
	var kept int
	store.Reader().QueryRow(`SELECT count(*) FROM device_observations WHERE workspace_id='ws-a' AND device_id=? AND disposition='late'`, a).Scan(&kept)
	if kept != 1 {
		t.Fatalf("late evidence must be kept: %d", kept)
	}
	if d := device(t, repo, "ws-a", a); *d.LastSeenAt != timefmtFormat(minute(5)) {
		t.Fatalf("late observation advanced A's last_seen: %s", *d.LastSeenAt)
	}
	// A genuinely newer observation of A at X (after B's 10:20) moves it.
	moved := ingest(t, repo, "ws-a", strongAt(25, "192.0.2.10", "FOCAAAA0001"))
	if moved.Disposition != inventory.DispositionAttached || activeAddr(t, repo, a) != "192.0.2.10" || activeAddr(t, repo, b) != "" {
		t.Fatalf("a newer move must still apply: %+v A=%q B=%q", moved.Decision, activeAddr(t, repo, a), activeAddr(t, repo, b))
	}
}

// A new identity observed late at an address confirmed by another device
// afterwards is created, but without taking the address.
func TestLateNewIdentityIsCreatedWithoutTheAddress(t *testing.T) {
	repo, _ := setup(t)
	b := ingest(t, repo, "ws-a", strongAt(10, "192.0.2.10", "FOCBBBB0002")).Decision.DeviceID
	ingest(t, repo, "ws-a", strongAt(20, "192.0.2.10", "FOCBBBB0002"))
	c := ingest(t, repo, "ws-a", strongAt(15, "192.0.2.10", "FOCCCCC0003"))
	if c.Decision.Action != identity.ActionCreate || c.AddressClosed {
		t.Fatalf("late new identity: %+v", c)
	}
	if activeAddr(t, repo, b) != "192.0.2.10" || activeAddr(t, repo, c.Decision.DeviceID) != "" {
		t.Fatalf("late creation took the address: B=%q C=%q", activeAddr(t, repo, b), activeAddr(t, repo, c.Decision.DeviceID))
	}
	// When the address was last confirmed before the new identity, the
	// replacement applies as before.
	d := ingest(t, repo, "ws-a", strongAt(30, "192.0.2.10", "FOCDDDD0004"))
	if activeAddr(t, repo, d.Decision.DeviceID) != "192.0.2.10" || activeAddr(t, repo, b) != "" {
		t.Fatal("a current replacement must still move the address")
	}
}

// A late conflicting observation is reviewed (evidence kept) but does not
// mark a device that has been seen consistently since; a current one does.
func TestLateConflictDoesNotMarkANewerDevice(t *testing.T) {
	repo, _ := setup(t)
	base := strongAt(0, "192.0.2.30", "FOCEEEE0005")
	base.ChassisID, base.ChassisVerified, base.ChassisIDSubtype = "02:00:00:00:00:30", true, identity.ChassisSubtypeMAC
	id := ingest(t, repo, "ws-a", base).Decision.DeviceID
	base.ObservedAt = minute(20)
	ingest(t, repo, "ws-a", base)
	conflict := base
	conflict.ObservedAt, conflict.Serial = minute(15), "FOCFFFF0006" // same chassis, other serial, older
	res := ingest(t, repo, "ws-a", conflict)
	if res.ReviewID == "" {
		t.Fatalf("late conflict must still be reviewed: %+v", res)
	}
	if d := device(t, repo, "ws-a", id); d.IdentityState != "verified" {
		t.Fatalf("late conflict marked a device seen consistently since: %s", d.IdentityState)
	}
	conflict.ObservedAt = minute(25)
	ingest(t, repo, "ws-a", conflict)
	if d := device(t, repo, "ws-a", id); d.IdentityState != "conflict" {
		t.Fatalf("a current conflict must mark the device: %s", d.IdentityState)
	}
}

// A late neighbour observation of old cabling never undoes a newer rewire.
func TestLateLinkObservationNeverUndoesARewire(t *testing.T) {
	repo, _ := setup(t)
	a := ingest(t, repo, "ws-a", chassisObs(0, "192.0.2.1", "02:00:00:00:00:0a", "Gi1/0/1"))
	ingest(t, repo, "ws-a", chassisObs(0, "192.0.2.2", "02:00:00:00:00:0b", "Gi1/0/24"))
	ingest(t, repo, "ws-a", chassisObs(0, "192.0.2.3", "02:00:00:00:00:0c", "Gi1/0/48"))
	link := func(m int, mac, remote string) inventory.LinkResult {
		res, err := repo.IngestLink(ctx, "ws-a", inventory.LinkObservation{ObservedAt: minute(m), Source: "lldp", LocalDeviceID: a.Decision.DeviceID,
			LocalPort: "Gi1/0/1", RemoteChassisID: mac, RemotePort: remote, HoldTime: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	ab := link(0, "02:00:00:00:00:0b", "Gi1/0/24")
	ac := link(10, "02:00:00:00:00:0c", "Gi1/0/48")
	late := link(5, "02:00:00:00:00:0b", "Gi1/0/24")
	if late.LinkID != "" || len(late.Replaced) != 0 {
		t.Fatalf("late observation rewired: %+v", late)
	}
	active, _ := allLinks(t, repo, "ws-a", false)
	if len(active) != 1 || active[0].ID != ac.LinkID || active[0].ID == ab.LinkID {
		t.Fatalf("newer cabling must stay active: %+v", active)
	}
	// A newer observation of the old cabling still rewires.
	if again := link(20, "02:00:00:00:00:0b", "Gi1/0/24"); len(again.Replaced) != 1 {
		t.Fatalf("a newer rewire must apply: %+v", again)
	}
}
