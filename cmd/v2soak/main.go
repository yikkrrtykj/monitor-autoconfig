// Command v2soak is the V2.0-E E6 / E-R05 stability acceptance tool. It
// samples a running V2 instance from outside (read-only) across process
// identity (/proc/<pid>/stat & cmdline), /readyz, authenticated /live and
// /stream (SSE), SQLite DB/WAL + delivery counters, loopback Prometheus, and
// optional V1 shadow parity reports.
//
// Fail-closed: idle /readyz polling alone can NEVER produce a pass in
// standalone or shadow modes; missing operational evidence produces
// Verdict="incomplete_evidence" and exits non-zero.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

var toolVersion = "dev"

// Sample is one observation.
type Sample struct {
	At                 time.Time `json:"at"`
	Ready              bool      `json:"ready"`
	ReadyStatus        int       `json:"ready_status"`
	ReadyMillis        float64   `json:"ready_ms"`
	ReadyError         string    `json:"ready_error,omitempty"`
	RSSBytes           int64     `json:"rss_bytes"`
	Threads            int       `json:"threads"`
	OpenFiles          int       `json:"open_files"`
	ProcessAlive       bool      `json:"process_alive"`
	ProcessStartTicks  uint64    `json:"process_start_ticks,omitempty"`
	ProcessCmdline     string    `json:"process_cmdline,omitempty"`
	DBBytes            int64     `json:"db_bytes"`
	WALBytes           int64     `json:"wal_bytes"`
	DBReadAttempted    bool      `json:"db_read_attempted,omitempty"`
	Sent               int64     `json:"deliveries_sent"`
	Suppressed         int64     `json:"deliveries_suppressed"`
	DBReadError        string    `json:"db_read_error,omitempty"`
	LiveAttempted      bool      `json:"live_attempted,omitempty"`
	LiveOK             bool      `json:"live_ok,omitempty"`
	LiveStatus         int       `json:"live_status,omitempty"`
	LiveSystemHealthOK bool      `json:"live_system_health_ok,omitempty"`
	LiveError          string    `json:"live_error,omitempty"`
	SSEAttempted       bool      `json:"sse_attempted,omitempty"`
	SSEOK              bool      `json:"sse_ok,omitempty"`
	SSEError           string    `json:"sse_error,omitempty"`
	PromAttempted      bool      `json:"prom_attempted,omitempty"`
	PromOK             bool      `json:"prom_ok,omitempty"`
	PromUpTargets      int64     `json:"prom_up_targets,omitempty"`
	PromProbeSeries    int64     `json:"prom_probe_series,omitempty"`
	PromError          string    `json:"prom_error,omitempty"`

	// Process CPU from /proc/<pid>/stat (utime+stime, seconds).
	CPUSeconds float64 `json:"cpu_seconds,omitempty"`
	// Runtime evidence read from the System Health domain of /live.
	HealthSeen       bool     `json:"health_seen,omitempty"`
	HeapAllocBytes   uint64   `json:"heap_alloc_bytes,omitempty"`
	Goroutines       int      `json:"goroutines,omitempty"`
	PingFresh        bool     `json:"ping_fresh,omitempty"`
	InfraFresh       bool     `json:"infra_fresh,omitempty"`
	PlayersFresh     bool     `json:"players_fresh,omitempty"`
	DegradedComps    []string `json:"degraded_components,omitempty"`
	SSERejected      int64    `json:"sse_rejected,omitempty"`
	SSESlowClosed    int64    `json:"sse_slow_closed,omitempty"`
	SSEMaxDeliveryMs float64  `json:"sse_max_delivery_ms,omitempty"`
	LiveMillis       float64  `json:"live_ms,omitempty"`
	// Prometheus: scrape freshness and down targets, query latency.
	PromStaleSeconds float64 `json:"prom_stale_seconds,omitempty"`
	PromDownTargets  int64   `json:"prom_down_targets,omitempty"`
	PromQueryMillis  float64 `json:"prom_query_ms,omitempty"`
	// Shadow zero-send: every delivery with a send attempt counts, whatever
	// its final state (sent, failed, uncertain): the request may have left.
	SendAttempts int64 `json:"deliveries_with_attempts"`
}

// Thresholds of the verdict.
type Thresholds struct {
	MinAvailability    float64       `json:"min_availability"`
	MaxReadyMillis     float64       `json:"max_ready_p99_ms"`
	MaxRSSGrowth       float64       `json:"max_rss_growth_ratio"`
	MaxFDGrowth        int           `json:"max_open_files_growth"`
	MaxWALBytes        int64         `json:"max_wal_bytes"`
	MaxSampleGap       time.Duration `json:"max_sample_gap"`
	Warmup             time.Duration `json:"warmup"`
	ShadowNoSend       bool          `json:"shadow_no_send"`
	MaxCPUPercent      float64       `json:"max_cpu_avg_percent"`
	MaxGoroutineGrowth int           `json:"max_goroutine_growth"`
	MaxHeapGrowth      float64       `json:"max_heap_growth_ratio"`
	MaxPromStale       time.Duration `json:"max_prom_stale"`
	MaxLiveMillis      float64       `json:"max_live_p99_ms"`
	MaxPromQueryMs     float64       `json:"max_prom_query_p99_ms"`
}

// EvalOptions carries operational evidence metadata evaluated alongside samples.
type EvalOptions struct {
	Mode            string
	ToolVersion     string
	BinaryVersion   string
	ConfigSHA256    string
	V1ParityChecked bool
	V1ParityPassed  bool
	V1ParityError   string
	V1ParitySHA256  string
	V1ParitySummary string
	BinarySHA256    string
	BinaryPath      string
}

