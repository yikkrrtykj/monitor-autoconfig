package notify

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Channel is the resolved notification configuration of one Workspace
// (secrets already opened; never logged or returned by an API).
type Channel struct {
	// Enabled: Feishu delivery is configured and switched on.
	Enabled    bool
	Endpoint   Endpoint
	SignSecret string
	Mentions   []string
	Language   string
	EventName  string
	Rules      Rules
}

// Scope is one Workspace to evaluate.
type Scope struct {
	ID     string
	Active bool
}

// Delivery states.
const (
	DeliveryPending                 = "pending"
	DeliverySending                 = "sending"
	DeliverySent                    = "sent"
	DeliveryFailed                  = "failed"
	DeliveryUncertain               = "uncertain"
	DeliverySuppressedShadow        = "suppressed_shadow"
	DeliverySuppressedDisabled      = "suppressed_disabled"
	DeliverySuppressedLifecycle     = "suppressed_lifecycle"
	DeliverySuppressedTargetChanged = "suppressed_target_changed"
)

// LifecycleInfo describes a Workspace's current lifecycle state and generation.
type LifecycleInfo struct {
	State      string
	Generation int64
}

// Service evaluates signals and delivers notifications.
//
// Delivery guarantee: HTTP webhook calls to Feishu are NOT strictly
// exactly-once under transport timeout/ambiguous response or post-send
// persistence crash windows; uncertain rows fail closed to state='uncertain'
// instead of automatically resending.
type Service struct {
	Store *storage.Store
	// Transport posts cards; in shadow mode or when NotificationsDisabled is
	// true it is ignored and nothing leaves the process.
	Transport Transport
	// Shadow is the instance's hard shadow-mode ban (config shadow_mode).
	Shadow bool
	// NotificationsDisabled suppresses all outbound deliveries even outside
	// shadow mode unless explicitly enabled in instance config.
	NotificationsDisabled bool
	// Scopes lists the Workspaces (active ones are evaluated with
	// signals; inactive ones with none, so their alerts withdraw).
	Scopes func(ctx context.Context) ([]Scope, error)
	// Channel resolves a Workspace's configuration at use time.
	Channel func(ctx context.Context, ws string) (Channel, error)
	// Lifecycle returns the Workspace's current lifecycle state/generation.
	Lifecycle func(ctx context.Context, ws string) (LifecycleInfo, error)
	// Signals returns the current signals of an active Workspace.
	Signals func(ws string, now time.Time) []Signal
	// Audit records test requests and configuration-relevant outcomes.
	Audit func(ctx context.Context, actor, ws, action, object, result string, detail map[string]any)
	// PersistHook is an optional test hook invoked inside the post-send DB
	// write transaction before commit.
	PersistHook func(ctx context.Context, ws, id, nextState string) error

	MaxAttempts   int
	RetryBase     time.Duration
	MaxAge        time.Duration
	SendTimeout   time.Duration
	WorkerID      string
	MaxConcurrent int
	LeaseDuration time.Duration

	mu     sync.Mutex
	states map[string]map[string]State
	stats  Stats
}

// Stats are process counters (System Health).
type Stats struct {
	Evaluations     int64  `json:"evaluations"`
	Fired           int64  `json:"fired"`
	Resolved        int64  `json:"resolved"`
	Withdrawn       int64  `json:"withdrawn"`
	Sent            int64  `json:"sent"`
	Failed          int64  `json:"failed"`
	Uncertain       int64  `json:"uncertain"`
	Suppressed      int64  `json:"suppressed"`
	PersistFailures int64  `json:"persist_failures"`
	LastError       string `json:"last_error,omitempty"`
}

type resolvedConfig struct {
	maxAttempts   int
	retryBase     time.Duration
	maxAge        time.Duration
	sendTimeout   time.Duration
	workerID      string
	maxConcurrent int
	lease         time.Duration
}

