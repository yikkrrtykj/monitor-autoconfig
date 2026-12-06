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
	DomainTopology   = "topology"
	DomainHealth     = "system_health"
)

// AllDomains in a fixed order.
var AllDomains = []string{DomainInventory, DomainInfra, DomainPing, DomainPlayers, DomainTournament, DomainTopology, DomainHealth}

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
}

// State returns one domain's state of this snapshot.
func (u *Unified) State(domain string) (State, bool) {
	s, ok := u.states[domain]
	return s, ok
}

// Event is one domain change.
type Event struct {
	N       uint64
	Domain  string
	Version int64
	At      time.Time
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
	n     uint64
	ring  []Event
	subs  map[*Subscriber]struct{}
	first uint64 // oldest event number kept in the ring
}

// Composer composes unified snapshots.
type Composer struct {
	Sources map[string]Source
	Now     func() time.Time
	// RingSize bounds the replayable events per Workspace (default 1024).
	RingSize int

	epoch string
	mu    sync.Mutex
	ws    map[string]*wsLive
	stats struct {
		composed, events, overflows atomic.Int64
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
	return &Composer{Sources: sources, Now: now, RingSize: 1024, epoch: hex.EncodeToString(b), ws: map[string]*wsLive{}}
}

// Epoch is the process event epoch.
func (c *Composer) Epoch() string { return c.epoch }

// FormatID renders an event number as an SSE id.
func (c *Composer) FormatID(n uint64) string { return c.epoch + "-" + strconv.FormatUint(n, 10) }

// ParseID parses an SSE id of this epoch.
func (c *Composer) ParseID(id string) (uint64, bool) {
	e, n, ok := strings.Cut(id, "-")
	if !ok || e != c.epoch || len(n) > 20 {
		return 0, false
	}
	v, err := strconv.ParseUint(n, 10, 64)
	return v, err == nil
}

// SetWorkspaces sets the composed Workspaces; removed ones are dropped and
// their subscribers closed.
func (c *Composer) SetWorkspaces(ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	keep := map[string]bool{}
	for _, id := range ids {
		keep[id] = true
		if c.ws[id] == nil {
			c.ws[id] = &wsLive{subs: map[*Subscriber]struct{}{}}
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

// ComposeOne composes ws; true when a new snapshot was published.
func (c *Composer) ComposeOne(ws string) bool {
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
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.ws[ws]
	if w == nil || c.closed {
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
		if ok != had || ok && (st.Version != prev.Version || st.ConfigGeneration != prev.ConfigGeneration) {
			changed = append(changed, d)
		}
	}
	if w.cur != nil && len(changed) == 0 {
		return false
	}
	u := &Unified{Workspace: ws, ComposedAt: timefmt.Format(now), Domains: map[string]DomainRef{}, states: states}
	if w.cur != nil {
		u.Seq = w.cur.Seq
	}
	u.Seq++
	for _, d := range AllDomains {
		ref := DomainRef{}
		if st, ok := states[d]; ok {
			ref = DomainRef{Available: true, Version: st.Version, ConfigGeneration: st.ConfigGeneration, ComputedAt: st.ComputedAt, ValidUntil: timefmt.Format(st.ValidUntil)}
		}
		u.Domains[d] = ref
	}
	for _, d := range changed {
		w.n++
		ev := Event{N: w.n, Domain: d, Version: states[d].Version, At: now}
		if w.first == 0 {
			w.first = ev.N
		}
		w.ring = append(w.ring, ev)
		if len(w.ring) > c.RingSize {
			w.ring = append(w.ring[:0:0], w.ring[len(w.ring)-c.RingSize:]...)
			w.first = w.ring[0].N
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
	u.EventID = c.FormatID(w.n)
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

// Subscribe registers a subscriber with a queue of size buf and returns it
// with the last event number at subscription.
func (c *Composer) Subscribe(ws string, buf int) (*Subscriber, uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.ws[ws]
	if c.closed || w == nil {
		return nil, 0, fmt.Errorf("workspace not composed")
	}
	s := &Subscriber{ws: ws, C: make(chan Event, buf), done: make(chan struct{})}
	w.subs[s] = struct{}{}
	return s, w.n, nil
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
}

// Stats returns the counters.
func (c *Composer) Stats() Stats {
	c.mu.Lock()
	n := 0
	for _, w := range c.ws {
		n += len(w.subs)
	}
	c.mu.Unlock()
	return Stats{Composed: c.stats.composed.Load(), Events: c.stats.events.Load(), Overflows: c.stats.overflows.Load(), Subscribers: n}
}
