package ping

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"sort"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Refresh timing (V1 DNSState: success refresh max(30, min(300, ttl*0.8));
// failure backoff 30, 60, 120, 300 s).
const (
	minRefresh = 30 * time.Second
	maxRefresh = 300 * time.Second
	maxFailure = 4
)

var backoff = []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 300 * time.Second}

func refreshAfter(ttl uint32) time.Duration {
	d := time.Duration(float64(ttl)*0.8*1e9) * time.Nanosecond
	if d < minRefresh {
		return minRefresh
	}
	if d > maxRefresh {
		return maxRefresh
	}
	return d
}

// Ticket is a resolution issued for one exact endpoint and state. The
// commit is accepted only if neither changed meanwhile (V1 ticket digest
// fence): an answer for an old address, an old endpoint revision or a state
// another commit already replaced is discarded, never applied.
type Ticket struct {
	Workspace        string
	TargetID         string
	Address          string
	EndpointRevision int64
	ConfigGen        int64
	PolicyDigest     string
	PrivateCIDRs     []netip.Prefix
	stateDigest      string
}

// Due lists the DNS targets of a Workspace that need a resolution now:
// enabled DNS targets with no state, a state for another endpoint, or a
// refresh time reached. At most limit tickets, oldest refresh first.
func (s *CustomStore) Due(ctx context.Context, ws string, now time.Time, limit int) ([]Ticket, error) {
	ts, states, _, err := s.Load(ctx, ws)
	if err != nil {
		return nil, err
	}
	type due struct {
		t  Ticket
		at time.Time
	}
	var out []due
	for _, t := range ts {
		if !t.Enabled || t.Kind != KindDNS {
			continue
		}
		st, ok := states[t.ID]
		at := time.Time{}
		if ok && st.Address == t.Address && st.EndpointRevision == t.EndpointRevision {
			if st.NextRefreshAt.After(now) {
				continue
			}
			at = st.NextRefreshAt
		}
		pfx := make([]netip.Prefix, 0, len(t.PrivateCIDRs))
		for _, c := range t.PrivateCIDRs {
			if p, err := netip.ParsePrefix(c); err == nil {
				pfx = append(pfx, p)
			}
		}
		dg := ""
		if ok {
			dg = st.digest()
		}
		out = append(out, due{Ticket{Workspace: ws, TargetID: t.ID, Address: t.Address, EndpointRevision: t.EndpointRevision, PrivateCIDRs: pfx, stateDigest: dg}, at})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	if len(out) > limit {
		out = out[:limit]
	}
	res := make([]Ticket, len(out))
	for i, d := range out {
		res[i] = d.t
	}
	return res, nil
}

// Commit outcomes.
const (
	CommitApplied = "applied"
	CommitStale   = "stale_ticket"
	CommitFenced  = "fenced"
)

// Decision is the pure state transition of one answer (V1 DNSState.apply).
type Decision struct {
	State DNSState
	// NewGeneration: the probed address changes; the open window closes
	// and a new one opens at the commit time.
	NewGeneration bool
	// CloseOpen: the target stops probing (no usable address).
	CloseOpen bool
}

// Decide computes the next state from the previous state of the same
// endpoint (zero when none), an answer and the address policy. policy.Taken
// must not contain this target's own address.
func Decide(prev DNSState, tk Ticket, ans Answer, policy AddressPolicy, now time.Time) Decision {
	next := DNSState{Address: tk.Address, EndpointRevision: tk.EndpointRevision, Generation: prev.Generation, ActivatedAt: prev.ActivatedAt,
		IPs: []string{}, ResolvedAt: prev.ResolvedAt}
	fail := func(status, code string) Decision {
		next.Status, next.Error = status, code
		next.Failures = min(prev.Failures+1, maxFailure)
		next.NextRefreshAt = now.Add(backoff[next.Failures-1])
		// A still-valid previous answer keeps probing until it expires:
		// a transient failure is DNS_STALE, not an address change.
		if status == DNSError && prev.IP != "" && prev.ExpiresAt.After(now) {
			next.Status, next.IP, next.IPs, next.ExpiresAt = DNSStale, prev.IP, prev.IPs, prev.ExpiresAt
			return Decision{State: next}
		}
		next.ExpiresAt = now
		return Decision{State: next, CloseOpen: prev.IP != ""}
	}
	if ans.Err != "" {
		return fail(DNSError, ans.Err)
	}
	if ans.TTL == 0 {
		return fail(DNSError, DNSErrTTLZero)
	}
	start := ans.StartedAt
	if start.IsZero() || start.After(now) {
		start = now
	}
	expires := start.Add(time.Duration(ans.TTL) * time.Second)
	if !expires.After(now) {
		return fail(DNSError, DNSErrTTLExpired)
	}
	var cands []string
	blocked := ""
	for _, a := range ans.IPs {
		if !a.Is4() {
			continue
		}
		if !privateAllowed(a, tk.PrivateCIDRs) {
			blocked = DNSErrPolicy
			continue
		}
		if code, src := policy.Check(a); code != PolicyOK {
			if code == PolicyDuplicate && src != "player-network" {
				blocked = DNSErrInventory
			} else {
				blocked = DNSErrPolicy
			}
			continue
		}
		cands = append(cands, a.String())
	}
	sort.Slice(cands, func(i, j int) bool {
		x, _ := netip.ParseAddr(cands[i])
		y, _ := netip.ParseAddr(cands[j])
		return x.Less(y)
	})
	if len(cands) == 0 {
		if blocked == "" {
			blocked = DNSErrNoA
		}
		return fail(DNSPolicyBlocked, blocked)
	}
	ip := cands[0]
	for _, c := range cands {
		if c == prev.IP {
			ip = c // prefer the previous address: no needless generation
		}
	}
	next.Status, next.Error, next.IPs, next.IP = DNSOK, "", cands, ip
	next.ExpiresAt, next.ResolvedAt, next.Failures = expires, now, 0
	next.NextRefreshAt = now.Add(refreshAfter(ans.TTL))
	if exp := expires.Add(-time.Second); next.NextRefreshAt.After(exp) && exp.After(now) {
		next.NextRefreshAt = exp
	}
	return Decision{State: next, NewGeneration: ip != prev.IP || prev.Generation == 0}
}

// Commit applies an answer under the ticket fence, enforcing an active Workspace.
func (s *CustomStore) Commit(ctx context.Context, tk Ticket, ans Answer, policy AddressPolicy) (DNSState, string, error) {
	return s.CommitWithFence(ctx, tk, ans, policy, nil)
}

// CommitWithFence applies an answer under the ticket fence, Workspace active
// check in SQLite, and optional runtime config/policy fence inside the write tx.
func (s *CustomStore) CommitWithFence(ctx context.Context, tk Ticket, ans Answer, policy AddressPolicy, fence func() (AddressPolicy, bool)) (DNSState, string, error) {
	if s.commitHook != nil {
		s.commitHook()
	}
	now := s.now()
	var out DNSState
	outcome := CommitStale
	err := s.Store.Write(ctx, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, tk.Workspace).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && status != "active") {
			outcome = CommitFenced
			return nil
		}
		if err != nil {
			return err
		}
		if fence != nil {
			latestPol, ok := fence()
			if !ok {
				outcome = CommitFenced
				return nil
			}
			policy = latestPol
		}
		ts, err := loadTargets(ctx, tx, tk.Workspace)
		if err != nil {
			return err
		}
		var cur *CustomTarget
		for i := range ts {
			if ts[i].ID == tk.TargetID {
				cur = &ts[i]
			}
		}
		if cur == nil || !cur.Enabled || cur.Kind != KindDNS || cur.Address != tk.Address || cur.EndpointRevision != tk.EndpointRevision {
			return nil
		}
		states, err := loadStates(ctx, tx, tk.Workspace)
		if err != nil {
			return err
		}
		prev, had := states[tk.TargetID]
		dg := ""
		if had {
			dg = prev.digest()
		}
		if dg != tk.stateDigest {
			return nil
		}
		if had && (prev.Address != tk.Address || prev.EndpointRevision != tk.EndpointRevision) {
			// The endpoint changed: the old resolution never continues.
			if err := closeOpenSegments(ctx, tx, tk.Workspace, tk.TargetID, now); err != nil {
				return err
			}
			prev = DNSState{}
		}
		d := Decide(prev, tk, ans, policy, now)
		if d.CloseOpen {
			if err := closeOpenSegments(ctx, tx, tk.Workspace, tk.TargetID, now); err != nil {
				return err
			}
			d.State.Generation, d.State.ActivatedAt = 0, time.Time{}
		}
		if d.NewGeneration {
			g, err := s.openGeneration(ctx, tx, tk, d.State.IP, now)
			if errors.Is(err, errHistoryFull) {
				d.State.Status, d.State.Error, d.State.IP = DNSError, DNSErrHistoryCapacity, ""
				d.State.Generation, d.State.ActivatedAt = 0, time.Time{}
				d.State.Failures = min(prev.Failures+1, maxFailure)
				d.State.NextRefreshAt = now.Add(backoff[d.State.Failures-1])
				if err := closeOpenSegments(ctx, tx, tk.Workspace, tk.TargetID, now); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else {
				d.State.Generation, d.State.ActivatedAt = g, now
			}
		}
		if err := upsertState(ctx, tx, tk, d.State); err != nil {
			return err
		}
		out, outcome = d.State, CommitApplied
		return nil
	})
	return out, outcome, err
}

