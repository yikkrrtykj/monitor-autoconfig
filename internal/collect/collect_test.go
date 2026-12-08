package collect

import (
	"context"
	"database/sql"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

const community = "b1-engine-test-community"

func loadFixture(t testing.TB, name string) map[string]snmptest.Value {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "fixtures", "v2", "b1-snmp", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	table, err := snmptest.ParseSnmprec(f)
	if err != nil {
		t.Fatal(err)
	}
	return table
}

type rig struct {
	store  *storage.Store
	inv    *inventory.Repository
	sched  *sched.Scheduler
	engine *Engine
	fdb    *snmp.FDBCache
	stack  *snmptest.Agent
	access *snmptest.Agent
}

// newEngine builds an engine with a short SNMP request timeout so that the
// timeout tests stay fast. A test that asserts identity outcomes passes a
// longer one: under load a 200 ms timeout truncates walks, and a walk
// without ENTITY/LLDP is (correctly) weak evidence.
func newEngine(t *testing.T, store *storage.Store, requestTimeout ...time.Duration) (*Engine, *sched.Scheduler, *snmp.FDBCache) {
	t.Helper()
	cfg := sched.DefaultConfig()
	cfg.MinPeriod = time.Millisecond
	s, err := sched.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	inv := inventory.New(store)
	lim := snmp.DefaultLimits()
	lim.RequestTimeout = 200 * time.Millisecond
	if len(requestTimeout) > 0 {
		lim.RequestTimeout = requestTimeout[0]
	}
	fdb := snmp.NewFDBCache(snmp.DefaultFDBLimits(), 15*time.Minute)
	e := NewEngine(Deps{Scheduler: s, Intake: intake.New(inv, intake.DefaultPolicy(), nil), Inventory: inv,
		Active: StoreChecker(store.Reader()), Limits: lim, MaxFDBRows: 10000, MaxNeighbors: 1000, FDB: fdb,
		Epochs: snmp.NewEpochTracker(1000)})
	return e, s, fdb
}

func setup(t *testing.T, requestTimeout ...time.Duration) *rig {
	t.Helper()
	store := testutil.Store(t)
	testutil.Workspace(t, store, "ws-a")
	r := &rig{store: store, inv: inventory.New(store)}
	r.engine, r.sched, r.fdb = newEngine(t, store, requestTimeout...)
	var err error
	if r.stack, err = snmptest.Listen("127.0.0.2:0", community, loadFixture(t, "synthetic-cisco-stack.snmprec")); err != nil {
		t.Fatal(err)
	}
	if r.access, err = snmptest.Listen("127.0.0.3:0", community, loadFixture(t, "synthetic-cisco-access.snmprec")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.stack.Close(); _ = r.access.Close() })
	return r
}

func target(a *snmptest.Agent, role string, period time.Duration) Target {
	ap := netip.MustParseAddrPort(a.Addr().String())
	caps, _ := snmp.ParseCapabilities([]string{"ifmib", "lag", "entity", "stackwise", "lldp", "cdp", "fdb"})
	return Target{Address: ap.Addr(), Port: ap.Port(), Kind: "switch", Role: role, Credential: snmp.Credentials{Version: "2c", Community: community},
		CredentialName: "c", Capabilities: caps, InventoryPeriod: period, FDBPeriod: period}
}

func (r *rig) plan(period time.Duration) Plan {
	return Plan{Workspaces: []Workspace{{ID: "ws-a", Targets: []Target{target(r.stack, "core", period), target(r.access, "access", period)}}}}
}

