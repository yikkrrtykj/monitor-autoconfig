// Command v2soak is the V2.0-E E6 stability acceptance tool. It samples a
// running V2 instance from outside (read only): /readyz, the process
// (RSS, threads, open files from /proc), the database and WAL size and,
// read-only from SQLite, the notification deliveries that left the process.
// It writes one JSON line per sample and a final report.
//
// The verdict names the duration actually observed: passed_72h only when at
// least -require (default 72h) was sampled; a shorter run that meets every
// threshold is short_run_passed and never stands for the 72 h gate.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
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

// Sample is one observation.
type Sample struct {
	At           time.Time `json:"at"`
	Ready        bool      `json:"ready"`
	ReadyStatus  int       `json:"ready_status"`
	ReadyMillis  float64   `json:"ready_ms"`
	ReadyError   string    `json:"ready_error,omitempty"`
	RSSBytes     int64     `json:"rss_bytes"`
	Threads      int       `json:"threads"`
	OpenFiles    int       `json:"open_files"`
	DBBytes      int64     `json:"db_bytes"`
	WALBytes     int64     `json:"wal_bytes"`
	Sent         int64     `json:"deliveries_sent"`
	Suppressed   int64     `json:"deliveries_suppressed"`
	ProcessAlive bool      `json:"process_alive"`
}

// Thresholds of the verdict.
type Thresholds struct {
	MinAvailability float64       `json:"min_availability"`
	MaxReadyMillis  float64       `json:"max_ready_p99_ms"`
	MaxRSSGrowth    float64       `json:"max_rss_growth_ratio"`
	MaxFDGrowth     int           `json:"max_open_files_growth"`
	MaxWALBytes     int64         `json:"max_wal_bytes"`
	Warmup          time.Duration `json:"warmup"`
	ShadowNoSend    bool          `json:"shadow_no_send"`
}

