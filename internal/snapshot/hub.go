package snapshot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// DefaultRetention bounds persisted snapshot versions per Workspace.
const DefaultRetention = 1000

// Hub owns the published snapshot of every Workspace (F-01).
//
//	data change or timer -> Refresh (one generator per Workspace)
//	  -> immutable *Snapshot published by atomic pointer -> Get (REST, later SSE)
//
// Reads never touch SQLite. Generation for one Workspace is serialised, reads
// the state revision and the body in one read transaction, and publishes only
// newer-or-equal revisions, so an older computation can never replace a newer
// one. A new version is created and persisted only when the content changes;
// re-checks that find the same content republish the same version with a new
// CheckedAt (no write). If persisting a new version fails, the previous
// snapshot stays published and the error is reported: a version is never
// published that is not durably stored.
type Hub struct {
	builder   *Builder
	store     *storage.Store
	ttl       time.Duration
	retention int
	now       func() time.Time

	mu    sync.Mutex
	slots map[string]*slot

	notify    chan struct{}
	pendingMu sync.Mutex
	pending   map[string]bool
}

type slot struct {
	gen          sync.Mutex
	current      atomic.Pointer[Snapshot]
	lastErr      atomic.Pointer[string]
	failingSince atomic.Pointer[string]
}

func (s *slot) failed(msg string, now time.Time) {
	s.lastErr.Store(&msg)
	if s.failingSince.Load() == nil {
		since := stamp(now)
		s.failingSince.Store(&since)
	}
}

func (s *slot) succeeded() {
	s.lastErr.Store(nil)
	s.failingSince.Store(nil)
}

// NewHub returns a hub. ttl bounds how long a published snapshot is valid
// without a re-check; now defaults to time.Now.
func NewHub(builder *Builder, store *storage.Store, ttl time.Duration, now func() time.Time) *Hub {
	if now == nil {
		now = time.Now
	}
	return &Hub{builder: builder, store: store, ttl: ttl, retention: DefaultRetention, now: now,
		slots: map[string]*slot{}, notify: make(chan struct{}, 1), pending: map[string]bool{}}
}

func (h *Hub) slot(ws string) *slot {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.slots[ws]
	if s == nil {
		s = &slot{}
		h.slots[ws] = s
	}
	return s
}

// ErrNotReady is returned by Get before the first snapshot is published.
var ErrNotReady = errors.New("snapshot not yet available")

// Get returns the published snapshot, judged against the current time
// (R-05). It never reads or writes the database. Past ExpiresAt the
// snapshot is returned as stale: network_health becomes "unknown" and the
// computed value moves to last_known_network_health, so an old "normal" is
// never presented as current. While refreshes fail, refresh_failed and
// refresh_failing_since are set. The published object itself is immutable;
// a derived copy is returned only when one of these conditions applies.
func (h *Hub) Get(ws string) (*Snapshot, error) {
	h.mu.Lock()
	s := h.slots[ws]
	h.mu.Unlock()
	if s == nil {
		return nil, ErrNotReady
	}
	snap := s.current.Load()
	if snap == nil {
		return nil, ErrNotReady
	}
	now := h.now()
	expires, err := timefmt.Parse(snap.ExpiresAt)
	expired := err != nil || !now.Before(expires)
	since := s.failingSince.Load()
	if !expired && since == nil {
		return snap, nil
	}
	view := *snap
	if since != nil {
		view.RefreshFailed, view.RefreshFailingSince = true, *since
	}
	if expired {
		view.Freshness = "stale"
		view.LastKnownNetworkHealth = snap.NetworkHealth
		view.NetworkHealth = "unknown"
	}
	return &view, nil
}

func hashBody(body Body) (string, []byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), raw, nil
}

