// Package iperf is the V1 iPerf3 egress test migrated to Go (V2.0-D F01).
//
// A test runs only on an explicit Admin/Operator request, never on its
// own. Safety contract (V1 iperf.py / iperf_runtime.py, made stricter):
//   - parameters are whitelisted and bounded: ports one or a range of at
//     most 10, duration 3–30 s, 1–20 parallel streams, direction
//     upload/download/both;
//   - the target must be one of the Workspace's configured servers unless
//     the Workspace allows custom targets; it is resolved once and every
//     resolved address must be public unless internal targets are
//     allowed; the vetted address (not the name) is passed to iperf3, so a
//     later DNS answer cannot redirect the test;
//   - iperf3 is executed directly with an argument vector (no shell, no
//     string concatenation); its output is bounded;
//   - one test at a time on the instance (the egress is shared), one
//     total deadline across directions and ports, stop on request, the
//     process killed on timeout, cancel or failure;
//   - tasks belong to their Workspace; start, stop and the outcome are
//     audited.
package iperf

import (
	"encoding/json"
	"errors"
	"math"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// Bounds (V1).
const (
	MaxPorts     = 10
	MinDuration  = 3
	MaxDuration  = 30
	MinParallel  = 1
	MaxParallel  = 20
	MaxServers   = 32
	HistoryLimit = 5
	DefaultPorts = "5201-5210"
)

// Error codes (stable; the UI translates them).
const (
	ErrDisabled        = "iperf_disabled"
	ErrPorts           = "iperf_ports_invalid"
	ErrDuration        = "iperf_duration_invalid"
	ErrParallel        = "iperf_parallel_invalid"
	ErrDirection       = "iperf_direction_invalid"
	ErrTarget          = "iperf_target_invalid"
	ErrTargetForbidden = "iperf_target_not_allowed"
	ErrTargetInternal  = "iperf_target_internal"
	ErrResolve         = "iperf_resolve_failed"
	ErrBusy            = "iperf_busy"
	ErrUnavailable     = "iperf_unavailable"
	ErrNotFound        = "iperf_task_not_found"
	ErrAllPorts        = "iperf_all_ports_failed"
	ErrDeadline        = "iperf_deadline"
)

// Error is a refused or failed test with a stable code.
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

// CodeOf returns the stable code of err.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// Server is one configured test server (V1 iperf-servers.json entry).
type Server struct {
	Label  string `json:"label"`
	Server string `json:"server"`
	Ports  string `json:"ports"`
}

// Settings are a Workspace's iPerf settings (configuration aggregate).
type Settings struct {
	Enabled       bool     `json:"enabled"`
	AllowCustom   bool     `json:"allow_custom"`
	AllowInternal bool     `json:"allow_internal"`
	Servers       []Server `json:"servers"`
}

var portSpec = regexp.MustCompile(`^(\d{1,5})(?:\s*-\s*(\d{1,5}))?$`)

// ParsePorts parses one port or a range of at most MaxPorts.
func ParsePorts(v string) ([]int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		v = DefaultPorts
	}
	m := portSpec.FindStringSubmatch(v)
	if m == nil {
		return nil, fail(ErrPorts, "")
	}
	start, _ := strconv.Atoi(m[1])
	end := start
	if m[2] != "" {
		end, _ = strconv.Atoi(m[2])
	}
	if start < 1 || end < start || end > 65535 || end-start+1 > MaxPorts {
		return nil, fail(ErrPorts, "")
	}
	out := make([]int, 0, end-start+1)
	for p := start; p <= end; p++ {
		out = append(out, p)
	}
	return out, nil
}

// hostname is an RFC 1123 host name (no leading hyphen: never an option).
var hostname = regexp.MustCompile(`^(?i:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)(?:\.(?i:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?))*$`)

// ValidHost reports whether h is an IP literal or a host name.
func ValidHost(h string) bool {
	if _, err := netip.ParseAddr(h); err == nil {
		return true
	}
	return len(h) <= 253 && hostname.MatchString(h) && strings.Contains(h, ".")
}