// Report is the final result.
type Report struct {
	Verdict      string     `json:"verdict"` // passed_72h, short_run_passed, failed, no_samples
	Required     string     `json:"required_duration"`
	Observed     string     `json:"observed_duration"`
	Samples      int        `json:"samples"`
	Availability float64    `json:"availability"`
	ReadyP99     float64    `json:"ready_p99_ms"`
	RSSBaseline  int64      `json:"rss_baseline_bytes"`
	RSSMax       int64      `json:"rss_max_bytes"`
	RSSEnd       int64      `json:"rss_end_bytes"`
	FDBaseline   int        `json:"open_files_baseline"`
	FDMax        int        `json:"open_files_max"`
	WALMax       int64      `json:"wal_max_bytes"`
	Sent         int64      `json:"deliveries_sent_during_run"`
	Restarts     int        `json:"process_gaps"`
	Failures     []string   `json:"failures"`
	Thresholds   Thresholds `json:"thresholds"`
	Note         string     `json:"note"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("v2soak", flag.ContinueOnError)
	base := fs.String("url", "http://127.0.0.1:8080", "V2 base URL (loopback)")
	pid := fs.Int("pid", 0, "V2 process id (0: process facts not sampled)")
	dataDir := fs.String("data-dir", "", "V2 data directory (database read only)")
	duration := fs.Duration("duration", 72*time.Hour, "how long to sample")
	require := fs.Duration("require", 72*time.Hour, "duration that the full verdict requires")
	interval := fs.Duration("interval", 10*time.Second, "sample interval")
	out := fs.String("out", "", "directory for samples.jsonl and report.json (must not exist)")
	shadow := fs.Bool("shadow", true, "the instance runs in shadow mode: any sent delivery fails the run")
	th := Thresholds{MinAvailability: 0.999, MaxReadyMillis: 500, MaxRSSGrowth: 0.25, MaxFDGrowth: 64, MaxWALBytes: 256 << 20, Warmup: 10 * time.Minute}
	fs.Float64Var(&th.MinAvailability, "min-availability", th.MinAvailability, "minimum ready ratio")
	fs.Float64Var(&th.MaxReadyMillis, "max-ready-ms", th.MaxReadyMillis, "maximum p99 /readyz latency")
	fs.Float64Var(&th.MaxRSSGrowth, "max-rss-growth", th.MaxRSSGrowth, "maximum RSS growth after warm-up (ratio)")
	fs.IntVar(&th.MaxFDGrowth, "max-fd-growth", th.MaxFDGrowth, "maximum open-file growth after warm-up")
	fs.Int64Var(&th.MaxWALBytes, "max-wal-bytes", th.MaxWALBytes, "maximum WAL size")
	fs.DurationVar(&th.Warmup, "warmup", th.Warmup, "baseline is taken after this time")
	if err := fs.Parse(args); err != nil {
		return err
	}
	th.ShadowNoSend = *shadow
	u, err := url.Parse(*base)
	if err != nil || u.Hostname() == "" {
		return errors.New("-url must be an http URL")
	}
	if h := u.Hostname(); h != "127.0.0.1" && h != "localhost" && h != "::1" {
		return errors.New("-url must be a loopback address (the tool never reaches beyond the host)")
	}
	if *out == "" {
		return errors.New("-out is required")
	}
	if err := os.Mkdir(*out, 0o700); err != nil {
		return fmt.Errorf("-out: %w", err)
	}
	if *interval < time.Second || *duration < *interval {
		return errors.New("-interval must be >= 1s and <= -duration")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	f, err := os.OpenFile(filepath.Join(*out, "samples.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var db *sql.DB
	if *dataDir != "" {
		db, err = sql.Open("sqlite", "file:"+filepath.Join(*dataDir, "monitor.db")+"?mode=ro&_pragma=busy_timeout(2000)")
		if err != nil {
			return err
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
	}
	var samples []Sample
	deadline := time.Now().Add(*duration)
	tick := time.NewTicker(*interval)
	defer tick.Stop()
	for {
		s := sample(ctx, client, strings.TrimRight(*base, "/"), *pid, *dataDir, db)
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
	rep := Evaluate(samples, *require, th)
	raw, _ := json.MarshalIndent(rep, "", "  ")
	if err := os.WriteFile(filepath.Join(*out, "report.json"), append(raw, '\n'), 0o600); err != nil {
		return err
	}
	_, err = stdout.Write(append(raw, '\n'))
	return err
}

func sample(ctx context.Context, c *http.Client, base string, pid int, dataDir string, db *sql.DB) Sample {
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
		s.RSSBytes, s.Threads, s.ProcessAlive = procStatus(pid)
		if ents, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); err == nil {
			s.OpenFiles = len(ents)
		}
	}
	if dataDir != "" {
		s.DBBytes = size(filepath.Join(dataDir, "monitor.db"))
		s.WALBytes = size(filepath.Join(dataDir, "monitor.db-wal"))
	}
	if db != nil {
		qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_ = db.QueryRowContext(qctx, `SELECT count(*) FILTER (WHERE state='sent'), count(*) FILTER (WHERE state LIKE 'suppressed%') FROM notification_deliveries`).Scan(&s.Sent, &s.Suppressed)
		cancel()
	}
	return s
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

func procStatus(pid int) (rss int64, threads int, alive bool) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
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
	return rss, threads, true
}

func size(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// Evaluate computes the report of samples (pure; tested).
func Evaluate(samples []Sample, require time.Duration, th Thresholds) Report {
	rep := Report{Required: require.String(), Samples: len(samples), Thresholds: th, Failures: []string{},
		Note: "short runs validate the tool and the isolated instance only; the 72 h shadow run and field acceptance remain RC/production gates"}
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
	wasAlive := true
	sent0 := first.Sent
	for i, s := range samples {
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
		if i > 0 && wasAlive && !s.ProcessAlive && first.ProcessAlive {
			rep.Restarts++
		}
		wasAlive = s.ProcessAlive
	}
	if baseIdx < 0 {
		baseIdx = 0
	}
	base := samples[baseIdx]
	rep.RSSBaseline, rep.FDBaseline, rep.RSSEnd = base.RSSBytes, base.OpenFiles, last.RSSBytes
	rep.Availability = float64(ready) / float64(len(samples))
	rep.ReadyP99 = percentile(lat, 0.99)
	rep.Sent = last.Sent - sent0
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
		rep.Failures = append(rep.Failures, fmt.Sprintf("process disappeared %d time(s)", rep.Restarts))
	}
	if th.ShadowNoSend && (rep.Sent != 0 || first.Sent != 0) {
		rep.Failures = append(rep.Failures, fmt.Sprintf("shadow mode: %d deliveries were sent", last.Sent))
	}
	switch {
	case len(rep.Failures) > 0:
		rep.Verdict = "failed"
	case observed >= require:
		rep.Verdict = "passed_72h"
		if require != 72*time.Hour {
			rep.Verdict = "passed_" + require.String()
		}
	default:
		rep.Verdict = "short_run_passed"
	}
	return rep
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
