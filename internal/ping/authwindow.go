package ping

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// playerKeyPrefix marks the player probe windows, owned by the players
// runtime (SyncPlayerWindows); SyncTargetWindows never touches them.
const playerKeyPrefix = infra.PlayerPingJob + "|"

func isPlayerKey(key string) bool { return strings.HasPrefix(key, playerKeyPrefix) }

// SyncTargetWindows persists the authorization windows of the configured
// targets of the applied configurations (B3-R2-3): a window opens when a
// target (key and address) is configured for an active Workspace and closes
// when it is removed, its Workspace is no longer applied or is inactive.
// It is idempotent and runs on every configuration apply. Player probe
// windows are left to SyncPlayerWindows.
func SyncTargetWindows(ctx context.Context, st *storage.Store, cfgs []Config, now time.Time) error {
	if st == nil {
		return nil
	}
	want := map[string]map[string]string{} // ws -> key -> address
	for _, c := range cfgs {
		m := map[string]string{}
		for _, t := range c.Targets {
			m[t.Job+"|"+t.Address] = t.Address
		}
		want[c.WorkspaceID] = m
	}
	nowTS := timefmt.Format(now.UTC())
	return st.Write(ctx, func(tx *sql.Tx) error {
		active := map[string]bool{}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM workspaces WHERE status='active'`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			active[id] = true
		}
		if err := rows.Close(); err != nil {
			return err
		}
		type open struct{ ws, key, addr, from string }
		var cur []open
		rows, err = tx.QueryContext(ctx, `SELECT workspace_id, target_key, address, valid_from FROM ping_target_windows WHERE valid_to IS NULL`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var o open
			if err := rows.Scan(&o.ws, &o.key, &o.addr, &o.from); err != nil {
				rows.Close()
				return err
			}
			cur = append(cur, o)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		have := map[string]bool{}
		for _, o := range cur {
			if isPlayerKey(o.key) {
				continue
			}
			if addr, ok := want[o.ws][o.key]; ok && addr == o.addr && active[o.ws] {
				have[o.ws+"\x00"+o.key] = true
				continue
			}
			to := nowTS
			if to < o.from {
				to = o.from
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ping_target_windows SET valid_to=? WHERE workspace_id=? AND target_key=? AND valid_from=?`,
				to, o.ws, o.key, o.from); err != nil {
				return err
			}
		}
		wss := make([]string, 0, len(want))
		for ws := range want {
			wss = append(wss, ws)
		}
		sort.Strings(wss)
		for _, ws := range wss {
			if !active[ws] {
				continue
			}
			for key, addr := range want[ws] {
				if have[ws+"\x00"+key] {
					continue
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO ping_target_windows (workspace_id, target_key, address, valid_from, valid_to)
					VALUES (?, ?, ?, ?, NULL) ON CONFLICT DO NOTHING`, ws, key, addr, nowTS); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// SyncPlayerWindows persists the player probe authorization windows (B3-R3)
// from the target sets the players runtime offers: want maps a Workspace to
// the addresses it probes now. Open windows of the Workspaces in scope (nil:
// every Workspace) whose address is no longer wanted are closed at now, and
// missing ones are opened at now. The window follows the offered probe
// target, not the physical seat binding, and does not wait for a sample.
func SyncPlayerWindows(ctx context.Context, st *storage.Store, want map[string][]string, scope map[string]bool, now time.Time) error {
	if st == nil {
		return nil
	}
	nowTS := timefmt.Format(now.UTC())
	return st.Write(ctx, func(tx *sql.Tx) error {
		type open struct{ ws, key, from string }
		var cur []open
		rows, err := tx.QueryContext(ctx, `SELECT workspace_id, target_key, valid_from FROM ping_target_windows
			WHERE valid_to IS NULL AND target_key LIKE 'player-ping|%'`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var o open
			if err := rows.Scan(&o.ws, &o.key, &o.from); err != nil {
				rows.Close()
				return err
			}
			cur = append(cur, o)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		wanted := map[string]bool{}
		for ws, addrs := range want {
			for _, a := range addrs {
				wanted[ws+"\x00"+playerKeyPrefix+a] = true
			}
		}
		have := map[string]bool{}
		for _, o := range cur {
			if scope != nil && !scope[o.ws] {
				continue
			}
			if wanted[o.ws+"\x00"+o.key] {
				have[o.ws+"\x00"+o.key] = true
				continue
			}
			to := nowTS
			if to < o.from {
				to = o.from
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ping_target_windows SET valid_to=? WHERE workspace_id=? AND target_key=? AND valid_from=?`,
				to, o.ws, o.key, o.from); err != nil {
				return err
			}
		}
		wss := make([]string, 0, len(want))
		for ws := range want {
			wss = append(wss, ws)
		}
		sort.Strings(wss)
		for _, ws := range wss {
			if scope != nil && !scope[ws] {
				continue
			}
			// V2.0-C C5: an old players task never re-opens a window of a
			// Workspace that left active after it computed its targets.
			var status string
			if err := tx.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if status != "active" {
				continue
			}
			addrs := append([]string(nil), want[ws]...)
			sort.Strings(addrs)
			for _, a := range addrs {
				key := playerKeyPrefix + a
				if have[ws+"\x00"+key] {
					continue
				}
				have[ws+"\x00"+key] = true
				if _, err := tx.ExecContext(ctx, `INSERT INTO ping_target_windows (workspace_id, target_key, address, valid_from, valid_to)
					VALUES (?, ?, ?, ?, NULL) ON CONFLICT DO NOTHING`, ws, key, a, nowTS); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// liveWindow is the current authorization of a non-device target: the
// open own window and the latest end of another Workspace's window on the
// same address (otherOpen: another Workspace holds it now).
type liveWindow struct {
	from      time.Time
	otherTo   time.Time
	otherOpen bool
}

// liveWindows loads the current authorization windows of ws's non-device
// targets (B3-R3) in one read: own open windows by key and, per address,
// other Workspaces' windows still open or closed after since.
func liveWindows(ctx context.Context, st *storage.Store, ws string, since time.Time) (map[string]liveWindow, map[string]liveWindow, error) {
	own := map[string]liveWindow{}
	byAddr := map[string]liveWindow{}
	err := st.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT target_key, address, valid_from FROM ping_target_windows WHERE workspace_id=? AND valid_to IS NULL`, ws)
		if err != nil {
			return err
		}
		for rows.Next() {
			var key, addr, f string
			if err := rows.Scan(&key, &addr, &f); err != nil {
				rows.Close()
				return err
			}
			ft, err := timefmt.Parse(f)
			if err != nil {
				rows.Close()
				return err
			}
			own[key+"\x00"+addr] = liveWindow{from: ft}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT address, valid_to FROM ping_target_windows
			WHERE workspace_id<>? AND (valid_to IS NULL OR valid_to > ?)`, ws, timefmt.Format(since.UTC()))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var addr string
			var to sql.NullString
			if err := rows.Scan(&addr, &to); err != nil {
				return err
			}
			o := byAddr[addr]
			if !to.Valid {
				o.otherOpen = true
			} else if tt, err := timefmt.Parse(to.String); err != nil {
				return err
			} else if tt.After(o.otherTo) {
				o.otherTo = tt
			}
			byAddr[addr] = o
		}
		return rows.Err()
	})
	return own, byAddr, err
}

