package dhcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// DefaultCiscoSSHPort is the standard TCP port for Cisco SSH.
	DefaultCiscoSSHPort = 22
	// DefaultCiscoTelnetPort is the standard TCP port for Cisco Telnet.
	DefaultCiscoTelnetPort = 23

	maxHostKeyBytes   = 2048
	maxKbdInteractive = 4
)

// HostKeyProbeResult is returned by ProbeHostKey after a KEX-only SSH
// handshake (credentials and commands are never sent).
type HostKeyProbeResult struct {
	Address            string `json:"address"`
	Port               int    `json:"port"`
	KeyType            string `json:"key_type"`
	FingerprintSHA256  string `json:"fingerprint_sha256"`
	PublicKey          string `json:"public_key"`
	Status             string `json:"status"` // untrusted, matched, mismatch
	TrustedFingerprint string `json:"trusted_fingerprint,omitempty"`
}

func isPrintableSingleLine(v string, maxLen int) bool {
	if v == "" || len(v) > maxLen {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func parseSHA256Fingerprint(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "SHA256:") {
		return "", false
	}
	body := strings.TrimPrefix(raw, "SHA256:")
	if body == "" || strings.ContainsAny(body, " \t\r\n") {
		return "", false
	}
	dec, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(body, "="))
	if err != nil || len(dec) != sha256.Size {
		return "", false
	}
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(dec), true
}

// ValidateSSHHostKey reports whether raw is a syntactically valid SHA256:...
// fingerprint or single-line OpenSSH public key. Empty strings return false.
func ValidateSSHHostKey(raw string) bool {
	s := strings.TrimSpace(raw)
	if !isPrintableSingleLine(s, maxHostKeyBytes) {
		return false
	}
	if _, ok := parseSHA256Fingerprint(s); ok {
		return true
	}
	_, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(s))
	return err == nil && len(bytes.TrimSpace(rest)) == 0
}

// CanonicalHostKeyFingerprint returns the SHA256:... fingerprint of a valid
// trusted host key string (fingerprint or OpenSSH public key), or "" if invalid.
func CanonicalHostKeyFingerprint(raw string) string {
	s := strings.TrimSpace(raw)
	if !isPrintableSingleLine(s, maxHostKeyBytes) {
		return ""
	}
	if fp, ok := parseSHA256Fingerprint(s); ok {
		return fp
	}
	pk, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(s))
	if err != nil || len(bytes.TrimSpace(rest)) != 0 {
		return ""
	}
	return ssh.FingerprintSHA256(pk)
}

func hostKeyMatches(trusted string, presented ssh.PublicKey) (matched bool, expectedFP string, observedFP string, valid bool) {
	s := strings.TrimSpace(trusted)
	if s == "" || !isPrintableSingleLine(s, maxHostKeyBytes) {
		return false, "", ssh.FingerprintSHA256(presented), false
	}
	obsFP := ssh.FingerprintSHA256(presented)
	if fp, ok := parseSHA256Fingerprint(s); ok {
		eq := subtle.ConstantTimeCompare([]byte(fp), []byte(obsFP)) == 1
		return eq, fp, obsFP, true
	}
	pk, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(s))
	if err != nil || len(bytes.TrimSpace(rest)) != 0 {
		return false, "", obsFP, false
	}
	expFP := ssh.FingerprintSHA256(pk)
	eq := subtle.ConstantTimeCompare(pk.Marshal(), presented.Marshal()) == 1
	return eq, expFP, obsFP, true
}

// verifyHostKey enforces strict server identity verification against trusted
// (an explicit OpenSSH public key or SHA256:... fingerprint). It never ignores
// unknown or changed keys.
func verifyHostKey(trusted string) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		matched, expFP, obsFP, valid := hostKeyMatches(trusted, key)
		if !valid {
			return fail(ErrHostKeyUntrusted, "")
		}
		if !matched {
			return &Error{
				Code:   ErrHostKeyMismatch,
				Detail: "ssh host key mismatch",
				Params: map[string]any{
					"expected_fingerprint": expFP,
					"observed_fingerprint": obsFP,
				},
			}
		}
		return nil
	}
}

