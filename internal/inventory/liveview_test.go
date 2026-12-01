package inventory_test

import (
	"encoding/json"
	"strconv"
	"sync"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// R-03 / F-09: weak evidence updates only the live view; stable ports,
// ifIndex mappings and their history change only with strong identity.
// Synthetic verification (no real-device fixtures, D2).

func weakSwitch(minute int, boot string, complete bool, itfs ...identity.Interface) identity.Observation {
	return identity.Observation{ObservedAt: testutil.Clock(minute), Source: "snmp", ManagementAddress: "192.0.2.150",
		Hostname: "edge-p", SysObjectID: "1.3.6.1.4.1.9.1.1", BootEpoch: boot, Kind: "switch", Role: "access",
		Interfaces: itfs, CompleteInterfaces: complete}
}

type liveItf struct {
	IfIndex   int    `json:"if_index"`
	Name      string `json:"name"`
	Type      int    `json:"if_type"`
	LagParent string `json:"lag_parent"`
}

func live(t *testing.T, repo *inventory.Repository, id string) (*inventory.LiveView, map[string]liveItf) {
	t.Helper()
	d := device(t, repo, "ws-a", id)
	if d.Live == nil {
		t.Fatal("no live view")
	}
	out := map[string]liveItf{}
	for _, raw := range d.Live.Interfaces {
		var i liveItf
		if err := json.Unmarshal(raw, &i); err != nil {
			t.Fatal(err)
		}
		out[i.Name] = i
	}
	return d.Live, out
}

// stableState is every stable port fact: names, states, kinds, LAG parents,
// ifIndex windows and name windows.
func stableState(t *testing.T, repo *inventory.Repository, id string) string {
	t.Helper()
	ports, err := allPorts(t, repo, "ws-a", id)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ports)
	return string(raw)
}

