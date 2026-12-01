package storage

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
)

func openStore(t testing.TB, path string, opts Options) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, opts)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func addWorkspace(t testing.TB, s *Store, id string) {
	t.Helper()
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES (?, ?, 'live', 'active', '2026-11-30T00:00:00Z')`, id, "ws "+id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func count(t testing.TB, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, query string, args ...any) int {
	t.Helper()
	var n int
	if err := q.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func pragmaOn(t *testing.T, conn *sql.Conn, name string) string {
	t.Helper()
	var value string
	if err := conn.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return strings.ToLower(value)
}

// Gap 1: every newly created or re-created connection carries the policy.
func TestEveryNewConnectionCarriesPolicy(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "p.db"), Options{ReadConnections: 3, ReadIdleConnections: -1})
	_, readersBefore := s.ConnectionCounts()
	for i := 0; i < 6; i++ {
		conn, err := s.Reader().Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{"foreign_keys": "1", "synchronous": "2", "query_only": "1", "journal_mode": "wal", "busy_timeout": "2000"} {
			if got := pragmaOn(t, conn, name); got != want {
				t.Fatalf("reader %d: %s=%s want %s", i, name, got, want)
			}
		}
		conn.Close()
	}
	_, readersAfter := s.ConnectionCounts()
	if readersAfter-readersBefore < 6 {
		t.Fatalf("expected a fresh verified reader per use, got %d new", readersAfter-readersBefore)
	}
	// Force the single writer to reconnect and check the new connection.
	writersBefore, _ := s.ConnectionCounts()
	s.writer.SetMaxIdleConns(0)
	s.writer.SetMaxIdleConns(1)
	conn, err := s.writer.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for name, want := range map[string]string{"foreign_keys": "1", "synchronous": "2", "query_only": "0", "journal_mode": "wal"} {
		if got := pragmaOn(t, conn, name); got != want {
			t.Fatalf("reconnected writer: %s=%s want %s", name, got, want)
		}
	}
	if writersAfter, _ := s.ConnectionCounts(); writersAfter <= writersBefore {
		t.Fatal("writer did not reconnect; test would not cover a new connection")
	}
}

func TestConnectorRejectsConnectionWithoutPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.db")
	openStore(t, path, Options{}).Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn, err := raw.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	err = conn.Raw(func(dc any) error {
		return verifyDriverConn(context.Background(), dc.(driver.Conn), roleReader, Options{}.withDefaults())
	})
	if err == nil || !strings.Contains(err.Error(), "PRAGMA") {
		t.Fatalf("a connection without policy must be rejected, got %v", err)
	}
}

func TestForeignKeysEnforced(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "fk.db"), Options{})
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
			VALUES ('missing', 'd1', 'switch', 'core', 'verified', 'active', 'x', 'now', 'now')`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("expected a foreign key failure, got %v", err)
	}
}

func TestMigrationFreshAndSchemaTooNew(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	s := openStore(t, path, Options{})
	if got := count(t, s.Reader(), "PRAGMA user_version"); got != LatestSchemaVersion() {
		t.Fatalf("user_version %d", got)
	}
	for _, table := range []string{"workspaces", "devices", "ports", "port_index_map", "links", "audit_log", "backups", "sessions"} {
		if count(t, s.Reader(), "SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", table) != 1 {
			t.Fatalf("missing table %s", table)
		}
	}
	addWorkspace(t, s, "w1")
	if _, err := s.writer.Exec(fmt.Sprintf("PRAGMA user_version=%d", LatestSchemaVersion()+1)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	newer, err := Open(context.Background(), path, Options{})
	if !apperr.Is(err, apperr.CodeSchemaTooNew) || newer == nil {
		t.Fatalf("expected schema-too-new read-only open, got %v", err)
	}
	defer newer.Close()
	if count(t, newer.Reader(), "SELECT count(*) FROM workspaces") != 1 {
		t.Fatal("reads must keep working")
	}
	err = newer.Write(context.Background(), func(tx *sql.Tx) error { return nil })
	if !apperr.Is(err, apperr.CodeSchemaTooNew) {
		t.Fatalf("writes must stop on an unknown newer schema, got %v", err)
	}
}

func TestFailedMigrationKeepsPreviousVersion(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "f.db"), Options{})
	all, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	bad := append(append([]Migration{}, all...), Migration{Version: len(all) + 1, Name: "broken",
		SQL: "CREATE TABLE half_done (x INTEGER); INSERT INTO no_such_table VALUES (1);", Checksum: "x"})
	err = applyMigrations(context.Background(), s.writer, bad, time.Now)
	if err == nil {
		t.Fatal("broken migration must fail")
	}
	if got := count(t, s.writer, "PRAGMA user_version"); got != len(all) {
		t.Fatalf("user_version advanced to %d", got)
	}
	if count(t, s.writer, "SELECT count(*) FROM sqlite_master WHERE name='half_done'") != 0 {
		t.Fatal("partial migration DDL leaked")
	}
	if count(t, s.writer, "SELECT count(*) FROM schema_migrations WHERE version=?", len(all)+1) != 0 {
		t.Fatal("failed migration was recorded")
	}
	// Tampering with an applied migration is detected.
	tampered := append([]Migration{}, all...)
	tampered[0].Checksum = "different"
	if err := applyMigrations(context.Background(), s.writer, tampered, time.Now); !apperr.Is(err, apperr.CodeIntegrity) {
		t.Fatalf("checksum mismatch must be reported, got %v", err)
	}
}

