package live

import (
	"encoding/json"
	"testing"
	"time"
)

// B3-R2-4: a domain crossing its validity without a new version yields an
// event whose state says expired, so subscribers never keep showing the
// expired state as current.
func TestB3R2ExpiryTransitionEmitsEvent(t *testing.T) {
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	now := base
	vu := base.Add(10 * time.Second)
	src := map[string]Source{DomainPing: func(string) (State, bool) {
		b := []byte(`{"v":1}`)
		return State{Version: 1, ConfigGeneration: 1, ValidUntil: vu, Full: b, Redacted: b}, true
	}}
	c := NewComposer(src, func() time.Time { return now })
	c.SetWorkspaces([]string{"w"})
	if !c.ComposeOne("w") {
		t.Fatal("first compose")
	}
	sub, _, err := c.Subscribe("w", 4)
	if err != nil {
		t.Fatal(err)
	}
	now = base.Add(5 * time.Second)
	if c.ComposeOne("w") {
		t.Fatal("recomposed before expiry")
	}
	now = vu.Add(time.Second)
	if !c.ComposeOne("w") {
		t.Fatal("no event when the domain expired")
	}
	e := <-sub.C
	var body struct {
		State struct {
			Expired bool `json:"expired"`
		} `json:"state"`
	}
	if err := json.Unmarshal(e.FullData, &body); err != nil || e.Domain != DomainPing || !body.State.Expired {
		t.Fatalf("expiry event %s %+v %v", e.FullData, body, err)
	}
	now = vu.Add(time.Minute)
	if c.ComposeOne("w") {
		t.Fatal("expired domain recomposed again without change")
	}
}