// Report is the final result.
type Report struct {
	// passed_72h (standalone/shadow only, >= 72 h), short_run_passed,
	// self_test_passed, incomplete_evidence, failed, no_samples.
	Verdict             string     `json:"verdict"`
	Mode                string     `json:"mode"`
	ToolVersion         string     `json:"tool_version"`
	BinaryVersion       string     `json:"binary_version,omitempty"`
	ConfigSHA256        string     `json:"config_sha256,omitempty"`
	Required            string     `json:"required_duration"`
	Observed            string     `json:"observed_duration"`
	Samples             int        `json:"samples"`
	Availability        float64    `json:"availability"`
	ReadyP99            float64    `json:"ready_p99_ms"`
	MaxSampleGapSeconds float64    `json:"max_sample_gap_seconds"`
	RSSBaseline         int64      `json:"rss_baseline_bytes"`
	RSSMax              int64      `json:"rss_max_bytes"`
	RSSEnd              int64      `json:"rss_end_bytes"`
	FDBaseline          int        `json:"open_files_baseline"`
	FDMax               int        `json:"open_files_max"`
	WALMax              int64      `json:"wal_max_bytes"`
	Sent                int64      `json:"deliveries_sent_during_run"`
	DBReadErrors        int        `json:"db_read_errors"`
	Restarts            int        `json:"process_gaps"`
	LiveAvailability    float64    `json:"live_availability"`
	SSEChecksPassed     int        `json:"sse_checks_passed"`
	PromAvailability    float64    `json:"prom_availability"`
	V1ParityPassed      bool       `json:"v1_parity_passed"`
	V1ParitySHA256      string     `json:"v1_parity_sha256,omitempty"`
	V1ParitySummary     string     `json:"v1_parity_summary,omitempty"`
	BinarySHA256        string     `json:"binary_sha256,omitempty"`
	BinaryPath          string     `json:"binary_path,omitempty"`
	SamplesSHA256       string     `json:"samples_sha256,omitempty"`
	SendAttempts        int64      `json:"deliveries_with_attempts"`
	CPUAvgPercent       float64    `json:"cpu_avg_percent"`
	HeapBaseline        uint64     `json:"heap_baseline_bytes"`
	HeapMax             uint64     `json:"heap_max_bytes"`
	HeapEnd             uint64     `json:"heap_end_bytes"`
	GoroutinesBaseline  int        `json:"goroutines_baseline"`
	GoroutinesMax       int        `json:"goroutines_max"`
	GoroutinesEnd       int        `json:"goroutines_end"`
	PingFreshness       float64    `json:"ping_freshness"`
	InfraFreshness      float64    `json:"infra_freshness"`
	PlayersFreshness    float64    `json:"players_freshness"`
	PromStaleMaxSeconds float64    `json:"prom_stale_max_seconds"`
	PromDownMax         int64      `json:"prom_down_targets_max"`
	PromQueryP99        float64    `json:"prom_query_p99_ms"`
	LiveP99             float64    `json:"live_p99_ms"`
	SSERejectedDelta    int64      `json:"sse_rejected_during_run"`
	SSESlowClosedDelta  int64      `json:"sse_slow_closed_during_run"`
	DegradedComponents  []string   `json:"degraded_components"`
	MissingEvidence     []string   `json:"missing_evidence"`
	Failures            []string   `json:"failures"`
	Thresholds          Thresholds `json:"thresholds"`
	Note                string     `json:"note"`
}

