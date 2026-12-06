package live

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// B3-R06: the replay ring is bounded by payload bytes as well as by count;
// the oldest events go first, the newest is always kept, and a position
// older than the ring resyncs.
func TestRingBoundedByBytes(t *testing.T) {
	var v int64
	pad := strings.Repeat("x", 10_000)
	src := map[string]Source{DomainPing: func(string) (State, bool) {
		b, _ := json.Marshal(map[string]any{"v": v, "pad": pad})
		return State{Version: v, ConfigGeneration: 1, ValidUntil: time.Unix(0, 0).Add(time.Hour), Full: b, Redacted: b}, true
	}}
	c := NewComposer(src, nil)
	c.RingBytes = 50_000 // ~2 events of ~20 KB (full + redacted)
	c.SetWorkspaces([]string{"w"})
	for v = 1; v <= 10; v++ {
		if !c.ComposeOne("w") {
			t.Fatalf("compose %d", v)
		}
	}
	st := c.Stats()
	if st.RingBytes > c.RingBytes || st.RingEvents < 1 || st.RingEvents > 3 || st.RingDropped != int64(10-st.RingEvents) {
		t.Fatalf("ring not bounded by bytes: %+v", st)
	}
	if _, ok := c.Replay("w", 1, 10); ok {
		t.Fatal("position older than the ring replayed instead of resync")
	}
	if evs, ok := c.Replay("w", 9, 10); !ok || len(evs) != 1 || evs[0].N != 10 {
		t.Fatalf("recent replay: %+v %v", evs, ok)
	}

	// A single event larger than the budget is still kept (newest).
	c.RingBytes = 1
	v = 11
	c.ComposeOne("w")
	if st := c.Stats(); st.RingEvents != 1 {
		t.Fatalf("newest event not kept: %+v", st)
	}
	if evs, ok := c.Replay("w", 10, 11); !ok || len(evs) != 1 || evs[0].N != 11 {
		t.Fatalf("newest replay: %+v %v", evs, ok)
	}
}
