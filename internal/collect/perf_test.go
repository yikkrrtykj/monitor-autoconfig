package collect

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// TestB1Perf is the B1-8 isolated performance run: synthetic loopback
// agents (snmptest) and a real SQLite store per scenario. It is NOT field
// evidence (D1): agents answer from memory on loopback, without device
// CPU limits, packet loss or WAN latency. Enable with MONITOR_V2_B1_PERF=1;
// MONITOR_V2_B1_PERF_SIZES (default 50,200,1000), MONITOR_V2_B1_PERF_SCENARIOS
// (comma-separated names) and MONITOR_V2_B1_PERF_OUT (a JSON-lines file)
// are optional.
func TestB1Perf(t *testing.T) {
	if os.Getenv("MONITOR_V2_B1_PERF") != "1" {
		t.Skip("set MONITOR_V2_B1_PERF=1")
	}
	sizes := []int{50, 200, 1000}
	if v := os.Getenv("MONITOR_V2_B1_PERF_SIZES"); v != "" {
		sizes = nil
		for _, f := range strings.Split(v, ",") {
			n, err := strconv.Atoi(f)
			if err != nil {
				t.Fatal(err)
			}
			sizes = append(sizes, n)
		}
	}
	maxN := 0
	for _, n := range sizes {
		maxN = max(maxN, n)
	}
	base := loadFixture(t, "synthetic-cisco-access.snmprec")
	agents := make([]*snmptest.Agent, maxN)
	tables := make([]map[string]snmptest.Value, maxN)
	for i := range agents {
		tables[i] = personalize(t, base, i, 0)
		addr := fmt.Sprintf("127.1.%d.%d:0", i/250, i%250+1)
		a, err := snmptest.Listen(addr, community, tables[i])
		if err != nil {
			t.Fatal(err)
		}
		agents[i] = a
	}
	t.Cleanup(func() {
		for _, a := range agents {
			_ = a.Close()
		}
	})
	var out *os.File
	if p := os.Getenv("MONITOR_V2_B1_PERF_OUT"); p != "" {
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		out = f
	}
	var all []perfResult
	for _, n := range sizes {
		for _, sc := range perfScenarios(n) {
			if only := os.Getenv("MONITOR_V2_B1_PERF_SCENARIOS"); only != "" && !strings.Contains(","+only+",", ","+sc.name+",") {
				continue
			}
			for i := 0; i < n; i++ {
				agents[i].SetMode(snmptest.Normal)
				agents[i].SetDelay(0)
				agents[i].SetTable(tables[i])
			}
			r := runScenario(t, sc, agents[:n], tables[:n])
			all = append(all, r)
			if out != nil {
				b, _ := json.Marshal(r)
				_, _ = out.Write(append(b, '\n'))
			}
			t.Logf("%s", r.line())
		}
	}
	for _, r := range all {
		if r.Failed != "" {
			t.Errorf("%s/%d: %s", r.Scenario, r.Targets, r.Failed)
		}
	}
}

