package snapshot_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func hubFixture(t *testing.T) (*fixture, *snapshot.Hub, *clock) {
	t.Helper()
	f := setup(t)
	c := &clock{t: f.now}
	builder := snapshot.NewBuilder(f.store, 2*time.Minute, c.now)
	return f, snapshot.NewHub(builder, f.store, 30*time.Second, c.now), c
}

func writes(s *storage.Store) int64 {
	n, _ := s.WriteCounts()
	return n
}

func mustRefresh(t *testing.T, hub *snapshot.Hub, ws string) bool {
	t.Helper()
	changed, err := hub.Refresh(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

// F-01: reads never write, never create versions, and share one object.
func TestGetNeverWritesAndSharesOnePublishedSnapshot(t *testing.T) {
	f, hub, c := hubFixture(t)
	if _, err := hub.Get("ws-a"); err != snapshot.ErrNotReady {
		t.Fatalf("before the first refresh Get must report not ready, got %v", err)
	}
	f.run(t, "icmp", c.now(), "", f.infra("core", "up"))
	mustRefresh(t, hub, "ws-a")
	before := writes(f.store)
	first, _ := hub.Get("ws-a")
	var wg sync.WaitGroup
	var distinct atomic.Int32
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				snap, err := hub.Get("ws-a")
				if err != nil || snap.Version != first.Version {
					distinct.Add(1)
				}
				if snap != first {
					distinct.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if distinct.Load() != 0 {
		t.Fatalf("readers saw %d differing snapshots", distinct.Load())
	}
	if after := writes(f.store); after != before {
		t.Fatalf("6000 GETs caused %d write transactions", after-before)
	}
	var rows int
	f.store.Reader().QueryRow(`SELECT count(*) FROM snapshots WHERE workspace_id='ws-a'`).Scan(&rows)
	if rows != 1 {
		t.Fatalf("snapshot rows %d", rows)
	}
}

func TestSameContentKeepsVersionAndChangeAddsExactlyOne(t *testing.T) {
	f, hub, c := hubFixture(t)
	f.run(t, "icmp", c.now(), "", f.infra("core", "up"))
	mustRefresh(t, hub, "ws-a")
	v1, _ := hub.Get("ws-a")
	before := writes(f.store)
	c.advance(5 * time.Second)
	for i := 0; i < 50; i++ {
		if mustRefresh(t, hub, "ws-a") {
			t.Fatal("unchanged content produced a new version")
		}
	}
	if writes(f.store) != before {
		t.Fatal("re-checks with unchanged content wrote to the database")
	}
	recheck, _ := hub.Get("ws-a")
	if recheck.Version != v1.Version || recheck.GeneratedAt != v1.GeneratedAt || recheck.CheckedAt == v1.CheckedAt {
		t.Fatalf("re-check must keep version and generation time and advance check time: %+v vs %+v", recheck, v1)
	}
	f.run(t, "icmp", c.now(), "", f.infra("stage-a", "down"))
	if !mustRefresh(t, hub, "ws-a") {
		t.Fatal("changed content did not publish a new version")
	}
	v2, _ := hub.Get("ws-a")
	if v2.Version != v1.Version+1 || v2.NetworkHealth != "degraded" || v2.StateRevision <= v1.StateRevision {
		t.Fatalf("v2: %+v", v2)
	}
	if got := writes(f.store) - before; got != 2 { // RecordRun + snapshot insert
		t.Fatalf("a content change should cost one data write and one snapshot write, got %d", got)
	}
}

func TestFreshnessAdvancesWithoutNewData(t *testing.T) {
	f, hub, c := hubFixture(t)
	f.run(t, "icmp", c.now(), "", f.infra("core", "up"), f.infra("stage-a", "up"), f.infra("stage-b", "up"))
	mustRefresh(t, hub, "ws-a")
	fresh, _ := hub.Get("ws-a")
	if fresh.NetworkHealth != "normal" {
		t.Fatalf("health %s", fresh.NetworkHealth)
	}
	c.advance(3 * time.Minute) // beyond the 2 minute max age, no new data
	if !mustRefresh(t, hub, "ws-a") {
		t.Fatal("staleness did not produce a new version")
	}
	stale, _ := hub.Get("ws-a")
	if stale.NetworkHealth != "unknown" || stale.Coverage.Sources[0].Freshness != "stale" {
		t.Fatalf("time passing must make the snapshot stale: %+v", stale.Coverage.Sources[0])
	}
}

// The original defect: a slow, older computation finishing after a newer one.
// Generation is serialised and each computation reads state and revision in
// one transaction, so every published version reflects a revision at least
// as new as the previous one, and watermarks never go backwards.
func TestInterleavedUpdatesNeverPublishOlderState(t *testing.T) {
	f, hub, c := hubFixture(t)
	f.run(t, "icmp", c.now(), "", f.infra("core", "up"))
	mustRefresh(t, hub, "ws-a")
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var published sync.Map
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := hub.Refresh(ctx, "ws-a"); err != nil {
					t.Error(err)
					return
				}
				snap, _ := hub.Get("ws-a")
				published.Store(snap.Version, snap)
			}
		}()
	}
	for i := 0; i < 40; i++ {
		c.advance(time.Second)
		state := "up"
		if i%2 == 0 {
			state = "down"
		}
		f.run(t, "icmp", c.now(), "", f.infra("core", state))
	}
	close(stop)
	wg.Wait()
	mustRefresh(t, hub, "ws-a")
	final, _ := hub.Get("ws-a")
	coreState := ""
	for _, target := range final.Infra.Targets {
		if target.Role == "core" {
			coreState = target.State
		}
	}
	if coreState != "up" { // the last run (i=39) reported core up
		t.Fatalf("final core state %q does not reflect the last update", coreState)
	}
	rows, err := f.store.Reader().Query(`SELECT version, state_revision, body FROM snapshots WHERE workspace_id='ws-a' ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	lastRevision, lastVersion, lastCollected := int64(-1), 0, ""
	for rows.Next() {
		var version int
		var revision int64
		var body string
		if err := rows.Scan(&version, &revision, &body); err != nil {
			t.Fatal(err)
		}
		collected := extractCollected(body)
		if version != lastVersion+1 || revision < lastRevision || collected < lastCollected {
			t.Fatalf("version %d (revision %d, collected %s) regressed after version %d (revision %d, collected %s)",
				version, revision, collected, lastVersion, lastRevision, lastCollected)
		}
		lastRevision, lastVersion, lastCollected = revision, version, collected
	}
}

func extractCollected(body string) string {
	var doc struct {
		Coverage struct {
			Sources []struct {
				Source      string  `json:"source"`
				CollectedAt *string `json:"collected_at"`
			} `json:"sources"`
		} `json:"coverage"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		return ""
	}
	for _, s := range doc.Coverage.Sources {
		if s.Source == "icmp" && s.CollectedAt != nil {
			return *s.CollectedAt
		}
	}
	return ""
}

