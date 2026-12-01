package prom

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Segment is one time window in which a Workspace's device (or port) is
// bound to a Prometheus target (and ifIndex). Raw metrics carry no
// Workspace label; these windows are the only isolation.
//
// From and To are clipped to the query range; BindingFrom is the true
// start of the binding (address and ifIndex windows both holding), which
// decides data attribution whatever the query range (B0-R01).
type Segment struct {
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`
	BindingFrom time.Time `json:"binding_from"`
	Target      string    `json:"target"`
	IfIndex     int       `json:"if_index,omitempty"`
	// Closed is set when the window ended inside the queried range: the
	// window is then half-open [From, To) and a sample at To belongs to the
	// next holder, never to this one.
	Closed bool `json:"-"`
}

// Binding is the resolved, exclusive history of a query subject.
type Binding struct {
	Segments    []Segment
	Fingerprint string
}

type window struct {
	from, to time.Time
	closed   bool
	value    string
	ifIndex  int
}

func parseWindow(from string, to sql.NullString, end time.Time) (time.Time, time.Time, bool) {
	f, err := timefmt.Parse(from)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	t := end
	if to.Valid {
		if t, err = timefmt.Parse(to.String); err != nil {
			return time.Time{}, time.Time{}, false
		}
	}
	return f, t, true
}

// resolveBinding returns the segments of device (and, for a port, its
// ifIndex) within [start, end] for Workspace ws, read in one transaction.
// It fails closed when the subject is unknown in ws, when any segment's
// target address was held in an overlapping window by a device of another
// Workspace or another device of this one (the metrics could belong to
// either), or when the history is too fragmented.
func resolveBinding(ctx context.Context, tx *sql.Tx, ws, deviceID, portID string, start, end time.Time, maxSegments int) (Binding, error) {
	if portID != "" {
		var dev string
		err := tx.QueryRowContext(ctx, `SELECT device_id FROM ports WHERE workspace_id=? AND id=?`, ws, portID).Scan(&dev)
		if errors.Is(err, sql.ErrNoRows) {
			return Binding{}, apperr.New(apperr.CodeNotFound, "port not found")
		}
		if err != nil {
			return Binding{}, err
		}
		if deviceID != "" && deviceID != dev {
			return Binding{}, apperr.New(apperr.CodeBadRequest, "port does not belong to device")
		}
		deviceID = dev
	}
	var one int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM devices WHERE workspace_id=? AND id=?`, ws, deviceID).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Binding{}, apperr.New(apperr.CodeNotFound, "device not found")
		}
		return Binding{}, err
	}
	lo, hi := timefmt.Format(start), timefmt.Format(end)
	// B0-R05: every history read is bounded before anything is combined:
	// one row more than the segment limit is enough to refuse.
	limit := maxSegments + 1
	addresses, err := windows(ctx, tx, `SELECT address, valid_from, valid_to, 0 FROM management_addresses
		WHERE workspace_id=? AND device_id=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to >= ?) ORDER BY valid_from LIMIT ?`, end, ws, deviceID, hi, lo, limit)
	if err != nil {
		return Binding{}, err
	}
	if len(addresses) > maxSegments {
		return Binding{}, tooFragmented(maxSegments)
	}
	var segments []Segment
	if portID == "" {
		for _, a := range addresses {
			segments = append(segments, Segment{From: a.from, To: a.to, BindingFrom: a.from, Target: a.value, Closed: a.closed})
		}
	} else {
		indexes, err := windows(ctx, tx, `SELECT '', valid_from, valid_to, if_index FROM port_index_map
			WHERE workspace_id=? AND port_id=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to >= ?) ORDER BY valid_from LIMIT ?`, end, ws, portID, hi, lo, limit)
		if err != nil {
			return Binding{}, err
		}
		if len(indexes) > maxSegments {
			return Binding{}, tooFragmented(maxSegments)
		}
		// Both lists are sorted and non-overlapping: a linear merge yields
		// at most len(a)+len(i) intersections.
		for i, j := 0, 0; i < len(addresses) && j < len(indexes); {
			a, ix := addresses[i], indexes[j]
			from, to := later(a.from, ix.from), earlier(a.to, ix.to)
			if from.Before(to) {
				closed := (a.closed && !a.to.After(to)) || (ix.closed && !ix.to.After(to))
				segments = append(segments, Segment{From: from, To: to, BindingFrom: from, Target: a.value, IfIndex: ix.ifIndex, Closed: closed})
				if len(segments) > maxSegments {
					return Binding{}, tooFragmented(maxSegments)
				}
			}
			if a.to.Before(ix.to) {
				i++
			} else {
				j++
			}
		}
	}
	var clipped []Segment
	for _, seg := range segments {
		if seg.To.After(end) {
			seg.To, seg.Closed = end, false
		}
		seg.From = later(seg.From, start)
		if seg.From.Before(seg.To) {
			if _, err := netip.ParseAddr(seg.Target); err != nil {
				return Binding{}, apperr.New(apperr.CodeConflict, "binding target is not an IP address")
			}
			clipped = append(clipped, seg)
		}
	}

	// Exclusivity: nobody else may have held the same target address in an
	// overlapping window, in any Workspace.
	for _, seg := range clipped {
		var other string
		err := tx.QueryRowContext(ctx, `SELECT workspace_id FROM management_addresses
			WHERE address=? AND NOT (workspace_id=? AND device_id=?) AND valid_from < ? AND (valid_to IS NULL OR valid_to > ?) LIMIT 1`,
			seg.Target, ws, deviceID, timefmt.Format(seg.To), timefmt.Format(seg.From)).Scan(&other)
		if err == nil {
			return Binding{}, apperr.New(apperr.CodeConflict, "the target address was bound elsewhere in this time range; metrics cannot be attributed")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Binding{}, err
		}
	}
	sort.Slice(clipped, func(i, j int) bool { return clipped[i].From.Before(clipped[j].From) })
	h := sha256.New()
	for _, seg := range clipped {
		fmt.Fprintf(h, "%d|%d|%d|%t|%s|%d\n", seg.BindingFrom.UnixNano(), seg.From.UnixNano(), seg.To.UnixNano(), seg.Closed, seg.Target, seg.IfIndex)
	}
	return Binding{Segments: clipped, Fingerprint: hex.EncodeToString(h.Sum(nil))}, nil
}

// windowRowsRead counts history rows read (tests: the read is bounded).
var windowRowsRead countingInt

func windows(ctx context.Context, tx *sql.Tx, query string, end time.Time, args ...any) ([]window, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []window
	for rows.Next() {
		windowRowsRead.add()
		var value, from string
		var to sql.NullString
		var ifIndex int
		if err := rows.Scan(&value, &from, &to, &ifIndex); err != nil {
			return nil, err
		}
		f, t, ok := parseWindow(from, to, end)
		if !ok {
			return nil, errors.New("unparseable binding window")
		}
		out = append(out, window{from: f, to: t, closed: to.Valid, value: strings.TrimSpace(value), ifIndex: ifIndex})
	}
	return out, rows.Err()
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func tooFragmented(limit int) error {
	return apperr.New(apperr.CodeBadRequest, fmt.Sprintf("binding history has more than %d windows in this range; narrow the range", limit))
}
