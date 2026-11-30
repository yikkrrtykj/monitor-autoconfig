package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	sqlite "modernc.org/sqlite"
)

func open(t testing.TB, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func execSQL(t testing.TB, db *sql.DB, stmt string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
		t.Fatalf("execute %q: %v", stmt, err)
	}
}

func number(t testing.TB, db *sql.DB, stmt string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var value int
	if err := db.QueryRowContext(ctx, stmt).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func initWAL(t testing.TB, path, mode string) *sql.DB {
	t.Helper()
	db := open(t, path)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var journal string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil || journal != "wal" {
		t.Fatalf("journal=%q: %v", journal, err)
	}
	execSQL(t, db, "PRAGMA synchronous="+mode)
	execSQL(t, db, "PRAGMA busy_timeout=250")
	execSQL(t, db, "PRAGMA wal_autocheckpoint=0")
	execSQL(t, db, "CREATE TABLE IF NOT EXISTS sample(id INTEGER PRIMARY KEY, payload BLOB)")
	return db
}

func TestConcurrentReadersBackupAndCheckpoint(t *testing.T) {
	for _, mode := range []string{"FULL", "NORMAL"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(dir, "source.db")
			writer := initWAL(t, source, mode)
			reader := open(t, source)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			readTx, err := reader.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer readTx.Rollback()
			var oldCount int
			stmt := "SELECT count(*) FROM sample"
			if err := readTx.QueryRowContext(ctx, stmt).Scan(&oldCount); err != nil || oldCount != 0 {
				t.Fatalf("initial=%d err=%v", oldCount, err)
			}
			var group sync.WaitGroup
			errs := make(chan error, 4)
			for worker := range 4 {
				group.Go(func() {
					for item := range 40 {
						if _, err := writer.ExecContext(ctx, "INSERT INTO sample VALUES (?, zeroblob(128))", worker*40+item); err != nil {
							errs <- err
							return
						}
					}
				})
			}
			group.Wait()
			close(errs)
			for err := range errs {
				t.Error(err)
			}
			if err := readTx.QueryRowContext(ctx, stmt).Scan(&oldCount); err != nil || oldCount != 0 {
				t.Fatalf("snapshot lost: count=%d, err=%v", oldCount, err)
			}
			if err := readTx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if got := number(t, reader, stmt); got != 160 || writer.Stats().MaxOpenConnections != 1 {
				t.Fatalf("rows=%d writer connections=%d", got, writer.Stats().MaxOpenConnections)
			}
			backupPath := filepath.Join(dir, "backup.db")
			execSQL(t, writer, "VACUUM INTO ?", backupPath)
			execSQL(t, writer, "INSERT INTO sample VALUES (999, zeroblob(128))")
			backup := open(t, backupPath)
			if got := number(t, backup, stmt); got != 160 {
				t.Fatalf("restored backup count=%d", got)
			}
			var check string
			if err := backup.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
				t.Fatalf("backup integrity=%q err=%v", check, err)
			}
			walBefore, err := os.Stat(source + "-wal")
			if err != nil || walBefore.Size() == 0 {
				t.Fatalf("WAL missing before checkpoint: %v", err)
			}
			var busy, frames, applied int
			err = writer.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &applied)
			walAfter, statErr := os.Stat(source + "-wal")
			if err != nil || busy != 0 || frames != 0 || applied != 0 || statErr != nil || walAfter.Size() != 0 {
				t.Fatalf("checkpoint busy=%d frames=%d applied=%d err=%v stat=%v", busy, frames, applied, err, statErr)
			}
		})
	}
}

func checkCode(t *testing.T, err error, code int) {
	t.Helper()
	var sqlErr *sqlite.Error
	if !errors.As(err, &sqlErr) || sqlErr.Code()&255 != code {
		t.Fatalf("expected SQLite code %d, got %v", code, err)
	}
}

func TestBusyTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.db")
	writer := initWAL(t, path, "FULL")
	contender := open(t, path)
	execSQL(t, contender, "PRAGMA busy_timeout=250")
	execSQL(t, writer, "BEGIN IMMEDIATE")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := contender.ExecContext(ctx, "INSERT INTO sample VALUES (1, X'00')")
	checkCode(t, err, 5) // SQLITE_BUSY
	if elapsed := time.Since(start); elapsed < 180*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("unexpected busy timeout: %s", elapsed)
	}
	execSQL(t, writer, "ROLLBACK")
	execSQL(t, contender, "INSERT INTO sample VALUES (1, X'00')")
}

