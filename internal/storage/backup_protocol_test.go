package storage

import (
	"bytes"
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

// F-04: page reading, integrity checks and the size all come from one
// pinned read snapshot. The database grows by ~4 MB from another connection
// after the snapshot is pinned; the backup holds exactly the snapshot (same
// size, growth absent), and the backup never holds more than one chunk of
// plaintext in memory (see TestBackupResourceProfile for measurements).
func TestBackupIsExactlyThePinnedSnapshot(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedMarker(t, s, 200)
	before := dbSize(t, s)
	grew := false
	backupTestHook = func(stage string) {
		if stage == "pinned" && !grew {
			grew = true
			growBy(t, s, 100000, 2000)
		}
	}
	defer func() { backupTestHook = nil }()
	m, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatalf("backup of the pinned snapshot must succeed: %v", err)
	}
	if !grew || dbSize(t, s) < before+2<<20 {
		t.Fatal("test did not grow the live database")
	}
	if m.PlainBytes != before {
		t.Fatalf("backup holds %d bytes; the pinned snapshot was %d", m.PlainBytes, before)
	}
	target := filepath.Join(dir, "restored.db")
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); err != nil {
		t.Fatal(err)
	}
	restored := openStore(t, target, Options{})
	var growth, markers int
	restored.Reader().QueryRow(`SELECT count(*) FROM inventory_events WHERE kind='growth'`).Scan(&growth)
	restored.Reader().QueryRow(`SELECT count(*) FROM inventory_events WHERE kind='marker'`).Scan(&markers)
	if growth != 0 || markers != 200 {
		t.Fatalf("backup is not the pinned snapshot: growth=%d markers=%d", growth, markers)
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

// The pinned snapshot is checked before any page is written: a database
// with a foreign key violation (written by a connection without foreign
// key enforcement) is refused, and nothing is committed.
func TestBackupRefusesASnapshotThatFailsVerification(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.db")
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, path, Options{})
	seedMarker(t, s, 10)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
		VALUES ('no-such-workspace', 'd1', 'switch', 'access', 'verified', 'active', 'x', 'now', 'now')`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	_, _, err = s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if !apperr.Is(err, apperr.CodeIntegrity) || !strings.Contains(err.Error(), "failed verification before backup") {
		t.Fatalf("a snapshot failing foreign_key_check must be refused: %v", err)
	}
	if got := backupEntries(t, filepath.Join(dir, "backups")); len(got) != 0 {
		t.Fatalf("refused backup left %v", got)
	}
}

const restoreChildEnv = "MONITOR_V2_RESTORE_PAUSE_CHILD"

// TestRestorePauseChild is a helper process: it restores a backup and
// pauses after the plaintext temporary is written until a release file
// appears.
func TestRestorePauseChild(t *testing.T) {
	spec := os.Getenv(restoreChildEnv)
	if spec == "" {
		t.Skip("helper process for TestRestoreResidueIsCleanedOnlyWhenAbandoned")
	}
	parts := strings.Split(spec, "|")
	backupDir, target, keyDir, ready, release := parts[0], parts[1], parts[2], parts[3], parts[4]
	keys := keyring(t, keyDir)
	restoreTestHook = func(stage string) {
		os.WriteFile(ready, nil, 0o600)
		for {
			if _, err := os.Stat(release); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); err != nil {
		os.WriteFile(ready+".err", []byte(err.Error()), 0o600)
		os.Exit(4)
	}
	os.Exit(0)
}

func residue(t *testing.T, target string) []string {
	t.Helper()
	matches, _ := filepath.Glob(target + restoringInfix + "*")
	return matches
}

// A restore killed after writing its plaintext temporary leaves it next to
// the target; it is removed by the next restore (or cleanup) only once no
// process holds it. A running restore's temporary is never removed, and of
// two concurrent restores to one target exactly one wins; the other fails
// without overwriting.
func TestRestoreResidueIsCleanedOnlyWhenAbandoned(t *testing.T) {
	dir := t.TempDir()
	keyDir := filepath.Join(dir, "keys")
	keys := keyring(t, keyDir)
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedMarker(t, s, 50)
	_, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "restore", "monitor.db")
	start := func(tag string) (*exec.Cmd, string, string) {
		ready, release := filepath.Join(dir, tag+".ready"), filepath.Join(dir, tag+".release")
		cmd := exec.Command(os.Args[0], "-test.run", "^TestRestorePauseChild$", "-test.timeout", "2m")
		cmd.Env = append(os.Environ(), restoreChildEnv+"="+strings.Join([]string{backupDir, target, keyDir, ready, release}, "|"))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitFile(t, ready)
		return cmd, ready, release
	}
	// 1. A running restore: its temporary is not touched by cleanup.
	child, ready, release := start("live")
	live := residue(t, target)
	if len(live) != 1 {
		t.Fatalf("expected one temporary, got %v", live)
	}
	if removed, err := CleanupRestoreResidue(target); err != nil || len(removed) != 0 || len(residue(t, target)) != 1 {
		t.Fatalf("cleanup removed a running restore's temporary: %v %v", removed, err)
	}
	// 2. A concurrent restore to the same target wins; the paused one then
	// fails at the link step without overwriting.
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); err != nil {
		t.Fatalf("concurrent restore: %v", err)
	}
	restored, _ := os.ReadFile(target)
	os.WriteFile(release, nil, 0o600)
	if err := child.Wait(); err == nil {
		t.Fatal("the second restore to one target must fail")
	}
	if msg, _ := os.ReadFile(ready + ".err"); !strings.Contains(string(msg), "appeared") {
		t.Fatalf("expected a target-appeared refusal, got %q", msg)
	}
	if now, _ := os.ReadFile(target); !bytes.Equal(now, restored) {
		t.Fatal("the losing restore overwrote the target")
	}
	if left := residue(t, target); len(left) != 0 {
		t.Fatalf("temporaries left after both finished: %v", left)
	}
	// 3. A killed restore leaves plaintext; cleanup removes it.
	os.Remove(target)
	child, _, _ = start("killed")
	child.Process.Kill()
	child.Wait()
	if left := residue(t, target); len(left) != 1 {
		t.Fatalf("killed restore should leave its temporary: %v", left)
	}
	if found := scanPlaintext(t, filepath.Dir(target)); len(found) == 0 {
		t.Fatal("test precondition: the killed restore's temporary holds plaintext")
	}
	if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); err != nil {
		t.Fatalf("restore after a killed one: %v", err)
	}
	if left := residue(t, target); len(left) != 0 {
		t.Fatalf("abandoned temporary not cleaned: %v", left)
	}
}

// Streaming and deep verification are distinct; auto picks deep only when
// the backup fits backup_max_bytes.
func TestVerifyModes(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedMarker(t, s, 300)
	_, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mode string
		max  int64
		want string
	}{{"auto", 256 << 20, VerifyDeep}, {"auto", 4 << 10, VerifyStreaming}, {"stream", 256 << 20, VerifyStreaming}, {"deep", 256 << 20, VerifyDeep}} {
		_, how, err := VerifyBackupMode(context.Background(), backupDir, keys, c.max, "", c.mode)
		if err != nil || how != c.want {
			t.Fatalf("mode %s max %d: %s %v", c.mode, c.max, how, err)
		}
	}
	if _, _, err := VerifyBackupMode(context.Background(), backupDir, keys, 4<<10, "", "deep"); !apperr.Is(err, apperr.CodeUnavailable) {
		t.Fatalf("deep above the bound must be refused: %v", err)
	}
	// Streaming verification still detects tampering.
	enc := filepath.Join(backupDir, backupDBName)
	raw, _ := os.ReadFile(enc)
	raw[len(raw)/2] ^= 1
	os.WriteFile(enc, raw, 0o600)
	if _, _, err := VerifyBackupMode(context.Background(), backupDir, keys, 4<<10, "", "stream"); !apperr.Is(err, apperr.CodeIntegrity) {
		t.Fatalf("streaming verification must detect tampering: %v", err)
	}
}

// The library refuses restore targets whose name would change meaning in
// the SQLite file: URI used to check the restored database.
func TestRestoreRefusesURIMetacharacters(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedMarker(t, s, 5)
	_, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a?mode=rwc.db", "a#b.db", "a%20b.db"} {
		target := filepath.Join(dir, name)
		if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); !apperr.Is(err, apperr.CodeBadRequest) {
			t.Fatalf("%s: %v", name, err)
		}
		if matches, _ := filepath.Glob(filepath.Join(dir, "a*")); len(matches) != 0 {
			t.Fatalf("%s: files created: %v", name, matches)
		}
	}
}

// A standalone ".." component is refused on the raw target, before the
// guard runs and before anything is written: lexical cleaning and the
// kernel disagree once a symlink precedes it.
func TestRestoreRefusesDotDotComponents(t *testing.T) {
	dir := t.TempDir()
	keys := keyring(t, filepath.Join(dir, "keys"))
	s := openStore(t, filepath.Join(dir, "live.db"), Options{})
	seedMarker(t, s, 5)
	_, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	reserved := t.TempDir()
	out := t.TempDir()
	if err := os.Symlink(filepath.Join(reserved, "sub"), filepath.Join(out, "link")); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(reserved, "sub"), 0o700)
	guardCalls := 0
	allowAll := func(string) error { guardCalls++; return nil }
	for _, target := range []string{out + "/link/../x.db", out + "/a/../x.db", out + "/.."} {
		if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", allowAll); !apperr.Is(err, apperr.CodeBadRequest) {
			t.Fatalf("%s: %v", target, err)
		}
	}
	if guardCalls != 0 {
		t.Fatalf("guard consulted for a .. target: %d", guardCalls)
	}
	if entries, _ := os.ReadDir(reserved); len(entries) != 1 {
		t.Fatalf("files created through link/..: %d entries", len(entries))
	}
	// Dots inside a name and "." components are not "..".
	for _, target := range []string{out + "/x..db", out + "/./y.db"} {
		if _, err := RestoreIsolated(context.Background(), backupDir, target, keys, 0, "", nil); err != nil {
			t.Fatalf("%s: %v", target, err)
		}
	}
}