type v1ParityReport struct {
	Passed          *bool  `json:"passed"`
	V1Mutated       *bool  `json:"v1_mutated"`
	ComparedTargets int    `json:"compared_targets"`
	ComparedDevices int    `json:"compared_devices"`
	TotalCompared   int    `json:"total_compared"`
	Summary         string `json:"summary,omitempty"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("v2soak", flag.ContinueOnError)
	mode := fs.String("mode", "self-test", "acceptance mode: self-test, standalone, or shadow")
	base := fs.String("url", "http://127.0.0.1:8080", "V2 base URL (loopback)")
	pid := fs.Int("pid", 0, "V2 process id")
	dataDir := fs.String("data-dir", "", "V2 data directory (database read only)")
	wsID := fs.String("workspace", "", "Workspace id for authenticated /live and /stream probes")
	username := fs.String("username", "", "username for loopback login")
	passwordFile := fs.String("password-file", "", "file holding login password")
	passwordEnv := fs.String("password-env", "", "environment variable holding login password")
	promURL := fs.String("prom-url", "", "loopback Prometheus base URL")
	parityFile := fs.String("v1-parity-file", "", "shadow mode V1 read-only parity JSON file")
	configPath := fs.String("config", "", "instance config path whose SHA-256 is bound into report")
	binaryVer := fs.String("binary-version", "", "monitor binary version bound into report")
	duration := fs.Duration("duration", 72*time.Hour, "how long to sample")
	require := fs.Duration("require", 72*time.Hour, "duration that the full verdict requires")
	interval := fs.Duration("interval", 10*time.Second, "sample interval")
	out := fs.String("out", "", "directory for samples.jsonl and report.json (must not exist)")
	shadow := fs.Bool("shadow", true, "fail if any notification delivery was sent")
	th := Thresholds{
		MinAvailability: 0.999,
		MaxReadyMillis:  500,
		MaxRSSGrowth:    0.25,
		MaxFDGrowth:     64,
		MaxWALBytes:     256 << 20,
		Warmup:          10 * time.Minute,
	}
	fs.Float64Var(&th.MinAvailability, "min-availability", th.MinAvailability, "minimum ready ratio")
	fs.Float64Var(&th.MaxReadyMillis, "max-ready-ms", th.MaxReadyMillis, "maximum p99 /readyz latency")
	fs.Float64Var(&th.MaxRSSGrowth, "max-rss-growth", th.MaxRSSGrowth, "maximum RSS growth after warm-up (ratio)")
	fs.IntVar(&th.MaxFDGrowth, "max-fd-growth", th.MaxFDGrowth, "maximum open-file growth after warm-up")
	fs.Int64Var(&th.MaxWALBytes, "max-wal-bytes", th.MaxWALBytes, "maximum WAL size")
	fs.DurationVar(&th.MaxSampleGap, "max-sample-gap", 0, "maximum gap between consecutive samples (default max(3*interval, 60s))")
	fs.DurationVar(&th.Warmup, "warmup", th.Warmup, "baseline is taken after this time")
	fs.Float64Var(&th.MaxCPUPercent, "max-cpu-percent", 200, "maximum average process CPU over the run (one core = 100)")
	fs.IntVar(&th.MaxGoroutineGrowth, "max-goroutine-growth", 500, "maximum goroutine growth after warm-up")
	fs.Float64Var(&th.MaxHeapGrowth, "max-heap-growth", 1.0, "maximum heap growth after warm-up (ratio)")
	fs.DurationVar(&th.MaxPromStale, "max-prom-stale", 60*time.Second, "maximum age of the newest scrape of any target")
	fs.Float64Var(&th.MaxLiveMillis, "max-live-ms", 1000, "maximum p99 /live latency")
	fs.Float64Var(&th.MaxPromQueryMs, "max-prom-query-ms", 1000, "maximum p99 Prometheus probe query latency")
	expectExe := fs.String("expect-exe", "monitor", "basename the -pid executable must have")
	if err := fs.Parse(args); err != nil {
		return err
	}
	shadowSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "shadow" {
			shadowSet = true
		}
	})
	switch *mode {
	case "self-test", "standalone", "shadow":
	default:
		return fmt.Errorf("invalid -mode %q (want self-test, standalone, or shadow)", *mode)
	}
	switch {
	case *mode == "shadow":
		th.ShadowNoSend = true
	case shadowSet:
		th.ShadowNoSend = *shadow
	case *mode == "standalone":
		th.ShadowNoSend = false
	default:
		th.ShadowNoSend = *shadow
	}
	if err := validateLoopbackURL(*base); err != nil {
		return fmt.Errorf("-url: %w", err)
	}
	if *promURL != "" {
		if err := validateLoopbackURL(*promURL); err != nil {
			return fmt.Errorf("-prom-url: %w", err)
		}
	}
	if *out == "" {
		return errors.New("-out is required")
	}
	if *interval < 50*time.Millisecond || *duration < *interval {
		return errors.New("-interval must be >= 50ms and <= -duration")
	}
	if th.MaxSampleGap <= 0 {
		th.MaxSampleGap = 3 * *interval
		if th.MaxSampleGap < 60*time.Second {
			th.MaxSampleGap = 60 * time.Second
		}
	}

	var configSHA string
	if *configPath != "" {
		rawCfg, err := readBounded(*configPath, 1<<20)
		if err != nil {
			return fmt.Errorf("-config: %w", err)
		}
		sum := sha256.Sum256(rawCfg)
		configSHA = hex.EncodeToString(sum[:])
	}

	var password string
	if *passwordFile != "" {
		rawPw, err := readBounded(*passwordFile, 4096)
		if err != nil {
			return fmt.Errorf("-password-file: %w", err)
		}
		password = strings.TrimRight(string(rawPw), "\r\n")
	} else if *passwordEnv != "" {
		password = os.Getenv(*passwordEnv)
	}

	evalOpts := EvalOptions{
		Mode:          *mode,
		ToolVersion:   toolVersion,
		BinaryVersion: strings.TrimSpace(*binaryVer),
		ConfigSHA256:  configSHA,
	}
	if *parityFile != "" {
		evalOpts.V1ParityChecked = true
		ok, sum, summary, perr := inspectParityFile(*parityFile)
		evalOpts.V1ParitySHA256, evalOpts.V1ParitySummary = sum, summary
		if perr != nil {
			evalOpts.V1ParityError = perr.Error()
		} else {
			evalOpts.V1ParityPassed = ok
		}
	}
	if *pid > 0 {
		// The PID must be the monitor process now; its executable is hashed
		// and bound into the report, so evidence cannot come from another
		// process that happens to answer on the same port.
		exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", *pid))
		if err != nil {
			return fmt.Errorf("-pid %d: executable not readable: %w", *pid, err)
		}
		exe = strings.TrimSuffix(exe, " (deleted)")
		if *expectExe != "" && filepath.Base(exe) != *expectExe {
			return fmt.Errorf("-pid %d runs %s, not %s", *pid, filepath.Base(exe), *expectExe)
		}
		sum, err := fileSHA256(fmt.Sprintf("/proc/%d/exe", *pid))
		if err != nil {
			return fmt.Errorf("-pid %d: hash executable: %w", *pid, err)
		}
		evalOpts.BinaryPath, evalOpts.BinarySHA256 = exe, sum
	}

	if err := os.Mkdir(*out, 0o700); err != nil {
		return fmt.Errorf("-out: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	f, err := os.OpenFile(filepath.Join(*out, "samples.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Timeout: 5 * time.Second,
		Jar:     jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	trimmedBase := strings.TrimRight(*base, "/")
	if *username != "" && password != "" {
		_ = loginLoopback(ctx, client, trimmedBase, *username, password)
	}

	var db *sql.DB
	var dbOpenErr string
	if *dataDir != "" {
		dbPath := filepath.Join(*dataDir, "monitor.db")
		if _, err := os.Stat(dbPath); err != nil {
			dbOpenErr = "missing_db"
		} else {
			db, err = sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(2000)")
			if err != nil {
				dbOpenErr = classifyDB(err)
			} else {
				defer db.Close()
				db.SetMaxOpenConns(1)
			}
		}
	}

	var samples []Sample
	deadline := time.Now().Add(*duration)
	tick := time.NewTicker(*interval)
	defer tick.Stop()
	trimmedProm := strings.TrimRight(*promURL, "/")
	for {
		s := sample(ctx, client, trimmedBase, *pid, *dataDir, db, dbOpenErr, *wsID, *username, password, trimmedProm)
		samples = append(samples, s)
		if err := enc.Encode(s); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			deadline = time.Now()
		case <-tick.C:
			continue
		}
		break
	}

	if err := f.Sync(); err != nil {
		return err
	}
	rep := EvaluateWithOptions(samples, *require, th, evalOpts)
	if sum, err := fileSHA256(filepath.Join(*out, "samples.jsonl")); err == nil {
		rep.SamplesSHA256 = sum
	} else {
		rep.MissingEvidence = append(rep.MissingEvidence, "samples_sha256")
		if rep.Verdict != "failed" {
			rep.Verdict = "incomplete_evidence"
		}
	}
	raw, _ := json.MarshalIndent(rep, "", "  ")
	if err := os.WriteFile(filepath.Join(*out, "report.json"), append(raw, '\n'), 0o600); err != nil {
		return err
	}
	if _, err := stdout.Write(append(raw, '\n')); err != nil {
		return err
	}
	switch rep.Verdict {
	case "failed", "no_samples", "incomplete_evidence":
		return fmt.Errorf("v2soak verdict %s", rep.Verdict)
	}
	return nil
}

func validateLoopbackURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return errors.New("must be a loopback http/https URL without credentials")
	}
	h := strings.ToLower(u.Hostname())
	if h != "127.0.0.1" && h != "localhost" && h != "::1" {
		return errors.New("must be a loopback address (never contacts remote hosts)")
	}
	return nil
}

func loginLoopback(ctx context.Context, c *http.Client, base, username, password string) error {
	body, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v2/auth/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login_http_%d", resp.StatusCode)
	}
	return nil
}

func sample(ctx context.Context, c *http.Client, base string, pid int, dataDir string, db *sql.DB, dbOpenErr, wsID, username, password, promBase string) Sample {
	s := Sample{At: time.Now().UTC()}
	start := time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/readyz", nil)
	resp, err := c.Do(req)
	s.ReadyMillis = float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		s.ReadyError = classify(err)
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		s.ReadyStatus = resp.StatusCode
		s.Ready = resp.StatusCode == http.StatusOK
	}

	if pid > 0 {
		s.RSSBytes, s.Threads, s.OpenFiles, s.ProcessStartTicks, s.ProcessCmdline, s.ProcessAlive = procIdentity(pid)
		if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			s.CPUSeconds, _ = parseProcStatCPU(string(raw))
		}
	}

	if dataDir != "" {
		s.DBBytes = size(filepath.Join(dataDir, "monitor.db"))
		s.WALBytes = size(filepath.Join(dataDir, "monitor.db-wal"))
		s.DBReadAttempted = true
		if dbOpenErr != "" {
			s.DBReadError = dbOpenErr
		} else if db != nil {
			qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			if qerr := db.QueryRowContext(qctx, `SELECT count(*) FILTER (WHERE state='sent'), count(*) FILTER (WHERE state LIKE 'suppressed%'), count(*) FILTER (WHERE attempts > 0) FROM notification_deliveries`).Scan(&s.Sent, &s.Suppressed, &s.SendAttempts); qerr != nil {
				s.DBReadError = classifyDB(qerr)
			}
			cancel()
		}
	}

	if wsID != "" && username != "" && password != "" {
		probeLiveAndSSE(ctx, c, base, wsID, username, password, &s)
	}
	if promBase != "" {
		probeProm(ctx, c, promBase, &s)
	}
	return s
}

func probeLiveAndSSE(ctx context.Context, c *http.Client, base, wsID, username, password string, s *Sample) {
	doLive := func() (int, []byte, error) {
		lctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(lctx, http.MethodGet, base+"/api/v2/workspaces/"+url.PathEscape(wsID)+"/live", nil)
		if err != nil {
			return 0, nil, err
		}
		resp, err := c.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		return resp.StatusCode, raw, rerr
	}

	s.LiveAttempted = true
	liveStart := time.Now()
	code, raw, err := doLive()
	if err == nil && code == http.StatusUnauthorized {
		if lerr := loginLoopback(ctx, c, base, username, password); lerr == nil {
			code, raw, err = doLive()
		}
	}
	s.LiveMillis = float64(time.Since(liveStart).Microseconds()) / 1000
	if err != nil {
		s.LiveError = classify(err)
	} else {
		s.LiveStatus = code
		if code == http.StatusOK {
			s.LiveOK = true
			readHealth(raw, s)
			s.LiveSystemHealthOK = checkLiveEnvelopeOK(raw)
			if !s.LiveSystemHealthOK {
				s.LiveOK = false
				s.LiveError = "system_health_degraded"
			}
		} else {
			s.LiveError = fmt.Sprintf("http_%d", code)
		}
	}

	s.SSEAttempted = true
	sctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	sreq, err := http.NewRequestWithContext(sctx, http.MethodGet, base+"/api/v2/workspaces/"+url.PathEscape(wsID)+"/stream", nil)
	if err != nil {
		s.SSEError = "request"
		return
	}
	sresp, err := c.Do(sreq)
	if err != nil {
		s.SSEError = classify(err)
		return
	}
	defer sresp.Body.Close()
	if sresp.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(sresp.Header.Get("Content-Type")), "text/event-stream") {
		s.SSEError = fmt.Sprintf("http_%d", sresp.StatusCode)
		return
	}
	sc := bufio.NewScanner(io.LimitReader(sresp.Body, 256<<10))
	for sc.Scan() {
		ln := strings.TrimSpace(sc.Text())
		if ln != "" {
			s.SSEOK = true
			return
		}
	}
	if serr := sc.Err(); serr != nil {
		s.SSEError = classify(serr)
		return
	}
	s.SSEError = "empty_stream"
}

func checkLiveEnvelopeOK(raw []byte) bool {
	var env struct {
		Data struct {
			Domains map[string]struct {
				Expired bool            `json:"expired"`
				Body    json.RawMessage `json:"body"`
			} `json:"domains"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Data.Domains == nil {
		return false
	}
	sh, hasSH := env.Data.Domains["system_health"]
	if !hasSH {
		return true
	}
	if sh.Expired {
		return false
	}
	var hb struct {
		ComponentStates map[string]struct {
			State string `json:"state"`
		} `json:"component_states"`
		WAL string `json:"wal"`
	}
	if len(sh.Body) > 0 && json.Unmarshal(sh.Body, &hb) == nil {
		if st, ok := hb.ComponentStates["storage"]; ok && (st.State == "unavailable" || st.State == "critical") {
			return false
		}
	}
	return true
}