// Gap 7: the single writer serialises real concurrent transactions.
func TestSingleWriterSerialisesConcurrentTransactions(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "w.db"), Options{WriteTimeout: 20 * time.Second})
	addWorkspace(t, s, "w1")
	if err := s.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO source_watermarks (workspace_id, source, collected_at, status) VALUES ('w1', 'icmp', '0', 'ok')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var inside, maxInside atomic.Int32
	const workers = 24
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.Write(context.Background(), func(tx *sql.Tx) error {
				n := inside.Add(1)
				defer inside.Add(-1)
				for {
					m := maxInside.Load()
					if n <= m || maxInside.CompareAndSwap(m, n) {
						break
					}
				}
				var v string
				if err := tx.QueryRow(`SELECT collected_at FROM source_watermarks WHERE workspace_id='w1' AND source='icmp'`).Scan(&v); err != nil {
					return err
				}
				var current int
				fmt.Sscan(v, &current)
				time.Sleep(2 * time.Millisecond) // widen the lost-update window
				_, err := tx.Exec(`UPDATE source_watermarks SET collected_at=? WHERE workspace_id='w1' AND source='icmp'`, fmt.Sprint(current+1))
				return err
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if maxInside.Load() != 1 {
		t.Fatalf("observed %d concurrent write transactions", maxInside.Load())
	}
	var final string
	s.Reader().QueryRow(`SELECT collected_at FROM source_watermarks WHERE workspace_id='w1'`).Scan(&final)
	if final != fmt.Sprint(workers) {
		t.Fatalf("lost updates: counter=%s want %d", final, workers)
	}
}

// Gap 5: concurrent readers during writes see consistent snapshots only.
func TestConcurrentReadsDuringWritesSeeConsistentSnapshots(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "r.db"), Options{ReadConnections: 4})
	addWorkspace(t, s, "w1")
	const batch = 10
	stop := make(chan struct{})
	var committed atomic.Int64
	var writeErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for seq := 0; ; seq++ {
			select {
			case <-stop:
				return
			default:
			}
			err := s.Write(context.Background(), func(tx *sql.Tx) error {
				for i := 0; i < batch; i++ {
					if _, err := tx.Exec(`INSERT INTO inventory_events (workspace_id, seq, at, kind, subject_id, detail) VALUES ('w1', ?, 'now', 'test', 's', '{}')`, seq*batch+i+1); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				writeErr = err
				return
			}
			committed.Add(batch)
		}
	}()
	readErrs := make(chan error, 4)
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			last := 0
			for i := 0; i < 150; i++ {
				err := s.Read(context.Background(), func(tx *sql.Tx) error {
					var first, second int
					if err := tx.QueryRow(`SELECT count(*) FROM inventory_events`).Scan(&first); err != nil {
						return err
					}
					time.Sleep(200 * time.Microsecond)
					if err := tx.QueryRow(`SELECT count(*) FROM inventory_events`).Scan(&second); err != nil {
						return err
					}
					if first != second {
						return fmt.Errorf("snapshot changed inside a read transaction: %d -> %d", first, second)
					}
					if first%batch != 0 {
						return fmt.Errorf("read observed a partial transaction: %d rows", first)
					}
					if first < last {
						return fmt.Errorf("visible rows went backwards: %d -> %d", last, first)
					}
					last = first
					return nil
				})
				if err != nil {
					readErrs <- err
					return
				}
			}
		}()
	}
	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()
	close(readErrs)
	for err := range readErrs {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if committed.Load() < 10*batch {
		t.Fatalf("too few writes to exercise concurrency: %d", committed.Load())
	}
}

func TestBusyTimeoutIsBoundedForAnExternalWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.db")
	s := openStore(t, path, Options{BusyTimeout: 200 * time.Millisecond})
	addWorkspace(t, s, "w1")
	external, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(200)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	hold := make(chan struct{})
	held := make(chan struct{})
	go s.Write(context.Background(), func(tx *sql.Tx) error {
		close(held)
		<-hold
		return nil
	})
	<-held
	start := time.Now()
	_, err = external.Begin()
	elapsed := time.Since(start)
	close(hold)
	if SQLiteCode(err) != CodeBusy {
		t.Fatalf("expected SQLITE_BUSY, got %v", err)
	}
	if elapsed < 150*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("busy wait not bounded by busy_timeout: %s", elapsed)
	}
}

