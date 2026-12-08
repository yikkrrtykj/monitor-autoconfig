// Package v2deploy tests the V2 deployment scripts end to end in a staging
// root (--root, --no-systemd, --no-user): install, idempotent re-install,
// tampered package, upgrade with backup, program and data rollback and
// uninstall. The real binary is built twice with two versions.
package v2deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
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
