package inventory_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

var ctx = context.Background()

func setup(t *testing.T) (*inventory.Repository, *storage.Store) {
	t.Helper()
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	testutil.Workspace(t, s, "ws-b")
	return inventory.New(s), s
}

// Paging helpers: tests read every page through the bounded API.
func allDevices(t *testing.T, repo *inventory.Repository, ws string) ([]inventory.DeviceView, error) {
	t.Helper()
	var out []inventory.DeviceView
	page := inventory.Page{Limit: 7}
	for {
		items, next, err := repo.DevicesPage(ctx, ws, page)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		if next == "" {
			return out, nil
		}
		page.After = next
	}
}

func allPorts(t *testing.T, repo *inventory.Repository, ws, device string) ([]inventory.PortView, error) {
	t.Helper()
	var out []inventory.PortView
	page := inventory.Page{Limit: 3}
	for {
		items, next, err := repo.PortsPage(ctx, ws, device, page)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		if next == "" {
			return out, nil
		}
		page.After = next
	}
}

func allLinks(t *testing.T, repo *inventory.Repository, ws string, expired bool) ([]inventory.LinkView, error) {
	t.Helper()
	items, next, err := repo.LinksPage(ctx, ws, expired, inventory.Page{Limit: inventory.MaxPageSize})
	if next != "" {
		t.Fatal("unexpected second page")
	}
	return items, err
}

func allReviews(t *testing.T, repo *inventory.Repository, ws string) ([]inventory.ReviewView, error) {
	t.Helper()
	items, _, err := repo.ReviewsPage(ctx, ws, "", inventory.Page{Limit: inventory.MaxPageSize})
	return items, err
}

func allBindings(t *testing.T, repo *inventory.Repository, ws string) ([]inventory.BindingView, error) {
	t.Helper()
	items, _, err := repo.BindingsPage(ctx, ws, inventory.Page{Limit: inventory.MaxPageSize})
	return items, err
}

func core(minute int, address, serial, host string, itfs ...identity.Interface) identity.Observation {
	return identity.Observation{ObservedAt: testutil.Clock(minute), Source: "fixture", ManagementAddress: address,
		Hostname: host, SysObjectID: "1.3.6.1.4.1.9.1.2066", Vendor: "cisco", Serial: serial, BootEpoch: "boot-1",
		Kind: "switch", Role: "core", Interfaces: itfs, CompleteInterfaces: true}
}

func itf(index int, name string, ifType int) identity.Interface {
	return identity.Interface{IfIndex: index, Name: name, Type: ifType}
}

