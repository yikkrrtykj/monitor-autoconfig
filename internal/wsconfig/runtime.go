package wsconfig

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"time"
)

// Managed is the active configuration of one active Workspace whose
// revision is in the aggregate format (schema 2). A nil section is not
// managed by the aggregate: that Workspace's entry in the runtime file (if
// any) stays authoritative for it. A non-nil section replaces the file
// entry; the database wins.
type Managed struct {
	Revision int
	// Undecodable: the stored active revision no longer decodes; no
	// section is applied and the Workspace keeps its current runtime plan
	// (never the file entry), reported as managed_revision_undecodable.
	Undecodable bool
	Collection  json.RawMessage
	Infra       json.RawMessage
	Monitor     json.RawMessage
}

// ManagedConfigs returns the managed configuration of every active
// Workspace at its active revision. Schema 1 revisions manage no runtime
// section and are omitted.
func ManagedConfigs(ctx context.Context, db *sql.DB) (map[string]Managed, error) {
	rows, err := db.QueryContext(ctx, `SELECT w.id, c.revision, c.body FROM workspaces w
		JOIN workspace_lifecycle l ON l.workspace_id = w.id AND l.state = 'active'
		JOIN workspace_config c ON c.workspace_id = w.id AND c.revision = w.config_revision
		WHERE c.schema_version = ?`, SchemaVersion)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Managed{}
	for rows.Next() {
		var ws, body string
		var rev int
		if err := rows.Scan(&ws, &rev, &body); err != nil {
			return nil, err
		}
		a, err := DecodeStrict([]byte(body))
		if err != nil {
			// A stored revision that no longer decodes is never applied;
			// the Workspace keeps its current runtime plan.
			out[ws] = Managed{Revision: rev, Undecodable: true}
			continue
		}
		out[ws] = Managed{Revision: rev, Collection: a.Collection, Infra: a.Infra, Monitor: a.Monitor}
	}
	return out, rows.Err()
}

// Tracker records which configuration revision each runtime module loaded
// for each Workspace and when (the Loaded step of verification). It is
// process memory: after a restart the executor reloads before verifying.
type Tracker struct {
	mu  sync.Mutex
	m   map[string]map[string]Loaded
	gen int64
}

// Loaded is one module's loaded revision of a Workspace.
type Loaded struct {
	Revision int
	// At is when this revision was first loaded while the Workspace stayed
	// in the plan: a periodic reload of the same revision keeps it, so
	// evidence published after the load is not starved by later reloads.
	At time.Time
	// LoadGen increases every time the module (re)loads a different
	// revision, a revision after an error, or a Workspace that re-entered
	// the plan (lifecycle re-enable).
	LoadGen int64
	Error   string
	// Configured is false when the loaded revision leaves the module off
	// for the Workspace (nothing to publish: verification is not
	// applicable).
	Configured bool
}

// Set records the outcome of a module load for the given revisions.
func (t *Tracker) Set(module string, revs map[string]int, configured map[string]bool, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]map[string]Loaded{}
	}
	cur := map[string]Loaded{}
	for ws, rev := range revs {
		prev, had := t.m[module][ws]
		if had && prev.Revision == rev && prev.Error == "" && prev.Configured == configured[ws] {
			cur[ws] = prev
			continue
		}
		t.gen++
		cur[ws] = Loaded{Revision: rev, At: at, LoadGen: t.gen, Configured: configured[ws]}
	}
	t.m[module] = cur
}

// Get returns the module's loaded revision of ws.
func (t *Tracker) Get(module, ws string) (Loaded, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	l, ok := t.m[module][ws]
	return l, ok
}

// Workspaces returns a copy of the module's loaded Workspaces.
func (t *Tracker) Workspaces(module string) map[string]Loaded {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]Loaded, len(t.m[module]))
	for ws, l := range t.m[module] {
		out[ws] = l
	}
	return out
}

// SetError records that the module rejected revision rev of ws.
func (t *Tracker) SetError(module, ws string, rev int, at time.Time, reason string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]map[string]Loaded{}
	}
	if t.m[module] == nil {
		t.m[module] = map[string]Loaded{}
	}
	t.gen++
	t.m[module][ws] = Loaded{Revision: rev, At: at, LoadGen: t.gen, Error: reason}
}
