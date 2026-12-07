package ping

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// V1 bounds (custom_ping_store.MAX_TARGETS / MAX_ACTIVE; private CIDRs 16).
const (
	MaxCustomTargets = 300
	MaxCustomActive  = 100
	MaxPrivateCIDRs  = 16
	// HistoryRetention keeps ended resolution windows (V1 RETENTION 7 d).
	HistoryRetention = 7 * 24 * time.Hour
	// MaxHistorySegments bounds the resolution history of a Workspace
	// (V1 MAX_SEGMENTS 100 000).
	MaxHistorySegments = 100_000
)

// CustomGroups are the V1 groups of custom targets.
var CustomGroups = map[string]bool{"Remote": true, "Server": true, "Other": true}

// Kinds of custom targets.
const (
	KindIPv4 = "ipv4"
	KindDNS  = "dns"
)

// CustomTarget is one stored custom target.
type CustomTarget struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Group            string   `json:"group"`
	Kind             string   `json:"kind"`
	Address          string   `json:"address"`
	PrivateCIDRs     []string `json:"private_cidrs"`
	Enabled          bool     `json:"enabled"`
	Revision         int64    `json:"revision"`
	EndpointRevision int64    `json:"endpoint_revision"`
	CreatedAt        string   `json:"created_at"`
	UpdatedAt        string   `json:"updated_at"`
	Deleted          bool     `json:"-"`
}

// EndpointWindow is one bounded validity window of a custom Ping endpoint
// (preserving IPv4 A->B->A, disable->enable gaps, and deleted target history).
type EndpointWindow struct {
	EndpointRevision int64
	WindowSeq        int64
	Kind             string
	Name             string
	Group            string
	Address          string
	StartedAt        time.Time
	EndedAt          time.Time // zero while open
	SampleNotBefore  time.Time
}

// DNSStatus values (V1 STATUSES; DNS_PENDING when no row exists yet).
const (
	DNSOK            = "DNS_OK"
	DNSError         = "DNS_ERROR"
	DNSPolicyBlocked = "DNS_POLICY_BLOCKED"
	DNSStale         = "DNS_STALE"
	DNSPending       = "DNS_PENDING"
)

// DNSState is the committed resolution of one DNS target.
type DNSState struct {
	Address          string
	EndpointRevision int64
	Status, Error    string
	IPs              []string
	IP               string
	ExpiresAt        time.Time
	ResolvedAt       time.Time
	NextRefreshAt    time.Time
	Failures         int
	Generation       int64
	ActivatedAt      time.Time
}

func (d DNSState) digest() string {
	b, _ := json.Marshal(d)
	return string(b)
}

// CustomStore keeps custom targets and DNS state in SQLite.
type CustomStore struct {
	Store      *storage.Store
	Now        func() time.Time
	commitHook func() // test seam between resolve and commit tx

	// gates: per Workspace, target writes (exclusive) against the Ping
	// runtime's final revision check + publication (shared), so a
	// committed create / update / delete is never followed by a
	// publication of the revision it replaced (B3-R2-2).
	gatesMu sync.Mutex
	gates   map[string]*sync.RWMutex
}

// Gate returns the Workspace's write gate.
func (s *CustomStore) Gate(ws string) *sync.RWMutex {
	s.gatesMu.Lock()
	defer s.gatesMu.Unlock()
	if s.gates == nil {
		s.gates = map[string]*sync.RWMutex{}
	}
	g := s.gates[ws]
	if g == nil {
		g = &sync.RWMutex{}
		s.gates[ws] = g
	}
	return g
}

// Revision returns the Workspace's custom target manifest revision.
func (s *CustomStore) Revision(ctx context.Context, ws string) (int64, error) {
	var rev int64
	err := s.Store.Reader().QueryRowContext(ctx, `SELECT revision FROM custom_ping_meta WHERE workspace_id=?`, ws).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return rev, err
}

