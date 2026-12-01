package inventory_test

import (
	"database/sql"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Synthetic verification only: no real-device fixtures exist for these
// vendor and stack scenarios (D2).

func vendorObs(minute int, address, vendor, oid, serial string) identity.Observation {
	return identity.Observation{ObservedAt: testutil.Clock(minute), Source: "fixture", ManagementAddress: address,
		Hostname: "sw-" + address, Vendor: vendor, SysObjectID: oid, Serial: serial, BootEpoch: "b", Kind: "switch", Role: "access"}
}

func activeSerials(t *testing.T, repo *inventory.Repository, ws, id string) []string {
	t.Helper()
	var out []string
	for _, e := range device(t, repo, ws, id).Evidence {
		if e.Kind == "serial" && e.Confidence == "strong" && e.To == nil {
			out = append(out, e.Scope+":"+*e.Value)
		}
	}
	return out
}

// F-05: vendor spelling must neither split one device nor bypass policy 2.
func TestVendorAliasesNormaliseToOneIdentity(t *testing.T) {
	repo, _ := setup(t)
	first := ingest(t, repo, "ws-a", vendorObs(0, "192.0.2.1", "cisco", "", "FOC1111A1AA"))
	for i, spelling := range []string{"Cisco Systems", "CISCO SYSTEMS, INC.", "  cisco   systems  "} {
		res := ingest(t, repo, "ws-a", vendorObs(1+i, "192.0.2.1", spelling, "", "FOC1111A1AA"))
		if res.Decision.Action != identity.ActionAttach || res.Decision.DeviceID != first.Decision.DeviceID || res.AddressClosed {
			t.Fatalf("%q split the device: %+v", spelling, res.Decision)
		}
	}
	// sysObjectID enterprise 9 is Cisco too.
	res := ingest(t, repo, "ws-a", vendorObs(9, "192.0.2.1", "", "1.3.6.1.4.1.9.1.2066", "FOC1111A1AA"))
	if res.Decision.DeviceID != first.Decision.DeviceID {
		t.Fatalf("OID-derived vendor split the device: %+v", res.Decision)
	}
	if got := activeSerials(t, repo, "ws-a", first.Decision.DeviceID); len(got) != 1 || got[0] != "cisco:FOC1111A1AA" {
		t.Fatalf("active serials %v", got)
	}
}

func TestPolicy2HoldsAcrossVendorSpellings(t *testing.T) {
	repo, _ := setup(t)
	base := vendorObs(0, "192.0.2.1", "cisco", "", "FOC1111A1AA")
	base.ChassisID, base.ChassisVerified, base.ChassisIDSubtype = "02:00:00:00:00:01", true, identity.ChassisSubtypeMAC
	first := ingest(t, repo, "ws-a", base)
	swap := base
	swap.ObservedAt, swap.Vendor, swap.Serial = testutil.Clock(1), "Cisco Systems", "FOC2222B2BB"
	res := ingest(t, repo, "ws-a", swap)
	if res.Decision.ConflictType != identity.ConflictSameKind {
		t.Fatalf("chassis unchanged, serial changed, different vendor spelling must be a review: %+v", res.Decision)
	}
	if got := activeSerials(t, repo, "ws-a", first.Decision.DeviceID); len(got) != 1 || got[0] != "cisco:FOC1111A1AA" {
		t.Fatalf("conflicting serial attached: %v", got)
	}
}

func TestUnknownConflictingAndCrossVendorSerials(t *testing.T) {
	repo, _ := setup(t)
	// Unknown vendor: the serial is history, never identity.
	unknown := ingest(t, repo, "ws-a", vendorObs(0, "192.0.2.10", "Acme Widgets", "", "ACME00000001"))
	if unknown.Decision.IdentityState != "provisional" {
		t.Fatalf("unknown vendor serial became identity: %+v", unknown.Decision)
	}
	other := ingest(t, repo, "ws-a", vendorObs(1, "192.0.2.11", "Acme Widgets", "", "ACME00000001"))
	if other.Decision.Action != identity.ActionCreate || other.Decision.DeviceID == unknown.Decision.DeviceID {
		t.Fatalf("unknown-vendor serial merged two devices: %+v", other.Decision)
	}
	// sysObjectID says Cisco, text says Huawei: no identity at all.
	conflict := ingest(t, repo, "ws-a", vendorObs(2, "192.0.2.12", "Huawei", "1.3.6.1.4.1.9.1.1", "FOC5555E5EE"))
	if conflict.Decision.ConflictType != identity.ConflictVendor || conflict.Disposition != inventory.DispositionIsolated {
		t.Fatalf("vendor conflict not isolated: %+v", conflict)
	}
	// The same serial string under two different vendors is two devices.
	ciscoDev := ingest(t, repo, "ws-a", vendorObs(3, "192.0.2.13", "cisco", "", "SAME00000001"))
	hsDev := ingest(t, repo, "ws-a", vendorObs(4, "192.0.2.14", "Hillstone Networks", "", "SAME00000001"))
	if hsDev.Decision.Action != identity.ActionCreate || hsDev.Decision.DeviceID == ciscoDev.Decision.DeviceID {
		t.Fatalf("cross-vendor serial collision merged devices: %+v", hsDev.Decision)
	}
	// Placeholder serials under a known vendor are still not identity.
	for i, serial := range []string{"N/A", "0000000", "unknown", ""} {
		if res := ingest(t, repo, "ws-a", vendorObs(10+i, "192.0.2."+strconv.Itoa(100+i), "cisco", "", serial)); res.Decision.IdentityState == "verified" {
			t.Fatalf("placeholder serial %q became identity", serial)
		}
	}
}

func TestChassisSubtypeAndDuplicateSerial(t *testing.T) {
	repo, _ := setup(t)
	for i, subtype := range []string{identity.ChassisSubtypeLocal, identity.ChassisSubtypeNetworkAddress, identity.ChassisSubtypeInterfaceName, ""} {
		o := identity.Observation{ObservedAt: testutil.Clock(i), Source: "lldp", ManagementAddress: "198.51.100." + string(rune('1'+i)),
			ChassisID: "02:00:00:00:0a:01", ChassisVerified: true, ChassisIDSubtype: subtype, BootEpoch: "b", Kind: "switch", Role: "access"}
		if keys := o.StrongKeys(); len(keys) != 0 {
			t.Fatalf("chassis subtype %q produced strong keys", subtype)
		}
	}
	// One serial reported by two different chassis: conflict, not attach.
	a := vendorObs(10, "192.0.2.1", "cisco", "", "FOCDUP0001")
	a.ChassisID, a.ChassisVerified, a.ChassisIDSubtype = "02:00:00:00:00:a1", true, identity.ChassisSubtypeMAC
	first := ingest(t, repo, "ws-a", a)
	b := a
	b.ObservedAt, b.ManagementAddress, b.ChassisID = testutil.Clock(11), "192.0.2.2", "02:00:00:00:00:b2"
	dup := ingest(t, repo, "ws-a", b)
	if dup.Decision.Action != identity.ActionReview || dup.Decision.ConflictType != identity.ConflictSameKind {
		t.Fatalf("duplicate serial on another chassis must be reviewed: %+v", dup.Decision)
	}
	if devices, _ := allDevices(t, repo, "ws-a"); len(devices) != 1 || devices[0].ID != first.Decision.DeviceID {
		t.Fatalf("duplicate serial created or merged devices: %d", len(devices))
	}
}

func TestConcurrentDiscoveryWithVendorVariants(t *testing.T) {
	repo, _ := setup(t)
	spellings := []string{"cisco", "Cisco Systems", "cisco systems, inc.", "CISCO"}
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := repo.Ingest(ctx, "ws-a", vendorObs(i, "192.0.2.50", spellings[i%len(spellings)], "", "FOCCONC0001"))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	devices, _ := allDevices(t, repo, "ws-a")
	if len(devices) != 1 {
		t.Fatalf("concurrent discovery produced %d devices", len(devices))
	}
	// Workspace isolation: the same identity in ws-b is a separate device.
	res := ingest(t, repo, "ws-b", vendorObs(0, "192.0.2.50", "Cisco Systems", "", "FOCCONC0001"))
	if res.Decision.Action != identity.ActionCreate || res.Decision.DeviceID == devices[0].ID {
		t.Fatalf("workspace isolation: %+v", res.Decision)
	}
}

// F-08: reviews are deduplicated by evidence, bounded and final once resolved.
func TestReviewLifecycleDedupeCapacityAndFinality(t *testing.T) {
	repo, store := setup(t)
	prov := ingest(t, repo, "ws-a", identity.Observation{ObservedAt: testutil.Clock(0), Source: "fixture", ManagementAddress: "192.0.2.80",
		Hostname: "edge", BootEpoch: "b", Kind: "switch", Role: "access"})
	claim := func(minute int, serial string) inventory.IngestResult {
		return ingest(t, repo, "ws-a", vendorObs(minute, "192.0.2.80", "cisco", "", serial))
	}
	r1 := claim(1, "FOCAAAA0001")
	r2 := claim(2, "FOCBBBB0002")
	r1again := claim(3, "FOCAAAA0001")
	if r1.ReviewID == "" || r1.ReviewID == r2.ReviewID || r1again.ReviewID != r1.ReviewID {
		t.Fatalf("dedupe must separate different serials and merge repeats: %s %s %s", r1.ReviewID, r2.ReviewID, r1again.ReviewID)
	}
	reviews, _ := allReviews(t, repo, "ws-a")
	byID := map[string]inventory.ReviewView{}
	for _, r := range reviews {
		byID[r.ID] = r
	}
	if r := byID[r1.ReviewID]; r.Occurrences != 2 || r.ConflictType != identity.ConflictProvisionalStrong || r.LastSeen <= r.FirstSeen {
		t.Fatalf("merged review: %+v", r)
	}
	if d := device(t, repo, "ws-a", prov.Decision.DeviceID); d.IdentityState != "provisional" || len(d.Addresses) != 1 {
		t.Fatalf("provisional device changed by strong claims: %+v", d)
	}
	// Capacity: beyond the bound new conflicts are counted, never dropped silently.
	saved := inventory.MaxPendingReviews
	inventory.MaxPendingReviews = len(reviews)
	t.Cleanup(func() { inventory.MaxPendingReviews = saved })
	over := claim(4, "FOCCCCC0003")
	if !over.ReviewOverflow || over.ReviewID != "" || over.Disposition != inventory.DispositionIsolated {
		t.Fatalf("overflow: %+v", over)
	}
	var overflow int
	store.Reader().QueryRow(`SELECT review_overflow FROM workspace_state WHERE workspace_id='ws-a'`).Scan(&overflow)
	if overflow != 1 {
		t.Fatalf("overflow counter %d", overflow)
	}
	// Finality: resolution fields must match the state, and resolved is final.
	err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE identity_reviews SET state='resolved' WHERE id=?`, r2.ReviewID)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "resolution fields") {
		t.Fatalf("resolved without resolution accepted: %v", err)
	}
	err = store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE identity_reviews SET state='resolved', resolution='kept_separate', resolved_by='usr_x', resolved_at='now' WHERE id=?`, r2.ReviewID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE identity_reviews SET state='pending', resolution=NULL, resolved_by=NULL, resolved_at=NULL WHERE id=?`, r2.ReviewID)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "final") {
		t.Fatalf("resolved review reopened: %v", err)
	}
	// A new occurrence after resolution opens a new review instead of reviving the old one.
	if again := claim(5, "FOCBBBB0002"); again.ReviewID == r2.ReviewID {
		t.Fatal("resolved review was reused")
	}
}

// F-09: a provisional device keeps receiving observations without any
// weakening of identity rules.
func TestProvisionalContinuityRefreshesWithoutChangingIdentity(t *testing.T) {
	repo, store := setup(t)
	weak := func(minute int, host, oid string, itfs ...identity.Interface) identity.Observation {
		return identity.Observation{ObservedAt: testutil.Clock(minute), Source: "icmp+snmp", ManagementAddress: "192.0.2.90",
			Hostname: host, SysObjectID: oid, BootEpoch: "b1", Kind: "ap", Role: "ap", Interfaces: itfs, CompleteInterfaces: true}
	}
	first := ingest(t, repo, "ws-a", weak(0, "ap-1", "1.3.6.1.4.1.41112.1.6", itf(1, "eth0", 6)))
	id := first.Decision.DeviceID
	second := ingest(t, repo, "ws-a", weak(5, "ap-1", "1.3.6.1.4.1.41112.1.6", itf(1, "eth0", 6), itf(2, "eth1", 6)))
	if second.Decision.Action != identity.ActionRefresh || second.Disposition != inventory.DispositionRefreshed ||
		second.Decision.DeviceID != id || second.PortsCreated != 0 || second.IndexChanges != 0 {
		t.Fatalf("identical weak evidence must refresh the live view only: %+v", second)
	}
	d := device(t, repo, "ws-a", id)
	if d.IdentityState != "provisional" || d.LastSeenAt == nil || *d.LastSeenAt != timefmt.Format(testutil.Clock(5)) {
		t.Fatalf("refresh must advance last_seen and keep provisional: %+v", d)
	}
	// R-03: the new interface is visible in the live view, not in the
	// stable ports.
	if d.Live == nil || len(d.Live.Interfaces) != 2 || d.Live.Continuity != "weak_consistent" {
		t.Fatalf("live view must show the current interfaces: %+v", d.Live)
	}
	ports, _ := allPorts(t, repo, "ws-a", id)
	if len(ports) != 1 {
		t.Fatalf("weak evidence changed stable ports: %d ports", len(ports))
	}
	// Possible replacement (different model OID): isolated, device untouched.
	replaced := ingest(t, repo, "ws-a", weak(6, "ap-1", "1.3.6.1.4.1.41112.1.99", itf(1, "eth0", 6)))
	if replaced.Disposition != inventory.DispositionIsolated || replaced.ReviewID == "" {
		t.Fatalf("different model at the same address must be isolated: %+v", replaced)
	}
	// Renamed hostname: no continuity either.
	renamed := ingest(t, repo, "ws-a", weak(7, "ap-renamed", "1.3.6.1.4.1.41112.1.6"))
	if renamed.Disposition != inventory.DispositionIsolated {
		t.Fatalf("changed hostname must be isolated: %+v", renamed)
	}
	// A late observation is logged but never rolls state back.
	late := ingest(t, repo, "ws-a", weak(1, "ap-1", "1.3.6.1.4.1.41112.1.6", itf(1, "eth0", 6)))
	if late.Disposition != inventory.DispositionLate {
		t.Fatalf("late observation: %+v", late)
	}
	if ports, _ := allPorts(t, repo, "ws-a", id); len(ports) != 1 || ports[0].State != "present" {
		t.Fatalf("late observation changed ports: %+v", ports)
	}
	if d := device(t, repo, "ws-a", id); d.Live.ObservedAt != timefmt.Format(testutil.Clock(5)) {
		t.Fatalf("late observation rolled the live view back: %+v", d.Live)
	}
	// First strong evidence at the provisional address: review, no upgrade.
	strong := weak(8, "ap-1", "1.3.6.1.4.1.41112.1.6")
	strong.Vendor, strong.Serial = "ubiquiti", "UBNTSER0001"
	if res := ingest(t, repo, "ws-a", strong); res.Decision.ConflictType != identity.ConflictProvisionalStrong {
		t.Fatalf("strong claim on a provisional device must be reviewed: %+v", res.Decision)
	}
	if d := device(t, repo, "ws-a", id); d.IdentityState != "provisional" {
		t.Fatal("provisional device was upgraded")
	}
	stats, err := repo.ObservationsFor(ctx, "ws-a", id)
	if err != nil || stats.Dispositions[inventory.DispositionCreated] != 1 || stats.Dispositions[inventory.DispositionRefreshed] != 1 ||
		stats.Dispositions[inventory.DispositionLate] != 1 {
		t.Fatalf("observation log: %+v %v", stats, err)
	}
	var isolated int
	store.Reader().QueryRow(`SELECT count(*) FROM device_observations WHERE workspace_id='ws-a' AND disposition='isolated' AND device_id IS NULL AND review_id IS NOT NULL`).Scan(&isolated)
	if isolated != 3 {
		t.Fatalf("isolated observations: %d", isolated)
	}
}

func TestProvisionalContinuityIsNeverGrantedToVerifiedOrAmbiguousDevices(t *testing.T) {
	repo, _ := setup(t)
	// Verified device: weak repeat must not attach.
	ingest(t, repo, "ws-a", vendorObs(0, "192.0.2.1", "cisco", "", "FOC1111A1AA"))
	weakRepeat := vendorObs(1, "192.0.2.1", "", "", "")
	if res := ingest(t, repo, "ws-a", weakRepeat); res.Decision.Action != identity.ActionReview {
		t.Fatalf("weak evidence refreshed a verified device: %+v", res.Decision)
	}
	// Two provisional devices share a hostname: ambiguous, no refresh.
	ingest(t, repo, "ws-a", identity.Observation{ObservedAt: testutil.Clock(2), Source: "s", ManagementAddress: "192.0.2.2", Hostname: "dup", BootEpoch: "b", Kind: "switch", Role: "access"})
	ingest(t, repo, "ws-a", identity.Observation{ObservedAt: testutil.Clock(3), Source: "s", ManagementAddress: "192.0.2.3", Hostname: "other", BootEpoch: "b", Kind: "switch", Role: "access"})
	// Make the second device also hold hostname "dup" through history? Not
	// possible via weak evidence; instead observe 192.0.2.3 as "dup": the
	// hostname now matches a different device than the address holder.
	if res := ingest(t, repo, "ws-a", identity.Observation{ObservedAt: testutil.Clock(4), Source: "s", ManagementAddress: "192.0.2.3", Hostname: "dup",
		BootEpoch: "b", Kind: "switch", Role: "access"}); res.Decision.Action != identity.ActionReview {
		t.Fatalf("hostname of another device at this address must be reviewed: %+v", res.Decision)
	}
	// Empty hostname: no continuity basis.
	ingest(t, repo, "ws-a", identity.Observation{ObservedAt: testutil.Clock(5), Source: "s", ManagementAddress: "192.0.2.4", BootEpoch: "b", Kind: "server", Role: "server"})
	if res := ingest(t, repo, "ws-a", identity.Observation{ObservedAt: testutil.Clock(6), Source: "s", ManagementAddress: "192.0.2.4", BootEpoch: "b", Kind: "server", Role: "server"}); res.Decision.Action != identity.ActionReview {
		t.Fatalf("observation without hostname refreshed a device: %+v", res.Decision)
	}
}

func TestConcurrentProvisionalObservationsDoNotRegress(t *testing.T) {
	repo, _ := setup(t)
	first := ingest(t, repo, "ws-a", identity.Observation{ObservedAt: testutil.Clock(0), Source: "s", ManagementAddress: "192.0.2.70",
		Hostname: "ap-c", BootEpoch: "b", Kind: "ap", Role: "ap"})
	var wg sync.WaitGroup
	for i := 1; i <= 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			repo.Ingest(ctx, "ws-a", identity.Observation{ObservedAt: testutil.Clock(i), Source: "s", ManagementAddress: "192.0.2.70",
				Hostname: "ap-c", BootEpoch: "b", Kind: "ap", Role: "ap"})
		}(i)
	}
	wg.Wait()
	d := device(t, repo, "ws-a", first.Decision.DeviceID)
	if d.LastSeenAt == nil || *d.LastSeenAt != timefmt.Format(testutil.Clock(30)) || d.IdentityState != "provisional" {
		t.Fatalf("last_seen regressed or identity changed: %+v", d)
	}
}

func TestObservationLogSurvivesReopenAndIsBounded(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/monitor.db"
	s, err := storage.Open(ctx, path, storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Workspace(t, s, "ws-a")
	repo := inventory.New(s).WithClock(func() time.Time { return testutil.Clock(0) })
	first := ingest(t, repo, "ws-a", identity.Observation{ObservedAt: testutil.Clock(0), Source: "s", ManagementAddress: "192.0.2.5",
		Hostname: "p", BootEpoch: "b", Kind: "ap", Role: "ap"})
	s.Close()
	s2, err := storage.Open(ctx, path, storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	repo2 := inventory.New(s2).WithClock(func() time.Time { return testutil.Clock(0).Add(8 * 24 * time.Hour) })
	if res := ingest(t, repo2, "ws-a", identity.Observation{ObservedAt: testutil.Clock(10), Source: "s", ManagementAddress: "192.0.2.5",
		Hostname: "p", BootEpoch: "b", Kind: "ap", Role: "ap"}); res.Decision.DeviceID != first.Decision.DeviceID {
		t.Fatalf("continuity lost across restart: %+v", res.Decision)
	}
	removed, err := repo2.PruneObservations(ctx, "ws-a")
	if err != nil || removed != 1 {
		t.Fatalf("age-based pruning removed %d (%v)", removed, err)
	}
}

// Reviewer mutant M11: only a complete interface walk may mark ports absent;
// a partial walk (timeout, bulk truncation) must leave unseen ports present.
func TestPartialInterfaceWalkNeverMarksPortsAbsent(t *testing.T) {
	repo, _ := setup(t)
	obs := vendorObs(0, "192.0.2.30", "cisco", "", "FOC3030C3CC")
	obs.CompleteInterfaces = true
	obs.Interfaces = []identity.Interface{{IfIndex: 1, Name: "Gi1/0/1", Type: 6}, {IfIndex: 2, Name: "Gi1/0/2", Type: 6}}
	first := ingest(t, repo, "ws-a", obs)
	partial := obs
	partial.ObservedAt, partial.CompleteInterfaces = testutil.Clock(1), false
	partial.Interfaces = []identity.Interface{{IfIndex: 1, Name: "Gi1/0/1", Type: 6}}
	ingest(t, repo, "ws-a", partial)
	ports, err := allPorts(t, repo, "ws-a", first.Decision.DeviceID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ports {
		if p.State != "present" {
			t.Fatalf("partial walk changed %s to %s", p.DisplayName, p.State)
		}
	}
	complete := partial
	complete.ObservedAt, complete.CompleteInterfaces = testutil.Clock(2), true
	ingest(t, repo, "ws-a", complete)
	ports, _ = allPorts(t, repo, "ws-a", first.Decision.DeviceID)
	absent := 0
	for _, p := range ports {
		if p.State == "absent" {
			absent++
		}
	}
	if absent != 1 {
		t.Fatalf("complete walk must mark exactly the missing port absent, got %d", absent)
	}
}

// Reviewer mutant M14: an ifIndex taken over by another port is released
// from its previous holder first, whatever order the walk reports ports in.
func TestReusedIfIndexIsReleasedFromItsHolder(t *testing.T) {
	repo, _ := setup(t)
	obs := vendorObs(0, "192.0.2.40", "cisco", "", "FOC4040D4DD")
	obs.CompleteInterfaces = true
	obs.Interfaces = []identity.Interface{itf(5, "Gi1/0/1", 6), itf(6, "Gi1/0/2", 6)}
	first := ingest(t, repo, "ws-a", obs)
	// Gi1/0/2 is listed first and takes ifIndex 5 while Gi1/0/1 still holds it.
	obs.ObservedAt = testutil.Clock(1)
	obs.Interfaces = []identity.Interface{itf(5, "Gi1/0/2", 6), itf(7, "Gi1/0/1", 6)}
	if _, err := repo.Ingest(ctx, "ws-a", obs); err != nil {
		t.Fatalf("index takeover must succeed: %v", err)
	}
	ports, _ := allPorts(t, repo, "ws-a", first.Decision.DeviceID)
	active := map[string]int{}
	for _, p := range ports {
		for _, ix := range p.Indexes {
			if ix.To == nil {
				active[p.DisplayName] = ix.IfIndex
			}
		}
	}
	if active["Gi1/0/2"] != 5 || active["Gi1/0/1"] != 7 {
		t.Fatalf("active ifIndex mapping after takeover: %v", active)
	}
}