func TestCancelledWriteCommitsNothingAndReleasesWriter(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "c.db"), Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES ('x', 'x', 'live', 'active', 'now')`)
		return err
	})
	if !apperr.Is(err, apperr.CodeUnavailable) {
		t.Fatalf("cancelled write should be Unavailable, got %v", err)
	}
	addWorkspace(t, s, "after") // the writer must be free again
	if count(t, s.Reader(), "SELECT count(*) FROM workspaces WHERE id='x'") != 0 {
		t.Fatal("cancelled write committed")
	}
}

func TestCloseReleasesFileDescriptors(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses /proc/self/fd")
	}
	fds := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	before := fds()
	for i := 0; i < 5; i++ {
		s, err := Open(context.Background(), filepath.Join(t.TempDir(), "fd.db"), Options{})
		if err != nil {
			t.Fatal(err)
		}
		s.Reader().QueryRow("SELECT 1").Scan(new(int))
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if after := fds(); after > before+1 {
		t.Fatalf("file descriptors leaked: %d -> %d", before, after)
	}
}

func TestCheckpointTruncatesWAL(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "k.db"), Options{})
	for i := 0; i < 20; i++ {
		addWorkspace(t, s, fmt.Sprintf("w%d", i))
	}
	before, _ := s.Stats(context.Background())
	if before.WALBytes == 0 {
		t.Fatal("expected WAL content before checkpoint")
	}
	result, err := s.Checkpoint(context.Background(), "TRUNCATE")
	if err != nil || result.Busy {
		t.Fatalf("checkpoint: %+v %v", result, err)
	}
	after, _ := s.Stats(context.Background())
	if after.WALBytes != 0 {
		t.Fatalf("WAL not truncated: %d bytes", after.WALBytes)
	}
	if err := s.IntegrityCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// --- Gap 2 and 3: real uncommitted WAL frames across a SIGKILL ---

const crashChildEnv = "MONITOR_V2_CRASH_CHILD"

func TestCrashChild(t *testing.T) {
	spec := os.Getenv(crashChildEnv)
	if spec == "" {
		t.Skip("helper process for TestKilledWriterRecoversWithoutUncommittedFrames")
	}
	dbPath, marker, _ := strings.Cut(spec, "|")
	s, err := Open(context.Background(), dbPath, Options{WriteTimeout: time.Minute})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	ctx := context.Background()
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		os.Exit(4)
	}
	// Small cache and no auto-checkpoint force an open transaction to spill
	// dirty pages into the WAL before it commits.
	for _, stmt := range []string{"PRAGMA wal_autocheckpoint=0", "PRAGMA cache_size=2",
		`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES ('w1', 'committed', 'live', 'active', 'now')`} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(5)
		}
	}
	for i := 1; i <= 50; i++ {
		if _, err := conn.ExecContext(ctx, `INSERT INTO inventory_events (workspace_id, seq, at, kind, subject_id, detail) VALUES ('w1', ?, 'now', 'committed', 's', '{}')`, i); err != nil {
			os.Exit(6)
		}
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		os.Exit(7)
	}
	payload := strings.Repeat("u", 2000)
	for i := 51; i <= 2050; i++ {
		if _, err := conn.ExecContext(ctx, `INSERT INTO inventory_events (workspace_id, seq, at, kind, subject_id, detail) VALUES ('w1', ?, 'now', 'uncommitted', ?, '{}')`, i, payload); err != nil {
			os.Exit(8)
		}
	}
	if err := os.WriteFile(marker, []byte("ready"), 0o600); err != nil {
		os.Exit(9)
	}
	time.Sleep(time.Minute) // the parent kills us with SIGKILL
	os.Exit(10)
}

// walFrames parses the WAL and returns (frames after the last commit frame,
// total valid frames) for frames whose salts match the header.
func walFrames(t *testing.T, path string) (uncommitted, total int) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read WAL: %v", err)
	}
	if len(raw) < 32 {
		t.Fatalf("WAL too short: %d bytes", len(raw))
	}
	pageSize := int(binary.BigEndian.Uint32(raw[8:12]))
	salt1, salt2 := binary.BigEndian.Uint32(raw[16:20]), binary.BigEndian.Uint32(raw[20:24])
	lastCommit := 0
	for off := 32; off+24+pageSize <= len(raw); off += 24 + pageSize {
		header := raw[off : off+24]
		if binary.BigEndian.Uint32(header[8:12]) != salt1 || binary.BigEndian.Uint32(header[12:16]) != salt2 {
			break
		}
		total++
		if binary.BigEndian.Uint32(header[4:8]) != 0 {
			lastCommit = total
		}
	}
	return total - lastCommit, total
}

func TestKilledWriterRecoversWithoutUncommittedFrames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGKILL semantics")
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "crash.db")
	marker := filepath.Join(dir, "ready")
	openStore(t, dbPath, Options{}).Close() // create schema first
	cmd := exec.Command(os.Args[0], "-test.run", "^TestCrashChild$", "-test.timeout", "2m")
	cmd.Env = append(os.Environ(), crashChildEnv+"="+dbPath+"|"+marker)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatal("child never reached the open transaction")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("child must die from SIGKILL, got %v", err)
	}
	// Precondition: the crash really left uncommitted frames in the WAL.
	uncommitted, total := walFrames(t, dbPath+"-wal")
	if uncommitted == 0 {
		t.Fatalf("no uncommitted WAL frames (total %d); the test would not exercise recovery", total)
	}
	t.Logf("WAL before recovery: %d valid frames, %d after the last commit", total, uncommitted)

	s := openStore(t, dbPath, Options{})
	if err := s.IntegrityCheck(context.Background()); err != nil {
		t.Fatalf("integrity after recovery: %v", err)
	}
	if got := count(t, s.Reader(), "SELECT count(*) FROM inventory_events WHERE kind='committed'"); got != 50 {
		t.Fatalf("committed rows after recovery: %d", got)
	}
	if got := count(t, s.Reader(), "SELECT count(*) FROM inventory_events WHERE kind='uncommitted'"); got != 0 {
		t.Fatalf("uncommitted rows visible after recovery: %d", got)
	}
	if count(t, s.Reader(), "SELECT count(*) FROM workspaces WHERE id='w1' AND name='committed'") != 1 {
		t.Fatal("committed workspace lost")
	}
	addWorkspace(t, s, "after-crash") // writable again
}

// --- Gap 4: backup, authenticated restore and use as primary ---

func keyring(t *testing.T, dir string, revoked ...string) *backupkey.Keyring {
	t.Helper()
	k, err := backupkey.Open(dir, "k1", revoked)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func seedBusiness(t *testing.T, s *Store) {
	t.Helper()
	addWorkspace(t, s, "w1")
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at) VALUES ('w1', 'dev-core', 'switch', 'core', 'verified', 'active', 'core', 'now', 'now')`,
			`INSERT INTO device_evidence (workspace_id, device_id, kind, scope, value, confidence, source, valid_from) VALUES ('w1', 'dev-core', 'serial', 'cisco', 'FOC0001', 'strong', 'snmp', 'now')`,
			`INSERT INTO ports (workspace_id, device_id, id, name_key, display_name, kind, state, created_at, updated_at) VALUES ('w1', 'dev-core', 'port-1', 'gigabitethernet1/0/1', 'Gi1/0/1', 'physical', 'present', 'now', 'now')`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBackupRestoreAsPrimary(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedBusiness(t, s)
	manifest, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if count(t, s.Reader(), "SELECT count(*) FROM backups WHERE id=? AND db_sha256=?", manifest.ID, manifest.DBSHA256) != 1 {
		t.Fatal("verified backup not registered")
	}
	// Writes after the backup must not appear in the restored copy.
	addWorkspace(t, s, "after-backup")

	// Only ciphertext is kept: no plaintext SQLite file or header remains.
	entries, _ := os.ReadDir(backupDir)
	for _, e := range entries {
		raw, _ := os.ReadFile(filepath.Join(backupDir, e.Name()))
		if strings.HasPrefix(string(raw), "SQLite format 3") || strings.HasSuffix(e.Name(), ".db") {
			t.Fatalf("plaintext database left in backup: %s", e.Name())
		}
		if strings.Contains(string(raw), "FOC0001") {
			t.Fatalf("business value readable in backup file %s", e.Name())
		}
	}
	target := filepath.Join(dir, "restore", "monitor.db")
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	restored := openStore(t, target, Options{})
	if err := restored.IntegrityCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	if count(t, restored.Reader(), "SELECT count(*) FROM device_evidence WHERE device_id='dev-core' AND value='FOC0001' AND valid_to IS NULL") != 1 ||
		count(t, restored.Reader(), "SELECT count(*) FROM ports WHERE id='port-1' AND device_id='dev-core'") != 1 {
		t.Fatal("restored copy lost business records")
	}
	if count(t, restored.Reader(), "SELECT count(*) FROM workspaces WHERE id='after-backup'") != 0 {
		t.Fatal("restored copy is not point-in-time")
	}
	addWorkspace(t, restored, "promoted-write") // usable as a primary store
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); !apperr.Is(err, apperr.CodeConflict) {
		t.Fatalf("restore must refuse an existing target, got %v", err)
	}
}

