// Package config loads and validates the V2 runtime configuration.
//
// V2.0-A runs only as an isolated instance: the listener must be a loopback
// address and the data directory must be an absolute local path.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/logging"
)

// MaxFileBytes bounds the configuration file size.
const MaxFileBytes = 1 << 20

// Duration is a JSON string duration such as "30m".
type Duration time.Duration

func (d *Duration) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("duration must be a string: %w", err)
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return err
	}
	*d = Duration(parsed)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// D returns the time.Duration value.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Config is the complete runtime configuration.
type Config struct {
	Listen          string   `json:"listen"`
	DataDir         string   `json:"data_dir"`
	LogLevel        string   `json:"log_level"`
	AllowedOrigins  []string `json:"allowed_origins"`
	SecureCookies   bool     `json:"secure_cookies"`
	ShutdownTimeout Duration `json:"shutdown_timeout"`
	WriteTimeout    Duration `json:"write_timeout"`
	BusyTimeout     Duration `json:"busy_timeout"`
	ReadConnections int      `json:"read_connections"`

	SessionIdleTimeout     Duration `json:"session_idle_timeout"`
	SessionAbsoluteTimeout Duration `json:"session_absolute_timeout"`
	KioskMaxTTL            Duration `json:"kiosk_max_ttl"`
	KioskSessionTTL        Duration `json:"kiosk_session_ttl"`
	LoginMaxFailures       int      `json:"login_max_failures"`
	LoginLockout           Duration `json:"login_lockout"`

	BackupKeyID       string   `json:"backup_key_id"`
	RevokedBackupKeys []string `json:"revoked_backup_keys"`

	SourceMaxAge Duration `json:"source_max_age"`
	SnapshotTTL  Duration `json:"snapshot_ttl"`
	// SnapshotRefreshInterval re-checks every Workspace snapshot so freshness
	// moves with time even without data changes (must be < snapshot_ttl).
	SnapshotRefreshInterval Duration `json:"snapshot_refresh_interval"`

	// AllowedHosts restricts the HTTP Host header; empty allows any.
	AllowedHosts []string `json:"allowed_hosts"`
	// LoginClientBurst / LoginClientRefill rate-limit login attempts per
	// client address (loopback is one client).
	LoginClientBurst  int      `json:"login_client_burst"`
	LoginClientRefill Duration `json:"login_client_refill"`

	// BackupMaxBytes bounds the database size for the in-memory deep check
	// of backup-verify (about 2x memory). Backup creation streams and is not
	// limited by it.
	BackupMaxBytes int64 `json:"backup_max_bytes"`
	// AuditMaxRows / AuditMaxAge bound audit retention (anchored pruning).
	AuditMaxRows int64    `json:"audit_max_rows"`
	AuditMaxAge  Duration `json:"audit_max_age"`
}

// Default returns the defaults used for any field the file omits.
func Default() Config {
	return Config{
		Listen:                  "127.0.0.1:18090",
		LogLevel:                "info",
		ShutdownTimeout:         Duration(10 * time.Second),
		WriteTimeout:            Duration(5 * time.Second),
		BusyTimeout:             Duration(2 * time.Second),
		ReadConnections:         4,
		SessionIdleTimeout:      Duration(30 * time.Minute),
		SessionAbsoluteTimeout:  Duration(12 * time.Hour),
		KioskMaxTTL:             Duration(7 * 24 * time.Hour),
		KioskSessionTTL:         Duration(12 * time.Hour),
		LoginMaxFailures:        5,
		LoginLockout:            Duration(15 * time.Minute),
		BackupKeyID:             "k1",
		SourceMaxAge:            Duration(2 * time.Minute),
		SnapshotTTL:             Duration(30 * time.Second),
		SnapshotRefreshInterval: Duration(10 * time.Second),
		LoginClientBurst:        30,
		LoginClientRefill:       Duration(2 * time.Second),
		BackupMaxBytes:          256 << 20,
		AuditMaxRows:            1_000_000,
		AuditMaxAge:             Duration(400 * 24 * time.Hour),
	}
}

// Load reads a JSON configuration file (unknown fields rejected), applies
// MONITOR_LISTEN / MONITOR_DATA_DIR overrides and validates the result.
func Load(path string, getenv func(string) string) (Config, error) {
	cfg := Default()
	if path != "" {
		file, err := os.Open(path)
		if err != nil {
			return Config{}, fmt.Errorf("open config: %w", err)
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, MaxFileBytes+1))
		if err != nil {
			return Config{}, fmt.Errorf("read config: %w", err)
		}
		if len(raw) > MaxFileBytes {
			return Config{}, errors.New("config file exceeds 1 MiB")
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&cfg); err != nil {
			return Config{}, fmt.Errorf("decode config: %w", err)
		}
		if decoder.More() {
			return Config{}, errors.New("config must contain a single JSON object")
		}
	}
	if getenv != nil {
		if value := getenv("MONITOR_LISTEN"); value != "" {
			cfg.Listen = value
		}
		if value := getenv("MONITOR_DATA_DIR"); value != "" {
			cfg.DataDir = value
		}
	}
	return cfg, cfg.Validate()
}