// readHealth records the runtime evidence of the System Health domain: Go
// heap and goroutines, Ping/Infra/Players freshness, degraded components and
// SSE delivery counters. A missing domain leaves HealthSeen false, so the
// evaluation reports the evidence as missing instead of healthy.
func readHealth(raw []byte, s *Sample) {
	var env struct {
		Data struct {
			Domains map[string]struct {
				Expired bool            `json:"expired"`
				Body    json.RawMessage `json:"body"`
			} `json:"domains"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return
	}
	sh, ok := env.Data.Domains["system_health"]
	if !ok || sh.Expired || len(sh.Body) == 0 {
		return
	}
	var hb struct {
		Domains map[string]struct {
			Available bool `json:"available"`
			Expired   bool `json:"expired"`
		} `json:"domains"`
		ComponentStates map[string]struct {
			State string `json:"state"`
		} `json:"component_states"`
		Process *struct {
			HeapAllocBytes uint64 `json:"heap_alloc_bytes"`
			Goroutines     int    `json:"goroutines"`
		} `json:"process"`
		Delivery *struct {
			Rejected      int64    `json:"rejected"`
			SlowClosed    int64    `json:"slow_closed"`
			MaxDeliveryMs *float64 `json:"max_delivery_ms"`
		} `json:"delivery"`
	}
	if json.Unmarshal(sh.Body, &hb) != nil || hb.Process == nil || hb.Process.Goroutines <= 0 {
		return
	}
	s.HealthSeen = true
	s.HeapAllocBytes, s.Goroutines = hb.Process.HeapAllocBytes, hb.Process.Goroutines
	fresh := func(name string) bool { d, ok := hb.Domains[name]; return ok && d.Available && !d.Expired }
	s.PingFresh, s.InfraFresh, s.PlayersFresh = fresh("ping"), fresh("infra"), fresh("players")
	for name, st := range hb.ComponentStates {
		if st.State != "ok" && st.State != "disabled" {
			s.DegradedComps = append(s.DegradedComps, name+":"+st.State)
		}
	}
	sort.Strings(s.DegradedComps)
	if hb.Delivery != nil {
		s.SSERejected, s.SSESlowClosed = hb.Delivery.Rejected, hb.Delivery.SlowClosed
		if hb.Delivery.MaxDeliveryMs != nil {
			s.SSEMaxDeliveryMs = *hb.Delivery.MaxDeliveryMs
		}
	}
}

func probeProm(ctx context.Context, c *http.Client, promBase string, s *Sample) {
	s.PromAttempted = true
	q := func(expr string) (int64, error) {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(pctx, http.MethodGet, promBase+"/api/v1/query?query="+url.QueryEscape(expr), nil)
		if err != nil {
			return 0, err
		}
		resp, err := c.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		if err != nil {
			return 0, err
		}
		if resp.StatusCode != http.StatusOK {
			return 0, fmt.Errorf("http_%d", resp.StatusCode)
		}
		var out struct {
			Status string `json:"status"`
			Data   struct {
				Result []struct {
					Value []any `json:"value"`
				} `json:"result"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || out.Status != "success" {
			return 0, errors.New("prom_bad_json")
		}
		if len(out.Data.Result) == 0 || len(out.Data.Result[0].Value) < 2 {
			return 0, nil
		}
		vstr, _ := out.Data.Result[0].Value[1].(string)
		v, _ := strconv.ParseFloat(vstr, 64)
		return int64(math.Ceil(v)), nil
	}

	start := time.Now()
	up, err := q(`count(up==1)`)
	s.PromQueryMillis = float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		s.PromError = err.Error()
		return
	}
	probes, err := q(`count(probe_success)`)
	if err != nil {
		s.PromError = err.Error()
		return
	}
	down, err := q(`count(up==0)`)
	if err != nil {
		s.PromError = err.Error()
		return
	}
	stale, err := q(`max(time() - timestamp(up))`)
	if err != nil {
		s.PromError = err.Error()
		return
	}
	s.PromUpTargets, s.PromProbeSeries, s.PromDownTargets, s.PromStaleSeconds = up, probes, down, float64(stale)
	s.PromOK = up > 0
}

