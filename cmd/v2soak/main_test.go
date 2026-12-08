package main

import (
	"testing"
	"time"
)

func series(n int, step time.Duration, f func(i int, s *Sample)) []Sample {
	t0 := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	out := make([]Sample, n)
	for i := range out {
		out[i] = Sample{At: t0.Add(time.Duration(i) * step), Ready: true, ReadyStatus: 200, ReadyMillis: 2, RSSBytes: 100 << 20, OpenFiles: 40, ProcessAlive: true}
		if f != nil {
			f(i, &out[i])
		}
	}
	return out
}

var th = Thresholds{MinAvailability: 0.999, MaxReadyMillis: 500, MaxRSSGrowth: 0.25, MaxFDGrowth: 64, MaxWALBytes: 256 << 20, Warmup: 10 * time.Minute, ShadowNoSend: true}

func TestShortRunNeverClaims72h(t *testing.T) {
	rep := Evaluate(series(30, 10*time.Second, nil), 72*time.Hour, th)
	if rep.Verdict != "short_run_passed" {
		t.Fatalf("verdict %s", rep.Verdict)
	}
	rep = Evaluate(series(7, 12*time.Hour, nil), 72*time.Hour, th)
	if rep.Verdict != "passed_72h" {
		t.Fatalf("full run: %s %v", rep.Verdict, rep.Failures)
	}
}

func TestFailures(t *testing.T) {
	cases := map[string]func(i int, s *Sample){
		"availability": func(i int, s *Sample) { s.Ready = i%2 == 0 },
		"rss":          func(i int, s *Sample) { s.RSSBytes = int64(100+i*10) << 20 },
		"fd":           func(i int, s *Sample) { s.OpenFiles = 40 + i*10 },
		"wal":          func(i int, s *Sample) { s.WALBytes = 300 << 20 },
		"sent":         func(i int, s *Sample) { s.Sent = int64(i / 50) },
		"gap":          func(i int, s *Sample) { s.ProcessAlive = i != 40 },
		"latency":      func(i int, s *Sample) { s.ReadyMillis = 900 },
	}
	for name, f := range cases {
		rep := Evaluate(series(120, 10*time.Second, f), 72*time.Hour, th)
		if rep.Verdict != "failed" || len(rep.Failures) == 0 {
			t.Errorf("%s: %s %v", name, rep.Verdict, rep.Failures)
		}
	}
	if rep := Evaluate(nil, time.Hour, th); rep.Verdict != "no_samples" {
		t.Fatal(rep.Verdict)
	}
}
