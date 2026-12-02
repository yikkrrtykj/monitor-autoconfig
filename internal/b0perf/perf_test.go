// Package b0perf holds the opt-in B0 performance and resource run
// (PERFORMANCE-CONTRACT "B0 隔离性能"). It uses synthetic devices in a
// temporary database, a loopback fake Prometheus and no external system.
// Isolated numbers; they are not D1 site evidence.
package b0perf

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

var ctx = context.Background()

type dist struct {
	N             int     `json:"n"`
	P50, P95, P99 float64 // milliseconds
	Max           float64
}

func summarise(d []time.Duration) dist {
	if len(d) == 0 {
		return dist{}
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	q := func(p float64) float64 { return float64(d[int(p*float64(len(d)-1))].Microseconds()) / 1000 }
	return dist{N: len(d), P50: q(0.5), P95: q(0.95), P99: q(0.99), Max: q(1)}
}

func vmHWM() int64 {
	raw, _ := os.ReadFile("/proc/self/status")
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "VmHWM:") {
			f := strings.Fields(line)
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			return kb * 1024
		}
	}
	return 0
}

func obs(dev, round int, serial string, members []string, boot string) identity.Observation {
	o := identity.Observation{ObservedAt: testutil.Clock(round*10 + 1).Add(time.Duration(dev) * time.Millisecond), Source: "snmp",
		ManagementAddress: fmt.Sprintf("10.%d.%d.%d", 64+dev/65536, (dev/256)%256, dev%256), Hostname: fmt.Sprintf("sw-%05d", dev),
		Vendor: "cisco", SysObjectID: "1.3.6.1.4.1.9.1.990300", Serial: serial, BootEpoch: boot, Kind: "switch", Role: "access",
		CompleteInterfaces: true, CompleteComponents: len(members) > 0}
	for i, m := range members {
		role := "member"
		if m == serial {
			role = "active"
		}
		o.Components = append(o.Components, identity.Component{Class: "stack_member", Slot: strconv.Itoa(i + 1), Serial: m, Role: role})
	}
	for p := 1; p <= 24; p++ {
		member := (p-1)/12 + 1
		itf := identity.Interface{IfIndex: member*1000 + p, Name: fmt.Sprintf("Gi%d/0/%d", member, p), Type: 6}
		if len(members) >= member {
			itf.Component = "stack_member:" + strconv.Itoa(member)
		}
		o.Interfaces = append(o.Interfaces, itf)
	}
	return o
}

type report struct {
	Devices         int               `json:"devices"`
	InitialIngest   dist              `json:"initial_ingest_ms"`
	SteadyIngest    dist              `json:"steady_ingest_ms"`
	StackSwitchover dist              `json:"stack_switchover_ms"`
	MemberReplace   dist              `json:"member_replacement_ms"`
	ConflictIngest  dist              `json:"conflict_ingest_ms"`
	ReviewDecision  dist              `json:"review_decision_ms"`
	SnapshotRefresh dist              `json:"snapshot_refresh_ms"`
	SnapshotGet     dist              `json:"snapshot_get_ms"`
	IngestPerSecond float64           `json:"steady_ingest_per_second"`
	ConcurrentReads int64             `json:"concurrent_reads_during_ingest"`
	WAL             storage.WALStatus `json:"wal"`
	DBBytes         int64             `json:"db_bytes"`
	Query           map[string]any    `json:"query"`
	PeakRSSBytes    int64             `json:"peak_rss_bytes"`
	HeapAllocBytes  uint64            `json:"heap_alloc_bytes"`
	Goroutines      int               `json:"goroutines_after"`
	WriteFailures   int64             `json:"write_failures"`
}