func TestDatabaseQuotaFullKeepsCommittedRows(t *testing.T) {
	db := initWAL(t, filepath.Join(t.TempDir(), "quota.db"), "FULL")
	execSQL(t, db, "INSERT INTO sample VALUES (1, X'01')")
	pages := number(t, db, "PRAGMA page_count")
	execSQL(t, db, fmt.Sprintf("PRAGMA max_page_count=%d", pages))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := db.ExecContext(ctx, "INSERT INTO sample VALUES (2, zeroblob(1048576))")
	checkCode(t, err, 13) // SQLITE_FULL from SQLite page quota
	if got := number(t, db, "SELECT count(*) FROM sample WHERE id=1 AND payload=X'01'"); got != 1 {
		t.Fatalf("committed row changed: %d", got)
	}
	if got := number(t, db, "SELECT count(*) FROM sample WHERE id=2"); got != 0 {
		t.Fatalf("failed insert leaked: %d", got)
	}
}

func TestProcessCrashRecovery(t *testing.T) {
	const child = "phase0-crash-child"
	args := os.Args
	if len(args) >= 3 && args[len(args)-2] == child {
		mode := args[len(args)-1]
		if mode != "FULL" && mode != "NORMAL" {
			t.Fatal("invalid child mode")
		}
		if _, err := os.Stat(".phase0-crash-test"); err != nil {
			t.Fatal("child requires the test-owned directory", err)
		}
		const path = "crash.db"
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal("cannot allocate a fresh crash database", err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		db := initWAL(t, path, mode)
		execSQL(t, db, "INSERT INTO sample VALUES (1, X'01')")
		execSQL(t, db, "BEGIN IMMEDIATE")
		execSQL(t, db, "INSERT INTO sample VALUES (2, X'02')")
		os.Exit(42) // no close, deferred rollback or checkpoint
	}
	for _, mode := range []string{"FULL", "NORMAL"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "crash.db")
			if err := os.WriteFile(filepath.Join(dir, ".phase0-crash-test"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcessCrashRecovery$", "--", child, mode)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 42 {
				t.Fatalf("unclean child startup: %v %s", err, out)
			}
			wal, err := os.Stat(path + "-wal")
			if err != nil || wal.Size() == 0 {
				t.Fatalf("no uncheckpointed WAL after exit: %v", err)
			}
			db := open(t, path)
			if got := number(t, db, "SELECT count(*) FROM sample WHERE id=1 AND payload=X'01'"); got != 1 {
				t.Fatalf("committed row lost: %d", got)
			}
			if got := number(t, db, "SELECT count(*) FROM sample WHERE id=2"); got != 0 {
				t.Fatalf("uncommitted row leaked: %d", got)
			}
		})
	}
}

func BenchmarkCommit(b *testing.B) {
	for _, mode := range []string{"FULL", "NORMAL"} {
		b.Run(mode, func(b *testing.B) {
			db := initWAL(b, filepath.Join(b.TempDir(), "bench.db"), mode)
			execSQL(b, db, "PRAGMA wal_autocheckpoint=1000")
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				execSQL(b, db, "INSERT INTO sample VALUES (?, zeroblob(128))", i)
			}
		})
	}
}

func TestIsolatedFilesystemFull(t *testing.T) {
	mount := os.Getenv("MONITOR_PHASE0_ENOSPC_DIR")
	if mount == "" {
		t.Skip("isolated size-limited filesystem not provided")
	}
	dir, err := os.MkdirTemp(mount, "sqlite-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	db := initWAL(t, filepath.Join(dir, "space.db"), "FULL")
	execSQL(t, db, "INSERT INTO sample VALUES (1, X'01')")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The CI tmpfs is 4 MiB. Each transaction is bounded even if somebody
	// accidentally supplies a larger test directory.
	_, err = db.ExecContext(ctx, "INSERT INTO sample VALUES (2, zeroblob(16777216))")
	checkCode(t, err, 13)
	if got := number(t, db, "SELECT count(*) FROM sample WHERE id=1 AND payload=X'01'"); got != 1 {
		t.Fatalf("committed row changed: %d", got)
	}
	if got := number(t, db, "SELECT count(*) FROM sample WHERE id=2"); got != 0 {
		t.Fatalf("failed write persisted: %d", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := open(t, filepath.Join(dir, "space.db"))
	var integrity string
	if err := reopened.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity after ENOSPC=%q: %v", integrity, err)
	}
	if got := number(t, reopened, "SELECT count(*) FROM sample WHERE id=1 AND payload=X'01'"); got != 1 {
		t.Fatalf("committed row lost after reopen: %d", got)
	}
}
