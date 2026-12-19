package syslog

import (
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/notify"
)

// Config is one Workspace's evaluation settings (V1 SYSLOG_* defaults).
type Config struct {
	// Kinds are the evaluated event kinds (nil: DefaultKinds).
	Kinds []string
	// GatewayMACs are the critical gateway MACs (V1 SYSLOG_GATEWAY_MACS).
	GatewayMACs []string
	// UplinkPorts are the gateway's normal uplink ports
	// (SYSLOG_GATEWAY_UPLINK_PORTS).
	UplinkPorts []string
	// FlapWindow / FlapThreshold: an ordinary MAC alerts after Threshold
	// flap messages within Window (SYSLOG_MAC_FLAP_WINDOW_SECONDS 60,
	// SYSLOG_MAC_FLAP_THRESHOLD 3).
	FlapWindow    time.Duration
	FlapThreshold int
}

// Timings shared by every Workspace.
const (
	// Correlation collapses a lower priority event under a higher one on
	// the same port (SYSLOG_CORRELATION_SECONDS 10); loopback and
	// err-disable wait this long before they alert.
	Correlation = 10 * time.Second
	// RecoverStable: a port event recovers once the port came up and no
	// event repeated for this long (SYSLOG_RECOVER_STABLE_SECONDS 120).
	RecoverStable = 120 * time.Second
	// Quiet: an event with no port-up recovery (MAC flap, storm, native
	// VLAN mismatch without a port-up message) recovers after this long
	// with no repeat. Cisco repeats a CDP native VLAN mismatch about once
	// a minute while it lasts.
	Quiet = 180 * time.Second
	// keepRecovered: a recovered event is reported OK this long, so the
	// evaluator sees the recovery before the key disappears.
	keepRecovered = 10 * time.Minute
	// MaxActive bounds the tracked events of the whole process.
	MaxActive = 4096
	// MaxFlapThreshold is the largest FlapThreshold a Workspace may set.
	MaxFlapThreshold = 100
	// MaxMoveKeys bounds the MAC flap histories (MAC and VLAN per device)
	// of the whole process, and MaxMoveStamps the moves kept per history,
	// so a log storm cannot grow memory or the per-message work. A history
	// holds at least MaxFlapThreshold moves, so every allowed threshold
	// can be reached.
	MaxMoveKeys   = 8192
	MaxMoveStamps = 128
)

type active struct {
	ws, host        string
	key             string
	ev              Event
	gateway         bool
	normal, unusual string
	moves           int
	window          time.Duration
	// fromTable: the flap was seen in the forwarding table, not in a log;
	// quiet then follows the table's read period.
	fromTable     bool
	quiet         time.Duration
	started, last time.Time
	recovering    time.Time // port came up (zero: not recovering)
	recovered     time.Time // zero: open
}

type pending struct {
	ws, host string
	ev       Event
	due      time.Time
}

type recent struct {
	priority int
	at       time.Time
}

// Tracker turns parsed events into alert state. It is safe for concurrent
// use.
type Tracker struct {
	mu      sync.Mutex
	configs map[string]Config
	actives map[string]*active   // ws|key
	pending map[string]pending   // ws|host|port
	recent  map[string]recent    // ws|host|port
	moves   map[string]*moveHist // ws|host|mac|vlan
	dropped int64
}

// NewTracker returns an empty tracker.
func NewTracker() *Tracker {
	return &Tracker{configs: map[string]Config{}, actives: map[string]*active{},
		pending: map[string]pending{}, recent: map[string]recent{}, moves: map[string]*moveHist{}}
}

// Configure sets a Workspace's settings (used from the next message).
func (t *Tracker) Configure(ws string, c Config) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.configs[ws] = c
}

// Forget drops everything of a Workspace (deactivated or removed).
func (t *Tracker) Forget(ws string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.configs, ws)
	for k, a := range t.actives {
		if a.ws == ws {
			delete(t.actives, k)
		}
	}
	for k, p := range t.pending {
		if p.ws == ws {
			delete(t.pending, k)
		}
	}
	prefix := ws + "|"
	for k := range t.recent {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			delete(t.recent, k)
		}
	}
	for k := range t.moves {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			delete(t.moves, k)
		}
	}
}

