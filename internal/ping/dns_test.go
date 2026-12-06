package ping

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRR is one answer record of the controlled test resolver.
type fakeRR struct {
	name   string
	typ    uint16
	ttl    uint32
	a      string // A
	target string // CNAME
}

type fakeReply struct {
	rcode   int
	answers []fakeRR
	tc      bool
	drop    bool // never answer (timeout)
	spoofID bool // first send a reply with another id
	wrongQ  bool // reply to another question
}

// dnsServer is a controlled UDP resolver on loopback: every query is
// answered from a table, nothing reaches a real DNS.
type dnsServer struct {
	conn    net.PacketConn
	table   func(name string) fakeReply
	queries atomic.Int64
}

func newDNSServer(t *testing.T, table func(name string) fakeReply) *dnsServer {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &dnsServer{conn: c, table: table}
	t.Cleanup(func() { _ = c.Close() })
	go s.serve()
	return s
}

func (s *dnsServer) addr() netip.AddrPort {
	return netip.MustParseAddrPort(s.conn.LocalAddr().String())
}

func encName(b []byte, name string) []byte {
	for _, l := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		b = append(b, byte(len(l)))
		b = append(b, l...)
	}
	return append(b, 0)
}

func (s *dnsServer) serve() {
	buf := make([]byte, 1500)
	for {
		n, from, err := s.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		s.queries.Add(1)
		q := append([]byte(nil), buf[:n]...)
		// question name
		off := 12
		var labels []string
		for off < len(q) && q[off] != 0 {
			l := int(q[off])
			labels = append(labels, string(q[off+1:off+1+l]))
			off += 1 + l
		}
		name := strings.Join(labels, ".")
		rep := s.table(name)
		if rep.drop {
			continue
		}
		build := func(id uint16, qname string) []byte {
			m := make([]byte, 12)
			binary.BigEndian.PutUint16(m, id)
			flags := uint16(0x8180) | uint16(rep.rcode)
			if rep.tc {
				flags |= 0x0200
			}
			binary.BigEndian.PutUint16(m[2:], flags)
			binary.BigEndian.PutUint16(m[4:], 1)
			binary.BigEndian.PutUint16(m[6:], uint16(len(rep.answers)))
			m = encName(m, qname)
			m = append(m, 0, 1, 0, 1)
			for _, a := range rep.answers {
				m = encName(m, a.name)
				var hdr [8]byte
				binary.BigEndian.PutUint16(hdr[0:], a.typ)
				binary.BigEndian.PutUint16(hdr[2:], 1)
				binary.BigEndian.PutUint32(hdr[4:], a.ttl)
				m = append(m, hdr[:]...)
				var rd []byte
				if a.typ == dnsTypeA {
					x := netip.MustParseAddr(a.a).As4()
					rd = x[:]
				} else {
					rd = encName(nil, a.target)
				}
				m = binary.BigEndian.AppendUint16(m, uint16(len(rd)))
				m = append(m, rd...)
			}
			return m
		}
		id := binary.BigEndian.Uint16(q)
		if rep.spoofID {
			_, _ = s.conn.WriteTo(build(id+1, name), from)
		}
		qn := name
		if rep.wrongQ {
			qn = "other." + name
		}
		_, _ = s.conn.WriteTo(build(id, qn), from)
	}
}

func a(name, ip string, ttl uint32) fakeRR { return fakeRR{name: name, typ: dnsTypeA, ttl: ttl, a: ip} }
func cname(name, to string, ttl uint32) fakeRR {
	return fakeRR{name: name, typ: dnsTypeCNAME, ttl: ttl, target: to}
}

