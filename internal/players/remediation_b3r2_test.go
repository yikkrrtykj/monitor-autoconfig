package players

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

func parsePlayers(t *testing.T, ws, raw string) (ping.Config, Config) {
	t.Helper()
	pcfg, err := ping.Validate(ws, ping.WorkspaceFile{Players: json.RawMessage(raw)})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(pcfg.Players)
	if err != nil {
		t.Fatal(err)
	}
	return pcfg, cfg
}

func readTargets(t *testing.T, td TargetDir, ws string) string {
	t.Helper()
	b, err := os.ReadFile(td.Path(ws))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type noPing struct{}

func (noPing) Get(string) (*ping.View, bool) { return nil, false }

func activeAlways(context.Context, string) (bool, error) { return true, nil }

// B3-R2-1: a configuration replacement whose static targets equal the new
// discovery result still republishes: the file never keeps the previous
// configuration's targets.
func TestB3R2ConfigReplacementRepublishes(t *testing.T) {
	td, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pl := &Runtime{Ping: noPing{}, TargetDir: &td, ActiveWorkspace: activeAlways}
	_, a := parsePlayers(t, "ws-p", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11"]}`)
	_, b := parsePlayers(t, "ws-p", `{"enabled":true,"layout":"match-5v5","static":["1-2=10.10.1.12"]}`)
	ctx := context.Background()
	pl.Apply(map[string]Config{"ws-p": a})
	pl.Refresh(ctx)
	if text := readTargets(t, td, "ws-p"); !strings.Contains(text, "10.10.1.11") {
		t.Fatalf("first configuration not published:\n%s", text)
	}
	pl.Apply(map[string]Config{"ws-p": b})
	pl.Refresh(ctx)
	if text := readTargets(t, td, "ws-p"); strings.Contains(text, "10.10.1.11") || !strings.Contains(text, "10.10.1.12") {
		t.Fatalf("replaced configuration kept the old targets:\n%s", text)
	}
}

// B3-R2-1: an empty target set revokes a file left by an earlier process,
// a failed revoke is observable and retried until it succeeds.
func TestB3R2EmptyTargetSetRevokesAndRetries(t *testing.T) {
	td, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The path is a directory: the revoke fails.
	if err := os.Mkdir(td.Path("ws-p"), 0o755); err != nil {
		t.Fatal(err)
	}
	pl := &Runtime{Ping: noPing{}, TargetDir: &td, ActiveWorkspace: activeAlways}
	_, c := parsePlayers(t, "ws-p", `{"enabled":true,"layout":"match-5v5"}`)
	ctx := context.Background()
	pl.Apply(map[string]Config{"ws-p": c})
	pl.Refresh(ctx)
	if ps := pl.PublicationStatuses()["ws-p"]; ps.State != ping.PublishRevokeFailed || ps.LastError == "" {
		t.Fatalf("failed revoke not observable: %+v", ps)
	}
	// The operator fixes the path; a stale target file sits there.
	if err := os.Remove(td.Path("ws-p")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(td.Path("ws-p"), []byte(`[{"targets":["10.10.9.9"],"labels":{}}]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pl.Refresh(ctx)
	if text := readTargets(t, td, "ws-p"); text != "" {
		t.Fatalf("failed revoke not retried, file kept:\n%s", text)
	}
	if ps := pl.PublicationStatuses()["ws-p"]; ps.State != ping.PublishRevoked {
		t.Fatalf("revoke retry state: %+v", ps)
	}
}

// B3-R2-1: a failed removal on Workspace removal is retained, reported and
// retried; it is never dropped.
func TestB3R2RemovalFailureRetried(t *testing.T) {
	td, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pl := &Runtime{Ping: noPing{}, TargetDir: &td, ActiveWorkspace: activeAlways}
	_, c := parsePlayers(t, "ws-p", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11"]}`)
	ctx := context.Background()
	pl.Apply(map[string]Config{"ws-p": c})
	pl.Refresh(ctx)
	if readTargets(t, td, "ws-p") == "" {
		t.Fatal("not published")
	}
	// Replace the file by a directory: the removal fails.
	if err := os.Remove(td.Path("ws-p")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(td.Path("ws-p"), 0o755); err != nil {
		t.Fatal(err)
	}
	pl.Apply(map[string]Config{})
	if n := pl.PendingRevokes(); n != 1 {
		t.Fatalf("failed removal not retained: %d pending", n)
	}
	if err := os.Remove(td.Path("ws-p")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(td.Path("ws-p"), []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pl.Refresh(ctx)
	if n := pl.PendingRevokes(); n != 0 || readTargets(t, td, "ws-p") != "" {
		t.Fatalf("removal not retried: %d pending", n)
	}
}

// B3-R2-1: a refresh racing a Workspace removal never leaves a file behind
// (the generation check and the file write form one commit section).
func TestB3R2RemovalRaceLeavesNoFile(t *testing.T) {
	td, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, c := parsePlayers(t, "ws-p", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11"]}`)
	ctx := context.Background()
	for i := 0; i < 300; i++ {
		pl := &Runtime{Ping: noPing{}, TargetDir: &td, ActiveWorkspace: activeAlways}
		pl.Apply(map[string]Config{"ws-p": c})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); pl.Refresh(ctx) }()
		go func() { defer wg.Done(); pl.Apply(map[string]Config{}) }()
		wg.Wait()
		if text := readTargets(t, td, "ws-p"); text != "" {
			t.Fatalf("iteration %d: removed Workspace's file published by the old refresh:\n%s", i, text)
		}
	}
}

// claimsSource is a fixed occupancy validator.
type claimsSource struct {
	drop map[string]string
	err  error
}

func (c claimsSource) ValidatePlayerTargets(_ context.Context, _ string, ts []ping.Target) ([]ping.Target, map[string]string, error) {
	if c.err != nil {
		return nil, nil, c.err
	}
	var out []ping.Target
	dropped := map[string]string{}
	for _, t := range ts {
		if why, ok := c.drop[t.Address]; ok {
			dropped[t.Address] = why
			continue
		}
		out = append(out, t)
	}
	return out, dropped, nil
}

// B3-R2-1: targets another Workspace or another domain occupies are never
// written to the file; a validation failure publishes nothing new.
func TestB3R2OccupiedTargetsNotPublished(t *testing.T) {
	td, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, c := parsePlayers(t, "ws-p", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11","1-2=10.10.1.12"]}`)
	v := &claimsSource{drop: map[string]string{"10.10.1.12": "held_by_other_workspace"}}
	pl := &Runtime{Ping: noPing{}, TargetDir: &td, ActiveWorkspace: activeAlways, Validator: v}
	ctx := context.Background()
	pl.Apply(map[string]Config{"ws-p": c})
	pl.Refresh(ctx)
	if text := readTargets(t, td, "ws-p"); !strings.Contains(text, "10.10.1.11") || strings.Contains(text, "10.10.1.12") {
		t.Fatalf("occupied target published:\n%s", text)
	}
	for _, pt := range pl.PingTargets("ws-p") {
		if pt.Address == "10.10.1.12" {
			t.Fatal("occupied target offered to the Ping runtime")
		}
	}
	v.drop["10.10.1.11"] = "configured_in_workspace"
	v.err = context.DeadlineExceeded
	pl.Refresh(ctx)
	if ps := pl.PublicationStatuses()["ws-p"]; ps.State == ping.PublishDone || ps.LastError == "" {
		t.Fatalf("validation failure reported as published: %+v", ps)
	}
	v.err = nil
	pl.Refresh(ctx)
	if text := readTargets(t, td, "ws-p"); text != "" {
		t.Fatalf("all occupied: file kept:\n%s", text)
	}
}

func seatRuntime(t *testing.T, st *storage.Store, now *time.Time, seats *fakeSeatLookup, arp *fakeARPLookup, fdb fakeFDBEvidence, cfgRaw string) (*Runtime, *ping.Runtime, Config, ping.Config) {
	t.Helper()
	clock := func() time.Time { return *now }
	pr := &fakePromPing{byIP: map[string]float64{"10.10.1.21": 0.004}}
	pl := &Runtime{FDB: fdb, ARP: arp, SeatPorts: seats, Store: st, ActiveWorkspace: activeAlways, Now: clock}
	prt := ping.NewRuntime(ping.Options{Reader: pr, Players: pl, Now: clock})
	pl.Ping = prt
	pcfg, cfg := parsePlayers(t, "ws-p", cfgRaw)
	pl.Apply(map[string]Config{"ws-p": cfg})
	prt.Apply([]ping.Config{pcfg})
	return pl, prt, cfg, pcfg
}

func cycle(ctx context.Context, pl *Runtime, prt *ping.Runtime) {
	pl.Refresh(ctx)
	prt.Refresh(ctx, "ws-p")
	pl.Refresh(ctx)
}

func confirmedLoc(ifIndex int, portID string, at time.Time) []collect.FDBEvidenceLocation {
	return []collect.FDBEvidenceLocation{{
		FDBLocation: snmp.FDBLocation{Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: ifIndex, PortID: portID, PortMapped: portID != "", ObservedAt: at},
		Evidence:    inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge, IdentityEvidence: "physical_identity"},
	}}
}

// B3-R2-1: the seat position uses the stable DeviceID/PortID: an FDB entry
// on the seat's address and ifIndex but another port identity (ifIndex
// reuse) is not a confirmed seat.
func TestB3R2SeatMatchUsesStablePortIdentity(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-p")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seats := &fakeSeatLookup{rows: []collect.DeviceSeatPort{{Team: 1, Seat: 1, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10101, PortID: "p-10101", PortName: "Gi1/0/1", OperStatus: 1}}}
	arp := &fakeARPLookup{rows: []collect.ARPEvidenceEntry{{Address: "192.0.2.2", IP: "10.10.1.21", MAC: "02:00:00:00:02:01", ObservedAt: now.Add(-20 * time.Second), Confirmed: true}}}
	fdb := fakeFDBEvidence{byMAC: map[string][]collect.FDBEvidenceLocation{"02:00:00:00:02:01": confirmedLoc(10101, "p-other", now.Add(-15*time.Second))}}
	pl, prt, _, _ := seatRuntime(t, st, &now, seats, arp, fdb, `{"enabled":true,"layout":"match-5v5","wired_cidrs":["10.10.0.0/16"]}`)
	cycle(context.Background(), pl, prt)
	pub, ok := pl.Get("ws-p")
	if !ok {
		t.Fatal("no view")
	}
	for _, e := range pub.Teams[0].Seats[0].Entries {
		if e.Position == PositionConfirmed {
			t.Fatalf("seat confirmed through another port identity: %+v", e)
		}
	}
}

// B3-R2-1: a confirmed seat binding is not silently moved to a replacement
// port that carries the same name and ifIndex: the entry is downgraded and
// the confirmed binding row stays.
func TestB3R2PortReplacementDoesNotRebind(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-p")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seats := &fakeSeatLookup{rows: []collect.DeviceSeatPort{{Team: 1, Seat: 1, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10101, PortID: "p-10101", PortName: "Gi1/0/1", OperStatus: 1}}}
	arp := &fakeARPLookup{rows: []collect.ARPEvidenceEntry{{Address: "192.0.2.2", IP: "10.10.1.21", MAC: "02:00:00:00:02:01", ObservedAt: now.Add(-20 * time.Second), Confirmed: true}}}
	fdb := fakeFDBEvidence{byMAC: map[string][]collect.FDBEvidenceLocation{"02:00:00:00:02:01": confirmedLoc(10101, "p-10101", now.Add(-15*time.Second))}}
	pl, prt, _, _ := seatRuntime(t, st, &now, seats, arp, fdb, `{"enabled":true,"layout":"match-5v5","wired_cidrs":["10.10.0.0/16"]}`)
	ctx := context.Background()
	cycle(ctx, pl, prt)
	pub, _ := pl.Get("ws-p")
	if e := pub.Teams[0].Seats[0].Entries; len(e) != 1 || e[0].Position != PositionConfirmed {
		t.Fatalf("initial binding not confirmed: %+v", e)
	}
	// The physical port is replaced: same name and ifIndex, new PortID.
	now = now.Add(30 * time.Second)
	seats.rows[0].PortID = "p-10101-new"
	arp.rows[0].ObservedAt = now.Add(-5 * time.Second)
	fdb.byMAC["02:00:00:00:02:01"] = confirmedLoc(10101, "p-10101-new", now.Add(-5*time.Second))
	cycle(ctx, pl, prt)
	pub, _ = pl.Get("ws-p")
	e := pub.Teams[0].Seats[0].Entries
	if len(e) != 1 || e[0].Position == PositionConfirmed || !hasReason(e[0].PositionReasons, "seat_port_replaced") {
		t.Fatalf("replacement port silently confirmed: %+v", e)
	}
	var port string
	var n int
	if err := st.Reader().QueryRow(`SELECT port_id, count(*) FROM player_seat_bindings WHERE workspace_id='ws-p' AND valid_to IS NULL AND evidence_level='confirmed'`).Scan(&port, &n); err != nil || n != 1 || port != "p-10101" {
		t.Fatalf("confirmed binding rebound: port=%q n=%d err=%v", port, n, err)
	}
}

func hasReason(rs []string, want string) bool {
	for _, r := range rs {
		if r == want {
			return true
		}
	}
	return false
}

// B3-R2-1: a configured (static) seat port whose collected link is known
// down follows the same rule as an ifAlias seat port.
func TestB3R2StaticSeatPortLinkDownSkipped(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seats := &fakeSeatLookup{rows: []collect.DeviceSeatPort{{Team: 1, Seat: 1, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10101, PortID: "p-10101", PortName: "Gi1/0/1", OperStatus: 2}}}
	arp := &fakeARPLookup{rows: []collect.ARPEvidenceEntry{{Address: "192.0.2.2", IP: "10.10.1.21", MAC: "02:00:00:00:02:01", ObservedAt: now.Add(-20 * time.Second), Confirmed: true}}}
	fdb := fakeFDBEvidence{byMAC: map[string][]collect.FDBEvidenceLocation{"02:00:00:00:02:01": confirmedLoc(10101, "p-10101", now.Add(-15*time.Second))}}
	_, c := parsePlayers(t, "ws-p", `{"enabled":true,"layout":"match-5v5","wired_cidrs":["10.10.0.0/16"],
		"seat_ports":[{"team":1,"seat":1,"device":"192.0.2.10","if_index":10101}]}`)
	res := Discover(context.Background(), "ws-p", c, arp, seats, fdb, now)
	if len(res.Wired) != 0 || res.SkippedLinkDown != 1 {
		t.Fatalf("static seat port link down not skipped: wired=%+v skipped=%d", res.Wired, res.SkippedLinkDown)
	}
}

// B3-R2-1: ARP and FDB observations far apart in time, or conflicting
// evidence on another seat port, are never promoted to confirmed.
func TestB3R2InconsistentEvidenceNotConfirmed(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-p")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seats := &fakeSeatLookup{rows: []collect.DeviceSeatPort{
		{Team: 1, Seat: 1, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10101, PortID: "p-10101", PortName: "Gi1/0/1", OperStatus: 1},
		{Team: 1, Seat: 2, Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10102, PortID: "p-10102", PortName: "Gi1/0/2", OperStatus: 1},
	}}
	arp := &fakeARPLookup{rows: []collect.ARPEvidenceEntry{
		{Address: "192.0.2.2", IP: "10.10.1.21", MAC: "02:00:00:00:02:01", ObservedAt: now.Add(-10 * time.Second), Confirmed: true},
		{Address: "192.0.2.2", IP: "10.10.1.22", MAC: "02:00:00:00:02:02", ObservedAt: now.Add(-10 * time.Second), Confirmed: true},
	}}
	skewed := confirmedLoc(10101, "p-10101", now.Add(-4*time.Minute))
	conflicting := append(confirmedLoc(10102, "p-10102", now.Add(-10*time.Second)), collect.FDBEvidenceLocation{
		FDBLocation: snmp.FDBLocation{Address: "192.0.2.10", DeviceID: "sw-1", BootEpoch: "ep-1", IfIndex: 10101, PortID: "p-10101", PortMapped: true, ObservedAt: now.Add(-10 * time.Second)},
		Evidence:    inventory.FDBEvidence{Level: inventory.FDBSuspected, PortRole: inventory.PortRoleEdge, IdentityEvidence: "continuity_only"},
	})
	fdb := fakeFDBEvidence{byMAC: map[string][]collect.FDBEvidenceLocation{"02:00:00:00:02:01": skewed, "02:00:00:00:02:02": conflicting}}
	pl, prt, _, _ := seatRuntime(t, st, &now, seats, arp, fdb, `{"enabled":true,"layout":"match-5v5","wired_cidrs":["10.10.0.0/16"]}`)
	cycle(context.Background(), pl, prt)
	pub, ok := pl.Get("ws-p")
	if !ok {
		t.Fatal("no view")
	}
	for _, s := range pub.Teams[0].Seats[:2] {
		for _, e := range s.Entries {
			if e.Position == PositionConfirmed {
				t.Fatalf("seat %d-%d confirmed from inconsistent evidence: %+v", s.Team, s.Seat, e)
			}
		}
	}
}
