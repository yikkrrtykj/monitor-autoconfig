// Package snmp is the V2 SNMP collector (B1-3): bounded GET and GETBULK
// walks over github.com/gosnmp/gosnmp, MIB parsers for the tables V1
// already reads, and conversion of a collection run into an intake
// observation. It never writes an SNMP stack of its own.
//
// Bounds (COLLECTION-CONTRACT "SNMP 采集"): every session has a request,
// response-byte and per-walk row/step budget; a walk stops at the end of
// its subtree, at endOfMibView, and fails closed on a non-increasing OID
// (loop or out-of-order agent). Credentials are never logged, never put in
// errors, events or API responses: errors leave this package only as a
// fixed category.
package snmp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gosnmp/gosnmp"
)

// Credentials authenticate a session. Only SNMP v2c is supported: V1 uses
// v2c communities only, and SNMPv3 is UNVERIFIED (no field evidence), so
// it is refused rather than half supported.
type Credentials struct {
	Version   string
	Community string
}

// String never shows the community.
func (c Credentials) String() string { return "snmp " + c.Version + " credentials (redacted)" }

// GoString never shows the community (fmt %#v).
func (c Credentials) GoString() string { return c.String() }

// MarshalJSON never shows the community.
func (c Credentials) MarshalJSON() ([]byte, error) {
	return []byte(`{"version":"` + c.Version + `","community":"[redacted]"}`), nil
}

// Validate checks the credentials without revealing them.
func (c Credentials) Validate() error {
	if c.Version != "2c" {
		return errors.New("only SNMP v2c is supported (SNMPv3 is unverified)")
	}
	if c.Community == "" || len(c.Community) > 255 {
		return errors.New("community must be 1-255 bytes")
	}
	return nil
}

// Limits bound one session (one collection run against one target).
type Limits struct {
	// RequestTimeout bounds one PDU attempt.
	RequestTimeout time.Duration
	// Retries per PDU (V1 uses 0).
	Retries int
	// MaxRepetitions of a GETBULK (V1 snmp.yml uses 25).
	MaxRepetitions uint32
	// MaxOIDsPerGet splits larger GETs.
	MaxOIDsPerGet int
	// MaxRowsPerWalk truncates a walk.
	MaxRowsPerWalk int
	// MaxStepsPerWalk bounds the GETBULK requests of one walk.
	MaxStepsPerWalk int
	// MaxRequests bounds the PDUs sent by the session (retries count).
	MaxRequests int
	// MaxResponseBytes bounds the bytes received by the session.
	MaxResponseBytes int64
}

// DefaultLimits mirror V1 (timeout 2 s, retries 0, 25 repetitions).
func DefaultLimits() Limits {
	return Limits{RequestTimeout: 2 * time.Second, Retries: 0, MaxRepetitions: 25, MaxOIDsPerGet: 16,
		MaxRowsPerWalk: 20000, MaxStepsPerWalk: 2000, MaxRequests: 4000, MaxResponseBytes: 16 << 20}
}

// Validate checks the limits are bounded.
func (l Limits) Validate() error {
	switch {
	case l.RequestTimeout <= 0 || l.RequestTimeout > 30*time.Second:
		return errors.New("request timeout must be in (0, 30s]")
	case l.Retries < 0 || l.Retries > 3:
		return errors.New("retries must be 0-3")
	case l.MaxRepetitions < 1 || l.MaxRepetitions > 100:
		return errors.New("max repetitions must be 1-100")
	case l.MaxOIDsPerGet < 1 || l.MaxOIDsPerGet > 60:
		return errors.New("max OIDs per GET must be 1-60")
	case l.MaxRowsPerWalk < 1 || l.MaxRowsPerWalk > 200000:
		return errors.New("max rows per walk must be 1-200000")
	case l.MaxStepsPerWalk < 1 || l.MaxStepsPerWalk > 20000:
		return errors.New("max steps per walk must be 1-20000")
	case l.MaxRequests < 1 || l.MaxRequests > 100000:
		return errors.New("max requests must be 1-100000")
	case l.MaxResponseBytes < 1024 || l.MaxResponseBytes > 256<<20:
		return errors.New("max response bytes must be 1KiB-256MiB")
	}
	return nil
}

// Error categories: the only form in which a failure leaves the package.
const (
	ErrTimeout   = "timeout"   // no response within the request or run deadline
	ErrCanceled  = "canceled"  // the run was cancelled (config change, shutdown)
	ErrRefused   = "refused"   // the transport reported the port unreachable
	ErrProtocol  = "protocol"  // undecodable response, error-status, non-increasing OID
	ErrBudget    = "budget"    // a session budget ran out
	ErrTransport = "transport" // other socket errors
)

