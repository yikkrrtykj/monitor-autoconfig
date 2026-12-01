package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// B0-2 (F-12): WAL maintenance.

func walPolicy() WALPolicy {
	return WALPolicy{Interval: 10 * time.Millisecond, TruncateBytes: 1 << 20, HardLimitBytes: 256 << 20, MaxBackoff: 80 * time.Millisecond, TruncateWait: 200 * time.Millisecond}
}

func fill(t testing.TB, s *Store, rows, size int) {
	t.Helper()
	for i := 0; i < rows; i++ {
		if err := s.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO workspace_config (workspace_id, revision, schema_version, body, source, actor, created_at)
				VALUES ('w', (SELECT ifnull(max(revision), 0) + 1 FROM workspace_config WHERE workspace_id='w'), 1, json_object('b', hex(randomblob(?))), 's', 'a', 'x')`, size)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func walFile(s *Store) int64 { return fileSize(s.path + "-wal") }

func TestCommitsNeverCheckpoint(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "w.db"), Options{})
	addWorkspace(t, s, "w")
	conn, err := s.writer.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v := pragmaOn(t, conn, "wal_autocheckpoint"); v != "0" {
		t.Fatalf("writer wal_autocheckpoint=%s", v)
	}
	conn.Close()
	// Well beyond SQLite's default 1000-page autocheckpoint: the WAL keeps
	// growing because no commit checkpoints.
	fill(t, s, 600, 8192)
	if size := walFile(s); size < 8<<20 {
		t.Fatalf("WAL %d bytes: a commit checkpointed", size)
	}
	st, _ := s.WALStatus(context.Background())
	if st.Checkpoints != 0 {
		t.Fatalf("checkpoints without maintenance: %+v", st)
	}
	// One maintenance step: PASSIVE reaches the end, TRUNCATE empties it.
	s.MaintainWAL(context.Background(), walPolicy(), nil)
	st, _ = s.WALStatus(context.Background())
	if st.Level != "ok" || st.Truncates != 1 || st.WALBytes != 0 || st.LastRun.Checkpointed != st.LastRun.LogFrames {
		t.Fatalf("after maintenance: %+v", st)
	}
	if n := count(t, s.reader, `SELECT count(*) FROM workspace_config`); n != 600 {
		t.Fatalf("rows after checkpoint: %d", n)
	}
}

func TestSlowReaderBlocksCheckpointButNotWriters(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "w.db"), Options{})
	addWorkspace(t, s, "w")
	fill(t, s, 50, 4096)
	release, inside := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = s.Read(context.Background(), func(tx *sql.Tx) error {
			var n int
			if err := tx.QueryRow(`SELECT count(*) FROM workspace_config`).Scan(&n); err != nil {
				return err
			}
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	fill(t, s, 300, 8192)
	var warned []string
	policy := walPolicy()
	policy.BlockedWarn = 0
	s.MaintainWAL(context.Background(), policy, func(msg string, _ ...any) { warned = append(warned, msg) })
	st, _ := s.WALStatus(context.Background())
	// The escalation waited its bounded time for the open reader and
	// reported busy; it did not wait longer.
	if st.Level != "blocked" || st.BlockedCheckpoints != 1 || st.ActiveReads != 1 || st.OldestReadLabel != "read" || st.BlockedSince == "" ||
		st.LastTruncate == nil || !st.LastTruncate.Busy || st.TruncateBusy != 1 || st.LastTruncate.DurationMS > 1000 || len(warned) != 1 {
		t.Fatalf("blocked checkpoint not identified: %+v warnings %v", st, warned)
	}
	// Writers are not blocked by the reader or by maintenance.
	started := time.Now()
	fill(t, s, 20, 1024)
	if d := time.Since(started); d > 2*time.Second {
		t.Fatalf("writes stalled while a reader held the WAL: %v", d)
	}
	close(release)
	wg.Wait()
	s.MaintainWAL(context.Background(), policy, nil)
	st, _ = s.WALStatus(context.Background())
	if st.Level != "ok" || st.BlockedSince != "" || st.Truncates != 1 || st.ActiveReads != 0 {
		t.Fatalf("after the reader ended: %+v", st)
	}
}

func TestBackupSnapshotIsReportedAsTheBlockingReader(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedMarker(t, s, 50)
	var st WALStatus
	backupTestHook = func(stage string) {
		if stage == "pinned" {
			growBy(t, s, 2000, 2000)
			s.MaintainWAL(context.Background(), walPolicy(), nil)
			st, _ = s.WALStatus(context.Background())
		}
	}
	defer func() { backupTestHook = nil }()
	if _, _, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now()); err != nil {
		t.Fatal(err)
	}
	if st.Level != "blocked" || st.OldestReadLabel != "backup" {
		t.Fatalf("the pinned backup snapshot must be reported: %+v", st)
	}
	s.MaintainWAL(context.Background(), walPolicy(), nil)
	if st, _ = s.WALStatus(context.Background()); st.Level != "ok" || st.ActiveReads != 0 {
		t.Fatalf("after the backup: %+v", st)
	}
}

func TestCheckpointFailureBacksOffAndRecovers(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "w.db"), Options{})
	addWorkspace(t, s, "w")
	fill(t, s, 10, 1024)
	policy := walPolicy()
	if _, err := s.maintenanceDB(); err != nil {
		t.Fatal(err)
	}
	real := s.wal.maintDB
	s.wal.maintDB = nil
	s.wal.maintErr = errors.New("injected failure")
	var delays []time.Duration
	for i := 0; i < 5; i++ {
		delays = append(delays, s.MaintainWAL(context.Background(), policy, nil))
	}
	want := []time.Duration{20, 40, 80, 80, 80}
	for i := range want {
		if delays[i] != want[i]*time.Millisecond {
			t.Fatalf("backoff %v, want %v ms", delays, want)
		}
	}
	st, _ := s.WALStatus(context.Background())
	if st.Level != "failing" || st.ConsecutiveFailures != 5 || st.LastError == "" || st.LastErrorAt == "" || st.FailedCheckpoints != 5 {
		t.Fatalf("failure state: %+v", st)
	}
	s.wal.maintDB, s.wal.maintErr = real, nil
	if d := s.MaintainWAL(context.Background(), policy, nil); d != policy.Interval {
		t.Fatalf("delay after recovery: %v", d)
	}
	if st, _ = s.WALStatus(context.Background()); st.Level != "ok" || st.ConsecutiveFailures != 0 || st.LastError == "" {
		t.Fatalf("recovered state (the last error stays visible): %+v", st)
	}
}

func TestMaintenanceUnderConcurrentLoadAndStop(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "w.db"), Options{ReadConnections: 4})
	addWorkspace(t, s, "w")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.RunWALMaintenance(ctx, walPolicy(), nil); close(done) }()
	var wg sync.WaitGroup
	var reads atomic.Int64
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := s.Read(context.Background(), func(tx *sql.Tx) error {
					var n int
					return tx.QueryRow(`SELECT count(*) FROM workspace_config`).Scan(&n)
				}); err != nil {
					t.Error(err)
					return
				}
				reads.Add(1)
			}
		}()
	}
	fill(t, s, 400, 4096)
	close(stop)
	wg.Wait()
	// Another maintainer cannot start while one runs.
	second := make(chan struct{})
	go func() { s.RunWALMaintenance(context.Background(), walPolicy(), nil); close(second) }()
	select {
	case <-second:
	case <-time.After(time.Second):
		t.Fatal("a second maintainer started")
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("maintenance did not stop")
	}
	st, _ := s.WALStatus(context.Background())
	if st.Running || st.Checkpoints == 0 || st.PeakWALBytes > 16<<20 || reads.Load() == 0 {
		t.Fatalf("under load: %+v reads %d", st, reads.Load())
	}
	if n := count(t, s.reader, `SELECT count(*) FROM workspace_config`); n != 400 {
		t.Fatalf("rows: %d", n)
	}
}

// A crash with an unmaintained WAL: the copy of the files taken while the
// store is open (a power cut) recovers every committed row.
func TestUncheckpointedWALRecoversAfterCrash(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, filepath.Join(dir, "w.db"), Options{})
	addWorkspace(t, s, "w")
	fill(t, s, 200, 4096)
	crash := filepath.Join(dir, "crash")
	os.Mkdir(crash, 0o700)
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(s.path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(crash, "w.db"+suffix), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := openStore(t, filepath.Join(crash, "w.db"), Options{})
	if n := count(t, r.reader, `SELECT count(*) FROM workspace_config`); n != 200 {
		t.Fatalf("rows after crash recovery: %d", n)
	}
	if err := r.IntegrityCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestWALFilesystemFull needs MONITOR_V2_ENOSPC_DIR (CI: private 4 MiB
// tmpfs). A checkpoint that cannot grow the database file fails with
// SQLITE_FULL, is recorded, backs off, keeps every committed row, and
// succeeds once space is free.
func TestWALFilesystemFull(t *testing.T) {
	mount := os.Getenv("MONITOR_V2_ENOSPC_DIR")
	if mount == "" {
		t.Skip("isolated size-limited filesystem not provided")
	}
	dir, err := os.MkdirTemp(mount, "wal-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s, err := Open(context.Background(), filepath.Join(dir, "w.db"), Options{WriteTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addWorkspace(t, s, "w")
	fill(t, s, 40, 8192) // under 1 MiB of WAL, nothing checkpointed
	filler := filepath.Join(dir, "filler")
	f, _ := os.Create(filler)
	chunk := make([]byte, 64<<10)
	for {
		if _, err := f.Write(chunk); err != nil {
			break
		}
	}
	f.Close()
	policy := walPolicy()
	delay := s.MaintainWAL(context.Background(), policy, nil)
	st, _ := s.WALStatus(context.Background())
	if st.Level != "failing" || st.LastError == "" || delay <= policy.Interval {
		t.Fatalf("checkpoint on a full filesystem: %+v delay %v", st, delay)
	}
	if n := count(t, s.reader, `SELECT count(*) FROM workspace_config`); n != 40 {
		t.Fatalf("rows after the failed checkpoint: %d", n)
	}
	os.Remove(filler)
	s.MaintainWAL(context.Background(), policy, nil)
	if st, _ = s.WALStatus(context.Background()); st.Level != "ok" || st.ConsecutiveFailures != 0 {
		t.Fatalf("after freeing space: %+v", st)
	}
	if err := s.IntegrityCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Checkpoint starvation: readers that overlap continuously keep PASSIVE
// from ever reaching the end of the log. Above TruncateBytes the
// maintenance escalates to a TRUNCATE that waits briefly for the readers
// already open (new readers then read the database file), so the WAL stays
// bounded under constant read load.
func TestWALStaysBoundedUnderContinuousReaders(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "w.db"), Options{ReadConnections: 4})
	addWorkspace(t, s, "w")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = s.Read(context.Background(), func(tx *sql.Tx) error {
					var n int
					if err := tx.QueryRow(`SELECT count(*) FROM workspace_config`).Scan(&n); err != nil {
						return err
					}
					// Overlapping 20 ms snapshots: some reader is always open.
					time.Sleep(20 * time.Millisecond)
					return nil
				})
			}
		}()
	}
	policy := walPolicy()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.RunWALMaintenance(ctx, policy, nil); close(done) }()
	// About 20 MiB of WAL without maintenance, written at a sustained rate.
	for i := 0; i < 600; i++ {
		fill(t, s, 1, 16384)
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	<-done
	close(stop)
	wg.Wait()
	st, _ := s.WALStatus(context.Background())
	if st.PeakWALBytes > 6<<20 || st.Truncates < 2 {
		t.Fatalf("WAL not bounded under continuous readers: peak %d bytes, %+v", st.PeakWALBytes, st)
	}
}

// B0-R07: a TRUNCATE error is a failure (level failing, backoff), never ok;
// the risk sentence names the condition; recovery resets the state.
func TestTruncateFailureIsFailing(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "w.db"), Options{})
	addWorkspace(t, s, "w")
	fill(t, s, 200, 8192) // above the 1 MiB TruncateBytes of walPolicy
	walTestHook = func(mode string) error {
		if mode == "TRUNCATE" {
			return errors.New("injected truncate failure")
		}
		return nil
	}
	defer func() { walTestHook = nil }()
	policy := walPolicy()
	d1 := s.MaintainWAL(context.Background(), policy, nil)
	d2 := s.MaintainWAL(context.Background(), policy, nil)
	st, _ := s.WALStatus(context.Background())
	if st.Level != "failing" || st.ConsecutiveFailures != 2 || d1 != 20*time.Millisecond || d2 != 40*time.Millisecond ||
		!strings.Contains(st.LastError, "injected") || st.Risk == "" || st.LastTruncate == nil || st.LastTruncate.Error == "" {
		t.Fatalf("truncate failure state: %+v delays %v %v", st, d1, d2)
	}
	walTestHook = nil
	if d := s.MaintainWAL(context.Background(), policy, nil); d != policy.Interval {
		t.Fatalf("delay after recovery %v", d)
	}
	if st, _ = s.WALStatus(context.Background()); st.Level != "ok" || st.Risk != "" || st.ConsecutiveFailures != 0 {
		t.Fatalf("after recovery: %+v", st)
	}
}