func (s *CustomStore) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ValidCustomID reports a V1 custom id (UUID v4, lower case).
func ValidCustomID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' || s[14] != '4' || !strings.ContainsRune("89ab", rune(s[19])) {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Guard re-authorises the actor and appends the audit entry inside the
// write transaction (auth.TxGuard).
type Guard interface {
	Authorize(ctx context.Context, tx *sql.Tx, ws string) error
	Audit(ctx context.Context, tx *sql.Tx, ws, action, object, result string, detail map[string]any) (int64, error)
}

type queryer interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

func loadTargets(ctx context.Context, q queryer, ws string) ([]CustomTarget, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, name, grp, kind, address, private_cidrs, enabled, revision, endpoint_revision, created_at, updated_at
		FROM custom_ping_targets WHERE workspace_id=? ORDER BY created_at, id`, ws)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomTarget
	for rows.Next() {
		var t CustomTarget
		var cidrs string
		var enabled int
		if err := rows.Scan(&t.ID, &t.Name, &t.Group, &t.Kind, &t.Address, &cidrs, &enabled, &t.Revision, &t.EndpointRevision, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		t.Enabled = enabled == 1
		if err := json.Unmarshal([]byte(cidrs), &t.PrivateCIDRs); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func parseTime(s sql.NullString) time.Time {
	if !s.Valid {
		return time.Time{}
	}
	t, _ := timefmt.Parse(s.String)
	return t
}

func loadStates(ctx context.Context, q queryer, ws string) (map[string]DNSState, error) {
	rows, err := q.QueryContext(ctx, `SELECT target_id, address, endpoint_revision, status, error, ips, ifnull(ip, ''), expires_at, resolved_at,
		next_refresh_at, failures, generation, activated_at FROM custom_ping_dns_state WHERE workspace_id=?`, ws)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]DNSState{}
	for rows.Next() {
		var id, ips string
		var d DNSState
		var exp, next sql.NullString
		var res, act sql.NullString
		if err := rows.Scan(&id, &d.Address, &d.EndpointRevision, &d.Status, &d.Error, &ips, &d.IP, &exp, &res, &next, &d.Failures, &d.Generation, &act); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(ips), &d.IPs); err != nil {
			return nil, err
		}
		d.ExpiresAt, d.ResolvedAt, d.NextRefreshAt, d.ActivatedAt = parseTime(exp), parseTime(res), parseTime(next), parseTime(act)
		out[id] = d
	}
	return out, rows.Err()
}

// Load returns the Workspace's targets, DNS states and manifest revision.
func (s *CustomStore) Load(ctx context.Context, ws string) ([]CustomTarget, map[string]DNSState, int64, error) {
	var ts []CustomTarget
	var st map[string]DNSState
	var rev int64
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		var err error
		if ts, err = loadTargets(ctx, tx, ws); err != nil {
			return err
		}
		if st, err = loadStates(ctx, tx, ws); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT revision FROM custom_ping_meta WHERE workspace_id=?`, ws).Scan(&rev)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return err
	})
	return ts, st, rev, err
}

// CustomChange is a create or partial update. Nil fields are unchanged.
type CustomChange struct {
	Name         *string   `json:"name,omitempty"`
	Group        *string   `json:"group,omitempty"`
	Kind         *string   `json:"kind,omitempty"`
	Address      *string   `json:"address,omitempty"`
	PrivateCIDRs *[]string `json:"private_cidrs,omitempty"`
	Enabled      *bool     `json:"enabled,omitempty"`
}

// PolicyFunc checks an IPv4 custom address against the Workspace policy.
type PolicyFunc func(netip.Addr) (code, source string)

func bad(msg string) error { return apperr.New(apperr.CodeBadRequest, msg) }

func normalizePrivate(in []string) ([]string, error) {
	if len(in) > MaxPrivateCIDRs {
		return nil, bad("custom_ping_invalid_private_cidrs")
	}
	set := map[netip.Prefix]bool{}
	for _, c := range in {
		p, err := netip.ParsePrefix(c)
		if err != nil || !p.Addr().Is4() || p.Masked() != p {
			return nil, bad("custom_ping_invalid_private_cidrs")
		}
		inside := false
		for _, r := range rfc1918 {
			if r.Bits() <= p.Bits() && r.Contains(p.Addr()) {
				inside = true
			}
		}
		if !inside {
			return nil, bad("custom_ping_private_cidr_outside_rfc1918")
		}
		set[p] = true
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p.String())
	}
	sortStrings(out)
	return out, nil
}

