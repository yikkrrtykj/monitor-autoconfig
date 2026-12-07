// Package live composes the unified per-Workspace snapshot (B3-7) from the
// immutable views each domain publishes, and feeds the SSE stream (B3-8).
//
// Composition never performs business I/O: it only reads the published
// pointers of the domains and never extends a domain's validity. Each
// domain keeps its own version and configuration generation; the unified
// sequence moves when any of them (or availability) changes, and each
// change appends an event to a bounded per-Workspace ring.
package live

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Domains of the unified snapshot.
const (
	DomainInventory  = "inventory"
	DomainInfra      = "infra"
	DomainPing       = "ping"
	DomainPlayers    = "players"
	DomainTournament = "tournament"
	// DomainEventWAN is the event screen's WAN panel (Kiosk-safe
	// projection of the infra WAN domain; V2.0-D F01).
	DomainEventWAN = "event_wan"
	DomainTopology = "topology"
	DomainHealth   = "system_health"
)

// AllDomains in a fixed order.
var AllDomains = []string{DomainInventory, DomainInfra, DomainPing, DomainPlayers, DomainTournament, DomainEventWAN, DomainTopology, DomainHealth}

// State is one domain's published view as a source hands it over. Bodies
// are immutable; Redacted is the body for readers without identity values.
type State struct {
	Version          int64
	ConfigGeneration int64
	ComputedAt       string
	ValidUntil       time.Time
	Full, Redacted   json.RawMessage
}

// Source returns the current published state of a domain (no I/O).
type Source func(ws string) (State, bool)

// DomainRef is the header of one domain in the unified snapshot.
type DomainRef struct {
	Available        bool   `json:"available"`
	Version          int64  `json:"version"`
	ConfigGeneration int64  `json:"config_generation"`
	ComputedAt       string `json:"computed_at,omitempty"`
	ValidUntil       string `json:"valid_until,omitempty"`
}

// Unified is one immutable unified snapshot of a Workspace.
type Unified struct {
	Workspace  string               `json:"workspace_id"`
	Seq        int64                `json:"seq"`
	EventID    string               `json:"event_id"`
	ComposedAt string               `json:"composed_at"`
	Domains    map[string]DomainRef `json:"domains"`

	states map[string]State
	wsGen  uint64
	at     time.Time
}

// State returns one domain's state of this snapshot.
func (u *Unified) State(domain string) (State, bool) {
	s, ok := u.states[domain]
	return s, ok
}

// WorkspaceGen returns the workspace generation active when u was composed.
func (u *Unified) WorkspaceGen() uint64 { return u.wsGen }

// Event is one domain change (or disappearance when Available is false),
// carrying pre-serialised full and redacted payloads ready for SSE fan-out.
type Event struct {
	N            uint64
	Domain       string
	Version      int64
	Available    bool
	Seq          int64
	WorkspaceGen uint64
	ValidUntil   time.Time
	FullData     json.RawMessage
	RedactedData json.RawMessage
	At           time.Time
}

// Subscriber receives the events of one Workspace through a bounded queue;
// when the queue is full the subscriber is marked overflowed (it must
// resync) instead of blocking the composer.
type Subscriber struct {
	ws       string
	C        chan Event
	overflow atomic.Bool
	closed   atomic.Bool
	done     chan struct{}
}

// Overflowed reports and clears the overflow mark.
func (s *Subscriber) Overflowed() bool { return s.overflow.Swap(false) }

// Done is closed when the composer shuts down or drops the subscriber.
func (s *Subscriber) Done() <-chan struct{} { return s.done }

type wsLive struct {
	cur   *Unified
	gen   uint64
	n     uint64
	ring  []Event
	subs  map[*Subscriber]struct{}
	first uint64 // oldest event number kept in the ring
	bytes int    // payload bytes held by the ring
}

// Composer composes unified snapshots.
type Composer struct {
	Sources map[string]Source
	Now     func() time.Time
	// RingSize bounds the replayable events per Workspace (default 1024).
	RingSize int
	// RingBytes bounds the payload bytes (full + redacted) the ring of a
	// Workspace holds (default 32 MiB). The oldest events are dropped first;
	// the newest is always kept. A Last-Event-ID older than the ring resyncs.
	RingBytes int

	epoch string
	mu    sync.Mutex
	ws    map[string]*wsLive
	wsGen map[string]uint64
	stats struct {
		composed, events, overflows, dropped atomic.Int64
	}
	closed bool
}