// hasTargetWindow reports whether ws ever had an authorization window for
// key (a removed configured or player target keeps its history).
func hasTargetWindow(ctx context.Context, st *storage.Store, ws, key string) (string, bool, error) {
	var addr string
	err := st.Read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT address FROM ping_target_windows WHERE workspace_id=? AND target_key=? ORDER BY valid_from DESC LIMIT 1`, ws, key).Scan(&addr)
	})
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return addr, err == nil, err
}

// HistoryWindowBudget bounds the authorization windows read per subject
// and holder for one history query (V2.0-C C5).
const HistoryWindowBudget = infra.MaxBindingWindows * 4

// ErrHistoryWindowBudget is the explicit error of a history query whose
// authorization windows exceed the budget: the result would be incomplete
// (and could misattribute another holder's samples), so none is returned.
func ErrHistoryWindowBudget() error {
	return apperr.Reasoned(apperr.CodeBadRequest, "history_window_budget_exceeded",
		"too many authorization windows in the requested range; narrow the time range", map[string]any{"limit": HistoryWindowBudget})
}

// authWindows returns the persisted authorization windows of a non-custom
// target in ws (its probe windows: configured targets and player probe
// targets alike, B3-R3) and the windows in which another Workspace probed
// the same address. Physical seat bindings are not authorization.
func authWindows(ctx context.Context, st *storage.Store, ws string, t Target, from, to time.Time) (own, others []infra.Interval, err error) {
	lo, hi := timefmt.Format(from), timefmt.Format(to)
	limit := HistoryWindowBudget + 1
	scan := func(rows *sql.Rows, dst *[]infra.Interval) error {
		defer rows.Close()
		for rows.Next() {
			if len(*dst) >= HistoryWindowBudget {
				// More windows than the budget: refuse the whole result
				// rather than silently dropping another holder's windows.
				return ErrHistoryWindowBudget()
			}
			var f string
			var tt sql.NullString
			if err := rows.Scan(&f, &tt); err != nil {
				return err
			}
			ft, err := timefmt.Parse(f)
			if err != nil {
				return err
			}
			iv := infra.Interval{From: ft}
			if tt.Valid {
				if iv.To, err = timefmt.Parse(tt.String); err != nil {
					return err
				}
			}
			*dst = append(*dst, iv)
		}
		return rows.Err()
	}
	err = st.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT valid_from, valid_to FROM ping_target_windows
			WHERE workspace_id=? AND target_key=? AND address=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to > ?) ORDER BY valid_from LIMIT ?`,
			ws, t.Key, t.Address, hi, lo, limit)
		if err != nil {
			return err
		}
		if err := scan(rows, &own); err != nil {
			return err
		}
		if rows, err = tx.QueryContext(ctx, `SELECT valid_from, valid_to FROM ping_target_windows
			WHERE workspace_id<>? AND address=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to > ?) ORDER BY valid_from LIMIT ?`,
			ws, t.Address, hi, lo, limit); err != nil {
			return err
		}
		return scan(rows, &others)
	})
	return own, others, err
}

