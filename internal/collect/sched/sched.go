// Package sched is the V2 collection scheduler (B1-2). It runs collection
// tasks (one Workspace, source, target and class each) on their own
// periods with bounded concurrency, a bounded ready queue and bounded
// backoff, and never runs two occurrences of one task at once.
//
// Guarantees (COLLECTION-CONTRACT "采集调度"):
//
//   - Budgets: global, per Workspace, per source and per target in-flight
//     limits; a task waiting on a budget never blocks a task that fits.
//   - Two pools. The normal pool is bounded by the global, per-Workspace
//     and per-source budgets. Degraded tasks (last run failed, or succeeded
//     but took more than half its deadline) start only in the degraded
//     pool, at most FailingShare of the global budget. A normal run may
//     hold its normal slot for at most the slot hold (min(SlotHold, half
//     its deadline)); then it moves to the degraded pool if there is room,
//     or is shed (cancelled, counted as a failure "shed", nothing
//     submitted) and its task retries in the degraded pool after backoff.
//     So first runs against slow targets (not yet known to be degraded)
//     cannot hold every slot either. In-flight runs never exceed Global
//     plus the degraded pool; the per-target budget counts every run.
//   - A task that is still queued or running when its next occurrence is
//     due skips that occurrence (counted); occurrences never pile up.
//   - The ready queue is bounded; a full queue drops the occurrence
//     (counted) and the task keeps its next period.
//   - Every run has a deadline; removal, replacement and shutdown cancel
//     the run's context.
//   - Commit window (B1-R04): a run publishes anything (database writes,
//     caches) only between RunInfo.BeginCommit and EndCommit. BeginCommit
//     fails once the run was removed, replaced, shed or the scheduler is
//     stopping, decided under the scheduler lock; Replace, ReplaceAll and
//     Stop return only after every committing run of a removed or replaced
//     task has ended its commit. So when Replace returns, no occurrence of
//     an old task version can publish again: Replace's return is the
//     linearisation point. A committing run is never shed (its commit is
//     bounded by the caller's submit timeout).
//   - The per-target budget counts runs per physical target (source and
//     address), across Workspaces: listing one device in several
//     Workspaces does not multiply its concurrent requests.
//   - Tasks are staggered by a hash of their key inside their period.
//   - The scheduler never touches SQLite: what a run writes, it writes
//     after its network work, through intake.
package sched

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"sync"
	"time"
)

// Key identifies a task.
type Key struct {
	Workspace string `json:"workspace_id"`
	Source    string `json:"source"`
	Target    string `json:"target"`
	Class     string `json:"class"`
}

func (k Key) String() string { return k.Workspace + "|" + k.Source + "|" + k.Target + "|" + k.Class }

// Run statuses.
const (
	StatusOK       = "ok"
	StatusPartial  = "partial"
	StatusTimeout  = "timeout"
	StatusError    = "error"
	StatusCanceled = "canceled"
)

// Outcome is what a run reports.
type Outcome struct {
	Status string
	// ErrorCategory is a fixed category (never free text, never data).
	ErrorCategory string
	Requests      int64
	Bytes         int64
	// DataTime is the time of the data the run produced (zero: none).
	DataTime time.Time
	// ParseErrors counts rows that could not be parsed.
	ParseErrors int64
}

func (o Outcome) failed() bool { return o.Status == StatusTimeout || o.Status == StatusError }

// RunInfo tells a run about its occurrence.
type RunInfo struct {
	Due     time.Time
	Started time.Time

	begin func() bool
	end   func()
}

// BeginCommit opens the run's commit window; false means the run was
// removed, replaced, shed or the scheduler is stopping, and the run must
// not publish anything. Every successful BeginCommit needs one EndCommit.
// A RunInfo built outside the scheduler (tests) always commits.
func (i RunInfo) BeginCommit() bool { return i.begin == nil || i.begin() }

// EndCommit closes the commit window.
func (i RunInfo) EndCommit() {
	if i.end != nil {
		i.end()
	}
}

// RunFunc performs one occurrence. It must honour ctx.
type RunFunc func(ctx context.Context, info RunInfo) Outcome

// Task is one scheduled collection.
type Task struct {
	Key
	Period  time.Duration
	Timeout time.Duration
	Run     RunFunc
	// Version fingerprints the task's configuration: a different version
	// replaces the task (the running occurrence is cancelled).
	Version string
}