// inspectParityFile checks the V1/V2 semantic parity report and returns its
// SHA-256 and a summary, both bound into the soak report.
func inspectParityFile(path string) (bool, string, string, error) {
	raw, err := readBounded(path, 4<<20)
	if err != nil {
		return false, "", "", err
	}
	h := sha256.Sum256(raw)
	sum := hex.EncodeToString(h[:])
	var p v1ParityReport
	if err := json.Unmarshal(raw, &p); err != nil {
		return false, sum, "", fmt.Errorf("invalid parity json: %w", err)
	}
	summary := fmt.Sprintf("targets=%d devices=%d total=%d", p.ComparedTargets, p.ComparedDevices, p.TotalCompared)
	if p.Summary != "" {
		summary += " " + p.Summary
	}
	if p.Passed == nil || !*p.Passed {
		return false, sum, summary, errors.New("v1 parity report did not pass")
	}
	if p.V1Mutated == nil || *p.V1Mutated {
		return false, sum, summary, errors.New("v1 parity report indicates v1 mutation or missing v1_mutated=false")
	}
	if p.ComparedTargets <= 0 && p.ComparedDevices <= 0 && p.TotalCompared <= 0 {
		return false, sum, summary, errors.New("v1 parity report has zero compared entities")
	}
	return true, sum, summary, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, 1<<30)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// parseProcStatCPU returns utime+stime of /proc/<pid>/stat in seconds
// (USER_HZ is 100 on Linux).
func parseProcStatCPU(raw string) (float64, bool) {
	idx := strings.LastIndexByte(raw, ')')
	if idx < 0 {
		return 0, false
	}
	f := strings.Fields(raw[idx+1:])
	// fields[0] is field 3; utime (14) and stime (15) are indexes 11 and 12.
	if len(f) <= 12 {
		return 0, false
	}
	u, err1 := strconv.ParseUint(f[11], 10, 64)
	st, err2 := strconv.ParseUint(f[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return float64(u+st) / 100, true
}

func readBounded(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, max)
	}
	return raw, nil
}

func classify(err error) string {
	var ne interface{ Timeout() bool }
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "connect"
}

func classifyDB(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "locked") || strings.Contains(msg, "busy"):
		return "sqlite_busy"
	case strings.Contains(msg, "no such table"):
		return "sqlite_missing_table"
	default:
		return "sqlite_read_failed"
	}
}