// Public reports whether a is a public unicast address.
func Public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsMulticast() || a.IsUnspecified() || a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range reserved {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// reserved are the special-purpose ranges Go does not classify (RFC 6890).
var reserved = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "fc00::/7"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// ValidateSettings checks the stored settings (pre-flight): stable codes.
func ValidateSettings(s Settings) []string {
	var out []string
	if len(s.Servers) > MaxServers {
		out = append(out, "iperf_servers_too_many")
	}
	seen := map[string]bool{}
	for _, sv := range s.Servers {
		if !ValidHost(sv.Server) {
			out = append(out, "iperf_server_invalid")
			continue
		}
		if seen[strings.ToLower(sv.Server)] {
			out = append(out, "iperf_server_duplicate")
		}
		seen[strings.ToLower(sv.Server)] = true
		if _, err := ParsePorts(sv.Ports); err != nil {
			out = append(out, "iperf_server_ports_invalid")
		}
		if len(sv.Label) > 128 {
			out = append(out, "iperf_server_label_invalid")
		}
		if a, err := netip.ParseAddr(sv.Server); err == nil && !Public(a) && !s.AllowInternal {
			out = append(out, "iperf_server_internal")
		}
	}
	return out
}

// Request is a test request.
type Request struct {
	Server    string `json:"server"`
	Ports     string `json:"ports"`
	Duration  int    `json:"duration"`
	Parallel  int    `json:"parallel"`
	Direction string `json:"direction"`
}

// Checked is a validated request.
type Checked struct {
	Server    string
	Label     string
	Ports     []int
	Duration  int
	Parallel  int
	Reverse   []bool // false = upload, true = download (-R)
	Direction string
}

// Check validates r against the Workspace settings (no network access).
func Check(s Settings, r Request) (Checked, error) {
	if !s.Enabled {
		return Checked{}, fail(ErrDisabled, "")
	}
	c := Checked{Server: strings.TrimSpace(r.Server), Duration: r.Duration, Parallel: r.Parallel, Direction: strings.ToLower(strings.TrimSpace(r.Direction))}
	if c.Duration == 0 {
		c.Duration = 10
	}
	if c.Parallel == 0 {
		c.Parallel = 10
	}
	if c.Direction == "" {
		c.Direction = "both"
	}
	if !ValidHost(c.Server) {
		return Checked{}, fail(ErrTarget, "")
	}
	configured := false
	for _, sv := range s.Servers {
		if strings.EqualFold(sv.Server, c.Server) {
			configured, c.Label = true, sv.Label
			if strings.TrimSpace(r.Ports) == "" {
				r.Ports = sv.Ports
			}
		}
	}
	if !configured && !s.AllowCustom {
		return Checked{}, fail(ErrTargetForbidden, "")
	}
	ports, err := ParsePorts(r.Ports)
	if err != nil {
		return Checked{}, err
	}
	c.Ports = ports
	if c.Duration < MinDuration || c.Duration > MaxDuration {
		return Checked{}, fail(ErrDuration, "")
	}
	if c.Parallel < MinParallel || c.Parallel > MaxParallel {
		return Checked{}, fail(ErrParallel, "")
	}
	switch c.Direction {
	case "upload":
		c.Reverse = []bool{false}
	case "download":
		c.Reverse = []bool{true}
	case "both":
		c.Reverse = []bool{false, true}
	default:
		return Checked{}, fail(ErrDirection, "")
	}
	return c, nil
}

// Interval is one reporting interval of a result.
type Interval struct {
	Start       float64 `json:"start"`
	End         float64 `json:"end"`
	Seconds     float64 `json:"seconds"`
	Bytes       int64   `json:"bytes"`
	Mbps        float64 `json:"mbps"`
	Retransmits *int64  `json:"retransmits"`
}

// Endpoint is one side's totals.
type Endpoint struct {
	Mbps        float64 `json:"mbps"`
	Bytes       int64   `json:"bytes"`
	Seconds     float64 `json:"seconds"`
	Retransmits int64   `json:"retransmits"`
}

// Result is one direction's outcome.
type Result struct {
	Direction   string     `json:"direction"`
	Port        int        `json:"port"`
	Mbps        float64    `json:"mbps"`
	Seconds     float64    `json:"seconds"`
	Retransmits int64      `json:"retransmits"`
	Bytes       int64      `json:"bytes"`
	Sender      Endpoint   `json:"sender"`
	Receiver    Endpoint   `json:"receiver"`
	Intervals   []Interval `json:"intervals"`
}

func r2(v float64) float64 { return math.Round(v*100) / 100 }

type sum struct {
	Start       float64  `json:"start"`
	End         float64  `json:"end"`
	Seconds     float64  `json:"seconds"`
	Bytes       float64  `json:"bytes"`
	BPS         *float64 `json:"bits_per_second"`
	Retransmits *float64 `json:"retransmits"`
}

func (s sum) endpoint() Endpoint {
	e := Endpoint{Bytes: int64(s.Bytes), Seconds: r2(s.Seconds)}
	if s.BPS != nil {
		e.Mbps = r2(*s.BPS / 1e6)
	}
	if s.Retransmits != nil {
		e.Retransmits = int64(*s.Retransmits)
	}
	return e
}

// Parse reads iperf3 -J output (V1 parse_iperf3_json).
func Parse(raw []byte) (Result, error) {
	text := strings.TrimSpace(string(raw))
	var payload struct {
		Error     string `json:"error"`
		Intervals []struct {
			Sum     *sum  `json:"sum"`
			Streams []sum `json:"streams"`
		} `json:"intervals"`
		End struct {
			SumReceived *sum `json:"sum_received"`
			SumSent     *sum `json:"sum_sent"`
			Sum         *sum `json:"sum"`
		} `json:"end"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		i, j := strings.Index(text, "{"), strings.LastIndex(text, "}")
		if i < 0 || j <= i || json.Unmarshal([]byte(text[i:j+1]), &payload) != nil {
			return Result{}, errors.New("unreadable iperf3 output")
		}
	}
	if payload.Error != "" {
		return Result{}, errors.New(summary(payload.Error))
	}
	recv, sent, fb := payload.End.SumReceived, payload.End.SumSent, payload.End.Sum
	var bps *float64
	switch {
	case recv != nil && recv.BPS != nil:
		bps = recv.BPS
	case sent != nil && sent.BPS != nil:
		bps = sent.BPS
	case fb != nil && fb.BPS != nil:
		bps = fb.BPS
	}
	if bps == nil {
		return Result{}, errors.New("no rate in iperf3 result")
	}
	pick := func(a *sum) sum {
		if a != nil {
			return *a
		}
		if fb != nil {
			return *fb
		}
		return sum{}
	}
	res := Result{Mbps: r2(*bps / 1e6), Sender: pick(sent).endpoint(), Receiver: pick(recv).endpoint(), Intervals: []Interval{}}
	res.Bytes = res.Receiver.Bytes
	res.Retransmits = res.Sender.Retransmits
	for _, s := range []*sum{recv, sent, fb} {
		if s != nil && s.Seconds > 0 {
			res.Seconds = r2(s.Seconds)
			break
		}
	}
	for _, it := range payload.Intervals {
		s := it.Sum
		if s == nil && len(it.Streams) > 0 {
			agg := sum{Start: math.Inf(1)}
			var b, rt float64
			hasRT := false
			for _, st := range it.Streams {
				agg.Start = math.Min(agg.Start, st.Start)
				agg.End = math.Max(agg.End, st.End)
				agg.Seconds = math.Max(agg.Seconds, st.Seconds)
				agg.Bytes += st.Bytes
				if st.BPS != nil {
					b += *st.BPS
				}
				if st.Retransmits != nil {
					rt += *st.Retransmits
					hasRT = true
				}
			}
			agg.BPS = &b
			if hasRT {
				agg.Retransmits = &rt
			}
			s = &agg
		}
		if s == nil {
			continue
		}
		iv := Interval{Start: r2(s.Start), End: r2(s.End), Seconds: r2(s.Seconds), Bytes: int64(s.Bytes)}
		if s.BPS != nil {
			iv.Mbps = r2(*s.BPS / 1e6)
		}
		if s.Retransmits != nil {
			v := int64(*s.Retransmits)
			iv.Retransmits = &v
		}
		res.Intervals = append(res.Intervals, iv)
	}
	return res, nil
}

// summary condenses an iperf3 error to a stable short form (V1).
func summary(raw string) string {
	l := strings.ToLower(raw)
	switch {
	case strings.Contains(l, "control socket has closed unexpectedly"):
		return "server_closed"
	case strings.Contains(l, "server is busy"):
		return "server_busy"
	case strings.Contains(l, "unable to connect"), strings.Contains(l, "connection refused"):
		return "connect_failed"
	}
	raw = strings.Join(strings.Fields(raw), " ")
	if len(raw) > 160 {
		raw = raw[len(raw)-160:]
	}
	return raw
}
