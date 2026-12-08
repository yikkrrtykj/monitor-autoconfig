package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func series(n int, step time.Duration, f func(i int, s *Sample)) []Sample {
	t0 := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	out := make([]Sample, n)
	for i := range out {
		out[i] = Sample{
			At:                t0.Add(time.Duration(i) * step),
			Ready:             true,
			ReadyStatus:       200,
			ReadyMillis:       2,
			RSSBytes:          100 << 20,
			OpenFiles:         40,
			ProcessAlive:      true,
			ProcessStartTicks: 1001,
			ProcessCmdline:    "/usr/local/bin/monitor serve",
		}
		if f != nil {
			f(i, &out[i])
		}
	}
	return out
}

var th = Thresholds{
	MinAvailability: 0.999,
	MaxReadyMillis:  500,
	MaxRSSGrowth:    0.25,
	MaxFDGrowth:     64,
	MaxWALBytes:     256 << 20,
	MaxSampleGap:    30 * time.Second,
	Warmup:          10 * time.Minute,
	ShadowNoSend:    true,
}

func TestShortRunNeverClaims72h(t *testing.T) {
	rep := Evaluate(series(30, 10*time.Second, nil), 72*time.Hour, th)
	if rep.Verdict != "short_run_passed" {
		t.Fatalf("verdict %s", rep.Verdict)
	}
	rep = EvaluateWithOptions(series(7, 12*time.Hour, nil), 72*time.Hour, Thresholds{
		MinAvailability: 0.999, MaxReadyMillis: 500, MaxRSSGrowth: 0.25, MaxFDGrowth: 64, MaxWALBytes: 256 << 20, Warmup: 10 * time.Minute, ShadowNoSend: true,
	}, EvalOptions{Mode: "self-test"})
	if rep.Verdict != "passed_72h" {
		t.Fatalf("full run: %s %v", rep.Verdict, rep.Failures)
	}
}

func TestFailuresAndPIDRestartAndSampleGap(t *testing.T) {
	cases := map[string]func(i int, s *Sample){
		"availability": func(i int, s *Sample) { s.Ready = i%2 == 0 },
		"rss":          func(i int, s *Sample) { s.RSSBytes = int64(100+i*10) << 20 },
		"fd":           func(i int, s *Sample) { s.OpenFiles = 40 + i*10 },
		"wal":          func(i int, s *Sample) { s.WALBytes = 300 << 20 },
		"sent":         func(i int, s *Sample) { s.Sent = int64(i / 50) },
		"gap":          func(i int, s *Sample) { s.ProcessAlive = i != 40 },
		"latency":      func(i int, s *Sample) { s.ReadyMillis = 900 },
		"pid_reuse": func(i int, s *Sample) {
			if i >= 60 {
				s.ProcessStartTicks = 2002
			}
		},
		"cmdline_changed": func(i int, s *Sample) {
			if i >= 60 {
				s.ProcessCmdline = "/tmp/other"
			}
		},
		"db_error": func(i int, s *Sample) {
			if i == 10 {
				s.DBReadError = "sqlite_busy"
			}
		},
		"sample_gap": func(i int, s *Sample) {
			if i >= 50 {
				s.At = s.At.Add(2 * time.Minute)
			}
		},
	}
	for name, f := range cases {
		rep := Evaluate(series(120, 10*time.Second, f), 72*time.Hour, th)
		if rep.Verdict != "failed" || len(rep.Failures) == 0 {
			t.Errorf("%s: verdict=%s failures=%v", name, rep.Verdict, rep.Failures)
		}
	}
	if rep := Evaluate(nil, time.Hour, th); rep.Verdict != "no_samples" {
		t.Fatal(rep.Verdict)
	}
}

func TestProcStatParserWithSpacesInComm(t *testing.T) {
	line := "1234 (monitor (v2) daemon) S 1 1234 1234 0 -1 4194304 100 0 0 0 10 5 0 0 20 0 4 0 987654 12345678 100 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0"
	ticks, ok := parseProcStatStartTicks(line)
	if !ok || ticks != 987654 {
		t.Fatalf("got ticks=%d ok=%v", ticks, ok)
	}
}

func TestStandaloneAndShadowRejectIdleReadyzOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ready":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	for _, mode := range []string{"standalone", "shadow"} {
		outDir := filepath.Join(t.TempDir(), "soak-"+mode)
		var outBuf strings.Builder
		err := run([]string{
			"-mode", mode,
			"-url", srv.URL,
			"-duration", "120ms",
			"-interval", "50ms",
			"-require", "100ms",
			"-out", outDir,
		}, &outBuf)
		if err == nil || !strings.Contains(err.Error(), "incomplete_evidence") {
			t.Fatalf("%s idle /readyz-only should fail with incomplete_evidence, got err=%v out=%s", mode, err, outBuf.String())
		}
		var rep Report
		if jerr := json.Unmarshal([]byte(outBuf.String()), &rep); jerr != nil {
			t.Fatalf("decode report: %v", jerr)
		}
		if rep.Verdict != "incomplete_evidence" || len(rep.MissingEvidence) < 5 {
			t.Fatalf("%s expected incomplete_evidence with missing list: %+v", mode, rep)
		}
	}
}

