package sched

import (
	"container/heap"
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testConfig() Config {
	c := DefaultConfig()
	c.MinPeriod = time.Millisecond
	c.MaxBackoff = 200 * time.Millisecond
	return c
}

func newSched(t *testing.T, c Config) *Scheduler {
	t.Helper()
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	return s
}

func task(ws, target, class string, period, timeout time.Duration, run RunFunc) Task {
	return Task{Key: Key{Workspace: ws, Source: "snmp", Target: target, Class: class}, Period: period, Timeout: timeout, Run: run, Version: "v1"}
}

func classStats(s *Scheduler, class string) ClassStats {
	for _, c := range s.Snapshot().Classes {
		if c.Class == class {
			return c
		}
	}
	return ClassStats{}
}

// gauge tracks concurrent runs.
type gauge struct {
	mu        sync.Mutex
	cur, peak map[string]int
}

func newGauge() *gauge { return &gauge{cur: map[string]int{}, peak: map[string]int{}} }

func (g *gauge) enter(keys ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, k := range keys {
		g.cur[k]++
		g.peak[k] = max(g.peak[k], g.cur[k])
	}
}

func (g *gauge) leave(keys ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, k := range keys {
		g.cur[k]--
	}
}

func (g *gauge) max(k string) int { g.mu.Lock(); defer g.mu.Unlock(); return g.peak[k] }

func TestNoOverlapAndSkipCounted(t *testing.T) {
	s := newSched(t, testConfig())
	g := newGauge()
	var runs atomic.Int64
	slow := func(ctx context.Context, _ RunInfo) Outcome {
		g.enter("t")
		defer g.leave("t")
		runs.Add(1)
		select {
		case <-time.After(60 * time.Millisecond):
		case <-ctx.Done():
		}
		return Outcome{Status: StatusOK}
	}
	if err := s.Replace("ws", []Task{task("ws", "a", "identity", 10*time.Millisecond, time.Second, slow)}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if g.max("t") != 1 {
		t.Fatalf("overlapping runs: %d", g.max("t"))
	}
	st := classStats(s, "identity")
	if st.SkippedOverlap < 10 || runs.Load() < 3 || runs.Load() > 8 {
		t.Fatalf("period shorter than execution: runs=%d skipped=%d", runs.Load(), st.SkippedOverlap)
	}
}

func TestBudgets(t *testing.T) {
	c := testConfig()
	c.Global, c.PerSource, c.PerTarget = 4, 3, 1
	s := newSched(t, c)
	g := newGauge()
	var tasks []Task
	for i := 0; i < 20; i++ {
		for _, class := range []string{"identity", "inventory"} {
			target := fmt.Sprintf("t%d", i)
			src := "snmp"
			if i%2 == 0 {
				src = "prometheus"
			}
			tk := task("ws", target, class, 20*time.Millisecond, time.Second, func(ctx context.Context, _ RunInfo) Outcome {
				g.enter("global", "src:"+src, "target:"+target)
				defer g.leave("global", "src:"+src, "target:"+target)
				time.Sleep(5 * time.Millisecond)
				return Outcome{Status: StatusOK}
			})
			tk.Source = src
			tasks = append(tasks, tk)
		}
	}
	if err := s.Replace("ws", tasks); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if g.max("global") > 4 || g.max("src:snmp") > 3 || g.max("src:prometheus") > 3 {
		t.Fatalf("budget exceeded: global=%d snmp=%d prom=%d", g.max("global"), g.max("src:snmp"), g.max("src:prometheus"))
	}
	for i := 0; i < 20; i++ {
		if m := g.max(fmt.Sprintf("target:t%d", i)); m != 1 {
			t.Fatalf("target t%d ran %d classes at once", i, m)
		}
	}
	snap := s.Snapshot()
	if snap.PeakInFlight > 4 || snap.Workspaces["ws"].Tasks != 40 {
		t.Fatalf("snapshot: %+v", snap)
	}
}

// TestSlowTargetsDoNotStarveHealthy: 10 targets hang until their timeout
// and fail, 10 answer at once. Failing tasks hold at most FailingShare of
// the global budget, and healthy tasks keep their period.
func TestSlowTargetsDoNotStarveHealthy(t *testing.T) {
	c := testConfig()
	c.Global, c.FailingShare, c.MaxBackoff = 4, 0.5, 50*time.Millisecond
	s := newSched(t, c)
	g := newGauge()
	healthy := make([]atomic.Int64, 10)
	var tasks []Task
	for i := 0; i < 10; i++ {
		tasks = append(tasks, task("ws", fmt.Sprintf("slow%d", i), "identity", 20*time.Millisecond, 100*time.Millisecond,
			func(ctx context.Context, _ RunInfo) Outcome {
				g.enter("slow")
				defer g.leave("slow")
				<-ctx.Done()
				return Outcome{Status: StatusTimeout, ErrorCategory: "timeout"}
			}))
		i := i
		tasks = append(tasks, task("ws", fmt.Sprintf("ok%d", i), "inventory", 20*time.Millisecond, 100*time.Millisecond,
			func(ctx context.Context, _ RunInfo) Outcome {
				healthy[i].Add(1)
				return Outcome{Status: StatusOK}
			}))
	}
	if err := s.Replace("ws", tasks); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	for i := range healthy {
		// 1 s at a 20 ms period is 50 occurrences; demand most of them.
		if n := healthy[i].Load(); n < 30 {
			t.Fatalf("healthy task %d starved: %d runs", i, n)
		}
	}
	// The first wave of slow runs is not yet known to fail (4 slots); later
	// waves are limited to the failing share (2).
	if snap := s.Snapshot(); snap.FailingIn > 2 {
		t.Fatalf("failing in flight %d", snap.FailingIn)
	}
	inv := classStats(s, "inventory")
	if p95 := inv.Delay.Quantile(0.95); p95 > 100*time.Millisecond {
		t.Fatalf("healthy schedule delay P95 %s", p95)
	}
}

// Slow targets that still answer (each run uses most of its deadline) are
// degraded: they share the failing budget and cannot hold every slot.
func TestSlowButAnsweringTargetsDoNotStarveHealthy(t *testing.T) {
	c := testConfig()
	c.Global, c.FailingShare = 4, 0.5
	s := newSched(t, c)
	healthy := make([]atomic.Int64, 10)
	var tasks []Task
	for i := 0; i < 10; i++ {
		tasks = append(tasks, task("ws", fmt.Sprintf("slow%d", i), "identity", 20*time.Millisecond, 100*time.Millisecond,
			func(ctx context.Context, _ RunInfo) Outcome {
				select {
				case <-ctx.Done():
				case <-time.After(80 * time.Millisecond):
				}
				return Outcome{Status: StatusOK}
			}))
		i := i
		tasks = append(tasks, task("ws", fmt.Sprintf("ok%d", i), "inventory", 20*time.Millisecond, 100*time.Millisecond,
			func(ctx context.Context, _ RunInfo) Outcome {
				healthy[i].Add(1)
				return Outcome{Status: StatusOK}
			}))
	}
	if err := s.Replace("ws", tasks); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	for i := range healthy {
		if n := healthy[i].Load(); n < 30 {
			t.Fatalf("healthy task %d starved by slow successful targets: %d runs", i, n)
		}
	}
	if snap := s.Snapshot(); snap.FailingIn > 2 {
		t.Fatalf("degraded in flight %d", snap.FailingIn)
	}
}

// First runs: nothing is known about the targets yet, and the slow ones
// (listed first, so they are due first) would hold every slot until their
// deadline. A normal run reaching half its deadline moves to the degraded
// pool or is shed, so healthy first runs proceed; in-flight never exceeds
// Global plus the degraded pool.
func TestUnprovenSlowFirstRunsDoNotStarveHealthy(t *testing.T) {
	c := testConfig()
	c.Global, c.PerWorkspace, c.PerSource, c.FailingShare = 4, 4, 4, 0.5
	s := newSched(t, c)
	g := newGauge()
	healthy := make([]atomic.Int64, 12)
	var tasks []Task
	for i := 0; i < 12; i++ {
		tasks = append(tasks, task("ws", fmt.Sprintf("slow%02d", i), "identity", time.Second, 400*time.Millisecond,
			func(ctx context.Context, _ RunInfo) Outcome {
				g.enter("all")
				defer g.leave("all")
				<-ctx.Done()
				return Outcome{Status: StatusTimeout, ErrorCategory: "timeout"}
			}))
	}
	for i := 0; i < 12; i++ {
		i := i
		tasks = append(tasks, task("ws", fmt.Sprintf("ok%02d", i), "identity", time.Second, 400*time.Millisecond,
			func(ctx context.Context, _ RunInfo) Outcome {
				g.enter("all")
				defer g.leave("all")
				healthy[i].Add(1)
				return Outcome{Status: StatusOK}
			}))
	}
	if err := s.Replace("ws", tasks); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	for i := range healthy {
		if healthy[i].Load() == 0 {
			t.Fatalf("healthy first run %d never started while slow first runs held the slots", i)
		}
	}
	if m := g.max("all"); m > 6 {
		t.Fatalf("in flight %d > hard limit 6", m)
	}
	if snap := s.Snapshot(); snap.PeakInFlight > snap.HardLimit || snap.HardLimit != 6 || snap.DegradedLimit != 2 {
		t.Fatalf("snapshot %+v", snap)
	}
	st := classStats(s, "identity")
	if st.Overdue == 0 || st.Shed == 0 || st.ByError["shed"] != st.Shed {
		t.Fatalf("overdue %d shed %d errors %v", st.Overdue, st.Shed, st.ByError)
	}
}

func TestBackoffIsBoundedAndResets(t *testing.T) {
	c := testConfig()
	c.MaxBackoff = 80 * time.Millisecond
	s := newSched(t, c)
	var runs atomic.Int64
	var fail atomic.Bool
	fail.Store(true)
	if err := s.Replace("ws", []Task{task("ws", "a", "identity", 5*time.Millisecond, time.Second, func(ctx context.Context, _ RunInfo) Outcome {
		runs.Add(1)
		if fail.Load() {
			return Outcome{Status: StatusError, ErrorCategory: "refused"}
		}
		return Outcome{Status: StatusOK}
	})}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	failing := runs.Load()
	// Without backoff: ~200 runs; with 5,10,20,40,80,80,... ms: about 16.
	if failing > 25 || failing < 8 {
		t.Fatalf("failing runs %d", failing)
	}
	st := s.Targets("ws")[0]
	if st.Failures < 8 || st.ErrorCategory != "refused" || st.Status != StatusError {
		t.Fatalf("target status %+v", st)
	}
	// The backoff never exceeds MaxBackoff, however many failures.
	if wait := time.Until(st.NextDue); wait > c.MaxBackoff+20*time.Millisecond {
		t.Fatalf("next run in %s after %d failures (cap %s)", wait, st.Failures, c.MaxBackoff)
	}
	fail.Store(false)
	time.Sleep(300 * time.Millisecond)
	if st := s.Targets("ws")[0]; st.Failures != 0 || st.LastSuccess.IsZero() {
		t.Fatalf("success did not reset backoff: %+v", st)
	}
	if after := runs.Load() - failing; after < 20 {
		t.Fatalf("runs after recovery %d", after)
	}
}

func TestQueueIsBounded(t *testing.T) {
	c := testConfig()
	c.Global, c.QueueLimit = 1, 3
	s := newSched(t, c)
	var tasks []Task
	for i := 0; i < 30; i++ {
		tasks = append(tasks, task("ws", fmt.Sprintf("t%d", i), "identity", 10*time.Millisecond, time.Second,
			func(ctx context.Context, _ RunInfo) Outcome {
				time.Sleep(5 * time.Millisecond)
				return Outcome{Status: StatusOK}
			}))
	}
	if err := s.Replace("ws", tasks); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	snap := s.Snapshot()
	st := classStats(s, "identity")
	if snap.PeakQueue > 3 || st.Dropped == 0 || snap.PeakInFlight != 1 {
		t.Fatalf("backlog: peak queue %d dropped %d in-flight %d", snap.PeakQueue, st.Dropped, snap.PeakInFlight)
	}
}

func TestReplaceCancelsRemovedAndChangedTasks(t *testing.T) {
	s := newSched(t, testConfig())
	started := make(chan string, 16)
	block := func(name string) RunFunc {
		return func(ctx context.Context, _ RunInfo) Outcome {
			started <- name
			<-ctx.Done()
			return Outcome{Status: StatusError, ErrorCategory: "transport"}
		}
	}
	a := task("ws", "a", "identity", 5*time.Millisecond, time.Hour, block("a"))
	b := task("ws", "b", "identity", 5*time.Millisecond, time.Hour, block("b"))
	other := task("ws2", "c", "identity", 5*time.Millisecond, time.Hour, block("ws2"))
	if err := s.Replace("ws", []Task{a, b}); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace("ws2", []Task{other}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		<-started
	}
	b2 := b
	b2.Version = "v2"
	b2.Run = func(ctx context.Context, _ RunInfo) Outcome { started <- "b2"; return Outcome{Status: StatusOK} }
	// a removed, b replaced: both running occurrences are cancelled.
	if err := s.Replace("ws", []Task{b2}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for got := false; !got; {
		select {
		case n := <-started:
			got = n == "b2"
		case <-deadline:
			t.Fatal("replaced task did not run")
		}
	}
	st := classStats(s, "identity")
	if st.ByStatus[StatusCanceled] != 2 || st.Replaced != 1 {
		t.Fatalf("cancel accounting: %+v replaced=%d", st.ByStatus, st.Replaced)
	}
	// ws2 untouched by ws changes.
	if snap := s.Snapshot(); snap.Workspaces["ws2"].Tasks != 1 || snap.Workspaces["ws"].Tasks != 1 || snap.Workspaces["ws2"].InFlight != 1 {
		t.Fatalf("Workspace isolation: %+v", snap.Workspaces)
	}
	if err := s.RemoveWorkspace("ws2"); err != nil {
		t.Fatal(err)
	}
	if snap := s.Snapshot(); snap.Workspaces["ws2"].Tasks != 0 {
		t.Fatalf("Workspace removal: %+v", snap.Workspaces)
	}
}

func TestReplaceRejectsBadTasks(t *testing.T) {
	c := testConfig()
	c.MaxTasks = 2
	s := newSched(t, c)
	ok := func(ctx context.Context, _ RunInfo) Outcome { return Outcome{Status: StatusOK} }
	bad := []Task{
		task("other", "a", "identity", time.Second, time.Second, ok), // wrong Workspace
		task("ws", "", "identity", time.Second, time.Second, ok),
		task("ws", "a", "Bad Class", time.Second, time.Second, ok),
		task("ws", "a", "identity", time.Second, 0, ok),
		task("ws", "a", "identity", time.Second, time.Second, nil),
	}
	for i, tk := range bad {
		if err := s.Replace("ws", []Task{tk}); err == nil {
			t.Fatalf("bad task %d accepted", i)
		}
	}
	dup := task("ws", "a", "identity", time.Second, time.Second, ok)
	if err := s.Replace("ws", []Task{dup, dup}); err == nil {
		t.Fatal("duplicate accepted")
	}
	three := []Task{task("ws", "a", "x", time.Second, time.Second, ok), task("ws", "b", "x", time.Second, time.Second, ok), task("ws", "c", "x", time.Second, time.Second, ok)}
	if err := s.Replace("ws", three); err == nil {
		t.Fatal("task limit not enforced")
	}
	c2 := DefaultConfig()
	s2, _ := New(c2)
	if err := s2.Replace("ws", []Task{task("ws", "a", "x", time.Second, time.Second, ok)}); err == nil {
		t.Fatal("period below the production minimum accepted")
	}
}

func TestPanicIsAnError(t *testing.T) {
	s := newSched(t, testConfig())
	var runs atomic.Int64
	if err := s.Replace("ws", []Task{task("ws", "a", "identity", 5*time.Millisecond, time.Second, func(ctx context.Context, _ RunInfo) Outcome {
		runs.Add(1)
		panic("collector bug")
	})}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if st := classStats(s, "identity"); st.ByError["panic"] == 0 || runs.Load() < 2 {
		t.Fatalf("panic accounting: %+v", st.ByError)
	}
}

func TestStopIsGracefulThenForced(t *testing.T) {
	before := runtime.NumGoroutine()
	s, _ := New(testConfig())
	s.Start()
	var finished atomic.Int64
	var tasks []Task
	for i := 0; i < 5; i++ {
		tasks = append(tasks, task("ws", fmt.Sprintf("q%d", i), "identity", 5*time.Millisecond, time.Hour, func(ctx context.Context, _ RunInfo) Outcome {
			time.Sleep(20 * time.Millisecond)
			finished.Add(1)
			return Outcome{Status: StatusOK}
		}))
		tasks = append(tasks, task("ws", fmt.Sprintf("h%d", i), "inventory", 5*time.Millisecond, time.Hour, func(ctx context.Context, _ RunInfo) Outcome {
			<-ctx.Done()
			return Outcome{Status: StatusTimeout}
		}))
	}
	if err := s.Replace("ws", tasks); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := s.Stop(ctx)
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("forced stop: err=%v after %s", err, time.Since(start))
	}
	if snap := s.Snapshot(); snap.InFlight != 0 {
		t.Fatalf("runs left after stop: %d", snap.InFlight)
	}
	if err := s.Replace("ws", tasks); err == nil {
		t.Fatal("replace after stop accepted")
	}
	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines leaked: before %d after %d", before, after)
	}
	// A restart is a new scheduler: staggering starts again, nothing is
	// carried over from the stopped one.
	s2 := newSched(t, testConfig())
	var again atomic.Int64
	if err := s2.Replace("ws", []Task{task("ws", "q0", "identity", 5*time.Millisecond, time.Second, func(ctx context.Context, _ RunInfo) Outcome {
		again.Add(1)
		return Outcome{Status: StatusOK}
	})}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if again.Load() == 0 {
		t.Fatal("restarted scheduler did not run")
	}
}

func TestStaggerSpreadsTargets(t *testing.T) {
	period := time.Minute
	buckets := make([]int, 10)
	for i := 0; i < 1000; i++ {
		off := stagger(Key{Workspace: "ws", Source: "snmp", Target: fmt.Sprintf("192.0.2.%d", i), Class: "identity"}, period)
		if off < 0 || off >= period {
			t.Fatalf("offset %s", off)
		}
		buckets[off*10/period]++
	}
	for i, n := range buckets {
		if n < 50 || n > 150 {
			t.Fatalf("bucket %d has %d of 1000", i, n)
		}
	}
}

func TestThousandTargetsAllRun(t *testing.T) {
	c := testConfig()
	c.Global = 64
	s := newSched(t, c)
	var ran sync.Map
	var tasks []Task
	for i := 0; i < 1000; i++ {
		name := fmt.Sprintf("t%d", i)
		tasks = append(tasks, task("ws", name, "identity", 200*time.Millisecond, time.Second, func(ctx context.Context, _ RunInfo) Outcome {
			ran.Store(name, true)
			time.Sleep(time.Millisecond)
			return Outcome{Status: StatusOK}
		}))
	}
	if err := s.Replace("ws", tasks); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	n := 0
	ran.Range(func(_, _ any) bool { n++; return true })
	if n != 1000 {
		t.Fatalf("%d of 1000 targets ran", n)
	}
	if ws := s.Snapshot().Workspaces["ws"]; ws.Fresh < 990 {
		t.Fatalf("freshness: %+v", ws)
	}
}

// B1-R04: one physical target listed in several Workspaces never has more
// concurrent runs than the per-target budget.
func TestPhysicalTargetBudgetSpansWorkspaces(t *testing.T) {
	c := testConfig()
	c.PerTarget = 1
	s := newSched(t, c)
	g := newGauge()
	var tasks []Task
	plan := map[string][]Task{}
	for i := 0; i < 4; i++ {
		ws := fmt.Sprintf("ws%d", i)
		for _, class := range []string{"inventory", "fdb"} {
			tk := task(ws, "192.0.2.1", class, 5*time.Millisecond, time.Second, func(ctx context.Context, _ RunInfo) Outcome {
				g.enter("target")
				defer g.leave("target")
				time.Sleep(3 * time.Millisecond)
				return Outcome{Status: StatusOK}
			})
			plan[ws] = append(plan[ws], tk)
			tasks = append(tasks, tk)
		}
	}
	if err := s.ReplaceAll(plan); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if g.max("target") != 1 {
		t.Fatalf("one physical target ran %d occurrences at once across Workspaces", g.max("target"))
	}
	if st := classStats(s, "inventory"); st.Finished == 0 {
		t.Fatalf("no runs: %+v (%d tasks)", st, len(tasks))
	}
}

// B1-R04: commit window. A removed, replaced or shed occurrence cannot open
// its commit window; Replace returns only after a committing occurrence of
// a removed task ended its commit; ReplaceAll is atomic.
func TestCommitWindowLinearisesReplace(t *testing.T) {
	s := newSched(t, testConfig())
	inCommit := make(chan struct{})
	release := make(chan struct{})
	var committed, refused atomic.Int64
	committer := func(ctx context.Context, info RunInfo) Outcome {
		if !info.BeginCommit() {
			refused.Add(1)
			return Outcome{Status: StatusOK}
		}
		select {
		case inCommit <- struct{}{}:
		default:
		}
		<-release
		committed.Add(1)
		info.EndCommit()
		return Outcome{Status: StatusOK}
	}
	if err := s.Replace("ws", []Task{task("ws", "a", "inventory", time.Hour, time.Hour, committer)}); err != nil {
		t.Fatal(err)
	}
	// The first occurrence is staggered inside the hour: run it now.
	s.mu.Lock()
	for _, e := range s.tasks {
		e.next = time.Now()
		heap.Fix(&s.queue, e.index)
	}
	s.mu.Unlock()
	s.signal()
	<-inCommit
	done := make(chan error, 1)
	go func() { done <- s.Replace("ws", nil) }()
	select {
	case <-done:
		t.Fatal("Replace returned while a removed occurrence was committing")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if committed.Load() != 1 {
		t.Fatalf("commit did not complete before Replace returned: %d", committed.Load())
	}

	// An occurrence removed before it reaches its commit never commits.
	gate := make(chan struct{})
	var started atomic.Int64
	late := func(ctx context.Context, info RunInfo) Outcome {
		started.Add(1)
		<-gate
		if info.BeginCommit() {
			committed.Add(1)
			info.EndCommit()
		} else {
			refused.Add(1)
		}
		return Outcome{Status: StatusOK}
	}
	if err := s.Replace("ws", []Task{task("ws", "b", "inventory", 5*time.Millisecond, time.Hour, late)}); err != nil {
		t.Fatal(err)
	}
	for started.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := s.Replace("ws", nil); err != nil {
		t.Fatal(err)
	}
	close(gate)
	waitFor(t, func() bool { return refused.Load() >= 1 })
	if committed.Load() != 1 {
		t.Fatalf("a removed occurrence committed: %d", committed.Load())
	}
	if classStats(s, "inventory").CommitRefused < 1 {
		t.Fatal("refused commit not counted")
	}

	// ReplaceAll validates the whole plan first: one bad task changes nothing.
	good := task("ws", "c", "inventory", time.Hour, time.Hour, committer)
	bad := task("ws2", "d", "inventory", time.Hour, 0, committer)
	if err := s.ReplaceAll(map[string][]Task{"ws": {good}, "ws2": {bad}}); err == nil {
		t.Fatal("invalid plan accepted")
	}
	if snap := s.Snapshot(); snap.Workspaces["ws"].Tasks != 0 || snap.Workspaces["ws2"].Tasks != 0 {
		t.Fatalf("partial plan applied: %+v", snap.Workspaces)
	}
	if err := s.ReplaceAll(map[string][]Task{"ws": {good}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceAll(map[string][]Task{"ws2": {task("ws2", "d", "inventory", time.Hour, time.Hour, committer)}}); err != nil {
		t.Fatal(err)
	}
	if snap := s.Snapshot(); snap.Workspaces["ws"].Tasks != 0 || snap.Workspaces["ws2"].Tasks != 1 {
		t.Fatalf("ReplaceAll must drop Workspaces outside the plan: %+v", snap.Workspaces)
	}
}

// B1-R04: a shed occurrence cannot commit, and an occurrence inside its
// commit window is never shed.
func TestShedAndCommitAreExclusive(t *testing.T) {
	c := testConfig()
	c.Global, c.PerWorkspace, c.PerSource, c.FailingShare, c.SlotHold = 1, 1, 1, 1, 20*time.Millisecond
	s := newSched(t, c)
	// Fill the degraded pool (limit 1) with a failing task that hangs.
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	failing := task("ws", "f", "inventory", time.Hour, time.Hour, func(ctx context.Context, _ RunInfo) Outcome {
		select {
		case <-hang:
		case <-ctx.Done():
		}
		return Outcome{Status: StatusError, ErrorCategory: "transport"}
	})
	var shedCommitted, committedLong atomic.Int64
	var refused atomic.Int64
	slowThenCommit := task("ws", "s", "inventory", time.Hour, time.Hour, func(ctx context.Context, info RunInfo) Outcome {
		<-ctx.Done() // shed cancels it
		if info.BeginCommit() {
			shedCommitted.Add(1)
			info.EndCommit()
		} else {
			refused.Add(1)
		}
		return Outcome{Status: StatusOK}
	})
	commitLong := task("ws", "l", "inventory", time.Hour, time.Hour, func(ctx context.Context, info RunInfo) Outcome {
		if !info.BeginCommit() {
			return Outcome{Status: StatusOK}
		}
		time.Sleep(80 * time.Millisecond) // past the slot hold, inside the window
		if ctx.Err() == nil {
			committedLong.Add(1)
		}
		info.EndCommit()
		return Outcome{Status: StatusOK}
	})
	run := func(tk Task) {
		t.Helper()
		s.mu.Lock()
		e := s.tasks[tk.Key]
		e.next = time.Now()
		heap.Fix(&s.queue, e.index)
		s.mu.Unlock()
		s.signal()
	}
	if err := s.Replace("ws", []Task{failing, slowThenCommit, commitLong}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.tasks[failing.Key].failures = 1 // degraded: occupies the degraded pool
	s.mu.Unlock()
	run(failing)
	waitFor(t, func() bool { return s.Snapshot().InFlight == 1 })
	run(slowThenCommit)
	waitFor(t, func() bool { return refused.Load() == 1 })
	if shedCommitted.Load() != 0 || classStats(s, "inventory").Shed != 1 {
		t.Fatalf("shed occurrence committed=%d shed=%d", shedCommitted.Load(), classStats(s, "inventory").Shed)
	}
	run(commitLong)
	waitFor(t, func() bool { return committedLong.Load() == 1 })
	if classStats(s, "inventory").Shed != 1 {
		t.Fatal("an occurrence inside its commit window was shed")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
