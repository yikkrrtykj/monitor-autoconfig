package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/recoverylog"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
)

type cli struct {
	t      *testing.T
	config string
	data   string
}

func newCLI(t *testing.T) *cli {
	t.Helper()
	dir := t.TempDir()
	c := &cli{t: t, config: filepath.Join(dir, "config.json"), data: filepath.Join(dir, "data")}
	if err := os.WriteFile(c.config, []byte(fmt.Sprintf(`{"data_dir":%q,"listen":"127.0.0.1:18399"}`, c.data)), 0o600); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *cli) run(command string, args ...string) (string, error) {
	var out, errOut bytes.Buffer
	err := run(context.Background(), command, append([]string{"-config", c.config}, args...), strings.NewReader("correct horse battery\n"), &out, &errOut)
	return out.String(), err
}

func (c *cli) must(command string, args ...string) string {
	c.t.Helper()
	out, err := c.run(command, args...)
	if err != nil {
		c.t.Fatalf("%s %v: %v", command, args, err)
	}
	return out
}

func (c *cli) backup() string {
	c.t.Helper()
	c.must("migrate")
	c.must("load-fixture", "-file", filepath.Join("..", "..", "fixtures", "v2", "demo", "workspace.json"))
	var res struct{ Path string }
	if err := json.Unmarshal([]byte(c.must("backup-create")), &res); err != nil || res.Path == "" {
		c.t.Fatalf("backup-create output: %v", err)
	}
	return res.Path
}

func (c *cli) db() string { return filepath.Join(c.data, "monitor.db") }

// records returns the finished records (each operation also has a
// started record) after verifying the chain.
func (c *cli) records() []recoverylog.Record {
	c.t.Helper()
	recs, err := recoverylog.Verify(filepath.Join(c.data, "recovery"))
	if err != nil {
		c.t.Fatalf("recovery log: %v", err)
	}
	var finished []recoverylog.Record
	for _, r := range recs {
		if r.Phase == recoverylog.PhaseFinished {
			finished = append(finished, r)
		}
	}
	if u := recoverylog.Unfinished(recs); len(u) != 0 {
		c.t.Fatalf("unfinished operations: %+v", u)
	}
	return finished
}

func workspaces(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM workspaces WHERE id='demo'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// R-07: restore works whatever state the active database is in, never
// creates or touches the active database, and is recorded in the recovery
// log (and in the audit log when the active database is usable).
func TestRestoreWithoutAUsableActiveDatabase(t *testing.T) {
	c := newCLI(t)
	backup := c.backup()
	removeActive := func() {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			os.Remove(c.db() + suffix)
		}
	}
	scenarios := []struct {
		name    string
		breakIt func()
		audit   string
	}{
		{"healthy", func() {}, "written"},
		{"missing", removeActive, "unavailable"},
		{"corrupt", func() { removeActive(); os.WriteFile(c.db(), []byte("not a database at all"), 0o600) }, "unavailable"},
		{"old schema", func() {
			removeActive()
			if err := storage.CreateAtVersion(context.Background(), c.db(), 4); err != nil {
				t.Fatal(err)
			}
		}, "unavailable"},
	}
	for i, sc := range scenarios {
		sc.breakIt()
		before, _ := os.ReadFile(c.db())
		target := filepath.Join(t.TempDir(), "restored.db")
		out, err := c.run("backup-restore", "-dir", backup, "-target", target)
		if err != nil {
			t.Fatalf("%s: restore failed: %v", sc.name, err)
		}
		if !strings.Contains(out, `"target"`) || workspaces(t, target) != 1 {
			t.Fatalf("%s: restored database incomplete: %s", sc.name, out)
		}
		after, statErr := os.ReadFile(c.db())
		if sc.name == "missing" && statErr == nil {
			t.Fatalf("%s: restore created the active database", sc.name)
		}
		switch sc.name {
		case "healthy":
			// Usable active database: only the audit row is added there.
			if workspaces(t, c.db()) != 1 || auditRows(t, c.db(), "instance.restore") != 1 {
				t.Fatalf("%s: audit row missing or business data changed", sc.name)
			}
		case "missing":
		default:
			if !bytes.Equal(before, after) {
				t.Fatalf("%s: restore modified the active database", sc.name)
			}
		}
		recs := c.records()
		last := recs[len(recs)-1]
		if len(recs) != i+1 || last.Command != "backup-restore" || last.Outcome != "success" || last.Target != target ||
			!strings.HasPrefix(last.Audit, sc.audit) || last.BackupID == "" || last.PlainSHA256 == "" {
			t.Fatalf("%s: recovery record %+v (records %d)", sc.name, last, len(recs))
		}
	}
	// Verification works without the active database too; both modes.
	out, err := c.run("backup-verify", "-dir", backup, "-mode", "stream")
	if err != nil || !strings.Contains(out, storage.VerifyStreaming) {
		t.Fatalf("streaming verify: %v %s", err, out)
	}
	out, err = c.run("backup-verify", "-dir", backup)
	if err != nil || !strings.Contains(out, storage.VerifyDeep) {
		t.Fatalf("auto verify of a small backup is deep: %v %s", err, out)
	}
}

func TestRestoreRefusalsAreRecorded(t *testing.T) {
	c := newCLI(t)
	backup := c.backup()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(c.db() + suffix)
	}
	// Never onto the active database path, even when it is missing.
	if _, err := c.run("backup-restore", "-dir", backup, "-target", c.db()); err == nil || !strings.Contains(err.Error(), "active database") {
		t.Fatalf("restore onto the active path must be refused: %v", err)
	}
	if _, err := os.Stat(c.db()); !os.IsNotExist(err) {
		t.Fatal("refused restore created the active database")
	}
	// A revoked signing key: refused, recorded as a failure.
	revoked := strings.Replace(mustRead(t, c.config), `{`, `{"backup_key_id":"k2","revoked_backup_keys":["k1"],`, 1)
	os.WriteFile(c.config, []byte(revoked), 0o600)
	if _, err := c.run("backup-restore", "-dir", backup, "-target", filepath.Join(t.TempDir(), "x.db")); err == nil {
		t.Fatal("a backup signed by a revoked key must be refused")
	}
	recs := c.records()
	if last := recs[len(recs)-1]; last.Outcome != "failure" || last.Error == "" {
		t.Fatalf("failure must be recorded: %+v", last)
	}
	// Missing key directory: refused, nothing created.
	os.RemoveAll(filepath.Join(c.data, "keys"))
	if _, err := c.run("backup-verify", "-dir", backup); err == nil {
		t.Fatal("verification without keys must fail")
	}
	if _, err := os.Stat(filepath.Join(c.data, "keys")); !os.IsNotExist(err) {
		t.Fatal("recovery created a key directory")
	}
	// The chain still verifies with the failures in it.
	if n := len(c.records()); n != 3 {
		t.Fatalf("records: %d", n)
	}
}

func auditRows(t *testing.T, path, action string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM audit_log WHERE action=?`, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