func (s *Service) defaults() resolvedConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.MaxAttempts <= 0 {
		s.MaxAttempts = 5
	}
	if s.RetryBase <= 0 {
		s.RetryBase = 2 * time.Second
	}
	if s.MaxAge <= 0 {
		s.MaxAge = 10 * time.Minute
	}
	if s.SendTimeout <= 0 {
		s.SendTimeout = 8 * time.Second
	}
	if s.WorkerID == "" {
		s.WorkerID = newID("nw")
	}
	if s.MaxConcurrent <= 0 {
		s.MaxConcurrent = 4
	}
	if s.LeaseDuration <= 0 {
		lease := 3 * s.SendTimeout
		if lease < 30*time.Second {
			lease = 30 * time.Second
		}
		s.LeaseDuration = lease
	}
	return resolvedConfig{
		maxAttempts:   s.MaxAttempts,
		retryBase:     s.RetryBase,
		maxAge:        s.MaxAge,
		sendTimeout:   s.SendTimeout,
		workerID:      s.WorkerID,
		maxConcurrent: s.MaxConcurrent,
		lease:         s.LeaseDuration,
	}
}

// Stats returns a copy of the counters.
func (s *Service) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// RecoverInFlight moves any stale state='sending' deliveries left by an
// earlier worker (crash/restart) to state='uncertain' so they are never
// automatically re-sent without operator inspection.
func (s *Service) RecoverInFlight(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now()
	}
	cfg := s.defaults()
	var recovered int64
	err := s.Store.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE notification_deliveries
			SET state=?, next_attempt_at=NULL,
				last_error=coalesce(nullif(last_error, ''), 'interrupted_in_flight'),
				claimed_by=NULL, claimed_at=NULL, lease_until=NULL, updated_at=?
			WHERE state=? AND (claimed_by IS NULL OR claimed_by <> ?)`,
			DeliveryUncertain, timefmt.Format(now), DeliverySending, cfg.workerID)
		if err != nil {
			return err
		}
		recovered, _ = res.RowsAffected()
		return nil
	})
	if err == nil && recovered > 0 {
		s.mu.Lock()
		s.stats.Uncertain += recovered
		s.stats.LastError = "interrupted_in_flight"
		s.mu.Unlock()
	}
	return recovered, err
}

// Run evaluates and dispatches every interval until ctx ends.
func (s *Service) Run(ctx context.Context, interval time.Duration, onErr func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Tick(ctx, time.Now()); err != nil && ctx.Err() == nil && onErr != nil {
				onErr(err)
			}
		}
	}
}

// Tick evaluates every Workspace, then delivers due notifications.
func (s *Service) Tick(ctx context.Context, now time.Time) error {
	s.defaults()
	scopes, err := s.Scopes(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, sc := range scopes {
		if err := s.Evaluate(ctx, sc, now); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", sc.ID, err))
		}
	}
	if err := s.Dispatch(ctx, now); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Service) resolveLifecycleGen(ctx context.Context, ws string) int64 {
	if s.Lifecycle == nil {
		return 0
	}
	if lc, err := s.Lifecycle(ctx, ws); err == nil && lc.Generation > 0 {
		return lc.Generation
	}
	return 0
}

// Evaluate runs one evaluation of a Workspace and persists the result.
func (s *Service) Evaluate(ctx context.Context, sc Scope, now time.Time) error {
	s.defaults()
	ch, err := s.Channel(ctx, sc.ID)
	if err != nil {
		return err
	}
	var sigs []Signal
	if sc.Active && s.Signals != nil {
		sigs = s.Signals(sc.ID, now)
	}
	prev, err := s.load(ctx, sc.ID)
	if err != nil {
		return err
	}
	next, trans := Step(prev, sigs, ch.Rules, now)
	changed := changedStates(prev, next)
	if len(changed) == 0 && len(trans) == 0 {
		s.mu.Lock()
		s.stats.Evaluations++
		s.mu.Unlock()
		return nil
	}
	var lifecycleGen int64
	if len(trans) > 0 {
		lifecycleGen = s.resolveLifecycleGen(ctx, sc.ID)
	}
	err = s.Store.Write(ctx, func(tx *sql.Tx) error {
		for _, tr := range trans {
			if err := s.persistTransition(ctx, tx, sc.ID, ch, lifecycleGen, tr, next); err != nil {
				return err
			}
		}
		for _, key := range changed {
			st, ok := next[key]
			if !ok {
				if _, err := tx.ExecContext(ctx, `DELETE FROM alert_states WHERE workspace_id=? AND key=?`, sc.ID, key); err != nil {
					return err
				}
				continue
			}
			if err := upsertState(ctx, tx, sc.ID, st, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// The cache is dropped: the next evaluation reloads the durable
		// state, so a failed write never loses or repeats a transition.
		s.mu.Lock()
		delete(s.states, sc.ID)
		s.stats.LastError = "persist"
		s.mu.Unlock()
		return err
	}
	s.mu.Lock()
	if s.states == nil {
		s.states = map[string]map[string]State{}
	}
	s.states[sc.ID] = next
	s.stats.Evaluations++
	for _, tr := range trans {
		switch tr.Kind {
		case TransitionFiring:
			s.stats.Fired++
		case TransitionResolved:
			s.stats.Resolved++
		case TransitionWithdrawn:
			s.stats.Withdrawn++
		}
	}
	s.mu.Unlock()
	return nil
}

// persistTransition writes the event change and, for firing / resolved,
// exactly one delivery (unique per event and kind).
func (s *Service) persistTransition(ctx context.Context, tx *sql.Tx, ws string, ch Channel, lifecycleGen int64, tr Transition, next map[string]State) error {
	st := tr.State
	at := timefmt.Format(tr.At)
	detail, _ := json.Marshal(boundDetail(st.Detail))
	switch tr.Kind {
	case TransitionFiring:
		id := newID("ae")
		if _, err := tx.ExecContext(ctx, `INSERT INTO alert_events (workspace_id, id, key, category, subject, detail, problem_since, opened_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, ws, id, st.Key, st.Category, clip(st.Subject, 512), string(detail), timefmt.Format(st.ProblemSince), at); err != nil {
			return err
		}
		st.EventID = id
		next[st.Key] = st
		return s.insertDelivery(ctx, tx, ws, id, "firing", ch, lifecycleGen, st, tr.At, "system")
	case TransitionResolved, TransitionWithdrawn:
		resolution := "recovered"
		if tr.Kind == TransitionWithdrawn {
			resolution = "withdrawn"
		}
		if st.EventID == "" {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE alert_events SET resolved_at=?, resolution=? WHERE workspace_id=? AND id=? AND resolved_at IS NULL`,
			at, resolution, ws, st.EventID); err != nil {
			return err
		}
		if tr.Kind == TransitionResolved {
			return s.insertDelivery(ctx, tx, ws, st.EventID, "resolved", ch, lifecycleGen, st, tr.At, "system")
		}
	}
	return nil
}

func (s *Service) insertDelivery(ctx context.Context, tx *sql.Tx, ws, eventID, kind string, ch Channel, lifecycleGen int64, st State, at time.Time, actor string) error {
	_, _, _, err := s.insertDeliveryRow(ctx, tx, ws, eventID, kind, ch, lifecycleGen, st, at, actor, nil)
	return err
}

func (s *Service) insertDeliveryRow(ctx context.Context, tx *sql.Tx, ws, eventID, kind string, ch Channel, lifecycleGen int64, st State, at time.Time, actor string, claimCfg *resolvedConfig) (id, state string, msg Message, err error) {
	msg = Message{Kind: kind, Workspace: ws, EventName: ch.EventName, Category: st.Category, Subject: st.Subject,
		Since: st.ProblemSince, At: at, Detail: boundDetail(st.Detail)}
	payload, err := json.Marshal(msg)
	if err != nil {
		return "", "", Message{}, err
	}
	state = DeliveryPending
	switch {
	case s.Shadow:
		state = DeliverySuppressedShadow
	case s.NotificationsDisabled || !ch.Enabled:
		state = DeliverySuppressedDisabled
	}
	var ev any
	if eventID != "" {
		ev = eventID
	}
	nowStr := timefmt.Format(at)
	var next, claimedBy, claimedAt, leaseUntil, lastErr any
	if state == DeliveryPending && claimCfg != nil {
		state = DeliverySending
		claimedBy = claimCfg.workerID
		claimedAt = nowStr
		leaseUntil = timefmt.Format(at.Add(claimCfg.lease))
	} else if state == DeliveryPending {
		next = nowStr
	}
	if s.NotificationsDisabled && state == DeliverySuppressedDisabled {
		lastErr = "notifications_disabled"
	}
	fp := TargetFingerprint(ws, ch.Endpoint)
	id = newID("nd")
	_, err = tx.ExecContext(ctx, `INSERT INTO notification_deliveries
		(workspace_id, id, event_id, kind, channel, state, lifecycle_generation, target_fingerprint, claimed_by, claimed_at, lease_until, next_attempt_at, last_error, payload, created_by, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'feishu', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		ws, id, ev, kind, state, lifecycleGen, fp, claimedBy, claimedAt, leaseUntil, next, lastErr, string(payload), actor, nowStr, nowStr)
	return id, state, msg, err
}

