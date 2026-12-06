package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadAppliesDefaultsAndOverrides(t *testing.T) {
	path := write(t, `{"data_dir": "/var/lib/monitor", "session_idle_timeout": "10m"}`)
	cfg, err := Load(path, func(key string) string {
		if key == "MONITOR_LISTEN" {
			return "127.0.0.1:19000"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:19000" || cfg.SessionIdleTimeout.D() != 10*time.Minute || cfg.KioskMaxTTL.D() != 7*24*time.Hour {
		t.Fatalf("config: %+v", cfg)
	}
	if cfg.DatabasePath() != "/var/lib/monitor/monitor.db" || cfg.KeyDir() != "/var/lib/monitor/keys" {
		t.Fatal("derived paths")
	}
}

func TestValidationRejectsUnsafeOrInvalidValues(t *testing.T) {
	cases := map[string]string{
		"non-loopback":     `{"data_dir": "/d", "listen": "0.0.0.0:18090"}`,
		"hostname listen":  `{"data_dir": "/d", "listen": "localhost:18090"}`,
		"public ip":        `{"data_dir": "/d", "listen": "192.0.2.1:18090"}`,
		"relative dir":     `{"data_dir": "data"}`,
		"unknown field":    `{"data_dir": "/d", "lisen": "127.0.0.1:1"}`,
		"bad duration":     `{"data_dir": "/d", "write_timeout": 5}`,
		"idle > absolute":  `{"data_dir": "/d", "session_idle_timeout": "24h"}`,
		"revoked active":   `{"data_dir": "/d", "revoked_backup_keys": ["k1"]}`,
		"bad origin":       `{"data_dir": "/d", "allowed_origins": ["evil.example"]}`,
		"too many readers": `{"data_dir": "/d", "read_connections": 99}`,
		"two documents":    `{"data_dir": "/d"} {"data_dir": "/e"}`,
		"infra tick 0":     `{"data_dir": "/d", "infra_refresh_interval": "500ms"}`,
		"infra tick 31s":   `{"data_dir": "/d", "infra_refresh_interval": "31s"}`,
		"relative ap dir":  `{"data_dir": "/d", "infra_ap_target_dir": "targets"}`,
	}
	for name, body := range cases {
		if _, err := Load(write(t, body), nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Load(write(t, `{"data_dir": "/d", "listen": "[::1]:18090"}`), nil); err != nil {
		t.Fatalf("IPv6 loopback rejected: %v", err)
	}
	big := `{"data_dir": "/d", "log_level": "` + strings.Repeat("x", MaxFileBytes) + `"}`
	if _, err := Load(write(t, big), nil); err == nil || !strings.Contains(err.Error(), "1 MiB") {
		t.Fatalf("oversized config: %v", err)
	}
}
