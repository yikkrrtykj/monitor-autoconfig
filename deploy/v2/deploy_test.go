// Package v2deploy tests the V2 deployment scripts end to end in a staging
// root (--root, --no-systemd, --no-user): install, idempotent re-install,
// tampered package, upgrade with backup, program and data rollback and
// uninstall. The real binary is built twice with two versions.
package v2deploy

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	_ "modernc.org/sqlite"
)

func repoRoot(t *testing.T) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// makePackage builds a release package directory like build-release.sh.
func makePackage(t *testing.T, version string) string {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	root := repoRoot(t)
	pkg := filepath.Join(t.TempDir(), "monitor-v2-"+version)
	must(t, os.MkdirAll(filepath.Join(pkg, "bin"), 0o755))
	build := exec.Command("go", "build", "-trimpath", "-ldflags", "-X main.version="+version, "-o", filepath.Join(pkg, "bin", "monitor"), "./cmd/monitor")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	src := filepath.Join(root, "deploy", "v2")
	must(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		dst := filepath.Join(pkg, "deploy", rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, _ := d.Info()
		return os.WriteFile(dst, raw, info.Mode().Perm())
	}))
	writeSums(t, pkg)
	return pkg
}

func writeSums(t *testing.T, pkg string) {
	var lines []string
	must(t, filepath.WalkDir(pkg, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Base(path) == "SHA256SUMS" {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		rel, _ := filepath.Rel(pkg, path)
		lines = append(lines, hex.EncodeToString(sum[:])+"  "+rel)
		return nil
	}))
	sort.Strings(lines)
	must(t, os.WriteFile(filepath.Join(pkg, "SHA256SUMS"), []byte(strings.Join(lines, "\n")+"\n"), 0o644))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type stage struct {
	t    *testing.T
	root string
}

func (s stage) script(pkg, name string, args ...string) (string, error) {
	cmd := exec.Command("bash", append([]string{filepath.Join(pkg, "deploy", name), "--root", s.root, "--no-systemd", "--no-user"}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s stage) ok(pkg, name string, args ...string) string {
	s.t.Helper()
	out, err := s.script(pkg, name, args...)
	if err != nil {
		s.t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return out
}

func (s stage) try(args ...string) (string, error) {
	cmd := exec.Command(filepath.Join(s.root, "opt/monitor-v2/current/bin/monitor"), append([]string{args[0], "-config", filepath.Join(s.root, "etc/monitor-v2/config.json")}, args[1:]...)...)
	cmd.Env = append(os.Environ(), "MONITOR_DATA_DIR="+filepath.Join(s.root, "var/lib/monitor-v2"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s stage) monitor(args ...string) string {
	s.t.Helper()
	out, err := s.try(args...)
	if err != nil {
		s.t.Fatalf("monitor %v: %v\n%s", args, err, out)
	}
	return out
}

func (s stage) link(name string) string {
	target, err := os.Readlink(filepath.Join(s.root, "opt/monitor-v2", name))
	if err != nil {
		return ""
	}
	return target
}

func read(t *testing.T, path string) string {
	raw, err := os.ReadFile(path)
	must(t, err)
	return string(raw)
}

func TestDeployLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary twice")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not available")
	}
	v1, v2 := makePackage(t, "2.0.0-rc.test1"), makePackage(t, "2.0.0-rc.test2")
	s := stage{t: t, root: t.TempDir()}
	data := filepath.Join(s.root, "var/lib/monitor-v2")
	cfgPath := filepath.Join(s.root, "etc/monitor-v2/config.json")

	// Install: shadow mode, loopback, 1 s compute, V2 scrape profile.
	s.ok(v1, "install.sh")
	if s.link("current") != "releases/2.0.0-rc.test1" {
		t.Fatalf("current: %q", s.link("current"))
	}
	cfg := read(t, cfgPath)
	for _, want := range []string{`"shadow_mode": true`, `"127.0.0.1:8080"`, `"monitor_refresh_interval": "1s"`} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("config lacks %s:\n%s", want, cfg)
		}
	}
	if !strings.Contains(read(t, filepath.Join(s.root, "etc/monitor-v2/v2-scrape.env")), "PLAYER_PING_SCRAPE_INTERVAL=2s") {
		t.Fatal("scrape profile not installed")
	}
	if _, err := os.Stat(filepath.Join(data, "monitor.db")); err != nil {
		t.Fatal("database not migrated")
	}
	if info, _ := os.Stat(data); info.Mode().Perm() != 0o700 {
		t.Fatalf("data dir mode %v", info.Mode())
	}

	// Idempotent: a re-install keeps an edited configuration.
	must(t, os.WriteFile(cfgPath, []byte(strings.Replace(cfg, "127.0.0.1:8080", "127.0.0.1:8099", 1)), 0o640))
	s.ok(v1, "install.sh")
	if !strings.Contains(read(t, cfgPath), "8099") {
		t.Fatal("re-install overwrote the configuration")
	}
	// A different version is an upgrade, not an install.
	if out, err := s.script(v2, "install.sh"); err == nil || !strings.Contains(out, "upgrade.sh") {
		t.Fatalf("install over another version: %v %s", err, out)
	}
	// A tampered package is refused before anything changes.
	bad := makePackage(t, "2.0.0-rc.test9")
	must(t, os.WriteFile(filepath.Join(bad, "deploy", "config.example.json"), []byte(`{"shadow_mode": false}`), 0o644))
	if out, err := s.script(bad, "upgrade.sh"); err == nil || !strings.Contains(out, "checksum") {
		t.Fatalf("tampered package: %v %s", err, out)
	}

	s.monitor("workspace-create", "-workspace", "before", "-name", "Before")

	// Sampling profile: planned read-only, refused in shadow mode, applied
	// only with the explicit cut-over flag (dry run here: no Docker).
	v1dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(v1dir, "docker-compose.yml"), []byte("services: {}\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(v1dir, ".env"), []byte("PLAYER_PING_SCRAPE_INTERVAL=5s\n"), 0o644))
	plan := s.ok(v1, "scrape-profile.sh", "plan", "--v1-dir", v1dir)
	if !strings.Contains(plan, "PLAYER_PING_SCRAPE_INTERVAL    5s           2s") {
		t.Fatalf("plan:\n%s", plan)
	}
	if out, err := s.script(v1, "scrape-profile.sh", "apply", "--v1-dir", v1dir); err == nil || !strings.Contains(out, "confirm-cutover") {
		t.Fatalf("unconfirmed apply: %v %s", err, out)
	}
	if out, err := s.script(v1, "scrape-profile.sh", "apply", "--v1-dir", v1dir, "--confirm-cutover"); err == nil || !strings.Contains(out, "shadow mode") {
		t.Fatalf("apply in shadow mode: %v %s", err, out)
	}
	shadowOff := strings.Replace(read(t, cfgPath), `"shadow_mode": true`, `"shadow_mode": false`, 1)
	must(t, os.WriteFile(cfgPath, []byte(shadowOff), 0o640))
	out := s.ok(v1, "scrape-profile.sh", "apply", "--v1-dir", v1dir, "--confirm-cutover", "--dry-run")
	if !strings.Contains(out, "--env-file "+filepath.Join(v1dir, ".env")+" --env-file "+filepath.Join(s.root, "etc/monitor-v2/v2-scrape.env")+" up -d --no-deps prometheus bigscreen") {
		t.Fatalf("apply command:\n%s", out)
	}
	must(t, os.WriteFile(cfgPath, []byte(strings.Replace(shadowOff, `"shadow_mode": false`, `"shadow_mode": true`, 1)), 0o640))
	if raw := read(t, filepath.Join(v1dir, ".env")); raw != "PLAYER_PING_SCRAPE_INTERVAL=5s\n" {
		t.Fatal("V1 environment file changed")
	}

	// Upgrade: backup first, previous kept.
	out = s.ok(v2, "upgrade.sh")
	if s.link("current") != "releases/2.0.0-rc.test2" || s.link("previous") != "releases/2.0.0-rc.test1" {
		t.Fatalf("links after upgrade: %s %s\n%s", s.link("current"), s.link("previous"), out)
	}
	log := read(t, filepath.Join(data, "deploy.log"))
	backup := ""
	for _, f := range strings.Fields(log) {
		if strings.HasPrefix(f, "backup=") {
			backup = strings.TrimPrefix(f, "backup=")
		}
	}
	if backup == "" || !strings.Contains(log, "upgrade-done") {
		t.Fatalf("deploy log:\n%s", log)
	}
	if got := s.ok(v2, "upgrade.sh"); !strings.Contains(got, "nothing to do") {
		t.Fatalf("repeated upgrade: %s", got)
	}

	// Program rollback (same schema).
	s.ok(v2, "rollback.sh", "--level", "program")
	if s.link("current") != "releases/2.0.0-rc.test1" {
		t.Fatalf("program rollback: %s", s.link("current"))
	}

	// Data rollback: a Workspace created after the backup disappears; the
	// replaced database is kept aside.
	s.monitor("workspace-create", "-workspace", "after", "-name", "After")
	s.ok(v2, "rollback.sh", "--level", "data", "--backup", backup)
	list, _ := filepath.Glob(filepath.Join(data, "pre-rollback-*", "monitor.db"))
	if len(list) != 1 {
		t.Fatalf("previous database not kept: %v", list)
	}
	if _, err := s.script(v2, "rollback.sh", "--level", "data", "--backup", filepath.Join(s.root, "nope")); err == nil {
		t.Fatal("missing backup accepted")
	}
	if out := s.monitor("workspace-create", "-workspace", "after", "-name", "After"); !strings.Contains(out, "after") {
		t.Fatalf("restored database still has the later Workspace: %s", out)
	}
	if _, err := s.try("workspace-create", "-workspace", "before", "-name", "x"); err == nil {
		t.Fatal("the Workspace from before the backup is missing in the restored database")
	}

	// Uninstall keeps data and configuration; purge needs confirmation.
	if out, err := s.script(v2, "uninstall.sh", "--purge-data"); err == nil || !strings.Contains(out, "confirm-host") {
		t.Fatalf("unconfirmed purge: %v %s", err, out)
	}
	s.ok(v2, "uninstall.sh")
	if _, err := os.Stat(filepath.Join(s.root, "opt/monitor-v2")); !os.IsNotExist(err) {
		t.Fatal("program not removed")
	}
	for _, keep := range []string{cfgPath, filepath.Join(data, "monitor.db"), backup} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("uninstall removed %s", keep)
		}
	}
	// Re-install over kept data works and keeps the configuration.
	s.ok(v1, "install.sh")
	if !strings.Contains(read(t, cfgPath), "8099") {
		t.Fatal("re-install after uninstall overwrote the configuration")
	}
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	must(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, info.Mode().Perm())
	}))
}

