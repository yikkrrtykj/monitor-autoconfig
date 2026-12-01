package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// B0-2 (F-12): long-running WAL maintenance.
//
// The writer connection runs with wal_autocheckpoint=0, so no commit ever
// performs a checkpoint in the request path. Checkpoints run in the
// background, on a dedicated query_only connection:
//   - PASSIVE every interval while the WAL holds frames, with busy_timeout
//     0: copies what no reader still needs, never waits and never blocks;
//   - TRUNCATE whenever the WAL file is larger than TruncateBytes, even if
//     overlapping readers keep PASSIVE from reaching the end (checkpoint
//     starvation). It waits at most TruncateWait for the read transactions
//     already open and holds off writers for at most that long; a busy
//     result is recorded, not retried in a loop;
//   - a checkpoint that cannot reach the end of the log is "blocked": the
//     active read transactions (count, oldest age and label) are recorded,
//     and a warning is logged once the block lasts longer than BlockedWarn;
//   - errors of either checkpoint (disk full, I/O) are recorded with their
//     time, the level is failing and the next attempt backs off
//     exponentially up to MaxBackoff; only an error-free run is ok;
//   - HardLimitBytes is an alarm threshold (level critical), not a
//     capacity limit: writes are never refused because of WAL size. Disk
//     capacity is a separate production gate.
// journal_size_limit bounds the file left behind after a reset.

// WALPolicy configures maintenance.
type WALPolicy struct {
	Interval       time.Duration `json:"interval"`
	TruncateBytes  int64         `json:"truncate_bytes"`
	HardLimitBytes int64         `json:"hard_limit_bytes"`
	MaxBackoff     time.Duration `json:"max_backoff"`
	BlockedWarn    time.Duration `json:"blocked_warn"`
	// TruncateWait bounds how long a TRUNCATE escalation waits for the
	// read transactions already open (and delays a writer at most this
	// long). Readers starting after the log is fully checkpointed read the
	// database file and do not hold the log.
	TruncateWait time.Duration `json:"truncate_wait"`
}

// MarshalJSON reports durations in milliseconds.
func (p WALPolicy) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]int64{"interval_ms": p.Interval.Milliseconds(), "truncate_bytes": p.TruncateBytes,
		"hard_limit_bytes": p.HardLimitBytes, "max_backoff_ms": p.MaxBackoff.Milliseconds(), "blocked_warn_ms": p.BlockedWarn.Milliseconds(),
		"truncate_wait_ms": p.TruncateWait.Milliseconds()})
}

// DefaultWALPolicy returns the default maintenance policy.
func DefaultWALPolicy() WALPolicy {
	return WALPolicy{Interval: 10 * time.Second, TruncateBytes: 64 << 20, HardLimitBytes: 1 << 30,
		MaxBackoff: 5 * time.Minute, BlockedWarn: time.Minute, TruncateWait: 50 * time.Millisecond}
}

// DefaultJournalSizeLimit bounds the WAL file kept after a reset.
const DefaultJournalSizeLimit = 64 << 20

// CheckpointRun is one checkpoint attempt.
type CheckpointRun struct {
	Mode         string `json:"mode"`
	At           string `json:"at"`
	Busy         bool   `json:"busy"`
	LogFrames    int    `json:"log_frames"`
	Checkpointed int    `json:"checkpointed"`
	DurationMS   int64  `json:"duration_ms"`
	Error        string `json:"error,omitempty"`
}

// WALStatus is the maintenance state shown by System Health and the CLI.
type WALStatus struct {
	Running      bool      `json:"running"`
	Policy       WALPolicy `json:"policy"`
	WALBytes     int64     `json:"wal_bytes"`
	DBBytes      int64     `json:"db_bytes"`
	PeakWALBytes int64     `json:"peak_wal_bytes"`
	Level        string    `json:"level"` // ok, blocked, failing, critical
	// Risk explains a non-ok level in one sentence (System Health, CLI and
	// logs use the same text).
	Risk                string         `json:"risk,omitempty"`
	LastRun             *CheckpointRun `json:"last_run,omitempty"`
	LastTruncate        *CheckpointRun `json:"last_truncate,omitempty"`
	LastError           string         `json:"last_error,omitempty"`
	LastErrorAt         string         `json:"last_error_at,omitempty"`
	ConsecutiveFailures int            `json:"consecutive_failures"`
	BackoffMS           int64          `json:"backoff_ms"`
	BlockedSince        string         `json:"blocked_since,omitempty"`
	Checkpoints         int64          `json:"checkpoints"`
	BlockedCheckpoints  int64          `json:"blocked_checkpoints"`
	FailedCheckpoints   int64          `json:"failed_checkpoints"`
	Truncates           int64          `json:"truncates"`
	TruncateBusy        int64          `json:"truncate_busy"`
	ActiveReads         int            `json:"active_reads"`
	OldestReadAgeMS     int64          `json:"oldest_read_age_ms"`
	OldestReadLabel     string         `json:"oldest_read_label,omitempty"`
}