// Error is a categorised failure. Detail is a fixed, credential-free text.
type Error struct {
	Category string
	Detail   string
}

func (e *Error) Error() string { return "snmp " + e.Category + ": " + e.Detail }

// Category returns the category of err ("" when nil).
func Category(err error) string {
	if err == nil {
		return ""
	}
	var se *Error
	if errors.As(err, &se) {
		return se.Category
	}
	return ErrTransport
}

func classify(ctx context.Context, err error) *Error {
	if err == nil {
		return nil
	}
	var se *Error
	if errors.As(err, &se) {
		return se
	}
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return &Error{ErrCanceled, "run cancelled"}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return &Error{ErrTimeout, "run deadline reached"}
	case errors.Is(err, gosnmp.ErrMaxRetriesExceeded):
		return &Error{ErrTimeout, "no response"}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &Error{ErrTimeout, "no response"}
	}
	// gosnmp error texts may embed packet dumps; only the category leaves.
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection refused"):
		return &Error{ErrRefused, "port unreachable"}
	case strings.Contains(msg, "timeout"):
		return &Error{ErrTimeout, "no response"}
	case strings.Contains(msg, "unmarshal"), strings.Contains(msg, "parse"), strings.Contains(msg, "decode"),
		strings.Contains(msg, "invalid"), strings.Contains(msg, "response buffer"):
		return &Error{ErrProtocol, "undecodable response"}
	}
	return &Error{ErrTransport, "socket error"}
}

// Kind is the value type of a variable binding.
type Kind uint8

// Value kinds.
const (
	KindOther Kind = iota
	KindInteger
	KindOctets
	KindOID
	KindIPAddress
	KindCounter32
	KindGauge32
	KindTimeTicks
	KindCounter64
	KindNull
	KindNoSuchObject
	KindNoSuchInstance
	KindEndOfMibView
)

// Varbind is one decoded variable binding.
type Varbind struct {
	OID   OID
	Kind  Kind
	Int   int64  // KindInteger
	Uint  uint64 // counters, gauges, time ticks
	Bytes []byte // KindOctets
	Text  string // KindOID (dotted, no leading dot), KindIPAddress
}

// Exists reports whether the binding carries a value (not a noSuch* or
// endOfMibView exception).
func (v Varbind) Exists() bool {
	return v.Kind != KindNoSuchObject && v.Kind != KindNoSuchInstance && v.Kind != KindEndOfMibView && v.Kind != KindNull
}

// AsInt returns integer-like values as int64.
func (v Varbind) AsInt() (int64, bool) {
	switch v.Kind {
	case KindInteger:
		return v.Int, true
	case KindCounter32, KindGauge32, KindTimeTicks, KindCounter64:
		if v.Uint > 1<<63-1 {
			return 0, false
		}
		return int64(v.Uint), true
	}
	return 0, false
}

// AsString returns octet strings as text (control bytes removed), OIDs
// and IP addresses as their text form.
func (v Varbind) AsString() (string, bool) {
	switch v.Kind {
	case KindOctets:
		return printable(v.Bytes), true
	case KindOID, KindIPAddress:
		return v.Text, true
	}
	return "", false
}

func printable(b []byte) string {
	var sb strings.Builder
	for _, r := range string(b) {
		if r == 0xfffd || r < 0x20 || r == 0x7f {
			continue
		}
		sb.WriteRune(r)
	}
	return strings.TrimSpace(sb.String())
}

