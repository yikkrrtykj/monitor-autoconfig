package ping

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/idna"
)

// V1 resolution contract (platform_api/custom_ping_dns.py): A records only,
// no cache, at most 64 answers, at most 8 CNAME hops, a 2 s budget per
// resolution, at most 8 resolutions in flight.
const (
	MaxAnswers     = 64
	MaxCNAMEHops   = 8
	ResolveBudget  = 2 * time.Second
	MaxDNSInFlight = 8
	maxDNSMessage  = 4096
	dnsTypeA       = 1
	dnsTypeCNAME   = 5
	dnsClassIN     = 1
	rcodeNoError   = 0
	rcodeServFail  = 2
	rcodeNXDomain  = 3
	maxTTL         = 1<<31 - 1
)

// Resolution errors (V1 ERRORS; language neutral codes).
const (
	DNSErrTimeout         = "timeout"
	DNSErrNXDomain        = "nxdomain"
	DNSErrServFail        = "servfail"
	DNSErrNoA             = "no_a"
	DNSErrCNAMELimit      = "cname_limit"
	DNSErrAnswerLimit     = "answer_limit"
	DNSErrInvalidResponse = "invalid_response"
	DNSErrResolver        = "resolver_error"
	DNSErrPolicy          = "policy"
	DNSErrInventory       = "inventory"
	DNSErrTTLZero         = "ttl_zero"
	DNSErrTTLExpired      = "ttl_expired"
	DNSErrNoResolver      = "no_resolver"
	DNSErrHistoryCapacity = "history_capacity"
)

// Answer is one resolution. StartedAt is when the query began: a TTL is
// counted from then, never from when the answer was committed.
type Answer struct {
	IPs       []netip.Addr
	TTL       uint32
	Err       string
	StartedAt time.Time
}

// Resolver resolves A records.
type Resolver interface {
	ResolveA(ctx context.Context, name string) Answer
}

// ProbeHostname validates and normalises a DNS target name exactly as V1
// (hostname + probe_hostname): IDNA to ASCII, lower case, at least two
// labels, each label 1..63 of [a-z0-9-] not starting or ending with '-',
// total <= 253, not all digits and dots, and not under .local / .localhost.
func ProbeHostname(v string) (string, error) {
	bad := errors.New("invalid DNS hostname")
	if len(v) < 1 || len(v) > 254 || strings.TrimSpace(v) != v {
		return "", bad
	}
	name, err := idna.Lookup.ToASCII(strings.TrimSuffix(v, "."))
	if err != nil {
		return "", bad
	}
	name = strings.ToLower(name)
	labels := strings.Split(name, ".")
	if len(name) > 253 || len(labels) < 2 || strings.Trim(name, "0123456789.") == "" {
		return "", bad
	}
	for _, l := range labels {
		if len(l) < 1 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return "", bad
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", bad
			}
		}
	}
	if last := labels[len(labels)-1]; last == "local" || last == "localhost" {
		return "", errors.New("unsupported DNS suffix")
	}
	return name, nil
}

// WireResolver queries configured nameservers over UDP (TCP is not used:
// an answer that does not fit is invalid_response, never truncated data).
type WireResolver struct {
	Servers []netip.AddrPort
	// Dial is replaceable in tests (default net.Dialer).
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	Now  func() time.Time
}

