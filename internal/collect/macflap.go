package collect

import (
	"strconv"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	snmp "github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
)

// MAC flapping seen in the forwarding table (the second source beside the
// switch's own MACFLAP log, so a lost UDP log does not hide a loop). A MAC
// whose port changed in fdbFlapStreak consecutive reads of one switch is
// reported: a loop moves it at every read, while a phone moved to another
// seat or a client roaming between APs moves once and then stays.
const (
	fdbFlapStreak = 3
	// MaxFlapMACs bounds the MACs whose moves are followed per process.
	MaxFlapMACs = 8192
)

// MACFlap is one MAC moving between ports of one switch read after read.
type MACFlap struct {
	MAC, VLAN    string
	PortA, PortB string // the last move: from, to
	Moves        int    // consecutive reads with a move
	Window       time.Duration
	// Quiet is how long without a further move before the flap counts as
	// over: a few reads, never less than the log rule's quiet time.
	Quiet time.Duration
}

// MACFlapSink receives the flaps of ws's switch host (the syslog tracker).
type MACFlapSink func(ws, host string, f MACFlap, at time.Time)

// SetMACFlapSink installs the receiver of forwarding-table flaps (before
// Apply).
func (e *Engine) SetMACFlapSink(s MACFlapSink) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.macFlap = s
}

type fdbMacKey struct {
	mac string
	fdb int
}

// fdbPorts is the last forwarding table of one switch: where each MAC was,
// for the device and boot epoch it was read in.
type fdbPorts struct {
	device, epoch string
	at            time.Time
	where         map[fdbMacKey]int
}

// fdbStreak is one MAC's run of consecutive reads with a move.
type fdbStreak struct {
	moves    int
	first    time.Time
	from, to int
	lastRead time.Time
}

// rememberIfNames keeps the interface names of an inventory read, so a
// flap names its ports as the switch's log would.
func (e *Engine) rememberIfNames(ws, address string, r snmp.Report) {
	sec, ok := r.Sections[snmp.CapIfMIB]
	if !ok || !sec.Usable() || len(r.Interfaces) == 0 {
		return
	}
	names := make(map[int]string, len(r.Interfaces))
	for _, itf := range r.Interfaces {
		if itf.Name != "" {
			names[itf.IfIndex] = itf.Name
		}
	}
	e.mu.Lock()
	e.ifNames[ws+"|"+address] = names
	e.mu.Unlock()
}

func (e *Engine) ifName(key string, ifIndex int) string {
	if n := e.ifNames[key][ifIndex]; n != "" {
		return n
	}
	return "ifIndex " + strconv.Itoa(ifIndex)
}

// trackFDBMoves compares a published forwarding table with the previous
// one of the switch and reports MACs that moved in fdbFlapStreak reads in
// a row. Only confirmed reads of one device and boot epoch are compared;
// a partial read only adds what it saw.
func (e *Engine) trackFDBMoves(ws, address string, attr snmp.FDBAttribution, at time.Time, entries []snmp.FDBEntry, complete bool, period time.Duration) {
	if !attr.Confirmed {
		return
	}
	key := ws + "|" + address
	type report struct {
		host string
		f    MACFlap
	}
	var out []report
	e.mu.Lock()
	sink := e.macFlap
	prev := e.fdbLast[key]
	if prev == nil || prev.device != attr.DeviceID || prev.epoch != attr.Epoch {
		prev = &fdbPorts{device: attr.DeviceID, epoch: attr.Epoch, where: map[fdbMacKey]int{}}
		e.dropStreaksLocked(key)
	}
	if period <= 0 {
		period = DefaultFDBPeriod
	}
	cur := make(map[fdbMacKey]int, len(entries))
	for _, en := range entries {
		mac := identity.NormalizeMAC(en.MAC)
		if mac == "" || en.IfIndex <= 0 {
			continue
		}
		k := fdbMacKey{mac, en.FDBID}
		cur[k] = en.IfIndex
		sk := key + "|" + mac + "|" + strconv.Itoa(en.FDBID)
		was, seen := prev.where[k]
		s := e.fdbStreaks[sk]
		switch {
		case !seen:
		case was == en.IfIndex:
			// Back to staying put: the run ends.
			delete(e.fdbStreaks, sk)
		default:
			if s == nil {
				if len(e.fdbStreaks) >= MaxFlapMACs {
					continue
				}
				s = &fdbStreak{first: prev.at}
				e.fdbStreaks[sk] = s
			}
			s.moves++
			s.from, s.to, s.lastRead = was, en.IfIndex, at
			if s.moves >= fdbFlapStreak && sink != nil {
				vlan := ""
				if en.FDBID > 0 {
					vlan = strconv.Itoa(en.FDBID)
				}
				out = append(out, report{address, MACFlap{MAC: mac, VLAN: vlan,
					PortA: e.ifName(key, was), PortB: e.ifName(key, en.IfIndex), Moves: s.moves,
					Window: at.Sub(s.first), Quiet: max(3*period, 3*time.Minute)}})
			}
		}
	}
	if complete {
		// A MAC gone from the whole table starts over when it comes back,
		// and frees its place.
		prefix := key + "|"
		for sk := range e.fdbStreaks {
			if !strings.HasPrefix(sk, prefix) {
				continue
			}
			rest := sk[len(prefix):]
			i := strings.LastIndexByte(rest, '|')
			fdb, err := strconv.Atoi(rest[i+1:])
			if i < 0 || err != nil {
				delete(e.fdbStreaks, sk)
				continue
			}
			if _, ok := cur[fdbMacKey{rest[:i], fdb}]; !ok {
				delete(e.fdbStreaks, sk)
			}
		}
		prev.where = cur
	} else {
		for k, v := range cur {
			prev.where[k] = v
		}
	}
	prev.at = at
	e.fdbLast[key] = prev
	e.mu.Unlock()
	for _, r := range out {
		sink(ws, r.host, r.f, at)
	}
}

func (e *Engine) dropStreaksLocked(key string) {
	prefix := key + "|"
	for k := range e.fdbStreaks {
		if strings.HasPrefix(k, prefix) {
			delete(e.fdbStreaks, k)
		}
	}
}

// forgetFDBMovesLocked drops what was followed for a switch (target gone or
// FDB capability lost).
func (e *Engine) forgetFDBMovesLocked(key string) {
	delete(e.fdbLast, key)
	delete(e.ifNames, key)
	e.dropStreaksLocked(key)
}