func TestWeakObservationsUpdateLiveViewNeverStablePorts(t *testing.T) {
	repo, store := setup(t)
	first := ingest(t, repo, "ws-a", weakSwitch(0, "b1", true, itf(1, "Gi1/0/1", 6), itf(2, "Gi1/0/2", 6), itf(50, "Po1", 161)))
	id := first.Decision.DeviceID
	if first.Decision.IdentityState != "provisional" || first.PortsCreated != 3 {
		t.Fatalf("first discovery: %+v", first)
	}
	stable := stableState(t, repo, id)
	steps := []struct {
		name  string
		obs   identity.Observation
		check func(l *inventory.LiveView, itfs map[string]liveItf) bool
	}{
		{"new interface", weakSwitch(1, "b1", true, itf(1, "Gi1/0/1", 6), itf(2, "Gi1/0/2", 6), itf(50, "Po1", 161), itf(3, "Gi1/0/3", 6)),
			func(l *inventory.LiveView, i map[string]liveItf) bool {
				_, ok := i["Gi1/0/3"]
				return ok && len(i) == 4
			}},
		{"interface gone (complete walk)", weakSwitch(2, "b1", true, itf(1, "Gi1/0/1", 6), itf(50, "Po1", 161)),
			func(l *inventory.LiveView, i map[string]liveItf) bool {
				_, ok := i["Gi1/0/2"]
				return !ok && len(i) == 2
			}},
		{"ifIndex changed", weakSwitch(3, "b1", true, itf(101, "Gi1/0/1", 6), itf(150, "Po1", 161)),
			func(l *inventory.LiveView, i map[string]liveItf) bool { return i["Gi1/0/1"].IfIndex == 101 }},
		{"LAG membership", weakSwitch(4, "b1", true, identity.Interface{IfIndex: 101, Name: "Gi1/0/1", Type: 6, LagParent: "Po1"}, itf(150, "Po1", 161)),
			func(l *inventory.LiveView, i map[string]liveItf) bool { return i["Gi1/0/1"].LagParent == "Po1" }},
		{"partial walk", weakSwitch(5, "b1", false, itf(101, "Gi1/0/1", 6)),
			func(l *inventory.LiveView, i map[string]liveItf) bool { return !l.CompleteInterfaces && len(i) == 1 }},
		{"boot epoch changed", weakSwitch(6, "b2", true, itf(7, "Gi1/0/1", 6), itf(8, "Po1", 161)),
			func(l *inventory.LiveView, i map[string]liveItf) bool {
				return l.BootEpoch == "b2" && i["Gi1/0/1"].IfIndex == 7
			}},
	}
	for _, step := range steps {
		res := ingest(t, repo, "ws-a", step.obs)
		if res.Decision.Action != identity.ActionRefresh || res.PortsCreated+res.IndexChanges+res.PortsAbsent != 0 {
			t.Fatalf("%s: weak refresh touched stable ports: %+v", step.name, res)
		}
		l, itfs := live(t, repo, id)
		if !step.check(l, itfs) || l.Continuity != "weak_consistent" || l.ObservedAt != timefmt.Format(step.obs.ObservedAt) {
			t.Fatalf("%s: live view not updated: %+v %+v", step.name, l, itfs)
		}
		if got := stableState(t, repo, id); got != stable {
			t.Fatalf("%s: stable ports or their history changed:\n before %s\n after  %s", step.name, stable, got)
		}
	}
	// Every observation keeps its full interface detail.
	var detail string
	var count int
	store.Reader().QueryRow(`SELECT interfaces, interface_count FROM device_observations WHERE workspace_id='ws-a' AND seq=2`).Scan(&detail, &count)
	var logged []liveItf
	if err := json.Unmarshal([]byte(detail), &logged); err != nil || len(logged) != 4 || count != 4 {
		t.Fatalf("observation detail not kept: %s (%d)", detail, count)
	}
	// A late observation never rolls the live view back.
	ingest(t, repo, "ws-a", weakSwitch(1, "b1", true, itf(1, "Gi1/0/1", 6)))
	if l, _ := live(t, repo, id); l.BootEpoch != "b2" {
		t.Fatalf("late observation rolled the live view back: %+v", l)
	}
	// First strong evidence at the provisional address: isolated for
	// review; the live view and stable ports stay as they were, and the
	// isolated observation keeps its detail.
	strong := weakSwitch(7, "b2", true, itf(9, "Gi1/0/1", 6))
	strong.Vendor, strong.Serial = "cisco", "FOC7777A7AA"
	res := ingest(t, repo, "ws-a", strong)
	if res.Disposition != inventory.DispositionIsolated {
		t.Fatalf("strong claim on a provisional device must be isolated: %+v", res)
	}
	if l, itfs := live(t, repo, id); l.BootEpoch != "b2" || itfs["Gi1/0/1"].IfIndex != 7 {
		t.Fatalf("isolated observation reached the live view: %+v", itfs)
	}
	var isolatedDetail string
	store.Reader().QueryRow(`SELECT interfaces FROM device_observations WHERE workspace_id='ws-a' AND disposition='isolated' ORDER BY seq DESC LIMIT 1`).Scan(&isolatedDetail)
	if isolatedDetail != `[{"if_index":9,"name":"Gi1/0/1","if_type":6}]` {
		t.Fatalf("isolated observation detail: %s", isolatedDetail)
	}
	if got := stableState(t, repo, id); got != stable {
		t.Fatal("isolated observation changed stable ports")
	}
}

// Replacement risk: a different device with the same address, hostname and
// sysObjectID is indistinguishable by weak evidence. Only the live view
// follows it (marked weak_consistent); stable ports and history are never
// rewritten, so nothing is inherited or merged.
func TestWeakLookalikeReplacementCannotRewriteHistory(t *testing.T) {
	repo, _ := setup(t)
	first := ingest(t, repo, "ws-a", weakSwitch(0, "b1", true, itf(1, "Gi1/0/1", 6), itf(2, "Gi1/0/2", 6)))
	id := first.Decision.DeviceID
	stable := stableState(t, repo, id)
	lookalike := weakSwitch(1, "other-boot", true, itf(1, "eth0", 6), itf(2, "eth1", 6), itf(3, "eth2", 6))
	ingest(t, repo, "ws-a", lookalike)
	if got := stableState(t, repo, id); got != stable {
		t.Fatal("a weak lookalike rewrote stable ports")
	}
	l, itfs := live(t, repo, id)
	if l.Continuity != "weak_consistent" || len(itfs) != 3 {
		t.Fatalf("live view: %+v", l)
	}
	if d := device(t, repo, "ws-a", id); d.IdentityState != "provisional" {
		t.Fatal("identity changed")
	}
}