// apply validates a change against t (zero t for a create).
func applyChange(t CustomTarget, c CustomChange, create bool, check PolicyFunc) (CustomTarget, bool, error) {
	endpoint := false
	if create && (c.Name == nil || c.Group == nil || c.Kind == nil || c.Address == nil) {
		return t, false, bad("custom_ping_invalid_fields")
	}
	if !create && c == (CustomChange{}) {
		return t, false, bad("custom_ping_invalid_fields")
	}
	if (c.Kind == nil) != (c.Address == nil) {
		return t, false, bad("custom_ping_invalid_fields")
	}
	if c.Name != nil {
		if !ValidName(*c.Name) {
			return t, false, bad("custom_ping_invalid_name")
		}
		t.Name = *c.Name
	}
	if c.Group != nil {
		if !CustomGroups[*c.Group] {
			return t, false, bad("custom_ping_invalid_group")
		}
		t.Group = *c.Group
	}
	if c.Enabled != nil {
		t.Enabled = *c.Enabled
	} else if create {
		t.Enabled = true
	}
	if c.Kind != nil {
		switch *c.Kind {
		case KindIPv4:
			a, err := ParseIPv4(*c.Address)
			if err != nil {
				return t, false, bad("custom_ping_invalid_address")
			}
			if code, _ := check(a); code != PolicyOK {
				return t, false, apperr.New(apperr.CodeConflict, code)
			}
			if c.PrivateCIDRs != nil {
				return t, false, bad("custom_ping_invalid_fields") // private CIDRs only apply to DNS
			}
			t.Kind, t.Address, t.PrivateCIDRs = KindIPv4, a.String(), []string{}
		case KindDNS:
			name, err := ProbeHostname(*c.Address)
			if err != nil {
				return t, false, bad("custom_ping_invalid_address")
			}
			t.Kind, t.Address = KindDNS, name
			if create && c.PrivateCIDRs == nil {
				t.PrivateCIDRs = []string{}
			}
		default:
			return t, false, bad("custom_ping_invalid_address")
		}
		endpoint = true
	}
	if c.PrivateCIDRs != nil {
		if t.Kind != KindDNS {
			return t, false, bad("custom_ping_invalid_fields")
		}
		p, err := normalizePrivate(*c.PrivateCIDRs)
		if err != nil {
			return t, false, err
		}
		t.PrivateCIDRs, endpoint = p, true
	}
	if t.PrivateCIDRs == nil {
		t.PrivateCIDRs = []string{}
	}
	return t, endpoint, nil
}

// ReasonConfigInFlight refuses a Custom Ping change while a configuration
// operation of the Workspace is unfinished: the operation's policy (allowed
// and reserved ranges, publish) is being loaded and verified, and a change
// in between would bypass the configuration transaction.
const ReasonConfigInFlight = "config_operation_in_progress"

// bumpRevision is the single write fence of every Custom Ping CRUD: it
// refuses while a configuration operation is in flight and advances the
// Custom revision (part of the pre-flight evidence, so a change after a
// pre-flight makes it stale).
func bumpRevision(ctx context.Context, tx *sql.Tx, ws string) (int64, error) {
	var inflight int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM config_operations WHERE workspace_id=? AND state IN ('pending', 'applying', 'recovering')`, ws).Scan(&inflight); err != nil {
		return 0, err
	}
	if inflight > 0 {
		return 0, apperr.Reasoned(apperr.CodeConflict, ReasonConfigInFlight, "a configuration operation is in progress", nil)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_meta (workspace_id, revision) VALUES (?, 0) ON CONFLICT (workspace_id) DO NOTHING`, ws); err != nil {
		return 0, err
	}
	var rev int64
	err := tx.QueryRowContext(ctx, `UPDATE custom_ping_meta SET revision = revision + 1 WHERE workspace_id=? RETURNING revision`, ws).Scan(&rev)
	return rev, err
}