func TestRestoreRejectsTamperingAndUntrustedKeys(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedBusiness(t, s)
	_, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	copyBackup := func(name string) string {
		out := filepath.Join(dir, name)
		os.Mkdir(out, 0o700)
		for _, f := range []string{"monitor.db.enc", "manifest.json", "manifest.hmac", "SHA256SUMS"} {
			raw, err := os.ReadFile(filepath.Join(backupDir, f))
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(out, f), raw, 0o600)
		}
		return out
	}
	// Manifest edited and its SHA256SUMS recomputed: authentication fails.
	edited := copyBackup("edited")
	manifestPath := filepath.Join(edited, "manifest.json")
	raw, _ := os.ReadFile(manifestPath)
	os.WriteFile(manifestPath, []byte(strings.Replace(string(raw), `"scope": "instance"`, `"scope": "instance" `, 1)), 0o600)
	if _, err := VerifyBackup(context.Background(), edited, keys, 0, ""); !apperr.Is(err, apperr.CodeIntegrity) {
		t.Fatalf("edited manifest accepted: %v", err)
	}
	// Database bytes changed: hash mismatch.
	corrupt := copyBackup("corrupt")
	dbPath := filepath.Join(corrupt, "monitor.db.enc")
	data, _ := os.ReadFile(dbPath)
	data[len(data)-10] ^= 0xff
	os.WriteFile(dbPath, data, 0o600)
	if _, err := RestoreIsolated(context.Background(), corrupt, filepath.Join(dir, "x.db"), keys, 0, "", nil); !apperr.Is(err, apperr.CodeIntegrity) {
		t.Fatalf("corrupt database accepted: %v", err)
	}
	// Another instance's key cannot authenticate this backup.
	other := keyring(t, filepath.Join(dir, "other-keys"))
	if _, err := VerifyBackup(context.Background(), backupDir, other, 0, ""); !apperr.Is(err, apperr.CodeIntegrity) {
		t.Fatalf("foreign key accepted: %v", err)
	}
	// After rotating to k2 and revoking k1, k1 backups are refused.
	rotated, err := backupkey.Open(filepath.Join(dir, "keys"), "k2", []string{"k1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBackup(context.Background(), backupDir, rotated, 0, ""); !apperr.Is(err, apperr.CodeIntegrity) {
		t.Fatalf("revoked key accepted: %v", err)
	}
	// Rotation without revocation keeps old backups verifiable.
	kept, _ := backupkey.Open(filepath.Join(dir, "keys"), "k2", nil)
	if _, err := VerifyBackup(context.Background(), backupDir, kept, 0, ""); err != nil {
		t.Fatalf("rotated but unrevoked key must still verify: %v", err)
	}
}

