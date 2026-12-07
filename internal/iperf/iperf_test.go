package iperf

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const sampleJSON = `{"start":{},"intervals":[
 {"streams":[{"start":0,"end":1,"seconds":1,"bytes":1000000,"bits_per_second":8000000,"retransmits":1},{"start":0,"end":1,"seconds":1,"bytes":1000000,"bits_per_second":8000000}]},
 {"sum":{"start":1,"end":2,"seconds":1,"bytes":3000000,"bits_per_second":24000000,"retransmits":0}}],
 "end":{"sum_sent":{"seconds":2,"bytes":5000000,"bits_per_second":20000000,"retransmits":3},
        "sum_received":{"seconds":2,"bytes":4900000,"bits_per_second":19600000}}}`

func TestParseV1Contract(t *testing.T) {
	r, err := Parse([]byte("warning: banner\n" + sampleJSON + "\ntrailer"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Mbps != 19.6 || r.Retransmits != 3 || r.Bytes != 4900000 || r.Sender.Mbps != 20 || len(r.Intervals) != 2 || r.Intervals[0].Mbps != 16 || *r.Intervals[0].Retransmits != 1 {
		t.Fatalf("%+v", r)
	}
	for _, bad := range []string{`[1,2]`, `{"error":"unable to connect to server: Connection refused"}`, `{"end":{}}`, `nonsense`} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if _, err := Parse([]byte(`{"error":"the server is busy running a test"}`)); err == nil || err.Error() != "server_busy" {
		t.Fatalf("summary: %v", err)
	}
}

func TestCheckWhitelist(t *testing.T) {
	s := Settings{Enabled: true, Servers: []Server{{Label: "HK", Server: "speedtest.hkg12.hk.leaseweb.net", Ports: "5201-5210"}}}
	c, err := Check(s, Request{Server: "speedtest.hkg12.hk.leaseweb.net"})
	if err != nil || len(c.Ports) != 10 || c.Duration != 10 || c.Parallel != 10 || len(c.Reverse) != 2 || c.Label != "HK" {
		t.Fatalf("%+v %v", c, err)
	}
	for name, c := range map[string]struct {
		s    Settings
		r    Request
		code string
	}{
		"disabled":       {Settings{}, Request{Server: "a.example"}, ErrDisabled},
		"not configured": {s, Request{Server: "other.example"}, ErrTargetForbidden},
		"option inject":  {Settings{Enabled: true, AllowCustom: true}, Request{Server: "-R"}, ErrTarget},
		"shell meta":     {Settings{Enabled: true, AllowCustom: true}, Request{Server: "a.example;rm -rf /"}, ErrTarget},
		"11 ports":       {s, Request{Server: s.Servers[0].Server, Ports: "5201-5211"}, ErrPorts},
		"duration":       {s, Request{Server: s.Servers[0].Server, Duration: 31}, ErrDuration},
		"parallel":       {s, Request{Server: s.Servers[0].Server, Parallel: 21}, ErrParallel},
		"direction":      {s, Request{Server: s.Servers[0].Server, Direction: "sideways"}, ErrDirection},
	} {
		if _, err := Check(c.s, c.r); CodeOf(err) != c.code {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if got := ValidateSettings(Settings{Servers: []Server{{Server: "10.0.0.1", Ports: "5201"}, {Server: "x", Ports: "1-99"}}}); len(got) != 2 {
		t.Fatalf("validate: %v", got)
	}
}

type fakeExec struct {
	mu    sync.Mutex
	calls [][]string
	fn    func(ctx context.Context, args []string) ([]byte, []byte, error)
}

func (f *fakeExec) run(ctx context.Context, path string, args []string) ([]byte, []byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string{path}, args...))
	f.mu.Unlock()
	return f.fn(ctx, args)
}

func publicResolver(addrs ...string) Resolver {
	return func(context.Context, string) ([]netip.Addr, error) {
		var out []netip.Addr
		for _, a := range addrs {
			out = append(out, netip.MustParseAddr(a))
		}
		return out, nil
	}
}

func settings() Settings {
	return Settings{Enabled: true, Servers: []Server{{Label: "HK", Server: "iperf.example.net", Ports: "5201-5203"}}}
}

func TestRunnerArgvFallbackAndHistory(t *testing.T) {
	var audits []string
	var amu sync.Mutex
	fe := &fakeExec{fn: func(ctx context.Context, args []string) ([]byte, []byte, error) {
		if args[3] == "5201" { // first port busy
			return []byte(`{"error":"the server is busy running a test"}`), nil, errors.New("exit status 1")
		}
		return []byte(sampleJSON), nil, nil
	}}
	r := &Runner{Path: "/usr/bin/iperf3", Exec: fe.run, Resolve: publicResolver("2606:4700::1", "23.249.58.14"),
		Audit: func(_ context.Context, actor, ws, action, object, result string, _ map[string]any) {
			amu.Lock()
			audits = append(audits, ws+" "+action+" "+result)
			amu.Unlock()
		}}
	task, err := r.Start(context.Background(), "ws-a", "u1", settings(), Request{Server: "iperf.example.net", Duration: 3, Parallel: 2})
	if err != nil || task.Address != "23.249.58.14" {
		t.Fatalf("%+v %v", task, err)
	}
	r.Wait()
	got, ok := r.Status("ws-a", task.ID)
	if !ok || got.State != StateComplete || len(got.Results) != 2 || got.Results[1].Direction != "download" || got.Percent != 100 {
		t.Fatalf("status: %+v", got)
	}
	// The vetted address, never the name, and an argument vector.
	first := fe.calls[0]
	want := []string{"/usr/bin/iperf3", "-c", "23.249.58.14", "-p", "5201", "--connect-timeout", "3000", "-t", "3", "-P", "2", "-J"}
	if strings.Join(first, " ") != strings.Join(want, " ") {
		t.Fatalf("argv: %v", first)
	}
	// Download reuses the port that worked first (V1) and adds -R.
	last := fe.calls[len(fe.calls)-1]
	if last[4] != "5202" || last[len(last)-1] != "-R" {
		t.Fatalf("download argv: %v", last)
	}
	// Workspace isolation: another Workspace sees no such task.
	if _, ok := r.Status("ws-b", task.ID); ok {
		t.Fatal("task visible to another workspace")
	}
	if _, err := r.Stop(context.Background(), "ws-b", "u2", task.ID); CodeOf(err) != ErrNotFound {
		t.Fatalf("cross-workspace stop: %v", err)
	}
	if h := r.History("ws-a"); len(h) != 1 || len(r.History("ws-b")) != 0 {
		t.Fatalf("history: %d", len(h))
	}
	amu.Lock()
	defer amu.Unlock()
	if len(audits) != 2 || audits[0] != "ws-a diagnostics.iperf.start success" || audits[1] != "ws-a diagnostics.iperf.finish success" {
		t.Fatalf("audits: %v", audits)
	}
}

func TestRunnerRefusesInternalAndRebinding(t *testing.T) {
	r := &Runner{Exec: (&fakeExec{fn: func(context.Context, []string) ([]byte, []byte, error) { return []byte(sampleJSON), nil, nil }}).run}
	s := settings()
	// One internal answer among public ones refuses the name.
	r.Resolve = publicResolver("23.249.58.14", "10.0.0.5")
	if _, err := r.Start(context.Background(), "ws", "u", s, Request{Server: "iperf.example.net"}); CodeOf(err) != ErrTargetInternal {
		t.Fatalf("mixed answers: %v", err)
	}
	s.AllowCustom = true
	for _, a := range []string{"127.0.0.1", "192.168.1.1", "169.254.1.1", "100.64.0.1", "::1", "fd00::1", "0.0.0.0"} {
		if _, err := r.Start(context.Background(), "ws", "u", s, Request{Server: a}); CodeOf(err) != ErrTargetInternal {
			t.Fatalf("%s: %v", a, err)
		}
	}
	// Explicitly allowed internal targets run.
	s.AllowInternal = true
	if _, err := r.Start(context.Background(), "ws", "u", s, Request{Server: "10.1.2.3", Ports: "5201"}); err != nil {
		t.Fatal(err)
	}
	r.Wait()
}

func TestRunnerSingleTaskStopAndDeadline(t *testing.T) {
	started := make(chan struct{}, 4)
	var killed atomic.Int32
	fe := &fakeExec{fn: func(ctx context.Context, args []string) ([]byte, []byte, error) {
		started <- struct{}{}
		<-ctx.Done()
		killed.Add(1)
		return nil, nil, ctx.Err()
	}}
	r := &Runner{Exec: fe.run, Resolve: publicResolver("23.249.58.14")}
	task, err := r.Start(context.Background(), "ws-a", "u", settings(), Request{Server: "iperf.example.net", Duration: 3})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	// One test on the instance, whichever Workspace asks.
	if _, err := r.Start(context.Background(), "ws-b", "u", settings(), Request{Server: "iperf.example.net"}); CodeOf(err) != ErrBusy {
		t.Fatalf("second start: %v", err)
	}
	if busy, own := r.Busy("ws-b"); !busy || own {
		t.Fatalf("busy: %v %v", busy, own)
	}
	live, _ := r.Status("ws-a", "")
	if live.State != StateRunning || live.Phase != "upload" || live.CurrentPort != 5201 {
		t.Fatalf("live: %+v", live)
	}
	got, err := r.Stop(context.Background(), "ws-a", "u", task.ID)
	if err != nil || got.State != StateCancelled || killed.Load() != 1 {
		t.Fatalf("stop: %+v %v %d", got, err, killed.Load())
	}
	// The total deadline bounds a task across ports and directions.
	r2 := &Runner{Exec: fe.run, Resolve: publicResolver("23.249.58.14"), Total: 300 * time.Millisecond}
	start := time.Now()
	if _, err := r2.Start(context.Background(), "ws", "u", settings(), Request{Server: "iperf.example.net", Duration: 30}); err != nil {
		t.Fatal(err)
	}
	r2.Wait()
	st, _ := r2.Status("ws", "")
	if st.State != StateFailed || st.Message != ErrDeadline || time.Since(start) > 3*time.Second {
		t.Fatalf("deadline: %+v %v", st, time.Since(start))
	}
}

// TestRunnerRealProcess runs a real executable through ExecCommand (an
// iperf3 stand-in script): argument vector, bounded output, killed on stop.
func TestRunnerRealProcess(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := filepath.Join(dir, "iperf3")
	body := "#!" + sh + "\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >> " + argsFile + "; done\n" +
		"case \"$*\" in *-R*) sleep 30;; esac\ncat <<'EOF'\n" + sampleJSON + "\nEOF\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Path: script, Resolve: publicResolver("23.249.58.14")}
	task, err := r.Start(context.Background(), "ws", "u", settings(), Request{Server: "iperf.example.net", Ports: "5201", Duration: 3})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := r.Status("ws", task.ID)
		if st.Direction == "download" || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	start := time.Now()
	st, _ := r.Stop(context.Background(), "ws", "u", task.ID)
	if st.State != StateCancelled || len(st.Results) != 1 || st.Results[0].Mbps != 19.6 || time.Since(start) > 4*time.Second {
		t.Fatalf("real process: %+v %v", st, time.Since(start))
	}
	b, _ := os.ReadFile(argsFile)
	if !strings.HasPrefix(string(b), "-c\n23.249.58.14\n-p\n5201\n") {
		t.Fatalf("argv seen by the process: %q", b)
	}
	// A missing binary is "unavailable", not a crash.
	r = &Runner{Path: filepath.Join(dir, "missing"), Resolve: publicResolver("23.249.58.14")}
	if _, err := r.Start(context.Background(), "ws", "u", settings(), Request{Server: "iperf.example.net", Ports: "5201", Duration: 3}); err != nil {
		t.Fatal(err)
	}
	r.Wait()
	if st, _ := r.Status("ws", ""); st.State != StateFailed || st.Message != ErrUnavailable {
		t.Fatalf("missing binary: %+v", st)
	}
}