func count(t *testing.T, s *storage.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.Reader().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// waitTimeout bounds every wait on an observable condition: generous so a
// loaded CI runner (race detector, parallel packages) only slows a test
// down, never fails it; a condition that never holds still fails.
const waitTimeout = 60 * time.Second

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// outcomePeriod / outcomeTimeout: tests that assert collection outcomes
// (not timeouts) give each run a budget a loaded race-detector runner can
// meet (a run gets period/2); with 150 ms / 200 ms every walk could be
// truncated under load and the observed conditions never hold.
const (
	outcomePeriod  = time.Second
	outcomeTimeout = time.Second
)

func TestEngineEndToEnd(t *testing.T) {
	r := setup(t, outcomeTimeout)
	if err := r.engine.Apply(context.Background(), r.plan(outcomePeriod)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "two devices and one link", func() bool {
		return count(t, r.store, `SELECT count(*) FROM devices WHERE workspace_id='ws-a'`) == 2 &&
			count(t, r.store, `SELECT count(*) FROM links WHERE workspace_id='ws-a' AND state='active'`) == 1
	})
	// Both ends of the link resolved to the advertised ports.
	var aName, bName string
	if err := r.store.Reader().QueryRow(`SELECT (SELECT name FROM port_names WHERE port_id=l.a_port_id LIMIT 1), (SELECT name FROM port_names WHERE port_id=l.b_port_id LIMIT 1) FROM links l WHERE workspace_id='ws-a'`).Scan(&aName, &bName); err != nil {
		t.Fatal(err)
	}
	if got := aName + "," + bName; !strings.Contains(got, "Gi1/0/1") || !strings.Contains(got, "Gi1/0/24") {
		t.Fatalf("link ports %s", got)
	}
	// Stack members arrived as components through B0 intake.
	if n := count(t, r.store, `SELECT count(*) FROM device_components WHERE workspace_id='ws-a'`); n < 2 {
		t.Fatalf("components %d", n)
	}
	waitFor(t, "fdb cache", func() bool { return len(r.fdb.Lookup("ws-a", "00:00:5e:00:53:10", time.Now())) == 1 })
	loc := r.fdb.Lookup("ws-a", "00:00:5e:00:53:10", time.Now())[0]
	if loc.IfIndex != 20102 || loc.DeviceID == "" {
		t.Fatalf("fdb location %+v", loc)
	}
	// Several more polls: wait for the counters they produce instead of a
	// fixed sleep (bounded by waitTimeout).
	waitFor(t, "repeated polls", func() bool {
		st := r.engine.Status()
		return st.Counters["links_resolved"] >= 1 && st.Counters["links_unchanged"] >= 1 &&
			st.Gaps["neighbor_"+snmp.NeighborRemoteUnverified] >= 1 && st.EpochVerdict[snmp.EpochSame] >= 2
	})
	st := r.engine.Status()
	if st.Counters["links_resolved"] < 1 || st.Counters["links_unchanged"] < 1 || st.Gaps["neighbor_"+snmp.NeighborRemoteUnverified] < 1 {
		t.Fatalf("status counters %+v gaps %+v", st.Counters, st.Gaps)
	}
	// Unchanged neighbours are not re-written every poll.
	// Hold time is three periods, so each direction is re-submitted at
	// most every second poll.
	var runs int64
	for _, c := range st.Scheduler.Classes {
		if c.Class == ClassInventory {
			runs = c.ByStatus[sched.StatusOK] + c.ByStatus[sched.StatusPartial]
		}
	}
	if n := count(t, r.store, `SELECT count(*) FROM link_evidence WHERE workspace_id='ws-a'`); int64(n) > runs/2+2 {
		t.Fatalf("link evidence rows %d for %d inventory runs: written every poll", n, runs)
	}
	if st.Scheduler.Workspaces["ws-a"].Tasks != 4 || st.Targets != 2 {
		t.Fatalf("tasks %+v", st.Scheduler.Workspaces)
	}
	// Boot epoch stayed the same across polls.
	if st.EpochVerdict[snmp.EpochRebooted] != 0 || st.EpochVerdict[snmp.EpochSame] == 0 {
		t.Fatalf("verdicts %+v", st.EpochVerdict)
	}
	if n := count(t, r.store, `SELECT count(*) FROM inventory_events WHERE workspace_id='ws-a' AND kind='boot_epoch_changed'`); n != 0 {
		t.Fatalf("boot epoch events %d", n)
	}
}

func TestSilentTargetNeverRemovesPorts(t *testing.T) {
	r := setup(t)
	if err := r.engine.Apply(context.Background(), r.plan(150*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	stackAddr := netip.MustParseAddrPort(r.stack.Addr().String()).Addr().String()
	waitFor(t, "stack ports", func() bool { return count(t, r.store, `SELECT count(*) FROM devices WHERE workspace_id='ws-a'`) == 2 })
	before := count(t, r.store, `SELECT count(*) FROM ports WHERE workspace_id='ws-a' AND state='present'`)
	observations := count(t, r.store, `SELECT count(*) FROM device_observations WHERE workspace_id='ws-a' AND management_address=?`, stackAddr)
	r.stack.SetMode(snmptest.Silent)
	time.Sleep(time.Second)
	if after := count(t, r.store, `SELECT count(*) FROM ports WHERE workspace_id='ws-a' AND state='present'`); after != before {
		t.Fatalf("present ports %d -> %d after timeouts", before, after)
	}
	// At most the run in flight when the agent went silent was recorded.
	if n := count(t, r.store, `SELECT count(*) FROM device_observations WHERE workspace_id='ws-a' AND management_address=?`, stackAddr); n > observations+1 {
		t.Fatalf("observations kept arriving from a silent agent: %d -> %d", observations, n)
	}
	var stackStatus sched.TargetStatus
	for _, ts := range r.engine.Targets("ws-a") {
		if ts.Target == stackAddr && ts.Class == ClassInventory {
			stackStatus = ts
		}
	}
	if stackStatus.Status != sched.StatusTimeout || stackStatus.Failures == 0 {
		t.Fatalf("stack status %+v", stackStatus)
	}
	// A truncated walk is partial: ports are not marked absent either.
	r.stack.SetMode(snmptest.Normal)
	table := loadFixture(t, "synthetic-cisco-stack.snmprec")
	for k := range table {
		if strings.HasPrefix(k, "1.3.6.1.2.1.31.1.1.1.1.2") { // drop ifName of member 2: ifNumber now disagrees
			delete(table, k)
			delete(table, strings.Replace(k, "1.3.6.1.2.1.31.1.1.1.1.", "1.3.6.1.2.1.2.2.1.2.", 1))
		}
	}
	r.stack.SetTable(table)
	waitFor(t, "partial observation", func() bool {
		return count(t, r.store, `SELECT count(*) FROM device_observations WHERE workspace_id='ws-a' AND management_address=? AND quality='partial'`, stackAddr) > 0
	})
	if after := count(t, r.store, `SELECT count(*) FROM ports WHERE workspace_id='ws-a' AND state='present'`); after != before {
		t.Fatalf("partial walk changed present ports %d -> %d", before, after)
	}
}

func TestRestartKeepsEpochAndRebootIsDetected(t *testing.T) {
	// Identity outcomes are asserted, so walks must not be truncated by
	// load: a run gets period/2 and a walk without ENTITY/LLDP is (by the
	// identity rules) weak evidence that opens a review.
	const requestTimeout = time.Second
	r := setup(t, requestTimeout)
	plan := r.plan(2 * time.Second)
	if err := r.engine.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "devices", func() bool {
		return count(t, r.store, `SELECT count(*) FROM devices WHERE workspace_id='ws-a' AND identity_state='verified'`) == 2
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.sched.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	// A new process: fresh engine and tracker over the same database.
	e2, _, _ := newEngine(t, r.store, requestTimeout)
	if err := e2.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "polls after restart", func() bool { return e2.Status().EpochVerdict[snmp.EpochSame] >= 2 })
	if v := e2.Status().EpochVerdict; v[snmp.EpochFirst] != 0 || v[snmp.EpochRebooted] != 0 {
		t.Fatalf("restart verdicts %+v", v)
	}
	if n := count(t, r.store, `SELECT count(*) FROM inventory_events WHERE workspace_id='ws-a' AND kind='boot_epoch_changed'`); n != 0 {
		t.Fatalf("restart produced boot epoch events: %d", n)
	}
	// The access switch reboots: small uptime.
	table := loadFixture(t, "synthetic-cisco-access.snmprec")
	table["1.3.6.1.2.1.1.3.0"] = snmptest.Value{Type: gosnmp.TimeTicks, Value: uint32(500)}
	r.access.SetTable(table)
	waitFor(t, "reboot verdict", func() bool { return e2.Status().EpochVerdict[snmp.EpochRebooted] >= 1 })
	waitFor(t, "boot epoch events", func() bool {
		return count(t, r.store, `SELECT count(*) FROM inventory_events WHERE workspace_id='ws-a' AND kind='boot_epoch_changed'`) > 0
	})
	// A reboot is never a replacement: still two devices, no review.
	if n := count(t, r.store, `SELECT count(*) FROM devices WHERE workspace_id='ws-a'`); n != 2 {
		t.Fatalf("devices after reboot %d", n)
	}
	if n := count(t, r.store, `SELECT count(*) FROM identity_reviews WHERE workspace_id='ws-a' AND state='pending' AND subject='device'`); n != 0 {
		dumpReviews(t, r.store)
		t.Fatalf("reboot opened %d device reviews (status %+v)", n, e2.Status())
	}
}

func TestWorkspaceLifecycleAndTargetRemoval(t *testing.T) {
	r := setup(t, outcomeTimeout)
	testutil.Workspace(t, r.store, "ws-b")
	plan := r.plan(outcomePeriod)
	// ws-b has its own switch (same fixture, so the same MACs) at another
	// address: one target is never polled for two Workspaces.
	other, err := snmptest.Listen("127.0.0.4:0", community, loadFixture(t, "synthetic-cisco-access.snmprec"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	planB := Workspace{ID: "ws-b", Targets: []Target{target(other, "access", outcomePeriod)}}
	plan.Workspaces = append(plan.Workspaces, planB)
	if err := r.engine.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both Workspaces collected", func() bool {
		return count(t, r.store, `SELECT count(*) FROM devices WHERE workspace_id='ws-b'`) == 1 &&
			len(r.fdb.Lookup("ws-b", "00:00:5e:00:53:1f", time.Now())) == 1 &&
			len(r.fdb.Lookup("ws-a", "00:00:5e:00:53:1f", time.Now())) == 1 &&
			r.fdb.Lookup("ws-b", "00:00:5e:00:53:1f", time.Now())[0].DeviceID != ""
	})
	// FDB is isolated per Workspace.
	if got := r.fdb.Lookup("ws-a", "00:00:5e:00:53:1f", time.Now()); len(got) != 1 || got[0].DeviceID == r.fdb.Lookup("ws-b", "00:00:5e:00:53:1f", time.Now())[0].DeviceID {
		t.Fatalf("FDB isolation: %+v", got)
	}
	// ws-b becomes inactive: its tasks and caches go on the next Apply.
	if err := r.store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE workspaces SET status='inactive' WHERE id='ws-b'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.engine.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if st := r.engine.Status(); len(st.Workspaces) != 1 || st.Scheduler.Workspaces["ws-b"].Tasks != 0 {
		t.Fatalf("inactive Workspace kept: %+v", st.Workspaces)
	}
	if got := r.fdb.Lookup("ws-b", "00:00:5e:00:53:1f", time.Now()); len(got) != 0 {
		t.Fatal("inactive Workspace kept FDB entries")
	}
	// Removing a target removes its tasks and cached state.
	plan.Workspaces = plan.Workspaces[:1]
	plan.Workspaces[0].Targets = plan.Workspaces[0].Targets[:1]
	if err := r.engine.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if st := r.engine.Status(); st.Targets != 1 || st.Scheduler.Workspaces["ws-a"].Tasks != 2 {
		t.Fatalf("target removal: %+v", st.Scheduler.Workspaces)
	}
	if got := r.fdb.Lookup("ws-a", "00:00:5e:00:53:1f", time.Now()); len(got) != 0 {
		t.Fatal("removed target kept FDB entries")
	}
}

func TestParseFile(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "community")
	if err := os.WriteFile(secretFile, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(dir, "loose")
	if err := os.WriteFile(loose, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := OSEnv()
	env.Getenv = func(k string) string {
		if k == "B1_COMMUNITY" {
			return "env-secret"
		}
		return ""
	}
	good := `{"workspaces":[{"workspace_id":"ws-a","allowed_cidrs":["192.0.2.0/24"],
	  "credentials":{"core":{"version":"2c","community_env":"B1_COMMUNITY"},"edge":{"version":"2c","community_file":"` + secretFile + `"}},
	  "targets":[{"address":"192.0.2.10","kind":"switch","role":"core","credential":"core","capabilities":["ifmib","lldp"]},
	             {"address":"192.0.2.11","kind":"switch","role":"access","credential":"edge","capabilities":["ifmib","fdb"],"fdb_period":"10m"}]}]}`
	plan, err := ParseFile(strings.NewReader(good), env)
	if err != nil {
		t.Fatal(err)
	}
	tg := plan.Workspaces[0].Targets
	if tg[0].Credential.Community != "env-secret" || tg[1].Credential.Community != "file-secret" || tg[0].Port != 161 ||
		tg[0].InventoryPeriod != DefaultInventoryPeriod || tg[1].FDBPeriod != 10*time.Minute {
		t.Fatalf("plan %+v", tg)
	}
	bad := map[string]string{
		"outside allowlist":  strings.Replace(good, `"192.0.2.11"`, `"198.51.100.1"`, 1),
		"duplicate target":   strings.Replace(good, `"192.0.2.11"`, `"192.0.2.10"`, 1),
		"multicast":          strings.Replace(strings.Replace(good, `"192.0.2.0/24"`, `"224.0.0.0/4"`, 1), `"192.0.2.11"`, `"224.0.0.1"`, 1),
		"inline community":   strings.Replace(good, `"community_env":"B1_COMMUNITY"`, `"community":"public"`, 1),
		"missing env":        strings.Replace(good, `B1_COMMUNITY`, `NOT_SET`, 1),
		"loose file":         strings.Replace(good, secretFile, loose, 1),
		"snmpv3":             strings.Replace(good, `"version":"2c","community_env"`, `"version":"3","community_env"`, 1),
		"fast period":        strings.Replace(good, `"fdb_period":"10m"`, `"fdb_period":"15s"`, 1),
		"unknown capability": strings.Replace(good, `"lldp"`, `"bgp"`, 1),
		"unknown field":      strings.Replace(good, `"allowed_cidrs"`, `"scan_range":"10.0.0.0/8","allowed_cidrs"`, 1),
		"no allowlist":       strings.Replace(good, `"allowed_cidrs":["192.0.2.0/24"],`, ``, 1),
		"unknown credential": strings.Replace(good, `"credential":"edge"`, `"credential":"nope"`, 1),
		"bad role":           strings.Replace(good, `"role":"core"`, `"role":"boss"`, 1),
	}
	for name, raw := range bad {
		_, err := ParseFile(strings.NewReader(raw), env)
		if err == nil {
			t.Fatalf("%s accepted", name)
		}
		for _, secret := range []string{"env-secret", "file-secret"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("%s: error leaks the community: %v", name, err)
			}
		}
	}
}

// B1-7 / B1-R03: an unchanged observation is not written again within
// the refresh interval; it is refreshed instead (last success advances,
// the content-change time and the identity watermark do not). A change
// (here the hostname) is submitted in full at the next poll, and the
// refresh interval bounds how long an unchanged device goes without a
// fully persisted observation.
func TestUnchangedObservationsAreNotRewritten(t *testing.T) {
	r := setup(t)
	r.engine.d.UnchangedRefresh = time.Hour
	if err := r.engine.Apply(context.Background(), r.plan(300*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	partials := func() int { return int(r.engine.Status().Qualities[intake.QualityPartial]) }
	obsRows := func() int {
		return count(t, r.store, `SELECT count(*) FROM device_observations WHERE workspace_id='ws-a'`)
	}
	waitFor(t, "first observations", func() bool { return obsRows() == 2 })
	var changed0, confirmed0 string
	if err := r.store.Reader().QueryRow(`SELECT min(content_changed_at), min(identity_confirmed_at) FROM device_live_view WHERE workspace_id='ws-a'`).
		Scan(&changed0, &confirmed0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "refreshed polls", func() bool { return r.engine.Status().Counters["observations_refreshed"] >= 6 })
	if n, p := obsRows(), partials(); n > 2+2*p {
		t.Fatalf("unchanged observations rewritten: %d rows (%d partial submissions)", n, p)
	}
	if n := count(t, r.store, `SELECT count(*) FROM device_live_view WHERE workspace_id='ws-a' AND refresh_count > 0 AND last_success_at > observed_at`); n == 0 {
		t.Fatal("refresh did not advance last_success_at")
	}
	if partials() == 0 {
		var changed, confirmed string
		if err := r.store.Reader().QueryRow(`SELECT min(content_changed_at), min(identity_confirmed_at) FROM device_live_view WHERE workspace_id='ws-a'`).
			Scan(&changed, &confirmed); err != nil {
			t.Fatal(err)
		}
		if changed != changed0 || confirmed != confirmed0 {
			t.Fatalf("refresh moved content/identity times: %s/%s -> %s/%s", changed0, confirmed0, changed, confirmed)
		}
	}
	table := loadFixture(t, "synthetic-cisco-access.snmprec")
	table["1.3.6.1.2.1.1.5.0"] = snmptest.Value{Type: gosnmp.OctetString, Value: []byte("synthetic-access-renamed")}
	r.access.SetTable(table)
	waitFor(t, "changed observation submitted", func() bool {
		return count(t, r.store, `SELECT count(*) FROM device_observations WHERE workspace_id='ws-a' AND json_extract(evidence, '$.hostname')='synthetic-access-renamed'`) == 1
	})
	// Refresh interval: with a short interval unchanged observations are
	// persisted in full again, at most once per interval per target.
	before, beforePartial := obsRows(), partials()
	r.engine.mu.Lock()
	r.engine.d.UnchangedRefresh = 600 * time.Millisecond
	r.engine.mu.Unlock()
	time.Sleep(2500 * time.Millisecond)
	got, extra := obsRows()-before, partials()-beforePartial
	if got < 2 || got > 2*6+2*extra {
		t.Fatalf("refresh wrote %d observations in 2.5s for 2 targets (interval 600ms, %d partial)", got, extra)
	}
}

// The suppression key covers content and quality but not the time: a
// partial run followed by a complete one with the same content must be
// submitted (it is what allows completeness to be claimed).
func TestContentFingerprint(t *testing.T) {
	env := intake.Envelope{Workspace: "ws-a", Collector: CollectorID, Quality: intake.QualityPartial,
		Observation: identity.Observation{ObservedAt: time.Unix(100, 0), Source: "snmp", ManagementAddress: "192.0.2.1", BootEpoch: "sb-1", Kind: "switch", Role: "access"}}
	later := env
	later.Observation.ObservedAt = time.Unix(400, 0)
	if contentFingerprint(env) != contentFingerprint(later) {
		t.Fatal("observation time changes the content key")
	}
	complete := later
	complete.Quality = intake.QualityComplete
	if contentFingerprint(env) == contentFingerprint(complete) {
		t.Fatal("quality is not part of the content key")
	}
	rebooted := later
	rebooted.Observation.BootEpoch = "sb-2"
	if contentFingerprint(env) == contentFingerprint(rebooted) {
		t.Fatal("boot epoch is not part of the content key")
	}
}

// dumpReviews logs the identity reviews of ws-a, so that a failure says
// which evidence opened them.
func dumpReviews(t *testing.T, s *storage.Store) {
	t.Helper()
	rows, err := s.Reader().Query(`SELECT subject, reason, candidates FROM identity_reviews WHERE workspace_id='ws-a'`)
	if err != nil {
		t.Log(err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var subject, reason, candidates string
		if err := rows.Scan(&subject, &reason, &candidates); err != nil {
			t.Log(err)
			return
		}
		t.Logf("review %s: %s %s", subject, reason, candidates)
	}
}
