package workspace_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

type lcFixture struct {
	st    *storage.Store
	svc   *workspace.Service
	auth  *auth.Service
	admin string
	oper  string
	now   time.Time
}

func newLC(t *testing.T) *lcFixture {
	t.Helper()
	ctx := context.Background()
	st := testutil.Store(t)
	f := &lcFixture{st: st, svc: workspace.New(st), now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	a, err := auth.NewService(st, auth.Options{IdleTimeout: 30 * time.Minute, AbsoluteTimeout: 12 * time.Hour,
		KioskMaxTTL: 24 * time.Hour, KioskSessionTTL: time.Hour, MaxFailures: 3, Lockout: 15 * time.Minute,
		PasswordIterations: 1000, Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	f.auth = a
	if f.admin, err = a.CreateUser(ctx, "test", "admin", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	if err := a.Grant(ctx, "test", f.admin, auth.RoleAdmin, ""); err != nil {
		t.Fatal(err)
	}
	if f.oper, err = a.CreateUser(ctx, "test", "oper", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *lcFixture) mg() auth.TxGuard {
	return f.auth.TrustedGuard(f.admin, auth.ActionWorkspaceManage)
}

func (f *lcFixture) move(t *testing.T, ws, to string, gen int64) workspace.Lifecycle {
	t.Helper()
	f.now = f.now.Add(time.Minute)
	lc, err := f.svc.Transition(context.Background(), f.mg(), ws, workspace.TransitionRequest{To: to, ExpectedGeneration: gen}, f.now)
	if err != nil {
		t.Fatalf("%s -> %s: %v", ws, to, err)
	}
	return lc
}

func openWindows(t *testing.T, st *storage.Store, ws string) (ping, custom int) {
	t.Helper()
	r := st.Reader()
	if err := r.QueryRow(`SELECT count(*) FROM ping_target_windows WHERE workspace_id=? AND valid_to IS NULL`, ws).Scan(&ping); err != nil {
		t.Fatal(err)
	}
	if err := r.QueryRow(`SELECT count(*) FROM custom_ping_endpoint_windows WHERE workspace_id=? AND ended_at IS NULL`, ws).Scan(&custom); err != nil {
		t.Fatal(err)
	}
	return
}

// TestLifecycleABAWindowsAndReadOnly covers create (disabled) -> enable ->
// disable -> re-enable: the generation moves on every step (ABA visible),
// leaving active closes every authorization window in the same
// transaction, a re-enable opens new windows at its own time only (no
// inherited samples), and writes and window syncs of old tasks are refused
// while the Workspace is not active.
func TestLifecycleABAWindowsAndReadOnly(t *testing.T) {
	ctx := context.Background()
	f := newLC(t)
	var hooked []workspace.Lifecycle
	f.svc.OnLifecycle(func(_ context.Context, lc workspace.Lifecycle) { hooked = append(hooked, lc) })

	ws, err := f.svc.CreateDisabled(ctx, f.auth.TrustedGuard(f.admin, auth.ActionWorkspaceCreate), workspace.CreateRequest{ID: "ev-a", Name: "Event A"}, f.now)
	if err != nil || ws.Lifecycle != workspace.StateDisabled || ws.Generation != 1 || ws.Status != "inactive" {
		t.Fatalf("create: %+v %v", ws, err)
	}
	settings, _, _ := f.svc.Settings(ctx, "ev-a")
	if settings.RemoteOB.Enabled {
		t.Fatal("a new Workspace must default Remote OB off")
	}
	lc := f.move(t, "ev-a", workspace.StateActive, 1)
	if lc.Generation != 2 {
		t.Fatalf("enable generation %d", lc.Generation)
	}
	// Probe authorization in the first generation.
	custom := &ping.CustomStore{Store: f.st, Now: func() time.Time { return f.now }}
	cg := f.auth.TrustedGuard(f.admin, auth.ActionConfigWrite)
	name, grp, kind, addr := "dns", "Remote", ping.KindIPv4, "8.8.8.8"
	tgt, err := custom.Create(ctx, cg, "ev-a", ping.CustomChange{Name: &name, Group: &grp, Kind: &kind, Address: &addr}, ping.AddressPolicy{}.Check)
	if err != nil {
		t.Fatal(err)
	}
	if err := ping.SyncTargetWindows(ctx, f.st, []ping.Config{{WorkspaceID: "ev-a", Targets: []ping.TargetFile{{Job: "infra-core-ping", Address: "10.0.0.1"}}}}, f.now); err != nil {
		t.Fatal(err)
	}
	if err := ping.SyncPlayerWindows(ctx, f.st, map[string][]string{"ev-a": {"10.9.0.10"}}, nil, f.now); err != nil {
		t.Fatal(err)
	}
	if p, c := openWindows(t, f.st, "ev-a"); p != 2 || c != 1 {
		t.Fatalf("open windows before disable: ping=%d custom=%d", p, c)
	}

	lc = f.move(t, "ev-a", workspace.StateDisabled, 2)
	disabledAt := f.now
	if lc.Generation != 3 {
		t.Fatalf("disable generation %d", lc.Generation)
	}
	if p, c := openWindows(t, f.st, "ev-a"); p != 0 || c != 0 {
		t.Fatalf("windows left open after disable: ping=%d custom=%d", p, c)
	}
	// An old players task (targets computed before the disable) and an old
	// configured-target sync cannot re-open a window.
	if err := ping.SyncPlayerWindows(ctx, f.st, map[string][]string{"ev-a": {"10.9.0.10"}}, nil, f.now); err != nil {
		t.Fatal(err)
	}
	if err := ping.SyncTargetWindows(ctx, f.st, []ping.Config{{WorkspaceID: "ev-a", Targets: []ping.TargetFile{{Job: "infra-core-ping", Address: "10.0.0.1"}}}}, f.now); err != nil {
		t.Fatal(err)
	}
	if p, c := openWindows(t, f.st, "ev-a"); p != 0 || c != 0 {
		t.Fatalf("old task re-opened a window: ping=%d custom=%d", p, c)
	}
	// Historical read-only: configuration writes are refused in the
	// write transaction.
	name2 := "other"
	if _, err := custom.Update(ctx, cg, "ev-a", tgt.ID, tgt.Revision, ping.CustomChange{Name: &name2}, ping.AddressPolicy{}.Check); apperr.ReasonOf(err) != workspace.ReasonNotWritable {
		t.Fatalf("write on a disabled Workspace: %v", err)
	}
	var status string
	f.st.Reader().QueryRow(`SELECT status FROM workspaces WHERE id='ev-a'`).Scan(&status)
	if status != "inactive" {
		t.Fatalf("runtime gate %q", status)
	}
	// The runtime gate cannot be switched on behind the lifecycle.
	if err := f.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspaces SET status='active' WHERE id='ev-a'`)
		return err
	}); err == nil {
		t.Fatal("status became active while the lifecycle is disabled")
	}

	// Re-enable: generation 4 (not the 2 it had before: ABA is visible) and
	// a new custom window starting at the re-enable time.
	lc = f.move(t, "ev-a", workspace.StateActive, 3)
	if lc.Generation != 4 {
		t.Fatalf("re-enable generation %d", lc.Generation)
	}
	reenabled := float64(f.now.UnixNano()) / 1e9
	var seq int
	var started, notBefore float64
	if err := f.st.Reader().QueryRow(`SELECT window_seq, started_at, sample_not_before FROM custom_ping_endpoint_windows WHERE workspace_id='ev-a' AND ended_at IS NULL`).
		Scan(&seq, &started, &notBefore); err != nil {
		t.Fatal(err)
	}
	if seq != 2 || started != reenabled || notBefore != reenabled {
		t.Fatalf("re-opened window seq=%d started=%v not_before=%v want %v", seq, started, notBefore, reenabled)
	}
	var ended float64
	f.st.Reader().QueryRow(`SELECT ended_at FROM custom_ping_endpoint_windows WHERE workspace_id='ev-a' AND window_seq=1`).Scan(&ended)
	if ended != float64(disabledAt.UnixNano())/1e9 {
		t.Fatalf("first window ended at %v, want the disable time", ended)
	}
	// A stale generation (a client that saw generation 2) is refused.
	if _, err := f.svc.Transition(ctx, f.mg(), "ev-a", workspace.TransitionRequest{To: workspace.StateDisabled, ExpectedGeneration: 2}, f.now); apperr.ReasonOf(err) != workspace.ReasonGenerationChanged {
		t.Fatalf("stale generation: %v", err)
	}
	if len(hooked) != 3 || hooked[0].Generation != 2 || hooked[2].Generation != 4 || hooked[2].State != workspace.StateActive {
		t.Fatalf("post-commit hooks: %+v", hooked)
	}
}

func TestLifecycleTransitionsArchiveDeleteAndRBAC(t *testing.T) {
	ctx := context.Background()
	f := newLC(t)
	if _, err := f.svc.CreateDisabled(ctx, f.auth.TrustedGuard(f.oper, auth.ActionWorkspaceCreate), workspace.CreateRequest{ID: "ev-x", Name: "X"}, f.now); !apperr.Is(err, apperr.CodeForbidden) {
		t.Fatalf("operator created a Workspace: %v", err)
	}
	if _, err := f.svc.CreateDisabled(ctx, f.auth.TrustedGuard(f.admin, auth.ActionWorkspaceCreate), workspace.CreateRequest{ID: "ev-b", Name: "Event B", Metadata: map[string]string{"site": "hall-1"}}, f.now); err != nil {
		t.Fatal(err)
	}
	if err := f.auth.Grant(ctx, "test", f.oper, auth.RoleOperator, "ev-b"); err != nil {
		t.Fatal(err)
	}
	// Operators run a Workspace but do not manage its lifecycle.
	if _, err := f.svc.Transition(ctx, f.auth.TrustedGuard(f.oper, auth.ActionWorkspaceManage), "ev-b", workspace.TransitionRequest{To: workspace.StateActive, ExpectedGeneration: 1}, f.now); !apperr.Is(err, apperr.CodeForbidden) {
		t.Fatalf("operator transition: %v", err)
	}
	lc := f.move(t, "ev-b", workspace.StateActive, 1)
	if _, err := f.svc.Transition(ctx, f.mg(), "ev-b", workspace.TransitionRequest{To: workspace.StateArchived, ExpectedGeneration: lc.Generation}, f.now); apperr.ReasonOf(err) != workspace.ReasonTransitionRejected {
		t.Fatalf("active -> archived must go through disabled: %v", err)
	}
	// Name and metadata edit: ID immutable, generation and config revision
	// unchanged.
	newName := "Event B Finals"
	if _, err := f.svc.UpdateMeta(ctx, f.mg(), "ev-b", workspace.MetaUpdate{ExpectedGeneration: lc.Generation, Name: &newName}, f.now); err != nil {
		t.Fatal(err)
	}
	w, _ := f.svc.Get(ctx, "ev-b")
	if w.ID != "ev-b" || w.Name != newName || w.Generation != lc.Generation || w.ConfigRevision != 1 {
		t.Fatalf("after meta edit: %+v", w)
	}
	lc = f.move(t, "ev-b", workspace.StateDisabled, lc.Generation)
	lc = f.move(t, "ev-b", workspace.StateArchived, lc.Generation)
	w, _ = f.svc.Get(ctx, "ev-b")
	if w.Mode != "archived" || w.Status != "inactive" {
		t.Fatalf("archived row: %+v", w)
	}
	el, err := f.svc.Eligibility(ctx, "ev-b")
	if err != nil || el.Eligible || len(el.Blockers) == 0 {
		t.Fatalf("eligibility must never allow cleanup without an archive: %+v %v", el, err)
	}
	if _, err := f.svc.Transition(ctx, f.mg(), "ev-b", workspace.TransitionRequest{To: workspace.StateDeleted, ExpectedGeneration: lc.Generation, ConfirmName: "wrong"}, f.now); apperr.ReasonOf(err) != workspace.ReasonConfirmMismatch {
		t.Fatalf("delete without the confirmation: %v", err)
	}
	lc, err = f.svc.Transition(ctx, f.mg(), "ev-b", workspace.TransitionRequest{To: workspace.StateDeleted, ExpectedGeneration: lc.Generation, ConfirmName: newName}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Transition(ctx, f.mg(), "ev-b", workspace.TransitionRequest{To: workspace.StateDisabled, ExpectedGeneration: lc.Generation}, f.now); apperr.ReasonOf(err) != workspace.ReasonTransitionRejected {
		t.Fatalf("deleted is terminal: %v", err)
	}
	if list, _ := f.svc.List(ctx, nil); len(list) != 0 {
		t.Fatalf("deleted Workspace listed: %+v", list)
	}
	if all, _ := f.svc.ListAll(ctx, nil, true); len(all) != 1 {
		t.Fatalf("tombstone missing: %+v", all)
	}
	// The ID is never reused and history is kept.
	if _, err := f.svc.CreateDisabled(ctx, f.auth.TrustedGuard(f.admin, auth.ActionWorkspaceCreate), workspace.CreateRequest{ID: "ev-b", Name: "again"}, f.now); !apperr.Is(err, apperr.CodeConflict) {
		t.Fatalf("deleted ID reused: %v", err)
	}
	var cfg int
	f.st.Reader().QueryRow(`SELECT count(*) FROM workspace_config WHERE workspace_id='ev-b'`).Scan(&cfg)
	if cfg != 1 {
		t.Fatalf("config history removed: %d", cfg)
	}
	events, _ := f.svc.Events(ctx, "ev-b", 0)
	if len(events) != 5 || events[0].To != workspace.StateDeleted || events[len(events)-1].From != "created" {
		t.Fatalf("events: %+v", events)
	}
	if err := f.st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_lifecycle_events SET reason='x' WHERE workspace_id='ev-b'`)
		return err
	}); err == nil {
		t.Fatal("lifecycle events must be append-only")
	}
}