func TestWireResolverClassifiesEveryOutcome(t *testing.T) {
	many := make([]fakeRR, 0, 70)
	for i := 0; i < 70; i++ {
		many = append(many, a("many.example.com", netip.AddrFrom4([4]byte{198, 51, 100, byte(i + 1)}).String(), 60))
	}
	var chain []fakeRR
	for i := 0; i < 10; i++ {
		chain = append(chain, cname("c"+string(rune('a'+i))+".example.com", "c"+string(rune('a'+i+1))+".example.com", 60))
	}
	srv := newDNSServer(t, func(name string) fakeReply {
		switch name {
		case "ok.example.com":
			return fakeReply{answers: []fakeRR{a(name, "203.0.113.9", 120), a(name, "8.8.4.4", 30)}}
		case "alias.example.com":
			return fakeReply{answers: []fakeRR{cname(name, "edge.example.net", 20)}}
		case "edge.example.net":
			return fakeReply{answers: []fakeRR{a(name, "1.1.1.1", 300)}}
		case "nx.example.com":
			return fakeReply{rcode: 3}
		case "fail.example.com":
			return fakeReply{rcode: 2}
		case "empty.example.com":
			return fakeReply{}
		case "many.example.com":
			return fakeReply{answers: many}
		case "ca.example.com":
			return fakeReply{answers: chain}
		case "loop.example.com":
			return fakeReply{answers: []fakeRR{cname(name, "loop2.example.com", 60), cname("loop2.example.com", name, 60)}}
		case "tc.example.com":
			return fakeReply{tc: true, answers: []fakeRR{a(name, "1.2.3.4", 60)}}
		case "spoof.example.com":
			return fakeReply{spoofID: true, answers: []fakeRR{a(name, "9.9.9.9", 60)}}
		case "wrongq.example.com":
			return fakeReply{wrongQ: true, answers: []fakeRR{a(name, "9.9.9.9", 60)}}
		case "slow.example.com":
			return fakeReply{drop: true}
		}
		return fakeReply{rcode: 3}
	})
	r := WireResolver{Servers: []netip.AddrPort{srv.addr()}}
	ctx := context.Background()
	cases := []struct {
		name, err string
		ips       []string
		ttl       uint32
	}{
		{"ok.example.com", "", []string{"8.8.4.4", "203.0.113.9"}, 30},
		{"alias.example.com", "", []string{"1.1.1.1"}, 20},
		{"nx.example.com", DNSErrNXDomain, nil, 0},
		{"fail.example.com", DNSErrServFail, nil, 0},
		{"empty.example.com", DNSErrNoA, nil, 0},
		{"many.example.com", DNSErrAnswerLimit, nil, 0},
		{"ca.example.com", DNSErrCNAMELimit, nil, 0},
		{"loop.example.com", DNSErrCNAMELimit, nil, 0},
		{"tc.example.com", DNSErrInvalidResponse, nil, 0},
		{"spoof.example.com", "", []string{"9.9.9.9"}, 60},
		{"bad..name", DNSErrPolicy, nil, 0},
		{"printer.local", DNSErrPolicy, nil, 0},
	}
	for _, c := range cases {
		got := r.ResolveA(ctx, c.name)
		if got.Err != c.err {
			t.Errorf("%s: err %q, want %q", c.name, got.Err, c.err)
			continue
		}
		var ips []string
		for _, x := range got.IPs {
			ips = append(ips, x.String())
		}
		if strings.Join(ips, ",") != strings.Join(c.ips, ",") || got.TTL != c.ttl {
			t.Errorf("%s: %v ttl %d, want %v ttl %d", c.name, ips, got.TTL, c.ips, c.ttl)
		}
		if got.StartedAt.IsZero() {
			t.Errorf("%s: no start time", c.name)
		}
	}
	start := time.Now()
	if got := r.ResolveA(ctx, "wrongq.example.com"); got.Err != DNSErrTimeout {
		t.Fatalf("reply to another question must be ignored (timeout), got %+v", got)
	}
	if got := r.ResolveA(ctx, "slow.example.com"); got.Err != DNSErrTimeout {
		t.Fatalf("silent resolver: %+v", got)
	}
	if el := time.Since(start); el > 3*ResolveBudget {
		t.Fatalf("resolution budget not enforced: %v", el)
	}
	if got := (WireResolver{}).ResolveA(ctx, "ok.example.com"); got.Err != DNSErrNoResolver {
		t.Fatalf("no resolver: %+v", got)
	}
}

func TestProbeHostnameV1Rules(t *testing.T) {
	ok := map[string]string{"Example.COM": "example.com", "a-b.example.org.": "a-b.example.org", "bücher.example": "xn--bcher-kva.example"}
	for in, want := range ok {
		if got, err := ProbeHostname(in); err != nil || got != want {
			t.Errorf("%q -> %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "localhost", "single", "1.2.3.4", "-a.example.com", "a-.example.com", "x.local", "a.localhost", "a_b.example.com", strings.Repeat("a", 64) + ".com"} {
		if got, err := ProbeHostname(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}
