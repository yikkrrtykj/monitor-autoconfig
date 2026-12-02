package collect

import (
	"context"
	"database/sql"
	"encoding/json"
	"hash/fnv"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// promptPeriod returns a period of at least ten minutes whose stagger for
// the access target's task of class is under 20 ms: its first run starts
// at once and it never runs again during a test.
func (r *rig) promptPeriod() time.Duration { return r.promptPeriodFor(ClassInventory) }

func (r *rig) promptPeriodFor(class string) time.Duration {
	k := sched.Key{Workspace: "ws-a", Source: SourceSNMP, Target: netip.MustParseAddrPort(r.access.Addr().String()).Addr().String(), Class: class}
	h := fnv.New64a()
	_, _ = h.Write([]byte(k.String()))
	sum := h.Sum64()
	for p := uint64(10 * time.Minute); ; p++ {
		if sum%p < uint64(20*time.Millisecond) {
			return time.Duration(p)
		}
	}
}

func refreshProbe() inventory.RefreshRequest {
	return inventory.RefreshRequest{Source: "snmp", Address: "192.0.2.1", DeviceID: "dev-x", BaseSeq: 1, ContentFingerprint: "fp",
		BootEpoch: "e", Quality: "complete", ObservedAt: time.Now()}
}

// B1-R04: deterministic concurrency tests of the commit window. A gate
// stops the first run that reaches a control point until the test
// releases it; every control point is counted.
type gate struct {
	point   string
	reached chan struct{}
	release chan struct{}
	mu      sync.Mutex
	held    bool
	counts  map[string]int
}

func installGate(t *testing.T, point string) *gate {
	t.Helper()
	g := &gate{point: point, reached: make(chan struct{}), release: make(chan struct{}), counts: map[string]int{}}
	h := func(p string) {
		g.mu.Lock()
		g.counts[p]++
		first := p == g.point && !g.held
		if first {
			g.held = true
		}
		g.mu.Unlock()
		if first {
			close(g.reached)
			<-g.release
		}
	}
	testHook.Store(&h)
	t.Cleanup(func() {
		g.open()
		testHook.Store(nil)
	})
	return g
}

func (g *gate) wait(t *testing.T) {
	t.Helper()
	select {
	case <-g.reached:
	case <-time.After(10 * time.Second):
		t.Fatalf("no run reached %s", g.point)
	}
}

func (g *gate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

func (g *gate) count(p string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.counts[p]
}

// writes counts the runs that reached a database write (submit or refresh).
func (g *gate) writes() int { return g.count("before_submit") + g.count("before_refresh") }

// inventoryOnly is a single-target plan without FDB (one task, so the
// gate stops exactly the run under test).
func (r *rig) inventoryOnly(period time.Duration, mutate func(*Target)) Plan {
	t := target(r.access, "access", period)
	caps := map[string]bool{}
	for c := range t.Capabilities {
		if c != snmp.CapFDB {
			caps[c] = true
		}
	}
	t.Capabilities = caps
	if mutate != nil {
		mutate(&t)
	}
	return Plan{Workspaces: []Workspace{{ID: "ws-a", Targets: []Target{t}}}}
}

func (r *rig) observationRows(t *testing.T) int {
	return count(t, r.store, `SELECT count(*) FROM device_observations WHERE workspace_id='ws-a'`)
}

func (r *rig) commitRefused() int64 {
	var n int64
	for _, c := range r.engine.Status().Scheduler.Classes {
		n += c.CommitRefused
	}
	return n
}

// A target removed, replaced (configuration or credential rotated under
// the same name) or whose Workspace is deactivated while its run is on
// the network never commits; the new task's run is the only writer.
func TestCommitRefusedAfterPlanChange(t *testing.T) {
	cases := map[string]func(r *rig) Plan{
		"deleted target": func(r *rig) Plan { return Plan{Workspaces: []Workspace{{ID: "ws-a"}}} },
		"credential rotated": func(r *rig) Plan {
			return r.inventoryOnly(r.promptPeriod(), func(t *Target) { t.Credential.Community = community + "-rotated" })
		},
		"config replaced": func(r *rig) Plan {
			return r.inventoryOnly(r.promptPeriod(), func(t *Target) { t.Role = "core" })
		},
		"workspace deactivated": func(r *rig) Plan {
			if err := r.store.Write(context.Background(), func(tx *sql.Tx) error {
				_, err := tx.Exec(`UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
				return err
			}); err != nil {
				panic(err)
			}
			return r.inventoryOnly(r.promptPeriod(), nil)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r := setup(t)
			g := installGate(t, "network_done")
			if err := r.engine.Apply(context.Background(), r.inventoryOnly(r.promptPeriod(), nil)); err != nil {
				t.Fatal(err)
			}
			g.wait(t)
			if err := r.engine.Apply(context.Background(), change(r)); err != nil {
				t.Fatal(err)
			}
			g.open()
			waitFor(t, "refused commit", func() bool { return r.commitRefused() == 1 })
			time.Sleep(200 * time.Millisecond)
			// The agent answers only the old community, so the rotated
			// task's runs fail: nothing may be written at all.
			if name != "config replaced" {
				if g.writes() != 0 || r.observationRows(t) != 0 {
					t.Fatalf("old run wrote after %s: writes=%d rows=%d", name, g.writes(), r.observationRows(t))
				}
				return
			}
			// The replacing task's run is the only writer. Wait for its
			// committed row, not the hook before the write: under load the
			// submit is still in flight when the hook has fired.
			waitFor(t, "replacement run committed", func() bool { return r.observationRows(t) >= 1 })
			time.Sleep(200 * time.Millisecond)
			if g.writes() != 1 || r.observationRows(t) != 1 {
				t.Fatalf("%s: writes=%d rows=%d", name, g.writes(), r.observationRows(t))
			}
		})
	}
}

// Replace is the linearisation point: a run already inside its commit
// window finishes its write, and Apply returns only afterwards; once Apply
// returned, nothing of the removed target is published.
func TestApplyWaitsForAnOpenCommit(t *testing.T) {
	r := setup(t)
	g := installGate(t, "commit_open")
	if err := r.engine.Apply(context.Background(), r.inventoryOnly(r.promptPeriod(), nil)); err != nil {
		t.Fatal(err)
	}
	g.wait(t)
	done := make(chan error, 1)
	go func() { done <- r.engine.Apply(context.Background(), Plan{Workspaces: []Workspace{{ID: "ws-a"}}}) }()
	select {
	case err := <-done:
		t.Fatalf("Apply returned while a removed task was committing: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	g.open()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	rows := r.observationRows(t)
	if rows != 1 || g.count("before_end_commit") != 1 {
		t.Fatalf("the open commit must complete before Apply returns: rows=%d ends=%d", rows, g.count("before_end_commit"))
	}
	r.engine.mu.Lock()
	memos := len(r.engine.submitted)
	r.engine.mu.Unlock()
	if memos != 0 {
		t.Fatalf("removed target's memo survived Apply: %d", memos)
	}
	time.Sleep(200 * time.Millisecond)
	if r.observationRows(t) != rows {
		t.Fatal("removed target published after Apply returned")
	}
}

// A Workspace deactivated after the commit window opened is refused inside
// the write transaction: nothing is written.
func TestDeactivationInsideTheCommitWindow(t *testing.T) {
	r := setup(t)
	g := installGate(t, "before_submit")
	if err := r.engine.Apply(context.Background(), r.inventoryOnly(r.promptPeriod(), nil)); err != nil {
		t.Fatal(err)
	}
	g.wait(t)
	if err := r.store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	g.open()
	waitFor(t, "refused intake", func() bool { return r.engine.Status().Counters["intake_errors"] == 1 })
	if r.observationRows(t) != 0 {
		t.Fatal("observation written into a deactivated Workspace")
	}
	_, err := r.inv.RefreshObservation(context.Background(), "ws-a", refreshProbe())
	if err == nil || apperr.As(err).Code != apperr.CodeConflict {
		t.Fatalf("refresh into a deactivated Workspace: %v", err)
	}
}

// Shutdown: a run on the network when the scheduler stops never commits.
func TestShutdownRefusesCommit(t *testing.T) {
	r := setup(t)
	g := installGate(t, "network_done")
	if err := r.engine.Apply(context.Background(), r.inventoryOnly(r.promptPeriod(), nil)); err != nil {
		t.Fatal(err)
	}
	g.wait(t)
	stopped := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stopped <- r.sched.Stop(ctx)
	}()
	waitFor(t, "stopping", func() bool { return r.sched.Stopping() })
	g.open()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if g.writes() != 0 || r.observationRows(t) != 0 || g.count("commit_open") != 0 {
		t.Fatalf("run committed during shutdown: writes=%d", g.writes())
	}
}

// A failed reload never produces a partial plan: the previous plan stays
// whole and the status says so.
func TestFailedReloadKeepsThePreviousPlan(t *testing.T) {
	r := setup(t)
	if err := r.engine.Apply(context.Background(), r.plan(time.Hour)); err != nil {
		t.Fatal(err)
	}
	before := r.engine.Targets("ws-a")
	bad := r.plan(time.Hour)
	bad.Workspaces[0].Targets[1].InventoryPeriod = 0 // rejected by the scheduler
	bad.Workspaces[0].Targets[0].Role = "access"     // would change the first task
	if err := r.engine.Apply(context.Background(), bad); err == nil {
		t.Fatal("invalid plan applied")
	}
	st := r.engine.Status()
	if st.Plan.State != "previous_kept" || st.Plan.Generation != 1 || st.Plan.LastError == "" {
		t.Fatalf("plan status: %+v", st.Plan)
	}
	after := r.engine.Targets("ws-a")
	if len(after) != len(before) {
		t.Fatalf("partial plan: %d tasks before, %d after", len(before), len(after))
	}
	r.engine.mu.Lock()
	role := r.engine.active["ws-a"].Targets[0].Role
	r.engine.mu.Unlock()
	if role != "core" {
		t.Fatalf("partial plan applied: role %s", role)
	}
	r.engine.PlanRejected("unreadable")
	if st := r.engine.Status(); st.Plan.State != "previous_kept" || st.Plan.LastError != "unreadable" {
		t.Fatalf("rejected file: %+v", st.Plan)
	}
	if err := r.engine.Apply(context.Background(), r.plan(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if st := r.engine.Status(); st.Plan.State != "applied" || st.Plan.Generation != 2 || st.Plan.LastError != "" {
		t.Fatalf("recovered plan: %+v", st.Plan)
	}
}

// The task version carries a keyed digest of the credential: rotation
// under the same name changes it, but neither the digest nor the
// community appears in the status, the target list or a plan error.
func TestCredentialDigestIsNeverExposed(t *testing.T) {
	r := setup(t)
	tg := target(r.access, "access", time.Hour)
	v1 := r.engine.version(tg, ClassInventory)
	rot := tg
	rot.Credential.Community = community + "-rotated"
	v2 := r.engine.version(rot, ClassInventory)
	if v1 == v2 {
		t.Fatal("credential rotation under the same name does not change the task version")
	}
	other, _, _ := newEngine(t, r.store)
	if other.version(tg, ClassInventory) == v1 {
		t.Fatal("digest is not keyed per process")
	}
	if err := r.engine.Apply(context.Background(), r.plan(time.Hour)); err != nil {
		t.Fatal(err)
	}
	bad := r.plan(time.Hour)
	bad.Workspaces[0].Targets[1].InventoryPeriod = 0
	err := r.engine.Apply(context.Background(), bad)
	digest := strings.Split(v1, "|")[5]
	status, _ := json.Marshal(r.engine.Status())
	targets, _ := json.Marshal(r.engine.Targets("ws-a"))
	for _, out := range []string{string(status), string(targets), err.Error()} {
		if strings.Contains(out, digest) || strings.Contains(out, community) {
			t.Fatalf("credential material exposed: %s", out)
		}
	}
}

// One physical target is polled for one Workspace only: duplicated
// configuration, different credentials or roles and overlapping scopes in
// two Workspaces reject the whole plan, at parse time and at Apply.
func TestTargetInSeveralWorkspacesIsRejected(t *testing.T) {
	env := OSEnv()
	env.Getenv = func(k string) string {
		return map[string]string{"C_A": "ws-a-secret", "C_B": "ws-b-secret"}[k]
	}
	ws := func(id, cidr, cred, role, addr string) string {
		return `{"workspace_id":"` + id + `","allowed_cidrs":["` + cidr + `"],"credentials":{"c":{"version":"2c","community_env":"` + cred + `"}},
		  "targets":[{"address":"` + addr + `","kind":"switch","role":"` + role + `","credential":"c","capabilities":["ifmib"]}]}`
	}
	cases := map[string]string{
		"duplicate configuration": ws("ws-a", "192.0.2.0/24", "C_A", "core", "192.0.2.10") + "," + ws("ws-b", "192.0.2.0/24", "C_A", "core", "192.0.2.10"),
		"different credentials":   ws("ws-a", "192.0.2.0/24", "C_A", "core", "192.0.2.10") + "," + ws("ws-b", "192.0.2.0/24", "C_B", "core", "192.0.2.10"),
		"different roles":         ws("ws-a", "192.0.2.0/24", "C_A", "core", "192.0.2.10") + "," + ws("ws-b", "192.0.2.0/24", "C_A", "access", "192.0.2.10"),
		"overlapping scopes":      ws("ws-a", "192.0.2.0/24", "C_A", "core", "192.0.2.10") + "," + ws("ws-b", "192.0.2.8/29", "C_B", "core", "192.0.2.10"),
	}
	for name, body := range cases {
		_, err := ParseFile(strings.NewReader(`{"workspaces":[`+body+`]}`), env)
		if err == nil || !strings.Contains(err.Error(), "polled for one Workspace only") {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s: error leaks a credential: %v", name, err)
		}
	}
	// Disjoint targets in two Workspaces are fine.
	if _, err := ParseFile(strings.NewReader(`{"workspaces":[`+ws("ws-a", "192.0.2.0/24", "C_A", "core", "192.0.2.10")+","+
		ws("ws-b", "192.0.2.0/24", "C_B", "core", "192.0.2.11")+`]}`), env); err != nil {
		t.Fatal(err)
	}
	// Apply rejects the same plan and keeps the previous one.
	r := setup(t)
	testutil.Workspace(t, r.store, "ws-b")
	if err := r.engine.Apply(context.Background(), r.plan(time.Hour)); err != nil {
		t.Fatal(err)
	}
	both := r.plan(time.Hour)
	both.Workspaces = append(both.Workspaces, Workspace{ID: "ws-b", Targets: []Target{target(r.access, "access", time.Hour)}})
	if err := r.engine.Apply(context.Background(), both); err == nil {
		t.Fatal("plan with one target in two Workspaces applied")
	}
	if st := r.engine.Status(); st.Plan.State != "previous_kept" || len(st.Workspaces) != 1 || st.Scheduler.Workspaces["ws-b"].Tasks != 0 {
		t.Fatalf("rejected plan changed the runtime: %+v", st.Plan)
	}
}
