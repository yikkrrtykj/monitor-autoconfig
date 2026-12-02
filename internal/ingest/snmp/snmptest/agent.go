// Package snmptest is an isolated SNMP v2c agent for tests and the B1
// performance harness. It answers GET, GETNEXT and GETBULK from a fixed
// OID table over real UDP (gosnmp encodes the responses), and can
// misbehave on purpose: silence, delay, looping or decreasing OIDs,
// oversized responses, error-status. It is never pointed at, and never
// impersonates, a field device.
package snmptest

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gosnmp/gosnmp"
)

// Value is one object instance.
type Value struct {
	Type  gosnmp.Asn1BER
	Value any
}

type entry struct {
	oid []uint32
	key string
	val Value
}

// Mode selects a misbehaviour.
type Mode int

// Misbehaviours.
const (
	Normal     Mode = iota
	Silent          // never answers
	Loop            // GETNEXT/GETBULK answer with the requested OID itself
	Decrease        // GETNEXT/GETBULK answer with a lower OID
	Oversize        // GETBULK answers carry ~60 KB of padding values
	GenErr          // every answer carries error-status genErr(5)
	TooBigOver      // GETBULK with more than TooBigLimit repetitions gets tooBig(1)
)

// Agent serves one table on one UDP socket.
type Agent struct {
	Community string
	mu        sync.RWMutex
	table     []entry
	mode      Mode
	delay     time.Duration
	// TooBigLimit applies to TooBigOver.
	TooBigLimit int
	conn        *net.UDPConn
	requests    atomic.Int64
	done        chan struct{}
}

// Listen starts an agent on addr (e.g. "127.0.0.1:0").
func Listen(addr, community string, table map[string]Value) (*Agent, error) {
	ua, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", ua)
	if err != nil {
		return nil, err
	}
	a := &Agent{Community: community, conn: conn, done: make(chan struct{})}
	a.SetTable(table)
	go a.serve()
	return a, nil
}

// Addr is the listening address.
func (a *Agent) Addr() *net.UDPAddr { return a.conn.LocalAddr().(*net.UDPAddr) }

// Requests is the number of requests received.
func (a *Agent) Requests() int64 { return a.requests.Load() }

// SetTable replaces the served table.
func (a *Agent) SetTable(table map[string]Value) {
	entries := make([]entry, 0, len(table))
	for k, v := range table {
		oid, err := parse(k)
		if err != nil {
			panic(fmt.Sprintf("bad fixture OID %q", k))
		}
		entries = append(entries, entry{oid: oid, key: join(oid), val: v})
	}
	sort.Slice(entries, func(i, j int) bool { return compare(entries[i].oid, entries[j].oid) < 0 })
	a.mu.Lock()
	a.table = entries
	a.mu.Unlock()
}

// SetMode sets the misbehaviour.
func (a *Agent) SetMode(m Mode) { a.mu.Lock(); a.mode = m; a.mu.Unlock() }

// SetDelay delays every answer.
func (a *Agent) SetDelay(d time.Duration) { a.mu.Lock(); a.delay = d; a.mu.Unlock() }

// Close stops the agent.
func (a *Agent) Close() error {
	err := a.conn.Close()
	<-a.done
	return err
}

func (a *Agent) serve() {
	defer close(a.done)
	buf := make([]byte, 65535)
	dec := &gosnmp.GoSNMP{Version: gosnmp.Version2c}
	for {
		n, from, err := a.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		a.requests.Add(1)
		pkt, err := dec.SnmpDecodePacket(append([]byte(nil), buf[:n]...))
		if err != nil || pkt.Version != gosnmp.Version2c || pkt.Community != a.Community {
			continue // wrong community: silence, as real agents do
		}
		a.mu.RLock()
		mode, delay := a.mode, a.delay
		a.mu.RUnlock()
		if mode == Silent {
			continue
		}
		resp := a.answer(pkt, mode)
		out, err := resp.MarshalMsg()
		if err != nil {
			continue
		}
		if delay > 0 {
			go func() {
				time.Sleep(delay)
				_, _ = a.conn.WriteToUDP(out, from)
			}()
			continue
		}
		_, _ = a.conn.WriteToUDP(out, from)
	}
}

