package sched

import (
	"sort"
	"time"
)

// Histogram bucket upper bounds; the last bucket is open.
var bucketBounds = []time.Duration{time.Millisecond, 2 * time.Millisecond, 5 * time.Millisecond, 10 * time.Millisecond,
	20 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond,
	time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second, time.Minute}

// Histogram is a fixed-bucket duration distribution.
type Histogram struct {
	Counts []int64       `json:"counts"`
	Count  int64         `json:"count"`
	Sum    time.Duration `json:"sum_ns"`
	Max    time.Duration `json:"max_ns"`
	Bounds []int64       `json:"bounds_ms"`
}

func newHistogram() Histogram {
	b := make([]int64, len(bucketBounds))
	for i, d := range bucketBounds {
		b[i] = d.Milliseconds()
	}
	return Histogram{Counts: make([]int64, len(bucketBounds)+1), Bounds: b}
}

func (h *Histogram) add(d time.Duration) {
	i := sort.Search(len(bucketBounds), func(i int) bool { return d <= bucketBounds[i] })
	h.Counts[i]++
	h.Count++
	h.Sum += d
	h.Max = max(h.Max, d)
}

// Quantile returns the upper bound of the bucket holding quantile q (the
// maximum for the open bucket); zero when empty.
func (h Histogram) Quantile(q float64) time.Duration {
	if h.Count == 0 {
		return 0
	}
	rank := int64(q*float64(h.Count) + 0.999999)
	var seen int64
	for i, c := range h.Counts {
		seen += c
		if seen >= rank {
			if i < len(bucketBounds) {
				return min(bucketBounds[i], h.Max)
			}
			return h.Max
		}
	}
	return h.Max
}

// ClassStats aggregates one source and class (fixed, bounded label set:
// no per-target or per-address series).
type ClassStats struct {
	Source         string           `json:"source"`
	Class          string           `json:"class"`
	Started        int64            `json:"started"`
	Finished       int64            `json:"finished"`
	ByStatus       map[string]int64 `json:"by_status"`
	ByError        map[string]int64 `json:"by_error_category"`
	SkippedOverlap int64            `json:"skipped_overlap"`
	Dropped        int64            `json:"dropped_queue_full"`
	Throttled      int64            `json:"throttled"`
	Replaced       int64            `json:"replaced"`
	// Overdue counts normal runs that reached their slot hold and moved
	// to the degraded pool; Shed those cancelled because it was full.
	Overdue int64 `json:"overdue_to_degraded"`
	Shed    int64 `json:"shed"`
	// CommitRefused counts runs whose commit window was refused (removed,
	// replaced, shed or stopping): they published nothing (B1-R04).
	CommitRefused int64     `json:"commit_refused"`
	Requests      int64     `json:"requests"`
	Bytes         int64     `json:"bytes"`
	ParseErrors   int64     `json:"parse_errors"`
	Duration      Histogram `json:"duration"`
	Delay         Histogram `json:"schedule_delay"`
	LastStart     time.Time `json:"last_start,omitzero"`
	LastSuccess   time.Time `json:"last_success,omitzero"`
	LastFailure   time.Time `json:"last_failure,omitzero"`
	LastDataTime  time.Time `json:"last_data_time,omitzero"`
}

// maxCategories bounds the error-category map per class.
const maxCategories = 32

type stats struct {
	classes                 map[string]*ClassStats
	queueDepth, inFlight    int
	peakQueue, peakInFlight int
}

func newStats() *stats { return &stats{classes: map[string]*ClassStats{}} }

func (s *stats) class(k Key) *ClassStats {
	id := k.Source + "/" + k.Class
	c, ok := s.classes[id]
	if !ok {
		c = &ClassStats{Source: k.Source, Class: k.Class, ByStatus: map[string]int64{}, ByError: map[string]int64{},
			Duration: newHistogram(), Delay: newHistogram()}
		s.classes[id] = c
	}
	return c
}

func (s *stats) skipped(k Key)       { s.class(k).SkippedOverlap++ }
func (s *stats) dropped(k Key)       { s.class(k).Dropped++ }
func (s *stats) throttled(k Key)     { s.class(k).Throttled++ }
func (s *stats) replaced(k Key)      { s.class(k).Replaced++ }
func (s *stats) overdue(k Key)       { s.class(k).Overdue++ }
func (s *stats) shed(k Key)          { s.class(k).Shed++ }
func (s *stats) commitRefused(k Key) { s.class(k).CommitRefused++ }

func (s *stats) queue(depth, inflight int) {
	s.queueDepth, s.inFlight = depth, inflight
	s.peakQueue, s.peakInFlight = max(s.peakQueue, depth), max(s.peakInFlight, inflight)
}

func (s *stats) started(k Key, delay time.Duration) {
	c := s.class(k)
	c.Started++
	c.Delay.add(max(delay, 0))
	c.LastStart = time.Now()
}