// Config bounds the scheduler.
type Config struct {
	Global       int
	PerWorkspace int
	PerSource    int
	PerTarget    int
	// FailingShare is the fraction of Global that failing tasks may use.
	FailingShare float64
	QueueLimit   int
	MaxTasks     int
	MaxBackoff   time.Duration
	MinPeriod    time.Duration
	// SlotHold bounds how long a run may hold a normal slot (also capped at
	// half the run's deadline); a run that succeeded but took longer marks
	// its task degraded.
	SlotHold time.Duration
}

// DefaultConfig is a conservative production default.
func DefaultConfig() Config {
	return Config{Global: 32, PerWorkspace: 32, PerSource: 32, PerTarget: 1, FailingShare: 0.25, QueueLimit: 4096,
		MaxTasks: 20000, MaxBackoff: 30 * time.Minute, MinPeriod: 10 * time.Second, SlotHold: 10 * time.Second}
}

func (c Config) validate() error {
	switch {
	case c.Global < 1 || c.Global > 4096, c.PerWorkspace < 1, c.PerSource < 1, c.PerTarget < 1:
		return errors.New("budgets must be positive (global at most 4096)")
	case c.FailingShare <= 0 || c.FailingShare > 1:
		return errors.New("failing share must be in (0, 1]")
	case c.QueueLimit < 1 || c.MaxTasks < 1:
		return errors.New("queue and task limits must be positive")
	case c.MaxBackoff <= 0 || c.MinPeriod <= 0 || c.SlotHold <= 0:
		return errors.New("backoff, minimum period and slot hold must be positive")
	}
	return nil
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)

type entry struct {
	task      Task
	next      time.Time // next due occurrence
	due       time.Time // due time of the queued occurrence
	index     int       // heap index, -1 when not in the heap
	queued    bool
	throttled bool
	running   bool
	removed   bool
	cancel    context.CancelFunc
	failures  int
	// slow: the last completed run succeeded but used more than half of
	// its deadline (B1-8: slow targets must not starve healthy ones).
	slow bool
	// pool of the current run: poolNormal or poolDegraded; runSeq tells
	// the overdue timer which run it belongs to.
	pool    int
	runSeq  uint64
	overdue *time.Timer
	shed    bool // the current run was shed
	// committing: the current run is inside its commit window.
	committing bool
	// Last outcome (per task: bounded by MaxTasks).
	lastStatus, lastCategory string
	lastRun, lastSuccess     time.Time
}

type entryHeap []*entry

func (h entryHeap) Len() int           { return len(h) }
func (h entryHeap) Less(i, j int) bool { return h[i].next.Before(h[j].next) }
func (h entryHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i]; h[i].index = i; h[j].index = j }
func (h *entryHeap) Push(x any)        { e := x.(*entry); e.index = len(*h); *h = append(*h, e) }
func (h *entryHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	*h = old[:len(old)-1]
	e.index = -1
	return e
}

// Scheduler runs tasks.
type Scheduler struct {
	cfg  Config
	now  func() time.Time
	base context.Context
	kill context.CancelFunc

	mu        sync.Mutex
	tasks     map[Key]*entry
	queue     entryHeap
	ready     []*entry
	inflight  int
	normalIn  int
	failingIn int
	perWS     map[string]int
	perSource map[string]int
	perTarget map[string]int
	stopping  bool
	started   bool
	stats     *stats
	// commitDone is signalled whenever a run ends its commit window.
	commitDone *sync.Cond

	wake chan struct{}
	done chan struct{}
	runs sync.WaitGroup
}

// New returns a scheduler; Start begins dispatching.
func New(cfg Config) (*Scheduler, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	base, kill := context.WithCancel(context.Background())
	s := &Scheduler{cfg: cfg, now: time.Now, base: base, kill: kill, tasks: map[Key]*entry{},
		perWS: map[string]int{}, perSource: map[string]int{}, perTarget: map[string]int{},
		stats: newStats(), wake: make(chan struct{}, 1), done: make(chan struct{})}
	s.commitDone = sync.NewCond(&s.mu)
	return s, nil
}

// targetKey is the per-target budget key: the physical target, whatever
// Workspace lists it.
func targetKey(k Key) string { return k.Source + "|" + k.Target }