func checkBounds(ctx context.Context, tx *sql.Tx, ws string) error {
	var total, active int
	if err := tx.QueryRowContext(ctx, `SELECT count(*), ifnull(sum(enabled), 0) FROM custom_ping_targets WHERE workspace_id=?`, ws).Scan(&total, &active); err != nil {
		return err
	}
	if total > MaxCustomTargets || active > MaxCustomActive {
		return apperr.New(apperr.CodeConflict, "custom_ping_target_limit")
	}
	return nil
}

func uniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// Create stores a new target in one write transaction that re-authorises
// the actor, enforces the V1 bounds and writes the audit entry.
func (s *CustomStore) Create(ctx context.Context, g Guard, ws string, c CustomChange, check PolicyFunc) (CustomTarget, error) {
	t, _, err := applyChange(CustomTarget{}, c, true, check)
	if err != nil {
		return t, err
	}
	nowTime := s.now()
	now := timefmt.Format(nowTime)
	t.ID, t.CreatedAt, t.UpdatedAt = newUUID(), now, now
	gate := s.Gate(ws)
	gate.Lock()
	defer gate.Unlock()
	err = s.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		rev, err := bumpRevision(ctx, tx, ws)
		if err != nil {
			return err
		}
		t.Revision, t.EndpointRevision = rev, rev
		cidrs, _ := json.Marshal(t.PrivateCIDRs)
		if _, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_targets (workspace_id, id, name, grp, kind, address, private_cidrs, enabled, revision, endpoint_revision, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, ws, t.ID, t.Name, t.Group, t.Kind, t.Address, string(cidrs), b2i(t.Enabled), t.Revision, t.EndpointRevision, t.CreatedAt, t.UpdatedAt); err != nil {
			if uniqueViolation(err) {
				return apperr.New(apperr.CodeConflict, "custom_ping_duplicate_target")
			}
			return err
		}
		ep := epoch(nowTime)
		var ended any
		if !t.Enabled {
			ended = ep
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_endpoint_windows (workspace_id, target_id, endpoint_revision, window_seq, kind, name, grp, address, started_at, ended_at, sample_not_before)
			VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?)`,
			ws, t.ID, t.EndpointRevision, t.Kind, t.Name, t.Group, t.Address, ep, ended, ep); err != nil {
			return err
		}
		_, _ = tx.ExecContext(ctx, `DELETE FROM custom_ping_endpoint_windows WHERE workspace_id=? AND ended_at IS NOT NULL AND ended_at < ?`,
			ws, epoch(nowTime.Add(-HistoryRetention)))
		if err := checkBounds(ctx, tx, ws); err != nil {
			return err
		}
		outErr := error(nil)
		_, outErr = g.Audit(ctx, tx, ws, "custom_ping.create", t.ID, "success", map[string]any{"kind": t.Kind, "revision": t.Revision})
		return outErr
	})
	return t, err
}

// Update applies a partial change when the stored revision is expected.
func (s *CustomStore) Update(ctx context.Context, g Guard, ws, id string, expected int64, c CustomChange, check PolicyFunc) (CustomTarget, error) {
	var out CustomTarget
	gate := s.Gate(ws)
	gate.Lock()
	defer gate.Unlock()
	err := s.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		cur, err := findTarget(ctx, tx, ws, id)
		if err != nil {
			return err
		}
		if cur.Revision != expected {
			return apperr.New(apperr.CodeConflict, "custom_ping_revision_conflict")
		}
		t, endpoint, err := applyChange(cur, c, false, check)
		if err != nil {
			return err
		}
		rev, err := bumpRevision(ctx, tx, ws)
		if err != nil {
			return err
		}
		nowTime := s.now()
		t.Revision, t.UpdatedAt = rev, timefmt.Format(nowTime)
		if endpoint {
			t.EndpointRevision = rev
		}
		cidrs, _ := json.Marshal(t.PrivateCIDRs)
		if _, err := tx.ExecContext(ctx, `UPDATE custom_ping_targets SET name=?, grp=?, kind=?, address=?, private_cidrs=?, enabled=?, revision=?, endpoint_revision=?, updated_at=?
			WHERE workspace_id=? AND id=? AND revision=?`, t.Name, t.Group, t.Kind, t.Address, string(cidrs), b2i(t.Enabled), t.Revision, t.EndpointRevision, t.UpdatedAt, ws, id, expected); err != nil {
			if uniqueViolation(err) {
				return apperr.New(apperr.CodeConflict, "custom_ping_duplicate_target")
			}
			return err
		}
		ep := epoch(nowTime)
		switch {
		case endpoint:
			if err := closeOpenEndpointWindows(ctx, tx, ws, id, nowTime); err != nil {
				return err
			}
			if err := closeOpenSegments(ctx, tx, ws, id, nowTime); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM custom_ping_dns_state WHERE workspace_id=? AND target_id=?`, ws, id); err != nil {
				return err
			}
			if t.Enabled {
				if _, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_endpoint_windows (workspace_id, target_id, endpoint_revision, window_seq, kind, name, grp, address, started_at, ended_at, sample_not_before)
					VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, NULL, ?)`,
					ws, id, t.EndpointRevision, t.Kind, t.Name, t.Group, t.Address, ep, ep); err != nil {
					return err
				}
			}
		case cur.Enabled && !t.Enabled:
			if err := closeOpenEndpointWindows(ctx, tx, ws, id, nowTime); err != nil {
				return err
			}
			if err := closeOpenSegments(ctx, tx, ws, id, nowTime); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM custom_ping_dns_state WHERE workspace_id=? AND target_id=?`, ws, id); err != nil {
				return err
			}
		case !cur.Enabled && t.Enabled:
			var maxSeq int64
			if err := tx.QueryRowContext(ctx, `SELECT ifnull(max(window_seq), 0) FROM custom_ping_endpoint_windows WHERE workspace_id=? AND target_id=? AND endpoint_revision=?`,
				ws, id, t.EndpointRevision).Scan(&maxSeq); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_endpoint_windows (workspace_id, target_id, endpoint_revision, window_seq, kind, name, grp, address, started_at, ended_at, sample_not_before)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)`,
				ws, id, t.EndpointRevision, maxSeq+1, t.Kind, t.Name, t.Group, t.Address, ep, ep); err != nil {
				return err
			}
		case t.Enabled:
			if _, err := tx.ExecContext(ctx, `UPDATE custom_ping_endpoint_windows SET name=?, grp=? WHERE workspace_id=? AND target_id=? AND ended_at IS NULL`,
				t.Name, t.Group, ws, id); err != nil {
				return err
			}
		}
		_, _ = tx.ExecContext(ctx, `DELETE FROM custom_ping_endpoint_windows WHERE workspace_id=? AND ended_at IS NOT NULL AND ended_at < ?`,
			ws, epoch(nowTime.Add(-HistoryRetention)))
		if err := checkBounds(ctx, tx, ws); err != nil {
			return err
		}
		out = t
		_, err = g.Audit(ctx, tx, ws, "custom_ping.update", id, "success", map[string]any{"revision": t.Revision, "endpoint_changed": endpoint})
		return err
	})
	return out, err
}

// Delete removes a target (its resolution history is kept).
func (s *CustomStore) Delete(ctx context.Context, g Guard, ws, id string, expected int64) error {
	gate := s.Gate(ws)
	gate.Lock()
	defer gate.Unlock()
	return s.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		cur, err := findTarget(ctx, tx, ws, id)
		if err != nil {
			return err
		}
		if cur.Revision != expected {
			return apperr.New(apperr.CodeConflict, "custom_ping_revision_conflict")
		}
		if _, err := bumpRevision(ctx, tx, ws); err != nil {
			return err
		}
		nowTime := s.now()
		if err := closeOpenEndpointWindows(ctx, tx, ws, id, nowTime); err != nil {
			return err
		}
		if err := closeOpenSegments(ctx, tx, ws, id, nowTime); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM custom_ping_targets WHERE workspace_id=? AND id=?`, ws, id); err != nil {
			return err
		}
		_, err = g.Audit(ctx, tx, ws, "custom_ping.delete", id, "success", map[string]any{"revision": cur.Revision})
		return err
	})
}