func appendUnique(dst []string, extra ...string) []string {
	seen := make(map[string]bool, len(dst)+len(extra))
	out := make([]string, 0, len(dst)+len(extra))
	for _, s := range dst {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range extra {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func buildSSHClientConfig(cfg Config, step time.Duration, hostKeyCb ssh.HostKeyCallback, auth []ssh.AuthMethod) *ssh.ClientConfig {
	var c ssh.Config
	c.SetDefaults()
	var hostAlgos []string
	if cfg.SSHLegacyAlgorithms {
		// Safe defaults stay first; only specific Cisco IOS compatibility
		// algorithms are appended when explicitly opted in per device.
		c.KeyExchanges = appendUnique(c.KeyExchanges,
			ssh.InsecureKeyExchangeDH14SHA1,
			ssh.InsecureKeyExchangeDHGEXSHA1,
			ssh.InsecureKeyExchangeDH1SHA1,
		)
		c.Ciphers = appendUnique(c.Ciphers,
			ssh.InsecureCipherAES128CBC,
			ssh.InsecureCipherTripleDESCBC,
		)
		c.MACs = appendUnique(c.MACs,
			ssh.HMACSHA1,
			ssh.InsecureHMACSHA196,
		)
		hostAlgos = []string{
			ssh.KeyAlgoED25519,
			ssh.KeyAlgoECDSA256,
			ssh.KeyAlgoECDSA384,
			ssh.KeyAlgoECDSA521,
			ssh.KeyAlgoRSASHA512,
			ssh.KeyAlgoRSASHA256,
			ssh.KeyAlgoRSA,
		}
	}
	return &ssh.ClientConfig{
		Config:            c,
		User:              cfg.Credentials.Username,
		Auth:              auth,
		HostKeyCallback:   hostKeyCb,
		HostKeyAlgorithms: hostAlgos,
		Timeout:           step,
	}
}

func classifySSHError(ctx context.Context, err error) error {
	var de *Error
	if errors.As(err, &de) {
		return de
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
		return fail(ErrTimeout, "")
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fail(ErrTimeout, "")
	}
	msg := err.Error()
	low := strings.ToLower(msg)
	if strings.Contains(low, "no common algorithm") || strings.Contains(low, "unsupported algorithm") {
		detail := msg
		if i := strings.Index(low, "no common algorithm"); i >= 0 {
			detail = msg[i:]
		}
		if len(detail) > 240 {
			detail = detail[:240]
		}
		return fail(ErrSSHAlgorithm, detail)
	}
	if strings.Contains(low, "unable to authenticate") || strings.Contains(low, "no supported methods remain") {
		return fail(ErrLoginRejected, "ssh")
	}
	return fail(ErrConnect, "ssh")
}

// ProbeHostKey performs a KEX-only SSH connection to capture the server's
// host key and SHA256 fingerprint without transmitting credentials or running
// any CLI commands.
func ProbeHostKey(ctx context.Context, dial Dialer, cfg Config, step time.Duration) (HostKeyProbeResult, error) {
	if step <= 0 {
		step = DefaultStepTimeout
	}
	if cfg.Address == "" {
		return HostKeyProbeResult{}, fail(ErrNotConfigured, "")
	}
	port := cfg.Port
	if port == 0 {
		port = DefaultCiscoSSHPort
	}
	if dial == nil {
		d := net.Dialer{Timeout: step}
		dial = d.DialContext
	}
	cctx, cancel := context.WithTimeout(ctx, step)
	defer cancel()
	addr := net.JoinHostPort(cfg.Address, strconv.Itoa(port))
	conn, err := dial(cctx, "tcp", addr)
	if err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			return HostKeyProbeResult{}, fail(ErrTimeout, "connect")
		}
		return HostKeyProbeResult{}, fail(ErrConnect, err.Error())
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()
	_ = conn.SetDeadline(time.Now().Add(step))

	var captured ssh.PublicKey
	errCaptured := errors.New("host key captured")
	clientCfg := buildSSHClientConfig(cfg, step, func(_ string, _ net.Addr, key ssh.PublicKey) error {
		captured = key
		return errCaptured
	}, nil)
	clientCfg.User = "probe"

	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, clientCfg)
	if sc != nil {
		if chans != nil {
			go func() {
				for ch := range chans {
					_ = ch.Reject(ssh.Prohibited, "unsupported")
				}
			}()
		}
		if reqs != nil {
			go ssh.DiscardRequests(reqs)
		}
		_ = sc.Close()
	}
	if !errors.Is(err, errCaptured) || captured == nil {
		return HostKeyProbeResult{}, classifySSHError(ctx, err)
	}

	obsFP := ssh.FingerprintSHA256(captured)
	res := HostKeyProbeResult{
		Address:           cfg.Address,
		Port:              port,
		KeyType:           captured.Type(),
		FingerprintSHA256: obsFP,
		PublicKey:         strings.TrimSpace(string(ssh.MarshalAuthorizedKey(captured))),
		Status:            "untrusted",
	}
	if strings.TrimSpace(cfg.SSHHostKey) != "" {
		matched, expFP, _, valid := hostKeyMatches(cfg.SSHHostKey, captured)
		if valid {
			res.TrustedFingerprint = expFP
			if matched {
				res.Status = "matched"
			} else {
				res.Status = "mismatch"
			}
		}
	}
	return res, nil
}

type readChunk struct {
	data []byte
	err  error
}

type sshTransport struct {
	ctx    context.Context
	conn   net.Conn
	client *ssh.Client
	sess   *ssh.Session
	stdin  io.WriteCloser
	chunks chan readChunk
	cur    []byte
	pos    int
	eofErr error
	closed chan struct{}
	once   sync.Once
}

func (t *sshTransport) Close() {
	t.once.Do(func() {
		close(t.closed)
		if t.stdin != nil {
			_ = t.conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
			_, _ = t.stdin.Write([]byte("exit\n"))
			_ = t.stdin.Close()
		}
		if t.sess != nil {
			_ = t.sess.Close()
		}
		if t.client != nil {
			_ = t.client.Close()
		}
		if t.conn != nil {
			_ = t.conn.Close()
		}
	})
}

func (t *sshTransport) Write(b []byte, deadline time.Time) error {
	if t.ctx.Err() != nil {
		return fail(ErrTimeout, "")
	}
	_ = t.conn.SetWriteDeadline(deadline)
	_, err := t.stdin.Write(b)
	_ = t.conn.SetWriteDeadline(time.Time{})
	if err != nil {
		if t.ctx.Err() != nil {
			return fail(ErrTimeout, "")
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return fail(ErrTimeout, "")
		}
		return fail(ErrConnect, err.Error())
	}
	return nil
}

func (t *sshTransport) ReadChunk(dst []byte, deadline time.Time) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	for {
		if t.pos < len(t.cur) {
			n := copy(dst, t.cur[t.pos:])
			t.pos += n
			return n, nil
		}
		if t.eofErr != nil {
			return 0, t.eofErr
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			return 0, context.DeadlineExceeded
		}
		timer := time.NewTimer(wait)
		select {
		case pkt, ok := <-t.chunks:
			timer.Stop()
			if !ok {
				t.eofErr = io.EOF
				return 0, io.EOF
			}
			if len(pkt.data) > 0 {
				t.cur = pkt.data
				t.pos = 0
				t.eofErr = pkt.err
				continue
			}
			if pkt.err != nil {
				t.eofErr = pkt.err
				return 0, pkt.err
			}
		case <-t.closed:
			timer.Stop()
			return 0, net.ErrClosed
		case <-t.ctx.Done():
			timer.Stop()
			return 0, t.ctx.Err()
		case <-timer.C:
			return 0, context.DeadlineExceeded
		}
	}
}