func convert(p gosnmp.SnmpPDU) (Varbind, error) {
	oid, err := ParseOID(p.Name)
	if err != nil {
		return Varbind{}, &Error{ErrProtocol, "malformed OID in response"}
	}
	v := Varbind{OID: oid}
	switch p.Type {
	case gosnmp.Integer:
		v.Kind = KindInteger
		if n, ok := p.Value.(int); ok {
			v.Int = int64(n)
		}
	case gosnmp.OctetString, gosnmp.BitString, gosnmp.Opaque:
		v.Kind = KindOctets
		if b, ok := p.Value.([]byte); ok {
			v.Bytes = b
		}
	case gosnmp.ObjectIdentifier:
		v.Kind = KindOID
		if s, ok := p.Value.(string); ok {
			v.Text = strings.TrimPrefix(s, ".")
		}
	case gosnmp.IPAddress:
		v.Kind = KindIPAddress
		if s, ok := p.Value.(string); ok {
			v.Text = s
		}
	case gosnmp.Counter32, gosnmp.Gauge32, gosnmp.TimeTicks, gosnmp.Uinteger32:
		switch p.Type {
		case gosnmp.Counter32:
			v.Kind = KindCounter32
		case gosnmp.TimeTicks:
			v.Kind = KindTimeTicks
		default:
			v.Kind = KindGauge32
		}
		switch n := p.Value.(type) {
		case uint:
			v.Uint = uint64(n)
		case uint32:
			v.Uint = uint64(n)
		}
	case gosnmp.Counter64:
		v.Kind = KindCounter64
		if n, ok := p.Value.(uint64); ok {
			v.Uint = n
		}
	case gosnmp.Null:
		v.Kind = KindNull
	case gosnmp.NoSuchObject:
		v.Kind = KindNoSuchObject
	case gosnmp.NoSuchInstance:
		v.Kind = KindNoSuchInstance
	case gosnmp.EndOfMibView:
		v.Kind = KindEndOfMibView
	default:
		v.Kind = KindOther
	}
	return v, nil
}

// countingConn counts what the session sends and receives.
type countingConn struct {
	net.Conn
	in, out  atomic.Int64
	requests atomic.Int64
}

func (c *countingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.in.Add(int64(n))
	return n, err
}

func (c *countingConn) Write(b []byte) (int, error) {
	c.requests.Add(1)
	n, err := c.Conn.Write(b)
	c.out.Add(int64(n))
	return n, err
}

// Session is one bounded SNMP conversation with one agent. It is not safe
// for concurrent use: a run uses one session sequentially.
type Session struct {
	g    *gosnmp.GoSNMP
	conn *countingConn
	lim  Limits
	reps uint32
}

// Dial opens a session (UDP: no packet is sent until the first request).
func Dial(ctx context.Context, target netip.AddrPort, cred Credentials, lim Limits) (*Session, error) {
	if err := cred.Validate(); err != nil {
		return nil, &Error{ErrProtocol, err.Error()}
	}
	if err := lim.Validate(); err != nil {
		return nil, &Error{ErrProtocol, err.Error()}
	}
	if !target.IsValid() || target.Port() == 0 {
		return nil, &Error{ErrProtocol, "invalid target"}
	}
	g := &gosnmp.GoSNMP{Target: target.Addr().String(), Port: target.Port(), Transport: "udp",
		Community: cred.Community, Version: gosnmp.Version2c, Context: ctx, Timeout: lim.RequestTimeout,
		Retries: lim.Retries, MaxOids: lim.MaxOIDsPerGet, MaxRepetitions: lim.MaxRepetitions}
	if err := g.Connect(); err != nil {
		return nil, classify(ctx, err)
	}
	cc := &countingConn{Conn: g.Conn}
	g.Conn = cc
	return &Session{g: g, conn: cc, lim: lim, reps: lim.MaxRepetitions}, nil
}

// Close releases the socket.
func (s *Session) Close() error { return s.g.Conn.Close() }

// Usage is what the session consumed.
type Usage struct {
	Requests      int64 `json:"requests"`
	BytesSent     int64 `json:"bytes_sent"`
	BytesReceived int64 `json:"bytes_received"`
}

// Usage returns the session's consumption so far.
func (s *Session) Usage() Usage {
	return Usage{Requests: s.conn.requests.Load(), BytesSent: s.conn.out.Load(), BytesReceived: s.conn.in.Load()}
}

func (s *Session) budget() error {
	if s.conn.requests.Load() >= int64(s.lim.MaxRequests) {
		return &Error{ErrBudget, "request budget exhausted"}
	}
	if s.conn.in.Load() >= s.lim.MaxResponseBytes {
		return &Error{ErrBudget, "response byte budget exhausted"}
	}
	return nil
}

func (s *Session) send(ctx context.Context, fn func() (*gosnmp.SnmpPacket, error)) (*gosnmp.SnmpPacket, error) {
	if err := s.budget(); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, classify(ctx, ctx.Err())
	}
	s.g.Context = ctx
	pkt, err := fn()
	if err != nil {
		return nil, classify(ctx, err)
	}
	if s.conn.in.Load() > s.lim.MaxResponseBytes {
		return nil, &Error{ErrBudget, "response byte budget exhausted"}
	}
	return pkt, nil
}

