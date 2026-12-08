package dhcp

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeviceKeyNormalization(t *testing.T) {
	cases := []struct {
		cfg     Config
		wantKey string
		wantOK  bool
	}{
		{Config{Kind: KindCiscoSSH, Address: "10.0.0.1", Port: 22}, "cisco:10.0.0.1", true},
		{Config{Kind: KindCiscoTelnet, Address: " 10.0.0.1 ", Port: 23}, "cisco:10.0.0.1", true},
		{Config{Kind: KindCiscoSSH, Address: "[::ffff:10.0.0.1]"}, "cisco:10.0.0.1", true},
		{Config{Kind: KindCiscoSSH, Address: "[2001:0db8::0:1]"}, "cisco:2001:db8::1", true},
		{Config{Kind: KindCiscoSSH, Address: "CoreSW01.Example.COM."}, "cisco:coresw01.example.com", true},
		{Config{Kind: KindKea, URL: "http://KEA.internal/api"}, "kea:kea.internal:80", true},
		{Config{Kind: KindKea, URL: "http://kea.internal:80/api"}, "kea:kea.internal:80", true},
		{Config{Kind: KindKea, URL: "https://kea.internal/api"}, "kea:kea.internal:443", true},
		{Config{Kind: KindKea, URL: "https://[2001:db8::5]:8443/api"}, "kea:2001:db8::5:8443", true},
		{Config{Kind: KindCiscoSSH, Address: ""}, unresolvedCisco, false},
		{Config{Kind: KindKea, URL: "://bad"}, unresolvedKea, false},
		{Config{Kind: ""}, "", false},
	}
	for _, tc := range cases {
		got, ok := DeviceKey(tc.cfg)
		if got != tc.wantKey || ok != tc.wantOK {
			t.Fatalf("DeviceKey(%+v) = (%q, %v), want (%q, %v)", tc.cfg, got, ok, tc.wantKey, tc.wantOK)
		}
	}
}