// Dropped counts events not tracked because MaxActive was reached.
func (t *Tracker) Dropped() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dropped
}

func (c Config) enabled(kind string) bool {
	kinds := c.Kinds
	if kinds == nil {
		kinds = DefaultKinds
	}
	for _, k := range kinds {
		if k == kind || k == "all" {
			return true
		}
	}
	return false
}

func (c Config) window() time.Duration {
	if c.FlapWindow <= 0 {
		return 60 * time.Second
	}
	return c.FlapWindow
}

func (c Config) threshold() int {
	if c.FlapThreshold <= 0 {
		return 3
	}
	return c.FlapThreshold
}

func portKey(ws, host, port string) string { return ws + "|" + host + "|" + NormalizeIface(port) }

// Observe evaluates one message of host (the device address) in ws.
func (t *Tracker) Observe(ws, host, text string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.flushLocked(now)
	if ls, ok := ParseLinkState(text); ok {
		if ls.State == "up" {
			t.portUpLocked(ws, host, ls.Port, now)
		} else {
			t.portDownLocked(ws, host, ls.Port)
		}
		return
	}
	ev, ok := ParseEvent(text)
	if !ok {
		return
	}
	cfg := t.configs[ws]
	if !cfg.enabled(ev.Kind) {
		return
	}
	switch ev.Kind {
	case KindMACFlap:
		t.flapLocked(ws, host, ev, cfg, now)
	case KindNativeVLAN:
		t.dropPendingLowerLocked(ws, host, ev.Port, priority(ev.Kind))
		t.fireLocked(ws, host, ev, now, nil)
	case KindLoopback, KindErrDisable:
		if t.recentHigherLocked(ws, host, ev, now) {
			return
		}
		if ev.Kind == KindLoopback {
			t.dropPendingLowerLocked(ws, host, ev.Port, priority(ev.Kind))
		}
		t.queueLocked(ws, host, ev, now.Add(Correlation))
	default:
		t.fireLocked(ws, host, ev, now, nil)
	}
}

// Tick flushes due events and recoveries.
func (t *Tracker) Tick(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.flushLocked(now)
}

func (t *Tracker) recentHigherLocked(ws, host string, ev Event, now time.Time) bool {
	if ev.Port == "" {
		return false
	}
	r, ok := t.recent[portKey(ws, host, ev.Port)]
	return ok && now.Sub(r.at) <= Correlation && r.priority > priority(ev.Kind)
}

func (t *Tracker) dropPendingLowerLocked(ws, host, port string, prio int) {
	k := portKey(ws, host, port)
	if p, ok := t.pending[k]; ok && priority(p.ev.Kind) < prio {
		delete(t.pending, k)
	}
}

func (t *Tracker) queueLocked(ws, host string, ev Event, due time.Time) {
	k := portKey(ws, host, ev.Port)
	if p, ok := t.pending[k]; ok && priority(p.ev.Kind) >= priority(ev.Kind) {
		return
	}
	t.pending[k] = pending{ws: ws, host: host, ev: ev, due: due}
}

// flapLocked is V1 MacFlapTracker.observe: an ordinary MAC alerts after
// the threshold within the window; a gateway MAC moving between its uplink
// and another port alerts at once.
func (t *Tracker) flapLocked(ws, host string, ev Event, cfg Config, now time.Time) {
	mac := NormalizeMAC(ev.MAC)
	win := cfg.window()
	mk := ws + "|" + host + "|" + mac + "|" + ev.VLAN
	h := t.moves[mk]
	if h == nil {
		if len(t.moves) >= MaxMoveKeys {
			t.dropped++
			return
		}
		h = &moveHist{ws: ws}
		t.moves[mk] = h
	}
	kept := h.stamps[:0]
	for _, s := range h.stamps {
		if now.Sub(s) < win {
			kept = append(kept, s)
		}
	}
	kept = append(kept, now)
	if len(kept) > MaxMoveStamps {
		kept = append(kept[:0], kept[len(kept)-MaxMoveStamps:]...)
	}
	h.stamps = kept
	stamps := kept
	uplinks := map[string]bool{}
	for _, p := range cfg.UplinkPorts {
		if n := NormalizeIface(p); n != "" {
			uplinks[n] = true
		}
	}
	var expected, unexpected []string
	for _, p := range []string{ev.PortA, ev.PortB} {
		switch n := NormalizeIface(p); {
		case n == "":
		case uplinks[n]:
			expected = append(expected, p)
		default:
			unexpected = append(unexpected, p)
		}
	}
	gateway := false
	for _, g := range cfg.GatewayMACs {
		if mac != "" && NormalizeMAC(g) == mac {
			gateway = true
		}
	}
	jump := gateway && len(expected) == 1 && len(unexpected) == 1
	if !jump && len(stamps) < cfg.threshold() {
		return
	}
	f := &flapInfo{gateway: gateway, moves: len(stamps), window: win}
	if jump {
		f.normal, f.unusual = expected[0], unexpected[0]
	}
	t.fireLocked(ws, host, ev, now, f)
}