func TestPersistFailureKeepsPreviousSnapshotPublished(t *testing.T) {
	f, hub, c := hubFixture(t)
	f.run(t, "icmp", c.now(), "", f.infra("core", "up"))
	mustRefresh(t, hub, "ws-a")
	good, _ := hub.Get("ws-a")
	// Block snapshot inserts: the next content change cannot be persisted.
	if err := f.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER block_snapshots BEFORE INSERT ON snapshots BEGIN SELECT RAISE(ABORT, 'disk unavailable'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.run(t, "icmp", c.now(), "", f.infra("core", "down"))
	if _, err := hub.Refresh(ctx, "ws-a"); err == nil {
		t.Fatal("persist failure must be reported")
	}
	current, _ := hub.Get("ws-a")
	if current.Version != good.Version || current.NetworkHealth != good.NetworkHealth || current.GeneratedAt != good.GeneratedAt {
		t.Fatal("an unpersisted version was published")
	}
	if !current.RefreshFailed || current.RefreshFailingSince == "" || current.Freshness != "fresh" {
		t.Fatalf("a failing refresh must be visible while the last snapshot is still valid: %+v", current)
	}
	if st := hub.Statuses()["ws-a"]; st.LastError == "" || st.Version != good.Version {
		t.Fatalf("status must expose the failure: %+v", st)
	}
	f.store.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(`DROP TRIGGER block_snapshots`); return err })
	if !mustRefresh(t, hub, "ws-a") {
		t.Fatal("recovery did not publish the pending change")
	}
	if st := hub.Statuses()["ws-a"]; st.LastError != "" || st.Version != good.Version+1 {
		t.Fatalf("after recovery: %+v", st)
	}
	if recovered, _ := hub.Get("ws-a"); recovered.RefreshFailed || recovered.RefreshFailingSince != "" {
		t.Fatalf("failure flags must clear after recovery: %+v", recovered)
	}
}

