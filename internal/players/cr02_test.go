package players

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// hookValidator runs hook once, inside a refresh after discovery and
// before the commit section (where a concurrent Apply or lifecycle change
// lands), then delegates to the real validator.
type hookValidator struct {
	inner PlayerTargetValidator
	hook  func()
}

func (h *hookValidator) ValidatePlayerTargets(ctx context.Context, ws string, ts []ping.Target) ([]ping.Target, map[string]string, error) {
	if f := h.hook; f != nil {
		h.hook = nil
		f()
	}
	return h.inner.ValidatePlayerTargets(ctx, ws, ts)
}

func storeActive(st *storage.Store) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, ws string) (bool, error) {
		var status string
		err := st.Reader().QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status)
		if err == sql.ErrNoRows {
			return false, nil
		}
		return status == "active", err
	}
}

func dbExec(t *testing.T, st *storage.Store, q string, args ...any) {
	t.Helper()
	if err := st.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(q, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func offered(pl *Runtime, ws string) string {
	var out []string
	for _, t := range pl.PingTargets(ws) {
		out = append(out, t.Address)
	}
	return strings.Join(out, ",")
}

// failWindows makes every new player window write fail as a full disk
// would (real SQLite: the statement aborts, the transaction rolls back).
const failWindows = `CREATE TRIGGER cr02_full BEFORE INSERT ON ping_target_windows
	WHEN NEW.target_key LIKE 'player-ping|%' BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`

type cr02Rig struct {
	st  *storage.Store
	td  TargetDir
	pl  *Runtime
	prt *ping.Runtime
	hv  *hookValidator
}

func newCR02Rig(t *testing.T, wss ...string) *cr02Rig {
	st := testutil.Store(t)
	for _, ws := range wss {
		testutil.Workspace(t, st, ws)
	}
	td, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { now = now.Add(time.Second); return now }
	pl := &Runtime{Store: st, TargetDir: &td, Ping: noPing{}, ActiveWorkspace: storeActive(st), Now: clock}
	prt := ping.NewRuntime(ping.Options{Players: pl, Store: st, ActiveWorkspace: storeActive(st), Now: clock})
	hv := &hookValidator{inner: prt}
	pl.Validator = hv
	return &cr02Rig{st: st, td: td, pl: pl, prt: prt, hv: hv}
}

// C-R02: a player window that cannot be written (disk full) keeps every
// new target out of the offer and the file; the still-validated previous
// targets stay; the failure is observable and the next refresh retries.
// Static targets pass the same occupancy check (a configured target of the
// Workspace holds the address) and window write as discovered ones.
func TestCR02WindowWriteFailureWithholdsTargets(t *testing.T) {
	r := newCR02Rig(t, "ws-a")
	ctx := context.Background()
	raw := `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11","1-2=10.10.1.12"]}`
	pcfg, c := parsePlayers(t, "ws-a", raw)
	// 10.10.1.12 is first a configured infrastructure target of ws-a: the
	// static player target on it is not offered (cross-domain occupancy).
	held := pcfg
	held.Targets = []ping.TargetFile{{Job: "infra-core-ping", Address: "10.10.1.12", Name: "core"}}
	r.prt.Apply([]ping.Config{held})
	r.pl.Apply(map[string]Config{"ws-a": c})
	if got := offered(r.pl, "ws-a"); got != "" {
		t.Fatalf("Apply offered unvalidated static targets: %s", got)
	}
	r.pl.Refresh(ctx)
	if got := offered(r.pl, "ws-a"); got != "10.10.1.11" {
		t.Fatalf("static target on an occupied address offered: %s", got)
	}
	if got := strings.Join(openPlayerWindows(t, r.st, "ws-a"), ","); got != "10.10.1.11" {
		t.Fatalf("windows %s", got)
	}

	// The configured target goes; the window write fails (ENOSPC).
	dbExec(t, r.st, failWindows)
	r.prt.Apply([]ping.Config{pcfg})
	r.pl.Refresh(ctx)
	if got := offered(r.pl, "ws-a"); got != "10.10.1.11" {
		t.Fatalf("a target without a written window was offered: %s", got)
	}
	if text := readTargets(t, r.td, "ws-a"); !strings.Contains(text, "10.10.1.11") || strings.Contains(text, "10.10.1.12") {
		t.Fatalf("file after a failed window write:\n%s", text)
	}
	if got := strings.Join(openPlayerWindows(t, r.st, "ws-a"), ","); got != "10.10.1.11" {
		t.Fatalf("windows after the failure %s", got)
	}
	if !r.pl.WindowSyncPending() || !strings.Contains(r.pl.PublicationStatuses()["ws-a"].LastError, "window_sync_failed") {
		t.Fatalf("failure not observable: pending=%v %+v", r.pl.WindowSyncPending(), r.pl.PublicationStatuses()["ws-a"])
	}
	// Retried on every refresh, still withheld while the disk is full.
	r.pl.Refresh(ctx)
	if got := offered(r.pl, "ws-a"); got != "10.10.1.11" || !r.pl.WindowSyncPending() {
		t.Fatalf("retry while failing: %s", got)
	}
	// Space is back: the next refresh writes the window, then offers.
	dbExec(t, r.st, `DROP TRIGGER cr02_full`)
	r.pl.Refresh(ctx)
	if got := offered(r.pl, "ws-a"); got != "10.10.1.11,10.10.1.12" || r.pl.WindowSyncPending() {
		t.Fatalf("after recovery: %s pending=%v", got, r.pl.WindowSyncPending())
	}
	if text := readTargets(t, r.td, "ws-a"); !strings.Contains(text, "10.10.1.12") {
		t.Fatalf("file after recovery:\n%s", text)
	}

	// A configuration change while the disk is full offers nothing new:
	// Apply closed the previous windows, none could be re-opened.
	dbExec(t, r.st, failWindows)
	_, c2 := parsePlayers(t, "ws-a", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11","1-3=10.10.1.13"]}`)
	r.pl.Apply(map[string]Config{"ws-a": c2})
	r.pl.Refresh(ctx)
	if got := offered(r.pl, "ws-a"); got != "" || len(openPlayerWindows(t, r.st, "ws-a")) != 0 || readTargets(t, r.td, "ws-a") != "" {
		t.Fatalf("changed configuration under a failed window write: offered %q windows %v", got, openPlayerWindows(t, r.st, "ws-a"))
	}
}

// C-R02: lifecycle changes that land while a refresh is between discovery
// and its commit: the old task never offers, writes a file or (re)opens a
// window for the old generation; a re-enabled Workspace or another
// Workspace reusing the address only gets what its own refresh commits.
func TestCR02LifecycleDuringRefresh(t *testing.T) {
	ctx := context.Background()
	raw := `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11"]}`

	t.Run("disabled; old task completes", func(t *testing.T) {
		r := newCR02Rig(t, "ws-a")
		pa, ca := parsePlayers(t, "ws-a", raw)
		r.prt.Apply([]ping.Config{pa})
		r.pl.Apply(map[string]Config{"ws-a": ca})
		r.hv.hook = func() {
			dbExec(t, r.st, `UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
			r.pl.Apply(map[string]Config{})
		}
		r.pl.Refresh(ctx)
		if got := offered(r.pl, "ws-a"); got != "" || len(openPlayerWindows(t, r.st, "ws-a")) != 0 || readTargets(t, r.td, "ws-a") != "" {
			t.Fatalf("old task committed after disable: %q %v", got, openPlayerWindows(t, r.st, "ws-a"))
		}
	})

	t.Run("disabled then re-enabled", func(t *testing.T) {
		r := newCR02Rig(t, "ws-a")
		pa, ca := parsePlayers(t, "ws-a", raw)
		r.prt.Apply([]ping.Config{pa})
		r.pl.Apply(map[string]Config{"ws-a": ca})
		r.pl.Refresh(ctx)
		first := openPlayerWindows(t, r.st, "ws-a")
		_, ca2 := parsePlayers(t, "ws-a", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11","1-2=10.10.1.12"]}`)
		r.hv.hook = func() {
			dbExec(t, r.st, `UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
			r.pl.Apply(map[string]Config{})
			dbExec(t, r.st, `UPDATE workspaces SET status='active' WHERE id='ws-a'`)
			r.pl.Apply(map[string]Config{"ws-a": ca2})
		}
		// The old task (one target) is fenced by the new generation.
		r.pl.Refresh(ctx)
		if len(first) != 1 || offered(r.pl, "ws-a") != "" || len(openPlayerWindows(t, r.st, "ws-a")) != 0 {
			t.Fatalf("old task committed into the re-enabled generation: %q %v", offered(r.pl, "ws-a"), openPlayerWindows(t, r.st, "ws-a"))
		}
		var closed int
		if err := r.st.Reader().QueryRow(`SELECT count(*) FROM ping_target_windows WHERE workspace_id='ws-a' AND valid_to IS NOT NULL`).Scan(&closed); err != nil || closed != 1 {
			t.Fatalf("the previous generation's window was not closed: %d %v", closed, err)
		}
		r.pl.Refresh(ctx)
		if got := offered(r.pl, "ws-a"); got != "10.10.1.11,10.10.1.12" || len(openPlayerWindows(t, r.st, "ws-a")) != 2 {
			t.Fatalf("re-enabled generation: %q %v", got, openPlayerWindows(t, r.st, "ws-a"))
		}
	})

	t.Run("disabled; another Workspace reuses the address", func(t *testing.T) {
		r := newCR02Rig(t, "ws-a", "ws-b")
		pa, ca := parsePlayers(t, "ws-a", raw)
		pb, cb := parsePlayers(t, "ws-b", raw)
		r.prt.Apply([]ping.Config{pa})
		r.pl.Apply(map[string]Config{"ws-a": ca})
		r.pl.Refresh(ctx)
		r.hv.hook = func() {
			dbExec(t, r.st, `UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
			r.prt.Apply([]ping.Config{pb})
			r.pl.Apply(map[string]Config{"ws-b": cb})
		}
		r.pl.Refresh(ctx) // ws-a's old task: fenced
		if offered(r.pl, "ws-a") != "" || len(openPlayerWindows(t, r.st, "ws-a")) != 0 || readTargets(t, r.td, "ws-a") != "" {
			t.Fatalf("ws-a kept the address: %v", openPlayerWindows(t, r.st, "ws-a"))
		}
		r.pl.Refresh(ctx)
		if offered(r.pl, "ws-b") != "10.10.1.11" || strings.Join(openPlayerWindows(t, r.st, "ws-b"), ",") != "10.10.1.11" {
			t.Fatalf("ws-b reuse: %q %v", offered(r.pl, "ws-b"), openPlayerWindows(t, r.st, "ws-b"))
		}
	})
}

// C-R02: a revoke that fails stays pending (System Health:
// player_pending_revokes) and is retried by every refresh; a restarted
// process re-derives the state: it revokes the orphan file and closes the
// windows the previous process left open.
func TestCR02RevokeRetryAndRestart(t *testing.T) {
	ctx := context.Background()
	r := newCR02Rig(t, "ws-a")
	pa, ca := parsePlayers(t, "ws-a", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11"]}`)
	r.prt.Apply([]ping.Config{pa})
	r.pl.Apply(map[string]Config{"ws-a": ca})
	r.pl.Refresh(ctx)
	if readTargets(t, r.td, "ws-a") == "" || len(openPlayerWindows(t, r.st, "ws-a")) != 1 {
		t.Fatal("not published")
	}
	// A new process with an empty plan: the file of the previous process
	// is an orphan and its windows must close.
	pl2 := &Runtime{Store: r.st, TargetDir: &r.td, Ping: noPing{}, ActiveWorkspace: storeActive(r.st), Now: time.Now}
	pl2.Apply(map[string]Config{})
	if readTargets(t, r.td, "ws-a") != "" || len(openPlayerWindows(t, r.st, "ws-a")) != 0 || pl2.PendingRevokes() != 0 {
		t.Fatalf("restart left the previous file or windows: %v", openPlayerWindows(t, r.st, "ws-a"))
	}
}