func (a *Agent) answer(req *gosnmp.SnmpPacket, mode Mode) *gosnmp.SnmpPacket {
	resp := &gosnmp.SnmpPacket{Version: gosnmp.Version2c, Community: a.Community, PDUType: gosnmp.GetResponse,
		RequestID: req.RequestID}
	if mode == GenErr {
		resp.Error, resp.ErrorIndex = gosnmp.GenErr, 1
		resp.Variables = req.Variables
		return resp
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	switch req.PDUType {
	case gosnmp.GetRequest:
		for _, v := range req.Variables {
			oid, _ := parse(v.Name)
			resp.Variables = append(resp.Variables, a.get(oid))
		}
	case gosnmp.GetNextRequest:
		for _, v := range req.Variables {
			oid, _ := parse(v.Name)
			resp.Variables = append(resp.Variables, a.next(oid, mode))
		}
	case gosnmp.GetBulkRequest:
		// In a GETBULK PDU the error-status and error-index fields carry
		// non-repeaters and max-repetitions.
		reps := int(req.ErrorIndex)
		if reps <= 0 {
			reps = 1
		}
		if mode == TooBigOver && reps > a.TooBigLimit {
			resp.Error = gosnmp.TooBig
			return resp
		}
		for _, v := range req.Variables {
			cur, _ := parse(v.Name)
			for i := 0; i < reps; i++ {
				pdu := a.next(cur, mode)
				if mode == Oversize && pdu.Type == gosnmp.OctetString {
					pdu.Value = make([]byte, 60000/reps)
				}
				resp.Variables = append(resp.Variables, pdu)
				if pdu.Type == gosnmp.EndOfMibView {
					break
				}
				cur, _ = parse(pdu.Name)
			}
		}
	}
	return resp
}

func (a *Agent) get(oid []uint32) gosnmp.SnmpPDU {
	i := sort.Search(len(a.table), func(i int) bool { return compare(a.table[i].oid, oid) >= 0 })
	if i < len(a.table) && compare(a.table[i].oid, oid) == 0 {
		return pdu(a.table[i])
	}
	return gosnmp.SnmpPDU{Name: "." + join(oid), Type: gosnmp.NoSuchObject}
}

func (a *Agent) next(oid []uint32, mode Mode) gosnmp.SnmpPDU {
	switch mode {
	case Loop:
		if len(oid) > 0 {
			i := sort.Search(len(a.table), func(i int) bool { return compare(a.table[i].oid, oid) > 0 })
			if i < len(a.table) && i > 0 && compare(a.table[i-1].oid, oid) == 0 {
				return pdu(a.table[i-1])
			}
		}
	case Decrease:
		i := sort.Search(len(a.table), func(i int) bool { return compare(a.table[i].oid, oid) > 0 })
		if i >= 2 {
			return pdu(a.table[i-2])
		}
	}
	i := sort.Search(len(a.table), func(i int) bool { return compare(a.table[i].oid, oid) > 0 })
	if i < len(a.table) {
		return pdu(a.table[i])
	}
	return gosnmp.SnmpPDU{Name: "." + join(oid), Type: gosnmp.EndOfMibView}
}

func pdu(e entry) gosnmp.SnmpPDU {
	return gosnmp.SnmpPDU{Name: "." + e.key, Type: e.val.Type, Value: e.val.Value}
}

func parse(s string) ([]uint32, error) {
	s = strings.TrimPrefix(s, ".")
	parts := strings.Split(s, ".")
	out := make([]uint32, len(parts))
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 32)
		if err != nil {
			return nil, err
		}
		out[i] = uint32(n)
	}
	return out, nil
}

func join(o []uint32) string {
	parts := make([]string, len(o))
	for i, v := range o {
		parts[i] = strconv.FormatUint(uint64(v), 10)
	}
	return strings.Join(parts, ".")
}

func compare(a, b []uint32) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return len(a) - len(b)
}

