package dhcp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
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

// Telnet bounds.
const (
	// MaxCommandOutput bounds one command's output.
	MaxCommandOutput = 4 << 20
	// MaxPages bounds --More-- pages of one command (V1: 100).
	MaxPages = 100
)

// Error codes of a Cisco read (stable, shown translated by the UI).
const (
	ErrNotConfigured = "dhcp_not_configured"
	ErrNoPassword    = "dhcp_password_not_set"
	ErrNoUsername    = "dhcp_username_required"
	ErrConnect       = "dhcp_connect_failed"
	ErrTimeout       = "dhcp_timeout"
	ErrLoginRejected = "dhcp_login_rejected"
	ErrEnableFailed  = "dhcp_enable_failed"
	ErrUnsupported   = "dhcp_command_unsupported"
	ErrTooLarge      = "dhcp_output_too_large"
	ErrBusy          = "dhcp_busy"
	ErrSource        = "dhcp_source_error"
)

// Error is a DHCP read failure with a stable code.
type Error struct {
	Code   string
	Detail string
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
	rejectedRE   = regexp.MustCompile(`(?i)(?:login invalid|authentication failed|access denied|% bad passwords?)`)
	lastPromptRE = regexp.MustCompile(`^[A-Za-z0-9_.:/()\[\]-]+[>#]\s*$`)
)

// Credentials of a Cisco Telnet session. Values are written to the device
// verbatim, so control characters are refused (line injection).
type Credentials struct {
	Username       string
	Password       string
	EnablePassword string
}

// ValidCredential reports whether v is safe to write to a Telnet session.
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

// session is one Telnet connection with an expect buffer.
type session struct {
	conn net.Conn
	r    *bufio.Reader
	buf  []byte // decoded data not yet consumed
	step time.Duration
	end  time.Time // whole-read deadline
}

// dialSession connects and returns a session with the given step timeout;
// the context deadline (if any) bounds every step.
func dialSession(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), address string, port int, step time.Duration) (*session, error) {
	if dial == nil {
		d := net.Dialer{Timeout: step}
		dial = d.DialContext
	}
	cctx, cancel := context.WithTimeout(ctx, step)
	defer cancel()
	c, err := dial(cctx, "tcp", net.JoinHostPort(address, strconv.Itoa(port)))
	if err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return nil, fail(ErrTimeout, "connect")
		}
		return nil, fail(ErrConnect, err.Error())
	}
	s := &session{conn: c, r: bufio.NewReader(c), step: step}
	if dl, ok := ctx.Deadline(); ok {
		s.end = dl
	}
	// Closing the connection when the context ends unblocks a read.
	go func() {
		<-ctx.Done()
		_ = c.SetDeadline(time.Now())
	}()
	return s, nil
}

func (s *session) close() {
	_, _ = s.conn.Write([]byte("exit\n"))
	_ = s.conn.Close()
}

func (s *session) write(b []byte) error {
	_ = s.conn.SetWriteDeadline(time.Now().Add(s.step))
	_, err := s.conn.Write(b)
	if err != nil {
		return fail(ErrConnect, err.Error())
	}
	return nil
}

// readByte reads one data byte, answering option negotiation (refuse
// everything) and skipping subnegotiation.
func (s *session) readByte() (byte, error) {
	for {
		b, err := s.r.ReadByte()
		if err != nil {
			return 0, err
		}
		if b != tIAC {
			return b, nil
		}
		cmd, err := s.r.ReadByte()
		if err != nil {
			return 0, err
		}
		switch cmd {
		case tIAC:
			return tIAC, nil
		case tDO, tDONT, tWILL, tWONT:
			opt, err := s.r.ReadByte()
			if err != nil {
				return 0, err
			}
			switch cmd {
			case tDO:
				_ = s.write([]byte{tIAC, tWONT, opt})
			case tWILL:
				_ = s.write([]byte{tIAC, tDONT, opt})
			}
		case tSB:
			// Skip to IAC SE (bounded by the output limit of the caller).
			prev := byte(0)
			for n := 0; n < 4096; n++ {
				x, err := s.r.ReadByte()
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

// expect reads until one of patterns matches the buffered text (CR
// removed) and returns its index and the text up to the end of the match.
// A prompt may match before its trailing blank arrives; patterns therefore
// allow leading blanks so that the remainder never hides the next prompt.
func (s *session) expect(patterns []*regexp.Regexp, limit int) (int, string, error) {
	deadline := time.Now().Add(s.step)
	if !s.end.IsZero() && s.end.Before(deadline) {
		deadline = s.end
	}
	_ = s.conn.SetReadDeadline(deadline)
	for {
		text := string(s.buf)
		best, bestEnd := -1, 0
		bestStart := len(text) + 1
		for i, p := range patterns {
			if loc := p.FindStringIndex(text); loc != nil && loc[0] < bestStart {
				best, bestStart, bestEnd = i, loc[0], loc[1]
			}
		}
		if best >= 0 {
			s.buf = s.buf[len(text[:bestEnd]):]
			return best, text[:bestEnd], nil
		}
		if len(s.buf) > limit {
			return -1, "", fail(ErrTooLarge, "")
		}
		b, err := s.readByte()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return -1, "", fail(ErrTimeout, "")
			}
			return -1, "", fail(ErrConnect, err.Error())
		}
		if b == '\r' || b == 0 {
			continue
		}
		s.buf = append(s.buf, b)
	}
}

// login opens a privileged (or user-level) Cisco session (V1
// _open_cisco_telnet).
func login(s *session, c Credentials) error {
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
		prompt = strings.TrimSpace(lastLine(text))
	} else {
		return nil // already at a prompt (no login configured)
	}
	if strings.HasSuffix(prompt, ">") && c.EnablePassword != "" {
		if err := s.write([]byte("enable\n")); err != nil {
			return err
		}
		i, _, err := s.expect([]*regexp.Regexp{passwordRE, privPromptRE, rejectedRE, userPromptRE}, 64<<10)
		if err != nil {
			return err
		}
		if i == 0 {
			if err := s.write([]byte(c.EnablePassword + "\n")); err != nil {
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

// command runs one command, following --More-- pages, and returns its
// output without the echoed command and the trailing prompt.
func (s *session) command(cmd string) (string, error) {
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