func parseProcStatStartTicks(raw string) (uint64, bool) {
	idx := strings.LastIndexByte(raw, ')')
	if idx < 0 || idx+1 >= len(raw) {
		return 0, false
	}
	fields := strings.Fields(raw[idx+1:])
	// fields[0] is field 3 (state); field 22 (starttime) is index 19.
	if len(fields) <= 19 {
		return 0, false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil || ticks == 0 {
		return 0, false
	}
	return ticks, true
}

func procIdentity(pid int) (rss int64, threads int, openFiles int, startTicks uint64, cmdline string, alive bool) {
	statRaw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, 0, 0, "", false
	}
	ticks, ok := parseProcStatStartTicks(string(statRaw))
	if !ok {
		return 0, 0, 0, 0, "", false
	}
	startTicks = ticks

	statusRaw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, 0, 0, 0, "", false
	}
	for _, line := range strings.Split(string(statusRaw), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(v)
		if len(fields) == 0 {
			continue
		}
		switch k {
		case "VmRSS":
			n, _ := strconv.ParseInt(fields[0], 10, 64)
			rss = n * 1024
		case "Threads":
			threads, _ = strconv.Atoi(fields[0])
		}
	}
	if cmdRaw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid)); err == nil {
		cmdline = strings.TrimSpace(strings.ReplaceAll(string(cmdRaw), "\x00", " "))
	}
	if ents, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); err == nil {
		openFiles = len(ents)
	}
	return rss, threads, openFiles, startTicks, cmdline, true
}

