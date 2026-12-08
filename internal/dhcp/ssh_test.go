package dhcp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type fakeSSHSwitch struct {
	signer              ssh.Signer
	hostKeyLine         string
	hostFingerprint     string
	expectedUser        string
	expectedPass        string
	expectedEnable      string
	allowPassword       bool
	allowKbdInteractive bool
	kbdExtraUserPrompt  bool
	initialPrompt       string // e.g. "CoreSwitch# " or "CoreSwitch> "
	outputs             map[string]string
	legacyOnly          bool
	hangBeforePrompt    bool
	hangAfterCmd        string
	dropMidCmd          string
	oversizedOutput     bool
	chunkSize           int // split command output into N-byte writes if > 0
	pagingMore          string
	stop                chan struct{}
	closeOnce           sync.Once

	tcpConns     atomic.Int32
	authAttempts atomic.Int32
	activeShells atomic.Int32
	mu           sync.Mutex
	commandsSeen []string
}

func newFakeSSHSwitch(t *testing.T, legacyRSA bool) *fakeSSHSwitch {
	t.Helper()
	var signer ssh.Signer
	var err error
	if legacyRSA {
		priv, gerr := rsa.GenerateKey(rand.Reader, 2048)
		if gerr != nil {
			t.Fatal(gerr)
		}
		signer, err = ssh.NewSignerFromKey(priv)
	} else {
		_, priv, gerr := ed25519.GenerateKey(rand.Reader)
		if gerr != nil {
			t.Fatal(gerr)
		}
		signer, err = ssh.NewSignerFromKey(priv)
	}
	if err != nil {
		t.Fatal(err)
	}
	pub := signer.PublicKey()
	return &fakeSSHSwitch{
		signer:          signer,
		hostKeyLine:     strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))),
		hostFingerprint: ssh.FingerprintSHA256(pub),
		expectedUser:    "admin",
		expectedPass:    "ssh-secret-pw",
		expectedEnable:  "ssh-enable-pw",
		allowPassword:   true,
		initialPrompt:   "CoreSwitch# ",
		outputs:         ciscoOutputs(t),
		stop:            make(chan struct{}),
	}
}

func (f *fakeSSHSwitch) start(t *testing.T) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		f.closeOnce.Do(func() { close(f.stop) })
		_ = ln.Close()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.tcpConns.Add(1)
			go f.serveConn(c)
		}
	}()
	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	p := 0
	for _, ch := range pStr {
		p = p*10 + int(ch-'0')
	}
	return h, p
}

func (f *fakeSSHSwitch) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commandsSeen...)
}

func (f *fakeSSHSwitch) recordCommand(cmd string) {
	f.mu.Lock()
	f.commandsSeen = append(f.commandsSeen, cmd)
	f.mu.Unlock()
}

func (f *fakeSSHSwitch) serveConn(conn net.Conn) {
	defer conn.Close()
	var sc ssh.ServerConfig
	if f.legacyOnly {
		sc.Config = ssh.Config{
			KeyExchanges: []string{ssh.InsecureKeyExchangeDH14SHA1},
			Ciphers:      []string{ssh.InsecureCipherAES128CBC},
			MACs:         []string{ssh.HMACSHA1},
		}
	}
	sc.AddHostKey(f.signer)
	if f.allowPassword {
		sc.PasswordCallback = func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			f.authAttempts.Add(1)
			if c.User() == f.expectedUser && string(pass) == f.expectedPass {
				return nil, nil
			}
			return nil, errors.New("rejected")
		}
	}
	if f.allowKbdInteractive {
		sc.KeyboardInteractiveCallback = func(c ssh.ConnMetadata, client ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			f.authAttempts.Add(1)
			var qs []string
			var echos []bool
			if f.kbdExtraUserPrompt {
				qs = []string{"Username:", "Password:"}
				echos = []bool{true, false}
			} else {
				qs = []string{"Password:"}
				echos = []bool{false}
			}
			ans, err := client("Cisco IOS", "", qs, echos)
			if err != nil {
				return nil, err
			}
			if f.kbdExtraUserPrompt {
				if len(ans) == 2 && ans[0] == f.expectedUser && ans[1] == f.expectedPass {
					return nil, nil
				}
				return nil, errors.New("rejected")
			}
			if c.User() == f.expectedUser && len(ans) == 1 && ans[0] == f.expectedPass {
				return nil, nil
			}
			return nil, errors.New("rejected")
		}
	}
	sConn, chans, reqs, err := ssh.NewServerConn(conn, &sc)
	if err != nil {
		return
	}
	defer sConn.Close()
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "only session supported")
			continue
		}
		ch, requests, err := newCh.Accept()
		if err != nil {
			return
		}
		go f.serveShell(sConn, ch, requests)
	}
}

