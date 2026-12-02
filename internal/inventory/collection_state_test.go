package inventory_test

import (
	"database/sql"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// B1 close-out: read-side checks of state the collection runtime keeps in
// memory.

func exec(t *testing.T, s *storage.Store, q string, args ...any) {
	t.Helper()
	if err := s.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(q, args...); return err }); err != nil {
		t.Fatal(err)
	}
}

// The restart baseline is the accepted live observation only: late,
// isolated and conflicting records never replace it; an accepted reboot
// does.
func TestLatestEpochUsesOnlyTheAcceptedBaseline(t *testing.T) {
	repo, store := setup(t)
	const addr = "192.0.2.80"
	epoch := func() (string, string, bool) {
		t.Helper()
		e, at, ok, err := repo.LatestEpoch(ctx, "ws-a", "fixture", addr)
		if err != nil {
			t.Fatal(err)
		}
		return e, at.UTC().Format("15:04"), ok
	}
	if _, _, ok := epoch(); ok {
		t.Fatal("baseline without any observation")
	}
	obs := core(10, addr, "SER0000080", "core-80", itf(1, "Gi1/0/1", 6))
	ingest(t, repo, "ws-a", obs)
	reboot := obs
	reboot.ObservedAt, reboot.BootEpoch = testutil.Clock(15), "boot-2"
	if r := ingest(t, repo, "ws-a", reboot); r.Disposition != inventory.DispositionAttached {
		t.Fatalf("reboot: %+v", r)
	}
	want := testutil.Clock(15).UTC().Format("15:04")
	if e, at, ok := epoch(); !ok || e != "boot-2" || at != want {
		t.Fatalf("accepted reboot: %s %s %v", e, at, ok)
	}
	late := obs
	late.ObservedAt, late.BootEpoch = testutil.Clock(12), "boot-late"
	if r := ingest(t, repo, "ws-a", late); r.Disposition != inventory.DispositionLate {
		t.Fatalf("late: %+v", r)
	}
	iso := obs
	iso.ObservedAt, iso.BootEpoch, iso.SysObjectID = testutil.Clock(20), "boot-isolated", "1.3.6.1.4.1.9.1.9999"
	r := ingest(t, repo, "ws-a", iso)
	if r.Disposition != inventory.DispositionIsolated {
		t.Fatalf("isolated: %+v", r)
	}
	var state string
	if err := store.Reader().QueryRow(`SELECT identity_state FROM devices WHERE workspace_id='ws-a' AND id=?`,
		r.Decision.Candidates[0]).Scan(&state); err != nil || state != "conflict" {
		t.Fatalf("holder not marked conflict: %q %v", state, err)
	}
	if e, at, ok := epoch(); !ok || e != "boot-2" || at != want {
		t.Fatalf("late/isolated/conflict replaced the baseline: %s %s %v", e, at, ok)
	}
	// Another source's observation is no baseline for this source.
	if _, _, ok, err := repo.LatestEpoch(ctx, "ws-a", "snmp", addr); err != nil || ok {
		t.Fatalf("baseline from another source: %v %v", ok, err)
	}
}

// The isolation token changes with every decision or state the isolated
// observation depends on, and is the same inside and after the ingest
// transaction while nothing changed.
func TestIsolationStateTracksDecisionsAndHolders(t *testing.T) {
	e := newReviewEnv(t)
	const addr = "192.0.2.81"
	obs := core(10, addr, "SER0000081", "core-81", itf(1, "Gi1/0/1", 6))
	a := ingest(t, e.repo, "ws-a", obs)
	iso := obs
	iso.ObservedAt, iso.SysObjectID = testutil.Clock(11), "1.3.6.1.4.1.9.1.9999"
	r := ingest(t, e.repo, "ws-a", iso)
	if r.Disposition != inventory.DispositionIsolated || r.IsolationState == "" || r.ReviewID == "" {
		t.Fatalf("isolated: %+v", r)
	}
	token := func() string {
		t.Helper()
		s, err := e.repo.IsolationState(ctx, "ws-a", r.ReviewID, addr)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := token(); got != r.IsolationState {
		t.Fatalf("token after ingest %q, in ingest %q", got, r.IsolationState)
	}
	// Nothing identity-bearing changed: an unrelated device does not move it.
	ingest(t, e.repo, "ws-a", core(12, "192.0.2.82", "SER0000082", "core-82", itf(1, "Gi1/0/1", 6)))
	if got := token(); got != r.IsolationState {
		t.Fatalf("unrelated change moved the token: %q", got)
	}
	// A human decision ends it.
	if _, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionRejected,
		ExpectedRevision: 1, RequestKey: "req-isolation-01"}); err != nil {
		t.Fatal(err)
	}
	afterDecision := token()
	if afterDecision == r.IsolationState {
		t.Fatal("decision did not change the token")
	}
	// So does a state change of the holder (retirement).
	exec(t, e.store, `UPDATE devices SET lifecycle='retired' WHERE workspace_id='ws-a' AND id=?`, a.Decision.DeviceID)
	if token() == afterDecision {
		t.Fatal("retirement did not change the token")
	}
}