func TestB0Performance(t *testing.T) {
	out := os.Getenv("MONITOR_V2_B0_PERF_OUT")
	if out == "" {
		t.Skip("set MONITOR_V2_B0_PERF_OUT to run the B0 performance run")
	}
	sizes := []int{50, 200, 1000}
	if v := os.Getenv("MONITOR_V2_B0_PERF_SIZES"); v != "" {
		sizes = nil
		for _, f := range strings.Split(v, ",") {
			n, _ := strconv.Atoi(f)
			sizes = append(sizes, n)
		}
	}
	var reports []report
	for _, n := range sizes {
		reports = append(reports, run(t, n))
	}
	raw, _ := json.MarshalIndent(map[string]any{"go": runtime.Version(), "cpus": runtime.NumCPU(), "classification": "isolated synthetic; not site evidence",
		"reports": reports}, "", "  ")
	if err := os.WriteFile(out, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, n int) report {
	dir := t.TempDir()
	s, err := storage.Open(ctx, filepath.Join(dir, "perf.db"), storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, ws := range []string{"ws-a", "ws-b", "ws-c", "ws-d"} {
		testutil.Workspace(t, s, ws)
	}
	maintCtx, stopMaint := context.WithCancel(ctx)
	maintDone := make(chan struct{})
	policy := storage.DefaultWALPolicy()
	policy.Interval = time.Second
	go func() { s.RunWALMaintenance(maintCtx, policy, nil); close(maintDone) }()
	authSvc, _ := auth.NewService(s, auth.Options{IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour, KioskMaxTTL: time.Hour,
		KioskSessionTTL: time.Minute, MaxFailures: 5, Lockout: time.Minute, PasswordIterations: 1000})
	operator, _ := authSvc.CreateUser(ctx, "perf", "perf-operator", "correct horse battery staple")
	for _, ws := range []string{"ws-a", "ws-b", "ws-c", "ws-d"} {
		authSvc.Grant(ctx, "perf", operator, auth.RoleOperator, ws)
	}
	r := report{Devices: n}
	serial := func(dev, k int) string { return fmt.Sprintf("FXS%05dM%d", dev, k) }
	stack := func(dev int) bool { return dev%5 == 0 } // 20% two-member stacks
	members := func(dev int, ks ...int) []string {
		if !stack(dev) {
			return nil
		}
		var m []string
		for _, k := range ks {
			m = append(m, serial(dev, k))
		}
		return m
	}
	ingest := func(ws string, o identity.Observation, round int) (inventory.IngestResult, time.Duration) {
		repo := inventory.New(s).WithClock(func() time.Time { return testutil.Clock(round*10 + 5) })
		started := time.Now()
		res, err := repo.Ingest(ctx, ws, o)
		if err != nil {
			t.Fatal(err)
		}
		return res, time.Since(started)
	}
	var initial, steady, switchover, replace, conflicts, decisions []time.Duration
	// Concurrent readers through the whole ingest phase (dashboards).
	stopReads := make(chan struct{})
	var reads atomic.Int64
	var readers sync.WaitGroup
	repo := inventory.New(s)
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stopReads:
					return
				default:
				}
				if _, _, err := repo.DevicesPage(ctx, "ws-a", inventory.Page{Limit: 100}); err == nil {
					reads.Add(1)
				}
			}
		}()
	}
	for dev := 0; dev < n; dev++ {
		_, d := ingest("ws-a", obs(dev, 0, serial(dev, 1), members(dev, 1, 2), "b1"), 0)
		initial = append(initial, d)
	}
	started := time.Now()
	for round := 1; round <= 3; round++ {
		for dev := 0; dev < n; dev++ {
			_, d := ingest("ws-a", obs(dev, round, serial(dev, 1), members(dev, 1, 2), "b1"), round)
			steady = append(steady, d)
		}
	}
	r.IngestPerSecond = float64(3*n) / time.Since(started).Seconds()
	// Stack switchover (proven by members) and member replacement.
	for dev := 0; dev < n; dev += 5 {
		res, d := ingest("ws-a", obs(dev, 4, serial(dev, 2), members(dev, 1, 2), "b2"), 4)
		if res.Decision.Continuity != "stack" {
			t.Fatalf("switchover not proven: %+v", res.Decision)
		}
		switchover = append(switchover, d)
		res, d = ingest("ws-a", obs(dev, 5, serial(dev, 2), members(dev, 3, 2), "b2"), 5)
		if res.PortsReplaced != 12 {
			t.Fatalf("member replacement replaced %d ports", res.PortsReplaced)
		}
		replace = append(replace, d)
	}
	// Conflicts (5%): same chassis address, different serial on a
	// standalone device; then decisions.
	var reviews []string
	for dev := 1; dev < n; dev += 20 {
		// Weak-only evidence at a verified device's address: a review.
		o := obs(dev, 6, "", nil, "b3")
		o.Vendor, o.Hostname = "", fmt.Sprintf("renamed-%05d", dev)
		res, d := ingest("ws-a", o, 6)
		conflicts = append(conflicts, d)
		if res.ReviewID != "" {
			reviews = append(reviews, res.ReviewID)
		}
	}
	for i, id := range reviews {
		detail, err := repo.Review(ctx, "ws-a", id)
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		_, err = repo.ResolveReview(ctx, "ws-a", id, inventory.ResolveRequest{Decision: inventory.DecisionRejected, ExpectedRevision: detail.Revision,
			RequestKey: fmt.Sprintf("perf-%06d", i)}, authSvc.TrustedGuard(operator, auth.ActionReviewResolve))
		if err != nil {
			t.Fatal(err)
		}
		decisions = append(decisions, time.Since(started))
	}
	close(stopReads)
	readers.Wait()
	r.ConcurrentReads = reads.Load()
	// Snapshot publication and reads still work on the grown database.
	hub := snapshot.NewHub(snapshot.NewBuilder(s, 2*time.Minute, nil), s, 30*time.Second, nil)
	var refresh, gets []time.Duration
	for i := 0; i < 5; i++ {
		st := time.Now()
		if _, err := hub.Refresh(ctx, "ws-a"); err != nil {
			t.Fatal(err)
		}
		refresh = append(refresh, time.Since(st))
	}
	for i := 0; i < 2000; i++ {
		st := time.Now()
		if _, err := hub.Get("ws-a"); err != nil {
			t.Fatal(err)
		}
		gets = append(gets, time.Since(st))
	}
	r.Query = queryRun(t, s, authSvc, n)
	stopMaint()
	<-maintDone
	s.MaintainWAL(ctx, policy, nil)
	r.WAL, _ = s.WALStatus(ctx)
	r.DBBytes = r.WAL.DBBytes
	_, r.WriteFailures = s.WriteCounts()
	r.InitialIngest, r.SteadyIngest, r.StackSwitchover, r.MemberReplace = summarise(initial), summarise(steady), summarise(switchover), summarise(replace)
	r.ConflictIngest, r.ReviewDecision, r.SnapshotRefresh, r.SnapshotGet = summarise(conflicts), summarise(decisions), summarise(refresh), summarise(gets)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	r.HeapAllocBytes, r.PeakRSSBytes, r.Goroutines = ms.HeapAlloc, vmHWM(), runtime.NumGoroutine()
	if err := s.IntegrityCheck(ctx); err != nil {
		t.Fatal(err)
	}
	return r
}

