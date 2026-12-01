package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/flock"
)

func dbSize(t *testing.T, s *Store) int64 {
	t.Helper()
	var pages, size int64
	s.Reader().QueryRow("PRAGMA page_count").Scan(&pages)
	s.Reader().QueryRow("PRAGMA page_size").Scan(&size)
	return pages * size
}

func growBy(t *testing.T, s *Store, start, rows int) {
	t.Helper()
	err := s.Write(context.Background(), func(tx *sql.Tx) error {
		for i := 0; i < rows; i++ {
			if _, err := tx.Exec(`INSERT INTO inventory_events (workspace_id, seq, at, kind, subject_id, detail) VALUES ('w1', ?, 'now', 'growth', ?, '{}')`,
				start+i, strings.Repeat("g", 2000)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// F-04: the size check and the copy share one pinned read snapshot. The
// database grows far beyond the bound between the check and the copy (from
// another connection); the copy still equals the checked size, so no
// allocation beyond the bound happens, and the backup holds exactly the
// snapshot (the growth is absent).
func TestBackupCopyIsBoundedByThePinnedSnapshot(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedMarker(t, s, 200)
	before := dbSize(t, s)
	s.opts.MaxBackupBytes = before + 64<<10 // little headroom
	grew := false
	backupTestHook = func(stage string) {
		if stage == "pinned" && !grew {
			grew = true
			growBy(t, s, 100000, 2000) // ~4 MB, far past the bound
		}
	}
	defer func() { backupTestHook = nil }()
	m, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatalf("backup of the pinned snapshot must succeed: %v", err)
	}
	if !grew || dbSize(t, s) <= s.opts.MaxBackupBytes {
		t.Fatal("test did not grow the live database beyond the bound")
	}
	if m.PlainBytes != before || m.PlainBytes > s.opts.MaxBackupBytes {
		t.Fatalf("copied %d bytes; pinned snapshot was %d, bound %d", m.PlainBytes, before, s.opts.MaxBackupBytes)
	}
	target := filepath.Join(dir, "restored.db")
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, ""); err != nil {
		t.Fatal(err)
	}
	restored := openStore(t, target, Options{})
	var growth int
	restored.Reader().QueryRow(`SELECT count(*) FROM inventory_events WHERE kind='growth'`).Scan(&growth)
	if growth != 0 {
		t.Fatalf("backup is not the pinned snapshot: %d rows written after the check", growth)
	}
	// A database already over the bound is refused before any copy.
	s.opts.MaxBackupBytes = dbSize(t, s) - 1
	copied := false
	backupTestHook = func(stage string) { copied = copied || stage == "pinned" }
	if _, _, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now()); !apperr.Is(err, apperr.CodeUnavailable) || copied {
		t.Fatalf("over-bound database must be refused before copying: copied=%v err=%v", copied, err)
	}
}

const pauseChildEnv = "MONITOR_V2_BACKUP_PAUSE_CHILD"

// TestBackupPauseChild is a helper process: it runs one backup that pauses
// at the "staged" point (files written, not committed) until a release file
// appears.
func TestBackupPauseChild(t *testing.T) {
	spec := os.Getenv(pauseChildEnv)
	if spec == "" {
		t.Skip("helper process for TestConcurrentCommandsNeverDeleteABackupInProgress")
	}
	parts := strings.Split(spec, "|")
	dbPath, root, keyDir, ready, release := parts[0], parts[1], parts[2], parts[3], parts[4]
	s, err := Open(context.Background(), dbPath, Options{})
	if err != nil {
		os.Exit(3)
	}
	keys := keyring(t, keyDir)
	backupTestHook = func(stage string) {
		if stage != "staged" {
			return
		}
		os.WriteFile(ready, nil, 0o600)
		for {
			if _, err := os.Stat(release); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if _, _, err := s.Backup(context.Background(), root, keys, time.Now()); err != nil {
		os.Exit(4)
	}
	os.Exit(0)
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", path)
}

func stagingDirs(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, name := range backupEntries(t, root) {
		if strings.HasPrefix(name, stagingPrefix) {
			out = append(out, name)
		}
	}
	return out
}

// R-02: while another process has written but not committed a backup, no
// other command deletes it: neither cleanup (as run by a starting server),
// nor a second backup. The paused backup then commits and verifies, and no
// staging directory remains. A killed backup's staging directory is removed
// by the next lock holder.
func TestConcurrentCommandsNeverDeleteABackupInProgress(t *testing.T) {
	dir := t.TempDir()
	dbPath, root, keyDir := filepath.Join(dir, "live.db"), filepath.Join(dir, "backups"), filepath.Join(dir, "keys")
	keys := keyring(t, keyDir)
	s := openStore(t, dbPath, Options{})
	seedMarker(t, s, 100)
	ready, release := filepath.Join(dir, "ready"), filepath.Join(dir, "release")
	cmd := exec.Command(os.Args[0], "-test.run", "^TestBackupPauseChild$", "-test.timeout", "2m")
	cmd.Env = append(os.Environ(), pauseChildEnv+"="+strings.Join([]string{dbPath, root, keyDir, ready, release}, "|"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	waitFile(t, ready)
	staged := stagingDirs(t, root)
	if len(staged) != 1 {
		t.Fatalf("expected one staging directory in progress, got %v", staged)
	}
	// A starting server / any cleanup: refuses to touch the directory.
	if _, err := CleanupIncompleteBackups(context.Background(), root); !errors.Is(err, flock.ErrBusy) {
		t.Fatalf("cleanup during a backup must report busy, got %v", err)
	}
	// A second backup waits, then gives up without deleting anything.
	BackupLockWait = 200 * time.Millisecond
	defer func() { BackupLockWait = 30 * time.Second }()
	if _, _, err := s.Backup(context.Background(), root, keys, time.Now()); !apperr.Is(err, apperr.CodeUnavailable) {
		t.Fatalf("concurrent backup must wait and report busy, got %v", err)
	}
	if got := stagingDirs(t, root); len(got) != 1 || got[0] != staged[0] {
		t.Fatalf("in-progress backup was touched: %v", got)
	}
	// Release: the paused backup commits.
	os.WriteFile(release, nil, 0o600)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("paused backup failed after release: %v", err)
	}
	committed := strings.TrimPrefix(staged[0], stagingPrefix)
	if _, err := VerifyBackup(context.Background(), filepath.Join(root, committed), keys, 0, root); err != nil {
		t.Fatalf("committed backup does not verify: %v", err)
	}
	if got := stagingDirs(t, root); len(got) != 0 {
		t.Fatalf("staging left after commit: %v", got)
	}

	// Crash while staged: SIGKILL the child; the next lock holder removes the
	// staging directory and the committed backup is untouched.
	os.Remove(ready)
	os.Remove(release)
	cmd = exec.Command(os.Args[0], "-test.run", "^TestBackupPauseChild$", "-test.timeout", "2m")
	cmd.Env = append(os.Environ(), pauseChildEnv+"="+strings.Join([]string{dbPath, root, keyDir, ready, release}, "|"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, ready)
	cmd.Process.Kill()
	cmd.Wait()
	if len(stagingDirs(t, root)) != 1 {
		t.Fatal("killed backup should leave its staging directory")
	}
	removed, err := CleanupIncompleteBackups(context.Background(), root)
	if err != nil || len(removed) != 1 || len(stagingDirs(t, root)) != 0 {
		t.Fatalf("crashed staging not removed: %v %v", removed, err)
	}
	if _, err := VerifyBackup(context.Background(), filepath.Join(root, committed), keys, 0, root); err != nil {
		t.Fatalf("cleanup damaged a committed backup: %v", err)
	}
	if found := scanPlaintext(t, root); len(found) != 0 {
		t.Fatalf("plaintext on disk: %v", found)
	}
}