type due struct {
	ws, id, kind, targetFingerprint string
	attempts                        int
	lifecycleGen                    int64
	created                         time.Time
	msg                             Message
}

func (s *Service) claimDue(ctx context.Context, cfg resolvedConfig, now time.Time) ([]due, error) {
	nowStr := timefmt.Format(now)
	leaseUntil := timefmt.Format(now.Add(cfg.lease))
	var claimed []due
	var expired int64
	err := s.Store.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE notification_deliveries
			SET state=?, next_attempt_at=NULL,
				last_error=coalesce(nullif(last_error, ''), 'lease_expired'),
				claimed_by=NULL, claimed_at=NULL, lease_until=NULL, updated_at=?
			WHERE state=? AND lease_until IS NOT NULL AND lease_until <= ?`,
			DeliveryUncertain, nowStr, DeliverySending, nowStr)
		if err != nil {
			return err
		}
		expired, _ = res.RowsAffected()

		rows, err := tx.QueryContext(ctx, `SELECT workspace_id, id, kind, attempts, lifecycle_generation, target_fingerprint, created_at, payload
			FROM notification_deliveries
			WHERE state=? AND next_attempt_at <= ?
			ORDER BY next_attempt_at, rowid LIMIT 32`, DeliveryPending, nowStr)
		if err != nil {
			return err
		}
		var candidates []due
		for rows.Next() {
			var d due
			var created, payload string
			if err := rows.Scan(&d.ws, &d.id, &d.kind, &d.attempts, &d.lifecycleGen, &d.targetFingerprint, &created, &payload); err != nil {
				rows.Close()
				return err
			}
			d.created, _ = timefmt.Parse(created)
			_ = json.Unmarshal([]byte(payload), &d.msg)
			candidates = append(candidates, d)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, d := range candidates {
			res, err := tx.ExecContext(ctx, `UPDATE notification_deliveries
				SET state=?, claimed_by=?, claimed_at=?, lease_until=?, updated_at=?
				WHERE workspace_id=? AND id=? AND state=?`,
				DeliverySending, cfg.workerID, nowStr, leaseUntil, nowStr, d.ws, d.id, DeliveryPending)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				claimed = append(claimed, d)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if expired > 0 {
		s.mu.Lock()
		s.stats.Uncertain += expired
		s.stats.LastError = "lease_expired"
		s.mu.Unlock()
	}
	return claimed, nil
}

// Dispatch claims and sends due pending deliveries using bounded concurrency.
func (s *Service) Dispatch(ctx context.Context, now time.Time) error {
	if now.IsZero() {
		now = time.Now()
	}
	cfg := s.defaults()
	list, err := s.claimDue(ctx, cfg, now)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}
	workers := cfg.maxConcurrent
	if workers > len(list) {
		workers = len(list)
	}
	ch := make(chan due, len(list))
	for _, d := range list {
		ch <- d
	}
	close(ch)
	var errsMu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for d := range ch {
				if _, derr := s.deliverClaimed(ctx, cfg, d, now); derr != nil {
					errsMu.Lock()
					errs = append(errs, derr)
					errsMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (s *Service) checkLifecycleFence(ctx context.Context, d due) (string, bool) {
	if s.Lifecycle == nil {
		return "", true
	}
	lc, err := s.Lifecycle(ctx, d.ws)
	if err != nil {
		return "lifecycle_unavailable", false
	}
	if d.lifecycleGen > 0 && lc.Generation != d.lifecycleGen {
		return "lifecycle_changed", false
	}
	if d.kind != "test" && lc.State != "active" {
		return "lifecycle_" + lc.State, false
	}
	if d.kind == "test" && (lc.State == "archived" || lc.State == "deleted" || lc.State == "template") {
		return "lifecycle_" + lc.State, false
	}
	return "", true
}

// deliverClaimed executes pre-send fencing, optionally posts via Transport,
// and persists the settled/retry outcome under the worker's claim lease.
func (s *Service) deliverClaimed(ctx context.Context, cfg resolvedConfig, d due, now time.Time) (string, error) {
	state, code := DeliveryPending, ""
	var next any
	suppressed := false
	attempts := d.attempts

	switch {
	case s.Shadow:
		state, suppressed = DeliverySuppressedShadow, true
	case s.NotificationsDisabled:
		state, code, suppressed = DeliverySuppressedDisabled, "notifications_disabled", true
	default:
		if lcode, ok := s.checkLifecycleFence(ctx, d); !ok {
			state, code, suppressed = DeliverySuppressedLifecycle, lcode, true
			break
		}
		ch, err := s.Channel(ctx, d.ws)
		if err != nil || !ch.Enabled {
			state, suppressed = DeliverySuppressedDisabled, true
			break
		}
		if d.targetFingerprint != "" && TargetFingerprint(d.ws, ch.Endpoint) != d.targetFingerprint {
			state, code, suppressed = DeliverySuppressedTargetChanged, "target_changed", true
			break
		}
		msg := d.msg
		msg.Mentions, msg.Language, msg.EventName = ch.Mentions, ch.Language, ch.EventName
		sendCtx, cancel := context.WithTimeout(ctx, cfg.sendTimeout)
		perr := s.Transport.Post(sendCtx, ch.Endpoint, ch.SignSecret, Card(msg))
		cancel()
		attempts++
		var de *DeliveryError
		switch {
		case perr == nil:
			state = DeliverySent
		case errors.As(perr, &de):
			code = de.Code
			switch {
			case de.Uncertain:
				state = DeliveryUncertain
			case de.Retry && attempts < cfg.maxAttempts && now.Sub(d.created) < cfg.maxAge:
				state = DeliveryPending
				next = timefmt.Format(now.Add(cfg.retryBase << (attempts - 1)))
			default:
				state = DeliveryFailed
			}
		default:
			code, state = "error", DeliveryFailed
		}
	}

	var lastErr any
	if code != "" {
		lastErr = clip(code, 128)
	}
	var persistErr error
	for attempt := 0; attempt < 3; attempt++ {
		wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		persistErr = s.Store.Write(wctx, func(tx *sql.Tx) error {
			if s.PersistHook != nil {
				if herr := s.PersistHook(wctx, d.ws, d.id, state); herr != nil {
					return herr
				}
			}
			res, err := tx.ExecContext(wctx, `UPDATE notification_deliveries
				SET state=?, attempts=?, next_attempt_at=?, last_error=?, claimed_by=NULL, claimed_at=NULL, lease_until=NULL, updated_at=?
				WHERE workspace_id=? AND id=? AND state=? AND claimed_by=?`,
				state, attempts, next, lastErr, timefmt.Format(now), d.ws, d.id, DeliverySending, cfg.workerID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return errors.New("delivery_claim_lost")
			}
			return nil
		})
		cancel()
		if persistErr == nil {
			break
		}
		if attempt < 2 {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if persistErr != nil {
		s.mu.Lock()
		s.stats.PersistFailures++
		s.stats.LastError = "persist_after_send"
		s.mu.Unlock()
		return DeliverySending, persistErr
	}

	s.mu.Lock()
	switch {
	case state == DeliverySent:
		s.stats.Sent++
	case state == DeliveryFailed:
		s.stats.Failed++
		s.stats.LastError = code
	case state == DeliveryUncertain:
		s.stats.Uncertain++
		s.stats.LastError = code
	case suppressed:
		s.stats.Suppressed++
	}
	s.mu.Unlock()
	return state, nil
}

// Test records a test notification requested by actor and attempts it at
// once under an exclusive sending claim so concurrent Dispatch cannot race it.
// In shadow or notifications-disabled mode it is recorded suppressed and never sent.
func (s *Service) Test(ctx context.Context, ws, actor string, now time.Time) (Delivery, error) {
	if now.IsZero() {
		now = time.Now()
	}
	cfg := s.defaults()
	ch, err := s.Channel(ctx, ws)
	if err != nil {
		return Delivery{}, err
	}
	lifecycleGen := s.resolveLifecycleGen(ctx, ws)
	var id, initialState string
	var msg Message
	err = s.Store.Write(ctx, func(tx *sql.Tx) error {
		var werr error
		id, initialState, msg, werr = s.insertDeliveryRow(ctx, tx, ws, "", "test", ch, lifecycleGen, State{Category: CategoryInfra, ProblemSince: now}, now, actor, &cfg)
		return werr
	})
	if err != nil {
		return Delivery{}, err
	}
	if initialState == DeliverySending {
		item := due{
			ws:                ws,
			id:                id,
			kind:              "test",
			targetFingerprint: TargetFingerprint(ws, ch.Endpoint),
			lifecycleGen:      lifecycleGen,
			created:           now,
			msg:               msg,
		}
		if _, err := s.deliverClaimed(ctx, cfg, item, now); err != nil {
			return Delivery{}, err
		}
	}
	d, err := s.delivery(ctx, ws, id)
	if err != nil {
		return Delivery{}, err
	}
	if s.Audit != nil {
		// The request is audited as success when it was recorded and not
		// failed/uncertain/stuck (sent, or suppressed); delivery state is in detail.
		result := "success"
		switch d.State {
		case DeliveryFailed, DeliveryPending, DeliverySending, DeliveryUncertain:
			result = "failure"
		}
		s.Audit(ctx, actor, ws, "notification.test", id, result, map[string]any{"state": d.State, "error": d.LastError})
	}
	return d, nil
}

// Delivery is the API view of one delivery (no payload secrets: the
// payload never contains any).
type Delivery struct {
	ID          string  `json:"id"`
	EventID     *string `json:"event_id"`
	Kind        string  `json:"kind"`
	Channel     string  `json:"channel"`
	State       string  `json:"state"`
	Attempts    int     `json:"attempts"`
	NextAttempt *string `json:"next_attempt_at"`
	LastError   *string `json:"last_error"`
	CreatedBy   string  `json:"created_by"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
	payload     []byte
}