type walState struct {
	mu       sync.Mutex
	status   WALStatus
	blocked  time.Time
	warned   bool
	running  atomic.Bool
	maintDB  *sql.DB
	maintErr error
}

// readTracker records open read transactions (B0-2: identify readers that
// hold the WAL).
type readTracker struct {
	mu   sync.Mutex
	next int64
	open map[int64]readEntry
}

type readEntry struct {
	label string
	since time.Time
}

func (r *readTracker) begin(label string) func() {
	r.mu.Lock()
	if r.open == nil {
		r.open = map[int64]readEntry{}
	}
	r.next++
	id := r.next
	r.open[id] = readEntry{label: label, since: time.Now()}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.open, id)
		r.mu.Unlock()
	}
}

// oldest returns the number of open read transactions and the oldest one.
func (r *readTracker) oldest(now time.Time) (int, time.Duration, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var age time.Duration
	label := ""
	for _, e := range r.open {
		if d := now.Sub(e.since); d > age {
			age, label = d, e.label
		}
	}
	return len(r.open), age, label
}

// TrackRead registers a read transaction held outside Store.Read (a
// pinned backup snapshot); the returned function ends it.
func (s *Store) TrackRead(label string) func() { return s.reads.begin(label) }

// maintenanceDB opens the dedicated checkpoint connection on first use.
func (s *Store) maintenanceDB() (*sql.DB, error) {
	s.wal.mu.Lock()
	defer s.wal.mu.Unlock()
	if s.wal.maintDB != nil || s.wal.maintErr != nil {
		return s.wal.maintDB, s.wal.maintErr
	}
	if s.writer == nil {
		s.wal.maintErr = fmt.Errorf("checkpoints are disabled on a read-only database")
		return nil, s.wal.maintErr
	}
	db := sql.OpenDB(&connector{dsn: buildDSN(s.path, roleMaintenance, s.opts), role: roleMaintenance, opts: s.opts,
		driver: s.driver(), count: &s.maintConnects})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s.wal.maintDB = db
	return db, nil
}

// walTestHook, set only by tests, can fail a checkpoint of a given mode.
var walTestHook func(mode string) error

func (s *Store) walCheckpoint(ctx context.Context, mode string, wait time.Duration) CheckpointRun {
	run := CheckpointRun{Mode: mode, At: timefmt.Format(time.Now())}
	started := time.Now()
	db, err := s.maintenanceDB()
	if err == nil && walTestHook != nil {
		err = walTestHook(mode)
	}
	if err == nil {
		err = s.checkpointOn(ctx, db, mode, wait, &run)
	}
	run.DurationMS = time.Since(started).Milliseconds()
	if err != nil {
		run.Error = classify("checkpoint", err).Error()
	}
	return run
}

// checkpointOn runs one checkpoint on the maintenance connection. A
// positive wait raises its busy timeout for this statement only (pinned
// connection) and restores zero afterwards.
func (s *Store) checkpointOn(ctx context.Context, db *sql.DB, mode string, wait time.Duration, run *CheckpointRun) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if wait > 0 {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", wait.Milliseconds())); err != nil {
			return err
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA busy_timeout=0")
	}
	var busy int
	err = conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&busy, &run.LogFrames, &run.Checkpointed)
	run.Busy = busy != 0
	return err
}

