package syslog

import (
	"fmt"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/notify"
)

// Sample lines in the shape Cisco IOS sends them (addresses are documentation
// examples).
const (
	lineNative  = "<189>1234: Dec 18 10:00:00.000: %CDP-4-NATIVE_VLAN_MISMATCH: Native VLAN mismatch discovered on GigabitEthernet1/0/7 (10), with SW-B GigabitEthernet1/0/9 (20)."
	lineFlap    = "<188>55: Dec 18 10:00:01: %SW_MATM-4-MACFLAP_NOTIF: Host 0011.2233.4455 in vlan 10 is flapping between port Gi1/0/3 and port Gi1/0/48"
	lineErr     = "<187>56: Dec 18 10:00:02: %PM-4-ERR_DISABLE: bpduguard error detected on Gi1/0/5, putting Gi1/0/5 in err-disable state"
	lineErrFlap = "<187>57: %PM-4-ERR_DISABLE: link-flap error detected on Gi1/0/6, putting Gi1/0/6 in err-disable state"
	lineLoop    = "<187>58: %ETHCNTR-3-LOOP_BACK_DETECTED: Keepalive packet loop-back detected on GigabitEthernet1/0/8."
	lineStorm   = "<187>59: %STORM_CONTROL-3-FILTERED: A packet storm was detected on Gi1/0/11. A packet filter action has been applied on the interface."
	lineUp8     = "<189>60: %LINK-3-UPDOWN: Interface GigabitEthernet1/0/8, changed state to up"
	lineUp7     = "<189>61: %LINEPROTO-5-UPDOWN: Line protocol on Interface Gi1/0/7, changed state to up"
)

func TestParseFrame(t *testing.T) {
	f := ParseFrame([]byte("<189>hello\x00world\n"))
	if f.Severity != 5 || f.Text != "hello world" {
		t.Fatalf("got %+v", f)
	}
	if f := ParseFrame([]byte("no priority")); f.Severity != -1 || f.Text != "no priority" {
		t.Fatalf("got %+v", f)
	}
	if f := ParseFrame([]byte("<999>x")); f.Severity != -1 || f.Text != "<999>x" {
		t.Fatalf("bad priority must stay text: %+v", f)
	}
}

func TestParseEventV1Samples(t *testing.T) {
	cases := []struct {
		line string
		want Event
	}{
		{lineNative, Event{Kind: KindNativeVLAN, Port: "GigabitEthernet1/0/7", LocalVLAN: "10", PeerDevice: "SW-B", PeerPort: "GigabitEthernet1/0/9", PeerVLAN: "20"}},
		{lineFlap, Event{Kind: KindMACFlap, MAC: "00:11:22:33:44:55", VLAN: "10", PortA: "Gi1/0/3", PortB: "Gi1/0/48"}},
		{lineErr, Event{Kind: KindErrDisable, Port: "Gi1/0/5", Reason: "bpduguard"}},
		{lineLoop, Event{Kind: KindLoopback, Port: "GigabitEthernet1/0/8"}},
		{lineStorm, Event{Kind: KindStorm, Port: "Gi1/0/11"}},
	}
	for _, c := range cases {
		got, ok := ParseEvent(ParseFrame([]byte(c.line)).Text)
		if !ok || got != c.want {
			t.Errorf("%q: got %+v %v", c.line, got, ok)
		}
	}
	if _, ok := ParseEvent("%SYS-5-CONFIG_I: Configured from console"); ok {
		t.Fatal("ordinary message parsed as an event")
	}
	ls, ok := ParseLinkState(ParseFrame([]byte(lineUp7)).Text)
	if !ok || ls.Port != "Gi1/0/7" || ls.State != "up" {
		t.Fatalf("link state: %+v %v", ls, ok)
	}
	if NormalizeIface("GigabitEthernet1/0/7") != NormalizeIface("Gi1/0/7") || NormalizeIface("Port-channel1") != "po1" {
		t.Fatal("interface names must compare equal")
	}
	if e, _ := ParseEvent(lineErr); !e.IsBPDU() {
		t.Fatal("bpduguard err-disable is a BPDU event")
	}
}

type clock struct{ now time.Time }

func (c *clock) add(d time.Duration) time.Time { c.now = c.now.Add(d); return c.now }

func byKey(sigs []notify.Signal) map[string]notify.Signal {
	m := map[string]notify.Signal{}
	for _, s := range sigs {
		m[s.Key] = s
	}
	return m
}

const ws, host = "ws1", "192.0.2.10"