// ResolveA follows CNAMEs within the answer and across queries.
func (r WireResolver) ResolveA(ctx context.Context, name string) Answer {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	started := now()
	if len(r.Servers) == 0 {
		return Answer{Err: DNSErrNoResolver, StartedAt: started}
	}
	ctx, cancel := context.WithTimeout(ctx, ResolveBudget)
	defer cancel()
	current, err := ProbeHostname(name)
	if err != nil {
		return Answer{Err: DNSErrPolicy, StartedAt: started}
	}
	seen := map[string]bool{current: true}
	ttl := uint32(maxTTL)
	hops := 0
	for {
		msg, rcode, errCode := r.exchange(ctx, current)
		if errCode != "" {
			return Answer{Err: errCode, StartedAt: started}
		}
		switch rcode {
		case rcodeNoError:
		case rcodeNXDomain:
			return Answer{Err: DNSErrNXDomain, StartedAt: started}
		case rcodeServFail:
			return Answer{Err: DNSErrServFail, StartedAt: started}
		default:
			return Answer{Err: DNSErrInvalidResponse, StartedAt: started}
		}
		links := map[string]struct {
			to  string
			ttl uint32
		}{}
		ips := map[netip.Addr]bool{}
		aTTL := uint32(maxTTL)
		aCount := 0
		for _, rr := range msg {
			switch rr.typ {
			case dnsTypeCNAME:
				if _, dup := links[rr.name]; dup {
					return Answer{Err: DNSErrInvalidResponse, StartedAt: started}
				}
				links[rr.name] = struct {
					to  string
					ttl uint32
				}{rr.target, rr.ttl}
			case dnsTypeA:
				if rr.name != "" {
					aCount++
				}
			}
		}
		for {
			l, ok := links[current]
			if !ok {
				break
			}
			next, err := ProbeHostname(l.to)
			if err != nil {
				return Answer{Err: DNSErrPolicy, StartedAt: started}
			}
			hops++
			if seen[next] || hops > MaxCNAMEHops {
				return Answer{Err: DNSErrCNAMELimit, StartedAt: started}
			}
			seen[next] = true
			current = next
			ttl = min(ttl, l.ttl)
		}
		for _, rr := range msg {
			if rr.typ == dnsTypeA && rr.name == current {
				ips[rr.addr] = true
				aTTL = min(aTTL, rr.ttl)
			}
		}
		if len(ips) > 0 {
			if aCount > MaxAnswers {
				return Answer{Err: DNSErrAnswerLimit, StartedAt: started}
			}
			out := make([]netip.Addr, 0, len(ips))
			for a := range ips {
				out = append(out, a)
			}
			sort.Slice(out, func(i, j int) bool { return out[i].Less(out[j]) })
			return Answer{IPs: out, TTL: min(ttl, aTTL), StartedAt: started}
		}
		if len(links) == 0 {
			return Answer{Err: DNSErrNoA, StartedAt: started}
		}
		// The chain left the answer: query the new name (V1 loop).
	}
}

type rr struct {
	name, target string
	typ          uint16
	ttl          uint32
	addr         netip.Addr
}

func (r WireResolver) exchange(ctx context.Context, name string) ([]rr, int, string) {
	dial := r.Dial
	if dial == nil {
		d := &net.Dialer{}
		dial = d.DialContext
	}
	var id [2]byte
	_, _ = rand.Read(id[:])
	q, err := encodeQuery(binary.BigEndian.Uint16(id[:]), name)
	if err != nil {
		return nil, 0, DNSErrPolicy
	}
	var last string = DNSErrTimeout
	for _, srv := range r.Servers {
		if ctx.Err() != nil {
			return nil, 0, DNSErrTimeout
		}
		conn, err := dial(ctx, "udp", srv.String())
		if err != nil {
			last = DNSErrResolver
			continue
		}
		if dl, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(dl)
		}
		if _, err := conn.Write(q); err != nil {
			_ = conn.Close()
			last = DNSErrResolver
			continue
		}
		buf := make([]byte, maxDNSMessage)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() || ctx.Err() != nil {
					last = DNSErrTimeout
				} else {
					last = DNSErrResolver
				}
				break
			}
			msg, rcode, ok, match := decodeResponse(buf[:n], binary.BigEndian.Uint16(id[:]), name)
			if !match {
				continue // not our answer (spoofed or stale id): keep waiting
			}
			_ = conn.Close()
			if !ok {
				return nil, 0, DNSErrInvalidResponse
			}
			return msg, rcode, ""
		}
		_ = conn.Close()
	}
	return nil, 0, last
}

