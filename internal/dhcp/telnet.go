package dhcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Telnet protocol bytes (RFC 854). The client refuses every option, as
// V1's telnetlib does: a Cisco VTY works in the default NVT mode.
const (
	tIAC  = 255
	tDONT = 254
	tDO   = 253
	tWONT = 252
	tWILL = 251
	tSB   = 250
	tSE   = 240
)

// CLI bounds shared by Cisco SSH and Telnet.
const (
	// MaxCommandOutput bounds one command's output.
	MaxCommandOutput = 4 << 20
	// MaxPages bounds --More-- pages of one command (V1: 100).
	MaxPages = 100
)

// Error codes of a DHCP read (stable, shown translated by the UI).
const (
	ErrNotConfigured     = "dhcp_not_configured"
	ErrNoPassword        = "dhcp_password_not_set"
	ErrNoUsername        = "dhcp_username_required"
	ErrConnect           = "dhcp_connect_failed"
	ErrTimeout           = "dhcp_timeout"
	ErrLoginRejected     = "dhcp_login_rejected"
	ErrEnableFailed      = "dhcp_enable_failed"
	ErrUnsupported       = "dhcp_command_unsupported"
	ErrTooLarge          = "dhcp_output_too_large"
	ErrBusy              = "dhcp_busy"
	ErrRateLimited       = "dhcp_rate_limited"
	ErrHostKeyUntrusted  = "dhcp_host_key_untrusted"
	ErrHostKeyMismatch   = "dhcp_host_key_mismatch"
	ErrSSHAlgorithm      = "dhcp_ssh_algorithm_incompatible"
	ErrScopeChanged      = "dhcp_scope_changed"
	ErrWorkspaceInactive = "dhcp_workspace_inactive"
	ErrSource            = "dhcp_source_error"
)

// Error is a DHCP read failure with a stable machine code and safe non-secret
// diagnostic parameters.
type Error struct {
	Code              string
	Detail            string
	RetryAfterSeconds int
	Params            map[string]any
}

func (e *Error) Error() string {
	if e.Detail == "" {
		return e.Code
	}
	return e.Code + ": " + e.Detail
}

func fail(code, detail string) error { return &Error{Code: code, Detail: detail} }

// CodeOf returns the stable code of err (ErrSource for other errors).
func CodeOf(err error) string {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ErrSource
}

var (
	promptRE     = regexp.MustCompile(`(?m)^[ \t]*[A-Za-z0-9_.:/()\[\]-]+[>#][ \t]*$`)
	privPromptRE = regexp.MustCompile(`(?m)^[ \t]*[A-Za-z0-9_.:/()\[\]-]+#[ \t]*$`)
	userPromptRE = regexp.MustCompile(`(?m)^[ \t]*[A-Za-z0-9_.:/()\[\]-]+>[ \t]*$`)
	moreRE       = regexp.MustCompile(`(?i)--More--|<---\s*More\s*--->`)
	usernameRE   = regexp.MustCompile(`(?im)^[ \t]*(?:user ?name|login):[ \t]*$`)
	passwordRE   = regexp.MustCompile(`(?im)^[ \t]*password:[ \t]*$`)
	rejectedRE   = regexp.MustCompile(`(?i)(?:login invalid|authentication failed|access denied|% bad passwords?|% bad secrets?|% error in authentication)`)
	lastPromptRE = regexp.MustCompile(`^[A-Za-z0-9_.:/()\[\]-]+[>#]\s*$`)
)

// Credentials of a Cisco CLI session. Values are written to the device
// verbatim, so control characters are refused (line injection).
type Credentials struct {
	Username       string
	Password       string
	EnablePassword string
}