func (s *Scheduler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// stagger places a task inside its period by a hash of its key.
func stagger(k Key, period time.Duration) time.Duration {
	h := fnv.New64a()
	_, _ = h.Write([]byte(k.String()))
	return time.Duration(h.Sum64() % uint64(period))
}

func (s *Scheduler) validTask(ws string, t Task) error {
	switch {
	case t.Workspace != ws:
		return fmt.Errorf("task %s belongs to another Workspace", t.Key)
	case !namePattern.MatchString(t.Source) || !namePattern.MatchString(t.Class):
		return fmt.Errorf("task %s: invalid source or class", t.Key)
	case t.Target == "" || len(t.Target) > 128:
		return fmt.Errorf("task %s: invalid target", t.Key)
	case t.Period < s.cfg.MinPeriod:
		return fmt.Errorf("task %s: period below the minimum %s", t.Key, s.cfg.MinPeriod)
	case t.Timeout <= 0:
		return fmt.Errorf("task %s: timeout is required", t.Key)
	case t.Run == nil:
		return fmt.Errorf("task %s: no run function", t.Key)
	}
	return nil
}

// Replace sets the complete task list of a Workspace: new tasks are
// added, removed tasks are cancelled, tasks whose Version changed are
// replaced (their running occurrence is cancelled). Unchanged tasks keep
// their schedule, backoff and statistics. Other Workspaces are untouched.
// It returns once no removed or replaced occurrence is committing.
func (s *Scheduler) Replace(ws string, tasks []Task) error {
	return s.replace(map[string][]Task{ws: tasks}, false)
}

// ReplaceAll installs a complete plan atomically (B1-R04): every
// Workspace in plan gets its task list, every other Workspace loses its
// tasks. The whole plan is validated first; an invalid plan changes
// nothing. It returns once no removed or replaced occurrence is
// committing.
func (s *Scheduler) ReplaceAll(plan map[string][]Task) error { return s.replace(plan, true) }

func (s *Scheduler) replace(plan map[string][]Task, all bool) error {
	seen := map[Key]bool{}
	total := 0
	for ws, tasks := range plan {
		for _, t := range tasks {
			if err := s.validTask(ws, t); err != nil {
				return err
			}
			if seen[t.Key] {
				return fmt.Errorf("duplicate task %s", t.Key)
			}
			seen[t.Key] = true
		}
		total += len(tasks)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return errors.New("scheduler is stopping")
	}
	if !all {
		for k := range s.tasks {
			if _, inPlan := plan[k.Workspace]; !inPlan {
				total++
			}
		}
	}
	if total > s.cfg.MaxTasks {
		return fmt.Errorf("task limit %d exceeded", s.cfg.MaxTasks)
	}
	now := s.now()
	var gone []*entry
	for k, e := range s.tasks {
		if _, inPlan := plan[k.Workspace]; (inPlan || all) && !seen[k] {
			s.removeLocked(e)
			gone = append(gone, e)
		}
	}
	for _, tasks := range plan {
		for _, t := range tasks {
			if e, ok := s.tasks[t.Key]; ok {
				if e.task.Version == t.Version {
					e.task.Run, e.task.Period, e.task.Timeout = t.Run, t.Period, t.Timeout
					continue
				}
				s.removeLocked(e)
				gone = append(gone, e)
				s.stats.replaced(t.Key)
			}
			e := &entry{task: t, next: now.Add(stagger(t.Key, t.Period)), index: -1}
			s.tasks[t.Key] = e
			heap.Push(&s.queue, e)
		}
	}
	s.signal()
	// Linearisation: wait (lock released by Wait) until no removed or
	// replaced occurrence is inside its commit window. Commits are bounded
	// by the caller's submit timeout.
	for {
		busy := false
		for _, e := range gone {
			busy = busy || e.committing
		}
		if !busy {
			return nil
		}
		s.commitDone.Wait()
	}
}

// RemoveWorkspace cancels and removes every task of a Workspace.
func (s *Scheduler) RemoveWorkspace(ws string) error { return s.Replace(ws, nil) }

func (s *Scheduler) removeLocked(e *entry) {
	e.removed = true
	if e.cancel != nil {
		e.cancel()
	}
	if e.index >= 0 {
		heap.Remove(&s.queue, e.index)
	}
	delete(s.tasks, e.task.Key)
}

// Start begins dispatching.
func (s *Scheduler) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go s.loop()
}

// Stopping reports whether Stop was called.
func (s *Scheduler) Stopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