func TestRestartRestoresLatestDurableSnapshotAndContinuesVersions(t *testing.T) {
	f, hub, c := hubFixture(t)
	f.run(t, "icmp", c.now(), "", f.infra("core", "up"))
	mustRefresh(t, hub, "ws-a")
	f.run(t, "icmp", c.now(), "", f.infra("stage-a", "down"))
	mustRefresh(t, hub, "ws-a")
	before, _ := hub.Get("ws-a")
	restarted := snapshot.NewHub(snapshot.NewBuilder(f.store, 2*time.Minute, c.now), f.store, 30*time.Second, c.now)
	if err := restarted.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	restored, err := restarted.Get("ws-a")
	if err != nil || !restored.Restored || restored.Version != before.Version || restored.NetworkHealth != before.NetworkHealth {
		t.Fatalf("restored: %+v %v", restored, err)
	}
	if mustRefresh(t, restarted, "ws-a") {
		t.Fatal("identical content after restart must not create a version")
	}
	f.run(t, "icmp", c.now(), "", f.infra("stage-b", "down"))
	mustRefresh(t, restarted, "ws-a")
	if next, _ := restarted.Get("ws-a"); next.Version != before.Version+1 || next.Restored {
		t.Fatalf("versions must continue after restart: %+v", next)
	}
}

func TestWorkspacesAreIsolatedUnderConcurrentRefresh(t *testing.T) {
	f, hub, c := hubFixture(t)
	testutil.Workspace(t, f.store, "ws-b")
	f.run(t, "icmp", c.now(), "", f.infra("core", "down"))
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); hub.Refresh(ctx, "ws-a") }()
		go func() { defer wg.Done(); hub.Refresh(ctx, "ws-b") }()
	}
	wg.Wait()
	a, _ := hub.Get("ws-a")
	b, _ := hub.Get("ws-b")
	if a.WorkspaceID != "ws-a" || b.WorkspaceID != "ws-b" || a.NetworkHealth != "critical" || b.NetworkHealth != "unknown" || b.Infra.Total != 0 {
		t.Fatalf("cross-workspace leakage: a=%s/%s b=%s/%s total=%d", a.WorkspaceID, a.NetworkHealth, b.WorkspaceID, b.NetworkHealth, b.Infra.Total)
	}
}

func TestRunLoopRefreshesOnTimerAndNotify(t *testing.T) {
	f, hub, c := hubFixture(t)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { hub.Run(runCtx, 20*time.Millisecond, nil); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := hub.Get("ws-a"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timer refresh never published")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.run(t, "icmp", c.now(), "", f.infra("core", "down"))
	hub.Notify("ws-a")
	for {
		if snap, _ := hub.Get("ws-a"); snap.NetworkHealth == "critical" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("notify refresh never published")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run loop did not stop")
	}
}