func TestUnifiedDeviceGuardCrossMethodCrossWorkspaceAndProtocol(t *testing.T) {
	sw := newFakeSSHSwitch(t, false)
	h, sshPort := sw.start(t)
	tel := &fakeCisco{password: "pw", enable: "en", outputs: ciscoOutputs(t)}
	telAddr := startCisco(t, tel)
	_, telPortStr, _ := net.SplitHostPort(telAddr)
	telPort := 0
	for _, ch := range telPortStr {
		telPort = telPort*10 + int(ch-'0')
	}

	var dials atomic.Int32
	dial := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, netw, addr)
	}

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	advance := func(d time.Duration) { clkMu.Lock(); now = now.Add(d); clkMu.Unlock() }

	var cfgMu sync.Mutex
	configs := map[string]Config{
		"ws-ssh": {
			Kind: KindCiscoSSH, Address: h, Port: sshPort, SSHHostKey: sw.hostKeyLine,
			Credentials:    Credentials{Username: "admin", Password: "ssh-secret-pw", EnablePassword: "ssh-enable-pw"},
			RefreshSeconds: 60,
		},
		"ws-telnet": {
			Kind: KindCiscoTelnet, Address: h, Port: telPort,
			Credentials:    Credentials{Username: "admin", Password: "pw", EnablePassword: "en"},
			RefreshSeconds: 60,
		},
	}
	fps := map[string]string{"ws-ssh": "g1:r1", "ws-telnet": "g1:r1"}
	s := &Service{
		Dial:  dial,
		Now:   func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return now },
		Step:  2 * time.Second,
		Total: 10 * time.Second,
		Provider: func(_ context.Context, ws string) (Config, string, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			return configs[ws], fps[ws], nil
		},
	}

	// 1. Dashboard on ws-ssh consumes 1 dial at t=0.
	v, err := s.Dashboard(context.Background(), "ws-ssh", false)
	if err != nil || v.State != "valid" || v.Cached || dials.Load() != 1 {
		t.Fatalf("initial ssh dashboard failed: %+v err=%v dials=%d", v, err, dials.Load())
	}

	// 2. Forced Dashboard on ws-ssh inside 30 s returns cache marked RateLimited with zero new dials.
	advance(10 * time.Second)
	vf, err := s.Dashboard(context.Background(), "ws-ssh", true)
	if err != nil || !vf.Cached || !vf.RateLimited || vf.RetryAfterSeconds != 20 || dials.Load() != 1 {
		t.Fatalf("forced inside 30s expected cached+rate_limited retry=20, got %+v err=%v dials=%d", vf, err, dials.Load())
	}

	// 3. Leases, Test, and ProbeHostKey on ws-ssh inside 30 s fail with ErrRateLimited and zero dials.
	if _, err := s.Leases(context.Background(), "ws-ssh"); CodeOf(err) != ErrRateLimited {
		t.Fatalf("leases inside 30s expected ErrRateLimited, got %v", err)
	}
	if _, err := s.Test(context.Background(), "ws-ssh"); CodeOf(err) != ErrRateLimited {
		t.Fatalf("test inside 30s expected ErrRateLimited, got %v", err)
	}
	if _, err := s.ProbeHostKey(context.Background(), "ws-ssh", nil); CodeOf(err) != ErrRateLimited {
		t.Fatalf("probe inside 30s expected ErrRateLimited, got %v", err)
	}
	if dials.Load() != 1 {
		t.Fatalf("rate-limited calls dialed device: dials=%d", dials.Load())
	}

	// 4. Cross-workspace AND cross-protocol (cisco_telnet on same IP h) shares the exact same cisco:<host> cooldown!
	if _, err := s.Dashboard(context.Background(), "ws-telnet", false); CodeOf(err) != ErrRateLimited {
		t.Fatalf("cross-workspace cisco_telnet inside 30s expected ErrRateLimited, got %v", err)
	} else if de := err.(*Error); de.RetryAfterSeconds != 20 {
		t.Fatalf("expected retry_after=20 for ws-telnet, got %d", de.RetryAfterSeconds)
	}
	if dials.Load() != 1 {
		t.Fatalf("cross-workspace rate limit dialed: dials=%d", dials.Load())
	}

	// 5. Advance past 30 s: Leases executes (dial=2); repeating Leases <30 s reuses LeaseView cache marked RateLimited!
	advance(21 * time.Second)
	lv, err := s.Leases(context.Background(), "ws-ssh")
	if err != nil || lv.Cached || lv.RateLimited || dials.Load() != 2 {
		t.Fatalf("leases after 31s failed: %+v err=%v dials=%d", lv, err, dials.Load())
	}
	advance(5 * time.Second)
	lvCached, err := s.Leases(context.Background(), "ws-ssh")
	if err != nil || !lvCached.Cached || !lvCached.RateLimited || lvCached.RetryAfterSeconds != 25 || dials.Load() != 2 {
		t.Fatalf("cached leases inside 30s failed: %+v err=%v dials=%d", lvCached, err, dials.Load())
	}

	// 6. Advance past 30 s: Telnet workspace on same IP now executes (dial=3).
	advance(26 * time.Second)
	vt, err := s.Dashboard(context.Background(), "ws-telnet", false)
	if err != nil || vt.State != "valid" || vt.Kind != KindCiscoTelnet || dials.Load() != 3 {
		t.Fatalf("ws-telnet after cooldown failed: %+v err=%v dials=%d", vt, err, dials.Load())
	}

	// 7. Pre-dial failures (e.g. untrusted SSH host key) do NOT consume 30 s cooldown.
	cfgMu.Lock()
	configs["ws-ssh-notrusted"] = Config{
		Kind: KindCiscoSSH, Address: h, Port: sshPort, SSHHostKey: "",
		Credentials: Credentials{Username: "admin", Password: "ssh-secret-pw"},
	}
	fps["ws-ssh-notrusted"] = "g1:r1"
	cfgMu.Unlock()
	advance(31 * time.Second)
	if _, err := s.Test(context.Background(), "ws-ssh-notrusted"); CodeOf(err) != ErrHostKeyUntrusted {
		t.Fatalf("untrusted test expected ErrHostKeyUntrusted, got %v", err)
	}
	// Right afterwards at the exact same timestamp, Test with trusted key succeeds immediately.
	if tr, err := s.Test(context.Background(), "ws-ssh"); err != nil || !tr.Login || dials.Load() != 4 {
		t.Fatalf("pre-dial failure wrongly consumed cooldown: tr=%+v err=%v dials=%d", tr, err, dials.Load())
	}

	// 8. Negative proof over 100 s with heavy bursts across workspaces: never > 1 + 100/30 sessions.
	dialsBefore := dials.Load()
	for sec := 0; sec < 100; sec += 5 {
		advance(5 * time.Second)
		_, _ = s.Dashboard(context.Background(), "ws-ssh", true)
		_, _ = s.Test(context.Background(), "ws-ssh")
		_, _ = s.Dashboard(context.Background(), "ws-telnet", true)
	}
	dialsBurst := dials.Load() - dialsBefore
	if dialsBurst > 4 {
		t.Fatalf("rate limit ceiling breached over 100s burst: %d sessions > 4", dialsBurst)
	}
}

