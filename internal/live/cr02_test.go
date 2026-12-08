package live

import (
	"encoding/json"
	"testing"
	"time"
)

// C-R02: a snapshot whose domain states were read before the Workspace was
// removed (disabled) and re-added never commits into the new generation:
// the re-enabled stream starts without the invalidated domain.
func TestCR02ComposeDiscardsStatesOfAnInvalidatedGeneration(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	var c *Composer
	stale := true
	src := map[string]Source{DomainPing: func(ws string) (State, bool) {
		if !stale {
			return State{}, false // the domain runtime dropped the old view
		}
		// The lifecycle change lands after this state was read.
		stale = false
		c.SetWorkspaces(nil)
		c.SetWorkspaces([]string{ws})
		return State{Version: 7, ConfigGeneration: 1, ValidUntil: now.Add(time.Minute), Full: json.RawMessage(`{}`), Redacted: json.RawMessage(`{}`)}, true
	}}
	c = NewComposer(src, func() time.Time { return now })
	c.SetWorkspaces([]string{"ws-a"})
	if c.ComposeOne("ws-a") {
		t.Fatal("a snapshot read under the previous generation was committed")
	}
	if u, ok := c.Get("ws-a"); ok && u.Domains[DomainPing].Available {
		t.Fatalf("invalidated domain restored: %+v", u.Domains[DomainPing])
	}
	if !c.ComposeOne("ws-a") {
		t.Fatal("the new generation composes")
	}
	if u, ok := c.Get("ws-a"); !ok || u.Domains[DomainPing].Available {
		t.Fatalf("new generation: %+v %v", u, ok)
	}
}