func findTarget(ctx context.Context, tx *sql.Tx, ws, id string) (CustomTarget, error) {
	ts, err := loadTargets(ctx, tx, ws)
	if err != nil {
		return CustomTarget{}, err
	}
	for _, t := range ts {
		if t.ID == id {
			return t, nil
		}
	}
	return CustomTarget{}, apperr.New(apperr.CodeNotFound, "custom_ping_not_found")
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func epoch(t time.Time) float64 { return float64(t.Unix()) + float64(t.Nanosecond())/1e9 }

func closeOpenEndpointWindows(ctx context.Context, tx *sql.Tx, ws, id string, end time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE custom_ping_endpoint_windows SET ended_at = max(started_at, ?) WHERE workspace_id=? AND target_id=? AND ended_at IS NULL`,
		epoch(end), ws, id)
	return err
}

func closeOpenSegments(ctx context.Context, tx *sql.Tx, ws, id string, end time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE dns_generations SET ended_at = max(started_at, ?) WHERE workspace_id=? AND target_id=? AND ended_at IS NULL`,
		epoch(end), ws, id)
	return err
}

// Segment is one resolution window of a DNS target (a generation).
type Segment struct {
	Generation      int64   `json:"generation"`
	IP              string  `json:"ip"`
	Start           string  `json:"start"`
	End             *string `json:"end"`
	SampleNotBefore *string `json:"sample_not_before"`
	start, end, snb time.Time
}