func TestDeviceGuardNonBlockingAndScopeFencing(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{})
	var closeStarted sync.Once

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				closeStarted.Do(func() { close(started) })
				<-gate
			}(c)
		}
	}()

	now := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	var fpMu sync.Mutex
	fp := "g1:r1"
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port := 0
	for _, ch := range portStr {
		port = port*10 + int(ch-'0')
	}
	cfg := Config{
		Kind: KindCiscoTelnet, Address: host, Port: port,
		Credentials: Credentials{Username: "admin", Password: "pw", EnablePassword: "en"},
	}
	var active atomic.Bool
	active.Store(true)
	s := &Service{
		Now:   func() time.Time { return now },
		Step:  2 * time.Second,
		Total: 5 * time.Second,
		Provider: func(_ context.Context, ws string) (Config, string, error) {
			if !active.Load() {
				return Config{}, "", &Error{Code: ErrWorkspaceInactive, Detail: "suspended"}
			}
			fpMu.Lock()
			defer fpMu.Unlock()
			return cfg, fp, nil
		},
	}

	// Start in-flight Dashboard read that blocks at TCP layer.
	resCh := make(chan error, 1)
	go func() {
		_, derr := s.Dashboard(context.Background(), "ws1", false)
		resCh <- derr
	}()
	<-started

	// Concurrent callers to the same device must NOT wait in a queue: fail immediately with ErrBusy.
	start := time.Now()
	if _, err := s.Test(context.Background(), "ws1"); CodeOf(err) != ErrBusy {
		t.Fatalf("concurrent Test expected ErrBusy, got %v", err)
	}
	if _, err := s.ProbeHostKey(context.Background(), "ws1", &HostKeyProbeRequest{Address: host, Port: port}); CodeOf(err) != ErrBusy {
		t.Fatalf("concurrent ProbeHostKey expected ErrBusy, got %v", err)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("concurrent callers waited instead of failing immediately: %v", time.Since(start))
	}

	// Invalidate + bump config revision mid-flight -> in-flight read finishes fenced with ErrScopeChanged.
	fpMu.Lock()
	fp = "g1:r2"
	fpMu.Unlock()
	s.Invalidate("ws1")
	close(gate)
	if derr := <-resCh; CodeOf(derr) != ErrScopeChanged {
		t.Fatalf("mid-flight invalidated read expected ErrScopeChanged, got %v", derr)
	}

	// Inactive Workspace fails closed immediately.
	active.Store(false)
	if _, err := s.Dashboard(context.Background(), "ws1", false); CodeOf(err) != ErrWorkspaceInactive {
		t.Fatalf("inactive workspace expected ErrWorkspaceInactive, got %v", err)
	}
}