func clonePackage(t *testing.T, srcPkg, newVersion string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "monitor-v2-"+newVersion)
	copyDir(t, srcPkg, dst)
	must(t, os.MkdirAll(filepath.Join(dst, "docs"), 0o755))
	must(t, os.WriteFile(filepath.Join(dst, "docs", "RELEASE"), []byte("version="+newVersion+"\n"), 0o644))
	writeSums(t, dst)
	return dst
}

func makeStandaloneMockPackage(t *testing.T, version string) string {
	t.Helper()
	pkg := makePackage(t, version)
	mockBin := "#!/usr/bin/env bash\nexit 0\n"
	for _, name := range []string{"prometheus", "promtool", "blackbox_exporter", "snmp_exporter"} {
		must(t, os.WriteFile(filepath.Join(pkg, "bin", name), []byte(mockBin), 0o755))
	}
	must(t, os.WriteFile(filepath.Join(pkg, "deploy", "standalone", "snmp-upstream.yml"), []byte("modules:\n  if_mib:\n    walk:\n      - 1.3.6.1.2.1.2.2\n"), 0o644))
	writeSums(t, pkg)
	return pkg
}

func runScriptEnv(env []string, scriptPath string, args ...string) (string, error) {
	cmd := exec.Command("bash", append([]string{scriptPath}, args...)...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestStandaloneInstallScrapeProfileAndSystemdVerify(t *testing.T) {
	if testing.Short() {
		t.Skip("builds monitor binary")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not available")
	}

	// Missing standalone exporter binaries must fail closed in standalone mode.
	shadowOnlyPkg := makePackage(t, "2.0.0-rc.shadowonly")
	root := t.TempDir()
	s := stage{t: t, root: root}
	if out, err := s.script(shadowOnlyPkg, "install.sh", "--mode", "standalone"); err == nil || !strings.Contains(out, "missing standalone binaries") {
		t.Fatalf("expected standalone install without exporters to fail closed: err=%v out=%s", err, out)
	}

	var reloadHits atomic.Int32
	promReloadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/-/reload" {
			reloadHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer promReloadSrv.Close()
	promListen := strings.TrimPrefix(promReloadSrv.URL, "http://")

	standalonePkg := makeStandaloneMockPackage(t, "2.0.0-rc.standalone1")
	s = stage{t: t, root: t.TempDir()}
	s.ok(standalonePkg, "install.sh",
		"--mode", "standalone",
		"--prom-listen", promListen,
		"--blackbox-listen", "127.0.0.1:29115",
		"--snmp-listen", "127.0.0.1:29116",
	)

	etc := filepath.Join(s.root, "etc/monitor-v2")
	data := filepath.Join(s.root, "var/lib/monitor-v2")
	unitDir := filepath.Join(s.root, "etc/systemd/system")

	cfgText := read(t, filepath.Join(etc, "config.json"))
	for _, want := range []string{
		`"deploy_mode": "standalone"`,
		`"shadow_mode": false`,
		`"notifications_enabled": false`,
		`"prometheus_url": "http://` + promListen + `"`,
		`"monitor_custom_target_dir"`,
		`"monitor_player_target_dir"`,
		`"monitor_infra_target_dir"`,
		`"infra_snmp_target_dir"`,
	} {
		if !strings.Contains(cfgText, want) {
			t.Fatalf("standalone config missing %s:\n%s", want, cfgText)
		}
	}
	if strings.Contains(cfgText, "infra_ap_target_dir") {
		t.Fatalf("standalone config must keep AP auto-publication off:\n%s", cfgText)
	}

	promCfg := read(t, filepath.Join(etc, "prometheus/prometheus.yml"))
	for _, want := range []string{promListen, "127.0.0.1:29115", "127.0.0.1:29116", filepath.Join(etc, "prometheus/monitor-v2.rules.yml")} {
		if !strings.Contains(promCfg, want) {
			t.Fatalf("prometheus.yml missing %s", want)
		}
	}
	for _, reqFile := range []string{
		filepath.Join(etc, "monitor.json"),
		filepath.Join(etc, "infra.json"),
		filepath.Join(etc, "prometheus/monitor-v2.rules.yml"),
		filepath.Join(etc, "blackbox/config.yml"),
		filepath.Join(etc, "snmp/upstream.yml"),
		filepath.Join(etc, "snmp/modules.yml"),
		filepath.Join(etc, "snmp/auth.yml"),
	} {
		if _, err := os.Stat(reqFile); err != nil {
			t.Fatalf("missing standalone file %s: %v", reqFile, err)
		}
	}
	if info, err := os.Stat(filepath.Join(etc, "snmp/auth.yml")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected snmp/auth.yml mode 0600, got err=%v mode=%v", err, info.Mode())
	}

	unitNames := []string{
		"monitor-v2.service",
		"monitor-v2-prometheus.service",
		"monitor-v2-blackbox.service",
		"monitor-v2-snmp-exporter.service",
	}
	for _, name := range unitNames {
		if _, err := os.Stat(filepath.Join(unitDir, name)); err != nil {
			t.Fatalf("missing unit %s: %v", name, err)
		}
	}

	// Standalone scrape-profile works without --v1-dir, reloads via HTTP, and refuses revert.
	planOut := s.ok(standalonePkg, "scrape-profile.sh", "plan")
	if !strings.Contains(planOut, "infra-isp-ping") || !strings.Contains(planOut, "isolated Standalone stack") {
		t.Fatalf("unexpected standalone scrape-profile plan output:\n%s", planOut)
	}
	s.ok(standalonePkg, "scrape-profile.sh", "apply")
	if reloadHits.Load() != 1 {
		t.Fatalf("expected 1 Prometheus reload hit, got %d", reloadHits.Load())
	}
	if out, err := s.script(standalonePkg, "scrape-profile.sh", "revert"); err == nil || !strings.Contains(out, "V1 docker-compose") {
		t.Fatalf("expected standalone revert rejection, err=%v out=%s", err, out)
	}

	// Real systemd-analyze verify against rendered unit templates.
	if saPath, err := exec.LookPath("systemd-analyze"); err == nil {
		curUser, uErr := user.Current()
		must(t, uErr)
		verifyDir := t.TempDir()
		var verifyUnits []string
		_, lookupErr := user.Lookup("monitor-v2")
		for _, name := range unitNames {
			txt := read(t, filepath.Join(unitDir, name))
			if lookupErr != nil {
				txt = strings.ReplaceAll(txt, "User=monitor-v2", "User="+curUser.Username)
				txt = strings.ReplaceAll(txt, "Group=monitor-v2", "Group="+curUser.Username)
			}
			dst := filepath.Join(verifyDir, name)
			must(t, os.WriteFile(dst, []byte(txt), 0o644))
			verifyUnits = append(verifyUnits, dst)
		}
		args := append([]string{"verify", "--man=no", "--generators=no", "--recursive-errors=no"}, verifyUnits...)
		out, vErr := exec.Command(saPath, args...).CombinedOutput()
		if vErr != nil {
			t.Fatalf("systemd-analyze verify failed: %v\n%s", vErr, out)
		}
	}

	// Uninstall removes all 4 units while keeping data/config.
	s.ok(standalonePkg, "uninstall.sh")
	for _, name := range unitNames {
		if _, err := os.Stat(filepath.Join(unitDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected unit %s to be removed on uninstall", name)
		}
	}
	if _, err := os.Stat(filepath.Join(data, "monitor.db")); err != nil {
		t.Fatalf("expected monitor.db preserved after non-purge uninstall: %v", err)
	}

	// Purge uninstall requires external verified backup + confirm-host and exports keys.
	s.ok(standalonePkg, "install.sh", "--mode", "standalone")
	backupJSON := s.monitor("backup-create")
	var backupResp struct {
		Path string `json:"path"`
	}
	must(t, json.Unmarshal([]byte(backupJSON), &backupResp))
	if backupResp.Path == "" {
		t.Fatalf("empty backup path in %s", backupJSON)
	}
	hostName, err := os.Hostname()
	must(t, err)
	if out, err := s.script(standalonePkg, "uninstall.sh", "--purge-data", "--confirm-host", hostName, "--backup", backupResp.Path); err == nil || !strings.Contains(out, "outside the data directory") {
		t.Fatalf("expected purge with inside-data backup to fail: err=%v out=%s", err, out)
	}
	extBackup := filepath.Join(t.TempDir(), "ext-backup")
	copyDir(t, backupResp.Path, extBackup)
	s.ok(standalonePkg, "uninstall.sh", "--purge-data", "--confirm-host", hostName, "--backup", extBackup)
	if info, err := os.Stat(extBackup + ".keys"); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected exported backup keys dir at %s.keys with 0700, got err=%v", extBackup, err)
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatalf("expected data dir removed after confirmed purge")
	}
}

func TestCrossVersionUpgradeRollbackPreStopAndLock(t *testing.T) {
	if testing.Short() {
		t.Skip("builds monitor binary")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not available")
	}
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock not available")
	}

	var readyzHits atomic.Int32
	readySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			readyzHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer readySrv.Close()
	listenAddr := strings.TrimPrefix(readySrv.URL, "http://")

	pkg1 := makePackage(t, "2.0.0-rc.e1")
	pkg2 := clonePackage(t, pkg1, "2.0.0-rc.e2")
	pkg3 := clonePackage(t, pkg1, "2.0.0-rc.e3")

	root := t.TempDir()
	etc := filepath.Join(root, "etc/monitor-v2")
	data := filepath.Join(root, "var/lib/monitor-v2")
	must(t, os.MkdirAll(etc, 0o750))
	must(t, os.MkdirAll(data, 0o700))

	cfgPath := filepath.Join(etc, "config.json")
	must(t, os.WriteFile(cfgPath, []byte(`{
  "deploy_mode": "shadow",
  "listen": "`+listenAddr+`",
  "data_dir": "`+data+`",
  "shadow_mode": true,
  "notifications_enabled": false
}
`), 0o640))

	// Seed genuine Schema 17 DB via internal/storage.CreateAtVersion and populate legacy workspace row.
	dbPath := filepath.Join(data, "monitor.db")
	must(t, storage.CreateAtVersion(context.Background(), dbPath, 17))
	db, err := sql.Open("sqlite", dbPath)
	must(t, err)
	_, err = db.Exec(`INSERT INTO workspaces (id, name, mode, status, config_revision, created_at) VALUES ('legacy-ws', 'Legacy WS', 'live', 'active', 0, '2026-12-01T00:00:00Z')`)
	must(t, err)
	_, err = db.Exec(`INSERT OR IGNORE INTO workspace_lifecycle (workspace_id, state, generation, updated_at, updated_by) VALUES ('legacy-ws', 'active', 1, '2026-12-08T00:00:00Z', 'seed')`)
	must(t, err)
	must(t, db.Close())

	// Pre-migration read-only schema-check must report 17 -> 20 cleanly and create no WAL/SHM.
	scCmd := exec.Command(filepath.Join(pkg1, "bin", "monitor"), "schema-check", "-config", cfgPath)
	scOut, err := scCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("schema-check failed on schema 17 DB: %v\n%s", err, scOut)
	}
	var sc struct {
		Exists         bool `json:"exists"`
		SchemaVersion  int  `json:"schema_version"`
		BinarySchema   int  `json:"binary_schema"`
		Compatible     bool `json:"compatible"`
		NeedsMigration bool `json:"needs_migration"`
		SchemaTooNew   bool `json:"schema_too_new"`
	}
	must(t, json.Unmarshal(scOut, &sc))
	if !sc.Exists || sc.SchemaVersion != 17 || sc.BinarySchema != 20 || !sc.Compatible || !sc.NeedsMigration || sc.SchemaTooNew {
		t.Fatalf("unexpected schema-check output for schema 17 DB: %+v", sc)
	}
	for _, extra := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if _, err := os.Stat(extra); !os.IsNotExist(err) {
			t.Fatalf("read-only schema-check unexpectedly created %s", extra)
		}
	}

	// Install pkg1 over seeded Schema 17 DB: migrates cleanly 17 -> 20 keeping legacy-ws.
	s := stage{t: t, root: root}
	s.ok(pkg1, "install.sh")

	db, err = sql.Open("sqlite", dbPath)
	must(t, err)
	var wsName string
	must(t, db.QueryRow(`SELECT name FROM workspaces WHERE id = 'legacy-ws'`).Scan(&wsName))
	if wsName != "Legacy WS" {
		t.Fatalf("legacy-ws missing/corrupted after 17->20 migration: %q", wsName)
	}
	var dummy int
	must(t, db.QueryRow(`SELECT COUNT(*) FROM notification_deliveries WHERE lifecycle_generation >= 0`).Scan(&dummy))
	if _, err := db.Exec(`SELECT completeness, metrics_included FROM workspace_archives LIMIT 1`); err != nil {
		t.Fatalf("schema 19 archive columns missing after upgrade migration: %v", err)
	}
	must(t, db.Close())

	// Prepare mock systemctl in PATH so systemd-enabled upgrade/rollback flows run without root.
	mockBin := t.TempDir()
	sysLog := filepath.Join(t.TempDir(), "systemctl.log")
	mockSys := "#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> \"" + sysLog + "\"\nexit 0\n"
	must(t, os.WriteFile(filepath.Join(mockBin, "systemctl"), []byte(mockSys), 0o755))
	testEnv := append(os.Environ(), "PATH="+mockBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Upgrade pkg1 -> pkg2 using effective_listen from config.json (no --listen passed).
	readyzHits.Store(0)
	upOut, err := runScriptEnv(testEnv, filepath.Join(pkg2, "deploy", "upgrade.sh"), "--root", root, "--no-user")
	if err != nil {
		t.Fatalf("upgrade.sh with mock systemctl failed: %v\n%s", err, upOut)
	}
	if readyzHits.Load() < 1 {
		t.Fatalf("expected wait_ready to hit effective_listen %s/readyz", listenAddr)
	}
	if s.link("current") != "releases/2.0.0-rc.e2" || s.link("previous") != "releases/2.0.0-rc.e1" {
		t.Fatalf("unexpected links after upgrade: cur=%s prev=%s", s.link("current"), s.link("previous"))
	}

	deployLog := read(t, filepath.Join(data, "deploy.log"))
	backupDir := ""
	for _, f := range strings.Fields(deployLog) {
		if strings.HasPrefix(f, "backup=") {
			backupDir = strings.TrimPrefix(f, "backup=")
		}
	}
	if backupDir == "" {
		t.Fatalf("backup path missing from deploy.log:\n%s", deployLog)
	}

	// Mutate schema version > binary (21) and verify BOTH upgrade.sh and rollback.sh fail BEFORE systemctl stop.
	s.monitor("workspace-create", "-workspace", "post-upgrade", "-name", "PostUpgrade")
	db, err = sql.Open("sqlite", dbPath)
	must(t, err)
	_, err = db.Exec(`PRAGMA user_version = 21`)
	must(t, err)
	must(t, db.Close())

	must(t, os.WriteFile(sysLog, nil, 0o644))
	if out, err := runScriptEnv(testEnv, filepath.Join(pkg3, "deploy", "upgrade.sh"), "--root", root, "--no-user"); err == nil {
		t.Fatalf("expected upgrade.sh to fail on schema 21:\n%s", out)
	}
	if out, err := runScriptEnv(testEnv, filepath.Join(pkg2, "deploy", "rollback.sh"), "--root", root, "--no-user", "--level", "program"); err == nil {
		t.Fatalf("expected program rollback to fail on schema 21:\n%s", out)
	}
	if got := read(t, sysLog); strings.Contains(got, "stop") {
		t.Fatalf("pre-stop schema check failed to guard systemctl stop:\n%s", got)
	}

	// Restore schema version = 20 and verify data rollback with missing/tampered backup also fails BEFORE stop.
	db, err = sql.Open("sqlite", dbPath)
	must(t, err)
	_, err = db.Exec(`PRAGMA user_version = 20`)
	must(t, err)
	must(t, db.Close())

	tamperedBackup := filepath.Join(t.TempDir(), "tampered-backup")
	copyDir(t, backupDir, tamperedBackup)
	must(t, os.WriteFile(filepath.Join(tamperedBackup, "manifest.json"), []byte(`{"tampered":true}`), 0o644))

	must(t, os.WriteFile(sysLog, nil, 0o644))
	if _, err := runScriptEnv(testEnv, filepath.Join(pkg2, "deploy", "rollback.sh"), "--root", root, "--no-user", "--level", "data", "--backup", filepath.Join(root, "does-not-exist")); err == nil {
		t.Fatal("expected missing backup to fail")
	}
	if out, err := runScriptEnv(testEnv, filepath.Join(pkg2, "deploy", "rollback.sh"), "--root", root, "--no-user", "--level", "data", "--backup", tamperedBackup); err == nil {
		t.Fatalf("expected tampered backup to fail:\n%s", out)
	}
	if got := read(t, sysLog); strings.Contains(got, "stop") {
		t.Fatalf("tampered/missing backup stopped running service:\n%s", got)
	}

	// Valid data rollback --with-program succeeds, preserves pre-rollback-*, rolls current back, checks readyz.
	readyzHits.Store(0)
	rbOut, err := runScriptEnv(testEnv, filepath.Join(pkg2, "deploy", "rollback.sh"), "--root", root, "--no-user", "--level", "data", "--backup", backupDir, "--with-program")
	if err != nil {
		t.Fatalf("valid data rollback --with-program failed: %v\n%s", err, rbOut)
	}
	if readyzHits.Load() < 1 {
		t.Fatalf("expected rollback wait_ready to hit effective_listen %s/readyz", listenAddr)
	}
	if s.link("current") != "releases/2.0.0-rc.e1" {
		t.Fatalf("expected program rolled back to e1, got %s", s.link("current"))
	}
	preList, _ := filepath.Glob(filepath.Join(data, "pre-rollback-*", "monitor.db"))
	if len(preList) != 1 {
		t.Fatalf("expected 1 preserved pre-rollback DB copy, got %v", preList)
	}
	// post-upgrade workspace should be reverted; legacy-ws must still exist.
	if out := s.monitor("workspace-create", "-workspace", "post-upgrade", "-name", "PostUpgrade2"); !strings.Contains(out, "post-upgrade") {
		t.Fatalf("post-upgrade workspace still existed after data rollback: %s", out)
	}
	if _, err := s.try("workspace-create", "-workspace", "legacy-ws", "-name", "x"); err == nil {
		t.Fatal("legacy-ws unexpectedly missing after data rollback")
	}

	// Deploy lock contention: while .deploy.lock is held, install/upgrade/rollback/uninstall fail before stopping.
	must(t, os.WriteFile(sysLog, nil, 0o644))
	lockFile, err := os.OpenFile(filepath.Join(data, ".deploy.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)
	must(t, syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	for _, check := range []struct {
		pkg  string
		args []string
	}{
		{pkg1, []string{"install.sh", "--root", root, "--no-user"}},
		{pkg3, []string{"upgrade.sh", "--root", root, "--no-user"}},
		{pkg2, []string{"rollback.sh", "--root", root, "--no-user", "--level", "program"}},
		{pkg2, []string{"uninstall.sh", "--root", root, "--no-user"}},
	} {
		out, err := runScriptEnv(testEnv, filepath.Join(check.pkg, "deploy", check.args[0]), check.args[1:]...)
		if err == nil || !strings.Contains(out, ".deploy.lock") {
			_ = lockFile.Close()
			t.Fatalf("expected lock contention failure for %v, got err=%v out=%s", check.args, err, out)
		}
	}
	_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	must(t, lockFile.Close())
	if got := read(t, sysLog); strings.Contains(got, "stop") {
		t.Fatalf("lock-blocked scripts invoked systemctl stop:\n%s", got)
	}
}