func fileSize(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

// MaintainWAL runs one maintenance step and returns the delay before the
// next one (the interval, or the backoff after failures). warn receives
// noteworthy conditions (blocked too long, critical size, failures).
func (s *Store) MaintainWAL(ctx context.Context, policy WALPolicy, warn func(msg string, args ...any)) time.Duration {
	if warn == nil {
		warn = func(string, ...any) {}
	}
	now := time.Now()
	walBytes := fileSize(s.path + "-wal")
	run := CheckpointRun{Mode: "PASSIVE", At: timefmt.Format(now)}
	if walBytes > 0 {
		run = s.walCheckpoint(ctx, "PASSIVE", 0)
	}
	var truncate *CheckpointRun
	reachedEnd := run.Error == "" && !run.Busy && run.Checkpointed >= run.LogFrames
	// Above TruncateBytes, escalate even when overlapping readers keep
	// PASSIVE from reaching the end (checkpoint starvation): TRUNCATE waits
	// at most TruncateWait for the readers already open.
	if run.Error == "" && walBytes >= policy.TruncateBytes && policy.TruncateBytes > 0 {
		t := s.walCheckpoint(ctx, "TRUNCATE", policy.TruncateWait)
		truncate = &t
		if t.Error == "" && !t.Busy {
			reachedEnd = true
		}
	}
	reads, oldest, label := s.reads.oldest(time.Now())
	w := &s.wal
	w.mu.Lock()
	defer w.mu.Unlock()
	st := &w.status
	st.Policy, st.Running = policy, w.running.Load()
	st.LastRun = &run
	failed := run.Error != "" || (truncate != nil && truncate.Error != "")
	if run.Error != "" {
		st.FailedCheckpoints++
		st.LastError, st.LastErrorAt = run.Error, run.At
	}
	if failed {
		st.ConsecutiveFailures++
	} else {
		st.ConsecutiveFailures = 0
	}
	if run.Error == "" {
		if walBytes > 0 {
			st.Checkpoints++
		}
		if !reachedEnd && walBytes > 0 {
			st.BlockedCheckpoints++
			if w.blocked.IsZero() {
				w.blocked = now
			}
		} else {
			w.blocked, w.warned = time.Time{}, false
		}
	}
	if truncate != nil {
		st.LastTruncate = truncate
		switch {
		case truncate.Error != "":
			st.FailedCheckpoints++
			st.LastError, st.LastErrorAt = truncate.Error, truncate.At
		case truncate.Busy:
			st.TruncateBusy++
		default:
			st.Truncates++
		}
	}
	st.WALBytes, st.DBBytes = fileSize(s.path+"-wal"), fileSize(s.path)
	if walBytes > st.PeakWALBytes {
		st.PeakWALBytes = walBytes
	}
	if st.WALBytes > st.PeakWALBytes {
		st.PeakWALBytes = st.WALBytes
	}
	st.ActiveReads, st.OldestReadAgeMS, st.OldestReadLabel = reads, oldest.Milliseconds(), label
	st.BlockedSince = ""
	if !w.blocked.IsZero() {
		st.BlockedSince = timefmt.Format(w.blocked)
	}
	if st.ConsecutiveFailures > 0 {
		warn("WAL checkpoint failed", "error", st.LastError, "consecutive", st.ConsecutiveFailures)
	}
	st.Risk = ""
	switch {
	case policy.HardLimitBytes > 0 && st.WALBytes > policy.HardLimitBytes:
		st.Level = "critical"
		st.Risk = "WAL above the alarm threshold; disk space is at risk until checkpoints succeed"
		warn("WAL above alarm threshold", "wal_bytes", st.WALBytes, "threshold", policy.HardLimitBytes, "active_reads", reads, "oldest_read_label", label)
	case st.ConsecutiveFailures > 0:
		st.Level = "failing"
		st.Risk = "checkpoints are failing; the WAL keeps growing and maintenance is backing off"
	case !w.blocked.IsZero():
		st.Level = "blocked"
		st.Risk = "open read transactions hold the WAL; it grows until they end or the bounded TRUNCATE succeeds"
		if now.Sub(w.blocked) >= policy.BlockedWarn && !w.warned {
			w.warned = true
			warn("WAL checkpoint blocked by readers", "blocked_since", st.BlockedSince, "active_reads", reads,
				"oldest_read_age_ms", st.OldestReadAgeMS, "oldest_read_label", label, "wal_bytes", st.WALBytes)
		}
	default:
		st.Level = "ok"
	}
	delay := policy.Interval
	if st.ConsecutiveFailures > 0 {
		delay = policy.Interval << min(st.ConsecutiveFailures, 16)
		if delay > policy.MaxBackoff || delay <= 0 {
			delay = policy.MaxBackoff
		}
	}
	st.BackoffMS = 0
	if delay != policy.Interval {
		st.BackoffMS = delay.Milliseconds()
	}
	return delay
}

// RunWALMaintenance runs MaintainWAL until ctx ends. It is the only
// checkpointer while it runs.
func (s *Store) RunWALMaintenance(ctx context.Context, policy WALPolicy, warn func(msg string, args ...any)) {
	if !s.wal.running.CompareAndSwap(false, true) {
		return
	}
	defer s.wal.running.Store(false)
	timer := time.NewTimer(policy.Interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		timer.Reset(s.MaintainWAL(ctx, policy, warn))
	}
}

// FinalCheckpoint runs one TRUNCATE attempt (shutdown): best effort, never
// waits for readers.
func (s *Store) FinalCheckpoint(ctx context.Context) CheckpointRun {
	return s.walCheckpoint(ctx, "TRUNCATE", 0)
}

// WALStatus returns the maintenance state with current file sizes.
func (s *Store) WALStatus(ctx context.Context) (WALStatus, error) {
	s.wal.mu.Lock()
	st := s.wal.status
	s.wal.mu.Unlock()
	st.Running = s.wal.running.Load()
	st.WALBytes, st.DBBytes = fileSize(s.path+"-wal"), fileSize(s.path)
	if st.WALBytes > st.PeakWALBytes {
		st.PeakWALBytes = st.WALBytes
	}
	st.ActiveReads, st.OldestReadAgeMS, st.OldestReadLabel = func() (int, int64, string) {
		n, age, label := s.reads.oldest(time.Now())
		return n, age.Milliseconds(), label
	}()
	if st.Level == "" {
		st.Level = "ok"
	}
	return st, ctx.Err()
}