func (f *fakeSSHSwitch) writeOut(ch io.Writer, data string) {
	if f.chunkSize <= 0 || len(data) <= f.chunkSize {
		_, _ = io.WriteString(ch, data)
		return
	}
	for i := 0; i < len(data); i += f.chunkSize {
		end := i + f.chunkSize
		if end > len(data) {
			end = len(data)
		}
		_, _ = io.WriteString(ch, data[i:end])
		time.Sleep(2 * time.Millisecond)
	}
}

func (f *fakeSSHSwitch) serveShell(sConn *ssh.ServerConn, ch ssh.Channel, requests <-chan *ssh.Request) {
	f.activeShells.Add(1)
	defer f.activeShells.Add(-1)
	defer ch.Close()

	shellStarted := make(chan struct{}, 1)
	reqsClosed := make(chan struct{})
	go func() {
		defer close(reqsClosed)
		for req := range requests {
			ok := req.Type == "pty-req" || req.Type == "shell"
			if req.WantReply {
				_ = req.Reply(ok, nil)
			}
			if req.Type == "shell" {
				select {
				case shellStarted <- struct{}{}:
				default:
				}
			}
		}
	}()

	select {
	case <-shellStarted:
	case <-f.stop:
		return
	case <-reqsClosed:
		return
	case <-time.After(3 * time.Second):
		return
	}

	if f.hangBeforePrompt {
		select {
		case <-f.stop:
		case <-reqsClosed:
		case <-time.After(10 * time.Second):
		}
		return
	}

	prompt := f.initialPrompt
	if prompt == "" {
		prompt = "CoreSwitch# "
	}
	privileged := strings.HasSuffix(strings.TrimSpace(prompt), "#")
	f.writeOut(ch, "\r\n"+prompt)

	var buf bytes.Buffer
	tmp := make([]byte, 1024)
	readLine := func() (string, bool) {
		for {
			if idx := bytes.IndexByte(buf.Bytes(), '\n'); idx >= 0 {
				line := string(buf.Next(idx + 1))
				line = strings.TrimRight(line, "\r\n")
				return line, true
			}
			n, err := ch.Read(tmp)
			if n > 0 {
				buf.Write(tmp[:n])
			}
			if err != nil {
				return "", false
			}
		}
	}

	for {
		line, ok := readLine()
		if !ok {
			return
		}
		cmd := strings.TrimSpace(line)
		if cmd == "" {
			f.writeOut(ch, prompt)
			continue
		}
		f.recordCommand(cmd)
		if strings.EqualFold(cmd, "exit") {
			if len(prompt) > 0 {
				var status [4]byte
				binary.BigEndian.PutUint32(status[:], 0)
				_, _ = ch.SendRequest("exit-status", false, status[:])
			}
			return
		}
		if cmd == "enable" && !privileged {
			f.writeOut(ch, "Password: ")
			ep, ok := readLine()
			if !ok {
				return
			}
			if ep == f.expectedEnable {
				privileged = true
				prompt = strings.Replace(prompt, ">", "#", 1)
				f.writeOut(ch, "\r\n"+prompt)
			} else {
				f.writeOut(ch, "\r\n% Bad passwords\r\n"+prompt)
			}
			continue
		}
		if f.dropMidCmd != "" && cmd == f.dropMidCmd {
			f.writeOut(ch, cmd+"\r\npartial output")
			_ = sConn.Close()
			return
		}
		if f.hangAfterCmd != "" && cmd == f.hangAfterCmd {
			f.writeOut(ch, cmd+"\r\n")
			eof := make(chan struct{})
			go func() {
				defer close(eof)
				for {
					l, ok := readLine()
					if !ok || strings.EqualFold(strings.TrimSpace(l), "exit") {
						return
					}
				}
			}()
			select {
			case <-f.stop:
			case <-reqsClosed:
			case <-eof:
			case <-time.After(10 * time.Second):
			}
			return
		}
		if f.oversizedOutput && cmd == "show ip dhcp pool" {
			f.writeOut(ch, cmd+"\r\n")
			chunk := strings.Repeat("A", 64<<10)
			for i := 0; i < (MaxCommandOutput/(64<<10))+4; i++ {
				if _, err := io.WriteString(ch, chunk); err != nil {
					return
				}
			}
			return
		}
		if f.pagingMore != "" && cmd == "show ip dhcp binding" {
			f.writeOut(ch, cmd+"\r\nIP address  Client-ID\r\n198.18.0.1  0011.2233.4455  Automatic\r\n"+f.pagingMore)
			for {
				b := make([]byte, 1)
				if _, err := ch.Read(b); err != nil {
					return
				}
				if b[0] == ' ' {
					break
				}
			}
			f.writeOut(ch, "\r\n198.18.0.2  0011.2233.4466  Automatic\r\n"+prompt)
			continue
		}
		out, exists := f.outputs[cmd]
		if !exists {
			if strings.HasPrefix(cmd, "show ") || strings.HasPrefix(cmd, "terminal ") {
				out = ""
			} else {
				out = "% Invalid input detected\r\n"
			}
		}
		f.writeOut(ch, cmd+"\r\n"+out+"\r\n"+prompt)
	}
}

