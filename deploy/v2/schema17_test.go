package v2deploy

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// schema17Commit is main at the start of V2.0-E: the newest released program
// on Schema 17 (migrations 0001-0017, unchanged since).
const schema17Commit = "8bfebde20fa4bd74d62542a2694a2752887c82a0"

// buildOldMonitor builds cmd/monitor from schema17Commit. Without the commit
// in the local history the test skips, unless MONITOR_V2_REQUIRE_OLD=1 (CI),
// where it fails.
func buildOldMonitor(t *testing.T) string {
	t.Helper()
	root := repoRoot(t)
	if err := exec.Command("git", "-C", root, "cat-file", "-e", schema17Commit+"^{commit}").Run(); err != nil {
		if os.Getenv("MONITOR_V2_REQUIRE_OLD") == "1" {
			t.Fatalf("commit %s not available (fetch it before running): %v", schema17Commit, err)
		}
		t.Skipf("commit %s not in local history", schema17Commit)
	}
	src := t.TempDir()
	archive := exec.Command("bash", "-c", fmt.Sprintf("git -C %q archive %s | tar -x -C %q", root, schema17Commit, src))
	if out, err := archive.CombinedOutput(); err != nil {
		t.Fatalf("git archive: %v\n%s", err, out)
	}
	bin := filepath.Join(t.TempDir(), "monitor")
	build := exec.Command("go", "build", "-trimpath", "-o", bin, "./cmd/monitor")
	build.Dir = src
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", schema17Commit, err, out)
	}
	return bin
}

// tableDump hashes every row of every table of db (columns as given), keyed
// by table, so a later database can be checked for each original row.
type tableDump map[string]map[string]int

func dumpTables(t *testing.T, path string, cols map[string][]string) (tableDump, map[string][]string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	must(t, err)
	defer db.Close()
	if cols == nil {
		cols = map[string][]string{}
		rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
		must(t, err)
		var names []string
		for rows.Next() {
			var n string
			must(t, rows.Scan(&n))
			names = append(names, n)
		}
		must(t, rows.Close())
		for _, n := range names {
			r, err := db.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, n)
			must(t, err)
			for r.Next() {
				var c string
				must(t, r.Scan(&c))
				cols[n] = append(cols[n], c)
			}
			must(t, r.Close())
		}
	}
	out := tableDump{}
	for table, cs := range cols {
		quoted := make([]string, len(cs))
		for i, c := range cs {
			quoted[i] = `quote("` + c + `")`
		}
		rows, err := db.Query(`SELECT ` + strings.Join(quoted, ` || '|' || `) + ` FROM "` + table + `"`)
		must(t, err)
		out[table] = map[string]int{}
		for rows.Next() {
			var line sql.NullString
			must(t, rows.Scan(&line))
			h := sha256.Sum256([]byte(line.String))
			out[table][hex.EncodeToString(h[:])]++
		}
		must(t, rows.Close())
	}
	return out, cols
}

// missingRows lists tables of want whose rows are not all in got.
func missingRows(want, got tableDump) []string {
	var bad []string
	for table, rows := range want {
		for h, n := range rows {
			if got[table][h] < n {
				bad = append(bad, table)
				break
			}
		}
	}
	sort.Strings(bad)
	return bad
}

func rowCount(d tableDump) (n int) {
	for _, rows := range d {
		for _, c := range rows {
			n += c
		}
	}
	return n
}

func freePort(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	addr := ln.Addr().String()
	must(t, ln.Close())
	return addr
}

