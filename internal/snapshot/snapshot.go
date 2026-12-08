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
	"database/sql"
	"errors"
	"sort"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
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
	WorkspaceName string   `json:"workspace_name"`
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
	// BigscreenLanguage is the big screen's own language (C11).
	BigscreenLanguage string `json:"bigscreen_language,omitempty"`
}

// Snapshot is an immutable, versioned body. Version increases only when the
// content changes. GeneratedAt is when this content version was produced,
// CheckedAt when it was last re-verified against current state (freshness
// re-evaluated), ExpiresAt when a client must treat it as stale if no newer
// check arrived. StateRevision is the Workspace state revision it reflects.
type Snapshot struct {
	Version       int    `json:"version"`
	GeneratedAt   string `json:"generated_at"`
	CheckedAt     string `json:"checked_at"`
	ExpiresAt     string `json:"expires_at"`
	StateRevision int64  `json:"state_revision"`
	Restored      bool   `json:"restored,omitempty"`
	// Freshness of the publication itself (R-05): "fresh" until ExpiresAt,
	// then "stale". A stale snapshot reports network_health "unknown" (a
	// monitoring-system condition, not a network fault) and keeps the last
	// computed value in last_known_network_health for diagnosis.
	Freshness              string `json:"freshness"`
	LastKnownNetworkHealth string `json:"last_known_network_health,omitempty"`
	// RefreshFailed is set while the latest refresh attempt failed (the
	// published content is the last successful one).
	RefreshFailed       bool   `json:"refresh_failed,omitempty"`
	RefreshFailingSince string `json:"refresh_failing_since,omitempty"`
	Body
	contentHash string
}

// Builder computes snapshot bodies from stored state (read-only).
type Builder struct {
	store  *storage.Store
	maxAge time.Duration
	now    func() time.Time
}

// NewBuilder returns a builder; maxAge decides source and sample freshness.
func NewBuilder(store *storage.Store, maxAge time.Duration, now func() time.Time) *Builder {
	if now == nil {
		now = time.Now
	}
	return &Builder{store: store, maxAge: maxAge, now: now}
}

func stamp(t time.Time) string { return timefmt.Format(t) }

// Compute builds the body from the current state without storing it.
func (b *Builder) Compute(ctx context.Context, wsID string) (Body, error) {
	body, _, err := b.compute(ctx, wsID, b.now().UTC())
	return body, err
}

// compute reads everything, including the Workspace state revision and the
// active configuration, in one read transaction so the body is a consistent
// view of exactly that revision.
func (b *Builder) compute(ctx context.Context, wsID string, now time.Time) (Body, int64, error) {
	b.store.Note("snapshot.compute_read")
	var body Body
	var revision int64
	err := b.store.Read(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT ifnull((SELECT revision FROM workspace_state WHERE workspace_id=?), 0)`, wsID).Scan(&revision)
		if err != nil {
			return err
		}
		var raw, name string
		var schema int
		err = tx.QueryRowContext(ctx, `SELECT c.body, c.schema_version, w.name FROM workspace_config c JOIN workspaces w
			ON w.id=c.workspace_id AND w.config_revision=c.revision WHERE w.id=?`, wsID).Scan(&raw, &schema, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "workspace not found")
		}
		if err != nil {
			return err
		}
		settings, err := workspace.DecodeSettings(schema, []byte(raw))
		if err != nil {
			return apperr.Wrap(apperr.CodeIntegrity, "stored workspace configuration is invalid", err)
		}
		body = Body{Schema: Schema, WorkspaceID: wsID, WorkspaceName: name, StageLayout: settings.StageLayout, StageGroups: settings.StageGroups, BigscreenLanguage: settings.BigscreenLanguage,
			Modules: Modules{RemoteOB: settings.RemoteOB.Status(), BusinessVLAN: settings.BusinessVLAN.Status()}}
		if body.StageGroups == nil {
			body.StageGroups = [][]int{}
		}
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
					at, _ := timefmt.Parse(c)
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
	return body, revision, err
}

func (b *Builder) sampleFresh(sampled string, now time.Time) bool {
	at, err := timefmt.Parse(sampled)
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
	if err := rows.Err(); err != nil {
		return err
	}
	// One query for every infra status (no per-target round trip).
	type sample struct{ source, state, sampled string }
	byTarget := map[string][]sample{}
	statuses, err := tx.QueryContext(ctx, `SELECT target_id, source, state, sampled_at FROM target_status WHERE workspace_id=? AND category='infra'`, wsID)
	if err != nil {
		return err
	}
	for statuses.Next() {
		var target string
		var smp sample
		if err := statuses.Scan(&target, &smp.source, &smp.state, &smp.sampled); err != nil {
			statuses.Close()
			return err
		}
		byTarget[target] = append(byTarget[target], smp)
	}
	statuses.Close()
	if err := statuses.Err(); err != nil {
		return err
	}
	body.Infra.Targets = []TargetRef{}
	for _, t := range targets {
		state := "unknown"
		for _, smp := range byTarget[t.DeviceID] {
			if !fresh[smp.source] || !b.sampleFresh(smp.sampled, now) {
				continue
			}
			// Any fresh "down" wins over "up" from another source.
			if smp.state == "down" {
				state = "down"
			} else if state != "down" {
				state = "up"
			}
		}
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
		if _, err := storage.BumpState(ctx, tx, wsID, at); err != nil {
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
