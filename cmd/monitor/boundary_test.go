package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/recoverylog"
)

// R-07: no restore target may reach a reserved path, also through
// symlinked parents; URI metacharacters are refused; nothing reserved is
// created.
func TestRestoreTargetsCannotReachReservedPaths(t *testing.T) {
	c := newCLI(t)
	backup := c.backup()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(c.db() + suffix)
	}
	outside := t.TempDir()
	alias := filepath.Join(outside, "alias")
	if err := os.Symlink(c.data, alias); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(outside, "nested")
	os.Mkdir(nested, 0o700)
	os.Symlink(filepath.Join(c.data, "recovery"), filepath.Join(nested, "rec"))
	for _, target := range []string{
		filepath.Join(alias, "monitor.db"),         // active database through a symlinked parent
		filepath.Join(alias, "monitor.db-wal"),     // its WAL
		filepath.Join(c.data, "keys", "k9.key"),    // key directory
		filepath.Join(c.data, "recovery", "x.db"),  // recovery log directory
		filepath.Join(nested, "rec", "x.db"),       // recovery directory through a symlink
		filepath.Join(c.data, ".instance.lock"),    // lock file
		filepath.Join(c.data, "backups", "new.db"), // backup directory
		filepath.Join(backup, "restored.db"),       // the backup being restored
		filepath.Join(c.data, "sub", "deeper.db"),  // anything inside the data directory
		filepath.Join(outside, "a?mode=rwc.db"),    // URI metacharacter
		filepath.Join(outside, "a#b.db"),           // URI fragment
		filepath.Join(outside, "a%20b.db"),         // URI escape
	} {
		if _, err := c.run("backup-restore", "-dir", backup, "-target", target); err == nil {
			t.Errorf("target %s must be refused", target)
		}
		if _, err := os.Lstat(target); err == nil && !strings.HasSuffix(target, ".lock") {
			t.Errorf("refused target %s was created", target)
		}
	}
	if _, err := os.Stat(c.db()); !os.IsNotExist(err) {
		t.Fatal("the active database was created through an alias")
	}
	if entries, _ := os.ReadDir(filepath.Join(c.data, "keys")); len(entries) != 1 {
		t.Fatalf("key directory changed: %d entries", len(entries))
	}
	// A legitimate isolated target still works.
	if _, err := c.run("backup-restore", "-dir", backup, "-target", filepath.Join(outside, "ok.db")); err != nil {
		t.Fatalf("isolated restore: %v", err)
	}
}

// R-07: with the configured active key missing (rotation in progress, or
// a damaged key directory) restore and verify work with the key that
// signed the backup, and no path - not even the supplementary audit -
// creates or rotates a key.
func TestRecoveryNeverCreatesKeys(t *testing.T) {
	c := newCLI(t)
	backup := c.backup()
	raw, _ := os.ReadFile(c.config)
	os.WriteFile(c.config, []byte(strings.Replace(string(raw), "{", `{"backup_key_id":"k2",`, 1)), 0o600)
	keyDir := filepath.Join(c.data, "keys")
	if _, err := c.run("backup-verify", "-dir", backup); err != nil {
		t.Fatalf("verify with a missing active key: %v", err)
	}
	if _, err := c.run("backup-restore", "-dir", backup, "-target", filepath.Join(t.TempDir(), "r.db")); err != nil {
		t.Fatalf("restore with a missing active key: %v", err)
	}
	entries, _ := os.ReadDir(keyDir)
	if len(entries) != 1 || entries[0].Name() != "k1.key" {
		t.Fatalf("recovery created or rotated keys: %v", entries)
	}
	recs := c.records()
	if last := recs[len(recs)-1]; last.Audit != "written" {
		t.Fatalf("audit with a healthy database should still be written without the keyring: %+v", last)
	}
}

const recoverChildEnv = "MONITOR_V2_RECOVER_CHILD"

// TestRecoverChild is a helper process: it runs backup-restore through the
// CLI entry point and pauses at a recovery stage until killed.
func TestRecoverChild(t *testing.T) {
	spec := os.Getenv(recoverChildEnv)
	if spec == "" {
		t.Skip("helper process for TestKilledRecoveryIsReportedAndNeverRepeated")
	}
	parts := strings.Split(spec, "|")
	config, backup, target, stage, ready := parts[0], parts[1], parts[2], parts[3], parts[4]
	recoverTestHook = func(s string) {
		if s != stage {
			return
		}
		os.WriteFile(ready, nil, 0o600)
		time.Sleep(2 * time.Minute)
	}
	run(t.Context(), "backup-restore", []string{"-config", config, "-dir", backup, "-target", target}, strings.NewReader(""), os.Stdout, os.Stderr)
	os.Exit(0)
}

func killAt(t *testing.T, c *cli, backup, target, stage string) {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run", "^TestRecoverChild$", "-test.timeout", "3m")
	cmd.Env = append(os.Environ(), recoverChildEnv+"="+strings.Join([]string{c.config, backup, target, stage, ready}, "|"))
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
			t.Fatal("child never reached " + stage)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cmd.Process.Signal(syscall.SIGKILL)
	cmd.Wait()
}

type status struct {
	Records    int
	Chain      string
	Unfinished []struct {
		OpID         string `json:"op_id"`
		Target       string
		TargetExists bool `json:"target_exists"`
	}
}

func (c *cli) status() status {
	c.t.Helper()
	var st status
	if err := json.Unmarshal([]byte(c.must("recovery-status")), &st); err != nil {
		c.t.Fatal(err)
	}
	return st
}

// R-07: a restore killed before it commits leaves a started record and no
// target; one killed after the commit but before its finished record leaves
// a started record and the target. recovery-status reports both; the
// committed one is never repeated (a rerun is refused because the target
// exists); the uncommitted one can simply be run again.
func TestKilledRecoveryIsReportedAndNeverRepeated(t *testing.T) {
	c := newCLI(t)
	backup := c.backup()
	before := filepath.Join(t.TempDir(), "before.db")
	after := filepath.Join(t.TempDir(), "after.db")
	killAt(t, c, backup, before, "started")
	killAt(t, c, backup, after, "committed")
	st := c.status()
	if st.Chain != "ok" || len(st.Unfinished) != 2 {
		t.Fatalf("status: %+v", st)
	}
	got := map[string]bool{}
	for _, u := range st.Unfinished {
		got[u.Target] = u.TargetExists
	}
	if exists, ok := got[before]; !ok || exists {
		t.Fatalf("killed before commit: target must not exist: %+v", st)
	}
	if exists, ok := got[after]; !ok || !exists {
		t.Fatalf("killed after commit: target must exist: %+v", st)
	}
	// The committed restore is not repeated: the target exists.
	if _, err := c.run("backup-restore", "-dir", backup, "-target", after); err == nil || !strings.Contains(err.Error(), "exists") {
		t.Fatalf("rerunning a committed restore must be refused: %v", err)
	}
	// The uncommitted one can be run again.
	if _, err := c.run("backup-restore", "-dir", backup, "-target", before); err != nil {
		t.Fatalf("rerun of an uncommitted restore: %v", err)
	}
	recs, err := recoverylog.Verify(filepath.Join(c.data, "recovery"))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(recoverylog.Unfinished(recs)); n != 2 {
		t.Fatalf("the killed operations stay reported as unfinished: %d", n)
	}
}