// Refresh recomputes ws and publishes the result. It reports whether a new
// content version was published.
func (h *Hub) Refresh(ctx context.Context, ws string) (bool, error) {
	s := h.slot(ws)
	s.gen.Lock()
	defer s.gen.Unlock()
	now := h.now().UTC()
	body, revision, err := h.builder.compute(ctx, ws, now)
	if err != nil {
		s.failed(err.Error(), now)
		return false, err
	}
	cur := s.current.Load()
	if cur != nil && revision < cur.StateRevision {
		// Cannot happen while generation is serialised; refuse to regress.
		return false, nil
	}
	hash, raw, err := hashBody(body)
	if err != nil {
		return false, err
	}
	if cur != nil && hash == cur.contentHash {
		recheck := *cur
		recheck.CheckedAt, recheck.ExpiresAt, recheck.StateRevision, recheck.Restored = stamp(now), stamp(now.Add(h.ttl)), revision, false
		recheck.Freshness = "fresh"
		s.current.Store(&recheck)
		s.succeeded()
		return false, nil
	}
	snap := &Snapshot{GeneratedAt: stamp(now), CheckedAt: stamp(now), ExpiresAt: stamp(now.Add(h.ttl)),
		StateRevision: revision, Body: body, contentHash: hash, Freshness: "fresh"}
	h.store.Note("snapshot.persist_write")
	err = h.store.Write(ctx, func(tx *sql.Tx) error {
		var last int
		if err := tx.QueryRowContext(ctx, `SELECT ifnull(max(version), 0) FROM snapshots WHERE workspace_id=?`, ws).Scan(&last); err != nil {
			return err
		}
		if cur != nil && cur.Version > last {
			last = cur.Version
		}
		snap.Version = last + 1
		if _, err := tx.ExecContext(ctx, `INSERT INTO snapshots (workspace_id, version, generated_at, expires_at, content_sha256, body, state_revision)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, ws, snap.Version, snap.GeneratedAt, snap.ExpiresAt, hash, string(raw), revision); err != nil {
			return err
		}
		// Bounded retention of snapshot documents; history lives in the event log.
		_, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE workspace_id=? AND version <= ?`, ws, snap.Version-h.retention)
		return err
	})
	if err != nil {
		s.failed("persist snapshot: "+err.Error(), now)
		return false, err
	}
	s.current.Store(snap)
	s.succeeded()
	return true, nil
}

// Restore publishes the latest persisted snapshot of every Workspace so a
// restart serves the last durable state (marked restored) until the first
// refresh, and versions continue from the persisted maximum.
func (h *Hub) Restore(ctx context.Context) error {
	rows, err := h.store.Reader().QueryContext(ctx, `SELECT s.workspace_id, s.version, s.generated_at, s.expires_at, s.content_sha256, s.body, s.state_revision
		FROM snapshots s JOIN (SELECT workspace_id, max(version) AS version FROM snapshots GROUP BY workspace_id) m
		ON m.workspace_id = s.workspace_id AND m.version = s.version`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		snap := &Snapshot{Restored: true, Freshness: "fresh"}
		var ws, raw string
		if err := rows.Scan(&ws, &snap.Version, &snap.GeneratedAt, &snap.ExpiresAt, &snap.contentHash, &raw, &snap.StateRevision); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &snap.Body); err != nil {
			return err
		}
		snap.CheckedAt = snap.GeneratedAt
		h.slot(ws).current.Store(snap)
	}
	return rows.Err()
}

// RefreshAll refreshes every Workspace and returns the first error.
func (h *Hub) RefreshAll(ctx context.Context) error {
	rows, err := h.store.Reader().QueryContext(ctx, `SELECT id FROM workspaces ORDER BY id`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var first error
	for _, id := range ids {
		if _, err := h.Refresh(ctx, id); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// Notify asks the run loop to refresh ws soon. It never blocks; repeated
// notifications before the loop runs are coalesced.
func (h *Hub) Notify(ws string) {
	h.pendingMu.Lock()
	h.pending[ws] = true
	h.pendingMu.Unlock()
	select {
	case h.notify <- struct{}{}:
	default:
	}
}

// Run refreshes every Workspace each interval (so freshness advances even
// without new data) and notified Workspaces promptly, until ctx ends.
func (h *Hub) Run(ctx context.Context, interval time.Duration, onError func(error)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := h.RefreshAll(ctx); err != nil && onError != nil && ctx.Err() == nil {
				onError(err)
			}
		case <-h.notify:
			h.pendingMu.Lock()
			due := h.pending
			h.pending = map[string]bool{}
			h.pendingMu.Unlock()
			for ws := range due {
				if _, err := h.Refresh(ctx, ws); err != nil && onError != nil && ctx.Err() == nil {
					onError(err)
				}
			}
		}
	}
}

// Status describes the publication state of one Workspace.
type Status struct {
	Version   int    `json:"version"`
	CheckedAt string `json:"checked_at"`
	LastError string `json:"last_error,omitempty"`
}

// Statuses reports every known Workspace (System Health, readiness).
func (h *Hub) Statuses() map[string]Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]Status{}
	for ws, s := range h.slots {
		var st Status
		if snap := s.current.Load(); snap != nil {
			st.Version, st.CheckedAt = snap.Version, snap.CheckedAt
		}
		if msg := s.lastErr.Load(); msg != nil {
			st.LastError = *msg
		}
		out[ws] = st
	}
	return out
}