func (s *Service) delivery(ctx context.Context, ws, id string) (Delivery, error) {
	var d Delivery
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT id, event_id, kind, channel, state, attempts, next_attempt_at, last_error, created_by, created_at, updated_at, payload
			FROM notification_deliveries WHERE workspace_id=? AND id=?`, ws, id).Scan(&d.ID, &d.EventID, &d.Kind, &d.Channel, &d.State, &d.Attempts,
			&d.NextAttempt, &d.LastError, &d.CreatedBy, &d.CreatedAt, &d.UpdatedAt, &d.payload)
	})
	return d, err
}

// Deliveries lists the newest deliveries of ws (limit 1-500).
func (s *Service) Deliveries(ctx context.Context, ws string, limit int) ([]Delivery, error) {
	limit = clampLimit(limit)
	out := []Delivery{}
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, event_id, kind, channel, state, attempts, next_attempt_at, last_error, created_by, created_at, updated_at
			FROM notification_deliveries WHERE workspace_id=? ORDER BY created_at DESC, rowid DESC LIMIT ?`, ws, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d Delivery
			if err := rows.Scan(&d.ID, &d.EventID, &d.Kind, &d.Channel, &d.State, &d.Attempts, &d.NextAttempt, &d.LastError, &d.CreatedBy, &d.CreatedAt, &d.UpdatedAt); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// Event is the API view of one alert event.
type Event struct {
	ID           string            `json:"id"`
	Key          string            `json:"key"`
	Category     string            `json:"category"`
	Subject      string            `json:"subject"`
	Detail       map[string]string `json:"detail"`
	ProblemSince string            `json:"problem_since"`
	OpenedAt     string            `json:"opened_at"`
	ResolvedAt   *string           `json:"resolved_at"`
	Resolution   *string           `json:"resolution"`
	// Phase is the current evaluation phase of an open event.
	Phase string `json:"phase,omitempty"`
}

// Events lists the newest events of ws (open first).
func (s *Service) Events(ctx context.Context, ws string, limit int) ([]Event, error) {
	limit = clampLimit(limit)
	out := []Event{}
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT e.id, e.key, e.category, e.subject, e.detail, e.problem_since, e.opened_at, e.resolved_at, e.resolution, coalesce(s.phase, '')
			FROM alert_events e LEFT JOIN alert_states s ON s.workspace_id=e.workspace_id AND s.event_id=e.id
			WHERE e.workspace_id=? ORDER BY (e.resolved_at IS NULL) DESC, e.opened_at DESC, e.rowid DESC LIMIT ?`, ws, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e Event
			var detail string
			if err := rows.Scan(&e.ID, &e.Key, &e.Category, &e.Subject, &detail, &e.ProblemSince, &e.OpenedAt, &e.ResolvedAt, &e.Resolution, &e.Phase); err != nil {
				return err
			}
			_ = json.Unmarshal([]byte(detail), &e.Detail)
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// Prune keeps the newest maxRows resolved events and settled deliveries of
// ws (open events and pending/sending deliveries are never pruned).
func (s *Service) Prune(ctx context.Context, ws string, maxRows int) (int64, error) {
	var n int64
	err := s.Store.Write(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `DELETE FROM alert_events WHERE workspace_id=? AND resolved_at IS NOT NULL AND rowid NOT IN
			(SELECT rowid FROM alert_events WHERE workspace_id=? ORDER BY opened_at DESC LIMIT ?)`, ws, ws, maxRows)
		if err != nil {
			return err
		}
		a, _ := r.RowsAffected()
		r, err = tx.ExecContext(ctx, `DELETE FROM notification_deliveries WHERE workspace_id=? AND state NOT IN ('pending', 'sending') AND rowid NOT IN
			(SELECT rowid FROM notification_deliveries WHERE workspace_id=? ORDER BY created_at DESC LIMIT ?)`, ws, ws, maxRows)
		if err != nil {
			return err
		}
		b, _ := r.RowsAffected()
		n = a + b
		return nil
	})
	return n, err
}

func clampLimit(n int) int {
	if n <= 0 || n > 500 {
		return 100
	}
	return n
}

// load returns the cached states of ws, reading them on first use.
func (s *Service) load(ctx context.Context, ws string) (map[string]State, error) {
	s.mu.Lock()
	if st, ok := s.states[ws]; ok {
		s.mu.Unlock()
		return st, nil
	}
	s.mu.Unlock()
	out := map[string]State{}
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT s.key, s.category, s.subject, s.phase, s.problem_since, s.ok_since, s.unknown_since, coalesce(s.event_id, ''), coalesce(e.detail, '{}')
			FROM alert_states s LEFT JOIN alert_events e ON e.workspace_id=s.workspace_id AND e.id=s.event_id WHERE s.workspace_id=?`, ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var st State
			var since string
			var ok, unk *string
			var detail string
			if err := rows.Scan(&st.Key, &st.Category, &st.Subject, &st.Phase, &since, &ok, &unk, &st.EventID, &detail); err != nil {
				return err
			}
			st.ProblemSince, _ = timefmt.Parse(since)
			st.OKSince, st.UnknownSince = parsePtr(ok), parsePtr(unk)
			_ = json.Unmarshal([]byte(detail), &st.Detail)
			out[st.Key] = st
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.states == nil {
		s.states = map[string]map[string]State{}
	}
	s.states[ws] = out
	s.mu.Unlock()
	return out, nil
}

// Forget drops the cached states of ws (after an archive restore or a
// Workspace removal the durable rows are authoritative).
func (s *Service) Forget(ws string) {
	s.mu.Lock()
	delete(s.states, ws)
	s.mu.Unlock()
}

func upsertState(ctx context.Context, tx *sql.Tx, ws string, st State, now time.Time) error {
	var ev any
	if st.EventID != "" {
		ev = st.EventID
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO alert_states (workspace_id, key, category, subject, phase, problem_since, ok_since, unknown_since, event_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (workspace_id, key) DO UPDATE SET subject=excluded.subject, phase=excluded.phase, problem_since=excluded.problem_since,
			ok_since=excluded.ok_since, unknown_since=excluded.unknown_since, event_id=excluded.event_id, updated_at=excluded.updated_at`,
		ws, st.Key, st.Category, clip(st.Subject, 512), st.Phase, timefmt.Format(st.ProblemSince), fmtPtr(st.OKSince), fmtPtr(st.UnknownSince), ev, timefmt.Format(now))
	return err
}

// changedStates lists keys whose stored row must change (sorted).
func changedStates(prev, next map[string]State) []string {
	var out []string
	for k, n := range next {
		p, ok := prev[k]
		if !ok || p.Phase != n.Phase || !p.ProblemSince.Equal(n.ProblemSince) || !eqPtr(p.OKSince, n.OKSince) ||
			!eqPtr(p.UnknownSince, n.UnknownSince) || p.EventID != n.EventID || p.Subject != n.Subject {
			out = append(out, k)
		}
	}
	for k := range prev {
		if _, ok := next[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func eqPtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func fmtPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return timefmt.Format(*t)
}

func parsePtr(s *string) *time.Time {
	if s == nil {
		return nil
	}
	t, err := timefmt.Parse(*s)
	if err != nil {
		return nil
	}
	return &t
}

// boundDetail keeps at most 8 entries of at most 128 bytes.
func boundDetail(d map[string]string) map[string]string {
	if len(d) == 0 {
		return map[string]string{}
	}
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]string{}
	for _, k := range keys {
		if len(out) == 8 {
			break
		}
		out[clip(k, 32)] = clip(d[k], 128)
	}
	return out
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func newID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}