// queryRun measures the query base under the B0-R05 budgets against a
// loopback fake Prometheus (20 ms per request): one key, many distinct
// keys, four Workspaces, a slow Prometheus, and a refused large history.
func queryRun(t *testing.T, s *storage.Store, a *auth.Service, n int) map[string]any {
	var delay atomic.Int64
	delay.Store(int64(20 * time.Millisecond))
	var requests, inflight, peak atomic.Int64
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		cur := inflight.Add(1)
		defer inflight.Add(-1)
		for p := peak.Load(); cur > p && !peak.CompareAndSwap(p, cur); p = peak.Load() {
		}
		time.Sleep(time.Duration(delay.Load()))
		r.ParseForm()
		if r.URL.Path == "/api/v1/query" {
			fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[%s,"%d"]}]}}`, r.PostForm.Get("time"), testutil.Clock(59).Unix())
			return
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[%d,"1"]]}]}}`, testutil.Clock(59).Unix())
	}))
	defer fake.Close()
	limits := prom.DefaultLimits()
	limits.Timeout = 500 * time.Millisecond
	client, _ := prom.NewClient(fake.URL, limits)
	svc, err := prom.New(client, s, a, prom.Options{Limits: limits, Labels: prom.LabelContract{Target: "instance", IfIndex: "ifIndex"},
		CacheTTL: 0, Now: func() time.Time { return testutil.Clock(60) }})
	if err != nil {
		t.Fatal(err)
	}
	principal := func(ws, name string) auth.Principal {
		id, _ := a.CreateUser(ctx, "perf", name, "correct horse battery staple")
		a.Grant(ctx, "perf", id, auth.RoleViewer, ws)
		sess, _ := a.Login(ctx, name, "correct horse battery staple", "127.0.0.1")
		p, _ := a.Authenticate(ctx, sess.Token)
		return p
	}
	viewers := map[string]auth.Principal{}
	for _, ws := range []string{"ws-a", "ws-b", "ws-c", "ws-d"} {
		viewers[ws] = principal(ws, "query-"+ws)
	}
	devices := map[string][]string{}
	for i, ws := range []string{"ws-b", "ws-c", "ws-d"} {
		for d := 0; d < 5; d++ {
			o := identity.Observation{ObservedAt: testutil.Clock(0), Source: "snmp", ManagementAddress: fmt.Sprintf("10.250.%d.%d", i, d), Hostname: fmt.Sprintf("q-%d-%d", i, d),
				Vendor: "cisco", Serial: fmt.Sprintf("QSER%02d%02dXX", i, d), BootEpoch: "b1", Kind: "switch", Role: "access"}
			res, err := inventory.New(s).WithClock(func() time.Time { return testutil.Clock(1) }).Ingest(ctx, ws, o)
			if err != nil {
				t.Fatal(err)
			}
			devices[ws] = append(devices[ws], res.Decision.DeviceID)
		}
	}
	rows, _ := s.Reader().Query(`SELECT id FROM devices WHERE workspace_id='ws-a' ORDER BY id LIMIT 10`)
	for rows.Next() {
		var id string
		rows.Scan(&id)
		devices["ws-a"] = append(devices["ws-a"], id)
	}
	rows.Close()
	var rss0 = vmHWM()
	type call struct {
		ws  string
		req prom.Request
	}
	measure := func(calls []call) map[string]any {
		requests.Store(0)
		peak.Store(0)
		var mu sync.Mutex
		var lat []time.Duration
		errs := map[string]int{}
		var wg sync.WaitGroup
		before := svc.Counters()
		for _, c := range calls {
			wg.Add(1)
			go func(c call) {
				defer wg.Done()
				st := time.Now()
				res, err := svc.Query(ctx, viewers[c.ws], c.ws, c.req)
				mu.Lock()
				defer mu.Unlock()
				lat = append(lat, time.Since(st))
				switch {
				case err != nil:
					errs[strings.SplitN(err.Error(), ":", 2)[0]]++
				case res.Status == "error":
					errs["result_error"]++
				}
			}(c)
		}
		wg.Wait()
		after := svc.Counters()
		return map[string]any{"callers": len(calls), "latency_ms": summarise(lat), "prometheus_requests": requests.Load(), "peak_prometheus_inflight": peak.Load(),
			"peak_flights": after["peak_flights"], "peak_waiters": after["peak_waiters"], "capacity_rejected": after["capacity_rejected"] - before["capacity_rejected"],
			"merged": after["merged"] - before["merged"], "errors": errs}
	}
	req := func(device string, endMinute int) prom.Request {
		return prom.Request{Template: "device_scrape_up", DeviceID: device, Start: testutil.Clock(0), End: testutil.Clock(endMinute), Step: time.Minute}
	}
	var same, distinct, cross, slow []call
	for i := 0; i < 300; i++ {
		same = append(same, call{"ws-a", req(devices["ws-a"][0], 50)})
		distinct = append(distinct, call{"ws-a", req(devices["ws-a"][i%len(devices["ws-a"])], 20+i/len(devices["ws-a"]))})
		ws := []string{"ws-a", "ws-b", "ws-c", "ws-d"}[i%4]
		cross = append(cross, call{ws, req(devices[ws][i%len(devices[ws])], 40)})
	}
	out := map[string]any{"same_key": measure(same), "distinct_keys": measure(distinct), "four_workspaces": measure(cross)}
	delay.Store(int64(2 * time.Second))
	for i := 0; i < 40; i++ {
		slow = append(slow, call{"ws-a", req(devices["ws-a"][i%len(devices["ws-a"])], 20+i)})
	}
	out["slow_prometheus"] = measure(slow)
	out["timeout"] = limits.Timeout.String()
	out["budgets"] = map[string]int{"max_flights": limits.MaxFlights, "max_waiters": limits.MaxWaiters, "max_concurrency": limits.MaxConcurrency}
	out["rss_growth_bytes"] = vmHWM() - rss0
	return out
}
