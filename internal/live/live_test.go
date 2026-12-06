package live

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeDomains struct {
	mu sync.Mutex
	v  map[string]int64
}

func (f *fakeDomains) bump(d string) {
	f.mu.Lock()
	f.v[d]++
	f.mu.Unlock()
}

func (f *fakeDomains) sources() map[string]Source {
	out := map[string]Source{}
	for _, d := range AllDomains {
		d := d
		out[d] = func(ws string) (State, bool) {
			f.mu.Lock()
			defer f.mu.Unlock()
			v, ok := f.v[d]
			if !ok {
				return State{}, false
			}
			b, _ := json.Marshal(map[string]any{"d": d, "v": v})
			return State{Version: v, ConfigGeneration: 1, ValidUntil: time.Unix(0, 0).Add(time.Hour), Full: b, Redacted: b}, true
		}
	}
	return out
}

func TestComposeVersionsEventsAndReplay(t *testing.T) {
	f := &fakeDomains{v: map[string]int64{DomainPing: 1, DomainInventory: 1}}
	c := NewComposer(f.sources(), nil)
	c.RingSize = 4
	c.SetWorkspaces([]string{"w"})
	if !c.ComposeOne("w") || c.ComposeOne("w") {
		t.Fatal("unchanged sources recomposed")
	}
	u, _ := c.Get("w")
	if u.Seq != 1 || !u.Domains[DomainPing].Available || u.Domains[DomainTopology].Available {
		t.Fatalf("first: %+v", u)
	}
	sub, at, err := c.Subscribe("w", 2)
	if err != nil || at != 2 {
		t.Fatalf("subscribe at %d: %v", at, err)
	}
	f.bump(DomainPing)
	c.ComposeOne("w")
	if e := <-sub.C; e.Domain != DomainPing || e.N != 3 || e.Version != 2 {
		t.Fatalf("event %+v", e)
	}
	// Replay is coalesced per domain (state, not deltas).
	f.bump(DomainPing)
	f.bump(DomainInventory)
	c.ComposeOne("w")
	f.bump(DomainPing)
	c.ComposeOne("w")
	evs, ok := c.Replay("w", 2, 6)
	if !ok || len(evs) != 2 || evs[0].Domain != DomainInventory || evs[1].N != 6 {
		t.Fatalf("replay %+v %v", evs, ok)
	}
	// Replay never repeats the last event the client saw.
	for after := uint64(2); after <= 6; after++ {
		evs, ok := c.Replay("w", after, 6)
		if !ok {
			t.Fatalf("replay after %d refused", after)
		}
		for _, e := range evs {
			if e.N <= after {
				t.Fatalf("replay after %d repeated event %d", after, e.N)
			}
		}
	}
	// Ring of 4: event 1 is gone -> not replayable.
	if _, ok := c.Replay("w", 1, 6); ok {
		t.Fatal("replayed outside the ring")
	}
	if _, ok := c.Replay("w", 9, 6); ok {
		t.Fatal("replayed a future id")
	}
	// The queue of 2 overflowed (4 events): marked, never blocking.
	if !sub.Overflowed() || sub.Overflowed() {
		t.Fatal("overflow mark")
	}
	// IDs of another epoch, workspace, or prior workspace activation are refused.
	if _, ok := c.ParseWorkspaceID("w", "deadbeef0000-00000000-1-3"); ok {
		t.Fatal("foreign epoch accepted")
	}
	u, _ = c.Get("w")
	if n, ok := c.ParseWorkspaceID("w", u.EventID); !ok || n == 0 {
		t.Fatalf("own workspace id rejected: %s", u.EventID)
	}
	c.SetWorkspaces([]string{"w", "w2"})
	if _, ok := c.ParseWorkspaceID("w2", u.EventID); ok {
		t.Fatalf("cross-workspace id accepted: %s", u.EventID)
	}
	// A domain disappearing emits an explicit available:false event.
	disSub, _, err := c.Subscribe("w", 4)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	delete(f.v, DomainInventory)
	f.mu.Unlock()
	if !c.ComposeOne("w") {
		t.Fatal("unavailability not composed")
	}
	if u, _ := c.Get("w"); u.Domains[DomainInventory].Available {
		t.Fatal("removed domain still available")
	}
	disEv := <-disSub.C
	if disEv.Domain != DomainInventory || disEv.Available || len(disEv.FullData) == 0 {
		t.Fatalf("expected explicit disappearance event, got %+v", disEv)
	}
	c.Unsubscribe(disSub)
	// Removing the Workspace ends the subscribers and bumps generation on re-add.
	oldID := u.EventID
	c.SetWorkspaces([]string{"w2"})
	select {
	case <-sub.Done():
	default:
		t.Fatal("subscriber not closed")
	}
	if _, ok := c.Get("w"); ok {
		t.Fatal("removed workspace served")
	}
	c.SetWorkspaces([]string{"w", "w2"})
	if _, ok := c.ParseWorkspaceID("w", oldID); ok {
		t.Fatalf("stale workspace activation id accepted after re-add: %s", oldID)
	}
	s2, _, _ := c.Subscribe("w", 1)
	c.Close()
	<-s2.Done()
	if _, _, err := c.Subscribe("w", 1); err == nil {
		t.Fatal("subscribed after close")
	}
}

// Many Workspaces composed concurrently with subscribers and readers.
func TestComposeConcurrent(t *testing.T) {
	f := &fakeDomains{v: map[string]int64{DomainPing: 1}}
	c := NewComposer(f.sources(), nil)
	var ids []string
	for i := 0; i < 20; i++ {
		ids = append(ids, fmt.Sprintf("w%d", i))
	}
	c.SetWorkspaces(ids)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				f.bump(DomainPing)
				c.Compose()
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, _, err := c.Subscribe("w3", 8)
			if err != nil {
				return
			}
			defer c.Unsubscribe(s)
			var last uint64
			for k := 0; k < 50; k++ {
				select {
				case e := <-s.C:
					if e.N <= last {
						t.Errorf("non-monotonic id %d after %d", e.N, last)
						return
					}
					last = e.N
				case <-time.After(time.Second):
					return
				}
			}
		}()
	}
	wg.Wait()
	if st := c.Stats(); st.Composed == 0 || st.Events == 0 {
		t.Fatalf("stats %+v", st)
	}
}