// --- Gap 6: real disk full ---

func TestQuotaFullKeepsCommittedRowsAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	s := openStore(t, path, Options{})
	addWorkspace(t, s, "kept")
	pages := count(t, s.writer, "PRAGMA page_count")
	if _, err := s.writer.Exec(fmt.Sprintf("PRAGMA max_page_count=%d", pages+1)); err != nil {
		t.Fatal(err)
	}
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO workspace_config (workspace_id, revision, schema_version, body, source, actor, created_at) VALUES ('kept', 1, 1, json_object('blob', hex(randomblob(1048576))), 's', 'a', 'now')`)
		return err
	})
	if SQLiteCode(errors.Unwrap(err)) != CodeFull && SQLiteCode(err) != CodeFull {
		t.Fatalf("expected SQLITE_FULL, got %v", err)
	}
	s.Close()
	reopened := openStore(t, path, Options{})
	if err := reopened.IntegrityCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	if count(t, reopened.Reader(), "SELECT count(*) FROM workspaces WHERE id='kept'") != 1 ||
		count(t, reopened.Reader(), "SELECT count(*) FROM workspace_config") != 0 {
		t.Fatal("committed state changed after SQLITE_FULL")
	}
}

// TestFilesystemFull needs MONITOR_V2_ENOSPC_DIR on a small dedicated
// filesystem (CI mounts a private 4 MiB tmpfs). CI asserts it PASSes, not skips.
func TestFilesystemFull(t *testing.T) {
	mount := os.Getenv("MONITOR_V2_ENOSPC_DIR")
	if mount == "" {
		t.Skip("isolated size-limited filesystem not provided")
	}
	dir, err := os.MkdirTemp(mount, "v2-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "full.db")
	s, err := Open(context.Background(), path, Options{WriteTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	addWorkspace(t, s, "kept")
	err = s.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO workspace_config (workspace_id, revision, schema_version, body, source, actor, created_at) VALUES ('kept', 1, 1, json_object('blob', hex(randomblob(8388608))), 's', 'a', 'now')`)
		return err
	})
	if err == nil || SQLiteCode(errors.Unwrap(err)) != CodeFull && SQLiteCode(err) != CodeFull {
		t.Fatalf("expected SQLITE_FULL from the full filesystem, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Logf("close after ENOSPC: %v", err)
	}
	reopened, err := Open(context.Background(), path, Options{})
	if err != nil {
		t.Fatalf("reopen after ENOSPC: %v", err)
	}
	defer reopened.Close()
	if err := reopened.IntegrityCheck(context.Background()); err != nil {
		t.Fatalf("integrity after ENOSPC: %v", err)
	}
	if count(t, reopened.Reader(), "SELECT count(*) FROM workspaces WHERE id='kept'") != 1 {
		t.Fatal("committed row lost after ENOSPC")
	}
}