// ObserveTableFlap evaluates a MAC flap seen in host's forwarding table
// (the collector's MACFlap): read after read the MAC moved, so it fires at
// once under the same key as the switch's MACFLAP log, and recovers after
// quiet without a further move (never sooner than Quiet). A gateway MAC
// moving between its uplink and another port is a gateway MAC alert, as
// for the log.
func (t *Tracker) ObserveTableFlap(ws, host, mac, vlan, from, to string, moves int, window, quiet time.Duration, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.flushLocked(now)
	cfg := t.configs[ws]
	if !cfg.enabled(KindMACFlap) {
		return
	}
	ev := Event{Kind: KindMACFlap, MAC: FormatMAC(mac), VLAN: vlan, PortA: from, PortB: to}
	uplinks := map[string]bool{}
	for _, p := range cfg.UplinkPorts {
		if n := NormalizeIface(p); n != "" {
			uplinks[n] = true
		}
	}
	gateway := false
	for _, g := range cfg.GatewayMACs {
		if n := NormalizeMAC(mac); n != "" && NormalizeMAC(g) == n {
			gateway = true
		}
	}
	f := &flapInfo{gateway: gateway, moves: moves, window: window}
	if gateway {
		switch a, b := uplinks[NormalizeIface(from)], uplinks[NormalizeIface(to)]; {
		case a && !b:
			f.normal, f.unusual = from, to
		case b && !a:
			f.normal, f.unusual = to, from
		}
	}
	t.fireLocked(ws, host, ev, now, f)
	if a := t.actives[ws+"|"+eventKey(host, ev, gateway)]; a != nil && a.last.Equal(now) {
		a.fromTable, a.quiet = true, max(quiet, Quiet)
	}
}

// moveHist is one MAC's recent moves, kept for its Workspace's window.
type moveHist struct {
	ws     string
	stamps []time.Time
}

// flapInfo is what the MAC flap evaluation adds to an event.
type flapInfo struct {
	gateway         bool
	normal, unusual string
	moves           int
	window          time.Duration
}

func eventKey(host string, ev Event, gateway bool) string {
	switch {
	case ev.Kind == KindMACFlap && gateway:
		return "network:" + host + "|gateway_mac|" + NormalizeMAC(ev.MAC) + "|" + ev.VLAN
	case ev.Kind == KindMACFlap:
		return "network:" + host + "|mac_flap|" + NormalizeMAC(ev.MAC) + "|" + ev.VLAN
	}
	return "network:" + host + "|" + ev.Kind + "|" + NormalizeIface(ev.Port)
}

func (t *Tracker) fireLocked(ws, host string, ev Event, now time.Time, flap *flapInfo) {
	gateway := flap != nil && flap.gateway
	if ev.Port != "" {
		// A repeat on the port means the problem goes on: no recovery yet.
		norm := NormalizeIface(ev.Port)
		for _, a := range t.actives {
			if a.ws == ws && a.host == host && a.recovered.IsZero() && NormalizeIface(a.ev.Port) == norm {
				a.recovering = time.Time{}
			}
		}
		if p := priority(ev.Kind); p > 0 {
			t.recent[portKey(ws, host, ev.Port)] = recent{priority: p, at: now}
		}
	}
	key := eventKey(host, ev, gateway)
	a, ok := t.actives[ws+"|"+key]
	if !ok || !a.recovered.IsZero() {
		if !ok && len(t.actives) >= MaxActive {
			t.dropped++
			return
		}
		a = &active{ws: ws, host: host, key: key, started: now}
		t.actives[ws+"|"+key] = a
	}
	a.ev, a.last, a.recovering = ev, now, time.Time{}
	a.fromTable, a.quiet = false, 0
	if flap != nil {
		a.gateway, a.normal, a.unusual, a.moves, a.window = flap.gateway, flap.normal, flap.unusual, flap.moves, flap.window
	}
}