// NewComposer returns a composer with a fresh event epoch (event IDs of a
// previous process are never accepted as a replay position).
func NewComposer(sources map[string]Source, now func() time.Time) *Composer {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	if now == nil {
		now = time.Now
	}
	return &Composer{Sources: sources, Now: now, RingSize: 1024, RingBytes: 32 << 20, epoch: hex.EncodeToString(b),
		ws: map[string]*wsLive{}, wsGen: map[string]uint64{}}
}

func wsDigest(ws string) string {
	sum := sha256.Sum256([]byte(ws))
	return hex.EncodeToString(sum[:4])
}

// Epoch is the process event epoch.
func (c *Composer) Epoch() string { return c.epoch }

// FormatID renders an event number as an SSE id (epoch-scoped).
func (c *Composer) FormatID(n uint64) string { return c.epoch + "-" + strconv.FormatUint(n, 10) }

// FormatWorkspaceID renders a workspace-and-generation-scoped SSE event id:
// <epoch>-<wsDigest8>-<wsGen>-<seq>.
func (c *Composer) FormatWorkspaceID(ws string, wsGen, n uint64) string {
	return c.epoch + "-" + wsDigest(ws) + "-" + strconv.FormatUint(wsGen, 10) + "-" + strconv.FormatUint(n, 10)
}

// ParseWorkspaceID strictly validates an SSE id against process epoch, workspace
// digest, and current active workspace generation (removed+re-added workspaces
// invalidate earlier event IDs).
func (c *Composer) ParseWorkspaceID(ws, id string) (uint64, bool) {
	parts := strings.Split(id, "-")
	if len(parts) != 4 || parts[0] != c.epoch || parts[1] != wsDigest(ws) ||
		len(parts[2]) == 0 || len(parts[2]) > 20 || len(parts[3]) == 0 || len(parts[3]) > 20 {
		return 0, false
	}
	gen, err1 := strconv.ParseUint(parts[2], 10, 64)
	n, err2 := strconv.ParseUint(parts[3], 10, 64)
	if err1 != nil || err2 != nil || gen == 0 {
		return 0, false
	}
	c.mu.Lock()
	w := c.ws[ws]
	ok := w != nil && w.gen == gen
	c.mu.Unlock()
	if !ok {
		return 0, false
	}
	return n, true
}

// ParseID parses either legacy <epoch>-<n> or workspace-scoped <epoch>-<ws>-<gen>-<n> IDs.
func (c *Composer) ParseID(id string) (uint64, bool) {
	parts := strings.Split(id, "-")
	switch len(parts) {
	case 2:
		if parts[0] != c.epoch || len(parts[1]) == 0 || len(parts[1]) > 20 {
			return 0, false
		}
		v, err := strconv.ParseUint(parts[1], 10, 64)
		return v, err == nil
	case 4:
		if parts[0] != c.epoch || len(parts[2]) == 0 || len(parts[2]) > 20 || len(parts[3]) == 0 || len(parts[3]) > 20 {
			return 0, false
		}
		if _, err := strconv.ParseUint(parts[2], 10, 64); err != nil {
			return 0, false
		}
		v, err := strconv.ParseUint(parts[3], 10, 64)
		return v, err == nil
	default:
		return 0, false
	}
}

// SetWorkspaces sets the composed Workspaces; removed ones are dropped and
// their subscribers closed. Adding a workspace bumps its monotonic generation so
// IDs from prior activation epochs can never replay into the new stream.
func (c *Composer) SetWorkspaces(ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	keep := map[string]bool{}
	for _, id := range ids {
		keep[id] = true
		if c.ws[id] == nil {
			c.wsGen[id]++
			c.ws[id] = &wsLive{gen: c.wsGen[id], subs: map[*Subscriber]struct{}{}}
		}
	}
	for id, w := range c.ws {
		if !keep[id] {
			for s := range w.subs {
				c.dropLocked(w, s)
			}
			delete(c.ws, id)
		}
	}
}