func observe(tr *Tracker, line string, now time.Time) {
	tr.Observe(ws, host, ParseFrame([]byte(line)).Text, now)
}

func TestNativeVLANFiresAtOnceAndRecoversOnPortUp(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineNative, c.now)
	sigs := byKey(tr.Signals(ws, c.now, func(string) string { return "SW-A" }))
	s, ok := sigs["network:192.0.2.10|native_vlan_mismatch|gi1/0/7"]
	if !ok || s.Status != notify.StatusProblem || s.Class != notify.ClassNetInterconnect || s.Subject != "SW-A" ||
		s.Category != notify.CategoryNetwork || s.Detail["peer_device"] != "SW-B" || s.Detail["address"] != host {
		t.Fatalf("got %+v", sigs)
	}
	observe(tr, lineUp7, c.add(5*time.Second))
	if s := byKey(tr.Signals(ws, c.add(RecoverStable-time.Second), nil))[s.Key]; s.Status != notify.StatusProblem {
		t.Fatal("recovered before the stable period")
	}
	if s := byKey(tr.Signals(ws, c.add(2*time.Second), nil))[s.Key]; s.Status != notify.StatusOK {
		t.Fatalf("not recovered: %+v", s)
	}
	if got := tr.Signals("other", c.now, nil); len(got) != 0 {
		t.Fatal("another workspace sees the event")
	}
}

func TestRepeatCancelsRecovery(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineNative, c.now)
	observe(tr, lineUp7, c.add(time.Second))
	observe(tr, lineNative, c.add(60*time.Second))
	s := byKey(tr.Signals(ws, c.add(90*time.Second), nil))["network:192.0.2.10|native_vlan_mismatch|gi1/0/7"]
	if s.Status != notify.StatusProblem {
		t.Fatal("a repeat must restart the recovery")
	}
}

func TestErrDisableWaitsForCorrelationAndHigherPriorityWins(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineErrFlap, c.now)
	if len(tr.Signals(ws, c.add(Correlation-time.Second), nil)) != 0 {
		t.Fatal("err-disable must wait for the correlation window")
	}
	if s := tr.Signals(ws, c.add(time.Second), nil); len(s) != 1 || s[0].Class != notify.ClassNetErrDisable || s[0].Detail["reason"] != "link-flap" {
		t.Fatalf("got %+v", s)
	}

	// A loopback on port 8 followed by a native VLAN mismatch on the same
	// port: the pending loopback is dropped (V1 priority 3 > 2).
	tr = NewTracker()
	observe(tr, lineLoop, c.now)
	observe(tr, "%CDP-4-NATIVE_VLAN_MISMATCH: Native VLAN mismatch discovered on Gi1/0/8 (10), with SW-B Gi1/0/2 (20).", c.add(2*time.Second))
	// An err-disable on the same port right after is suppressed too.
	observe(tr, "%PM-4-ERR_DISABLE: loopback error detected on Gi1/0/8, putting Gi1/0/8 in err-disable state", c.add(time.Second))
	sigs := tr.Signals(ws, c.add(Correlation+time.Second), nil)
	if len(sigs) != 1 || sigs[0].Class != notify.ClassNetInterconnect {
		t.Fatalf("lower priority events not suppressed: %+v", sigs)
	}
	// Outside the window the err-disable is a separate event.
	observe(tr, "%PM-4-ERR_DISABLE: loopback error detected on Gi1/0/8, putting Gi1/0/8 in err-disable state", c.add(time.Second))
	if sigs := tr.Signals(ws, c.add(Correlation), nil); len(sigs) != 2 {
		t.Fatalf("got %+v", sigs)
	}
}

func TestBPDUAndLoopbackClasses(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineErr, c.now)
	observe(tr, lineLoop, c.now)
	sigs := tr.Signals(ws, c.add(Correlation), nil)
	classes := map[string]bool{}
	for _, s := range sigs {
		classes[s.Class] = true
	}
	if !classes[notify.ClassNetBPDU] || !classes[notify.ClassNetLoopback] {
		t.Fatalf("got %+v", sigs)
	}
	// Port 8 comes up: only the loopback recovers.
	observe(tr, lineUp8, c.add(time.Second))
	for _, s := range tr.Signals(ws, c.add(RecoverStable), nil) {
		want := notify.StatusProblem
		if s.Class == notify.ClassNetLoopback {
			want = notify.StatusOK
		}
		if s.Status != want {
			t.Errorf("%s: %s", s.Class, s.Status)
		}
	}
}

