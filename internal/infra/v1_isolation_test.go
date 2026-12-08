package infra

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestV1PlayerPingDefaultIsolated verifies that V1 deployment assets keep
// PLAYER_PING_SCRAPE_INTERVAL at 5 s while V2 explicitly declares 2 s in
// deploy/v2/prometheus/v2-scrape.env.example and preserves explicit 5 s configs.
func TestV1PlayerPingDefaultIsolated(t *testing.T) {
	root := filepath.Join("..", "..")
	mustRead := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return string(b)
	}

	envExample := mustRead("librenms+grafana/.env.example")
	if !strings.Contains(envExample, "PLAYER_PING_SCRAPE_INTERVAL=5s") {
		t.Fatalf("V1 .env.example lost 5s default")
	}
	if strings.Contains(envExample, "PLAYER_PING_SCRAPE_INTERVAL=2s") {
		t.Fatalf("V1 .env.example silently changed to 2s")
	}

	compose := mustRead("librenms+grafana/docker-compose.yml")
	if strings.Count(compose, "${PLAYER_PING_SCRAPE_INTERVAL:-5s}") < 3 {
		t.Fatalf("V1 docker-compose.yml lost 5s default occurrences")
	}
	if strings.Contains(compose, "PLAYER_PING_SCRAPE_INTERVAL:-2s") {
		t.Fatalf("V1 docker-compose.yml silently changed default to 2s")
	}

	gen := mustRead("librenms+grafana/prometheus-gen-config.sh")
	if !strings.Contains(gen, `PLAYER_PING_SCRAPE_INTERVAL="${PLAYER_PING_SCRAPE_INTERVAL:-5s}"`) {
		t.Fatalf("V1 prometheus-gen-config.sh lost 5s default")
	}

	v2Env := mustRead("deploy/v2/prometheus/v2-scrape.env.example")
	for _, want := range []string{
		"PLAYER_PING_SCRAPE_INTERVAL=2s",
		"INFRA_PING_SCRAPE_INTERVAL=2s",
		"ISP_PING_SCRAPE_INTERVAL=1s",
	} {
		if !strings.Contains(v2Env, want) {
			t.Fatalf("deploy/v2/prometheus/v2-scrape.env.example missing %q", want)
		}
	}

	harnessBody, _, ok := strings.Cut(gen, "exec /bin/prometheus")
	if !ok {
		t.Fatalf("unexpected prometheus-gen-config.sh trailer")
	}
	harness := filepath.Join(t.TempDir(), "prometheus-gen-config.sh")
	if err := os.WriteFile(harness, []byte(harnessBody), 0o700); err != nil {
		t.Fatalf("write harness: %v", err)
	}
	runGen := func(extraEnv ...string) string {
		t.Helper()
		outPath := filepath.Join(t.TempDir(), "prometheus.yml")
		cmd := exec.Command("sh", harness)
		env := []string{
			"PATH=" + os.Getenv("PATH"),
			"PROMETHEUS_CONFIG_FILE=" + outPath,
		}
		cmd.Env = append(env, extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("prometheus-gen-config.sh failed: %v\n%s", err, out)
		}
		b, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read generated prometheus.yml: %v", err)
		}
		return string(b)
	}

	playerSection := func(yml string) string {
		idx := strings.Index(yml, `job_name: "player-ping"`)
		if idx < 0 {
			t.Fatalf("missing player-ping job in generated config")
		}
		end := idx + 120
		if end > len(yml) {
			end = len(yml)
		}
		return yml[idx:end]
	}

	if sec := playerSection(runGen()); !strings.Contains(sec, "scrape_interval: 5s") {
		t.Fatalf("V1 default run did not render 5s:\n%s", sec)
	}
	if sec := playerSection(runGen("PLAYER_PING_SCRAPE_INTERVAL=2s")); !strings.Contains(sec, "scrape_interval: 2s") {
		t.Fatalf("V2 2s override did not render 2s:\n%s", sec)
	}
	if sec := playerSection(runGen("PLAYER_PING_SCRAPE_INTERVAL=5s")); !strings.Contains(sec, "scrape_interval: 5s") {
		t.Fatalf("explicit 5s override did not render 5s:\n%s", sec)
	}
}
