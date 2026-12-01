package auth

import (
	"context"
	"net/netip"
	"sync"
	"time"
)

// GuardOptions configure login protection (F-02).
type GuardOptions struct {
	// MaxFailures within Lockout lock that account (known or unknown name).
	MaxFailures int
	Lockout     time.Duration
	// ClientBurst / ClientRefill form a token bucket per client key: a rate
	// limit, never a long lockout. Loopback is one key (all local clients).
	ClientBurst  int
	ClientRefill time.Duration
	// HashConcurrency bounds concurrent password hash work; HashWait bounds
	// how long a request waits for a slot.
	HashConcurrency int
	HashWait        time.Duration
	// Table bounds.
	MaxUnknownNames int
	MaxClients      int
}

func (o GuardOptions) withDefaults() GuardOptions {
	if o.ClientBurst <= 0 {
		o.ClientBurst = 30
	}
	if o.ClientRefill <= 0 {
		o.ClientRefill = 2 * time.Second
	}
	if o.HashConcurrency <= 0 {
		o.HashConcurrency = 4
	}
	if o.HashWait <= 0 {
		o.HashWait = 2 * time.Second
	}
	if o.MaxUnknownNames <= 0 {
		o.MaxUnknownNames = 4096
	}
	if o.MaxClients <= 0 {
		o.MaxClients = 4096
	}
	return o
}