func (s *stats) finished(k Key, out Outcome, dur time.Duration, now time.Time) {
	c := s.class(k)
	c.Finished++
	c.ByStatus[out.Status]++
	if out.ErrorCategory != "" {
		if _, ok := c.ByError[out.ErrorCategory]; ok || len(c.ByError) < maxCategories {
			c.ByError[out.ErrorCategory]++
		} else {
			c.ByError["other"]++
		}
	}
	c.Requests += out.Requests
	c.Bytes += out.Bytes
	c.ParseErrors += out.ParseErrors
	c.Duration.add(dur)
	switch {
	case out.Status == StatusOK || out.Status == StatusPartial:
		c.LastSuccess = now
	case out.failed():
		c.LastFailure = now
	}
	if out.DataTime.After(c.LastDataTime) {
		c.LastDataTime = out.DataTime
	}
}

// TargetStatus is the state of one task.
type TargetStatus struct {
	Key
	Period        time.Duration `json:"period_ns"`
	Status        string        `json:"status,omitempty"` // empty: never run
	ErrorCategory string        `json:"error_category,omitempty"`
	Failures      int           `json:"consecutive_failures"`
	LastRun       time.Time     `json:"last_run,omitzero"`
	LastSuccess   time.Time     `json:"last_success,omitzero"`
	NextDue       time.Time     `json:"next_due"`
	Running       bool          `json:"running"`
	Queued        bool          `json:"queued"`
}

// WorkspaceStats is the freshness and coverage of a Workspace's tasks.
type WorkspaceStats struct {
	Tasks int `json:"tasks"`
	// Fresh counts tasks whose last success is within two periods.
	Fresh int `json:"fresh"`
	// NeverSucceeded counts tasks without any success yet.
	NeverSucceeded int `json:"never_succeeded"`
	Failing        int `json:"failing"`
	InFlight       int `json:"in_flight"`
}

// Snapshot is the scheduler's self-monitoring view.
type Snapshot struct {
	At           time.Time `json:"at"`
	Tasks        int       `json:"tasks"`
	QueueDepth   int       `json:"queue_depth"`
	PeakQueue    int       `json:"peak_queue_depth"`
	QueueLimit   int       `json:"queue_limit"`
	InFlight     int       `json:"in_flight"`
	PeakInFlight int       `json:"peak_in_flight"`
	Global       int       `json:"global_budget"`
	FailingIn    int       `json:"failing_in_flight"`
	// DegradedLimit is the degraded pool; HardLimit (Global plus the
	// degraded pool) bounds all in-flight runs.
	DegradedLimit int                       `json:"degraded_limit"`
	HardLimit     int                       `json:"hard_limit"`
	Classes       []ClassStats              `json:"classes"`
	Workspaces    map[string]WorkspaceStats `json:"workspaces"`
}

func copyClass(c *ClassStats) ClassStats {
	out := *c
	out.ByStatus, out.ByError = map[string]int64{}, map[string]int64{}
	for k, v := range c.ByStatus {
		out.ByStatus[k] = v
	}
	for k, v := range c.ByError {
		out.ByError[k] = v
	}
	out.Duration.Counts = append([]int64(nil), c.Duration.Counts...)
	out.Delay.Counts = append([]int64(nil), c.Delay.Counts...)
	return out
}

// Snapshot returns the current statistics.
func (s *Scheduler) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	snap := Snapshot{At: now, Tasks: len(s.tasks), QueueDepth: len(s.ready), PeakQueue: s.stats.peakQueue, QueueLimit: s.cfg.QueueLimit,
		InFlight: s.inflight, PeakInFlight: s.stats.peakInFlight, Global: s.cfg.Global, FailingIn: s.failingIn,
		DegradedLimit: s.degradedLimit(), HardLimit: s.hardLimit(),
		Workspaces: map[string]WorkspaceStats{}}
	for _, c := range s.stats.classes {
		snap.Classes = append(snap.Classes, copyClass(c))
	}
	sort.Slice(snap.Classes, func(i, j int) bool {
		return snap.Classes[i].Source+"/"+snap.Classes[i].Class < snap.Classes[j].Source+"/"+snap.Classes[j].Class
	})
	for k, e := range s.tasks {
		w := snap.Workspaces[k.Workspace]
		w.Tasks++
		switch {
		case e.lastSuccess.IsZero():
			w.NeverSucceeded++
		case now.Sub(e.lastSuccess) <= 2*e.task.Period:
			w.Fresh++
		}
		if e.failures > 0 {
			w.Failing++
		}
		if e.running {
			w.InFlight++
		}
		snap.Workspaces[k.Workspace] = w
	}
	return snap
}

// Targets returns the per-task status of one Workspace (bounded by the
// task limit), ordered by key.
func (s *Scheduler) Targets(ws string) []TargetStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []TargetStatus
	for k, e := range s.tasks {
		if k.Workspace != ws {
			continue
		}
		out = append(out, TargetStatus{Key: k, Period: e.task.Period, Status: e.lastStatus, ErrorCategory: e.lastCategory,
			Failures: e.failures, LastRun: e.lastRun, LastSuccess: e.lastSuccess, NextDue: e.next, Running: e.running, Queued: e.queued})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key.String() < out[j].Key.String() })
	return out
}