// Gap 8: FULL and NORMAL are compared for throughput only; a process crash
// cannot prove power-loss durability for either (RELEASE-GATES: UNVERIFIED).
func BenchmarkCommit(b *testing.B) {
	for _, mode := range []string{"FULL", "NORMAL"} {
		b.Run(mode, func(b *testing.B) {
			s := openStore(b, filepath.Join(b.TempDir(), "bench.db"), Options{Synchronous: mode})
			addWorkspace(b, s, "w1")
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := s.Write(context.Background(), func(tx *sql.Tx) error {
					_, err := tx.Exec(`INSERT INTO inventory_events (workspace_id, seq, at, kind, subject_id, detail) VALUES ('w1', ?, 'now', 'bench', 's', '{}')`, i+1)
					return err
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestNormalModeIsAppliedPerConnection(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "n.db"), Options{Synchronous: "NORMAL", ReadIdleConnections: -1})
	conn, err := s.Reader().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := pragmaOn(t, conn, "synchronous"); got != "1" {
		t.Fatalf("synchronous=%s", got)
	}
	if _, err := Open(context.Background(), filepath.Join(t.TempDir(), "o.db"), Options{Synchronous: "OFF"}); err == nil {
		t.Fatal("synchronous=OFF must be rejected")
	}
}

func TestEncryptionDetectsTamperTruncationAndSplicing(t *testing.T) {
	data := make([]byte, 3*encChunk+123)
	for i := range data {
		data[i] = byte(i * 7)
	}
	key := make([]byte, 32)
	var buf bytes.Buffer
	if err := encryptBytes(&buf, data, "backup-a", key); err != nil {
		t.Fatal(err)
	}
	sealed := buf.Bytes()
	got, err := decryptBytes(bytes.NewReader(sealed), "backup-a", key, int64(len(data)))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("round trip: %v", err)
	}
	if _, err := decryptBytes(bytes.NewReader(sealed), "backup-a", key, int64(len(data))-1); err == nil {
		t.Fatal("output larger than the limit accepted")
	}
	chunkEnd := func(n int) int {
		pos := len(encMagic)
		for i := 0; i < n; i++ {
			pos += 4 + int(binary.BigEndian.Uint32(sealed[pos:]))
		}
		return pos
	}
	cases := map[string]func() ([]byte, string, []byte){
		"bit flip":        func() ([]byte, string, []byte) { b := bytes.Clone(sealed); b[100] ^= 1; return b, "backup-a", key },
		"truncated":       func() ([]byte, string, []byte) { return sealed[:len(sealed)-200], "backup-a", key },
		"drop last chunk": func() ([]byte, string, []byte) { return sealed[:chunkEnd(3)], "backup-a", key },
		"swap chunks": func() ([]byte, string, []byte) {
			a, b, c := chunkEnd(0), chunkEnd(1), chunkEnd(2)
			out := append(bytes.Clone(sealed[:a]), sealed[b:c]...)
			out = append(out, sealed[a:b]...)
			return append(out, sealed[c:]...), "backup-a", key
		},
		"duplicate chunk": func() ([]byte, string, []byte) {
			a, b := chunkEnd(0), chunkEnd(1)
			out := append(bytes.Clone(sealed[:b]), sealed[a:b]...)
			return append(out, sealed[b:]...), "backup-a", key
		},
		"trailing garbage": func() ([]byte, string, []byte) { return append(bytes.Clone(sealed), 1, 2, 3), "backup-a", key },
		"magic only":       func() ([]byte, string, []byte) { return []byte(encMagic), "backup-a", key },
		"other backup id":  func() ([]byte, string, []byte) { return sealed, "backup-b", key },
		"wrong key":        func() ([]byte, string, []byte) { k := make([]byte, 32); k[0] = 1; return sealed, "backup-a", k },
	}
	for name, mk := range cases {
		raw, id, k := mk()
		if out, err := decryptBytes(bytes.NewReader(raw), id, k, int64(len(data))); err == nil || out != nil {
			t.Errorf("%s: accepted (or returned partial plaintext)", name)
		}
	}
}

// --- F-04: no plaintext database ever reaches the file system ---

const plaintextMarker = "F04-PLAINTEXT-MARKER-7f3c"

func seedMarker(t testing.TB, s *Store, rows int) {
	t.Helper()
	addWorkspace(t, s, "w1")
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		for i := 0; i < rows; i++ {
			if _, err := tx.Exec(`INSERT INTO inventory_events (workspace_id, seq, at, kind, subject_id, detail) VALUES ('w1', ?, 'now', 'marker', ?, '{}')`,
				i+1, plaintextMarker+strings.Repeat("x", 200)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// scanPlaintext reports files under root that contain a SQLite header or the
// seeded marker in clear.
func scanPlaintext(t testing.TB, root string) []string {
	t.Helper()
	var found []string
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err == nil && (bytes.Contains(raw, []byte("SQLite format 3")) || bytes.Contains(raw, []byte(plaintextMarker))) {
			found = append(found, path)
		}
		return nil
	})
	return found
}

func TestBackupWritesNoPlaintextAndSurvivesConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedMarker(t, s, 2000)
	stop := make(chan struct{})
	done := make(chan int)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				done <- n
				return
			default:
			}
			if s.Write(context.Background(), func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO inventory_events (workspace_id, seq, at, kind, subject_id, detail) VALUES ('w1', ?, 'now', 'concurrent', 's', '{}')`, 100000+n)
				return err
			}) == nil {
				n++
			}
		}
	}()
	commitsBefore, _ := s.WriteCounts()
	manifest, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	close(stop)
	written := <-done
	if err != nil {
		t.Fatal(err)
	}
	if written == 0 {
		t.Fatal("no concurrent writes happened during the backup")
	}
	if commitsAfter, _ := s.WriteCounts(); commitsAfter <= commitsBefore {
		t.Fatal("writes did not proceed during the backup")
	}
	if found := scanPlaintext(t, filepath.Join(dir, "backups")); len(found) != 0 {
		t.Fatalf("plaintext in backup tree: %v", found)
	}
	entries, _ := os.ReadDir(backupDir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		info, _ := e.Info()
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s has mode %v", e.Name(), info.Mode().Perm())
		}
	}
	if strings.Join(names, ",") != "SHA256SUMS,manifest.hmac,manifest.json,monitor.db.enc" {
		t.Fatalf("unexpected backup files: %v", names)
	}
	target := filepath.Join(dir, "restored", "monitor.db")
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	restored := openStore(t, target, Options{})
	if err := restored.IntegrityCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := count(t, restored.Reader(), "SELECT count(*) FROM inventory_events WHERE kind='marker'"); got != 2000 {
		t.Fatalf("restored marker rows %d", got)
	}
	concurrent := count(t, restored.Reader(), "SELECT count(*) FROM inventory_events WHERE kind='concurrent'")
	if concurrent > written {
		t.Fatalf("restored copy has %d concurrent rows, only %d were written", concurrent, written)
	}
	if manifest.PlainBytes <= 0 || manifest.Encryption != encryptionScheme {
		t.Fatalf("manifest: %+v", manifest)
	}
}

func TestDatabasesLargerThanTheDeepCheckBoundAreStillBackedUp(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{MaxBackupBytes: 64 << 10})
	seedMarker(t, s, 1000)
	if dbSize(t, s) <= 64<<10 {
		t.Fatal("database must exceed the bound for this test")
	}
	// Creation streams: no memory proportional to the size, so a database
	// above backup_max_bytes never loses the ability to be backed up.
	_, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatalf("backup of a database above the deep-check bound: %v", err)
	}
	// The in-memory deep check is bounded and refuses with an explanation.
	if _, err := VerifyBackup(context.Background(), backupDir, keys, 64<<10, ""); !apperr.Is(err, apperr.CodeUnavailable) ||
		!strings.Contains(err.Error(), "in-memory deep check") {
		t.Fatalf("deep check above the bound must be refused: %v", err)
	}
	// Streaming verification and restore (checked as a database on disk)
	// still work.
	if _, err := verifyStreaming(backupDir, keys); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreIsolated(context.Background(), backupDir, filepath.Join(dir, "restored.db"), keys, 64<<10, "", nil); err != nil {
		t.Fatalf("restore above the deep-check bound: %v", err)
	}
}

const backupChildEnv = "MONITOR_V2_BACKUP_CHILD"

func TestBackupKillChild(t *testing.T) {
	spec := os.Getenv(backupChildEnv)
	if spec == "" {
		t.Skip("helper process for TestSigkillDuringBackupLeavesNoPlaintext")
	}
	parts := strings.Split(spec, "|")
	if len(parts) != 4 {
		os.Exit(2)
	}
	dbPath, root, ready, keyDir := parts[0], parts[1], parts[2], parts[3]
	s, err := Open(context.Background(), dbPath, Options{WriteTimeout: time.Minute})
	if err != nil {
		os.Exit(3)
	}
	keys, err := backupkey.Open(keyDir, "k1", nil)
	if err != nil {
		os.Exit(4)
	}
	os.WriteFile(ready, []byte("ready"), 0o600)
	for {
		if _, _, err := s.Backup(context.Background(), root, keys, time.Now()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(5)
		}
	}
}

func TestSigkillDuringBackupLeavesNoPlaintext(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGKILL semantics")
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")
	root := filepath.Join(dir, "backups")
	keyDir := filepath.Join(dir, "keys")
	keys := keyring(t, keyDir)
	s := openStore(t, dbPath, Options{})
	seedMarker(t, s, 8000) // ~2 MB so a kill can land inside each backup phase
	// Calibrate kill points to this machine (the race detector slows backups
	// several-fold): spread them from start-up to well past one backup.
	started := time.Now()
	if _, _, err := s.Backup(context.Background(), filepath.Join(dir, "calibration"), keys, time.Now()); err != nil {
		t.Fatal(err)
	}
	one := time.Since(started)
	s.Close()
	for round := 0; round < 12; round++ {
		ready := filepath.Join(dir, fmt.Sprintf("ready-%d", round))
		cmd := exec.Command(os.Args[0], "-test.run", "^TestBackupKillChild$", "-test.timeout", "2m")
		cmd.Env = append(os.Environ(), backupChildEnv+"="+dbPath+"|"+root+"|"+ready+"|"+keyDir)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			if time.Now().After(deadline) {
				cmd.Process.Kill()
				t.Fatal("child never started")
			}
			time.Sleep(5 * time.Millisecond)
		}
		// Child start-up includes opening the store; the last rounds land
		// after a full backup so completed backups are exercised too.
		time.Sleep(20*time.Millisecond + one*time.Duration(round)*3/11)
		cmd.Process.Signal(syscall.SIGKILL)
		err := cmd.Wait()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("round %d: child must die from SIGKILL, got %v", round, err)
		}
		if found := scanPlaintext(t, root); len(found) != 0 {
			t.Fatalf("round %d: plaintext after SIGKILL: %v", round, found)
		}
	}
	// Restart: incomplete backups are removed, every remaining one verifies.
	removed, err := CleanupIncompleteBackups(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	entries := backupEntries(t, root)
	if len(entries) == 0 {
		t.Fatal("no backup ever completed; the kill points were too early to test anything")
	}
	for _, name := range entries {
		if strings.HasPrefix(name, stagingPrefix) {
			t.Fatalf("staging directory %s survived cleanup", name)
		}
		if _, err := VerifyBackup(context.Background(), filepath.Join(root, name), keys, 0, ""); err != nil {
			t.Fatalf("remaining backup %s does not verify: %v", name, err)
		}
	}
	t.Logf("12 kills: %d complete backups verified, %d incomplete removed", len(entries), len(removed))
}

func TestRestoreAndCleanupRefuseUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedBusiness(t, s)
	_, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dir, "victim")
	os.WriteFile(victim, []byte("keep"), 0o600)
	target := filepath.Join(dir, "restore", "monitor.db")
	os.MkdirAll(filepath.Dir(target), 0o700)
	// A planted symlink at the target is refused; a planted link at the old
	// fixed temporary name is irrelevant (temporary names are random and
	// created with O_EXCL, which never follows a link).
	if err := os.Symlink(victim, target); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); !apperr.Is(err, apperr.CodeConflict) {
		t.Fatalf("symlink at the restore target must be refused, got %v", err)
	}
	os.Remove(target)
	if err := os.Symlink(victim, target+".restoring"); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); err != nil {
		t.Fatalf("restore with an unrelated planted link: %v", err)
	}
	if raw, _ := os.ReadFile(victim); string(raw) != "keep" {
		t.Fatal("symlink target was modified")
	}
	if info, err := os.Lstat(target); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("restore target must be a regular file: %v %v", info, err)
	}
	if _, err := RestoreIsolated(context.Background(), backupDir, s.Path(), keys, 0, "", nil); !apperr.Is(err, apperr.CodeConflict) {
		t.Fatalf("restore onto the live database must be refused, got %v", err)
	}
	// Residue of the pre-remediation design and an interrupted backup are removed.
	legacy := filepath.Join(dir, "backups", "20260101T000000Z-deadbeef")
	os.MkdirAll(legacy, 0o700)
	os.WriteFile(filepath.Join(legacy, ".plain.db"), []byte("SQLite format 3\x00"), 0o644)
	os.WriteFile(filepath.Join(legacy, ".verify-1.db"), []byte("SQLite format 3\x00"), 0o600)
	os.WriteFile(filepath.Join(legacy, "monitor.db.enc"), []byte("partial"), 0o600)
	removed, err := CleanupIncompleteBackups(context.Background(), filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) || len(removed) != 3 {
		t.Fatalf("incomplete backup not removed: %v %v", removed, err)
	}
	if _, err := os.Stat(backupDir); err != nil {
		t.Fatal("cleanup removed a complete backup")
	}
}

// TestBackupFilesystemFull runs a backup whose ciphertext cannot fit on the
// small dedicated filesystem in MONITOR_V2_ENOSPC_DIR (CI asserts PASS).
func TestBackupFilesystemFull(t *testing.T) {
	mount := os.Getenv("MONITOR_V2_ENOSPC_DIR")
	if mount == "" {
		t.Skip("isolated size-limited filesystem not provided")
	}
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedMarker(t, s, 24000) // ~6 MB, larger than the 4 MiB filesystem
	root, err := os.MkdirTemp(mount, "backups-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	_, _, err = s.Backup(context.Background(), root, keys, time.Now())
	if err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Fatalf("expected ENOSPC from the full filesystem, got %v", err)
	}
	// Only the backup directory lock file may remain (it is the lock).
	if got := backupEntries(t, root); len(got) != 0 {
		t.Fatalf("failed backup left %v", got)
	}
	if found := scanPlaintext(t, mount); len(found) != 0 {
		t.Fatalf("plaintext on the full filesystem: %v", found)
	}
	if err := s.IntegrityCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	addWorkspace(t, s, "after-enospc")
}

// backupEntries lists backup and staging directories (not the lock file).
func backupEntries(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.Name() != backupLockName {
			out = append(out, e.Name())
		}
	}
	return out
}
