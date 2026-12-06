package ping

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// SyncTargetWindows persists the authorization windows of the configured
// targets of the applied configurations (B3-R2-3): a window opens when a
// target (key and address) is configured for an active Workspace and closes
// when it is removed, its Workspace is no longer applied or is inactive.
// It is idempotent and runs on every configuration apply.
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

// authWindows returns the persisted authorization windows of a non-custom
// target in ws (player seat bindings for a player target, configured target
// windows otherwise) and the windows in which another Workspace held the
// same address through a configured target or a player binding.
func authWindows(ctx context.Context, st *storage.Store, ws string, t Target, from, to time.Time) (own, others []infra.Interval, err error) {
	lo, hi := timefmt.Format(from), timefmt.Format(to)
	limit := infra.MaxBindingWindows * 4
	scan := func(rows *sql.Rows, dst *[]infra.Interval) error {
		defer rows.Close()
		for rows.Next() {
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
		var rows *sql.Rows
		var err error
		if t.Category == CategoryPlayer || t.Job == infra.PlayerPingJob {
			rows, err = tx.QueryContext(ctx, `SELECT valid_from, valid_to FROM player_seat_bindings
				WHERE workspace_id=? AND ip=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to > ?) ORDER BY valid_from LIMIT ?`,
				ws, t.Address, hi, lo, limit)
		} else {
			rows, err = tx.QueryContext(ctx, `SELECT valid_from, valid_to FROM ping_target_windows
				WHERE workspace_id=? AND target_key=? AND address=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to > ?) ORDER BY valid_from LIMIT ?`,
				ws, t.Key, t.Address, hi, lo, limit)
		}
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
		if err := scan(rows, &others); err != nil {
			return err
		}
		if rows, err = tx.QueryContext(ctx, `SELECT valid_from, valid_to FROM player_seat_bindings
			WHERE workspace_id<>? AND ip=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to > ?) ORDER BY valid_from LIMIT ?`,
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