func ingest(t *testing.T, repo *inventory.Repository, ws string, obs identity.Observation) inventory.IngestResult {
	t.Helper()
	res, err := repo.Ingest(ctx, ws, obs)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func device(t *testing.T, repo *inventory.Repository, ws, id string) inventory.DeviceView {
	t.Helper()
	d, err := repo.Device(ctx, ws, id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func activeAddress(d inventory.DeviceView) string {
	for _, a := range d.Addresses {
		if a.To == nil {
			return a.Address
		}
	}
	return ""
}

func portByKey(t *testing.T, repo *inventory.Repository, ws, dev, key string) inventory.PortView {
	t.Helper()
	ports, err := allPorts(t, repo, ws, dev)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ports {
		if p.NameKey == key {
			return p
		}
	}
	t.Fatalf("port %s not found on %s", key, dev)
	return inventory.PortView{}
}

func eventKinds(t *testing.T, repo *inventory.Repository, ws string) []string {
	t.Helper()
	events, _, err := repo.EventsPage(ctx, ws, inventory.Page{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func TestSameDeviceSurvivesAddressAndHostnameChange(t *testing.T) {
	repo, _ := setup(t)
	first := ingest(t, repo, "ws-a", core(0, "192.0.2.1", "FOC1111A1AA", "core-1"))
	if first.Decision.Action != identity.ActionCreate || first.Decision.IdentityState != "verified" {
		t.Fatalf("first observation: %+v", first.Decision)
	}
	second := ingest(t, repo, "ws-a", core(10, "192.0.2.9", "FOC1111A1AA", "core-renamed"))
	if second.Decision.Action != identity.ActionAttach || second.Decision.DeviceID != first.Decision.DeviceID {
		t.Fatalf("serial match must attach to the same device: %+v", second.Decision)
	}
	d := device(t, repo, "ws-a", first.Decision.DeviceID)
	if activeAddress(d) != "192.0.2.9" || len(d.Addresses) != 2 || d.Addresses[0].To == nil {
		t.Fatalf("address history not kept: %+v", d.Addresses)
	}
	if d.DisplayName != "core-renamed" {
		t.Fatalf("display name %q", d.DisplayName)
	}
	var hostnames []string
	for _, e := range d.Evidence {
		if e.Kind == "hostname" {
			hostnames = append(hostnames, *e.Value)
		}
	}
	if strings.Join(hostnames, ",") != "core-1,core-renamed" {
		t.Fatalf("hostname history %v", hostnames)
	}
	kinds := eventKinds(t, repo, "ws-a")
	if !contains(kinds, "address_changed") || !contains(kinds, "hostname_changed") {
		t.Fatalf("change log missing events: %v", kinds)
	}
}

func TestReplacementAtReusedAddressDoesNotInheritHistory(t *testing.T) {
	repo, _ := setup(t)
	old := ingest(t, repo, "ws-a", core(0, "192.0.2.1", "FOC1111A1AA", "core-1", itf(10101, "Gi1/0/1", 6)))
	// Same IP, same hostname, same model: a spare chassis with a new serial.
	replacement := ingest(t, repo, "ws-a", core(30, "192.0.2.1", "FOC2222B2BB", "core-1", itf(10101, "Gi1/0/1", 6)))
	if replacement.Decision.Action != identity.ActionCreate || replacement.Decision.DeviceID == old.Decision.DeviceID {
		t.Fatalf("replacement must be a new device: %+v", replacement.Decision)
	}
	if replacement.Decision.ReleaseFrom != old.Decision.DeviceID || !replacement.AddressClosed {
		t.Fatalf("address must move from the old device: %+v", replacement)
	}
	oldView := device(t, repo, "ws-a", old.Decision.DeviceID)
	newView := device(t, repo, "ws-a", replacement.Decision.DeviceID)
	if activeAddress(oldView) != "" || activeAddress(newView) != "192.0.2.1" {
		t.Fatalf("active address: old=%q new=%q", activeAddress(oldView), activeAddress(newView))
	}
	oldPort := portByKey(t, repo, "ws-a", old.Decision.DeviceID, "gigabitethernet1/0/1")
	newPort := portByKey(t, repo, "ws-a", replacement.Decision.DeviceID, "gigabitethernet1/0/1")
	if oldPort.ID == newPort.ID {
		t.Fatal("replacement inherited the old device's port identity")
	}
	if len(newView.Addresses) != 1 || newView.Addresses[0].From != timefmt.Format(testutil.Clock(30)) {
		t.Fatalf("new device must not inherit address history: %+v", newView.Addresses)
	}
}

func TestWeakEvidenceNeverMergesHistory(t *testing.T) {
	repo, _ := setup(t)
	first := ingest(t, repo, "ws-a", core(0, "192.0.2.1", "FOC1111A1AA", "core-1"))
	// No serial, same IP and hostname: must not attach.
	weak := core(5, "192.0.2.1", "", "core-1")
	res := ingest(t, repo, "ws-a", weak)
	if res.Decision.Action != identity.ActionReview || res.ReviewID == "" {
		t.Fatalf("weak-only match must go to review: %+v", res.Decision)
	}
	if len(res.Decision.Candidates) != 1 || res.Decision.Candidates[0] != first.Decision.DeviceID {
		t.Fatalf("review candidates %v", res.Decision.Candidates)
	}
	// Repeated weak polls reuse the pending review.
	again := ingest(t, repo, "ws-a", core(6, "192.0.2.1", "", "core-1"))
	if again.ReviewID != res.ReviewID {
		t.Fatal("identical pending reviews must be deduplicated")
	}
	// Hostname alone on another address also does not merge.
	hostOnly := ingest(t, repo, "ws-a", core(7, "192.0.2.77", "", "core-1"))
	if hostOnly.Decision.Action != identity.ActionReview {
		t.Fatalf("hostname-only match attached: %+v", hostOnly.Decision)
	}
	devices, _ := allDevices(t, repo, "ws-a")
	if len(devices) != 1 {
		t.Fatalf("weak evidence created or merged devices: %d", len(devices))
	}
}

func TestProvisionalDeviceCannotBeUpgradedByAddressAlone(t *testing.T) {
	repo, _ := setup(t)
	prov := ingest(t, repo, "ws-a", core(0, "192.0.2.50", "", "edge-x"))
	if prov.Decision.Action != identity.ActionCreate || prov.Decision.IdentityState != "provisional" {
		t.Fatalf("expected provisional create: %+v", prov.Decision)
	}
	strong := ingest(t, repo, "ws-a", core(5, "192.0.2.50", "FOC3333C3CC", "edge-x"))
	if strong.Decision.Action != identity.ActionReview {
		t.Fatalf("strong identity at a provisional device's address must be reviewed: %+v", strong.Decision)
	}
	d := device(t, repo, "ws-a", prov.Decision.DeviceID)
	if d.IdentityState != "provisional" || activeAddress(d) != "192.0.2.50" {
		t.Fatalf("provisional device changed: %+v", d)
	}
}

func TestConflictingStrongEvidenceFailsClosed(t *testing.T) {
	repo, _ := setup(t)
	obs := func(minute int, address, serial, mac, role string) identity.Observation {
		return identity.Observation{ObservedAt: testutil.Clock(minute), Source: "fixture", ManagementAddress: address,
			Vendor: "cisco", Serial: serial, ChassisID: mac, ChassisVerified: true, ChassisIDSubtype: identity.ChassisSubtypeMAC,
			BootEpoch: "b", Kind: "switch", Role: role}
	}
	a := ingest(t, repo, "ws-a", obs(0, "192.0.2.1", "FOC1111A1AA", "02:00:00:00:00:01", "core"))
	b := ingest(t, repo, "ws-a", obs(1, "192.0.2.2", "FOC2222B2BB", "02:00:00:00:00:02", "access"))
	// Policy 2: chassis of A unchanged, serial changed (supervisor swap,
	// stack switchover, replacement or misreport): review, A becomes
	// 'conflict', nothing of the new serial is recorded on A.
	swap := ingest(t, repo, "ws-a", obs(2, "192.0.2.1", "FOC9999Z9ZZ", "02:00:00:00:00:01", "core"))
	if swap.Decision.Action != identity.ActionReview || swap.Decision.ConflictType != identity.ConflictSameKind ||
		swap.Disposition != inventory.DispositionIsolated {
		t.Fatalf("same-kind conflict must be reviewed and isolated: %+v", swap)
	}
	if d := device(t, repo, "ws-a", a.Decision.DeviceID); d.IdentityState != "conflict" {
		t.Fatalf("device A must be marked conflict, got %s", d.IdentityState)
	}
	// While A is in conflict even its own unchanged evidence is reviewed, not attached.
	again := ingest(t, repo, "ws-a", obs(3, "192.0.2.1", "FOC1111A1AA", "02:00:00:00:00:01", "core"))
	if again.Decision.ConflictType != identity.ConflictDeviceInConflict {
		t.Fatalf("a device in conflict must not attach until resolved: %+v", again.Decision)
	}
	// Serial of B with chassis of a third device C: two devices match.
	c := ingest(t, repo, "ws-a", obs(4, "192.0.2.3", "FOC3333C3CC", "02:00:00:00:00:03", "access"))
	mixed := ingest(t, repo, "ws-a", obs(5, "192.0.2.4", "FOC2222B2BB", "02:00:00:00:00:03", "core"))
	if mixed.Decision.ConflictType != identity.ConflictMultipleStrong || len(mixed.Decision.Candidates) != 2 {
		t.Fatalf("multi-device strong match must be reviewed: %+v", mixed.Decision)
	}
	for _, id := range []string{b.Decision.DeviceID, c.Decision.DeviceID} {
		if d := device(t, repo, "ws-a", id); d.IdentityState != "conflict" {
			t.Fatalf("%s must be in conflict after a multi-device match", id)
		}
	}
	for _, id := range []string{a.Decision.DeviceID, b.Decision.DeviceID, c.Decision.DeviceID} {
		d := device(t, repo, "ws-a", id)
		for _, e := range d.Evidence {
			if e.Kind == "serial" && e.To == nil && *e.Value == "FOC9999Z9ZZ" {
				t.Fatal("conflicting serial was recorded")
			}
		}
		if len(d.Addresses) != 1 {
			t.Fatalf("%s address history changed by a reviewed observation: %+v", id, d.Addresses)
		}
	}
	reviews, _ := allReviews(t, repo, "ws-a")
	if len(reviews) != 3 {
		t.Fatalf("expected 3 pending reviews, got %d", len(reviews))
	}
	if identity.RetirementEligible("conflict", "unreachable") || identity.RetirementEligible("provisional", "unreachable") ||
		identity.RetirementEligible("verified", "unknown") {
		t.Fatal("unknown, provisional or conflicting identity must never be retirement eligible")
	}
}

func TestDifferentModelWithSameSerialIsReviewed(t *testing.T) {
	repo, _ := setup(t)
	ingest(t, repo, "ws-a", core(0, "192.0.2.1", "FOC1111A1AA", "core-1"))
	other := core(1, "192.0.2.1", "FOC1111A1AA", "core-1")
	other.SysObjectID = "1.3.6.1.4.1.9.1.9999"
	if res := ingest(t, repo, "ws-a", other); res.Decision.Action != identity.ActionReview {
		t.Fatalf("model mismatch must be reviewed: %+v", res.Decision)
	}
}

func TestPlaceholderSerialAndUnverifiedMACAreNotIdentity(t *testing.T) {
	repo, _ := setup(t)
	for i, serial := range []string{"N/A", "0", "AAAAAAA", "unknown"} {
		obs := core(i, "192.0.2."+strconv.Itoa(100+i), serial, "")
		obs.ChassisID = "02:9d:05:1a:b5:41" // synthetic, locally administered
		obs.ChassisVerified = false
		if keys := obs.StrongKeys(); len(keys) != 0 {
			t.Fatalf("serial %q produced strong keys %v", serial, keys)
		}
		if res := ingest(t, repo, "ws-a", obs); res.Decision.IdentityState != "provisional" {
			t.Fatalf("serial %q produced %+v", serial, res.Decision)
		}
	}
	devices, _ := allDevices(t, repo, "ws-a")
	if len(devices) != 4 {
		t.Fatalf("shared unverified MAC merged devices: %d", len(devices))
	}
	for _, d := range devices {
		for _, e := range d.Evidence {
			if e.Kind == "chassis_id" && e.Confidence == "strong" {
				t.Fatal("unverified MAC stored as strong evidence")
			}
		}
	}
}

func TestIfIndexChangeAfterRebootKeepsPortIdentity(t *testing.T) {
	repo, _ := setup(t)
	before := core(0, "192.0.2.1", "FOC1111A1AA", "core-1", itf(10101, "Gi1/0/1", 6), itf(10102, "Gi1/0/2", 6))
	first := ingest(t, repo, "ws-a", before)
	p1 := portByKey(t, repo, "ws-a", first.Decision.DeviceID, "gigabitethernet1/0/1")

	after := core(60, "192.0.2.1", "FOC1111A1AA", "core-1", itf(20001, "GigabitEthernet1/0/1", 6), itf(10101, "GigabitEthernet1/0/2", 6))
	after.BootEpoch = "boot-2"
	res := ingest(t, repo, "ws-a", after)
	if res.PortsCreated != 0 || res.IndexChanges != 2 {
		t.Fatalf("reboot must remap, not create ports: %+v", res)
	}
	p1After := portByKey(t, repo, "ws-a", first.Decision.DeviceID, "gigabitethernet1/0/1")
	p2After := portByKey(t, repo, "ws-a", first.Decision.DeviceID, "gigabitethernet1/0/2")
	if p1After.ID != p1.ID {
		t.Fatal("port identity changed with ifIndex")
	}
	if len(p1After.Indexes) != 2 || p1After.Indexes[0].IfIndex != 10101 || p1After.Indexes[0].To == nil ||
		p1After.Indexes[1].IfIndex != 20001 || p1After.Indexes[1].BootEpoch != "boot-2" {
		t.Fatalf("ifIndex history wrong: %+v", p1After.Indexes)
	}
	// ifIndex 10101 now belongs to Gi1/0/2 only.
	current := p2After.Indexes[len(p2After.Indexes)-1]
	if current.IfIndex != 10101 || current.To != nil {
		t.Fatalf("reused ifIndex not mapped to the new port: %+v", p2After.Indexes)
	}
	if !contains(eventKinds(t, repo, "ws-a"), "ifindex_changed") {
		t.Fatal("ifIndex change not logged")
	}
}

func TestRenamedModulePortIsNotMergedByIfIndex(t *testing.T) {
	repo, _ := setup(t)
	first := ingest(t, repo, "ws-a", core(0, "192.0.2.1", "FOC1111A1AA", "core-1", itf(10101, "Gi1/0/1", 6)))
	old := portByKey(t, repo, "ws-a", first.Decision.DeviceID, "gigabitethernet1/0/1")
	// Module swap: same ifIndex now reports a TenGig port name.
	res := ingest(t, repo, "ws-a", core(30, "192.0.2.1", "FOC1111A1AA", "core-1", itf(10101, "Te1/1/1", 6)))
	if res.PortsCreated != 1 || res.PortsAbsent != 1 {
		t.Fatalf("expected a new port and an absent old one: %+v", res)
	}
	oldAfter := portByKey(t, repo, "ws-a", first.Decision.DeviceID, "gigabitethernet1/0/1")
	newPort := portByKey(t, repo, "ws-a", first.Decision.DeviceID, "tengigabitethernet1/1/1")
	if oldAfter.ID != old.ID || oldAfter.State != "absent" || newPort.ID == old.ID {
		t.Fatalf("ifIndex merged renamed ports: old=%+v new=%+v", oldAfter, newPort)
	}
	// The old port is never deleted and keeps its history.
	if len(oldAfter.Indexes) != 1 || oldAfter.Indexes[0].To == nil {
		t.Fatalf("absent port history: %+v", oldAfter.Indexes)
	}
	// It returns with the same identity when the name returns.
	ingest(t, repo, "ws-a", core(60, "192.0.2.1", "FOC1111A1AA", "core-1", itf(10101, "Gi1/0/1", 6), itf(10199, "Te1/1/1", 6)))
	if back := portByKey(t, repo, "ws-a", first.Decision.DeviceID, "gigabitethernet1/0/1"); back.ID != old.ID || back.State != "present" {
		t.Fatalf("returning port: %+v", back)
	}
}

func TestDuplicateNamesAndKindConflictsAreNotMapped(t *testing.T) {
	repo, _ := setup(t)
	res := ingest(t, repo, "ws-a", core(0, "192.0.2.1", "FOC1111A1AA", "core-1",
		itf(1, "Gi1/0/1", 6), itf(2, "GigabitEthernet1/0/1", 6), itf(3, "Gi1/0/3", 6)))
	if res.Unmapped != 2 || res.PortsCreated != 1 || res.PortReviews != 1 {
		t.Fatalf("duplicate names must be left unmapped: %+v", res)
	}
	dev := res.Decision.DeviceID
	ingest(t, repo, "ws-a", core(1, "192.0.2.1", "FOC1111A1AA", "core-1", itf(3, "Gi1/0/3", 6), itf(4, "Vlan40", 53)))
	// Same name now reported as a LAG: conflict, mapping frozen.
	conflict := ingest(t, repo, "ws-a", core(2, "192.0.2.1", "FOC1111A1AA", "core-1", itf(9, "Gi1/0/3", 161), itf(4, "Vlan40", 53)))
	if conflict.PortReviews != 1 {
		t.Fatalf("kind conflict not reviewed: %+v", conflict)
	}
	p := portByKey(t, repo, "ws-a", dev, "gigabitethernet1/0/3")
	if p.State != "conflict" || p.Indexes[len(p.Indexes)-1].IfIndex != 3 {
		t.Fatalf("conflicting port must keep its old mapping: %+v", p)
	}
	if v := portByKey(t, repo, "ws-a", dev, "vlan40"); v.Kind != identity.PortLogical {
		t.Fatalf("Vlan40 kind %s", v.Kind)
	}
}

func TestLAGMembershipAndKinds(t *testing.T) {
	repo, _ := setup(t)
	res := ingest(t, repo, "ws-a", core(0, "192.0.2.1", "FOC1111A1AA", "core-1",
		itf(5001, "Po1", 161), identity.Interface{IfIndex: 10101, Name: "Gi1/0/1", Type: 6, LagParent: "Port-channel1"},
		identity.Interface{IfIndex: 10102, Name: "Gi1/0/2", Type: 6, LagParent: "Po1"}))
	dev := res.Decision.DeviceID
	lag := portByKey(t, repo, "ws-a", dev, "port-channel1")
	if lag.Kind != identity.PortLAG {
		t.Fatalf("LAG kind %s", lag.Kind)
	}
	for _, key := range []string{"gigabitethernet1/0/1", "gigabitethernet1/0/2"} {
		member := portByKey(t, repo, "ws-a", dev, key)
		if member.Kind != identity.PortPhysical || member.LagParentID == nil || *member.LagParentID != lag.ID {
			t.Fatalf("member %s: %+v", key, member)
		}
	}
}

func chassisObs(minute int, address, mac string, ports ...string) identity.Observation {
	o := identity.Observation{ObservedAt: testutil.Clock(minute), Source: "fixture", ManagementAddress: address,
		ChassisID: mac, ChassisVerified: true, ChassisIDSubtype: identity.ChassisSubtypeMAC, BootEpoch: "b", Kind: "switch", Role: "access", CompleteInterfaces: false}
	for i, p := range ports {
		o.Interfaces = append(o.Interfaces, itf(100+i, p, 6))
	}
	return o
}

func TestLinkRewireAndExpiryDoNotKeepGhostEdges(t *testing.T) {
	repo, _ := setup(t)
	a := ingest(t, repo, "ws-a", chassisObs(0, "192.0.2.1", "02:00:00:00:00:0a", "Gi1/0/1", "Gi1/0/2"))
	ingest(t, repo, "ws-a", chassisObs(0, "192.0.2.2", "02:00:00:00:00:0b", "Gi1/0/24"))
	ingest(t, repo, "ws-a", chassisObs(0, "192.0.2.3", "02:00:00:00:00:0c", "Gi1/0/48"))
	link := func(minute int, local, mac, remote string) inventory.LinkResult {
		res, err := repo.IngestLink(ctx, "ws-a", inventory.LinkObservation{ObservedAt: testutil.Clock(minute), Source: "lldp",
			LocalDeviceID: a.Decision.DeviceID, LocalPort: local, RemoteChassisID: mac, RemotePort: remote, HoldTime: 2 * time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := link(1, "GigabitEthernet1/0/1", "02:00:00:00:00:0b", "GigabitEthernet1/0/24")
	if first.LinkID == "" {
		t.Fatalf("link not created: %+v", first)
	}
	if again := link(2, "Gi1/0/1", "02-00-00-00-00-0B", "Gi1/0/24"); again.LinkID != first.LinkID {
		t.Fatal("refresh must keep the same link")
	}
	// Recabled to C: the old edge expires immediately.
	moved := link(3, "Gi1/0/1", "02:00:00:00:00:0c", "Gi1/0/48")
	if len(moved.Replaced) != 1 || moved.Replaced[0] != first.LinkID {
		t.Fatalf("rewire did not expire the old link: %+v", moved)
	}
	active, _ := allLinks(t, repo, "ws-a", false)
	if len(active) != 1 || active[0].ID != moved.LinkID {
		t.Fatalf("active links: %+v", active)
	}
	// Unknown remote chassis goes to review, never guessed by name.
	if unknown := link(4, "Gi1/0/2", "02:00:00:00:00:99", "Gi1/0/1"); unknown.LinkID != "" || unknown.ReviewID == "" {
		t.Fatalf("unknown neighbour must be reviewed: %+v", unknown)
	}
	// No refresh: evidence expires and the edge is not extended.
	n, err := repo.ExpireLinks(ctx, "ws-a", testutil.Clock(10))
	if err != nil || n != 1 {
		t.Fatalf("expire: %d %v", n, err)
	}
	all, _ := allLinks(t, repo, "ws-a", true)
	if len(all) != 2 {
		t.Fatalf("history must keep expired links: %+v", all)
	}
	if active, _ := allLinks(t, repo, "ws-a", false); len(active) != 0 {
		t.Fatalf("ghost edge remained: %+v", active)
	}
}

func TestBindingsKeepHistoryAndWorkspacesAreIsolated(t *testing.T) {
	repo, _ := setup(t)
	res := ingest(t, repo, "ws-a", core(0, "192.0.2.1", "FOC1111A1AA", "core-1", itf(1, "Gi1/0/1", 6), itf(2, "Gi1/0/2", 6)))
	svc, err := repo.CreateService(ctx, "ws-a", "Remote OB Shanghai", "remote_ob", "active_standby", testutil.Clock(0))
	if err != nil {
		t.Fatal(err)
	}
	p1 := portByKey(t, repo, "ws-a", res.Decision.DeviceID, "gigabitethernet1/0/1")
	p2 := portByKey(t, repo, "ws-a", res.Decision.DeviceID, "gigabitethernet1/0/2")
	if err := repo.BindPort(ctx, "ws-a", svc, p1.ID, "primary", "operator", testutil.Clock(1)); err != nil {
		t.Fatal(err)
	}
	if err := repo.BindPort(ctx, "ws-a", svc, p2.ID, "primary", "operator", testutil.Clock(2)); err != nil {
		t.Fatal(err)
	}
	bindings, _ := allBindings(t, repo, "ws-a")
	if len(bindings) != 2 || bindings[0].PortID != p1.ID || bindings[0].To == nil || bindings[1].To != nil {
		t.Fatalf("binding history: %+v", bindings)
	}
	// The same serial in another Workspace is a separate device.
	other := ingest(t, repo, "ws-b", core(0, "192.0.2.1", "FOC1111A1AA", "core-1"))
	if other.Decision.Action != identity.ActionCreate || other.Decision.DeviceID == res.Decision.DeviceID {
		t.Fatalf("workspaces leaked identity: %+v", other.Decision)
	}
	if _, err := repo.Device(ctx, "ws-b", res.Decision.DeviceID); err == nil {
		t.Fatal("ws-b could read a ws-a device by id")
	}
	if err := repo.BindPort(ctx, "ws-b", svc, p1.ID, "primary", "x", testutil.Clock(3)); err == nil {
		t.Fatal("cross-workspace binding accepted")
	}
	b, _ := allBindings(t, repo, "ws-b")
	if len(b) != 0 {
		t.Fatal("ws-b sees ws-a bindings")
	}
}

func TestPersistedIdentitySurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "monitor.db")
	s, err := storage.Open(ctx, path, storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Workspace(t, s, "ws-a")
	repo := inventory.New(s)
	first := ingest(t, repo, "ws-a", core(0, "192.0.2.1", "FOC1111A1AA", "core-1", itf(1, "Gi1/0/1", 6)))
	before, _ := allPorts(t, repo, "ws-a", first.Decision.DeviceID)
	s.Close()
	s2, err := storage.Open(ctx, path, storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	repo2 := inventory.New(s2)
	again := ingest(t, repo2, "ws-a", core(5, "192.0.2.1", "FOC1111A1AA", "core-1", itf(1, "Gi1/0/1", 6)))
	after, _ := allPorts(t, repo2, "ws-a", first.Decision.DeviceID)
	if again.Decision.DeviceID != first.Decision.DeviceID || len(after) != 1 || after[0].ID != before[0].ID || again.PortsCreated != 0 {
		t.Fatalf("identity not stable across restart: %+v", again)
	}
}

// Frozen V1 SNMP fixtures (fixtures/v1/v1.0.0, sanitized-real): ifName
// walks use Cisco short names while LLDP reports full names; both must
// resolve to the same stable port. The small-business alias "Ethernet 1" is
// deliberately NOT equated with gi1, matching V1's golden assertion.
func TestFrozenV1SNMPFixturesResolveStablePorts(t *testing.T) {
	repo, _ := setup(t)
	line := regexp.MustCompile(`^\.1\.3\.6\.1\.2\.1\.31\.1\.1\.1\.1\.(\d+) = STRING: (.+)$`)
	root := filepath.Join("..", "..", "librenms+grafana", "tests", "fixtures", "snmp")
	type sample struct {
		name, ifName, lldpName string
		lldpResolves           bool
	}
	var samples []sample
	for _, file := range []string{"cisco-3850.json", "cisco-2960x.json", "cisco-c1000-small-business.json"} {
		raw, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		strField := func(m map[string]json.RawMessage, key string) string {
			var text string
			json.Unmarshal(m[key], &text)
			return text
		}
		if _, nested := fields["c1000"]; nested {
			for _, sub := range []string{"c1000", "small_business"} {
				var m map[string]json.RawMessage
				json.Unmarshal(fields[sub], &m)
				samples = append(samples, sample{sub, strField(m, "ifName"), strField(m, "lldpPortAlias"), sub == "c1000"})
			}
			continue
		}
		lldp := strField(fields, "lldpLocPortDesc")
		if i := strings.Index(lldp, "STRING: "); i >= 0 {
			lldp = strings.SplitN(strings.TrimSpace(lldp[i+8:]), "\n", 2)[0]
		}
		samples = append(samples, sample{file, strField(fields, "ifName"), lldp, lldp != ""})
	}
	if len(samples) != 4 {
		t.Fatalf("expected 4 fixture devices, got %d", len(samples))
	}
	for i, smp := range samples {
		obs := identity.Observation{ObservedAt: testutil.Clock(i), Source: "v1-fixture", ManagementAddress: "192.0.2." + strconv.Itoa(10+i),
			Hostname: "fixture-" + smp.name, BootEpoch: "b", Kind: "switch", Role: "stage", CompleteInterfaces: true}
		want := map[string]bool{}
		for _, row := range strings.Split(smp.ifName, "\n") {
			m := line.FindStringSubmatch(strings.TrimSpace(row))
			if m == nil {
				continue
			}
			index, _ := strconv.Atoi(m[1])
			obs.Interfaces = append(obs.Interfaces, identity.Interface{IfIndex: index, Name: m[2]})
			want[identity.NormalizePortName(m[2])] = true
		}
		if len(obs.Interfaces) == 0 {
			t.Fatalf("%s: no ifName rows parsed", smp.name)
		}
		res := ingest(t, repo, "ws-a", obs)
		// No serial in the fixtures: provisional, never verified by name/IP.
		if res.Decision.IdentityState != "provisional" || res.PortsCreated != len(want) {
			t.Fatalf("%s: %+v want %d ports", smp.name, res, len(want))
		}
		ports, _ := allPorts(t, repo, "ws-a", res.Decision.DeviceID)
		var keys []string
		for _, p := range ports {
			keys = append(keys, p.NameKey)
		}
		sort.Strings(keys)
		for key := range want {
			if !contains(keys, key) {
				t.Fatalf("%s: port %s missing from %v", smp.name, key, keys)
			}
		}
		if smp.lldpName != "" && want[identity.NormalizePortName(smp.lldpName)] != smp.lldpResolves {
			t.Fatalf("%s: LLDP name %q resolves=%v, want %v (ports %v)", smp.name, smp.lldpName,
				!smp.lldpResolves, smp.lldpResolves, keys)
		}
	}
}