// ParseSnmprec reads the snmpsim .snmprec format ("oid|type|value"), the
// format the isolated snmpsim agent serves too. Supported tags: 2 integer,
// 4 octets, 4x hex octets, 6 OID, 64 IP address, 65 counter32, 66 gauge32,
// 67 time ticks, 70 counter64.
func ParseSnmprec(r io.Reader) (map[string]Value, error) {
	out := map[string]Value{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		parts := strings.SplitN(text, "|", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("line %d: want oid|type|value", line)
		}
		v, err := value(parts[1], parts[2])
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		if _, err := parse(parts[0]); err != nil {
			return nil, fmt.Errorf("line %d: bad OID", line)
		}
		out[strings.TrimPrefix(parts[0], ".")] = v
	}
	return out, sc.Err()
}

func value(tag, raw string) (Value, error) {
	switch tag {
	case "2":
		n, err := strconv.Atoi(raw)
		return Value{gosnmp.Integer, n}, err
	case "4":
		return Value{gosnmp.OctetString, []byte(raw)}, nil
	case "4x":
		b, err := hex.DecodeString(raw)
		return Value{gosnmp.OctetString, b}, err
	case "6":
		return Value{gosnmp.ObjectIdentifier, "." + strings.TrimPrefix(raw, ".")}, nil
	case "64":
		return Value{gosnmp.IPAddress, raw}, nil
	case "65", "66", "67":
		n, err := strconv.ParseUint(raw, 10, 32)
		t := map[string]gosnmp.Asn1BER{"65": gosnmp.Counter32, "66": gosnmp.Gauge32, "67": gosnmp.TimeTicks}[tag]
		if tag == "67" {
			return Value{t, uint32(n)}, err
		}
		return Value{t, uint(n)}, err
	case "70":
		n, err := strconv.ParseUint(raw, 10, 64)
		return Value{gosnmp.Counter64, n}, err
	}
	return Value{}, fmt.Errorf("unsupported type tag %q", tag)
}

// ParseWalk reads net-snmp snmpwalk text output ("OID = TYPE: value"), the
// form of the de-identified V1 Cisco fixtures. Supported types: STRING,
// INTEGER (with or without enum label), Hex-STRING, OID, Timeticks,
// Counter32, Counter64, Gauge32, IpAddress.
func ParseWalk(text string) (map[string]Value, error) {
	out := map[string]Value{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		oid, rest, ok := strings.Cut(line, " = ")
		if !ok {
			return nil, fmt.Errorf("bad walk line %q", line)
		}
		typ, val, _ := strings.Cut(rest, ": ")
		key := strings.TrimPrefix(oid, ".")
		if _, err := parse(key); err != nil {
			return nil, fmt.Errorf("bad OID in %q", line)
		}
		var v Value
		var err error
		switch typ {
		case "STRING":
			v = Value{gosnmp.OctetString, []byte(strings.Trim(val, `"`))}
		case "INTEGER":
			if i := strings.Index(val, "("); i >= 0 && strings.HasSuffix(val, ")") {
				val = val[i+1 : len(val)-1]
			}
			var n int
			n, err = strconv.Atoi(val)
			v = Value{gosnmp.Integer, n}
		case "Hex-STRING":
			var b []byte
			b, err = hex.DecodeString(strings.ReplaceAll(val, " ", ""))
			v = Value{gosnmp.OctetString, b}
		case "OID":
			v = Value{gosnmp.ObjectIdentifier, "." + strings.TrimPrefix(val, ".")}
		case "Timeticks":
			if i := strings.Index(val, "("); i >= 0 {
				val = val[i+1 : strings.Index(val, ")")]
			}
			var n uint64
			n, err = strconv.ParseUint(val, 10, 32)
			v = Value{gosnmp.TimeTicks, uint32(n)}
		case "Counter32", "Gauge32":
			var n uint64
			n, err = strconv.ParseUint(val, 10, 32)
			v = Value{map[string]gosnmp.Asn1BER{"Counter32": gosnmp.Counter32, "Gauge32": gosnmp.Gauge32}[typ], uint(n)}
		case "Counter64":
			var n uint64
			n, err = strconv.ParseUint(val, 10, 64)
			v = Value{gosnmp.Counter64, n}
		case "IpAddress":
			v = Value{gosnmp.IPAddress, val}
		default:
			return nil, fmt.Errorf("unsupported walk type %q", typ)
		}
		if err != nil {
			return nil, fmt.Errorf("bad value in %q", line)
		}
		out[key] = v
	}
	return out, nil
}