// ValidCredential reports whether v is safe to write to a CLI session.
func ValidCredential(v string) bool {
	if len(v) > 512 {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// cliTransport abstracts only the byte stream connection/protocol layer between
// Cisco SSH and Cisco Telnet. All prompt handling, privilege escalation,
// paging and read-only CLI command parsing stay unified above it.
type cliTransport interface {
	ReadChunk(dst []byte, deadline time.Time) (int, error)
	Write(b []byte, deadline time.Time) error
	Close()
}

// cliSession drives the shared Cisco IOS / IOS-XE CLI dialogue over a transport.
type cliSession struct {
	tr   cliTransport
	buf  []byte // decoded data not yet consumed
	step time.Duration
	end  time.Time // whole-read deadline
}

func (s *cliSession) deadline() time.Time {
	deadline := time.Now().Add(s.step)
	if !s.end.IsZero() && s.end.Before(deadline) {
		return s.end
	}
	return deadline
}

func (s *cliSession) close() {
	if s != nil && s.tr != nil {
		s.tr.Close()
	}
}

func (s *cliSession) write(b []byte) error {
	return s.tr.Write(b, s.deadline())
}

// expect reads until one of patterns matches the buffered text (CR and NUL
// stripped) and returns its index and the text up to the end of the match.
func (s *cliSession) expect(patterns []*regexp.Regexp, limit int) (int, string, error) {
	deadline := s.deadline()
	scanStart := 0
	var chunk [4096]byte
	for {
		text := string(s.buf[scanStart:])
		best, bestEnd := -1, 0
		bestStart := len(text) + 1
		for i, p := range patterns {
			if loc := p.FindStringIndex(text); loc != nil && loc[0] < bestStart {
				best, bestStart, bestEnd = i, loc[0], loc[1]
			}
		}
		if best >= 0 {
			end := scanStart + bestEnd
			matched := string(s.buf[:end])
			s.buf = s.buf[end:]
			return best, matched, nil
		}
		if len(s.buf) > limit {
			return -1, "", fail(ErrTooLarge, "")
		}
		if idx := bytes.LastIndexByte(s.buf[scanStart:], '\n'); idx >= 0 {
			scanStart += idx + 1
		} else if len(s.buf)-scanStart > 1024 {
			scanStart = len(s.buf) - 512
		}
		n, err := s.tr.ReadChunk(chunk[:], deadline)
		if err != nil {
			var de *Error
			if errors.As(err, &de) {
				return -1, "", err
			}
			var ne net.Error
			if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
				return -1, "", fail(ErrTimeout, "")
			}
			if errors.Is(err, context.Canceled) {
				return -1, "", fail(ErrTimeout, "canceled")
			}
			return -1, "", fail(ErrConnect, err.Error())
		}
		for i := 0; i < n; i++ {
			b := chunk[i]
			if b == '\r' || b == 0 {
				continue
			}
			s.buf = append(s.buf, b)
		}
	}
}

// ensurePrivileged checks the current prompt line and enters privileged EXEC
// via enable only when at a user EXEC prompt ('>') with an EnablePassword.
// When already at privileged EXEC ('#'), enable is never sent.
func ensurePrivileged(s *cliSession, promptLine, enablePassword string) error {
	prompt := strings.TrimSpace(lastLine(promptLine))
	if strings.HasSuffix(prompt, ">") && enablePassword != "" {
		if err := s.write([]byte("enable\n")); err != nil {
			return err
		}
		i, _, err := s.expect([]*regexp.Regexp{passwordRE, privPromptRE, rejectedRE, userPromptRE}, 64<<10)
		if err != nil {
			return err
		}
		if i == 0 {
			if err := s.write([]byte(enablePassword + "\n")); err != nil {
				return err
			}
			if i, _, err = s.expect([]*regexp.Regexp{privPromptRE, rejectedRE, passwordRE, userPromptRE}, 64<<10); err != nil {
				return err
			}
		} else if i == 1 {
			i = 0
		}
		if i != 0 {
			return fail(ErrEnableFailed, "")
		}
	}
	return nil
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	return lines[len(lines)-1]
}

// command runs one read-only CLI command, following --More-- pages, and returns
// its output without the echoed command and the trailing prompt.
func (s *cliSession) command(cmd string) (string, error) {
	if err := s.write([]byte(cmd + "\n")); err != nil {
		return "", err
	}
	var b strings.Builder
	for page := 0; ; page++ {
		if page >= MaxPages {
			return "", fail(ErrTooLarge, "pages")
		}
		idx, text, err := s.expect([]*regexp.Regexp{promptRE, moreRE}, MaxCommandOutput)
		if err != nil {
			return "", err
		}
		b.WriteString(text)
		if b.Len() > MaxCommandOutput {
			return "", fail(ErrTooLarge, "")
		}
		if idx == 0 {
			break
		}
		if err := s.write([]byte(" ")); err != nil {
			return "", err
		}
	}
	out := moreRE.ReplaceAllString(b.String(), "")
	out = strings.ReplaceAll(out, "\x08", "")
	lines := strings.Split(out, "\n")
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == cmd {
		lines = lines[1:]
	}
	if len(lines) > 0 && lastPromptRE.MatchString(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), nil
}

// privilege parses "show privilege".
func privilege(out string) (int, bool) {
	m := regexp.MustCompile(`(?i)privilege\s+level\s+(?:is\s+)?(\d+)`).FindStringSubmatch(out)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

func errorf(code, format string, a ...any) error { return fail(code, fmt.Sprintf(format, a...)) }

// telnetTransport implements cliTransport over RFC 854 Telnet / TCP.
type telnetTransport struct {
	conn   net.Conn
	r      *bufio.Reader
	step   time.Duration
	closed chan struct{}
	once   sync.Once
}

func (t *telnetTransport) Close() {
	t.once.Do(func() {
		close(t.closed)
		_ = t.conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		_, _ = t.conn.Write([]byte("exit\n"))
		_ = t.conn.Close()
	})
}

func (t *telnetTransport) Write(b []byte, deadline time.Time) error {
	_ = t.conn.SetWriteDeadline(deadline)
	_, err := t.conn.Write(b)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return fail(ErrTimeout, "")
		}
		return fail(ErrConnect, err.Error())
	}
	return nil
}

