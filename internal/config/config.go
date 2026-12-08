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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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

	// B0-2 WAL maintenance (DATA-MODEL "WAL 维护").
	WALCheckpointInterval Duration `json:"wal_checkpoint_interval"`
	WALTruncateBytes      int64    `json:"wal_truncate_bytes"`
	WALHardLimitBytes     int64    `json:"wal_hard_limit_bytes"`
	WALMaxBackoff         Duration `json:"wal_max_backoff"`
	WALBlockedWarn        Duration `json:"wal_blocked_warn"`
	WALJournalSizeLimit   int64    `json:"wal_journal_size_limit"`
	WALTruncateWait       Duration `json:"wal_truncate_wait"`

	// B0-4 Prometheus query base (COLLECTION-CONTRACT "Prometheus 查询").
	// Empty PrometheusURL disables metric queries. The URL must name a
	// loopback address: Prometheus is never reachable from the venue LAN.
	PrometheusURL               string   `json:"prometheus_url"`
	PrometheusTimeout           Duration `json:"prometheus_timeout"`
	PrometheusMaxConcurrency    int      `json:"prometheus_max_concurrency"`
	PrometheusMaxResponseBytes  int64    `json:"prometheus_max_response_bytes"`
	MetricsCacheTTL             Duration `json:"metrics_cache_ttl"`
	MetricsCacheMaxBytes        int64    `json:"metrics_cache_max_bytes"`
	PrometheusTargetLabel       string   `json:"prometheus_target_label"`
	PrometheusInterfaceIdxLabel string   `json:"prometheus_ifindex_label"`
	// PrometheusLookbackDelta is sent as lookback_delta with every query.
	PrometheusLookbackDelta Duration `json:"prometheus_lookback_delta"`
	// MetricsSourceMaxAge bounds the age of the newest raw sample for fresh.
	MetricsSourceMaxAge Duration `json:"metrics_source_max_age"`
	// MetricsMaxFlights / MetricsMaxWaiters bound distinct in-flight
	// queries and callers waiting on one.
	MetricsMaxFlights int `json:"metrics_max_flights"`
	MetricsMaxWaiters int `json:"metrics_max_waiters"`
	// MetricsMaxRequests bounds metric requests admitted at once, before
	// any database read (B0-R10).
	MetricsMaxRequests int `json:"metrics_max_requests"`

	// B1 collection runtime (COLLECTION-CONTRACT "采集运行时"). Off unless
	// explicitly enabled; the file lists the only addresses polled.
	CollectionEnabled        bool     `json:"collection_enabled"`
	CollectionFile           string   `json:"collection_file"`
	CollectionConcurrency    int      `json:"collection_concurrency"`
	CollectionQueueLimit     int      `json:"collection_queue_limit"`
	CollectionReloadInterval Duration `json:"collection_reload_interval"`

	// B2 infrastructure monitoring (COLLECTION-CONTRACT "B2 基础设施").
	// Off unless enabled; needs prometheus_url. The file lists ISP, HA,
	// tunnel, VLAN, gateway, resource and wireless configuration.
	InfraEnabled bool   `json:"infra_enabled"`
	InfraFile    string `json:"infra_file"`
	// InfraRefreshInterval is the scheduler tick; each domain refreshes at
	// its own cadence (gateway ICMP 5 s, WAN / tunnels 10 s, others 30 s).
	InfraRefreshInterval Duration `json:"infra_refresh_interval"`
	// InfraAPTargetDir is the controlled directory of the per-Workspace AP
	// target files (empty: AP targets are never written). It must not
	// overlap the V1 topology target directory.
	InfraAPTargetDir string `json:"infra_ap_target_dir"`

	// B3 monitoring runtime (Ping, custom Ping DNS, players, topology,
	// unified snapshot, SSE). Off unless enabled; needs prometheus_url.
	// monitor_file lists the per-Workspace Ping / player configuration.
	MonitorEnabled bool   `json:"monitor_enabled"`
	MonitorFile    string `json:"monitor_file"`
	// MonitorRefreshInterval is the Ping and Players compute tick (V2.0-D
	// F02: 1 s, so a 1 s ISP probe is seen within one tick).
	MonitorRefreshInterval Duration `json:"monitor_refresh_interval"`
	// MonitorCustomTargetDir is the controlled directory of the
	// per-Workspace custom Ping target files (empty: never written). It
	// must not overlap a V1 target directory.
	MonitorCustomTargetDir string `json:"monitor_custom_target_dir"`
	// MonitorPlayerTargetDir is the controlled directory of per-Workspace
	// player-ping file_sd target files (empty: never written). Must not overlap
	// MonitorCustomTargetDir, InfraAPTargetDir, or V1 target directories.
	MonitorPlayerTargetDir string `json:"monitor_player_target_dir"`
	// SSE bounds (B3-8 / B3-R05).
	SSEMaxConnections     int      `json:"sse_max_connections"`
	SSEMaxPerPrincipal    int      `json:"sse_max_per_principal"`
	SSEMaxPerWorkspace    int      `json:"sse_max_per_workspace"`
	SSEMaxEventBytes      int      `json:"sse_max_event_bytes"`
	SSEHeartbeat          Duration `json:"sse_heartbeat"`
	SSERevalidateInterval Duration `json:"sse_revalidate_interval"`

	// V2.0-D F01 operator diagnostics (run only on request). IPerfPath is
	// the iperf3 binary executed directly (no shell); empty disables
	// iPerf on this instance. IPerfTimeout bounds one whole test.
	// DHCPStepTimeout bounds each DHCP device step (connect, login, one
	// command page); DHCPTotalTimeout one whole read.
	IPerfPath        string   `json:"iperf_path"`
	IPerfTimeout     Duration `json:"iperf_timeout"`
	DHCPStepTimeout  Duration `json:"dhcp_step_timeout"`
	DHCPTotalTimeout Duration `json:"dhcp_total_timeout"`

	// V2.0-E E3/E6. ShadowMode (default true) is the hard ban on any
	// external notification: alerts are evaluated and recorded, every
	// delivery is recorded as suppressed_shadow and no request ever leaves
	// the process. Only an explicit "shadow_mode": false enables Feishu.
	ShadowMode bool `json:"shadow_mode"`
	// ShadowCollectionApproved records the Owner approval of the V2 SNMP
	// collector scope (collection_file) during shadow running (Roadmap
	// 8.1 #1: no second full SNMP walk of the venue switches). Without it
	// shadow mode refuses collection_enabled.
	ShadowCollectionApproved bool `json:"shadow_collection_approved"`
	// NotifyInterval is the alert evaluation and delivery tick;
	// NotifySendTimeout bounds one Feishu request.
	NotifyInterval    Duration `json:"notify_interval"`
	NotifySendTimeout Duration `json:"notify_send_timeout"`
	// AlertMaxRows bounds the resolved alert events and settled
	// deliveries kept per Workspace (open events are never pruned).
	AlertMaxRows int `json:"alert_max_rows"`

	// E-R01: DeployMode is "" (inferred from shadow_mode), "shadow", or
	// "standalone". NotificationsEnabled defaults to false so real Feishu
	// outbound traffic remains off even in Standalone mode unless opted in.
	// MonitorInfraTargetDir and InfraSNMPTargetDir write Standalone Prometheus
	// file_sd target lists and are refused in shadow mode.
	DeployMode            string `json:"deploy_mode"`
	NotificationsEnabled  bool   `json:"notifications_enabled"`
	MonitorInfraTargetDir string `json:"monitor_infra_target_dir"`
	InfraSNMPTargetDir    string `json:"infra_snmp_target_dir"`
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
		AuditMaxAge:             Duration(400 * time.Hour * 24),

		WALCheckpointInterval: Duration(10 * time.Second),
		WALTruncateBytes:      64 << 20,
		WALHardLimitBytes:     1 << 30,
		WALMaxBackoff:         Duration(5 * time.Minute),
		WALBlockedWarn:        Duration(time.Minute),
		WALJournalSizeLimit:   64 << 20,
		WALTruncateWait:       Duration(50 * time.Millisecond),

		PrometheusTimeout:           Duration(2 * time.Second),
		PrometheusMaxConcurrency:    4,
		PrometheusMaxResponseBytes:  8 << 20,
		MetricsCacheTTL:             Duration(15 * time.Second),
		MetricsCacheMaxBytes:        32 << 20,
		PrometheusTargetLabel:       "instance",
		PrometheusInterfaceIdxLabel: "ifIndex",
		PrometheusLookbackDelta:     Duration(5 * time.Minute),
		MetricsSourceMaxAge:         Duration(2 * time.Minute),
		MetricsMaxFlights:           16,
		MetricsMaxWaiters:           64,
		MetricsMaxRequests:          128,

		CollectionConcurrency:    16,
		CollectionQueueLimit:     4096,
		CollectionReloadInterval: Duration(time.Minute),

		InfraRefreshInterval:   Duration(5 * time.Second),
		MonitorRefreshInterval: Duration(time.Second),
		SSEMaxConnections:      256, SSEMaxPerPrincipal: 8, SSEMaxPerWorkspace: 64, SSEMaxEventBytes: 2 << 20,
		SSEHeartbeat: Duration(15 * time.Second), SSERevalidateInterval: Duration(5 * time.Second),
		IPerfPath: "iperf3", IPerfTimeout: Duration(90 * time.Second),
		DHCPStepTimeout: Duration(8 * time.Second), DHCPTotalTimeout: Duration(45 * time.Second),
		ShadowMode: true, NotifyInterval: Duration(time.Second), NotifySendTimeout: Duration(8 * time.Second), AlertMaxRows: 20000,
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
		"audit_max_age": c.AuditMaxAge, "wal_checkpoint_interval": c.WALCheckpointInterval, "wal_max_backoff": c.WALMaxBackoff,
		"wal_blocked_warn": c.WALBlockedWarn, "prometheus_timeout": c.PrometheusTimeout, "metrics_cache_ttl": c.MetricsCacheTTL,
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
	if strings.ContainsAny(c.IPerfPath, " \t\n;|&$`'\"<>") {
		problems = append(problems, "iperf_path must be a binary path or name (it is never run through a shell)")
	}
	if c.NotifyInterval.D() < 500*time.Millisecond || c.NotifyInterval.D() > time.Minute {
		problems = append(problems, "notify_interval must be between 500ms and 1m")
	}
	if c.NotifySendTimeout.D() < time.Second || c.NotifySendTimeout.D() > 30*time.Second {
		problems = append(problems, "notify_send_timeout must be between 1s and 30s")
	}
	if c.AlertMaxRows < 100 || c.AlertMaxRows > 1_000_000 {
		problems = append(problems, "alert_max_rows must be between 100 and 1000000")
	}
	if c.IPerfTimeout.D() < 10*time.Second || c.IPerfTimeout.D() > 5*time.Minute {
		problems = append(problems, "iperf_timeout must be 10s..5m")
	}
	if c.DHCPStepTimeout.D() < time.Second || c.DHCPStepTimeout.D() > time.Minute || c.DHCPTotalTimeout < c.DHCPStepTimeout || c.DHCPTotalTimeout.D() > 5*time.Minute {
		problems = append(problems, "dhcp_step_timeout must be 1s..1m and dhcp_total_timeout step..5m")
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
	if c.WALCheckpointInterval.D() < 100*time.Millisecond || c.WALCheckpointInterval.D() > 10*time.Minute || c.WALMaxBackoff < c.WALCheckpointInterval {
		problems = append(problems, "wal_checkpoint_interval must be 100ms..10m and wal_max_backoff at least that")
	}
	if c.WALTruncateWait < 0 || c.WALTruncateWait.D() > 2*time.Second {
		problems = append(problems, "wal_truncate_wait must be 0..2s")
	}
	if c.WALTruncateBytes < 1<<20 || c.WALHardLimitBytes < c.WALTruncateBytes || c.WALJournalSizeLimit < 1<<20 {
		problems = append(problems, "wal_truncate_bytes and wal_journal_size_limit must be at least 1 MiB and wal_hard_limit_bytes at least wal_truncate_bytes")
	}
	if c.PrometheusURL != "" {
		if u, err := url.Parse(c.PrometheusURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			problems = append(problems, "prometheus_url must be http(s)://host:port[/path] without credentials or query")
		} else if addr, err := netip.ParseAddr(u.Hostname()); err != nil || !addr.IsLoopback() {
			problems = append(problems, "prometheus_url must name a loopback IP address (Prometheus is never exposed to the venue LAN)")
		}
	}
	if c.PrometheusLookbackDelta.D() < time.Minute || c.PrometheusLookbackDelta.D() > time.Hour || c.MetricsSourceMaxAge <= 0 ||
		c.MetricsMaxFlights < 1 || c.MetricsMaxFlights > 256 || c.MetricsMaxWaiters < 1 || c.MetricsMaxWaiters > 1024 ||
		c.MetricsMaxRequests < 1 || c.MetricsMaxRequests > 4096 {
		problems = append(problems, "prometheus_lookback_delta must be 1m..1h, metrics_source_max_age positive, metrics_max_flights 1..256, metrics_max_waiters 1..1024 and metrics_max_requests 1..4096")
	}
	if c.PrometheusTimeout.D() > 30*time.Second || c.PrometheusMaxConcurrency < 1 || c.PrometheusMaxConcurrency > 64 {
		problems = append(problems, "prometheus_timeout must be <= 30s and prometheus_max_concurrency 1..64")
	}
	if c.PrometheusMaxResponseBytes < 64<<10 || c.PrometheusMaxResponseBytes > 256<<20 || c.MetricsCacheMaxBytes < 0 || c.MetricsCacheMaxBytes > 1<<30 {
		problems = append(problems, "prometheus_max_response_bytes must be 64 KiB..256 MiB and metrics_cache_max_bytes 0..1 GiB")
	}
	for name, label := range map[string]string{"prometheus_target_label": c.PrometheusTargetLabel, "prometheus_ifindex_label": c.PrometheusInterfaceIdxLabel} {
		if !labelName.MatchString(label) {
			problems = append(problems, name+" must be a Prometheus label name")
		}
	}
	if c.CollectionEnabled && (c.CollectionFile == "" || !filepath.IsAbs(c.CollectionFile)) {
		problems = append(problems, "collection_file must be an absolute path when collection_enabled is true")
	}
	if c.CollectionConcurrency < 1 || c.CollectionConcurrency > 256 || c.CollectionQueueLimit < 1 || c.CollectionQueueLimit > 100000 ||
		c.CollectionReloadInterval.D() < 10*time.Second || c.CollectionReloadInterval.D() > time.Hour {
		problems = append(problems, "collection_concurrency must be 1..256, collection_queue_limit 1..100000 and collection_reload_interval 10s..1h")
	}
	if c.InfraEnabled && (c.InfraFile == "" || !filepath.IsAbs(c.InfraFile) || c.PrometheusURL == "") {
		problems = append(problems, "infra_file must be an absolute path and prometheus_url set when infra_enabled is true")
	}
	if c.InfraRefreshInterval.D() < time.Second || c.InfraRefreshInterval.D() > 30*time.Second {
		problems = append(problems, "infra_refresh_interval must be 1s..30s")
	}
	if c.InfraAPTargetDir != "" && !filepath.IsAbs(c.InfraAPTargetDir) {
		problems = append(problems, "infra_ap_target_dir must be an absolute path")
	}
	if c.InfraSNMPTargetDir != "" && !filepath.IsAbs(c.InfraSNMPTargetDir) {
		problems = append(problems, "infra_snmp_target_dir must be an absolute path")
	}
	if c.MonitorEnabled && (c.MonitorFile == "" || !filepath.IsAbs(c.MonitorFile) || c.PrometheusURL == "") {
		problems = append(problems, "monitor_file must be an absolute path and prometheus_url set when monitor_enabled is true")
	}
	if c.MonitorRefreshInterval.D() < time.Second || c.MonitorRefreshInterval.D() > 30*time.Second {
		problems = append(problems, "monitor_refresh_interval must be 1s..30s")
	}
	if c.MonitorCustomTargetDir != "" && !filepath.IsAbs(c.MonitorCustomTargetDir) {
		problems = append(problems, "monitor_custom_target_dir must be an absolute path")
	}
	if c.MonitorPlayerTargetDir != "" && !filepath.IsAbs(c.MonitorPlayerTargetDir) {
		problems = append(problems, "monitor_player_target_dir must be an absolute path")
	}
	if c.MonitorInfraTargetDir != "" && !filepath.IsAbs(c.MonitorInfraTargetDir) {
		problems = append(problems, "monitor_infra_target_dir must be an absolute path")
	}
	targetDirs := []string{c.MonitorPlayerTargetDir, c.MonitorCustomTargetDir, c.MonitorInfraTargetDir, c.InfraAPTargetDir, c.InfraSNMPTargetDir}
	dirOverlap := false
	for i := 0; i < len(targetDirs) && !dirOverlap; i++ {
		for j := i + 1; j < len(targetDirs); j++ {
			if targetDirsOverlap(targetDirs[i], targetDirs[j]) {
				dirOverlap = true
				break
			}
		}
	}
	if dirOverlap {
		problems = append(problems, "target directories must not overlap")
	}
	switch c.DeployMode {
	case "":
	case "shadow":
		if !c.ShadowMode {
			problems = append(problems, "deploy_mode shadow requires shadow_mode: true")
		}
	case "standalone":
		if c.ShadowMode {
			problems = append(problems, "deploy_mode standalone requires shadow_mode: false (real alerts stay off unless notifications_enabled is also true)")
		}
	default:
		problems = append(problems, "deploy_mode must be empty, shadow or standalone")
	}
	problems = append(problems, c.shadowProblems()...)
	if c.SSEMaxConnections < 1 || c.SSEMaxConnections > 10000 || c.SSEMaxPerPrincipal < 1 || c.SSEMaxPerPrincipal > c.SSEMaxConnections ||
		c.SSEMaxPerWorkspace < 1 || c.SSEMaxPerWorkspace > 4096 ||
		c.SSEMaxEventBytes < 4096 || c.SSEMaxEventBytes > 16<<20 ||
		c.SSEHeartbeat.D() < time.Second || c.SSEHeartbeat.D() > time.Minute ||
		c.SSERevalidateInterval.D() < time.Second || c.SSERevalidateInterval.D() > time.Minute {
		problems = append(problems, "sse_max_connections 1..10000, sse_max_per_principal 1..max, sse_max_per_workspace 1..4096, sse_max_event_bytes 4096..16MiB, sse_heartbeat and sse_revalidate_interval 1s..1m")
	}
	if len(problems) > 0 {
		return errors.New("invalid config: " + strings.Join(problems, "; "))
	}
	return nil
}