func encodeQuery(id uint16, name string) ([]byte, error) {
	b := make([]byte, 12, 512)
	binary.BigEndian.PutUint16(b[0:], id)
	binary.BigEndian.PutUint16(b[2:], 0x0100) // RD
	binary.BigEndian.PutUint16(b[4:], 1)
	for _, l := range strings.Split(name, ".") {
		if len(l) == 0 || len(l) > 63 {
			return nil, errors.New("label")
		}
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	b = append(b, 0, 0, dnsTypeA, 0, dnsClassIN)
	return b, nil
}

// decodeResponse parses a response. match reports whether it answers our
// query (id, QR, one question equal to ours); ok whether it is well formed.
func decodeResponse(m []byte, id uint16, name string) (out []rr, rcode int, ok, match bool) {
	if len(m) < 12 || binary.BigEndian.Uint16(m) != id || m[2]&0x80 == 0 {
		return nil, 0, false, false
	}
	if m[2]&0x02 != 0 { // TC: a truncated answer is never used
		return nil, 0, false, true
	}
	rcode = int(m[3] & 0x0f)
	qd, an := binary.BigEndian.Uint16(m[4:]), binary.BigEndian.Uint16(m[6:])
	if qd != 1 {
		return nil, 0, false, false
	}
	off := 12
	qname, off, err := readName(m, off)
	if err != nil || off+4 > len(m) || !strings.EqualFold(qname, name) {
		return nil, 0, false, false
	}
	if binary.BigEndian.Uint16(m[off:]) != dnsTypeA || binary.BigEndian.Uint16(m[off+2:]) != dnsClassIN {
		return nil, 0, false, false
	}
	off += 4
	if an > MaxAnswers*2+MaxCNAMEHops {
		return nil, rcode, false, true
	}
	for i := 0; i < int(an); i++ {
		var r rr
		var err error
		if r.name, off, err = readName(m, off); err != nil || off+10 > len(m) {
			return nil, rcode, false, true
		}
		r.name = strings.ToLower(r.name)
		r.typ = binary.BigEndian.Uint16(m[off:])
		class := binary.BigEndian.Uint16(m[off+2:])
		r.ttl = binary.BigEndian.Uint32(m[off+4:])
		if r.ttl > maxTTL {
			r.ttl = 0 // RFC 2181: treat as zero
		}
		rdlen := int(binary.BigEndian.Uint16(m[off+8:]))
		off += 10
		if off+rdlen > len(m) {
			return nil, rcode, false, true
		}
		if class != dnsClassIN {
			off += rdlen
			continue
		}
		switch r.typ {
		case dnsTypeA:
			if rdlen != 4 {
				return nil, rcode, false, true
			}
			r.addr = netip.AddrFrom4([4]byte(m[off : off+4]))
		case dnsTypeCNAME:
			t, _, err := readName(m, off)
			if err != nil {
				return nil, rcode, false, true
			}
			r.target = strings.ToLower(t)
		default:
			off += rdlen
			continue
		}
		off += rdlen
		out = append(out, r)
	}
	return out, rcode, true, true
}

func readName(m []byte, off int) (string, int, error) {
	var labels []string
	end := -1
	jumps := 0
	for {
		if off >= len(m) {
			return "", 0, errors.New("name")
		}
		l := int(m[off])
		switch {
		case l == 0:
			if end < 0 {
				end = off + 1
			}
			return strings.Join(labels, "."), end, nil
		case l&0xc0 == 0xc0:
			if off+1 >= len(m) || jumps > 16 {
				return "", 0, errors.New("name")
			}
			if end < 0 {
				end = off + 2
			}
			off = int(binary.BigEndian.Uint16(m[off:]) & 0x3fff)
			jumps++
		case l&0xc0 != 0:
			return "", 0, errors.New("name")
		default:
			if off+1+l > len(m) {
				return "", 0, errors.New("name")
			}
			labels = append(labels, string(m[off+1:off+1+l]))
			off += 1 + l
			if len(labels) > 127 {
				return "", 0, errors.New("name")
			}
		}
	}
}