// Get fetches scalar OIDs (split into bounded PDUs). Missing objects come
// back as noSuchObject/noSuchInstance bindings, never as zero values.
func (s *Session) Get(ctx context.Context, oids []OID) (map[string]Varbind, error) {
	out := make(map[string]Varbind, len(oids))
	for start := 0; start < len(oids); start += s.lim.MaxOIDsPerGet {
		end := min(start+s.lim.MaxOIDsPerGet, len(oids))
		names := make([]string, 0, end-start)
		for _, o := range oids[start:end] {
			names = append(names, "."+o.String())
		}
		pkt, err := s.send(ctx, func() (*gosnmp.SnmpPacket, error) { return s.g.Get(names) })
		if err != nil {
			return out, err
		}
		if pkt.Error != gosnmp.NoError {
			return out, &Error{ErrProtocol, fmt.Sprintf("agent returned error-status %d", pkt.Error)}
		}
		if len(pkt.Variables) != len(names) {
			return out, &Error{ErrProtocol, "response does not match the request"}
		}
		for i, p := range pkt.Variables {
			v, err := convert(p)
			if err != nil {
				return out, err
			}
			if v.OID.Compare(oids[start+i]) != 0 {
				return out, &Error{ErrProtocol, "response OID does not match the request"}
			}
			out[v.OID.String()] = v
		}
	}
	return out, nil
}

// Walk outcomes.
const (
	WalkComplete  = "complete"  // the subtree ended (next OID outside it, or endOfMibView)
	WalkEmpty     = "empty"     // the subtree has no instances
	WalkTruncated = "truncated" // a row or step limit stopped the walk
	WalkFailed    = "failed"    // an error stopped the walk; rows are partial
)

// WalkResult is a bounded subtree walk.
type WalkResult struct {
	Rows   []Varbind
	Status string
	Err    *Error
}

// Walk reads the subtree under root with GETBULK. It stops at the end of
// the subtree; a non-increasing OID (looping or out-of-order agent) fails
// the walk instead of looping. maxRows <= 0 uses the session limit.
func (s *Session) Walk(ctx context.Context, root OID, maxRows int) WalkResult {
	if maxRows <= 0 || maxRows > s.lim.MaxRowsPerWalk {
		maxRows = s.lim.MaxRowsPerWalk
	}
	var res WalkResult
	cursor := root
	for step := 0; ; step++ {
		if step >= s.lim.MaxStepsPerWalk {
			res.Status = WalkTruncated
			return res
		}
		name := "." + cursor.String()
		reps := s.reps
		pkt, err := s.send(ctx, func() (*gosnmp.SnmpPacket, error) { return s.g.GetBulk([]string{name}, 0, reps) })
		if err != nil {
			res.Status, res.Err = WalkFailed, classify(ctx, err)
			return res
		}
		if pkt.Error == gosnmp.TooBig && s.reps > 1 {
			// The agent cannot fit the response: fewer repetitions, same cursor.
			s.reps = max(1, s.reps/2)
			continue
		}
		if pkt.Error != gosnmp.NoError {
			res.Status, res.Err = WalkFailed, &Error{ErrProtocol, fmt.Sprintf("agent returned error-status %d", pkt.Error)}
			return res
		}
		if len(pkt.Variables) == 0 || uint32(len(pkt.Variables)) > reps {
			res.Status, res.Err = WalkFailed, &Error{ErrProtocol, "bulk response size does not match the request"}
			return res
		}
		for _, p := range pkt.Variables {
			v, err := convert(p)
			if err != nil {
				res.Status, res.Err = WalkFailed, err.(*Error)
				return res
			}
			if v.Kind == KindEndOfMibView {
				res.Status = done(res.Rows)
				return res
			}
			// Order is checked before the subtree: an agent that answers
			// with an earlier OID (outside the subtree or not) is broken,
			// not finished.
			if v.OID.Compare(cursor) <= 0 {
				res.Status, res.Err = WalkFailed, &Error{ErrProtocol, "agent returned a non-increasing OID"}
				return res
			}
			if !v.OID.HasPrefix(root) {
				res.Status = done(res.Rows)
				return res
			}
			if len(res.Rows) >= maxRows {
				res.Status = WalkTruncated
				return res
			}
			res.Rows = append(res.Rows, v)
			cursor = v.OID
		}
	}
}

func done(rows []Varbind) string {
	if len(rows) == 0 {
		return WalkEmpty
	}
	return WalkComplete
}