func size(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// Evaluate computes the report of samples in self-test mode (preserved for
// unit tests; real acceptance runs use EvaluateWithOptions).
func Evaluate(samples []Sample, require time.Duration, th Thresholds) Report {
	return EvaluateWithOptions(samples, require, th, EvalOptions{Mode: "self-test"})
}

// EvaluateWithOptions computes the acceptance report enforcing process
// identity, DB read integrity, sample interval continuity, operational probes,
// and missing-evidence rejection for standalone/shadow runs.
func EvaluateWithOptions(samples []Sample, require time.Duration, th Thresholds, opts EvalOptions) Report {
	mode := opts.Mode
	if mode == "" {
		mode = "self-test"
	}
	rep := Report{
		Mode:               mode,
		ToolVersion:        opts.ToolVersion,
		BinaryVersion:      opts.BinaryVersion,
		ConfigSHA256:       opts.ConfigSHA256,
		Required:           require.String(),
		Samples:            len(samples),
		Thresholds:         th,
		MissingEvidence:    []string{},
		Failures:           []string{},
		V1ParityPassed:     opts.V1ParityPassed,
		V1ParitySHA256:     opts.V1ParitySHA256,
		V1ParitySummary:    opts.V1ParitySummary,
		BinarySHA256:       opts.BinarySHA256,
		BinaryPath:         opts.BinaryPath,
		DegradedComponents: []string{},
		Note:               "short runs validate the tool and isolated instance only; the 72 h shadow run, parity check, and field acceptance remain RC/production gates",
	}
	if len(samples) == 0 {
		rep.Verdict = "no_samples"
		return rep
	}

	first, last := samples[0], samples[len(samples)-1]
	observed := last.At.Sub(first.At)
	rep.Observed = observed.Round(time.Second).String()

	ready := 0
	lat := make([]float64, 0, len(samples))
	baseIdx := -1
	wasAlive := first.ProcessAlive
	prevTicks := first.ProcessStartTicks
	prevCmdline := first.ProcessCmdline
	sent0 := first.Sent

	var (
		hasPIDEvidence    bool
		hasSQLiteEvidence bool
		liveAttempted     int
		liveOK            int
		sseAttempted      int
		sseOK             int
		promAttempted     int
		promOK            int
		healthSeen        int
		pingFresh         int
		infraFresh        int
		playersFresh      int
		promStaleBad      int
		promDownSamples   int
		cpuSeen           bool
		liveLat           []float64
		promLat           []float64
		degraded          = map[string]bool{}
	)

	for i, s := range samples {
		if i > 0 {
			gap := s.At.Sub(samples[i-1].At).Seconds()
			if gap > rep.MaxSampleGapSeconds {
				rep.MaxSampleGapSeconds = gap
			}
		}
		if s.Ready {
			ready++
		}
		lat = append(lat, s.ReadyMillis)
		if baseIdx < 0 && s.At.Sub(first.At) >= th.Warmup && s.RSSBytes > 0 {
			baseIdx = i
		}
		if s.RSSBytes > rep.RSSMax {
			rep.RSSMax = s.RSSBytes
		}
		if s.OpenFiles > rep.FDMax {
			rep.FDMax = s.OpenFiles
		}
		if s.WALBytes > rep.WALMax {
			rep.WALMax = s.WALBytes
		}
		if s.ProcessAlive && s.ProcessStartTicks > 0 {
			hasPIDEvidence = true
		}
		if i > 0 {
			if wasAlive && !s.ProcessAlive {
				rep.Restarts++
			} else if s.ProcessAlive && ((prevTicks > 0 && s.ProcessStartTicks > 0 && s.ProcessStartTicks != prevTicks) ||
				(prevCmdline != "" && s.ProcessCmdline != "" && s.ProcessCmdline != prevCmdline)) {
				rep.Restarts++
			}
		}
		wasAlive = s.ProcessAlive
		if s.ProcessStartTicks > 0 {
			prevTicks = s.ProcessStartTicks
		}
		if s.ProcessCmdline != "" {
			prevCmdline = s.ProcessCmdline
		}

		if s.DBReadError != "" {
			rep.DBReadErrors++
		} else if s.DBReadAttempted {
			hasSQLiteEvidence = true
		}
		if s.LiveAttempted {
			liveAttempted++
			if s.LiveOK {
				liveOK++
			}
		}
		if s.SSEAttempted {
			sseAttempted++
			if s.SSEOK {
				sseOK++
			}
		}
		if s.PromAttempted {
			promAttempted++
			if s.PromOK {
				promOK++
				promLat = append(promLat, s.PromQueryMillis)
				if s.PromStaleSeconds > rep.PromStaleMaxSeconds {
					rep.PromStaleMaxSeconds = s.PromStaleSeconds
				}
				if th.MaxPromStale > 0 && s.PromStaleSeconds > th.MaxPromStale.Seconds() {
					promStaleBad++
				}
				if s.PromDownTargets > rep.PromDownMax {
					rep.PromDownMax = s.PromDownTargets
				}
				if s.PromDownTargets > 0 {
					promDownSamples++
				}
			}
		}
		if s.LiveOK {
			liveLat = append(liveLat, s.LiveMillis)
		}
		if s.CPUSeconds > 0 {
			cpuSeen = true
		}
		if s.SendAttempts > rep.SendAttempts {
			rep.SendAttempts = s.SendAttempts
		}
		if s.HealthSeen {
			healthSeen++
			if s.HeapAllocBytes > rep.HeapMax {
				rep.HeapMax = s.HeapAllocBytes
			}
			if s.Goroutines > rep.GoroutinesMax {
				rep.GoroutinesMax = s.Goroutines
			}
			if s.PingFresh {
				pingFresh++
			}
			if s.InfraFresh {
				infraFresh++
			}
			if s.PlayersFresh {
				playersFresh++
			}
			for _, c := range s.DegradedComps {
				degraded[c] = true
			}
		}
	}
	for c := range degraded {
		rep.DegradedComponents = append(rep.DegradedComponents, c)
	}
	sort.Strings(rep.DegradedComponents)
	// Heap/goroutine baseline and end come from the health samples.
	var hBase, hEnd *Sample
	for i := range samples {
		if !samples[i].HealthSeen {
			continue
		}
		if hBase == nil && (samples[i].At.Sub(first.At) >= th.Warmup || i == len(samples)-1) {
			hBase = &samples[i]
		}
		hEnd = &samples[i]
	}
	if hBase == nil {
		hBase = hEnd
	}
	if hBase != nil {
		rep.HeapBaseline, rep.GoroutinesBaseline = hBase.HeapAllocBytes, hBase.Goroutines
		rep.HeapEnd, rep.GoroutinesEnd = hEnd.HeapAllocBytes, hEnd.Goroutines
	}
	if healthSeen > 0 {
		rep.PingFreshness = float64(pingFresh) / float64(healthSeen)
		rep.InfraFreshness = float64(infraFresh) / float64(healthSeen)
		rep.PlayersFreshness = float64(playersFresh) / float64(healthSeen)
	}
	rep.LiveP99 = percentile(liveLat, 0.99)
	rep.PromQueryP99 = percentile(promLat, 0.99)
	if cpuSeen && observed > 0 {
		c0 := samples[baseIdxCPU(samples)]
		if span := last.At.Sub(c0.At).Seconds(); span > 0 {
			rep.CPUAvgPercent = (last.CPUSeconds - c0.CPUSeconds) / span * 100
		}
	}
	if first.HealthSeen || last.HealthSeen {
		rep.SSERejectedDelta = last.SSERejected - firstHealth(samples).SSERejected
		rep.SSESlowClosedDelta = last.SSESlowClosed - firstHealth(samples).SSESlowClosed
	}

	if baseIdx < 0 {
		baseIdx = 0
	}
	base := samples[baseIdx]
	rep.RSSBaseline, rep.FDBaseline, rep.RSSEnd = base.RSSBytes, base.OpenFiles, last.RSSBytes
	rep.Availability = float64(ready) / float64(len(samples))
	rep.ReadyP99 = percentile(lat, 0.99)
	rep.Sent = last.Sent - sent0
	if liveAttempted > 0 {
		rep.LiveAvailability = float64(liveOK) / float64(liveAttempted)
	}
	rep.SSEChecksPassed = sseOK
	if promAttempted > 0 {
		rep.PromAvailability = float64(promOK) / float64(promAttempted)
	}

	if rep.Availability < th.MinAvailability {
		rep.Failures = append(rep.Failures, fmt.Sprintf("availability %.5f < %.5f", rep.Availability, th.MinAvailability))
	}
	if rep.ReadyP99 > th.MaxReadyMillis {
		rep.Failures = append(rep.Failures, fmt.Sprintf("ready p99 %.1fms > %.1fms", rep.ReadyP99, th.MaxReadyMillis))
	}
	if base.RSSBytes > 0 && float64(last.RSSBytes) > float64(base.RSSBytes)*(1+th.MaxRSSGrowth) {
		rep.Failures = append(rep.Failures, fmt.Sprintf("rss grew from %d to %d", base.RSSBytes, last.RSSBytes))
	}
	if base.RSSBytes > 0 && last.OpenFiles-base.OpenFiles > th.MaxFDGrowth {
		rep.Failures = append(rep.Failures, fmt.Sprintf("open files grew from %d to %d", base.OpenFiles, last.OpenFiles))
	}
	if rep.WALMax > th.MaxWALBytes {
		rep.Failures = append(rep.Failures, fmt.Sprintf("wal reached %d bytes", rep.WALMax))
	}
	if rep.Restarts > 0 {
		rep.Failures = append(rep.Failures, fmt.Sprintf("process disappeared or restarted %d time(s)", rep.Restarts))
	}
	if th.MaxSampleGap > 0 && rep.MaxSampleGapSeconds > th.MaxSampleGap.Seconds() {
		rep.Failures = append(rep.Failures, fmt.Sprintf("max sample gap %.1fs > %.1fs", rep.MaxSampleGapSeconds, th.MaxSampleGap.Seconds()))
	}
	if rep.DBReadErrors > 0 {
		rep.Failures = append(rep.Failures, fmt.Sprintf("sqlite read errors: %d", rep.DBReadErrors))
	}
	if th.ShadowNoSend && (rep.Sent != 0 || first.Sent != 0 || rep.SendAttempts != 0) {
		rep.Failures = append(rep.Failures, fmt.Sprintf("shadow mode: %d deliveries sent, %d with send attempts", last.Sent, rep.SendAttempts))
	}
	if cpuSeen && th.MaxCPUPercent > 0 && rep.CPUAvgPercent > th.MaxCPUPercent {
		rep.Failures = append(rep.Failures, fmt.Sprintf("average cpu %.1f%% > %.1f%%", rep.CPUAvgPercent, th.MaxCPUPercent))
	}
	if healthSeen > 0 && th.MaxGoroutineGrowth > 0 && rep.GoroutinesEnd-rep.GoroutinesBaseline > th.MaxGoroutineGrowth {
		rep.Failures = append(rep.Failures, fmt.Sprintf("goroutines grew from %d to %d", rep.GoroutinesBaseline, rep.GoroutinesEnd))
	}
	if healthSeen > 0 && th.MaxHeapGrowth > 0 && rep.HeapBaseline > 0 && float64(rep.HeapEnd) > float64(rep.HeapBaseline)*(1+th.MaxHeapGrowth) {
		rep.Failures = append(rep.Failures, fmt.Sprintf("heap grew from %d to %d", rep.HeapBaseline, rep.HeapEnd))
	}
	if promStaleBad > 0 {
		rep.Failures = append(rep.Failures, fmt.Sprintf("prometheus scrapes stale in %d sample(s), max %.1fs > %.1fs", promStaleBad, rep.PromStaleMaxSeconds, th.MaxPromStale.Seconds()))
	}
	if promOK > 0 && float64(promOK-promDownSamples)/float64(promOK) < th.MinAvailability {
		rep.Failures = append(rep.Failures, fmt.Sprintf("prometheus reported down targets in %d of %d sample(s)", promDownSamples, promOK))
	}
	if th.MaxLiveMillis > 0 && rep.LiveP99 > th.MaxLiveMillis {
		rep.Failures = append(rep.Failures, fmt.Sprintf("live p99 %.1fms > %.1fms", rep.LiveP99, th.MaxLiveMillis))
	}
	if th.MaxPromQueryMs > 0 && rep.PromQueryP99 > th.MaxPromQueryMs {
		rep.Failures = append(rep.Failures, fmt.Sprintf("prometheus query p99 %.1fms > %.1fms", rep.PromQueryP99, th.MaxPromQueryMs))
	}
	if rep.SSERejectedDelta > 0 || rep.SSESlowClosedDelta > 0 {
		rep.Failures = append(rep.Failures, fmt.Sprintf("sse rejected %d / slow-closed %d during run", rep.SSERejectedDelta, rep.SSESlowClosedDelta))
	}
	if healthSeen > 0 {
		for _, f := range []struct {
			name string
			v    float64
		}{{"ping", rep.PingFreshness}, {"infra", rep.InfraFreshness}, {"players", rep.PlayersFreshness}} {
			if f.v > 0 && f.v < th.MinAvailability {
				rep.Failures = append(rep.Failures, fmt.Sprintf("%s domain fresh in %.5f of samples < %.5f", f.name, f.v, th.MinAvailability))
			}
		}
	}
	if len(rep.DegradedComponents) > 0 {
		rep.Failures = append(rep.Failures, "degraded components: "+strings.Join(rep.DegradedComponents, ","))
	}
	if liveAttempted > 0 && rep.LiveAvailability < th.MinAvailability {
		rep.Failures = append(rep.Failures, fmt.Sprintf("live api availability %.5f < %.5f", rep.LiveAvailability, th.MinAvailability))
	}
	if sseAttempted > 0 && sseOK == 0 {
		rep.Failures = append(rep.Failures, "sse stream probe failed all attempts")
	}
	if promAttempted > 0 && rep.PromAvailability < th.MinAvailability {
		rep.Failures = append(rep.Failures, fmt.Sprintf("prometheus availability %.5f < %.5f", rep.PromAvailability, th.MinAvailability))
	}
	if opts.V1ParityChecked && opts.V1ParityError != "" {
		rep.Failures = append(rep.Failures, "v1 parity check failed: "+opts.V1ParityError)
	} else if opts.V1ParityChecked && !opts.V1ParityPassed {
		rep.Failures = append(rep.Failures, "v1 parity check failed")
	}

	if mode == "standalone" || mode == "shadow" {
		if !hasPIDEvidence {
			rep.MissingEvidence = append(rep.MissingEvidence, "pid_identity")
		}
		if !hasSQLiteEvidence {
			rep.MissingEvidence = append(rep.MissingEvidence, "sqlite_read")
		}
		if liveAttempted == 0 {
			rep.MissingEvidence = append(rep.MissingEvidence, "live_api")
		}
		if sseAttempted == 0 {
			rep.MissingEvidence = append(rep.MissingEvidence, "live_sse")
		}
		if promAttempted == 0 {
			rep.MissingEvidence = append(rep.MissingEvidence, "prometheus")
		}
		if mode == "shadow" && !opts.V1ParityChecked {
			rep.MissingEvidence = append(rep.MissingEvidence, "v1_parity")
		}
		if opts.BinarySHA256 == "" {
			rep.MissingEvidence = append(rep.MissingEvidence, "binary_identity")
		}
		if opts.BinaryVersion == "" {
			rep.MissingEvidence = append(rep.MissingEvidence, "binary_version")
		}
		if opts.ConfigSHA256 == "" {
			rep.MissingEvidence = append(rep.MissingEvidence, "config_sha256")
		}
		if !cpuSeen {
			rep.MissingEvidence = append(rep.MissingEvidence, "cpu")
		}
		if healthSeen == 0 {
			rep.MissingEvidence = append(rep.MissingEvidence, "runtime_health")
		} else {
			if pingFresh == 0 {
				rep.MissingEvidence = append(rep.MissingEvidence, "ping_runtime")
			}
			if infraFresh == 0 {
				rep.MissingEvidence = append(rep.MissingEvidence, "infra_runtime")
			}
			if playersFresh == 0 {
				rep.MissingEvidence = append(rep.MissingEvidence, "players_runtime")
			}
		}
		if promOK == 0 {
			rep.MissingEvidence = append(rep.MissingEvidence, "prometheus_targets")
		}
		if sseOK == 0 {
			rep.MissingEvidence = append(rep.MissingEvidence, "live_sse_event")
		}
	}

	switch {
	case len(rep.Failures) > 0:
		rep.Verdict = "failed"
	case len(rep.MissingEvidence) > 0:
		rep.Verdict = "incomplete_evidence"
	case mode == "self-test":
		// The self-test only proves the tool; it never yields an acceptance
		// verdict, however long it ran.
		rep.Verdict = "self_test_passed"
	case require >= 72*time.Hour && observed >= require:
		rep.Verdict = "passed_72h"
	default:
		rep.Verdict = "short_run_passed"
	}
	return rep
}

func baseIdxCPU(samples []Sample) int {
	for i, s := range samples {
		if s.CPUSeconds > 0 {
			return i
		}
	}
	return 0
}

func firstHealth(samples []Sample) Sample {
	for _, s := range samples {
		if s.HealthSeen {
			return s
		}
	}
	return Sample{}
}

func percentile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	idx := int(float64(len(s)-1) * p)
	return s[idx]
}