// Validate checks every field. It never relaxes the loopback-only rule.
func (c Config) Validate() error {
	var problems []string
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil || port == "" {
		problems = append(problems, "listen must be host:port")
	} else if addr, err := netip.ParseAddr(host); err != nil || !addr.IsLoopback() {
		problems = append(problems, "listen must be a loopback IP address in V2.0-A")
	}
	if c.DataDir == "" || !filepath.IsAbs(c.DataDir) {
		problems = append(problems, "data_dir must be an absolute path")
	}
	if _, ok := logging.ParseLevel(c.LogLevel); !ok {
		problems = append(problems, "log_level must be debug, info, warn or error")
	}
	for _, origin := range c.AllowedOrigins {
		if !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") || strings.HasSuffix(origin, "/") {
			problems = append(problems, "allowed_origins entries must be scheme://host[:port]")
		}
	}
	positive := map[string]Duration{
		"shutdown_timeout": c.ShutdownTimeout, "write_timeout": c.WriteTimeout, "busy_timeout": c.BusyTimeout,
		"session_idle_timeout": c.SessionIdleTimeout, "session_absolute_timeout": c.SessionAbsoluteTimeout,
		"kiosk_max_ttl": c.KioskMaxTTL, "kiosk_session_ttl": c.KioskSessionTTL, "login_lockout": c.LoginLockout,
		"source_max_age": c.SourceMaxAge, "snapshot_ttl": c.SnapshotTTL,
		"snapshot_refresh_interval": c.SnapshotRefreshInterval, "login_client_refill": c.LoginClientRefill,
		"audit_max_age": c.AuditMaxAge,
	}
	for name, value := range positive {
		if value <= 0 {
			problems = append(problems, name+" must be positive")
		}
	}
	if c.BusyTimeout.D() > 30*time.Second || c.WriteTimeout.D() > time.Minute {
		problems = append(problems, "busy_timeout must be <= 30s and write_timeout <= 1m")
	}
	if c.SessionIdleTimeout > c.SessionAbsoluteTimeout {
		problems = append(problems, "session_idle_timeout must not exceed session_absolute_timeout")
	}
	if c.SnapshotRefreshInterval >= c.SnapshotTTL {
		problems = append(problems, "snapshot_refresh_interval must be shorter than snapshot_ttl")
	}
	if c.LoginClientBurst < 1 || c.LoginClientBurst > 10_000 {
		problems = append(problems, "login_client_burst must be 1..10000")
	}
	if c.BackupMaxBytes < 1<<20 || c.BackupMaxBytes > 4<<30 {
		problems = append(problems, "backup_max_bytes must be 1 MiB..4 GiB")
	}
	if c.AuditMaxRows < 10_000 {
		problems = append(problems, "audit_max_rows must be at least 10000")
	}
	for _, host := range c.AllowedHosts {
		if host == "" || strings.ContainsAny(host, "/:@ ") {
			problems = append(problems, "allowed_hosts entries must be bare host names or IPv4 addresses")
		}
	}
	if c.ReadConnections < 1 || c.ReadConnections > 32 {
		problems = append(problems, "read_connections must be 1..32")
	}
	if c.LoginMaxFailures < 1 || c.LoginMaxFailures > 100 {
		problems = append(problems, "login_max_failures must be 1..100")
	}
	if !validKeyID(c.BackupKeyID) {
		problems = append(problems, "backup_key_id must be 1-32 [a-z0-9-] characters")
	}
	for _, kid := range c.RevokedBackupKeys {
		if !validKeyID(kid) {
			problems = append(problems, "revoked_backup_keys contains an invalid key id")
		}
		if kid == c.BackupKeyID {
			problems = append(problems, "the active backup key cannot be revoked")
		}
	}
	if len(problems) > 0 {
		return errors.New("invalid config: " + strings.Join(problems, "; "))
	}
	return nil
}

// DatabasePath is the primary SQLite database location.
func (c Config) DatabasePath() string { return filepath.Join(c.DataDir, "monitor.db") }

// KeyDir holds backup authentication keys, separate from the database.
func (c Config) KeyDir() string { return filepath.Join(c.DataDir, "keys") }

// RecoveryDir holds the recovery log (independent of the database).
func (c Config) RecoveryDir() string { return filepath.Join(c.DataDir, "recovery") }

// BackupDir holds verified backups.
func (c Config) BackupDir() string { return filepath.Join(c.DataDir, "backups") }

func validKeyID(kid string) bool {
	if len(kid) < 1 || len(kid) > 32 {
		return false
	}
	for _, r := range kid {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}