// CloseBlockedOrExpiredDNS revalidates active DNS leases against now and the
// current policy inside one write transaction, closing open dns_generations
// whenever the workspace became inactive, TTL expired, or policy blocks the IP.
func (s *CustomStore) CloseBlockedOrExpiredDNS(ctx context.Context, ws string, policyFor func(CustomTarget, map[string]DNSState) AddressPolicy, now time.Time) (bool, error) {
	changed := false
	err := s.Store.Write(ctx, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && status != "active") {
			res1, e1 := tx.ExecContext(ctx, `UPDATE dns_generations SET ended_at = max(started_at, ?) WHERE workspace_id=? AND ended_at IS NULL`, epoch(now), ws)
			if e1 != nil {
				return e1
			}
			res2, e2 := tx.ExecContext(ctx, `UPDATE custom_ping_endpoint_windows SET ended_at = max(started_at, ?) WHERE workspace_id=? AND ended_at IS NULL`, epoch(now), ws)
			if e2 != nil {
				return e2
			}
			n1, _ := res1.RowsAffected()
			n2, _ := res2.RowsAffected()
			changed = n1 > 0 || n2 > 0
			return nil
		}
		if err != nil {
			return err
		}
		ts, err := loadTargets(ctx, tx, ws)
		if err != nil {
			return err
		}
		states, err := loadStates(ctx, tx, ws)
		if err != nil {
			return err
		}
		for _, c := range ts {
			if !c.Enabled || c.Kind != KindDNS {
				continue
			}
			st, ok := states[c.ID]
			if !ok || st.Address != c.Address || st.EndpointRevision != c.EndpointRevision || st.IP == "" {
				continue
			}
			if st.Status != DNSOK && st.Status != DNSStale {
				continue
			}
			nextStatus, nextErr := "", ""
			if !st.ExpiresAt.After(now) {
				nextStatus, nextErr = DNSStale, DNSErrTTLExpired
			} else if policyFor != nil {
				pol := policyFor(c, states)
				pfx := make([]netip.Prefix, 0, len(c.PrivateCIDRs))
				for _, cidr := range c.PrivateCIDRs {
					if p, err := netip.ParsePrefix(cidr); err == nil {
						pfx = append(pfx, p)
					}
				}
				a, err := netip.ParseAddr(st.IP)
				if err != nil || !privateAllowed(a, pfx) {
					nextStatus, nextErr = DNSPolicyBlocked, DNSErrPolicy
				} else if code, src := pol.Check(a); code != PolicyOK {
					nextStatus = DNSPolicyBlocked
					if code == PolicyDuplicate && src != "player-network" {
						nextErr = DNSErrInventory
					} else {
						nextErr = DNSErrPolicy
					}
				}
			}
			if nextStatus == "" {
				continue
			}
			if err := closeOpenSegments(ctx, tx, ws, c.ID, now); err != nil {
				return err
			}
			st.Status, st.Error = nextStatus, nextErr
			st.IP, st.Generation, st.ActivatedAt = "", 0, time.Time{}
			st.NextRefreshAt = now
			if err := upsertState(ctx, tx, Ticket{Workspace: ws, TargetID: c.ID}, st); err != nil {
				return err
			}
			states[c.ID] = st
			changed = true
		}
		return nil
	})
	return changed, err
}

