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
	Revision   int
	Collection json.RawMessage
	Infra      json.RawMessage
	Monitor    json.RawMessage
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
	mu sync.Mutex
	m  map[string]map[string]Loaded
}

// Loaded is one module's loaded revision of a Workspace.
type Loaded struct {
	Revision int
	At       time.Time
	Error    string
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
		cur[ws] = Loaded{Revision: rev, At: at, Configured: configured[ws]}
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
	t.m[module][ws] = Loaded{Revision: rev, At: at, Error: reason}
}
