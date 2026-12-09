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

func TestShadowModeHardBan(t *testing.T) {
	base := `"data_dir": "/var/lib/monitor-v2", "prometheus_url": "http://127.0.0.1:9090"`
	for name, body := range map[string]string{
		"v1 target dir":    `{` + base + `, "monitor_player_target_dir": "/etc/prometheus/targets/v2"}`,
		"docker volume":    `{` + base + `, "infra_ap_target_dir": "/var/lib/docker/volumes/x/_data"}`,
		"v1 deployment":    `{` + base + `, "monitor_custom_target_dir": "/opt/monitor/librenms+grafana/targets"}`,
		"collection scope": `{` + base + `, "collection_enabled": true, "collection_file": "/etc/monitor-v2/collection.json"}`,
	} {
		if _, err := Load(write(t, body), nil); err == nil || !strings.Contains(err.Error(), "shadow_mode") {
			t.Errorf("%s: %v", name, err)
		}
	}
	cfg, err := Load(write(t, `{`+base+`, "collection_enabled": true, "collection_file": "/etc/monitor-v2/collection.json", "shadow_collection_approved": true, "monitor_player_target_dir": "/var/lib/monitor-v2/targets/players"}`), nil)
	if err != nil || !cfg.ShadowMode {
		t.Fatalf("approved shadow config: %v", err)
	}
	// Leaving shadow mode needs the explicit flag and lifts only the ban.
	if _, err := Load(write(t, `{`+base+`, "shadow_mode": false, "collection_enabled": true, "collection_file": "/etc/monitor-v2/collection.json"}`), nil); err != nil {
		t.Fatalf("non-shadow config: %v", err)
	}
	// Shadow mode is never switched by the environment.
	cfg, err = Load(write(t, `{`+base+`}`), func(k string) string {
		if strings.Contains(k, "SHADOW") {
			return "false"
		}
		return ""
	})
	if err != nil || !cfg.ShadowMode {
		t.Fatalf("environment disabled shadow mode: %v", err)
	}

	// E-R01: Standalone deploy mode, NotificationsEnabled default false, non-overlapping dirs.
	if cfg.NotificationsEnabled || cfg.EffectiveDeployMode() != "shadow" {
		t.Fatalf("unexpected defaults: notifications_enabled=%v mode=%s", cfg.NotificationsEnabled, cfg.EffectiveDeployMode())
	}
	for name, body := range map[string]string{
		"bad deploy_mode":       `{` + base + `, "deploy_mode": "prod"}`,
		"shadow false mismatch": `{` + base + `, "deploy_mode": "shadow", "shadow_mode": false}`,
		"standalone shadow on":  `{` + base + `, "deploy_mode": "standalone", "shadow_mode": true}`,
		"infra dir in shadow":   `{` + base + `, "monitor_infra_target_dir": "/var/lib/monitor-v2/targets/infra"}`,
		"snmp dir in shadow":    `{` + base + `, "infra_snmp_target_dir": "/var/lib/monitor-v2/targets/snmp"}`,
		"overlap infra/snmp":    `{` + base + `, "deploy_mode": "standalone", "shadow_mode": false, "monitor_infra_target_dir": "/var/lib/monitor-v2/targets", "infra_snmp_target_dir": "/var/lib/monitor-v2/targets/snmp"}`,
	} {
		if _, err := Load(write(t, body), nil); err == nil {
			t.Errorf("%s: unexpectedly accepted", name)
		}
	}
	standalone, err := Load(write(t, `{`+base+`, "deploy_mode": "standalone", "shadow_mode": false, "monitor_infra_target_dir": "/var/lib/monitor-v2/targets/infra", "infra_snmp_target_dir": "/var/lib/monitor-v2/targets/snmp", "monitor_custom_target_dir": "/var/lib/monitor-v2/targets/custom", "monitor_player_target_dir": "/var/lib/monitor-v2/targets/players"}`), nil)
	if err != nil {
		t.Fatalf("standalone config rejected: %v", err)
	}
	if standalone.EffectiveDeployMode() != "standalone" || standalone.NotificationsEnabled {
		t.Fatalf("standalone defaults wrong: %+v", standalone)
	}
}
