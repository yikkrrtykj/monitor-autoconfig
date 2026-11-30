// Package snapshot builds versioned, read-only Workspace snapshots.
//
// Two dimensions are kept apart (DATA-MODEL.md "Workspace、健康与配置事务补充"):
// network health (Normal/Degraded/Critical/Unknown) and monitoring coverage
// (complete/partial/none with per-source freshness). A confirmed fault is
// reported even while other targets are blind. Player Ping and AP ICMP /
// controller state are counted separately and never change the infrastructure
// denominator (V1 rules 1 and 2). Missing or stale data is null/unknown,
// never 0.
package snapshot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// Schema is the snapshot document version.
const Schema = 1

// Sources the snapshot evaluates.
var Sources = []string{"icmp", "snmp", "unpoller", "player_ping"}

// infraRoles are the device roles counted in infrastructure health.
var infraRoles = map[string]bool{"core": true, "firewall": true, "stage": true, "access": true}

// criticalRoles escalate a confirmed outage to Critical.
var criticalRoles = map[string]bool{"core": true, "firewall": true}

// SourceStatus is the freshness of one source.
type SourceStatus struct {
	Source        string  `json:"source"`
	CollectedAt   *string `json:"collected_at"`
	Freshness     string  `json:"freshness"` // fresh, stale, unknown
	Status        string  `json:"status"`    // ok, error, missing
	MissingReason string  `json:"missing_reason,omitempty"`
}

// Count distinguishes a real number (including 0) from unknown.
type Count struct {
	Value  *int   `json:"value"`
	Status string `json:"status"` // observed, unknown
}

func observed(n int) Count { return Count{Value: &n, Status: "observed"} }

var unknownCount = Count{Status: "unknown"}