// EffectiveDeployMode returns "shadow" or "standalone".
func (c Config) EffectiveDeployMode() string {
	if c.DeployMode != "" {
		return c.DeployMode
	}
	if c.ShadowMode {
		return "shadow"
	}
	return "standalone"
}

// V1TargetDirs are the V1 Prometheus target locations (container path and
// Docker volume root). V2 never writes there in shadow mode.
var V1TargetDirs = []string{"/etc/prometheus/targets", "/var/lib/docker/volumes"}

// shadowProblems enforces the shadow-mode hard ban (Roadmap 8.1): no
// external notification (enforced by the runtime), no write into V1
// target locations or the V1 deployment, and no V2 SNMP collection without
// the approved scope.
func (c Config) shadowProblems() []string {
	if !c.ShadowMode {
		return nil
	}
	var out []string
	if c.MonitorInfraTargetDir != "" {
		out = append(out, "shadow_mode: monitor_infra_target_dir is disallowed in shadow mode (Standalone only)")
	}
	if c.InfraSNMPTargetDir != "" {
		out = append(out, "shadow_mode: infra_snmp_target_dir is disallowed in shadow mode (Standalone only)")
	}
	for _, d := range []string{c.InfraAPTargetDir, c.MonitorCustomTargetDir, c.MonitorPlayerTargetDir, c.DataDir} {
		if d == "" {
			continue
		}
		for _, v1 := range V1TargetDirs {
			if targetDirsOverlap(d, v1) {
				out = append(out, fmt.Sprintf("shadow_mode: %s overlaps the V1 location %s", d, v1))
			}
		}
		if strings.Contains(d, "librenms+grafana") {
			out = append(out, fmt.Sprintf("shadow_mode: %s is inside the V1 deployment", d))
		}
	}
	if c.CollectionEnabled && !c.ShadowCollectionApproved {
		out = append(out, "shadow_mode: collection_enabled needs shadow_collection_approved (Owner-approved collection_file scope)")
	}
	return out
}

func targetDirsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	return subPathOf(ca, cb) || subPathOf(cb, ca)
}

func subPathOf(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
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

var labelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,63}$`)