// personalize gives synthetic agent i its own identity (hostname, chassis
// MAC, serial) and, when extra > 0, extra interfaces.
func personalize(t testing.TB, base map[string]snmptest.Value, i, extra int) map[string]snmptest.Value {
	t.Helper()
	m := make(map[string]snmptest.Value, len(base)+extra*12)
	for k, v := range base {
		m[k] = v
	}
	set := func(k string, v snmptest.Value) {
		if _, ok := m[k]; !ok {
			t.Fatalf("fixture has no %s", k)
		}
		m[k] = v
	}
	set("1.3.6.1.2.1.1.5.0", snmptest.Value{Type: gosnmp.OctetString, Value: []byte(fmt.Sprintf("perf-access-%04d", i))})
	set("1.0.8802.1.1.2.1.3.2.0", snmptest.Value{Type: gosnmp.OctetString, Value: []byte{0x02, 0x00, 0x5e, 0x10, byte(i >> 8), byte(i)}})
	set("1.3.6.1.2.1.47.1.1.1.1.11.1", snmptest.Value{Type: gosnmp.OctetString, Value: []byte(fmt.Sprintf("PERF%06d", i))})
	if extra == 0 {
		return m
	}
	// Clone every ifTable/ifXTable column of ifIndex 10101 into extra
	// interfaces 30001.., with unique names.
	prefixes := []string{"1.3.6.1.2.1.2.2.1.", "1.3.6.1.2.1.31.1.1.1."}
	for k, v := range base {
		for _, p := range prefixes {
			if !strings.HasPrefix(k, p) || !strings.HasSuffix(k, ".10101") {
				continue
			}
			col := strings.TrimSuffix(strings.TrimPrefix(k, p), ".10101")
			for j := 0; j < extra; j++ {
				idx := 30001 + j
				nv := v
				if s, ok := v.Value.([]byte); ok && strings.Contains(string(s), "1/0/1") {
					nv = snmptest.Value{Type: v.Type, Value: []byte(strings.Replace(string(s), "1/0/1", fmt.Sprintf("3/0/%d", j+1), 1))}
				}
				if col == "1" {
					nv = snmptest.Value{Type: v.Type, Value: idx}
				}
				m[p+col+"."+strconv.Itoa(idx)] = nv
			}
		}
	}
	n := base["1.3.6.1.2.1.2.1.0"].Value.(int)
	m["1.3.6.1.2.1.2.1.0"] = snmptest.Value{Type: gosnmp.Integer, Value: n + extra}
	return m
}

type perfScenario struct {
	name       string
	n          int
	workspaces int
	duplicate  bool // every address in two Workspaces
	period     time.Duration
	rounds     float64
	prepare    func(agents []*snmptest.Agent, tables []map[string]snmptest.Value)
	// unhealthy reports which agent indexes are deliberately bad.
	unhealthy func(i int) bool
	cancelAt  float64 // fraction of the run after which the plan is emptied
	restart   bool
	promSlow  bool
	extraIfs  int
}

func perfScenarios(n int) []perfScenario {
	period := 5 * time.Second
	if n >= 1000 {
		period = 15 * time.Second
	}
	every := func(k int) func(i int) bool { return func(i int) bool { return i%k == 0 } }
	tenth, third, fifth := every(10), func(i int) bool { return i%10 < 3 }, every(5)
	sc := []perfScenario{
		{name: "normal", rounds: 3},
		// Learning which never-run targets are slow costs one slot hold
		// per slow first run (2 tasks x 10% of n x hold / Global); at 1000
		// targets and a 15 s period that is ~94 s, so freshness is judged
		// after eight periods.
		{name: "slow_10pct", rounds: 8, unhealthy: tenth, prepare: func(a []*snmptest.Agent, _ []map[string]snmptest.Value) {
			for i := range a {
				if tenth(i) {
					a[i].SetDelay(150 * time.Millisecond)
				}
			}
		}},
		{name: "unreachable_30pct", rounds: 3, unhealthy: third, prepare: func(a []*snmptest.Agent, _ []map[string]snmptest.Value) {
			for i := range a {
				if third(i) {
					a[i].SetMode(snmptest.Silent)
				}
			}
		}},
		{name: "all_timeout", rounds: 3, unhealthy: func(int) bool { return true }, prepare: func(a []*snmptest.Agent, _ []map[string]snmptest.Value) {
			for i := range a {
				a[i].SetMode(snmptest.Silent)
			}
		}},
		{name: "partial_walk_20pct", rounds: 3, unhealthy: fifth, prepare: func(a []*snmptest.Agent, _ []map[string]snmptest.Value) {
			for i := range a {
				if fifth(i) {
					a[i].SetMode(snmptest.Loop)
				}
			}
		}},
		{name: "cancel_mid_run", rounds: 2, cancelAt: 0.5, prepare: func(a []*snmptest.Agent, _ []map[string]snmptest.Value) {
			for i := range a {
				a[i].SetDelay(100 * time.Millisecond)
			}
		}},
		{name: "duplicate_targets_2ws", rounds: 3, workspaces: 2, duplicate: true},
		{name: "multi_workspace_4", rounds: 3, workspaces: 4},
		{name: "prometheus_timeout", rounds: 3, promSlow: true},
		{name: "sustained_intake", rounds: 8},
		{name: "restart", rounds: 2, restart: true},
	}
	if n <= 200 {
		sc = append(sc, perfScenario{name: "large_interfaces_1000", rounds: 3, extraIfs: 1000})
	}
	for i := range sc {
		sc[i].n, sc[i].period = n, period
		if sc[i].extraIfs > 0 {
			// ~1024 interfaces need ~100 requests per walk; the run deadline
			// (period/2) must leave room for a complete read.
			sc[i].period = 30 * time.Second
		}
		if sc[i].workspaces == 0 {
			sc[i].workspaces = 1
		}
	}
	return sc
}