// TargetRef identifies an infrastructure target in the snapshot.
type TargetRef struct {
	DeviceID string `json:"device_id"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	State    string `json:"state"` // up, down, unknown
}

// Infra is the infrastructure health section.
type Infra struct {
	Total   int         `json:"total"`
	Up      int         `json:"up"`
	Down    int         `json:"down"`
	Unknown int         `json:"unknown"`
	Targets []TargetRef `json:"targets"`
}

// Coverage is the monitoring-trust dimension.
type Coverage struct {
	State        string         `json:"state"` // complete, partial, none
	BlindTargets int            `json:"blind_targets"`
	Sources      []SourceStatus `json:"sources"`
}

// Modules reports configured feature state.
type Modules struct {
	RemoteOB     string `json:"remote_ob"`
	BusinessVLAN string `json:"business_vlan"`
}

// Body is the content-addressed part of a snapshot.
type Body struct {
	Schema        int      `json:"schema"`
	WorkspaceID   string   `json:"workspace_id"`
	NetworkHealth string   `json:"network_health"`
	Coverage      Coverage `json:"coverage"`
	Infra         Infra    `json:"infra"`
	APs           struct {
		ControllerOnline  Count `json:"controller_online"`
		ControllerOffline Count `json:"controller_offline"`
		ICMPUp            Count `json:"icmp_up"`
		ICMPDown          Count `json:"icmp_down"`
	} `json:"access_points"`
	Players struct {
		Online  Count `json:"online"`
		Offline Count `json:"offline"`
	} `json:"players"`
	Modules     Modules `json:"modules"`
	StageLayout string  `json:"stage_layout"`
	StageGroups [][]int `json:"stage_groups"`
}

// Snapshot is a versioned body.
type Snapshot struct {
	Version     int    `json:"version"`
	GeneratedAt string `json:"generated_at"`
	ExpiresAt   string `json:"expires_at"`
	Body
}

// Builder computes and stores snapshots.
type Builder struct {
	store  *storage.Store
	ws     *workspace.Service
	maxAge time.Duration
	ttl    time.Duration
	now    func() time.Time
}

// NewBuilder returns a builder. maxAge decides freshness; ttl bounds reuse.
func NewBuilder(store *storage.Store, ws *workspace.Service, maxAge, ttl time.Duration, now func() time.Time) *Builder {
	if now == nil {
		now = time.Now
	}
	return &Builder{store: store, ws: ws, maxAge: maxAge, ttl: ttl, now: now}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// Compute builds the body from the current state without storing it.
func (b *Builder) Compute(ctx context.Context, wsID string) (Body, error) {
	now := b.now().UTC()
	settings, _, err := b.ws.Settings(ctx, wsID)
	if err != nil {
		return Body{}, err
	}
	body := Body{Schema: Schema, WorkspaceID: wsID, StageLayout: settings.StageLayout, StageGroups: settings.StageGroups,
		Modules: Modules{RemoteOB: settings.RemoteOB.Status(), BusinessVLAN: settings.BusinessVLAN.Status()}}
	if body.StageGroups == nil {
		body.StageGroups = [][]int{}
	}
	err = b.store.Read(ctx, func(tx *sql.Tx) error {
		fresh := map[string]bool{}
		for _, source := range Sources {
			st := SourceStatus{Source: source, Freshness: "unknown", Status: "missing", MissingReason: "never collected"}
			var collected sql.NullString
			var status, reason string
			err := tx.QueryRowContext(ctx, `SELECT collected_at, status, error FROM source_watermarks WHERE workspace_id=? AND source=?`, wsID, source).
				Scan(&collected, &status, &reason)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				st.Status, st.MissingReason = status, reason
				if collected.Valid {
					c := collected.String
					st.CollectedAt = &c
					at, _ := time.Parse(time.RFC3339Nano, c)
					switch {
					case status != "ok":
						st.Freshness = "stale"
						if st.MissingReason == "" {
							st.MissingReason = "last collection failed"
						}
					case now.Sub(at) <= b.maxAge && !at.After(now.Add(b.maxAge)):
						st.Freshness, st.MissingReason = "fresh", ""
						fresh[source] = true
					default:
						st.Freshness, st.MissingReason = "stale", "older than max age"
					}
				}
			}
			body.Coverage.Sources = append(body.Coverage.Sources, st)
		}
		if err := b.infra(ctx, tx, wsID, now, fresh, &body); err != nil {
			return err
		}
		return b.separateCounts(ctx, tx, wsID, now, fresh, &body)
	})
	return body, err
}

func (b *Builder) sampleFresh(sampled string, now time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, sampled)
	return err == nil && now.Sub(at) <= b.maxAge && !at.After(now.Add(b.maxAge))
}

func (b *Builder) infra(ctx context.Context, tx *sql.Tx, wsID string, now time.Time, fresh map[string]bool, body *Body) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, display_name, role, identity_state FROM devices
		WHERE workspace_id=? AND lifecycle <> 'retired' ORDER BY display_name, id`, wsID)
	if err != nil {
		return err
	}
	var targets []TargetRef
	for rows.Next() {
		var t TargetRef
		var identityState string
		if err := rows.Scan(&t.DeviceID, &t.Name, &t.Role, &identityState); err != nil {
			rows.Close()
			return err
		}
		if infraRoles[t.Role] {
			targets = append(targets, t)
		}
	}
	rows.Close()
	body.Infra.Targets = []TargetRef{}
	for _, t := range targets {
		state := "unknown"
		statuses, err := tx.QueryContext(ctx, `SELECT source, state, sampled_at FROM target_status WHERE workspace_id=? AND category='infra' AND target_id=?`, wsID, t.DeviceID)
		if err != nil {
			return err
		}
		for statuses.Next() {
			var source, st, sampled string
			if err := statuses.Scan(&source, &st, &sampled); err != nil {
				statuses.Close()
				return err
			}
			if !fresh[source] || !b.sampleFresh(sampled, now) {
				continue
			}
			if st == "down" {
				state = "down"
			} else if state != "down" {
				state = "up"
			}
		}
		statuses.Close()
		t.State = state
		body.Infra.Targets = append(body.Infra.Targets, t)
		body.Infra.Total++
		switch state {
		case "up":
			body.Infra.Up++
		case "down":
			body.Infra.Down++
		default:
			body.Infra.Unknown++
		}
	}
	critical := false
	for _, t := range body.Infra.Targets {
		if t.State == "down" && criticalRoles[t.Role] {
			critical = true
		}
	}
	switch {
	case body.Infra.Down > 0 && critical:
		body.NetworkHealth = "critical"
	case body.Infra.Down > 0:
		body.NetworkHealth = "degraded"
	case body.Infra.Total == 0 || body.Infra.Unknown > 0:
		body.NetworkHealth = "unknown"
	default:
		body.NetworkHealth = "normal"
	}
	body.Coverage.BlindTargets = body.Infra.Unknown
	switch {
	case body.Infra.Total == 0 || body.Infra.Unknown == body.Infra.Total:
		body.Coverage.State = "none"
	case body.Infra.Unknown > 0 || !fresh["icmp"]:
		body.Coverage.State = "partial"
	default:
		body.Coverage.State = "complete"
	}
	return nil
}