// Stop stops dispatching and waits for running occurrences until ctx is
// done; then it cancels them and waits for them to return. It returns
// ctx.Err() when runs had to be cancelled.
func (s *Scheduler) Stop(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	started := s.started
	s.mu.Unlock()
	s.signal()
	if started {
		<-s.done
	}
	finished := make(chan struct{})
	go func() { s.runs.Wait(); close(finished) }()
	select {
	case <-finished:
		s.kill()
		return nil
	case <-ctx.Done():
		s.kill()
		<-finished
		return ctx.Err()
	}
}

// advance moves e.next past now keeping the task's phase.
func advance(next, now time.Time, period time.Duration) time.Time {
	if next.After(now) {
		return next
	}
	n := now.Sub(next)/period + 1
	return next.Add(n * period)
}

func (s *Scheduler) loop() {
	defer close(s.done)
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			return
		}
		now := s.now()
		for len(s.queue) > 0 && !s.queue[0].next.After(now) {
			e := s.queue[0]
			due := e.next
			e.next = advance(e.next.Add(e.task.Period), now, e.task.Period)
			heap.Fix(&s.queue, 0)
			switch {
			case e.queued || e.running:
				s.stats.skipped(e.task.Key)
			case len(s.ready) >= s.cfg.QueueLimit:
				s.stats.dropped(e.task.Key)
			default:
				e.queued, e.due, e.throttled = true, due, false
				s.ready = append(s.ready, e)
			}
		}
		s.dispatchLocked(now)
		s.stats.queue(len(s.ready), s.inflight)
		wait := time.Hour
		if len(s.queue) > 0 {
			wait = s.queue[0].next.Sub(now)
		}
		s.mu.Unlock()
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(max(wait, 0))
		select {
		case <-timer.C:
		case <-s.wake:
		}
	}
}

func (s *Scheduler) fits(e *entry) bool {
	k := e.task.Key
	if s.perTarget[targetKey(k)] >= s.cfg.PerTarget {
		return false
	}
	if e.degraded() {
		return s.failingIn < s.degradedLimit()
	}
	return s.normalIn < s.cfg.Global && s.perWS[k.Workspace] < s.cfg.PerWorkspace && s.perSource[k.Source] < s.cfg.PerSource
}

// degradedLimit is the degraded pool: FailingShare of the global budget.
func (s *Scheduler) degradedLimit() int {
	return max(1, int(float64(s.cfg.Global)*s.cfg.FailingShare))
}

// hardLimit bounds all in-flight runs: the normal plus the degraded pool.
func (s *Scheduler) hardLimit() int { return s.cfg.Global + s.degradedLimit() }

// slotHold is how long a run of t may hold a normal slot.
func (s *Scheduler) slotHold(t Task) time.Duration { return min(s.cfg.SlotHold, t.Timeout/2) }

const (
	poolNormal = iota + 1
	poolDegraded
	poolShed
)

// overdueLocked handles a normal run that reached its slot hold: it moves
// to the degraded pool if there is room, otherwise it is shed. Either way
// its normal slot is freed.
func (s *Scheduler) overdueLocked(e *entry, seq uint64) {
	if !e.running || e.runSeq != seq || e.pool != poolNormal {
		return
	}
	k := e.task.Key
	s.normalIn--
	s.perWS[k.Workspace]--
	s.perSource[k.Source]--
	if s.failingIn < s.degradedLimit() {
		s.failingIn++
		e.pool = poolDegraded
		s.stats.overdue(k)
	} else if e.committing {
		// Inside its commit window: never shed (the commit is bounded);
		// it keeps its normal slot until it returns.
		s.normalIn++
		s.perWS[k.Workspace]++
		s.perSource[k.Source]++
		return
	} else {
		// Still counted in flight (and per target) until the run returns.
		e.pool = poolShed
		e.shed = true
		s.stats.shed(k)
		if e.cancel != nil {
			e.cancel()
		}
	}
	s.signal()
}

func (s *Scheduler) dispatchLocked(now time.Time) {
	keep := s.ready[:0]
	for _, e := range s.ready {
		if e.removed {
			continue
		}
		if s.inflight >= s.hardLimit() {
			keep = append(keep, e)
			continue
		}
		if !s.fits(e) {
			if !e.throttled {
				e.throttled = true
				s.stats.throttled(e.task.Key)
			}
			keep = append(keep, e)
			continue
		}
		s.startLocked(e, now)
	}
	for i := len(keep); i < len(s.ready); i++ {
		s.ready[i] = nil
	}
	s.ready = keep
}