func (t *telnetTransport) ReadChunk(dst []byte, deadline time.Time) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	b, err := t.readNVTByte(deadline)
	if err != nil {
		return 0, err
	}
	dst[0] = b
	n := 1
	for n < len(dst) && t.r.Buffered() > 0 {
		peek, err := t.r.Peek(1)
		if err != nil || len(peek) == 0 || peek[0] == tIAC {
			break
		}
		nb, err := t.r.ReadByte()
		if err != nil {
			break
		}
		dst[n] = nb
		n++
	}
	return n, nil
}

func (t *telnetTransport) rawReadByte() (byte, error) {
	b, err := t.r.ReadByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		return 0, err
	}
	return b, nil
}

// readNVTByte reads one NVT data byte, refusing every Telnet option as V1's
// telnetlib does and skipping subnegotiations.
func (t *telnetTransport) readNVTByte(deadline time.Time) (byte, error) {
	_ = t.conn.SetReadDeadline(deadline)
	for {
		b, err := t.rawReadByte()
		if err != nil {
			return 0, err
		}
		if b != tIAC {
			return b, nil
		}
		cmd, err := t.rawReadByte()
		if err != nil {
			return 0, err
		}
		switch cmd {
		case tIAC:
			return tIAC, nil
		case tDO, tDONT, tWILL, tWONT:
			opt, err := t.rawReadByte()
			if err != nil {
				return 0, err
			}
			switch cmd {
			case tDO:
				_ = t.Write([]byte{tIAC, tWONT, opt}, deadline)
			case tWILL:
				_ = t.Write([]byte{tIAC, tDONT, opt}, deadline)
			}
		case tSB:
			// Skip to IAC SE (bounded).
			prev := byte(0)
			for n := 0; n < 4096; n++ {
				x, err := t.rawReadByte()
				if err != nil {
					return 0, err
				}
				if prev == tIAC && x == tSE {
					break
				}
				prev = x
			}
		}
	}
}

// openTelnetSession connects over TCP, runs the Telnet login/enable dialogue,
// and returns a unified cliSession.
func openTelnetSession(ctx context.Context, dial Dialer, cfg Config, step time.Duration) (*cliSession, error) {
	if cfg.Credentials.Password == "" {
		return nil, fail(ErrNoPassword, "")
	}
	port := cfg.Port
	if port == 0 {
		port = 23
	}
	if dial == nil {
		d := net.Dialer{Timeout: step}
		dial = d.DialContext
	}
	cctx, cancel := context.WithTimeout(ctx, step)
	defer cancel()
	c, err := dial(cctx, "tcp", net.JoinHostPort(cfg.Address, strconv.Itoa(port)))
	if err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, fail(ErrTimeout, "connect")
		}
		return nil, fail(ErrConnect, err.Error())
	}
	tr := &telnetTransport{conn: c, r: bufio.NewReader(c), step: step, closed: make(chan struct{})}
	s := &cliSession{tr: tr, step: step}
	if dl, ok := ctx.Deadline(); ok {
		s.end = dl
	}
	go func() {
		select {
		case <-ctx.Done():
			_ = c.SetDeadline(time.Now())
		case <-tr.closed:
		}
	}()
	if err := telnetLogin(s, cfg.Credentials); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// telnetLogin opens a privileged (or user-level) Cisco Telnet session (V1
// _open_cisco_telnet).
func telnetLogin(s *cliSession, c Credentials) error {
	if c.Password == "" {
		return fail(ErrNoPassword, "")
	}
	idx, _, err := s.expect([]*regexp.Regexp{usernameRE, passwordRE, promptRE, rejectedRE}, 64<<10)
	if err != nil {
		return err
	}
	if idx == 3 {
		return fail(ErrLoginRejected, "")
	}
	if idx == 0 {
		if c.Username == "" {
			return fail(ErrNoUsername, "")
		}
		if err := s.write([]byte(c.Username + "\n")); err != nil {
			return err
		}
		if idx, _, err = s.expect([]*regexp.Regexp{passwordRE, promptRE, rejectedRE}, 64<<10); err != nil {
			return err
		}
		switch idx {
		case 2:
			return fail(ErrLoginRejected, "username")
		case 1:
			return nil
		}
		idx = 1
	}
	prompt := ""
	if idx == 1 {
		if err := s.write([]byte(c.Password + "\n")); err != nil {
			return err
		}
		i, text, err := s.expect([]*regexp.Regexp{promptRE, rejectedRE, passwordRE}, 64<<10)
		if err != nil {
			return err
		}
		if i != 0 {
			return fail(ErrLoginRejected, "password")
		}
		prompt = text
	} else {
		return nil // already at a prompt (no login configured)
	}
	return ensurePrivileged(s, prompt, c.EnablePassword)
}