func (t *Tracker) portUpLocked(ws, host, port string, now time.Time) {
	k := portKey(ws, host, port)
	delete(t.pending, k)
	norm := NormalizeIface(port)
	for _, a := range t.actives {
		if a.ws == ws && a.host == host && a.recovered.IsZero() && a.recovering.IsZero() &&
			priority(a.ev.Kind) > 0 && NormalizeIface(a.ev.Port) == norm {
			a.recovering = now
		}
	}
}

// portDownLocked: the port went down again, so a recovery wait started by
// an earlier "up" ends; the event stays open.
func (t *Tracker) portDownLocked(ws, host, port string) {
	norm := NormalizeIface(port)
	for _, a := range t.actives {
		if a.ws == ws && a.host == host && a.recovered.IsZero() && NormalizeIface(a.ev.Port) == norm {
			a.recovering = time.Time{}
		}
	}
}

func (t *Tracker) flushLocked(now time.Time) {
	var due []string
	for k, p := range t.pending {
		if !now.Before(p.due) {
			due = append(due, k)
		}
	}
	sort.Strings(due)
	for _, k := range due {
		p := t.pending[k]
		delete(t.pending, k)
		if t.recentHigherLocked(p.ws, p.host, p.ev, now) {
			continue
		}
		t.fireLocked(p.ws, p.host, p.ev, now, nil)
	}
	for k, a := range t.actives {
		switch {
		case !a.recovered.IsZero():
			if now.Sub(a.recovered) >= keepRecovered {
				delete(t.actives, k)
			}
		case !a.recovering.IsZero() && now.Sub(a.recovering) >= RecoverStable:
			a.recovered = now
		case quietRecovery(a.ev.Kind) && now.Sub(a.last) >= max(Quiet, a.quiet):
			a.recovered = now
		}
	}
	for k, r := range t.recent {
		if now.Sub(r.at) > Correlation {
			delete(t.recent, k)
		}
	}
	for k, h := range t.moves {
		if len(h.stamps) == 0 || now.Sub(h.stamps[len(h.stamps)-1]) >= t.configs[h.ws].window() {
			delete(t.moves, k)
		}
	}
}

// quietRecovery: kinds that recover without a port-up message.
func quietRecovery(kind string) bool {
	return kind == KindMACFlap || kind == KindStorm || kind == KindNativeVLAN
}

// Detail keys of network event signals.
const (
	DetailKind       = "kind"
	DetailPort       = "port"
	DetailReason     = "reason"
	DetailLocalVLAN  = "local_vlan"
	DetailPeerDevice = "peer_device"
	DetailPeerPort   = "peer_port"
	DetailPeerVLAN   = "peer_vlan"
	DetailMAC        = "mac"
	DetailVLAN       = "vlan"
	DetailPortA      = "port_a"
	DetailPortB      = "port_b"
	DetailNormal     = "normal_port"
	DetailUnusual    = "abnormal_port"
	DetailMoves      = "moves"
	DetailWindow     = "window_seconds"
	// DetailSource is "mac_table" for a flap seen in the forwarding table.
	DetailSource = "source"
)

func (a *active) class() string {
	switch {
	case a.ev.Kind == KindMACFlap && a.gateway:
		return notify.ClassNetGatewayMAC
	case a.ev.Kind == KindMACFlap:
		return notify.ClassNetMACFlap
	case a.ev.IsBPDU():
		return notify.ClassNetBPDU
	case a.ev.Kind == KindNativeVLAN:
		return notify.ClassNetInterconnect
	case a.ev.Kind == KindErrDisable:
		return notify.ClassNetErrDisable
	case a.ev.Kind == KindLoopback:
		return notify.ClassNetLoopback
	}
	return notify.ClassNetStorm
}

