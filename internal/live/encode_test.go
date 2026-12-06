package live

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

// The event payload built outside the composer lock is byte-identical to
// json.Marshal of the {"domain","seq","state"} object.
func TestWrapDomainEventMatchesMarshal(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	st := State{Version: 7, ConfigGeneration: 3, ComputedAt: "2026-12-06T11:59:59.000Z", ValidUntil: now.Add(time.Second),
		Full: json.RawMessage(`{"a": [1, 2], "b":"<x>"}`), Redacted: json.RawMessage(`{"a":[1,2]}`)}
	for _, tc := range []struct {
		domain string
		avail  bool
	}{{DomainPing, true}, {DomainTopology, false}, {`we"ird\domain`, true}} {
		s := st
		full, red := encodeDomainState(s, tc.avail, now)
		for i, enc := range [][]byte{full, red} {
			ref := domainRef(s, tc.avail)
			want := serializedDomainState{DomainRef: ref}
			if tc.avail {
				want.Body = s.Full
				if i == 1 {
					want.Body = s.Redacted
				}
			}
			exp, err := json.Marshal(map[string]any{"domain": tc.domain, "seq": int64(42), "state": want})
			if err != nil {
				t.Fatal(err)
			}
			if got := wrapDomainEvent(tc.domain, 42, enc); !bytes.Equal(got, exp) || !json.Valid(got) {
				t.Fatalf("%s/%d:\n got %s\nwant %s", tc.domain, i, got, exp)
			}
		}
	}
}
