package inventory_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// B0-3: deterministic offline stack and module fixtures. Every fixture is
// synthetic (fixtures/v2/b0-stack/README.md); the expectations are written
// independently of the implementation and checked against the database.
type stackFixture struct {
	Fixture        string            `json:"fixture"`
	Classification string            `json:"classification"`
	Family         string            `json:"family"`
	Capabilities   map[string]string `json:"capabilities"`
	Base           map[string]any    `json:"base"`
	Steps          []stackStep       `json:"steps"`
}

type stackStep struct {
	Name        string         `json:"name"`
	Observation map[string]any `json:"observation"`
	Expect      stackExpect    `json:"expect"`
}

type stackExpect struct {
	Disposition   string   `json:"disposition"`
	Device        string   `json:"device,omitempty"`
	ConflictType  string   `json:"conflict_type,omitempty"`
	Continuity    string   `json:"continuity,omitempty"`
	PortsReplaced *int     `json:"ports_replaced,omitempty"`
	Events        []string `json:"events,omitempty"`
	NoEvents      []string `json:"no_events,omitempty"`
	Reviews       []string `json:"reviews,omitempty"`
	ActiveMembers *int     `json:"active_members,omitempty"`
	ActiveModules *int     `json:"active_modules,omitempty"`
	PresentPorts  *int     `json:"present_ports,omitempty"`
	RetiredPorts  *int     `json:"retired_ports,omitempty"`
	DeviceState   string   `json:"device_state,omitempty"`
	// Bound maps a present port name to the serial its port must be bound
	// to ("" = no binding).
	Bound map[string]string `json:"bound,omitempty"`
}

var capabilityValues = map[string]bool{"Supported": true, "Unsupported": true, "Unknown": true}

func loadStackFixtures(t *testing.T) []stackFixture {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("..", "..", "fixtures", "v2", "b0-stack", "*.json"))
	if err != nil || len(paths) < 5 {
		t.Fatalf("stack fixtures: %v (%d files)", err, len(paths))
	}
	sort.Strings(paths)
	var out []stackFixture
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var f stackFixture
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if f.Classification != "synthetic" || len(f.Steps) == 0 || len(f.Capabilities) == 0 {
			t.Fatalf("%s: classification, steps and capabilities are required", path)
		}
		for name, value := range f.Capabilities {
			if !capabilityValues[value] {
				t.Fatalf("%s: capability %s=%q must be Supported, Unsupported or Unknown", path, name, value)
			}
		}
		out = append(out, f)
	}
	return out
}

func TestStackAndModuleFixtures(t *testing.T) {
	families := map[string]bool{}
	for _, f := range loadStackFixtures(t) {
		families[f.Family] = true
		t.Run(f.Fixture, func(t *testing.T) { replayStackFixture(t, f) })
	}
	for _, want := range []string{"Cisco Catalyst 2960X", "Cisco Catalyst 3850", "Cisco Catalyst 9300", "Cisco Catalyst 9200", "Cisco Catalyst C1000"} {
		if !families[want] {
			t.Errorf("no fixture for %s", want)
		}
	}
}