func (s *Scheduler) startLocked(e *entry, now time.Time) {
	k := e.task.Key
	e.queued, e.running = false, true
	s.inflight++
	s.perTarget[targetKey(k)]++
	e.runSeq++
	if e.degraded() {
		e.pool = poolDegraded
		s.failingIn++
	} else {
		e.pool = poolNormal
		s.normalIn++
		s.perWS[k.Workspace]++
		s.perSource[k.Source]++
		seq := e.runSeq
		e.overdue = time.AfterFunc(s.slotHold(e.task), func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.overdueLocked(e, seq)
		})
	}
	ctx, cancel := context.WithTimeout(s.base, e.task.Timeout)
	e.cancel = cancel
	task, due, seq := e.task, e.due, e.runSeq
	s.stats.started(k, now.Sub(due))
	s.runs.Add(1)
	begin := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if e.removed || e.shed || s.stopping || !e.running || e.runSeq != seq || e.committing {
			s.stats.commitRefused(k)
			return false
		}
		e.committing = true
		return true
	}
	end := func() {
		s.mu.Lock()
		if e.committing && e.runSeq == seq {
			e.committing = false
			s.commitDone.Broadcast()
		}
		s.mu.Unlock()
	}
	go func() {
		defer s.runs.Done()
		started := time.Now()
		out := safeRun(ctx, task.Run, RunInfo{Due: due, Started: started, begin: begin, end: end})
		if out.Status == "" {
			out.Status = StatusError
			out.ErrorCategory = "no_status"
		}
		// Cancelled by removal, replacement or shutdown (not by its own
		// deadline): the occurrence is cancelled, not a target failure. A
		// shed run is a failure: it held a normal slot too long.
		if errors.Is(ctx.Err(), context.Canceled) {
			out.Status = StatusCanceled
			s.mu.Lock()
			if e.shed {
				out.Status, out.ErrorCategory = StatusTimeout, "shed"
			}
			s.mu.Unlock()
		}
		cancel()
		s.finish(e, out, time.Since(started))
	}()
}

// degraded reports whether the task counts against the failing share.
func (e *entry) degraded() bool { return e.failures > 0 || e.slow }

func safeRun(ctx context.Context, fn RunFunc, info RunInfo) (out Outcome) {
	defer func() {
		if recover() != nil {
			out = Outcome{Status: StatusError, ErrorCategory: "panic"}
		}
	}()
	return fn(ctx, info)
}

func (s *Scheduler) finish(e *entry, out Outcome, dur time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := e.task.Key
	if e.overdue != nil {
		e.overdue.Stop()
		e.overdue = nil
	}
	s.inflight--
	s.perTarget[targetKey(k)]--
	switch e.pool {
	case poolDegraded:
		s.failingIn--
	case poolNormal:
		s.normalIn--
		s.perWS[k.Workspace]--
		s.perSource[k.Source]--
	}
	e.pool, e.shed = 0, false
	if e.committing {
		e.committing = false
		s.commitDone.Broadcast()
	}
	for _, m := range []map[string]int{s.perWS, s.perSource, s.perTarget} {
		for key, n := range m {
			if n == 0 {
				delete(m, key)
			}
		}
	}
	e.running, e.cancel = false, nil
	now := s.now()
	s.stats.finished(k, out, dur, now)
	if e.removed {
		s.signal()
		return
	}
	switch {
	case out.Status == StatusCanceled:
	case out.failed():
		e.failures++
		backoff := e.task.Period << min(e.failures-1, 16)
		if backoff <= 0 || backoff > s.cfg.MaxBackoff {
			backoff = s.cfg.MaxBackoff
		}
		if until := now.Add(backoff); until.After(e.next) {
			e.next = until
			if e.index >= 0 {
				heap.Fix(&s.queue, e.index)
			}
		}
	case out.Status == StatusOK || out.Status == StatusPartial:
		e.failures = 0
		e.slow = dur > s.slotHold(e.task)
	}
	e.lastStatus, e.lastCategory, e.lastRun = out.Status, out.ErrorCategory, now
	if out.Status == StatusOK || out.Status == StatusPartial {
		e.lastSuccess = now
	}
	s.signal()
}
