// Package intake is the observation intake contract (B0-6): the only door
// through which future collectors deliver device observations. It checks
// the envelope (source, Workspace, times, size, quality) and hands the
// observation to inventory, whose identity, late-evidence and history rules
// always apply; intake cannot bypass them.
package intake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// Qualities a collector reports for one collection run.
const (
	QualityComplete = "complete" // every walk finished
	QualityPartial  = "partial"  // some tables missing or truncated
	QualityTimeout  = "timeout"  // the run hit its deadline
	QualityError    = "error"    // the run failed after partial data
)

// Policy bounds what intake accepts.
type Policy struct {
	// Sources allowed to deliver observations (the source field).
	Sources map[string]bool
	// MaxFutureSkew rejects observations stamped ahead of the receive clock.
	MaxFutureSkew time.Duration
	// MaxAge rejects observations older than this (a late observation
	// inside MaxAge is still logged as late and never rolls state back).
	MaxAge time.Duration
	// MaxBytes bounds the encoded observation.
	MaxBytes int
}

// DefaultPolicy is the B0 policy.
func DefaultPolicy() Policy {
	return Policy{Sources: map[string]bool{"snmp": true, "snmp_exporter": true, "lldp": true, "fixture": true},
		MaxFutureSkew: 2 * time.Minute, MaxAge: 24 * time.Hour, MaxBytes: 1 << 20}
}

// Envelope is one delivery.
type Envelope struct {
	Workspace   string               `json:"workspace_id"`
	Collector   string               `json:"collector"`
	Quality     string               `json:"quality"`
	Observation identity.Observation `json:"observation"`
}

// Result of a delivery.
type Result struct {
	Fingerprint string                 `json:"fingerprint"`
	Ingest      inventory.IngestResult `json:"ingest"`
}

var collectorID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Service accepts observations.
type Service struct {
	repo   *inventory.Repository
	policy Policy
	now    func() time.Time
}

// New returns an intake service.
func New(repo *inventory.Repository, policy Policy, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{repo: repo, policy: policy, now: now}
}

// Fingerprint identifies an observation's content (canonical JSON with
// sorted keys, as encoding/json produces for structs): the same delivery
// sent twice has the same fingerprint.
func Fingerprint(obs identity.Observation) (string, int, error) {
	raw, err := json.Marshal(obs)
	if err != nil {
		return "", 0, err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), len(raw), nil
}

// ContentFingerprint identifies an envelope's content without its
// observation time (B1-R03): the quality and the observation as Submit
// would apply it (completeness withdrawn for incomplete runs, UTC), with
// observed_at cleared. Empty when it cannot be computed.
func ContentFingerprint(env Envelope) string {
	obs := env.Observation
	if env.Quality != QualityComplete {
		obs.CompleteInterfaces, obs.CompleteComponents = false, false
	}
	obs.ObservedAt = time.Time{}
	fp, _, err := Fingerprint(obs)
	if err != nil {
		return ""
	}
	return env.Quality + "|" + fp
}

// Submit checks the envelope and applies the observation. Intake writes
// require an active Workspace, checked inside the write transaction
// (B1-R04).
func (s *Service) Submit(ctx context.Context, env Envelope) (Result, error) {
	obs := env.Observation
	bad := func(msg string) (Result, error) { return Result{}, apperr.New(apperr.CodeBadRequest, msg) }
	if env.Workspace == "" {
		return bad("workspace_id is required")
	}
	if !s.policy.Sources[obs.Source] {
		return bad(fmt.Sprintf("source %q is not an accepted collection source", obs.Source))
	}
	if !collectorID.MatchString(env.Collector) {
		return bad("collector must be 1-64 characters [a-z0-9._-]")
	}
	switch env.Quality {
	case QualityComplete:
	case QualityPartial, QualityTimeout, QualityError:
		// An incomplete run can never prove that something is gone: the
		// completeness claims are withdrawn before anything is applied.
		obs.CompleteInterfaces, obs.CompleteComponents = false, false
	default:
		return bad("quality must be complete, partial, timeout or error")
	}
	if err := obs.Validate(); err != nil {
		return bad("invalid observation: " + err.Error())
	}
	now := s.now()
	if obs.ObservedAt.After(now.Add(s.policy.MaxFutureSkew)) {
		return bad("observed_at is ahead of the receive clock beyond the allowed skew")
	}
	if obs.ObservedAt.Before(now.Add(-s.policy.MaxAge)) {
		return bad("observed_at is older than the accepted age")
	}
	obs.ObservedAt = obs.ObservedAt.UTC()
	fp, size, err := Fingerprint(obs)
	if err != nil {
		return Result{}, err
	}
	if size > s.policy.MaxBytes {
		return bad(fmt.Sprintf("observation is %d bytes (limit %d)", size, s.policy.MaxBytes))
	}
	res, err := s.repo.IngestWith(ctx, env.Workspace, obs, inventory.IngestMeta{Fingerprint: fp, Collector: env.Collector, Quality: env.Quality,
		ContentFingerprint: ContentFingerprint(env), RequireActive: true})
	return Result{Fingerprint: fp, Ingest: res}, err
}