func replayStackFixture(t *testing.T, f stackFixture) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	aliases := map[string]string{}
	var lastEvent int
	for i, step := range f.Steps {
		merged := map[string]any{}
		for k, v := range f.Base {
			merged[k] = v
		}
		for k, v := range step.Observation {
			merged[k] = v
		}
		raw, _ := json.Marshal(merged)
		var obs identity.Observation
		if err := json.Unmarshal(raw, &obs); err != nil {
			t.Fatalf("step %d %s: %v", i, step.Name, err)
		}
		repo := inventory.New(s).WithClock(func() time.Time { return obs.ObservedAt.Add(time.Second) })
		before := pendingReviewTypes(t, s)
		res, err := repo.Ingest(ctx, "ws-a", obs)
		if err != nil {
			t.Fatalf("step %d %s: %v", i, step.Name, err)
		}
		e := step.Expect
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("step %d %s: "+format, append([]any{i, step.Name}, args...)...)
		}
		if res.Disposition != e.Disposition {
			fail("disposition %s (%s: %s), want %s", res.Disposition, res.Decision.ConflictType, res.Decision.Reason, e.Disposition)
		}
		device := res.Decision.DeviceID
		if e.Device != "" && res.Disposition != inventory.DispositionIsolated {
			if known, ok := aliases[e.Device]; ok {
				if device != known {
					fail("device %s, want alias %s (%s)", device, e.Device, known)
				}
			} else {
				for alias, id := range aliases {
					if id == device {
						fail("expected a new device for %s, got existing %s", e.Device, alias)
					}
				}
				aliases[e.Device] = device
			}
		}
		if e.ConflictType != "" && res.Decision.ConflictType != e.ConflictType {
			fail("conflict type %q, want %q", res.Decision.ConflictType, e.ConflictType)
		}
		if e.Continuity != "" && res.Decision.Continuity != e.Continuity {
			fail("continuity %q, want %q", res.Decision.Continuity, e.Continuity)
		}
		if e.PortsReplaced != nil && res.PortsReplaced != *e.PortsReplaced {
			fail("ports replaced %d, want %d", res.PortsReplaced, *e.PortsReplaced)
		}
		events := stepEventKinds(t, s, lastEvent)
		lastEvent += len(events)
		for _, k := range e.Events {
			if !contains(events, k) {
				fail("event %s missing from %v", k, events)
			}
		}
		for _, k := range e.NoEvents {
			if contains(events, k) {
				fail("unexpected event %s in %v", k, events)
			}
		}
		after := pendingReviewTypes(t, s)
		for _, ct := range e.Reviews {
			if after[ct] <= before[ct] {
				fail("no new or repeated %s review (before %v, after %v)", ct, before, after)
			}
		}
		target := aliases[e.Device]
		if target == "" {
			target = device
		}
		checkCount := func(label string, want *int, query string, args ...any) {
			if want == nil {
				return
			}
			var n int
			if err := s.Reader().QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
				fail("%s: %v", label, err)
			}
			if n != *want {
				fail("%s = %d, want %d", label, n, *want)
			}
		}
		checkCount("active members", e.ActiveMembers, `SELECT count(*) FROM device_components WHERE workspace_id='ws-a' AND device_id=? AND class='stack_member' AND valid_to IS NULL`, target)
		checkCount("active modules", e.ActiveModules, `SELECT count(*) FROM device_components WHERE workspace_id='ws-a' AND device_id=? AND class='module' AND valid_to IS NULL`, target)
		checkCount("present ports", e.PresentPorts, `SELECT count(*) FROM ports WHERE workspace_id='ws-a' AND device_id=? AND state='present'`, target)
		checkCount("retired ports", e.RetiredPorts, `SELECT count(*) FROM ports WHERE workspace_id='ws-a' AND device_id=? AND name_key LIKE '%#retired:%'`, target)
		if e.DeviceState != "" {
			var state string
			if err := s.Reader().QueryRowContext(ctx, `SELECT identity_state FROM devices WHERE workspace_id='ws-a' AND id=?`, target).Scan(&state); err != nil || state != e.DeviceState {
				fail("device state %q (%v), want %q", state, err, e.DeviceState)
			}
		}
		for name, serial := range e.Bound {
			var got string
			err := s.Reader().QueryRowContext(ctx, `SELECT ifnull((SELECT c.serial FROM port_components c WHERE c.workspace_id=p.workspace_id AND c.port_id=p.id AND c.valid_to IS NULL), '')
				FROM ports p WHERE p.workspace_id='ws-a' AND p.device_id=? AND p.name_key=? AND p.state='present'`, target, identity.NormalizePortName(name)).Scan(&got)
			if err != nil || got != serial {
				fail("port %s bound to %q (%v), want %q", name, got, err, serial)
			}
		}
	}
	// History is never deleted: every retired port keeps its names.
	var orphan int
	if err := s.Reader().QueryRowContext(ctx, `SELECT count(*) FROM ports p WHERE name_key LIKE '%#retired:%'
		AND NOT EXISTS (SELECT 1 FROM port_names n WHERE n.workspace_id=p.workspace_id AND n.port_id=p.id)`).Scan(&orphan); err != nil || orphan != 0 {
		t.Fatalf("retired ports without name history: %d (%v)", orphan, err)
	}
	if err := s.IntegrityCheck(ctx); err != nil {
		t.Fatal(err)
	}
}

func stepEventKinds(t *testing.T, s *storage.Store, after int) []string {
	t.Helper()
	rows, err := s.Reader().QueryContext(ctx, `SELECT kind FROM inventory_events WHERE workspace_id='ws-a' AND seq > ? ORDER BY seq`, after)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return out
}

func pendingReviewTypes(t *testing.T, s *storage.Store) map[string]int {
	t.Helper()
	rows, err := s.Reader().QueryContext(ctx, `SELECT conflict_type, sum(occurrences) FROM identity_reviews WHERE workspace_id='ws-a' AND state='pending' GROUP BY conflict_type`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			t.Fatal(err)
		}
		out[k] = n
	}
	return out
}