func TestStormOffByDefault(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineStorm, c.now)
	if len(tr.Signals(ws, c.now, nil)) != 0 {
		t.Fatal("storm control is off by default (V1)")
	}
	tr.Configure(ws, Config{Kinds: []string{KindStorm}})
	observe(tr, lineStorm, c.now)
	observe(tr, lineNative, c.now)
	sigs := tr.Signals(ws, c.now, nil)
	if len(sigs) != 1 || sigs[0].Class != notify.ClassNetStorm {
		t.Fatalf("got %+v", sigs)
	}
	if s := tr.Signals(ws, c.add(Quiet), nil); s[0].Status != notify.StatusOK {
		t.Fatal("storm recovers after the quiet period")
	}
}

func TestMACFlapThresholdAndGateway(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineFlap, c.now)
	observe(tr, lineFlap, c.add(10*time.Second))
	if len(tr.Signals(ws, c.now, nil)) != 0 {
		t.Fatal("ordinary MAC alerts only at the threshold")
	}
	observe(tr, lineFlap, c.add(10*time.Second))
	sigs := tr.Signals(ws, c.now, nil)
	if len(sigs) != 1 || sigs[0].Class != notify.ClassNetMACFlap || sigs[0].Detail["moves"] != "3" || sigs[0].Detail["window_seconds"] != "60" {
		t.Fatalf("got %+v", sigs)
	}
	if s := tr.Signals(ws, c.add(Quiet), nil); s[0].Status != notify.StatusOK {
		t.Fatal("flap recovers after the quiet period")
	}

	// Moves spread over more than the window never reach the threshold.
	tr = NewTracker()
	for range 5 {
		observe(tr, lineFlap, c.add(61*time.Second))
	}
	if len(tr.Signals(ws, c.now, nil)) != 0 {
		t.Fatal("moves outside the window must not count")
	}

	// A gateway MAC jumping from its uplink to another port alerts at once.
	tr = NewTracker()
	tr.Configure(ws, Config{GatewayMACs: []string{"00:11:22:33:44:55"}, UplinkPorts: []string{"GigabitEthernet1/0/48"}})
	observe(tr, lineFlap, c.now)
	sigs = tr.Signals(ws, c.now, nil)
	if len(sigs) != 1 || sigs[0].Class != notify.ClassNetGatewayMAC || sigs[0].Detail["normal_port"] != "Gi1/0/48" || sigs[0].Detail["abnormal_port"] != "Gi1/0/3" {
		t.Fatalf("got %+v", sigs)
	}
}

func TestForgetAndBound(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineNative, c.now)
	tr.Forget(ws)
	if len(tr.Signals(ws, c.now, nil)) != 0 {
		t.Fatal("forgotten workspace still has events")
	}
	for i := range MaxActive + 5 {
		tr.Observe(ws, host, "%CDP-4-NATIVE_VLAN_MISMATCH: Native VLAN mismatch discovered on Gi1/0/"+itoa(i)+" (10), with SW-B Gi1/0/2 (20).", c.now)
	}
	if tr.Dropped() != 5 || len(tr.Signals(ws, c.now, nil)) != MaxActive {
		t.Fatalf("dropped %d", tr.Dropped())
	}
}

func TestRecoveredEventIsKeptThenDropped(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineStorm, c.now) // off: ignored
	tr.Configure(ws, Config{Kinds: []string{KindMACFlap}, FlapThreshold: 1})
	observe(tr, lineFlap, c.now)
	if s := tr.Signals(ws, c.add(Quiet), nil); len(s) != 1 || s[0].Status != notify.StatusOK {
		t.Fatalf("got %+v", s)
	}
	if s := tr.Signals(ws, c.add(keepRecovered), nil); len(s) != 0 {
		t.Fatalf("recovered event kept forever: %+v", s)
	}
	// A new flap after recovery is a new episode.
	observe(tr, lineFlap, c.add(time.Second))
	if s := tr.Signals(ws, c.now, nil); len(s) != 1 || s[0].Status != notify.StatusProblem {
		t.Fatalf("got %+v", s)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// A Workspace's long flap window keeps the history: three moves 11 minutes
// apart inside a one-hour window still alert.
func TestFlapHistoryFollowsTheWorkspaceWindow(t *testing.T) {
	tr := NewTracker()
	tr.Configure(ws, Config{FlapWindow: time.Hour, FlapThreshold: 3})
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineFlap, c.now)
	observe(tr, lineFlap, c.add(11*time.Minute))
	if len(tr.Signals(ws, c.now, nil)) != 0 {
		t.Fatal("two moves are below the threshold")
	}
	observe(tr, lineFlap, c.add(11*time.Minute))
	if s := tr.Signals(ws, c.now, nil); len(s) != 1 || s[0].Class != notify.ClassNetMACFlap {
		t.Fatalf("the third move inside the window must alert, got %+v", s)
	}
}