func (b *Builder) separateCounts(ctx context.Context, tx *sql.Tx, wsID string, now time.Time, fresh map[string]bool, body *Body) error {
	countState := func(category, source string) (Count, Count, error) {
		if !fresh[source] {
			return unknownCount, unknownCount, nil
		}
		rows, err := tx.QueryContext(ctx, `SELECT state, sampled_at FROM target_status WHERE workspace_id=? AND category=? AND source=?`, wsID, category, source)
		if err != nil {
			return Count{}, Count{}, err
		}
		defer rows.Close()
		up, down := 0, 0
		for rows.Next() {
			var state, sampled string
			if err := rows.Scan(&state, &sampled); err != nil {
				return Count{}, Count{}, err
			}
			if !b.sampleFresh(sampled, now) {
				continue
			}
			if state == "up" {
				up++
			} else {
				down++
			}
		}
		return observed(up), observed(down), rows.Err()
	}
	var err error
	if body.APs.ControllerOnline, body.APs.ControllerOffline, err = countState("ap_controller", "unpoller"); err != nil {
		return err
	}
	if body.APs.ICMPUp, body.APs.ICMPDown, err = countState("ap_icmp", "icmp"); err != nil {
		return err
	}
	body.Players.Online, body.Players.Offline, err = countState("player", "player_ping")
	return err
}

// Current returns the snapshot for wsID. Identical content within the TTL
// keeps the same version; any change or expiry produces version+1.
func (b *Builder) Current(ctx context.Context, wsID string) (Snapshot, error) {
	body, err := b.Compute(ctx, wsID)
	if err != nil {
		return Snapshot{}, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return Snapshot{}, err
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	now := b.now().UTC()
	var snap Snapshot
	err = b.store.Write(ctx, func(tx *sql.Tx) error {
		var version int
		var generated, expires, lastHash string
		err := tx.QueryRowContext(ctx, `SELECT version, generated_at, expires_at, content_sha256 FROM snapshots WHERE workspace_id=? ORDER BY version DESC LIMIT 1`, wsID).
			Scan(&version, &generated, &expires, &lastHash)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		exp, _ := time.Parse(time.RFC3339Nano, expires)
		if err == nil && lastHash == hash && now.Before(exp) {
			snap = Snapshot{Version: version, GeneratedAt: generated, ExpiresAt: expires, Body: body}
			return nil
		}
		snap = Snapshot{Version: version + 1, GeneratedAt: stamp(now), ExpiresAt: stamp(now.Add(b.ttl)), Body: body}
		if _, err := tx.ExecContext(ctx, `INSERT INTO snapshots (workspace_id, version, generated_at, expires_at, content_sha256, body) VALUES (?, ?, ?, ?, ?, ?)`,
			wsID, snap.Version, snap.GeneratedAt, snap.ExpiresAt, hash, string(raw)); err != nil {
			return err
		}
		// Bounded retention of snapshot documents; history lives in the event log.
		_, err = tx.ExecContext(ctx, `DELETE FROM snapshots WHERE workspace_id=? AND version <= ?`, wsID, snap.Version-200)
		return err
	})
	return snap, err
}

// Recorder writes collection results (fixtures, import, future adapters).
type Recorder struct{ store *storage.Store }

// NewRecorder returns a Recorder.
func NewRecorder(store *storage.Store) *Recorder { return &Recorder{store: store} }

// TargetState is one target result in a collection run.
type TargetState struct {
	Category string
	TargetID string
	State    string
}

// RecordRun stores a collection run atomically: watermark plus target states.
func (r *Recorder) RecordRun(ctx context.Context, wsID, source string, at time.Time, runErr string, states []TargetState) error {
	valid := false
	for _, s := range Sources {
		valid = valid || s == source
	}
	if !valid {
		return apperr.New(apperr.CodeBadRequest, "unknown source")
	}
	sort.Slice(states, func(i, j int) bool { return states[i].TargetID < states[j].TargetID })
	return r.store.Write(ctx, func(tx *sql.Tx) error {
		status := "ok"
		if runErr != "" {
			status = "error"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO source_watermarks (workspace_id, source, collected_at, status, error) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (workspace_id, source) DO UPDATE SET collected_at=excluded.collected_at, status=excluded.status, error=excluded.error`,
			wsID, source, stamp(at), status, runErr); err != nil {
			return err
		}
		if runErr != "" {
			return nil // a failed run never overwrites last known states
		}
		for _, st := range states {
			if _, err := tx.ExecContext(ctx, `INSERT INTO target_status (workspace_id, category, target_id, source, state, sampled_at) VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (workspace_id, category, target_id, source) DO UPDATE SET state=excluded.state, sampled_at=excluded.sampled_at`,
				wsID, st.Category, st.TargetID, source, st.State, stamp(at)); err != nil {
				return err
			}
		}
		return nil
	})
}