// A decision that changes no device state (weak-only evidence kept
// separate) still ends the isolation: the review itself is in the token.
func TestIsolationStateFollowsTheReviewAlone(t *testing.T) {
	e := newReviewEnv(t)
	const addr = "192.0.2.84"
	ingest(t, e.repo, "ws-a", core(10, addr, "SER0000084", "core-84", itf(1, "Gi1/0/1", 6)))
	weak := core(11, addr, "", "core-84", itf(1, "Gi1/0/1", 6)) // no serial: weak evidence only
	r := ingest(t, e.repo, "ws-a", weak)
	if r.Disposition != inventory.DispositionIsolated || r.ReviewID == "" {
		t.Fatalf("weak-only: %+v", r)
	}
	devicesBefore := e.count(`SELECT count(*) FROM devices WHERE workspace_id='ws-a' AND identity_state='verified' AND lifecycle='active'`)
	if _, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSeparate,
		ExpectedRevision: 1, RequestKey: "req-isolation-02"}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM devices WHERE workspace_id='ws-a' AND identity_state='verified' AND lifecycle='active'`); n != devicesBefore {
		t.Fatalf("setup: the decision changed device state (%d -> %d)", devicesBefore, n)
	}
	got, err := e.repo.IsolationState(ctx, "ws-a", r.ReviewID, addr)
	if err != nil {
		t.Fatal(err)
	}
	if got == r.IsolationState {
		t.Fatalf("review decision did not change the token %q", got)
	}
}

// Claims served from memory are checked against the current state.
func TestVerifyFDBClaims(t *testing.T) {
	repo, store := setup(t)
	const addr = "192.0.2.83"
	obs := core(10, addr, "SER0000083", "core-83", itf(10101, "Gi1/0/1", 6), itf(10102, "Gi1/0/2", 6))
	obs.Source = "snmp"
	dev := ingest(t, repo, "ws-a", obs).Decision.DeviceID
	var port string
	if err := store.Reader().QueryRow(`SELECT port_id FROM port_index_map WHERE workspace_id='ws-a' AND device_id=? AND if_index=10101 AND valid_to IS NULL`,
		dev).Scan(&port); err != nil {
		t.Fatal(err)
	}
	claims := []inventory.FDBClaim{
		{Address: addr, DeviceID: dev, Epoch: "boot-1", IfIndex: 10101, PortID: port},
		{Address: addr, DeviceID: dev, Epoch: "boot-0", IfIndex: 10101, PortID: port},
		{Address: addr, DeviceID: "dev_other", Epoch: "boot-1", IfIndex: 10101, PortID: port},
		{Address: addr, DeviceID: dev, Epoch: "boot-1", IfIndex: 10102, PortID: port},
		{Address: addr, DeviceID: dev, Epoch: "boot-1", IfIndex: 10102},
	}
	check := func(want ...string) {
		t.Helper()
		active, got, err := repo.VerifyFDBClaims(ctx, "ws-a", "snmp", claims)
		if err != nil || !active {
			t.Fatalf("active=%v err=%v", active, err)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("claim %d: %q, want %q (all %q)", i, got[i], want[i], got)
			}
		}
	}
	check("", inventory.FDBClaimIdentityChanged, inventory.FDBClaimIdentityChanged, inventory.FDBClaimPortChanged, "")
	// Frozen mapping: the port is no longer current; restored: current again.
	exec(t, store, `UPDATE port_index_map SET valid_to=valid_from WHERE workspace_id='ws-a' AND device_id=? AND if_index=10101`, dev)
	check(inventory.FDBClaimPortChanged)
	exec(t, store, `UPDATE port_index_map SET valid_to=NULL WHERE workspace_id='ws-a' AND device_id=? AND if_index=10101`, dev)
	check("")
	for _, q := range []string{
		`UPDATE devices SET identity_state='conflict' WHERE workspace_id='ws-a' AND id=?`,
		`UPDATE devices SET identity_state='verified', lifecycle='retired' WHERE workspace_id='ws-a' AND id=?`,
	} {
		exec(t, store, q, dev)
		check(inventory.FDBClaimIdentityChanged)
	}
	exec(t, store, `UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
	if active, _, err := repo.VerifyFDBClaims(ctx, "ws-a", "snmp", claims); err != nil || active {
		t.Fatalf("inactive Workspace verified: %v %v", active, err)
	}
}