// A log storm cannot grow the flap histories past their bounds.
func TestFlapHistoryIsBounded(t *testing.T) {
	tr := NewTracker()
	tr.Configure(ws, Config{FlapWindow: time.Hour, FlapThreshold: 1000})
	c := &clock{time.Unix(1_800_000_000, 0)}
	for i := 0; i < MaxMoveStamps+10; i++ {
		observe(tr, lineFlap, c.add(time.Second))
	}
	for _, h := range tr.moves {
		if len(h.stamps) != MaxMoveStamps {
			t.Fatalf("history keeps %d moves", len(h.stamps))
		}
	}
	for i := 0; i < MaxMoveKeys+5; i++ {
		mac := fmt.Sprintf("%04x.%04x.%04x", i>>16, i&0xffff, 7)
		observe(tr, "%SW_MATM-4-MACFLAP_NOTIF: Host "+mac+" in vlan 10 is flapping between port Gi1/0/3 and port Gi1/0/4", c.now)
	}
	if len(tr.moves) != MaxMoveKeys || tr.Dropped() == 0 {
		t.Fatalf("histories = %d dropped = %d", len(tr.moves), tr.Dropped())
	}
}

// A port that goes down again after an "up" log cancels the recovery wait.
func TestPortDownLogCancelsRecovery(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineLoop, c.now)
	tr.Signals(ws, c.add(Correlation), nil)
	observe(tr, lineUp8, c.add(time.Second))
	observe(tr, "<187>62: %LINK-3-UPDOWN: Interface GigabitEthernet1/0/8, changed state to down", c.add(10*time.Second))
	for _, s := range tr.Signals(ws, c.add(2*RecoverStable), nil) {
		if s.Status != notify.StatusProblem {
			t.Fatal("a port that went down again recovered")
		}
	}
}

func TestPortCheckConfirmsRecoveryWithoutAnUpLog(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineLoop, c.now)
	observe(tr, lineNative, c.now)
	sigs := tr.Signals(ws, c.add(Correlation), nil)
	if len(sigs) != 2 {
		t.Fatalf("want loopback and native VLAN open, got %+v", sigs)
	}
	checks := tr.PortChecks(ws)
	if len(checks) != 1 || checks[0] != (PortCheck{Host: host, Port: "GigabitEthernet1/0/8"}) {
		t.Fatalf("only the port-shutting event is checked, got %+v", checks)
	}
	if len(tr.PortChecks("other")) != 0 {
		t.Fatal("another workspace sees the check")
	}
	loopKey := ""
	for _, s := range sigs {
		if s.Class == notify.ClassNetLoopback {
			loopKey = s.Key
		}
	}

	// A port the read does not name is left alone; a port that is up
	// starts the stable wait; down again cancels it.
	tr.ObservePortStates(ws, host, map[string]int{"Gi1/0/9": 1}, c.now)
	tr.ObservePortStates(ws, host, map[string]int{"Gi1/0/8": 1, "Gi1/0/7": 1}, c.add(time.Second))
	tr.ObservePortStates(ws, host, map[string]int{"Gi1/0/8": 2}, c.add(30*time.Second))
	if s := byKey(tr.Signals(ws, c.add(RecoverStable), nil))[loopKey]; s.Status != notify.StatusProblem {
		t.Fatal("a port that went down again must not recover")
	}

	tr.ObservePortStates(ws, host, map[string]int{"GigabitEthernet1/0/8": 1}, c.add(time.Second))
	tr.ObservePortStates(ws, host, map[string]int{"GigabitEthernet1/0/8": 1}, c.add(30*time.Second))
	if s := byKey(tr.Signals(ws, c.add(RecoverStable-31*time.Second), nil))[loopKey]; s.Status != notify.StatusProblem {
		t.Fatal("a later up read must not restart or shorten the wait")
	}
	sigs = tr.Signals(ws, c.add(2*time.Second), nil)
	m := byKey(sigs)
	if m[loopKey].Status != notify.StatusOK {
		t.Fatalf("up port did not recover the loopback: %+v", m[loopKey])
	}
	if len(tr.PortChecks(ws)) != 0 {
		t.Fatal("a recovered event is no longer checked")
	}
}

