package topology

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Recorder persists structural changes and checkpoints.
type Recorder struct {
	Store *storage.Store
	// CheckpointChanges / CheckpointInterval: a checkpoint is written when
	// this many changes or this much time accumulated since the last one
	// (defaults 500 and 1 h); the first record always checkpoints.
	CheckpointChanges  int
	CheckpointInterval time.Duration
	// Retention keeps checkpoints and changes this long (default 7 d);
	// the newest checkpoint and every change after the oldest kept
	// checkpoint are always kept.
	Retention time.Duration

	mu    sync.Mutex
	state map[string]*recState
}

type recState struct {
	g      Graph
	seq    int64
	cpSeq  int64
	cpAt   time.Time
	loaded bool
}

func (r *Recorder) defaults() {
	if r.CheckpointChanges <= 0 {
		r.CheckpointChanges = 500
	}
	if r.CheckpointInterval <= 0 {
		r.CheckpointInterval = time.Hour
	}
	if r.Retention <= 0 {
		r.Retention = 7 * 24 * time.Hour
	}
}

// Result of one Record.
type Result struct {
	Seq        int64
	Changes    int
	Checkpoint bool
}

// Record logs the difference between the last recorded graph and g. The
// sequence is fenced against the database: if another writer moved it
// (never expected: one instance owns the database) the state is reloaded
// and the call is retried once. Nothing is written for an inactive
// Workspace.
func (r *Recorder) Record(ctx context.Context, ws string, g Graph, now time.Time) (Result, error) {
	return r.RecordFenced(ctx, ws, g, now, nil)
}

// RecordFenced behaves like Record and additionally aborts with ErrFenced if fence
// returns false before or inside the database transaction.
func (r *Recorder) RecordFenced(ctx context.Context, ws string, g Graph, now time.Time, fence func() bool) (Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defaults()
	if r.state == nil {
		r.state = map[string]*recState{}
	}
	for attempt := 0; ; attempt++ {
		if fence != nil && !fence() {
			return Result{}, ErrFenced
		}
		st := r.state[ws]
		if st == nil || !st.loaded {
			loaded, err := r.reload(ctx, ws)
			if err != nil {
				return Result{}, err
			}
			st = loaded
			r.state[ws] = st
		}
		res, next, err := r.write(ctx, ws, st, g, now, fence)
		if errors.Is(err, errSeqMoved) && attempt == 0 {
			st.loaded = false
			continue
		}
		if err != nil {
			return res, err
		}
		r.state[ws] = next
		return res, nil
	}
}

var (
	errSeqMoved = errors.New("topology sequence moved")
	// ErrFenced indicates a RecordFenced call was aborted because its generation fence became stale.
	ErrFenced = errors.New("topology_fenced")
)

func (r *Recorder) reload(ctx context.Context, ws string) (*recState, error) {
	st := &recState{g: NewGraph(), loaded: true}
	err := r.Store.Read(ctx, func(tx *sql.Tx) error {
		var last int64
		err := tx.QueryRowContext(ctx, `SELECT last_seq FROM topology_meta WHERE workspace_id=?`, ws).Scan(&last)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		g, seq, cpSeq, cpAt, err := replay(ctx, tx, ws, "")
		if err != nil {
			return err
		}
		if seq != last {
			return errors.New("topology change log incomplete")
		}
		st.g, st.seq, st.cpSeq, st.cpAt = g, seq, cpSeq, cpAt
		return nil
	})
	return st, err
}

func (r *Recorder) write(ctx context.Context, ws string, st *recState, g Graph, now time.Time, fence func() bool) (Result, *recState, error) {
	if fence != nil && !fence() {
		return Result{}, nil, ErrFenced
	}
	changes, err := Diff(st.g, g)
	if err != nil {
		return Result{}, nil, err
	}
	next := &recState{g: g.Clone(), seq: st.seq, cpSeq: st.cpSeq, cpAt: st.cpAt, loaded: true}
	res := Result{Seq: st.seq, Changes: len(changes)}
	at := timefmt.Format(now)
	needCP := st.cpAt.IsZero() || (len(changes) > 0 || next.seq > st.cpSeq) &&
		(int(next.seq-st.cpSeq)+len(changes) >= r.CheckpointChanges || now.Sub(st.cpAt) >= r.CheckpointInterval)
	if len(changes) == 0 && !needCP {
		return res, next, nil
	}
	err = r.Store.Write(ctx, func(tx *sql.Tx) error {
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status); err != nil || status != "active" {
			if err == nil || errors.Is(err, sql.ErrNoRows) {
				return apperr.New(apperr.CodeConflict, "workspace_inactive")
			}
			return err
		}
		if fence != nil && !fence() {
			return ErrFenced
		}
		var last int64
		err := tx.QueryRowContext(ctx, `SELECT last_seq FROM topology_meta WHERE workspace_id=?`, ws).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if last != st.seq {
			return errSeqMoved
		}
		for _, c := range changes {
			next.seq++
			if _, err := tx.ExecContext(ctx, `INSERT INTO topology_changes (workspace_id, seq, at, op, object_id, body) VALUES (?, ?, ?, ?, ?, ?)`,
				ws, next.seq, at, c.Op, c.Object, string(c.Body)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO topology_meta (workspace_id, last_seq) VALUES (?, ?)
			ON CONFLICT (workspace_id) DO UPDATE SET last_seq=excluded.last_seq`, ws, next.seq); err != nil {
			return err
		}
		if !needCP {
			return nil
		}
		body, digest, err := g.Encode()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO topology_checkpoints (workspace_id, seq, at, digest, body) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (workspace_id, seq) DO UPDATE SET at=excluded.at, digest=excluded.digest, body=excluded.body`, ws, next.seq, at, digest, string(body)); err != nil {
			return err
		}
		next.cpSeq, next.cpAt = next.seq, now
		res.Checkpoint = true
		// Retention: drop checkpoints older than the window except the
		// newest, then the changes no kept checkpoint needs.
		cut := timefmt.Format(now.Add(-r.Retention))
		if _, err := tx.ExecContext(ctx, `DELETE FROM topology_checkpoints WHERE workspace_id=? AND at < ? AND seq < ?`, ws, cut, next.seq); err != nil {
			return err
		}
		// Changes stay for the retention window (the change log is also
		// the audit of structural changes) and while a kept checkpoint
		// needs them.
		_, err = tx.ExecContext(ctx, `DELETE FROM topology_changes WHERE workspace_id=? AND at < ? AND seq <= (SELECT min(seq) FROM topology_checkpoints WHERE workspace_id=?)`, ws, cut, ws)
		return err
	})
	if err != nil {
		return res, nil, err
	}
	res.Seq = next.seq
	return res, next, nil
}