type perfResult struct {
	Scenario        string           `json:"scenario"`
	Targets         int              `json:"targets"`
	Workspaces      int              `json:"workspaces"`
	PeriodSeconds   float64          `json:"period_s"`
	WallSeconds     float64          `json:"wall_s"`
	CPUSeconds      float64          `json:"cpu_s"`
	CPUPercent      float64          `json:"cpu_pct"`
	RSSPeakMB       float64          `json:"rss_peak_mb"`
	HeapInuseMB     float64          `json:"heap_inuse_mb"`
	GoroutinesPeak  int              `json:"goroutines_peak"`
	GoroutinesAfter int              `json:"goroutines_after_stop"`
	GoroutinesBase  int              `json:"goroutines_base"`
	PeakInFlight    int              `json:"peak_in_flight"`
	PeakQueue       int              `json:"peak_queue"`
	Runs            int64            `json:"runs_finished"`
	RunsPerSecond   float64          `json:"runs_per_s"`
	ByStatus        map[string]int64 `json:"by_status"`
	InventoryP95ms  int64            `json:"inventory_p95_ms"`
	InventoryP99ms  int64            `json:"inventory_p99_ms"`
	DelayP99ms      int64            `json:"schedule_delay_p99_ms"`
	Dropped         int64            `json:"dropped"`
	SkippedOverlap  int64            `json:"skipped_overlap"`
	Throttled       int64            `json:"throttled"`
	Submissions     int64            `json:"intake_submissions"`
	Suppressed      int64            `json:"intake_unchanged_suppressed"`
	// B1-R03 write cost: low-write refreshes, refused refreshes, committed
	// write transactions, observation rows added, WAL bytes per accepted
	// poll and the oldest live time of a healthy device at the end.
	Refreshed    int64   `json:"observations_refreshed"`
	RefreshStale int64   `json:"refresh_stale"`
	WriteCommits int64   `json:"write_commits"`
	ObsRowsAdded int64   `json:"observation_rows_added"`
	WALPerPollB  float64 `json:"wal_bytes_per_accepted_poll"`
	LiveAgeMaxS  float64 `json:"live_age_max_s"`
	DupRejected  bool    `json:"duplicate_plan_rejected,omitempty"`
	// WriteBytes is the process's write(2) byte count (/proc/self/io
	// wchar: SQLite WAL and database writes plus SNMP requests on
	// connected sockets), independent of WAL checkpoints.
	WriteBytes        int64            `json:"process_write_bytes"`
	WriteBytesPerPoll float64          `json:"write_bytes_per_accepted_poll"`
	SubmitPerSecond   float64          `json:"intake_per_s"`
	Dispositions      map[string]int64 `json:"intake_dispositions"`
	Verdicts          map[string]int64 `json:"boot_epoch_verdicts"`
	HealthyFresh      string           `json:"healthy_fresh"`
	WALGrowthBytes    int64            `json:"wal_growth_bytes"`
	DBGrowthBytes     int64            `json:"db_growth_bytes"`
	PromTimeoutMs     int64            `json:"prometheus_timeout_ms,omitempty"`
	CancelDrainMs     int64            `json:"cancel_drain_ms,omitempty"`
	Failed            string           `json:"failed,omitempty"`
}