func (t *sshTransport) pumpStdout(r io.Reader) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		var copyData []byte
		if n > 0 {
			copyData = append([]byte(nil), buf[:n]...)
		}
		if len(copyData) > 0 || err != nil {
			select {
			case t.chunks <- readChunk{data: copyData, err: err}:
			case <-t.closed:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// openSSHSession dials TCP, verifies the server's SSH Host Key before sending
// any credential, authenticates via password / keyboard-interactive, opens a
// PTY shell, escalates privilege when needed, and returns a unified cliSession.
func openSSHSession(ctx context.Context, dial Dialer, cfg Config, step time.Duration) (*cliSession, error) {
	if !ValidCredential(cfg.Credentials.Username) || cfg.Credentials.Username == "" {
		return nil, fail(ErrNoUsername, "")
	}
	if strings.TrimSpace(cfg.SSHHostKey) == "" {
		return nil, fail(ErrHostKeyUntrusted, "")
	}
	if !ValidateSSHHostKey(cfg.SSHHostKey) {
		return nil, fail(ErrHostKeyUntrusted, "invalid host key")
	}
	if cfg.Credentials.Password == "" {
		return nil, fail(ErrNoPassword, "")
	}
	port := cfg.Port
	if port == 0 {
		port = DefaultCiscoSSHPort
	}
	if dial == nil {
		d := net.Dialer{Timeout: step}
		dial = d.DialContext
	}
	cctx, cancel := context.WithTimeout(ctx, step)
	defer cancel()
	addr := net.JoinHostPort(cfg.Address, strconv.Itoa(port))
	conn, err := dial(cctx, "tcp", addr)
	if err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, fail(ErrTimeout, "connect")
		}
		return nil, fail(ErrConnect, err.Error())
	}

	handshakeDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-handshakeDone:
		}
	}()
	_ = conn.SetDeadline(time.Now().Add(step))

	var kiAttempt atomic.Int32
	kbdInteractive := ssh.KeyboardInteractive(func(_, _ string, questions []string, echos []bool) ([]string, error) {
		if int(kiAttempt.Add(1)) > maxKbdInteractive {
			return nil, errors.New("keyboard-interactive challenge limit exceeded")
		}
		answers := make([]string, len(questions))
		for i, q := range questions {
			lowQ := strings.ToLower(q)
			if i < len(echos) && echos[i] && (strings.Contains(lowQ, "user") || strings.Contains(lowQ, "login")) {
				answers[i] = cfg.Credentials.Username
			} else {
				answers[i] = cfg.Credentials.Password
			}
		}
		return answers, nil
	})
	authMethods := []ssh.AuthMethod{
		ssh.Password(cfg.Credentials.Password),
		kbdInteractive,
	}
	clientCfg := buildSSHClientConfig(cfg, step, verifyHostKey(cfg.SSHHostKey), authMethods)
	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, clientCfg)
	close(handshakeDone)
	if err != nil {
		_ = conn.Close()
		return nil, classifySSHError(ctx, err)
	}
	_ = conn.SetDeadline(time.Time{})
	client := ssh.NewClient(sc, chans, reqs)

	tr := &sshTransport{
		ctx:    ctx,
		conn:   conn,
		client: client,
		chunks: make(chan readChunk, 8),
		closed: make(chan struct{}),
	}
	go func() {
		select {
		case <-ctx.Done():
			tr.Close()
		case <-tr.closed:
		}
	}()

	sess, err := client.NewSession()
	if err != nil {
		tr.Close()
		return nil, classifySSHError(ctx, err)
	}
	tr.sess = sess
	modes := ssh.TerminalModes{
		ssh.ECHO:          0,
		ssh.TTY_OP_ISPEED: 38400,
		ssh.TTY_OP_OSPEED: 38400,
	}
	if err := sess.RequestPty("vt100", 80, 240, modes); err != nil {
		tr.Close()
		return nil, classifySSHError(ctx, err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		tr.Close()
		return nil, classifySSHError(ctx, err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		tr.Close()
		return nil, classifySSHError(ctx, err)
	}
	tr.stdin = stdin
	if err := sess.Shell(); err != nil {
		tr.Close()
		return nil, classifySSHError(ctx, err)
	}
	go tr.pumpStdout(stdout)

	cli := &cliSession{tr: tr, step: step}
	if dl, ok := ctx.Deadline(); ok {
		cli.end = dl
	}
	idx, promptText, err := cli.expect([]*regexp.Regexp{promptRE, rejectedRE, passwordRE}, 64<<10)
	if err != nil {
		cli.close()
		return nil, err
	}
	if idx != 0 {
		cli.close()
		return nil, fail(ErrLoginRejected, "ssh_cli")
	}
	if err := ensurePrivileged(cli, promptText, cfg.Credentials.EnablePassword); err != nil {
		cli.close()
		return nil, err
	}
	return cli, nil
}