func sshCfg(host string, port int, hostKey string) Config {
	return Config{
		Kind:       KindCiscoSSH,
		Address:    host,
		Port:       port,
		SSHHostKey: hostKey,
		Credentials: Credentials{
			Username:       "admin",
			Password:       "ssh-secret-pw",
			EnablePassword: "ssh-enable-pw",
		},
	}
}

func TestCiscoSSHAuthenticationAndExecution(t *testing.T) {
	// 1. Password auth with direct privileged prompt (#): never sends enable.
	f := newFakeSSHSwitch(t, false)
	host, port := f.start(t)
	cfg := sshCfg(host, port, f.hostKeyLine)
	r, err := NewReader(cfg, nil, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Test(context.Background())
	if err != nil || !res.Login || !res.Privileged || res.PrivilegeLevel == nil || *res.PrivilegeLevel != 15 || res.HostKeyFingerprint != f.hostFingerprint {
		t.Fatalf("password direct # failed: %+v err=%v", res, err)
	}
	for _, cmd := range f.commands() {
		if cmd == "enable" {
			t.Fatalf("direct # prompt unexpectedly sent enable command: %v", f.commands())
		}
	}

	// 2. Keyboard-interactive auth + > user prompt escalation + SHA256 fingerprint pinning.
	f2 := newFakeSSHSwitch(t, false)
	f2.allowPassword = false
	f2.allowKbdInteractive = true
	f2.kbdExtraUserPrompt = true
	f2.initialPrompt = "CoreSwitch> "
	h2, p2 := f2.start(t)
	cfg2 := sshCfg(h2, p2, f2.hostFingerprint)
	r2, err := NewReader(cfg2, nil, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := r2.Test(context.Background())
	if err != nil || !res2.Login || !res2.Privileged || *res2.PrivilegeLevel != 15 || res2.HostKeyFingerprint != f2.hostFingerprint {
		t.Fatalf("kbd-interactive > failed: %+v err=%v", res2, err)
	}
	cmds2 := strings.Join(f2.commands(), ",")
	if !strings.Contains(cmds2, "enable") || !strings.Contains(cmds2, "show privilege") {
		t.Fatalf("expected enable & show privilege for > prompt, got %s", cmds2)
	}

	// 3. Wrong SSH password -> ErrLoginRejected.
	badPass := cfg
	badPass.Credentials.Password = "wrong-pass"
	rBadPass, _ := NewReader(badPass, nil, 2*time.Second)
	if _, err := rBadPass.Test(context.Background()); CodeOf(err) != ErrLoginRejected {
		t.Fatalf("wrong password expected ErrLoginRejected, got %v", err)
	}

	// 4. Wrong enable password on > prompt -> ErrEnableFailed.
	badEnable := cfg2
	badEnable.Credentials.EnablePassword = "wrong-enable"
	rBadEnable, _ := NewReader(badEnable, nil, 2*time.Second)
	if _, err := rBadEnable.Test(context.Background()); CodeOf(err) != ErrEnableFailed {
		t.Fatalf("wrong enable expected ErrEnableFailed, got %v", err)
	}
}

func TestCiscoSSHHostKeyPolicyAndProbe(t *testing.T) {
	f := newFakeSSHSwitch(t, false)
	host, port := f.start(t)

	// 1. Untrusted (empty host key): zero auth attempts, zero TCP dials.
	untrustedCfg := sshCfg(host, port, "")
	rUntrusted, _ := NewReader(untrustedCfg, nil, 2*time.Second)
	if _, err := rUntrusted.Test(context.Background()); CodeOf(err) != ErrHostKeyUntrusted {
		t.Fatalf("empty host key expected ErrHostKeyUntrusted, got %v", err)
	}
	if f.tcpConns.Load() != 0 || f.authAttempts.Load() != 0 {
		t.Fatalf("empty host key should not dial or auth, tcp=%d auth=%d", f.tcpConns.Load(), f.authAttempts.Load())
	}

	// 2. Mismatched host key: dials for KEX only, fails with ErrHostKeyMismatch & fingerprints, 0 auth attempts!
	other := newFakeSSHSwitch(t, false)
	mismatchCfg := sshCfg(host, port, other.hostKeyLine)
	rMis, _ := NewReader(mismatchCfg, nil, 2*time.Second)
	_, err := rMis.Test(context.Background())
	if CodeOf(err) != ErrHostKeyMismatch {
		t.Fatalf("mismatch expected ErrHostKeyMismatch, got %v", err)
	}
	var de *Error
	if !errors.As(err, &de) || de.Params["expected_fingerprint"] != other.hostFingerprint || de.Params["observed_fingerprint"] != f.hostFingerprint {
		t.Fatalf("mismatch params missing or wrong: %+v (want exp=%s obs=%s)", de, other.hostFingerprint, f.hostFingerprint)
	}
	if f.authAttempts.Load() != 0 {
		t.Fatalf("host key mismatch must abort before userauth, authAttempts=%d", f.authAttempts.Load())
	}

	// 3. ProbeHostKey: KEX-only, 0 auth attempts, 0 CLI commands; untrusted/matched/mismatch statuses.
	beforeConns := f.tcpConns.Load()
	probeUntrusted, err := ProbeHostKey(context.Background(), nil, Config{Kind: KindCiscoSSH, Address: host, Port: port}, 2*time.Second)
	if err != nil {
		t.Fatalf("probe untrusted err: %v", err)
	}
	if probeUntrusted.Status != "untrusted" || probeUntrusted.KeyType != "ssh-ed25519" ||
		probeUntrusted.FingerprintSHA256 != f.hostFingerprint || probeUntrusted.PublicKey != f.hostKeyLine {
		t.Fatalf("probe untrusted result: %+v", probeUntrusted)
	}
	if f.tcpConns.Load() <= beforeConns || f.authAttempts.Load() != 0 || len(f.commands()) != 0 {
		t.Fatalf("probe must do KEX only: tcp=%d auth=%d cmds=%v", f.tcpConns.Load(), f.authAttempts.Load(), f.commands())
	}

	probeMatched, err := ProbeHostKey(context.Background(), nil, sshCfg(host, port, f.hostKeyLine), 2*time.Second)
	if err != nil || probeMatched.Status != "matched" || probeMatched.TrustedFingerprint != f.hostFingerprint {
		t.Fatalf("probe matched failed: %+v err=%v", probeMatched, err)
	}
	probeMis, err := ProbeHostKey(context.Background(), nil, sshCfg(host, port, other.hostFingerprint), 2*time.Second)
	if err != nil || probeMis.Status != "mismatch" || probeMis.TrustedFingerprint != other.hostFingerprint || probeMis.FingerprintSHA256 != f.hostFingerprint {
		t.Fatalf("probe mismatch failed: %+v err=%v", probeMis, err)
	}

	// 4. Malformed public keys rejected by ValidateSSHHostKey & CanonicalHostKeyFingerprint.
	for _, bad := range []string{"", "ssh-ed25519 not-base64", "SHA256:bad", f.hostKeyLine + "\nextra-line", f.hostKeyLine + "\x00"} {
		if ValidateSSHHostKey(bad) {
			t.Fatalf("ValidateSSHHostKey should reject %q", bad)
		}
		if got := CanonicalHostKeyFingerprint(bad); got != "" {
			t.Fatalf("CanonicalHostKeyFingerprint should return empty for %q, got %q", bad, got)
		}
	}
	if !ValidateSSHHostKey(f.hostKeyLine) || !ValidateSSHHostKey(f.hostFingerprint) {
		t.Fatal("valid OpenSSH key and SHA256 fingerprint should validate")
	}
}

func TestCiscoSSHPagingTimeoutBoundsCancelLegacyAndParity(t *testing.T) {
	// 1. Paging (--More-- & <--- More --->) + small chunk splits.
	for _, marker := range []string{" --More-- ", " <--- More ---> "} {
		f := newFakeSSHSwitch(t, false)
		f.pagingMore = marker
		f.chunkSize = 7
		h, p := f.start(t)
		r, _ := NewReader(sshCfg(h, p, f.hostKeyLine), nil, 2*time.Second)
		l, err := r.Leases(context.Background())
		if err != nil || len(l.Bindings) != 2 {
			t.Fatalf("paging %q failed: %+v err=%v", marker, l, err)
		}
	}

	// 2. Timeout bounded within step.
	fHang := newFakeSSHSwitch(t, false)
	fHang.hangAfterCmd = "show privilege"
	hH, pH := fHang.start(t)
	rHang, _ := NewReader(sshCfg(hH, pH, fHang.hostKeyLine), nil, 250*time.Millisecond)
	start := time.Now()
	if _, err := rHang.Test(context.Background()); CodeOf(err) != ErrTimeout {
		t.Fatalf("hang expected ErrTimeout, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("timeout exceeded budget: %v", time.Since(start))
	}

	// 3. Mid-command drop fails cleanly.
	fDrop := newFakeSSHSwitch(t, false)
	fDrop.dropMidCmd = "show ip dhcp pool"
	hD, pD := fDrop.start(t)
	rDrop, _ := NewReader(sshCfg(hD, pD, fDrop.hostKeyLine), nil, time.Second)
	if _, err := rDrop.Dashboard(context.Background()); err == nil {
		t.Fatal("mid-command drop must return error")
	}

	// 4. Oversized output -> ErrTooLarge.
	fBig := newFakeSSHSwitch(t, false)
	fBig.oversizedOutput = true
	hB, pB := fBig.start(t)
	rBig, _ := NewReader(sshCfg(hB, pB, fBig.hostKeyLine), nil, 15*time.Second)
	if _, err := rBig.Dashboard(context.Background()); CodeOf(err) != ErrTooLarge {
		t.Fatalf("oversized expected ErrTooLarge, got %v", err)
	}

	// 5. Context cancel cleans up server shell session cleanly.
	fCancel := newFakeSSHSwitch(t, false)
	fCancel.hangAfterCmd = "show privilege"
	hC, pC := fCancel.start(t)
	cctx, cancel := context.WithCancel(context.Background())
	rCancel, _ := NewReader(sshCfg(hC, pC, fCancel.hostKeyLine), nil, 5*time.Second)
	go func() {
		time.Sleep(120 * time.Millisecond)
		cancel()
	}()
	if _, err := rCancel.Test(cctx); CodeOf(err) != ErrTimeout {
		t.Fatalf("canceled expected ErrTimeout, got %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for fCancel.activeShells.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if fCancel.activeShells.Load() != 0 {
		t.Fatalf("server shell leaked after cancel: %d", fCancel.activeShells.Load())
	}

	// 6. Legacy algorithm opt-in: rejected by default with ErrSSHAlgorithm, succeeds when explicitly enabled.
	fLegacy := newFakeSSHSwitch(t, true)
	fLegacy.legacyOnly = true
	hL, pL := fLegacy.start(t)
	strictCfg := sshCfg(hL, pL, fLegacy.hostKeyLine)
	rStrict, _ := NewReader(strictCfg, nil, 2*time.Second)
	if _, err := rStrict.Test(context.Background()); CodeOf(err) != ErrSSHAlgorithm {
		t.Fatalf("legacy switch without opt-in expected ErrSSHAlgorithm, got %v", err)
	}
	legacyOptInCfg := strictCfg
	legacyOptInCfg.SSHLegacyAlgorithms = true
	rLegacy, _ := NewReader(legacyOptInCfg, nil, 2*time.Second)
	if tr, err := rLegacy.Test(context.Background()); err != nil || !tr.Login {
		t.Fatalf("legacy switch with opt-in failed: %+v err=%v", tr, err)
	}

	// 7. Identical parsed Dashboard & Leases output between SSH and Telnet.
	outs := ciscoOutputs(t)
	sshSw := newFakeSSHSwitch(t, false)
	sshSw.outputs = outs
	sh, sp := sshSw.start(t)
	rSSH, _ := NewReader(sshCfg(sh, sp, sshSw.hostKeyLine), nil, 2*time.Second)
	dSSH, err := rSSH.Dashboard(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	lSSH, err := rSSH.Leases(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	telSw := &fakeCisco{password: "pw", enable: "en", outputs: outs}
	rTel, _ := NewReader(ciscoCfg(startCisco(t, telSw)), nil, 2*time.Second)
	dTel, err := rTel.Dashboard(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	lTel, err := rTel.Leases(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dSSH.Pools, dTel.Pools) || !reflect.DeepEqual(dSSH.Conflicts, dTel.Conflicts) ||
		!reflect.DeepEqual(dSSH.Statistics, dTel.Statistics) || !reflect.DeepEqual(dSSH.Summary, dTel.Summary) {
		t.Fatalf("SSH vs Telnet Dashboard parsed mismatch:\nSSH=%+v\nTel=%+v", dSSH, dTel)
	}
	if !reflect.DeepEqual(lSSH, lTel) {
		t.Fatalf("SSH vs Telnet Leases mismatch:\nSSH=%+v\nTel=%+v", lSSH, lTel)
	}

	// 8. Zero SSH -> Telnet fallback even when a Telnet server listens on the same host or dialed port.
	var dialedPorts []string
	var dpMu sync.Mutex
	countingDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dpMu.Lock()
		dialedPorts = append(dialedPorts, addr)
		dpMu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closedLn.Addr().String()
	_ = closedLn.Close()
	cHost, cPortStr, _ := net.SplitHostPort(closedAddr)
	cPort := 0
	for _, ch := range cPortStr {
		cPort = cPort*10 + int(ch-'0')
	}
	fallbackCfg := sshCfg(cHost, cPort, sshSw.hostKeyLine)
	rNoFallback, _ := NewReader(fallbackCfg, countingDial, time.Second)
	if _, err := rNoFallback.Test(context.Background()); CodeOf(err) != ErrConnect {
		t.Fatalf("closed SSH port expected ErrConnect, got %v", err)
	}
	for _, addr := range dialedPorts {
		if strings.HasSuffix(addr, ":23") {
			t.Fatalf("SSH unexpectedly dialed Telnet port 23: %v", dialedPorts)
		}
	}

	// 9. Secret redaction in errors when auth/enable/commands fail.
	secretPass := "SUPER-SECRET-PASSWORD-99"
	secretEn := "SUPER-SECRET-ENABLE-88"
	secCfg := sshCfg(sh, sp, sshSw.hostKeyLine)
	secCfg.Credentials.Password = secretPass
	secCfg.Credentials.EnablePassword = secretEn
	rSec, _ := NewReader(secCfg, nil, 2*time.Second)
	if _, err := rSec.Test(context.Background()); err == nil || strings.Contains(err.Error(), secretPass) || strings.Contains(err.Error(), secretEn) {
		t.Fatalf("secret leaked or expected error missing: %v", err)
	}
}

func TestNoInsecureIgnoreHostKeyInNonTestDHCPCode(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "InsecureIgnoreHostKey") {
			t.Fatalf("%s must never use ssh.InsecureIgnoreHostKey", name)
		}
	}
}

func TestValidateConfigCiscoSSH(t *testing.T) {
	f := newFakeSSHSwitch(t, false)
	if codes := ValidateConfig(Config{Kind: KindCiscoSSH, Address: "10.0.0.1", Port: 22, Credentials: Credentials{Username: "admin"}, SSHHostKey: f.hostKeyLine}); len(codes) != 0 {
		t.Fatalf("valid IPv4 cisco_ssh failed: %v", codes)
	}
	if codes := ValidateConfig(Config{Kind: KindCiscoSSH, Address: "core-sw01.internal", Credentials: Credentials{Username: "admin"}}); len(codes) != 0 {
		t.Fatalf("valid hostname cisco_ssh without host key yet failed pre-trust save: %v", codes)
	}
	if codes := ValidateConfig(Config{Kind: KindCiscoSSH, Address: "bad host", Credentials: Credentials{Username: ""}, SSHHostKey: "not-a-key", Port: 70000}); len(codes) != 4 {
		t.Fatalf("expected 4 validation codes, got %v", codes)
	} else {
		joined := fmt.Sprint(codes)
		for _, want := range []string{"dhcp_address_invalid", "dhcp_port_invalid", ErrNoUsername, "dhcp_host_key_invalid"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("missing %s in %s", want, joined)
			}
		}
	}
}