func TestPortCheckIgnoresAnotherDevice(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	observe(tr, lineLoop, c.now)
	tr.Signals(ws, c.add(Correlation), nil)
	tr.ObservePortStates(ws, "192.0.2.99", map[string]int{"Gi1/0/8": 1}, c.now)
	for _, s := range tr.Signals(ws, c.add(2*RecoverStable), nil) {
		if s.Status != notify.StatusProblem {
			t.Fatal("another device's port read recovered the event")
		}
	}
}

// The largest allowed flap threshold still alerts: the history keeps enough
// moves to reach it.
func TestFlapHistoryReachesTheLargestThreshold(t *testing.T) {
	if MaxMoveStamps < MaxFlapThreshold {
		t.Fatalf("history keeps %d moves, threshold may be %d", MaxMoveStamps, MaxFlapThreshold)
	}
	tr := NewTracker()
	tr.Configure(ws, Config{FlapWindow: time.Hour, FlapThreshold: MaxFlapThreshold})
	c := &clock{time.Unix(1_800_000_000, 0)}
	for i := 0; i < MaxFlapThreshold; i++ {
		observe(tr, lineFlap, c.add(10*time.Millisecond))
	}
	s := tr.Signals(ws, c.add(Correlation), nil)
	if len(s) != 1 || s[0].Class != notify.ClassNetMACFlap {
		t.Fatalf("signals = %+v", s)
	}
}

// A flap seen in the forwarding table fires at once under the log's key,
// says where it came from, waits its own quiet time before recovering,
// and a gateway MAC leaving its uplink is a gateway alert. A disabled kind
// is ignored.
func TestTableFlap(t *testing.T) {
	tr := NewTracker()
	c := &clock{time.Unix(1_800_000_000, 0)}
	tr.ObserveTableFlap(ws, host, "00:11:22:33:44:55", "10", "Gi1/0/3", "Gi1/0/48", 3, 30*time.Second, 15*time.Minute, c.now)
	sigs := tr.Signals(ws, c.now, nil)
	if len(sigs) != 1 || sigs[0].Class != notify.ClassNetMACFlap || sigs[0].Detail["source"] != "mac_table" ||
		sigs[0].Detail["moves"] != "3" || sigs[0].Detail["window_seconds"] != "30" || sigs[0].Detail["port_a"] != "Gi1/0/3" {
		t.Fatalf("table flap: %+v", sigs)
	}
	// The same MAC in a log is the same alert, not a second one.
	tr.Observe(ws, host, lineFlap, c.now)
	tr.Observe(ws, host, lineFlap, c.now)
	tr.Observe(ws, host, lineFlap, c.now)
	if s := tr.Signals(ws, c.now, nil); len(s) != 1 || s[0].Detail["source"] != "" {
		t.Fatalf("log and table: %+v", s)
	}
	// Table only: no recovery after Quiet, only after its own quiet time.
	tr = NewTracker()
	tr.ObserveTableFlap(ws, host, "00:11:22:33:44:55", "10", "Gi1/0/3", "Gi1/0/48", 3, 15*time.Minute, 15*time.Minute, c.now)
	if s := tr.Signals(ws, c.add(Quiet), nil); s[0].Status != notify.StatusProblem {
		t.Fatal("a table flap recovered before its quiet time")
	}
	if s := tr.Signals(ws, c.add(15*time.Minute), nil); s[0].Status != notify.StatusOK {
		t.Fatal("a table flap did not recover after its quiet time")
	}
	// Gateway MAC from its uplink to another port.
	tr = NewTracker()
	tr.Configure(ws, Config{GatewayMACs: []string{"0011.2233.4455"}, UplinkPorts: []string{"GigabitEthernet1/0/48"}})
	tr.ObserveTableFlap(ws, host, "00:11:22:33:44:55", "10", "Gi1/0/48", "Gi1/0/3", 3, 30*time.Second, 3*time.Minute, c.now)
	if s := tr.Signals(ws, c.now, nil); len(s) != 1 || s[0].Class != notify.ClassNetGatewayMAC || s[0].Detail["normal_port"] != "Gi1/0/48" || s[0].Detail["abnormal_port"] != "Gi1/0/3" {
		t.Fatalf("gateway: %+v", s)
	}
	// MAC flaps turned off for the Workspace.
	tr = NewTracker()
	tr.Configure(ws, Config{Kinds: []string{KindErrDisable}})
	tr.ObserveTableFlap(ws, host, "00:11:22:33:44:55", "10", "Gi1/0/3", "Gi1/0/48", 3, 30*time.Second, 3*time.Minute, c.now)
	if len(tr.Signals(ws, c.now, nil)) != 0 {
		t.Fatal("a disabled kind alerted")
	}
}