func fromEpoch(f float64) time.Time {
	return time.Unix(0, int64(f*1e9)).UTC()
}

// History pages the resolution windows of one target (oldest first,
// generation > cursor, at most 200).
func (s *CustomStore) History(ctx context.Context, ws, id string, cursor int64) ([]Segment, bool, error) {
	var out []Segment
	rows, err := s.Store.Reader().QueryContext(ctx, `SELECT generation, ip, started_at, ended_at, sample_not_before FROM dns_generations
		WHERE workspace_id=? AND target_id=? AND generation > ? ORDER BY generation LIMIT 201`, ws, id, cursor)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var sg Segment
		var start float64
		var end, snb sql.NullFloat64
		if err := rows.Scan(&sg.Generation, &sg.IP, &start, &end, &snb); err != nil {
			return nil, false, err
		}
		sg.start = fromEpoch(start)
		sg.Start = timefmt.Format(sg.start)
		if end.Valid {
			sg.end = fromEpoch(end.Float64)
			v := timefmt.Format(sg.end)
			sg.End = &v
		}
		if snb.Valid {
			sg.snb = fromEpoch(snb.Float64)
			v := timefmt.Format(sg.snb)
			sg.SampleNotBefore = &v
		}
		out = append(out, sg)
	}
	more := len(out) > 200
	if more {
		out = out[:200]
	}
	return out, more, rows.Err()
}

// Windows returns every resolution window of the Workspace overlapping
// [from, to] (history queries split by generation, B3-3).
func (s *CustomStore) Windows(ctx context.Context, ws, id string, from, to time.Time) ([]Segment, error) {
	rows, err := s.Store.Reader().QueryContext(ctx, `SELECT generation, ip, started_at, ended_at, sample_not_before FROM dns_generations
		WHERE workspace_id=? AND target_id=? AND started_at <= ? AND (ended_at IS NULL OR ended_at >= ?) ORDER BY generation LIMIT 1000`,
		ws, id, epoch(to), epoch(from))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Segment
	for rows.Next() {
		var sg Segment
		var start float64
		var end, snb sql.NullFloat64
		if err := rows.Scan(&sg.Generation, &sg.IP, &start, &end, &snb); err != nil {
			return nil, err
		}
		sg.start = fromEpoch(start)
		sg.Start = timefmt.Format(sg.start)
		if end.Valid {
			sg.end = fromEpoch(end.Float64)
			v := timefmt.Format(sg.end)
			sg.End = &v
		}
		if snb.Valid {
			sg.snb = fromEpoch(snb.Float64)
			v := timefmt.Format(sg.snb)
			sg.SampleNotBefore = &v
		}
		out = append(out, sg)
	}
	return out, rows.Err()
}