// replay rebuilds the graph at time at ("" = latest): the newest checkpoint
// at or before at (digest verified) plus the later changes up to at.
func replay(ctx context.Context, tx *sql.Tx, ws, at string) (Graph, int64, int64, time.Time, error) {
	q := `SELECT seq, at, digest, body FROM topology_checkpoints WHERE workspace_id=? ORDER BY seq DESC LIMIT 1`
	args := []any{ws}
	if at != "" {
		q = `SELECT seq, at, digest, body FROM topology_checkpoints WHERE workspace_id=? AND at <= ? ORDER BY seq DESC LIMIT 1`
		args = append(args, at)
	}
	var cpSeq int64
	var cpAt, digest, body string
	if err := tx.QueryRowContext(ctx, q, args...).Scan(&cpSeq, &cpAt, &digest, &body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Graph{}, 0, 0, time.Time{}, apperr.New(apperr.CodeNotFound, "no topology checkpoint at or before the requested time")
		}
		return Graph{}, 0, 0, time.Time{}, err
	}
	g, err := decode([]byte(body))
	if err != nil {
		return g, 0, 0, time.Time{}, err
	}
	if _, d, err := g.Encode(); err != nil || d != digest {
		return g, 0, 0, time.Time{}, errors.New("topology checkpoint digest mismatch")
	}
	cq := `SELECT seq, op, object_id, body FROM topology_changes WHERE workspace_id=? AND seq > ? ORDER BY seq`
	cargs := []any{ws, cpSeq}
	if at != "" {
		cq = `SELECT seq, op, object_id, body FROM topology_changes WHERE workspace_id=? AND seq > ? AND at <= ? ORDER BY seq`
		cargs = append(cargs, at)
	}
	rows, err := tx.QueryContext(ctx, cq, cargs...)
	if err != nil {
		return g, 0, 0, time.Time{}, err
	}
	defer rows.Close()
	seq := cpSeq
	for rows.Next() {
		var c Change
		var b string
		if err := rows.Scan(&c.Seq, &c.Op, &c.Object, &b); err != nil {
			return g, 0, 0, time.Time{}, err
		}
		if c.Seq != seq+1 {
			return g, 0, 0, time.Time{}, errors.New("topology change log has a gap")
		}
		c.Body = []byte(b)
		if err := Apply(g, c); err != nil {
			return g, 0, 0, time.Time{}, err
		}
		seq = c.Seq
	}
	t, _ := timefmt.Parse(cpAt)
	return g, seq, cpSeq, t, rows.Err()
}

// At replays the graph of ws at t (bounded by retention).
func (r *Recorder) At(ctx context.Context, ws string, t time.Time) (Graph, int64, error) {
	var g Graph
	var seq int64
	err := r.Store.Read(ctx, func(tx *sql.Tx) error {
		var err error
		g, seq, _, _, err = replay(ctx, tx, ws, timefmt.Format(t))
		return err
	})
	return g, seq, err
}

// MaxChangesPage bounds one page of the change log.
const MaxChangesPage = 500

// Changes pages the change log after seq.
func (r *Recorder) Changes(ctx context.Context, ws string, after int64) ([]Change, bool, error) {
	var out []Change
	err := r.Store.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT seq, at, op, object_id, body FROM topology_changes WHERE workspace_id=? AND seq > ? ORDER BY seq LIMIT ?`,
			ws, after, MaxChangesPage+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c Change
			var b string
			if err := rows.Scan(&c.Seq, &c.At, &c.Op, &c.Object, &b); err != nil {
				return err
			}
			c.Body = []byte(b)
			out = append(out, c)
		}
		return rows.Err()
	})
	more := len(out) > MaxChangesPage
	if more {
		out = out[:MaxChangesPage]
	}
	return out, more, err
}

// Forget drops the in-memory state of ws (deactivation).
func (r *Recorder) Forget(ws string) {
	r.mu.Lock()
	delete(r.state, ws)
	r.mu.Unlock()
}
