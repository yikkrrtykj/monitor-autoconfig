package prom

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

type countingInt struct{ n atomic.Int64 }

func (c *countingInt) add()        { c.n.Add(1) }
func (c *countingInt) load() int64 { return c.n.Load() }

// cache is a bounded LRU of query results keyed by the full query identity
// (Workspace, authorisation class, template, subject, time range, step and
// binding fingerprint). Entries expire after ttl; total size is bounded by
// maxBytes (an entry larger than the bound is not stored).
type cache struct {
	mu       sync.Mutex
	ttl      time.Duration
	maxBytes int64
	bytes    int64
	order    *list.List
	items    map[string]*list.Element
	now      func() time.Time
	hits     countingInt
	misses   countingInt
}

type entry struct {
	key     string
	ws      string
	value   *Result
	size    int64
	expires time.Time
}

func newCache(ttl time.Duration, maxBytes int64, now func() time.Time) *cache {
	return &cache{ttl: ttl, maxBytes: maxBytes, order: list.New(), items: map[string]*list.Element{}, now: now}
}

func (c *cache) get(key string) (*Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		c.misses.add()
		return nil, false
	}
	e := el.Value.(*entry)
	if !c.now().Before(e.expires) {
		c.remove(el)
		c.misses.add()
		return nil, false
	}
	c.order.MoveToFront(el)
	c.hits.add()
	return e.value, true
}

func (c *cache) put(key, ws string, value *Result, size int64) {
	if c.maxBytes <= 0 || size > c.maxBytes || c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.remove(el)
	}
	c.items[key] = c.order.PushFront(&entry{key: key, ws: ws, value: value, size: size, expires: c.now().Add(c.ttl)})
	c.bytes += size
	for c.bytes > c.maxBytes {
		c.remove(c.order.Back())
	}
}

func (c *cache) remove(el *list.Element) {
	e := el.Value.(*entry)
	c.order.Remove(el)
	delete(c.items, e.key)
	c.bytes -= e.size
}

// purgeWorkspace drops every entry of ws.
func (c *cache) purgeWorkspace(ws string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for el := c.order.Front(); el != nil; {
		next := el.Next()
		if el.Value.(*entry).ws == ws {
			c.remove(el)
			n++
		}
		el = next
	}
	return n
}

func (c *cache) stats() (entries int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items), c.bytes
}

// flights merges identical concurrent queries (singleflight) under a
// resource budget (B0-R05): at most maxFlights distinct queries run at
// once and at most maxWaiters callers wait on one of them; anything beyond
// is refused immediately (no unbounded queue). The leader runs with a
// context detached from its caller (bounded by the query budget), so one
// caller leaving does not fail the others; every waiter still honours its
// own context and leaves as soon as it ends.
type flights struct {
	mu         sync.Mutex
	calls      map[string]*flight
	maxFlights int
	maxWaiters int
	// Counters (observability and tests).
	shared     countingInt
	rejected   countingInt
	peakActive countingInt
	peakWait   countingInt
}

type flight struct {
	done    chan struct{}
	res     *Result
	err     error
	waiters int
}

// errCapacity is returned when the flight or waiter budget is exhausted.
var errCapacity = errors.New("query capacity exhausted")

func (f *flights) setPeak(c *countingInt, v int) {
	for {
		cur := c.n.Load()
		if int64(v) <= cur || c.n.CompareAndSwap(cur, int64(v)) {
			return
		}
	}
}

func (f *flights) do(ctx context.Context, key string, run func(context.Context) (*Result, error)) (*Result, bool, error) {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]*flight{}
	}
	if call, ok := f.calls[key]; ok {
		if f.maxWaiters > 0 && call.waiters >= f.maxWaiters {
			f.mu.Unlock()
			f.rejected.add()
			return nil, true, errCapacity
		}
		call.waiters++
		f.setPeak(&f.peakWait, call.waiters)
		f.mu.Unlock()
		f.shared.add()
		defer func() {
			f.mu.Lock()
			call.waiters--
			f.mu.Unlock()
		}()
		select {
		case <-call.done:
			return call.res, true, call.err
		case <-ctx.Done():
			return nil, true, ctx.Err()
		}
	}
	if f.maxFlights > 0 && len(f.calls) >= f.maxFlights {
		f.mu.Unlock()
		f.rejected.add()
		return nil, false, errCapacity
	}
	call := &flight{done: make(chan struct{})}
	f.calls[key] = call
	f.setPeak(&f.peakActive, len(f.calls))
	f.mu.Unlock()
	go func() {
		defer func() {
			f.mu.Lock()
			delete(f.calls, key)
			f.mu.Unlock()
			close(call.done)
		}()
		call.res, call.err = run(context.WithoutCancel(ctx))
	}()
	select {
	case <-call.done:
		return call.res, false, call.err
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

func (f *flights) active() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}