// Bounds of a segment (zero end: open).
func (sg Segment) Bounds() (time.Time, time.Time) { return sg.start, sg.end }

// SampleStart returns the effective earliest attributable timestamp of sg.
func (sg Segment) SampleStart() time.Time {
	if sg.snb.After(sg.start) {
		return sg.snb
	}
	return sg.start
}

// EndpointWindows returns every endpoint activity window of target id in ws
// overlapping [from, to], ordered chronologically.
func (s *CustomStore) EndpointWindows(ctx context.Context, ws, id string, from, to time.Time) ([]EndpointWindow, error) {
	var out []EndpointWindow
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT endpoint_revision, window_seq, kind, name, grp, address, started_at, ended_at, sample_not_before
			FROM custom_ping_endpoint_windows
			WHERE workspace_id=? AND target_id=? AND started_at <= ? AND (ended_at IS NULL OR ended_at >= ?)
			ORDER BY started_at, endpoint_revision, window_seq LIMIT 1000`,
			ws, id, epoch(to), epoch(from))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ew EndpointWindow
			var start float64
			var end, snb sql.NullFloat64
			if err := rows.Scan(&ew.EndpointRevision, &ew.WindowSeq, &ew.Kind, &ew.Name, &ew.Group, &ew.Address, &start, &end, &snb); err != nil {
				return err
			}
			ew.StartedAt = fromEpoch(start)
			if end.Valid {
				ew.EndedAt = fromEpoch(end.Float64)
			}
			if snb.Valid {
				ew.SampleNotBefore = fromEpoch(snb.Float64)
			} else {
				ew.SampleNotBefore = ew.StartedAt
			}
			out = append(out, ew)
		}
		return rows.Err()
	})
	return out, err
}

// TargetHistoryMeta returns current custom target metadata or historical
// metadata from custom_ping_endpoint_windows / dns_targets when deleted.
func (s *CustomStore) TargetHistoryMeta(ctx context.Context, ws, id string) (CustomTarget, bool, error) {
	var out CustomTarget
	var found bool
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && status != "active") {
			return nil
		}
		if err != nil {
			return err
		}
		t, err := findTarget(ctx, tx, ws, id)
		if err == nil {
			out, found = t, true
			return nil
		}
		if apperr.As(err).Code != apperr.CodeNotFound {
			return err
		}
		var epRev int64
		var kind, name, grp, addr string
		err = tx.QueryRowContext(ctx, `SELECT endpoint_revision, kind, name, grp, address
			FROM custom_ping_endpoint_windows
			WHERE workspace_id=? AND target_id=?
			ORDER BY endpoint_revision DESC, window_seq DESC LIMIT 1`, ws, id).Scan(&epRev, &kind, &name, &grp, &addr)
		if err == nil {
			out = CustomTarget{ID: id, Name: name, Group: grp, Kind: kind, Address: addr, EndpointRevision: epRev, Revision: epRev, Deleted: true}
			found = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var gen int64
		err = tx.QueryRowContext(ctx, `SELECT address, ifnull(current_generation, 0) FROM dns_targets WHERE workspace_id=? AND id=?`, ws, id).Scan(&addr, &gen)
		if err == nil {
			out = CustomTarget{ID: id, Name: addr, Group: "Other", Kind: KindDNS, Address: addr, EndpointRevision: 1, Revision: 1, Deleted: true}
			found = true
			return nil
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return out, found, err
}