// A strong-identity observation (attach) still maintains stable ports and
// updates the live view with continuity "strong".
func TestStrongObservationMaintainsStablePortsAndLiveView(t *testing.T) {
	repo, _ := setup(t)
	obs := vendorObs(0, "192.0.2.160", "cisco", "", "FOC1600A1AA")
	obs.Interfaces, obs.CompleteInterfaces = []identity.Interface{itf(1, "Gi1/0/1", 6)}, true
	first := ingest(t, repo, "ws-a", obs)
	obs.ObservedAt, obs.Interfaces = testutil.Clock(1), []identity.Interface{itf(1, "Gi1/0/1", 6), itf(2, "Gi1/0/2", 6)}
	res := ingest(t, repo, "ws-a", obs)
	if res.Decision.Action != identity.ActionAttach || res.PortsCreated != 1 {
		t.Fatalf("strong observation must maintain stable ports: %+v", res)
	}
	if l, itfs := live(t, repo, first.Decision.DeviceID); l.Continuity != "strong" || len(itfs) != 2 {
		t.Fatalf("live view: %+v", l)
	}
}

func TestLiveViewConcurrencyRestartAndWorkspaceIsolation(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/monitor.db"
	s, err := storage.Open(ctx, path, storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Workspace(t, s, "ws-a")
	testutil.Workspace(t, s, "ws-b")
	repo := inventory.New(s)
	first := ingest(t, repo, "ws-a", weakSwitch(0, "b1", true, itf(1, "Gi1/0/1", 6)))
	other := ingest(t, repo, "ws-b", weakSwitch(0, "b1", true, itf(1, "Gi1/0/1", 6)))
	var wg sync.WaitGroup
	for i := 1; i <= 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			repo.Ingest(ctx, "ws-a", weakSwitch(i, "b1", true, itf(i, "Gi1/0/1", 6)))
		}(i)
	}
	wg.Wait()
	l, itfs := live(t, repo, first.Decision.DeviceID)
	if l.ObservedAt != timefmt.Format(testutil.Clock(20)) || itfs["Gi1/0/1"].IfIndex != 20 {
		t.Fatalf("concurrent observations regressed the live view: %+v %+v", l, itfs)
	}
	s.Close()
	s2, err := storage.Open(ctx, path, storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	repo2 := inventory.New(s2)
	if l2, _ := live(t, repo2, first.Decision.DeviceID); l2.ObservedAt != l.ObservedAt {
		t.Fatal("live view lost across restart")
	}
	d, err := repo2.Device(ctx, "ws-b", other.Decision.DeviceID)
	if err != nil || d.Live == nil || d.Live.ObservedAt != timefmt.Format(testutil.Clock(0)) {
		t.Fatalf("other workspace affected: %+v %v", d.Live, err)
	}
	if _, err := repo2.Device(ctx, "ws-b", first.Decision.DeviceID); err == nil {
		t.Fatal("device visible across workspaces")
	}
}

// The observation log has a byte budget as well as row and age bounds; the
// live view (latest state) is never pruned with it.
func TestObservationLogByteBudget(t *testing.T) {
	repo, store := setup(t)
	defer func(old int64) { inventory.ObservationMaxBytes = old }(inventory.ObservationMaxBytes)
	many := make([]identity.Interface, 200)
	for i := range many {
		many[i] = itf(i+1, "Gi1/0/"+strconv.Itoa(i+1), 6)
	}
	first := ingest(t, repo, "ws-a", weakSwitch(0, "b1", true, many...))
	for i := 1; i <= 20; i++ {
		ingest(t, repo, "ws-a", weakSwitch(i, "b1", true, many...))
	}
	var rowBytes int64
	store.Reader().QueryRow(`SELECT max(length(interfaces) + length(evidence)) FROM device_observations`).Scan(&rowBytes)
	inventory.ObservationMaxBytes = 5 * (rowBytes + 128)
	removed, err := repo.PruneObservations(ctx, "ws-a")
	if err != nil {
		t.Fatal(err)
	}
	var kept int
	store.Reader().QueryRow(`SELECT count(*) FROM device_observations WHERE workspace_id='ws-a'`).Scan(&kept)
	if kept != 5 || removed != 16 {
		t.Fatalf("byte budget kept %d rows, removed %d (row ~%d bytes)", kept, removed, rowBytes)
	}
	if l, itfs := live(t, repo, first.Decision.DeviceID); l == nil || len(itfs) != 200 {
		t.Fatal("pruning the log must not touch the live view")
	}
	t.Logf("observation row with 200 interfaces: %d bytes", rowBytes)
}