func TestEndToEndStandaloneAndShadowSoakRuns(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE notification_deliveries (state TEXT NOT NULL); INSERT INTO notification_deliveries(state) VALUES ('suppressed_disabled');`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	cfgFile := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgFile, []byte(`{"deploy_mode":"standalone"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pwFile := filepath.Join(tmp, "pw")
	if err := os.WriteFile(pwFile, []byte("secret-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parityFile := filepath.Join(tmp, "parity.json")
	if err := os.WriteFile(parityFile, []byte(`{"passed":true,"v1_mutated":false,"compared_targets":12}`), 0o600); err != nil {
		t.Fatal(err)
	}

	v2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ready":true}`))
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "monitor_session", Value: "tok-1", Path: "/"})
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"csrf_token": "c1"}})
		case "/api/v2/workspaces/demo/live":
			c, err := r.Cookie("monitor_session")
			if err != nil || c.Value != "tok-1" {
				http.Error(w, "unauth", 401)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"workspace_id": "demo",
					"domains": map[string]any{
						"system_health": map[string]any{
							"expired": false,
							"body":    map[string]any{"component_states": map[string]any{"storage": map[string]any{"state": "ok"}}},
						},
					},
				},
			})
		case "/api/v2/workspaces/demo/stream":
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(200)
			_, _ = fmt.Fprint(w, "retry: 2000\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer v2Srv.Close()

	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "vector", "result": []any{map[string]any{"value": []any{1765188000, "4"}}}},
		})
	}))
	defer promSrv.Close()

	pid := os.Getpid()
	for _, tc := range []struct {
		mode  string
		extra []string
	}{
		{mode: "standalone"},
		{mode: "shadow", extra: []string{"-v1-parity-file", parityFile}},
	} {
		outDir := filepath.Join(tmp, "out-"+tc.mode)
		args := []string{
			"-mode", tc.mode,
			"-url", v2Srv.URL,
			"-pid", fmt.Sprint(pid),
			"-data-dir", dataDir,
			"-workspace", "demo",
			"-username", "admin",
			"-password-file", pwFile,
			"-prom-url", promSrv.URL,
			"-config", cfgFile,
			"-binary-version", "v2.0.0-rc",
			"-duration", "160ms",
			"-interval", "60ms",
			"-require", "100ms",
			"-out", outDir,
		}
		args = append(args, tc.extra...)
		var outBuf strings.Builder
		if err := run(args, &outBuf); err != nil {
			t.Fatalf("%s soak failed: %v\nout=%s", tc.mode, err, outBuf.String())
		}
		var rep Report
		if err := json.Unmarshal([]byte(outBuf.String()), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.Verdict != "passed_100ms" || len(rep.MissingEvidence) != 0 || rep.LiveAvailability != 1 || rep.PromAvailability != 1 || rep.SSEChecksPassed == 0 || rep.ConfigSHA256 == "" || rep.BinaryVersion != "v2.0.0-rc" {
			t.Fatalf("%s unexpected report: %+v", tc.mode, rep)
		}
		if tc.mode == "shadow" && !rep.V1ParityPassed {
			t.Fatalf("shadow mode did not record v1_parity_passed: %+v", rep)
		}
	}

	// Bad parity file (v1_mutated=true) must fail shadow soak.
	badParity := filepath.Join(tmp, "bad-parity.json")
	_ = os.WriteFile(badParity, []byte(`{"passed":true,"v1_mutated":true,"compared_targets":12}`), 0o600)
	var badOut strings.Builder
	err = run([]string{
		"-mode", "shadow", "-url", v2Srv.URL, "-pid", fmt.Sprint(pid), "-data-dir", dataDir,
		"-workspace", "demo", "-username", "admin", "-password-file", pwFile,
		"-prom-url", promSrv.URL, "-v1-parity-file", badParity,
		"-duration", "120ms", "-interval", "50ms", "-require", "100ms", "-out", filepath.Join(tmp, "out-bad-parity"),
	}, &badOut)
	if err == nil || !strings.Contains(badOut.String(), `"verdict": "failed"`) {
		t.Fatalf("expected failed verdict on v1_mutated parity file, err=%v out=%s", err, badOut.String())
	}
}
