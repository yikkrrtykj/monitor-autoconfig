package inventory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

// Read-side checks for state the collection runtime keeps in memory
// (B1 close-out): FDB attributions served from the cache, the memo that
// suppresses unchanged isolated observations, and the boot epoch baseline
// seeded after a restart. Each is answered from the database in one read
// transaction, so a decision or state change committed before that
// transaction is always seen.

// FDBClaim is a confirmed FDB attribution held in memory: the device that
// held Address when the read was taken, its boot epoch and, when mapped,
// the stable port of IfIndex in that epoch.
type FDBClaim struct {
	Address  string
	DeviceID string
	Epoch    string
	IfIndex  int
	PortID   string
}

// Verdicts of an FDB claim.
const (
	FDBClaimCurrent         = ""
	FDBClaimIdentityChanged = "identity_changed"     // holder, state, lifecycle, epoch or live source changed
	FDBClaimPortChanged     = "port_mapping_changed" // the ifIndex no longer maps to PortID in Epoch
)

// VerifyFDBClaims re-checks claims against the database in one read
// transaction. active is false when the Workspace is not active; the claims
// are then not checked (nothing may be served as current). A claim is
// current when the device still holds the address, is verified and not
// retired, its live observation is still this source's observation of the
// address in the same boot epoch, and the ifIndex still maps to the same
// stable port.
func (r *Repository) VerifyFDBClaims(ctx context.Context, ws, source string, claims []FDBClaim) (bool, []string, error) {
	verdicts := make([]string, len(claims))
	active := false
	err := r.read(ctx, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if active = status == "active"; !active {
			return nil
		}
		byAddress := map[string]Attribution{}
		for i, c := range claims {
			a, ok := byAddress[c.Address]
			if !ok {
				if a, err = targetAttribution(ctx, tx, ws, source, c.Address, true); err != nil {
					return err
				}
				byAddress[c.Address] = a
			}
			switch {
			case a.DeviceID != c.DeviceID || a.IdentityState != "verified" || a.Lifecycle == "retired" ||
				a.BootEpoch == "" || a.BootEpoch != c.Epoch:
				verdicts[i] = FDBClaimIdentityChanged
			case c.PortID != "" && a.Ports[c.IfIndex] != c.PortID:
				verdicts[i] = FDBClaimPortChanged
			}
		}
		return nil
	})
	return active, verdicts, err
}

// IsolationState is a token of the state an isolated observation of
// address depends on: its review (state and resolution) and the identity
// state and lifecycle of the address holder and of every review candidate.
// A memo that suppresses re-submitting an unchanged isolated observation is
// valid only while the token is unchanged: a human decision, a conflict
// mark, a retirement or a new holder ends it.
func (r *Repository) IsolationState(ctx context.Context, ws, reviewID, address string) (string, error) {
	var token string
	err := r.read(ctx, func(tx *sql.Tx) error {
		var err error
		token, err = isolationState(ctx, tx, ws, reviewID, address)
		return err
	})
	return token, err
}

func isolationState(ctx context.Context, tx *sql.Tx, ws, reviewID, address string) (string, error) {
	var parts []string
	var candidates []string
	if reviewID != "" {
		var state, resolution, list string
		err := tx.QueryRowContext(ctx, `SELECT state, ifnull(resolution, ''), candidates FROM identity_reviews WHERE workspace_id=? AND id=?`,
			ws, reviewID).Scan(&state, &resolution, &list)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			parts = append(parts, "review="+reviewID+":missing")
		case err != nil:
			return "", err
		default:
			parts = append(parts, "review="+reviewID+":"+state+":"+resolution)
			if err := json.Unmarshal([]byte(list), &candidates); err != nil {
				return "", err
			}
		}
	}
	holder, err := addressHolder(ctx, tx, ws, address)
	if err != nil {
		return "", err
	}
	parts = append(parts, "holder="+holder)
	devices := append([]string{holder}, candidates...)
	sort.Strings(devices)
	for i, id := range devices {
		if id == "" || (i > 0 && devices[i-1] == id) {
			continue
		}
		var state, lifecycle string
		err := tx.QueryRowContext(ctx, `SELECT identity_state, lifecycle FROM devices WHERE workspace_id=? AND id=?`, ws, id).Scan(&state, &lifecycle)
		if errors.Is(err, sql.ErrNoRows) {
			state, lifecycle = "missing", "missing"
		} else if err != nil {
			return "", err
		}
		parts = append(parts, id+"="+state+":"+lifecycle)
	}
	return strings.Join(parts, "|"), nil
}

// LatestEpoch returns the boot epoch baseline of source at address for a
// restarted collector: the epoch of the address holder's live observation
// when that is this source's observation of this address, and the time it
// last succeeded. The live view only moves forward on accepted
// observations, so late, isolated (review) and conflicting records never
// replace the baseline; with no such observation there is no baseline.
func (r *Repository) LatestEpoch(ctx context.Context, ws, source, address string) (string, time.Time, bool, error) {
	var a Attribution
	err := r.read(ctx, func(tx *sql.Tx) error {
		var err error
		a, err = targetAttribution(ctx, tx, ws, source, address, false)
		return err
	})
	if err != nil || a.BootEpoch == "" {
		return "", time.Time{}, false, err
	}
	return a.BootEpoch, a.LastSuccess, true, nil
}