// mergeIntervals merges overlapping or touching intervals (To zero: open).
func mergeIntervals(in []infra.Interval) []infra.Interval {
	if len(in) == 0 {
		return nil
	}
	s := append([]infra.Interval(nil), in...)
	sort.Slice(s, func(i, j int) bool { return s[i].From.Before(s[j].From) })
	out := []infra.Interval{s[0]}
	for _, iv := range s[1:] {
		last := &out[len(out)-1]
		if last.To.IsZero() {
			continue
		}
		if !iv.From.After(last.To) {
			if iv.To.IsZero() || iv.To.After(last.To) {
				last.To = iv.To
			}
			continue
		}
		out = append(out, iv)
	}
	return out
}

// intervalWindows clips authorization intervals to [effStart, reqEnd]: a
// window starts inclusively and ends exclusively at its interval end (the
// next holder's sample at that instant is never read), and other holders'
// intervals are subtracted.
func intervalWindows(addr string, own, others []infra.Interval, effStart, reqEnd time.Time) []Window {
	var out []Window
	for _, iv := range mergeIntervals(own) {
		w := Window{Address: addr, From: maxTime(effStart, iv.From), To: reqEnd}
		if !iv.To.IsZero() && !iv.To.After(reqEnd) {
			w.To, w.EndExclusive = iv.To, true
		}
		out = append(out, subtractIntervals(w, others)...)
	}
	return out
}

// unattributed is the complement of wins in [from, to]: ranges whose
// ownership could not be proven and are reported unavailable.
func unattributed(wins []Window, from, to time.Time) []TimeRange {
	sorted := append([]Window(nil), wins...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].From.Before(sorted[j].From) })
	var out []TimeRange
	cur := from
	for _, w := range sorted {
		if w.From.After(cur) {
			out = append(out, TimeRange{From: timefmt.Format(cur), To: timefmt.Format(w.From)})
		}
		if w.To.After(cur) {
			cur = w.To
		}
	}
	if to.After(cur) {
		out = append(out, TimeRange{From: timefmt.Format(cur), To: timefmt.Format(to)})
	}
	return out
}