type accountState struct {
	failures int
	inflight int // reserved attempts whose result is not yet recorded
	first    time.Time
	until    time.Time
	last     time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

// guard holds bounded in-memory login protection state.
//
//   - Known accounts: lockout after MaxFailures within Lockout. A failure on
//     one account never affects another account.
//   - Unknown names: the same lockout behaviour (no existence oracle) in a
//     bounded table; when full the oldest entry is evicted. Unknown names have
//     no password to guess, so eviction cannot weaken protection of a real
//     account.
//   - Clients: a token bucket per client key (rate limit, not lockout).
//     X-Forwarded-For and similar headers are never trusted; loopback
//     (127.0.0.0/8, ::1) is a single key. When the client table is full,
//     unseen clients share one overflow bucket (bounded, fail-safe).
//   - Hashing: at most HashConcurrency password checks run at once.
type guard struct {
	opts     GuardOptions
	mu       sync.Mutex
	accounts map[string]*accountState
	unknown  map[string]*accountState
	clients  map[string]*bucket
	hash     chan struct{}
}

func newGuard(opts GuardOptions) *guard {
	opts = opts.withDefaults()
	return &guard{opts: opts, accounts: map[string]*accountState{}, unknown: map[string]*accountState{},
		clients: map[string]*bucket{}, hash: make(chan struct{}, opts.HashConcurrency)}
}

// ClientKey derives the rate-limit key from a remote address.
func ClientKey(remote string) string {
	addr, err := netip.ParseAddr(remote)
	if err != nil {
		return "unparsed"
	}
	addr = addr.Unmap()
	switch {
	case addr.IsLoopback():
		return "loopback"
	case addr.Is4():
		return addr.String()
	default:
		prefix, _ := addr.Prefix(64)
		return prefix.String()
	}
}

const overflowClient = "overflow"

// allowClient takes one token from the client's bucket.
func (g *guard) allowClient(key string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	b := g.clients[key]
	if b == nil {
		// One slot is reserved for the shared overflow bucket.
		if len(g.clients) >= g.opts.MaxClients-1 {
			g.evictFullBuckets(now)
		}
		if len(g.clients) >= g.opts.MaxClients-1 {
			key = overflowClient
			b = g.clients[key]
		}
		if b == nil {
			b = &bucket{tokens: float64(g.opts.ClientBurst), last: now}
			g.clients[key] = b
		}
	}
	elapsed := now.Sub(b.last)
	if elapsed > 0 {
		b.tokens = min(float64(g.opts.ClientBurst), b.tokens+elapsed.Seconds()/g.opts.ClientRefill.Seconds())
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// evictFullBuckets drops buckets that have refilled completely (idle clients).
func (g *guard) evictFullBuckets(now time.Time) {
	full := float64(g.opts.ClientBurst)
	for key, b := range g.clients {
		if key == overflowClient {
			continue
		}
		if b.tokens+now.Sub(b.last).Seconds()/g.opts.ClientRefill.Seconds() >= full {
			delete(g.clients, key)
		}
	}
}

func (g *guard) table(known bool) map[string]*accountState {
	if known {
		return g.accounts
	}
	return g.unknown
}

// locked reports whether the account name is currently locked.
func (g *guard) locked(name string, known bool, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.table(known)[name]
	return st != nil && now.Before(st.until)
}

// Reservation outcomes.
const (
	reserveOK      = ""
	reserveLocked  = "account_locked"
	reserveBudget  = "attempt_budget"
	reserveTableUp = "account_table_full"
)

// reserve takes one attempt from the account's budget before any password
// work (R-06). Recorded failures plus attempts in flight never exceed
// MaxFailures, so however many hash slots exist, at most MaxFailures
// guesses on one account are evaluated per lockout window.
func (g *guard) reserve(name string, known bool, now time.Time) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	table := g.table(known)
	st := table[name]
	if st == nil {
		if !known && len(table) >= g.opts.MaxUnknownNames && !g.evictUnknown(now) {
			return reserveTableUp
		}
		st = &accountState{first: now}
		table[name] = st
	}
	if now.Before(st.until) {
		return reserveLocked
	}
	if now.Sub(st.first) > g.opts.Lockout {
		st.failures, st.first = 0, now
	}
	if st.failures+st.inflight >= g.opts.MaxFailures {
		return reserveBudget
	}
	st.inflight++
	st.last = now
	return reserveOK
}

// evictUnknown drops the least recently used unknown name with no attempt
// in flight. Unknown names have no password to guess, so eviction cannot
// weaken protection of a real account.
func (g *guard) evictUnknown(now time.Time) bool {
	oldest, oldestAt := "", now
	for key, entry := range g.unknown {
		if entry.inflight == 0 && (oldest == "" || entry.last.Before(oldestAt)) {
			oldest, oldestAt = key, entry.last
		}
	}
	if oldest == "" {
		return false
	}
	delete(g.unknown, oldest)
	return true
}

// finish records the result of a reserved attempt and returns the
// reservation in one critical section, so no other attempt can observe the
// budget between the two. It reports whether this failure locked the name.
func (g *guard) finish(name string, known, ok bool, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.table(known)[name]
	if st == nil {
		return false
	}
	if st.inflight > 0 {
		st.inflight--
	}
	st.last = now
	if ok {
		// Success clears only this account's failures.
		st.failures, st.until, st.first = 0, time.Time{}, now
		if st.inflight == 0 && known {
			delete(g.accounts, name)
		}
		return false
	}
	if now.Sub(st.first) > g.opts.Lockout {
		st.failures, st.first = 0, now
	}
	st.failures++
	if st.failures >= g.opts.MaxFailures {
		st.until = now.Add(g.opts.Lockout)
		st.failures, st.first = 0, now
		return true
	}
	return false
}

// cancel returns a reservation without a result (no slot, cancelled).
func (g *guard) cancel(name string, known bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if st := g.table(known)[name]; st != nil && st.inflight > 0 {
		st.inflight--
	}
}

// inflight reports reserved attempts for name (tests).
func (g *guard) inflightFor(name string, known bool) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if st := g.table(known)[name]; st != nil {
		return st.inflight
	}
	return 0
}

// acquireHash waits for a hashing slot; the caller must call the release.
func (g *guard) acquireHash(ctx context.Context) (func(), bool) {
	timer := time.NewTimer(g.opts.HashWait)
	defer timer.Stop()
	select {
	case g.hash <- struct{}{}:
		return func() { <-g.hash }, true
	case <-timer.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

// sizes reports table sizes (tests, System Health).
func (g *guard) sizes() (accounts, unknown, clients int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.accounts), len(g.unknown), len(g.clients)
}
