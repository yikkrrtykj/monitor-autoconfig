package inventory

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// FDB evidence classification (B3-4). A forwarding entry served from the
// in-memory cache is evidence only for the moment the switch was read.
// Before any consumer (player seats, server attachment) uses it, the entry
// is checked against the database as of its observation time, in one read
// transaction:
//
//   - identity: the device still holds the address, is verified, not
//     retired, and is in the same boot epoch as the read;
//   - mapping window: the ifIndex mapped to the bound port at the
//     observation time (valid_from <= observed < valid_to) and that same
//     mapping is still open now. A mapping that ended (frozen hardware
//     evidence, module or port replacement) or was re-opened after the
//     observation (resume, ifIndex reuse) makes the entry Historical;
//   - port role: a LAG (or LAG member), an active link (uplink / backbone)
//     or a port carrying several MACs is never an edge location;
//   - VLAN scope: an entry outside the consumer's FDB IDs is Unknown;
//   - strength: system continuity (sysName, sysObjectID, uptime) is not
//     physical identity. The entry is Confirmed only while the device's
//     last successful full inventory read (last_success_at, content with
//     serials unchanged) in the same epoch is within ContinuityMax of the
//     observation; otherwise it is at most Suspected.
const (
	FDBConfirmed  = "confirmed"
	FDBSuspected  = "suspected"
	FDBUnknown    = "unknown"
	FDBHistorical = "historical"
)

// Port roles of an FDB location.
const (
	PortRoleEdge     = "edge"
	PortRoleShared   = "shared" // several MACs: trunk or unmanaged segment
	PortRoleLAG      = "lag"
	PortRoleUplink   = "uplink" // an active link (LLDP / CDP)
	PortRoleUnmapped = "unmapped"
)

// FDBEvidenceClaim is one cached location to classify.
type FDBEvidenceClaim struct {
	Address    string
	Confirmed  bool // the cache attributed the read (system continuity)
	DeviceID   string
	Epoch      string
	IfIndex    int
	PortID     string
	FDBID      int
	PortMACs   int
	ObservedAt time.Time
}

// FDBEvidencePolicy is the consumer's policy.
type FDBEvidencePolicy struct {
	// FDBIDs limits the VLANs / FDB IDs that count (empty: any).
	FDBIDs map[int]bool
	// MaxAge: older observations are Unknown (stale).
	MaxAge time.Duration
	// ContinuityMax bounds observation - last identity read for
	// Confirmed (default 15 min).
	ContinuityMax time.Duration
}

// FDBEvidence is the classification of one claim.
type FDBEvidence struct {
	Level    string   `json:"level"`
	PortRole string   `json:"port_role"`
	Reasons  []string `json:"reasons,omitempty"`
	// Mapping window of the port at the observation (when found).
	MappedFrom string `json:"mapped_from,omitempty"`
	MappedTo   string `json:"mapped_to,omitempty"`
}

// ClassifyFDB classifies claims as of now. active is false when the
// Workspace is not active (nothing is classified).
func (r *Repository) ClassifyFDB(ctx context.Context, ws, source string, claims []FDBEvidenceClaim, p FDBEvidencePolicy, now time.Time) (bool, []FDBEvidence, error) {
	if p.ContinuityMax <= 0 {
		p.ContinuityMax = 15 * time.Minute
	}
	out := make([]FDBEvidence, len(claims))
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
		attr := map[string]Attribution{}
		for i, c := range claims {
			e := &out[i]
			e.PortRole = PortRoleUnmapped
			reason := func(s string) { e.Reasons = append(e.Reasons, s) }
			if p.MaxAge > 0 && now.Sub(c.ObservedAt) > p.MaxAge {
				e.Level = FDBUnknown
				reason("observation_stale")
				continue
			}
			if len(p.FDBIDs) > 0 && !p.FDBIDs[c.FDBID] {
				e.Level = FDBUnknown
				reason("vlan_out_of_scope")
				continue
			}
			if !c.Confirmed {
				e.Level = FDBUnknown
				reason("attribution_unconfirmed")
				continue
			}
			a, ok := attr[c.Address]
			if !ok {
				if a, err = targetAttribution(ctx, tx, ws, source, c.Address, false); err != nil {
					return err
				}
				attr[c.Address] = a
			}
			if a.DeviceID != c.DeviceID || a.IdentityState != "verified" || a.Lifecycle == "retired" || a.BootEpoch == "" || a.BootEpoch != c.Epoch {
				e.Level = FDBHistorical
				reason("identity_changed")
				continue
			}
			if c.PortID == "" {
				e.Level = FDBUnknown
				reason("port_unmapped")
				continue
			}
			obs := timefmt.Format(c.ObservedAt)
			var from string
			var to sql.NullString
			err := tx.QueryRowContext(ctx, `SELECT valid_from, valid_to FROM port_index_map
				WHERE workspace_id=? AND device_id=? AND port_id=? AND if_index=? AND boot_epoch=? AND valid_from <= ? AND (valid_to IS NULL OR valid_to > ?)
				ORDER BY valid_from DESC LIMIT 1`, ws, c.DeviceID, c.PortID, c.IfIndex, c.Epoch, obs, obs).Scan(&from, &to)
			if errors.Is(err, sql.ErrNoRows) {
				e.Level = FDBHistorical
				reason("mapping_window_mismatch") // ifIndex reuse or a port not mapped at the observation
				continue
			}
			if err != nil {
				return err
			}
			e.MappedFrom = from
			if to.Valid {
				e.MappedTo = to.String
				e.Level = FDBHistorical
				reason("mapping_ended_after_observation") // freeze, replacement or remap since
				continue
			}
			var kind, state string
			if err := tx.QueryRowContext(ctx, `SELECT kind, state FROM ports WHERE workspace_id=? AND device_id=? AND id=?`, ws, c.DeviceID, c.PortID).Scan(&kind, &state); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					e.Level = FDBHistorical
					reason("port_missing")
					continue
				}
				return err
			}
			if state != "present" {
				e.Level = FDBHistorical
				reason("port_" + state)
				continue
			}
			var lag, links int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM lag_members WHERE workspace_id=? AND device_id=? AND (lag_port_id=? OR member_port_id=?) AND valid_to IS NULL`,
				ws, c.DeviceID, c.PortID, c.PortID).Scan(&lag); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM links WHERE workspace_id=? AND state='active' AND ((a_device_id=? AND a_port_id=?) OR (b_device_id=? AND b_port_id=?))`,
				ws, c.DeviceID, c.PortID, c.DeviceID, c.PortID).Scan(&links); err != nil {
				return err
			}
			switch {
			case kind == "lag" || lag > 0:
				e.PortRole = PortRoleLAG
			case links > 0:
				e.PortRole = PortRoleUplink
			case c.PortMACs > 1:
				e.PortRole = PortRoleShared
			default:
				e.PortRole = PortRoleEdge
			}
			e.Level = FDBConfirmed
			if e.PortRole != PortRoleEdge {
				e.Level = FDBSuspected
				reason("port_not_edge")
			}
			// Continuity alone is not physical identity: it must be anchored
			// to a full identity read close to the observation.
			// last_success_at moves on every successful full inventory read
			// whose content (serials and ENTITY data included) matched the
			// accepted observation, refreshes included.
			lastID := a.LastSuccess
			if lastID.IsZero() || c.ObservedAt.Sub(lastID) > p.ContinuityMax {
				if e.Level == FDBConfirmed {
					e.Level = FDBSuspected
				}
				reason("continuity_only")
			}
		}
		return nil
	})
	return active, out, err
}