var errHistoryFull = errors.New("history capacity")

// openGeneration closes the target's open window and opens the next
// Workspace generation for ip. Samples at or before the activation time
// never belong to it (sample_not_before).
func (s *CustomStore) openGeneration(ctx context.Context, tx *sql.Tx, tk Ticket, ip string, now time.Time) (int64, error) {
	if err := closeOpenSegments(ctx, tx, tk.Workspace, tk.TargetID, now); err != nil {
		return 0, err
	}
	cut := epoch(now.Add(-HistoryRetention))
	if _, err := tx.ExecContext(ctx, `DELETE FROM dns_generations WHERE workspace_id=? AND ended_at IS NOT NULL AND ended_at < ?`, tk.Workspace, cut); err != nil {
		return 0, err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM dns_generations WHERE workspace_id=?`, tk.Workspace).Scan(&n); err != nil {
		return 0, err
	}
	if n >= MaxHistorySegments {
		return 0, errHistoryFull
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_meta (workspace_id, revision) VALUES (?, 0) ON CONFLICT (workspace_id) DO NOTHING`, tk.Workspace); err != nil {
		return 0, err
	}
	var g int64
	if err := tx.QueryRowContext(ctx, `UPDATE custom_ping_meta SET last_generation = max(last_generation,
			(SELECT ifnull(max(generation), 0) FROM dns_generations WHERE workspace_id = ?)) + 1
		WHERE workspace_id=? RETURNING last_generation`, tk.Workspace, tk.Workspace).Scan(&g); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO dns_targets (workspace_id, id, address, current_generation) VALUES (?, ?, ?, ?)
		ON CONFLICT (workspace_id, id) DO UPDATE SET address=excluded.address, current_generation=excluded.current_generation`,
		tk.Workspace, tk.TargetID, tk.Address, g); err != nil {
		return 0, err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO dns_generations (workspace_id, target_id, generation, ip, started_at, ended_at, sample_not_before)
		VALUES (?, ?, ?, ?, ?, NULL, ?)`, tk.Workspace, tk.TargetID, g, ip, epoch(now), epoch(now))
	return g, err
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return timefmt.Format(t)
}

func upsertState(ctx context.Context, tx *sql.Tx, tk Ticket, d DNSState) error {
	if d.IPs == nil {
		d.IPs = []string{}
	}
	ips, _ := json.Marshal(d.IPs)
	var ip any
	if d.IP != "" {
		ip = d.IP
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_dns_state (workspace_id, target_id, address, endpoint_revision, status, error, ips, ip,
			expires_at, resolved_at, next_refresh_at, failures, generation, activated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (workspace_id, target_id) DO UPDATE SET address=excluded.address, endpoint_revision=excluded.endpoint_revision,
			status=excluded.status, error=excluded.error, ips=excluded.ips, ip=excluded.ip, expires_at=excluded.expires_at,
			resolved_at=excluded.resolved_at, next_refresh_at=excluded.next_refresh_at, failures=excluded.failures,
			generation=excluded.generation, activated_at=excluded.activated_at`,
		tk.Workspace, tk.TargetID, d.Address, d.EndpointRevision, d.Status, d.Error, string(ips), ip,
		timefmt.Format(d.ExpiresAt), nullTime(d.ResolvedAt), timefmt.Format(d.NextRefreshAt), d.Failures, d.Generation, nullTime(d.ActivatedAt))
	return err
}