func (r perfResult) line() string {
	return fmt.Sprintf("%-22s n=%-4d ws=%d cpu=%5.1f%% rss=%6.1fMB heap=%6.1fMB gor=%d/%d inflight=%d queue=%d runs=%d (%.1f/s) p95=%dms p99=%dms delay99=%dms drop=%d skip=%d thr=%d intake=%d supp=%d refresh=%d stale=%d commits=%d rows=%d wal/poll=%.0fB wr/poll=%.0fB live_age=%.1fs healthy=%s wal=%dB status=%v %s",
		r.Scenario, r.Targets, r.Workspaces, r.CPUPercent, r.RSSPeakMB, r.HeapInuseMB, r.GoroutinesPeak, r.GoroutinesAfter, r.PeakInFlight, r.PeakQueue,
		r.Runs, r.RunsPerSecond, r.InventoryP95ms, r.InventoryP99ms, r.DelayP99ms, r.Dropped, r.SkippedOverlap, r.Throttled, r.Submissions, r.Suppressed, r.Refreshed, r.RefreshStale, r.WriteCommits, r.ObsRowsAdded, r.WALPerPollB, r.WriteBytesPerPoll, r.LiveAgeMaxS, r.HealthyFresh,
		r.WALGrowthBytes, r.ByStatus, r.Failed)
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func rssKB() int64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "VmRSS:"); ok {
			n, _ := strconv.ParseInt(strings.Fields(v)[0], 10, 64)
			return n
		}
	}
	return 0
}

