package collect

import (
	"testing"
	"time"

	snmp "github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
)

func flapEngine() (*Engine, *[]MACFlap) {
	e := &Engine{fdbLast: map[string]*fdbPorts{}, fdbStreaks: map[string]*fdbStreak{}, ifNames: map[string]map[int]string{}}
	got := &[]MACFlap{}
	e.SetMACFlapSink(func(ws, host string, f MACFlap, _ time.Time) {
		if ws != "ev" || host != "10.0.0.2" {
			panic("wrong switch")
		}
		*got = append(*got, f)
	})
	e.ifNames["ev|10.0.0.2"] = map[int]string{3: "Gi1/0/3", 48: "Gi1/0/48"}
	return e, got
}

func fdbRead(ifIndex int, others ...snmp.FDBEntry) []snmp.FDBEntry {
	return append([]snmp.FDBEntry{{MAC: "00:11:22:33:44:55", FDBID: 10, IfIndex: ifIndex}}, others...)
}

// A loop moves the MAC at every read: the third move in a row is a flap,
// named with the switch's port names, the VLAN and the time it took.
func TestTrackFDBMovesReportsAStreak(t *testing.T) {
	e, got := flapEngine()
	attr := snmp.FDBAttribution{DeviceID: "d1", Epoch: "b1", Confirmed: true}
	t0 := time.Unix(1_800_000_000, 0)
	stay := snmp.FDBEntry{MAC: "00:aa:bb:cc:dd:ee", IfIndex: 5}
	for i, port := range []int{3, 48, 3, 48} {
		e.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(time.Duration(i)*15*time.Second), fdbRead(port, stay), true, SeatFDBPeriod)
	}
	if len(*got) != 1 {
		t.Fatalf("reports %+v", *got)
	}
	f := (*got)[0]
	if f.MAC != "00:11:22:33:44:55" || f.VLAN != "10" || f.PortA != "Gi1/0/3" || f.PortB != "Gi1/0/48" || f.Moves != 3 ||
		f.Window != 45*time.Second || f.Quiet != 3*time.Minute {
		t.Fatalf("flap %+v", f)
	}
	// It keeps reporting while it goes on, and a read where it stays put
	// ends the run.
	e.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(60*time.Second), fdbRead(3, stay), true, SeatFDBPeriod)
	e.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(75*time.Second), fdbRead(3, stay), true, SeatFDBPeriod)
	e.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(90*time.Second), fdbRead(48, stay), true, SeatFDBPeriod)
	if len(*got) != 2 || (*got)[1].Moves != 4 {
		t.Fatalf("after the run: %+v", *got)
	}
}

// A phone moved to another seat, or a client roaming between APs, moves
// once or twice and stays: never a flap. A new boot epoch starts over, and
// an unconfirmed read is not compared.
func TestTrackFDBMovesIgnoresSingleMoves(t *testing.T) {
	e, got := flapEngine()
	attr := snmp.FDBAttribution{DeviceID: "d1", Epoch: "b1", Confirmed: true}
	t0 := time.Unix(1_800_000_000, 0)
	for i, port := range []int{3, 48, 48, 3, 3, 48} {
		e.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(time.Duration(i)*time.Minute), fdbRead(port), true, DefaultFDBPeriod)
	}
	if len(*got) != 0 {
		t.Fatalf("roaming reported: %+v", *got)
	}
	// Two moves, then a reboot, then one more: the reboot starts over.
	e2, got2 := flapEngine()
	e2.trackFDBMoves("ev", "10.0.0.2", attr, t0, fdbRead(3), true, DefaultFDBPeriod)
	e2.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(time.Minute), fdbRead(48), true, DefaultFDBPeriod)
	e2.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(2*time.Minute), fdbRead(3), true, DefaultFDBPeriod)
	rebooted := snmp.FDBAttribution{DeviceID: "d1", Epoch: "b2", Confirmed: true}
	e2.trackFDBMoves("ev", "10.0.0.2", rebooted, t0.Add(3*time.Minute), fdbRead(48), true, DefaultFDBPeriod)
	e2.trackFDBMoves("ev", "10.0.0.2", snmp.FDBAttribution{}, t0.Add(4*time.Minute), fdbRead(3), true, DefaultFDBPeriod)
	if len(*got2) != 0 {
		t.Fatalf("across a reboot: %+v", *got2)
	}
	// An unknown port number is named by its ifIndex; the quiet time
	// follows a slow read period.
	e3, got3 := flapEngine()
	for i, port := range []int{7, 8, 7, 8} {
		e3.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(time.Duration(i)*5*time.Minute), fdbRead(port), true, DefaultFDBPeriod)
	}
	if len(*got3) != 1 || (*got3)[0].PortA != "ifIndex 7" || (*got3)[0].Quiet != 15*time.Minute {
		t.Fatalf("slow reads: %+v", *got3)
	}
}

// A partial read adds what it saw and keeps the rest; forgetting a switch
// drops its history.
func TestTrackFDBMovesPartialAndForget(t *testing.T) {
	e, got := flapEngine()
	attr := snmp.FDBAttribution{DeviceID: "d1", Epoch: "b1", Confirmed: true}
	t0 := time.Unix(1_800_000_000, 0)
	other := snmp.FDBEntry{MAC: "00:aa:bb:cc:dd:ee", IfIndex: 5}
	e.trackFDBMoves("ev", "10.0.0.2", attr, t0, fdbRead(3, other), true, SeatFDBPeriod)
	e.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(15*time.Second), []snmp.FDBEntry{other}, false, SeatFDBPeriod)
	if e.fdbLast["ev|10.0.0.2"].where[fdbMacKey{"00:11:22:33:44:55", 10}] != 3 {
		t.Fatal("a partial read dropped an entry it did not see")
	}
	e.mu.Lock()
	e.forgetFDBMovesLocked("ev|10.0.0.2")
	e.mu.Unlock()
	if len(e.fdbLast) != 0 || len(e.ifNames) != 0 || len(*got) != 0 {
		t.Fatal("forget kept the history")
	}
}

// A MAC that left the whole table (or the table was truly empty) starts
// over when it comes back: 3, 48, 3, gone, 48, 3 is not three moves in a row.
func TestTrackFDBMovesGoneStartsOver(t *testing.T) {
	attr := snmp.FDBAttribution{DeviceID: "d1", Epoch: "b1", Confirmed: true}
	t0 := time.Unix(1_800_000_000, 0)
	other := snmp.FDBEntry{MAC: "00:aa:bb:cc:dd:ee", IfIndex: 5}
	for name, gone := range map[string][]snmp.FDBEntry{"left": {other}, "empty": nil} {
		e, got := flapEngine()
		reads := [][]snmp.FDBEntry{fdbRead(3, other), fdbRead(48, other), fdbRead(3, other), gone, fdbRead(48, other), fdbRead(3, other)}
		for i, r := range reads {
			e.trackFDBMoves("ev", "10.0.0.2", attr, t0.Add(time.Duration(i)*15*time.Second), r, true, SeatFDBPeriod)
		}
		if len(*got) != 0 {
			t.Fatalf("%s: %+v", name, *got)
		}
		if len(e.fdbStreaks) != 1 {
			t.Fatalf("%s: streaks %d", name, len(e.fdbStreaks))
		}
	}
}