// TestRealSchema17ProgramUpgradeAndRollback installs the real Schema 17
// program (main), writes data with it, upgrades to this release (17 -> 20),
// and covers: integrity of every original row, recovery from a failed
// migration, an interrupted upgrade, the refused program-level rollback, and
// the data-level rollback that brings back the old program, its
// configuration and its data while keeping the newer database.
func TestRealSchema17ProgramUpgradeAndRollback(t *testing.T) {
	if testing.Short() {
		t.Skip("builds two programs")
	}
	for _, tool := range []string{"sha256sum", "flock", "git", "od"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	oldBin := buildOldMonitor(t)
	newPkg := makePackage(t, "2.0.0-rc.e17new")

	// The old package: the Schema 17 program in the release layout, with the
	// release metadata build-release.sh writes (main has no installer).
	oldPkg := clonePackage(t, newPkg, "2.0.0-main17")
	raw, err := os.ReadFile(oldBin)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(oldPkg, "bin", "monitor"), raw, 0o755))
	must(t, os.MkdirAll(filepath.Join(oldPkg, "docs"), 0o755))
	must(t, os.WriteFile(filepath.Join(oldPkg, "docs", "RELEASE"), []byte("version=2.0.0-main17\nschema_version=17\ncommit="+schema17Commit+"\n"), 0o644))
	writeSums(t, oldPkg)

	root := t.TempDir()
	etc := filepath.Join(root, "etc/monitor-v2")
	data := filepath.Join(root, "var/lib/monitor-v2")
	dbPath := filepath.Join(data, "monitor.db")
	cfgPath := filepath.Join(etc, "config.json")
	listen := freePort(t)
	must(t, os.MkdirAll(etc, 0o750))
	// The Schema 17 program rejects unknown configuration fields: it gets
	// the configuration it was released with.
	oldCfg := `{"listen": "` + listen + `", "data_dir": "` + data + `"}` + "\n"
	must(t, os.WriteFile(cfgPath, []byte(oldCfg), 0o640))

	s := stage{t: t, root: root}
	out := s.ok(oldPkg, "install.sh")
	if !strings.Contains(out, "readiness NOT VERIFIED") || !strings.Contains(read(t, filepath.Join(data, "deploy.log")), "readiness=not_verified") {
		t.Fatalf("--no-systemd install must record readiness as not verified:\n%s", out)
	}
	if v := strings.TrimSpace(s.monitorOK(t, oldBin, "wal-status")); v == "" {
		t.Fatal("old program cannot run on its install")
	}

	// Real data written by the Schema 17 program: identity, audit, V1
	// import (configuration, custom ping, windows) and the demo fixture
	// (devices, links, history runs).
	repo := repoRoot(t)
	s.monitorOK(t, oldBin, "user-create", "-username", "owner")
	s.monitorOK(t, oldBin, "user-grant", "-username", "owner", "-role", "admin")
	s.monitorOK(t, oldBin, "workspace-create", "-workspace", "old-ws", "-name", "Old WS")
	s.monitorOK(t, oldBin, "import-v1", "-workspace", "imported", "-name", "Imported",
		"-event-config", filepath.Join(repo, "fixtures/v2/v1-import/full/event-config.yml"),
		"-dns-state", filepath.Join(repo, "fixtures/v2/v1-import/full/custom-ping-dns.json"))
	s.monitorOK(t, oldBin, "load-fixture", "-file", filepath.Join(repo, "fixtures/v2/demo/workspace.json"))
	before, cols17 := dumpTables(t, dbPath, nil)
	nonEmpty := 0
	for _, rows := range before {
		if len(rows) > 0 {
			nonEmpty++
		}
	}
	t.Logf("schema 17 data written by %s: %d rows in %d of %d tables", schema17Commit[:7], rowCount(before), nonEmpty, len(before))
	if rowCount(before) < 50 {
		t.Fatalf("old program wrote too little data to prove anything: %d rows", rowCount(before))
	}
	if got := headerSchema(t, dbPath); got != 17 {
		t.Fatalf("old install schema %d", got)
	}

	// 1. A failing migration (a table in the way of 0018) restores the old
	//    program; the database stays on 17 with every row.
	blocker, err := sql.Open("sqlite", dbPath)
	must(t, err)
	_, err = blocker.Exec(`CREATE TABLE alert_states (x INTEGER)`)
	must(t, err)
	must(t, blocker.Close())
	out, err = s.script(newPkg, "upgrade.sh")
	if err == nil || !strings.Contains(out, "2.0.0-main17 restored") {
		t.Fatalf("failed migration not recovered: %v\n%s", err, out)
	}
	if s.link("current") != "releases/2.0.0-main17" || headerSchema(t, dbPath) != 17 {
		t.Fatalf("after failed migration: current=%s schema=%d", s.link("current"), headerSchema(t, dbPath))
	}
	if _, err := os.Stat(filepath.Join(data, "deploy-state", "inflight")); !os.IsNotExist(err) {
		t.Fatal("a completed automatic recovery must clear the journal")
	}
	blocker, err = sql.Open("sqlite", dbPath)
	must(t, err)
	_, err = blocker.Exec(`DROP TABLE alert_states`)
	must(t, err)
	must(t, blocker.Close())
	if bad := missingRows(before, mustDump(t, dbPath, cols17)); len(bad) > 0 {
		t.Fatalf("rows lost by the failed migration: %v", bad)
	}

	// 2. An upgrade killed after the program switch leaves the journal; the
	//    next upgrade and install refuse, a program rollback recovers.
	cmd := exec.Command("bash", filepath.Join(newPkg, "deploy", "upgrade.sh"), "--root", root, "--no-systemd", "--no-user")
	cmd.Env = append(os.Environ(), "MONITOR_V2_DEPLOY_KILL_AT=switched")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("fault injection did not interrupt:\n%s", out)
	}
	if !strings.Contains(read(t, filepath.Join(data, "deploy-state", "inflight")), "phase=switched") {
		t.Fatal("interrupted upgrade left no journal")
	}
	for _, args := range [][]string{{"upgrade.sh"}, {"install.sh"}} {
		if out, err := s.script(newPkg, args[0]); err == nil || !strings.Contains(out, "interrupted at phase=switched") {
			t.Fatalf("%s after interruption: %v\n%s", args[0], err, out)
		}
	}
	out = s.ok(newPkg, "rollback.sh", "--level", "program", "--to", "2.0.0-main17")
	if s.link("current") != "releases/2.0.0-main17" || headerSchema(t, dbPath) != 17 {
		t.Fatalf("recovery: current=%s schema=%d\n%s", s.link("current"), headerSchema(t, dbPath), out)
	}
	if read(t, cfgPath) != oldCfg {
		t.Fatal("recovery did not restore the old configuration")
	}

	// The operator edits the configuration after the install: a rollback must
	// bring back this version, not the one from install time.
	oldCfg = strings.Replace(oldCfg, "{", `{"log_level": "debug", `, 1)
	must(t, os.WriteFile(cfgPath, []byte(oldCfg), 0o640))

	// 3. The real upgrade 17 -> 20.
	out = s.ok(newPkg, "upgrade.sh")
	if s.link("current") != "releases/2.0.0-rc.e17new" {
		t.Fatalf("upgrade: %s", s.link("current"))
	}
	if !strings.Contains(read(t, filepath.Join(data, "deploy.log")), "schema=17->20") || strings.Contains(read(t, cfgPath), "deploy_mode") {
		t.Fatal("deploy.log lacks schema=17->20")
	}
	after := mustDump(t, dbPath, cols17)
	t.Logf("after 17->20: %d rows in the Schema 17 tables (was %d)", rowCount(after), rowCount(before))
	if bad := missingRows(before, after); len(bad) > 0 {
		t.Fatalf("rows of the Schema 17 database changed or lost by the upgrade: %v", bad)
	}
	backup := ""
	for _, f := range strings.Fields(read(t, filepath.Join(data, "deploy.log"))) {
		if strings.HasPrefix(f, "backup=") {
			backup = strings.TrimPrefix(f, "backup=")
		}
	}
	// The new program runs on the upgraded data and writes an increment; the
	// operator turns on a V2.0-E setting the Schema 17 program does not know.
	s.monitor("workspace-create", "-workspace", "post-upgrade", "-name", "Post Upgrade")
	must(t, os.WriteFile(cfgPath, []byte(strings.Replace(oldCfg, "{", `{"deploy_mode": "shadow", "shadow_mode": true, `, 1)), 0o640))
	s.monitor("wal-status")

	// 4. Program-level rollback is refused before anything stops: schema 20
	//    cannot be opened by the Schema 17 program.
	out, err = s.script(newPkg, "rollback.sh", "--level", "program", "--to", "2.0.0-main17")
	if err == nil || !strings.Contains(out, "schema 20 is newer than 2.0.0-main17 supports (17)") {
		t.Fatalf("program rollback over schema 20: %v\n%s", err, out)
	}
	if s.link("current") != "releases/2.0.0-rc.e17new" {
		t.Fatal("refused rollback changed the program")
	}
	// Invalid arguments are refused before stop as well.
	if out, err := s.script(newPkg, "rollback.sh", "--level", "data", "--backup", filepath.Join(root, "nope"), "--with-program"); err == nil || strings.Contains(out, "journal phase=stopped") {
		t.Fatalf("missing backup: %v\n%s", err, out)
	}

	// 5. Data-level rollback with the old program: pre-upgrade data, old
	//    program, old configuration; the schema 20 database is kept.
	out = s.ok(newPkg, "rollback.sh", "--level", "data", "--backup", backup, "--with-program", "--to", "2.0.0-main17")
	if s.link("current") != "releases/2.0.0-main17" || headerSchema(t, dbPath) != 17 || read(t, cfgPath) != oldCfg {
		t.Fatalf("data rollback: current=%s schema=%d\n%s", s.link("current"), headerSchema(t, dbPath), out)
	}
	if bad := missingRows(before, mustDump(t, dbPath, cols17)); len(bad) > 0 {
		t.Fatalf("restored data lacks original rows: %v", bad)
	}
	kept, _ := filepath.Glob(filepath.Join(data, "pre-rollback-*", "monitor.db"))
	if len(kept) != 1 {
		t.Fatalf("replaced database not kept: %v", kept)
	}
	if headerSchema(t, kept[0]) != 20 || !hasWorkspace(t, kept[0], "post-upgrade") || hasWorkspace(t, dbPath, "post-upgrade") {
		t.Fatal("the kept database must hold the increments written after the upgrade, the restored one must not")
	}

	// The old program actually serves the restored data.
	serve := exec.Command(filepath.Join(root, "opt/monitor-v2/current/bin/monitor"), "serve", "-config", cfgPath)
	serve.Env = append(os.Environ(), "MONITOR_DATA_DIR="+data)
	must(t, serve.Start())
	defer func() { _ = serve.Process.Kill(); _ = serve.Wait() }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get("http://" + listen + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("old program not ready after rollback: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (s stage) monitorOK(t *testing.T, bin string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, append([]string{args[0], "-config", filepath.Join(s.root, "etc/monitor-v2/config.json")}, args[1:]...)...)
	cmd.Env = append(os.Environ(), "MONITOR_DATA_DIR="+filepath.Join(s.root, "var/lib/monitor-v2"), "MONITOR_PASSWORD=correct horse battery staple")
	cmd.Stdin = strings.NewReader("correct horse battery staple\ncorrect horse battery staple\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", filepath.Base(bin), args, err, out)
	}
	return string(out)
}

func mustDump(t *testing.T, path string, cols map[string][]string) tableDump {
	d, _ := dumpTables(t, path, cols)
	return d
}

func headerSchema(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	must(t, err)
	defer db.Close()
	var v int
	must(t, db.QueryRow(`PRAGMA user_version`).Scan(&v))
	return v
}

func hasWorkspace(t *testing.T, path, id string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	must(t, err)
	defer db.Close()
	var n int
	must(t, db.QueryRow(`SELECT count(*) FROM workspaces WHERE id = ?`, id).Scan(&n))
	return n == 1
}