// Workspaces returns the composed Workspaces.
func (c *Composer) Workspaces() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.ws))
	for id := range c.ws {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// WorkspaceActive reports whether ws is currently registered for composition.
func (c *Composer) WorkspaceActive(ws string) bool {
	c.mu.Lock()
	_, ok := c.ws[ws]
	closed := c.closed
	c.mu.Unlock()
	return !closed && ok
}

// Compose refreshes every Workspace; returns the number of new snapshots.
func (c *Composer) Compose() int {
	n := 0
	for _, ws := range c.Workspaces() {
		if c.ComposeOne(ws) {
			n++
		}
	}
	return n
}

type serializedDomainState struct {
	DomainRef
	Expired bool            `json:"expired"`
	Body    json.RawMessage `json:"body,omitempty"`
}

func domainRef(st State, avail bool) DomainRef {
	if !avail {
		return DomainRef{}
	}
	return DomainRef{Available: true, Version: st.Version, ConfigGeneration: st.ConfigGeneration, ComputedAt: st.ComputedAt, ValidUntil: timefmt.Format(st.ValidUntil)}
}

// encodeDomainState encodes a domain's event state (full and redacted). It
// depends only on the state and now, so it runs before the composer lock is
// taken: large bodies never hold up subscribers, replay or snapshot readers.
func encodeDomainState(st State, avail bool, now time.Time) (full, red []byte) {
	ref := domainRef(st, avail)
	fullState := serializedDomainState{DomainRef: ref}
	redState := serializedDomainState{DomainRef: ref}
	if avail {
		exp := !now.Before(st.ValidUntil)
		fullState.Expired, redState.Expired = exp, exp
		fullState.Body, redState.Body = st.Full, st.Redacted
	}
	full, _ = json.Marshal(fullState)
	red, _ = json.Marshal(redState)
	return full, red
}

// wrapDomainEvent renders {"domain":..,"seq":..,"state":..} around an
// encoded state (the key order json.Marshal gives a map).
func wrapDomainEvent(domain string, seq int64, state []byte) json.RawMessage {
	d, _ := json.Marshal(domain)
	b := make([]byte, 0, len(state)+len(d)+40)
	b = append(b, `{"domain":`...)
	b = append(b, d...)
	b = append(b, `,"seq":`...)
	b = strconv.AppendInt(b, seq, 10)
	b = append(b, `,"state":`...)
	b = append(b, state...)
	return append(b, '}')
}

// ComposeOne composes ws; true when a new snapshot was published.
func (c *Composer) ComposeOne(ws string) bool {
	// C-R02: the Workspace generation the domain states are read under;
	// a removal (and re-add) before the commit discards them, so a state
	// read before a lifecycle change never enters the new generation.
	c.mu.Lock()
	var gen uint64
	if w := c.ws[ws]; w != nil {
		gen = w.gen
	}
	c.mu.Unlock()
	if gen == 0 {
		return false
	}
	states := map[string]State{}
	for _, d := range AllDomains {
		src := c.Sources[d]
		if src == nil {
			continue
		}
		if st, ok := src(ws); ok {
			states[d] = st
		}
	}
	now := c.Now()
	type encoded struct{ full, red []byte }
	enc := make(map[string]encoded, len(AllDomains))
	for _, d := range AllDomains {
		st, ok := states[d]
		f, r := encodeDomainState(st, ok, now)
		enc[d] = encoded{f, r}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.ws[ws]
	if w == nil || c.closed || w.gen != gen {
		return false
	}
	var changed []string
	for _, d := range AllDomains {
		st, ok := states[d]
		var prev State
		var had bool
		if w.cur != nil {
			prev, had = w.cur.states[d]
		}
		// A domain crossing its validity since the last snapshot is an
		// event too (B3-R2-4): the expired flag is part of its state.
		crossed := ok && had && w.cur.at.Before(prev.ValidUntil) && !now.Before(st.ValidUntil)
		if ok != had || ok && (st.Version != prev.Version || st.ConfigGeneration != prev.ConfigGeneration) || crossed {
			changed = append(changed, d)
		}
	}
	if w.cur != nil && len(changed) == 0 {
		return false
	}
	u := &Unified{Workspace: ws, ComposedAt: timefmt.Format(now), Domains: map[string]DomainRef{}, states: states, wsGen: w.gen, at: now}
	if w.cur != nil {
		u.Seq = w.cur.Seq
	}
	u.Seq++
	for _, d := range AllDomains {
		st, ok := states[d]
		u.Domains[d] = domainRef(st, ok)
	}
	for _, d := range changed {
		w.n++
		st, avail := states[d]
		fullJSON, redJSON := wrapDomainEvent(d, u.Seq, enc[d].full), wrapDomainEvent(d, u.Seq, enc[d].red)
		ev := Event{
			N: w.n, Domain: d, Version: st.Version, Available: avail, Seq: u.Seq,
			WorkspaceGen: w.gen, ValidUntil: st.ValidUntil, FullData: fullJSON, RedactedData: redJSON, At: now,
		}
		if w.first == 0 {
			w.first = ev.N
		}
		w.ring = append(w.ring, ev)
		w.bytes += eventBytes(ev)
		drop := 0
		for len(w.ring)-drop > 1 && (c.RingSize > 0 && len(w.ring)-drop > c.RingSize || c.RingBytes > 0 && w.bytes > c.RingBytes) {
			w.bytes -= eventBytes(w.ring[drop])
			drop++
		}
		if drop > 0 {
			w.ring = append(w.ring[:0:0], w.ring[drop:]...)
			w.first = w.ring[0].N
			c.stats.dropped.Add(int64(drop))
		}
		c.stats.events.Add(1)
		for s := range w.subs {
			select {
			case s.C <- ev:
			default:
				if !s.overflow.Swap(true) {
					c.stats.overflows.Add(1)
				}
			}
		}
	}
	u.EventID = c.FormatWorkspaceID(ws, w.gen, w.n)
	w.cur = u
	c.stats.composed.Add(1)
	return true
}

// Get returns the current unified snapshot (no I/O).
func (c *Composer) Get(ws string) (*Unified, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w := c.ws[ws]; w != nil && w.cur != nil {
		return w.cur, true
	}
	return nil, false
}

// SnapshotAndSeq atomically returns the latest unified snapshot, workspace
// generation, and event sequence number.
func (c *Composer) SnapshotAndSeq(ws string) (*Unified, uint64, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.ws[ws]
	if w == nil || c.closed {
		return nil, 0, 0, false
	}
	return w.cur, w.gen, w.n, true
}

// Subscribe registers a subscriber with a queue of size buf and returns it
// with the last event number at subscription.
func (c *Composer) Subscribe(ws string, buf int) (*Subscriber, uint64, error) {
	s, _, _, n, err := c.SubscribeWithSnapshot(ws, buf)
	return s, n, err
}

// SubscribeWithSnapshot atomically registers a subscriber and captures the
// consistent snapshot, workspace generation, and event sequence at subscription.
func (c *Composer) SubscribeWithSnapshot(ws string, buf int) (*Subscriber, *Unified, uint64, uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.ws[ws]
	if c.closed || w == nil {
		return nil, nil, 0, 0, fmt.Errorf("workspace not composed")
	}
	s := &Subscriber{ws: ws, C: make(chan Event, buf), done: make(chan struct{})}
	w.subs[s] = struct{}{}
	return s, w.cur, w.gen, w.n, nil
}

// Unsubscribe removes a subscriber.
func (c *Composer) Unsubscribe(s *Subscriber) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w := c.ws[s.ws]; w != nil {
		c.dropLocked(w, s)
	}
}

func (c *Composer) dropLocked(w *wsLive, s *Subscriber) {
	delete(w.subs, s)
	if !s.closed.Swap(true) {
		close(s.done)
	}
}

// Replay returns, coalesced per domain (state, not deltas), the events
// after `after` up to `upTo`. ok is false when `after` is not replayable
// (older than the ring, or newer than the stream): the client must resync.
func (c *Composer) Replay(ws string, after, upTo uint64) ([]Event, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.ws[ws]
	if w == nil || after > upTo || after > w.n {
		return nil, false
	}
	if after == upTo {
		return nil, true
	}
	if w.first == 0 || after+1 < w.first {
		return nil, false
	}
	last := map[string]Event{}
	for _, e := range w.ring {
		if e.N > after && e.N <= upTo {
			last[e.Domain] = e
		}
	}
	out := make([]Event, 0, len(last))
	for _, e := range last {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].N < out[j].N })
	return out, true
}

// Close ends every subscriber (shutdown).
func (c *Composer) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for _, w := range c.ws {
		for s := range w.subs {
			c.dropLocked(w, s)
		}
	}
}

// Stats are composer counters.
type Stats struct {
	Composed    int64 `json:"composed"`
	Events      int64 `json:"events"`
	Overflows   int64 `json:"subscriber_overflows"`
	Subscribers int   `json:"subscribers"`
	RingEvents  int   `json:"ring_events"`
	RingBytes   int   `json:"ring_bytes"`
	RingDropped int64 `json:"ring_dropped"`
}

func eventBytes(e Event) int { return len(e.FullData) + len(e.RedactedData) }

// Stats returns the counters.
func (c *Composer) Stats() Stats {
	c.mu.Lock()
	n, re, rb := 0, 0, 0
	for _, w := range c.ws {
		n += len(w.subs)
		re += len(w.ring)
		rb += w.bytes
	}
	c.mu.Unlock()
	return Stats{Composed: c.stats.composed.Load(), Events: c.stats.events.Load(), Overflows: c.stats.overflows.Load(), Subscribers: n,
		RingEvents: re, RingBytes: rb, RingDropped: c.stats.dropped.Load()}
}