func (a *active) detail() map[string]string {
	d := map[string]string{DetailKind: a.ev.Kind, notify.DetailAddress: a.host}
	put := func(k, v string) {
		if v != "" {
			d[k] = clip(v)
		}
	}
	put(DetailPort, a.ev.Port)
	put(DetailReason, a.ev.Reason)
	put(DetailLocalVLAN, a.ev.LocalVLAN)
	put(DetailPeerDevice, a.ev.PeerDevice)
	put(DetailPeerPort, a.ev.PeerPort)
	put(DetailPeerVLAN, a.ev.PeerVLAN)
	put(DetailMAC, a.ev.MAC)
	put(DetailVLAN, a.ev.VLAN)
	put(DetailPortA, a.ev.PortA)
	put(DetailPortB, a.ev.PortB)
	put(DetailNormal, a.normal)
	put(DetailUnusual, a.unusual)
	if a.moves > 0 {
		d[DetailMoves] = strconv.Itoa(a.moves)
		d[DetailWindow] = strconv.Itoa(int(a.window / time.Second))
	}
	if a.fromTable {
		d[DetailSource] = "mac_table"
	}
	return d
}

func clip(s string) string {
	if len(s) > 96 {
		return s[:96]
	}
	return s
}

// Signals returns ws's network event signals: open events are problems,
// events recovered in the last keepRecovered are OK. name resolves a
// device address to its display name ("" keeps the address).
func (t *Tracker) Signals(ws string, now time.Time, name func(addr string) string) []notify.Signal {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.flushLocked(now)
	var out []notify.Signal
	for _, a := range t.actives {
		if a.ws != ws {
			continue
		}
		st := notify.StatusProblem
		if !a.recovered.IsZero() {
			st = notify.StatusOK
		}
		subject := a.host
		if name != nil {
			if n := name(a.host); n != "" {
				subject = n
			}
		}
		out = append(out, notify.Signal{Key: a.key, Category: notify.CategoryNetwork, Class: a.class(),
			Subject: clip(subject), Status: st, Detail: a.detail()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// PortCheck names an open event whose port a poll can confirm.
type PortCheck struct {
	Host string
	Port string
}

// portShut: kinds whose port stays down until the problem is gone, so the
// port's operational status confirms the recovery a lost "up" log would.
func portShut(kind string) bool {
	return kind == KindErrDisable || kind == KindBPDUGuard || kind == KindLoopback
}

// PortChecks lists, per device and port, the open port-shutting events of
// ws, sorted, for the SNMP recovery check.
func (t *Tracker) PortChecks(ws string) []PortCheck {
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := map[PortCheck]bool{}
	var out []PortCheck
	for _, a := range t.actives {
		if a.ws != ws || !a.recovered.IsZero() || !portShut(a.ev.Kind) || a.ev.Port == "" {
			continue
		}
		c := PortCheck{Host: a.host, Port: a.ev.Port}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		return out[i].Port < out[j].Port
	})
	return out
}

// ObservePortStates applies a complete port-status read of host (ifName ->
// ifOperStatus). An open port-shutting event whose port is up starts the
// same stable wait as an "up" log; a port that is down again cancels it.
// Ports the read does not name are left alone.
func (t *Tracker) ObservePortStates(ws, host string, states map[string]int, now time.Time) {
	byNorm := make(map[string]int, len(states))
	for name, st := range states {
		byNorm[NormalizeIface(name)] = st
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, a := range t.actives {
		if a.ws != ws || a.host != host || !a.recovered.IsZero() || !portShut(a.ev.Kind) {
			continue
		}
		st, ok := byNorm[NormalizeIface(a.ev.Port)]
		switch {
		case !ok:
		case st == 1 && a.recovering.IsZero():
			a.recovering = now
		case st != 1:
			a.recovering = time.Time{}
		}
	}
}

// PortCheckWorkspaces lists, sorted, the Workspaces that have an open
// port-shutting event, so the poll visits only those.
func (t *Tracker) PortCheckWorkspaces() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, a := range t.actives {
		if seen[a.ws] || !a.recovered.IsZero() || !portShut(a.ev.Kind) || a.ev.Port == "" {
			continue
		}
		seen[a.ws] = true
		out = append(out, a.ws)
	}
	sort.Strings(out)
	return out
}