func wchar() int64 {
	raw, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(l, "wchar: "); ok {
			n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	return 0
}

func fileSize(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.Size()
}

func perfEngine(t *testing.T, store *storage.Store) (*Engine, *sched.Scheduler) {
	t.Helper()
	cfg := sched.DefaultConfig()
	cfg.Global, cfg.PerWorkspace, cfg.PerSource = 16, 16, 16 // collection_concurrency default
	cfg.MinPeriod = time.Second
	s, err := sched.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	inv := inventory.New(store)
	lim := snmp.DefaultLimits()
	lim.RequestTimeout = 500 * time.Millisecond
	e := NewEngine(Deps{Scheduler: s, Intake: intake.New(inv, intake.DefaultPolicy(), nil), Inventory: inv,
		Active: StoreChecker(store.Reader()), Limits: lim, MaxFDBRows: 10000, MaxNeighbors: 1000,
		FDB: snmp.NewFDBCache(snmp.DefaultFDBLimits(), 15*time.Minute), Epochs: snmp.NewEpochTracker(5000)})
	return e, s
}

func runScenario(t *testing.T, sc perfScenario, agents []*snmptest.Agent, tables []map[string]snmptest.Value) (res perfResult) {
	res = perfResult{Scenario: sc.name, Targets: sc.n, Workspaces: sc.workspaces, PeriodSeconds: sc.period.Seconds()}
	if sc.extraIfs > 0 {
		for i, a := range agents {
			a.SetTable(personalize(t, tables[i], i, sc.extraIfs))
		}
	}
	if sc.prepare != nil {
		sc.prepare(agents, tables)
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "monitor.db")
	store, err := storage.Open(context.Background(), dbPath, storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	wsIDs := make([]string, sc.workspaces)
	for w := range wsIDs {
		wsIDs[w] = fmt.Sprintf("ws-%d", w)
		testutil.Workspace(t, store, wsIDs[w])
	}
	plan := Plan{}
	caps, _ := snmp.ParseCapabilities([]string{"ifmib", "lag", "entity", "stackwise", "lldp", "cdp", "fdb"})
	ws := make([]Workspace, sc.workspaces)
	for w := range ws {
		ws[w].ID = wsIDs[w]
	}
	for i, a := range agents {
		ap := netip.MustParseAddrPort(a.Addr().String())
		tg := Target{Address: ap.Addr(), Port: ap.Port(), Kind: "switch", Role: "access", Credential: snmp.Credentials{Version: "2c", Community: community},
			CredentialName: "c", Capabilities: caps, InventoryPeriod: sc.period, FDBPeriod: sc.period}
		if sc.duplicate {
			for w := range ws {
				ws[w].Targets = append(ws[w].Targets, tg)
			}
		} else {
			ws[i%sc.workspaces].Targets = append(ws[i%sc.workspaces].Targets, tg)
		}
	}
	plan.Workspaces = ws

	runtime.GC()
	baseG := runtime.NumGoroutine()
	res.GoroutinesBase = baseG
	walBefore, dbBefore := fileSize(dbPath+"-wal"), fileSize(dbPath)
	commits0, _ := store.WriteCounts()
	wchar0 := wchar()
	cpu0, wall0 := cpuTime(), time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	e, s := perfEngine(t, store)
	s.Start()
	if sc.duplicate {
		// One physical target in two Workspaces is rejected as a whole
		// (no multiplied polling); each target then goes to one Workspace.
		res.DupRejected = e.Apply(ctx, plan) != nil
		if !res.DupRejected {
			res.Failed = "plan with duplicated targets applied"
		}
		dedup := make([]Workspace, len(plan.Workspaces))
		for w := range dedup {
			dedup[w].ID = plan.Workspaces[w].ID
		}
		for i, tg := range plan.Workspaces[0].Targets {
			dedup[i%len(dedup)].Targets = append(dedup[i%len(dedup)].Targets, tg)
		}
		plan.Workspaces = dedup
	}
	if err := e.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	var peakRSS int64
	var peakG int
	sample := func() {
		peakRSS = max(peakRSS, rssKB())
		peakG = max(peakG, runtime.NumGoroutine())
	}
	if sc.promSlow {
		// A Prometheus that never answers in time, queried while collection
		// runs: the adapter's own timeout must bound it.
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		}))
		defer slow.Close()
		lim := prom.DefaultLimits()
		lim.Timeout = 500 * time.Millisecond
		pc, err := prom.NewClient(slow.URL, lim)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			worst := time.Duration(0)
			for i := 0; i < 5; i++ {
				st := time.Now()
				_, err := pc.QueryInstant(ctx, "up", time.Now())
				if err == nil {
					res.Failed = "slow Prometheus query succeeded"
				}
				worst = max(worst, time.Since(st))
			}
			res.PromTimeoutMs = worst.Milliseconds()
		}()
	}
	total := time.Duration(sc.rounds * float64(sc.period))
	deadline := wall0.Add(total)
	cancelled := false
	var drainStart time.Time
	for time.Now().Before(deadline) {
		sample()
		if sc.cancelAt > 0 && !cancelled && time.Since(wall0) > time.Duration(sc.cancelAt*float64(total)) {
			cancelled = true
			drainStart = time.Now()
			if err := e.Apply(ctx, Plan{}); err != nil {
				t.Fatal(err)
			}
		}
		if cancelled && res.CancelDrainMs == 0 && s.Snapshot().InFlight == 0 {
			res.CancelDrainMs = max(time.Since(drainStart).Milliseconds(), 1)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if sc.restart {
		// Stop the first runtime and start a new one on the same database.
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = s.Stop(stopCtx)
		stopCancel()
		e, s = perfEngine(t, store)
		s.Start()
		if err := e.Apply(ctx, plan); err != nil {
			t.Fatal(err)
		}
		end := time.Now().Add(sc.period + sc.period/2)
		for time.Now().Before(end) {
			sample()
			time.Sleep(100 * time.Millisecond)
		}
	}
	st := e.Status()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	res.HeapInuseMB = float64(mem.HeapInuse) / (1 << 20)
	res.ByStatus = map[string]int64{}
	for _, c := range st.Scheduler.Classes {
		res.Runs += c.Finished
		for k, v := range c.ByStatus {
			res.ByStatus[c.Class+"."+k] += v
		}
		res.Dropped += c.Dropped
		res.SkippedOverlap += c.SkippedOverlap
		res.Throttled += c.Throttled
		if c.Class == "inventory" {
			res.InventoryP95ms = c.Duration.Quantile(0.95).Milliseconds()
			res.InventoryP99ms = c.Duration.Quantile(0.99).Milliseconds()
		}
		res.DelayP99ms = max(res.DelayP99ms, c.Delay.Quantile(0.99).Milliseconds())
	}
	res.PeakInFlight, res.PeakQueue = st.Scheduler.PeakInFlight, st.Scheduler.PeakQueue
	res.Dispositions, res.Verdicts = st.Dispositions, st.EpochVerdict
	for _, v := range st.Dispositions {
		res.Submissions += v
	}
	res.Suppressed = st.Counters["intake_unchanged_suppressed"]
	res.Refreshed = st.Counters["observations_refreshed"]
	for _, v := range st.RefreshStale {
		res.RefreshStale += v
	}
	var oldest string
	if err := store.Reader().QueryRow(`SELECT ifnull(min(ifnull(last_success_at, observed_at)), '') FROM device_live_view`).Scan(&oldest); err == nil && oldest != "" {
		if at, err := time.Parse(time.RFC3339Nano, oldest); err == nil {
			res.LiveAgeMaxS = time.Since(at).Seconds()
		}
	}
	_ = store.Reader().QueryRow(`SELECT count(*) FROM device_observations`).Scan(&res.ObsRowsAdded)
	// Healthy targets must stay fresh whatever the unhealthy ones do.
	if sc.cancelAt == 0 {
		healthy, fresh := 0, 0
		for _, w := range wsIDs {
			for _, ts := range e.Targets(w) {
				ip := ts.Target
				idx := agentIndex(agents, ip)
				if sc.unhealthy != nil && sc.unhealthy(idx) {
					continue
				}
				healthy++
				if !ts.LastSuccess.IsZero() && time.Since(ts.LastSuccess) <= 2*sc.period+sc.period/2 {
					fresh++
				}
			}
		}
		res.HealthyFresh = fmt.Sprintf("%d/%d", fresh, healthy)
		if fresh != healthy {
			res.Failed = fmt.Sprintf("healthy tasks not fresh: %d/%d", fresh, healthy)
		}
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := s.Stop(stopCtx); err != nil {
		res.Failed = "stop: " + err.Error()
	}
	stopCancel()
	wall := time.Since(wall0)
	res.WallSeconds = wall.Seconds()
	res.CPUSeconds = (cpuTime() - cpu0).Seconds()
	res.CPUPercent = 100 * res.CPUSeconds / wall.Seconds()
	res.RunsPerSecond = float64(res.Runs) / wall.Seconds()
	res.SubmitPerSecond = float64(res.Submissions) / wall.Seconds()
	res.RSSPeakMB = float64(peakRSS) / 1024
	res.GoroutinesPeak = peakG
	res.WALGrowthBytes = fileSize(dbPath+"-wal") - walBefore
	res.DBGrowthBytes = fileSize(dbPath) - dbBefore
	commits1, _ := store.WriteCounts()
	res.WriteCommits = commits1 - commits0
	res.WriteBytes = wchar() - wchar0
	if accepted := res.Submissions + res.Refreshed; accepted > 0 {
		res.WALPerPollB = float64(res.WALGrowthBytes) / float64(accepted)
		res.WriteBytesPerPoll = float64(res.WriteBytes) / float64(accepted)
	}
	// Goroutines must return to the baseline (agents keep theirs).
	for i := 0; i < 50 && runtime.NumGoroutine() > baseG+2; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	res.GoroutinesAfter = runtime.NumGoroutine()
	if res.GoroutinesAfter > baseG+2 && res.Failed == "" {
		res.Failed = fmt.Sprintf("goroutines leaked: %d > %d", res.GoroutinesAfter, baseG)
	}
	switch sc.name {
	case "restart":
		if res.Verdicts["rebooted"] > 0 || res.Verdicts["first"] > 0 {
			res.Failed = fmt.Sprintf("restart produced verdicts %v", res.Verdicts)
		}
	case "cancel_mid_run":
		if res.CancelDrainMs == 0 {
			res.Failed = "in-flight runs did not drain after the plan was emptied"
		}
	case "all_timeout":
		if res.Submissions != 0 {
			res.Failed = "timeouts reached intake"
		}
	}
	if res.Dropped > 0 && res.Failed == "" && sc.name != "all_timeout" {
		res.Failed = fmt.Sprintf("%d occurrences dropped (queue full)", res.Dropped)
	}
	return res
}

// agentIndex returns the index of the agent serving target, or -1.
func agentIndex(agents []*snmptest.Agent, target string) int {
	for j, a := range agents {
		if a.Addr().IP.String() == target {
			return j
		}
	}
	return -1
}
