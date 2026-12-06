package inventory

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
)

// Refresh outcomes (B1-R03).
const (
	// RefreshApplied: the device's last successful collection time moved
	// forward; nothing else changed.
	RefreshApplied = "refreshed"
	// RefreshStale: the base observation is no longer what the device and
	// address show (another source or a full observation replaced it, an
	// identity decision or conflict mark followed it, the address moved,
	// the epoch or content differs): the caller must submit the full
	// observation through intake.
	RefreshStale = "stale_base"
	// RefreshLate: not after the device's last successful collection;
	// nothing is written and nothing rolls back.
	RefreshLate = "late"
)

// RefreshRequest asks to record that an observation identical in content
// to the base observation (BaseSeq) was collected again at ObservedAt.
type RefreshRequest struct {
	Source             string
	Address            string
	DeviceID           string
	BaseSeq            int64
	ContentFingerprint string
	BootEpoch          string
	Quality            string
	ObservedAt         time.Time
}

// RefreshResult reports a refresh.
type RefreshResult struct {
	Status string `json:"status"`
	// Reason names the first failed continuity check of a stale base
	// (fixed vocabulary).
	Reason string `json:"reason,omitempty"`
}

// RefreshObservation is the low-write path for an unchanged observation
// (B1-R03). In one write transaction it re-verifies that the base
// observation still describes the device and the address — the same
// identity checks intake would rely on — and then moves only the device's
// last_seen_at and the live view's last successful collection time. It
// never writes the observation log, evidence, addresses, ports or
// identity state, and never bumps the Workspace state revision (only
// freshness changes). Anything it cannot prove returns RefreshStale.
func (r *Repository) RefreshObservation(ctx context.Context, ws string, req RefreshRequest) (RefreshResult, error) {
	if req.DeviceID == "" || req.BaseSeq < 1 || req.ContentFingerprint == "" || req.ObservedAt.IsZero() {
		return RefreshResult{}, apperr.New(apperr.CodeBadRequest, "refresh needs a device, a base observation, a content fingerprint and a time")
	}
	at := ts(req.ObservedAt)
	var result RefreshResult
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		result = RefreshResult{}
		if err := requireCollectable(ctx, tx, ws); err != nil {
			return err
		}
		stale := func(reason string) error { result = RefreshResult{Status: RefreshStale, Reason: reason}; return nil }
		var state, lifecycle, updated, seenRaw, fp, epoch, source, address, quality, baseAt string
		var seq int64
		var lastSuccess, baseDevice sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT d.identity_state, d.lifecycle, d.updated_at, ifnull(d.last_seen_at, ''),
			lv.observation_seq, lv.content_fingerprint, lv.boot_epoch, lv.last_success_at,
			o.source, o.management_address, o.device_id, o.quality, o.observed_at
			FROM devices d JOIN device_live_view lv ON lv.workspace_id=d.workspace_id AND lv.device_id=d.id
			JOIN device_observations o ON o.workspace_id=lv.workspace_id AND o.seq=lv.observation_seq
			WHERE d.workspace_id=? AND d.id=?`, ws, req.DeviceID).Scan(&state, &lifecycle, &updated, &seenRaw,
			&seq, &fp, &epoch, &lastSuccess, &source, &address, &baseDevice, &quality, &baseAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return stale("device_or_live_view_missing")
		case err != nil:
			return err
		case seq != req.BaseSeq:
			// Another full observation (any source) became the device's
			// live state after the base.
			return stale("base_superseded")
		case source != req.Source || address != req.Address || !baseDevice.Valid || baseDevice.String != req.DeviceID:
			return stale("base_mismatch")
		case fp != req.ContentFingerprint || quality != req.Quality:
			return stale("content_changed")
		case epoch != req.BootEpoch:
			return stale("boot_epoch_changed")
		case lifecycle == "retired":
			return stale("device_retired")
		case state == "conflict":
			return stale("identity_conflict")
		case updated > baseAt:
			// An identity decision, conflict mark or other device update
			// followed the base observation.
			return stale("device_changed")
		}
		holder, err := addressHolder(ctx, tx, ws, req.Address)
		if err != nil {
			return err
		}
		if holder != req.DeviceID {
			return stale("address_moved")
		}
		_, watermark, err := addressWatermark(ctx, tx, ws, req.Address, req.DeviceID)
		if err != nil {
			return err
		}
		if !watermark.IsZero() && !req.ObservedAt.After(watermark) {
			return stale("address_watermark")
		}
		if (lastSuccess.Valid && at <= lastSuccess.String) || at <= seenRaw {
			result = RefreshResult{Status: RefreshLate}
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE devices SET last_seen_at=? WHERE workspace_id=? AND id=?`, at, ws, req.DeviceID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE device_live_view SET last_success_at=?, refresh_count=refresh_count+1
			WHERE workspace_id=? AND device_id=? AND observation_seq=?`, at, ws, req.DeviceID, req.BaseSeq); err != nil {
			return err
		}
		result = RefreshResult{Status: RefreshApplied}
		return nil
	})
	return result, err
}

// Attribution is what the database says about a collection target now
// (B1-R02): the device holding the address and its latest accepted SNMP
// observation. Callers decide whether a later read continues it.
type Attribution struct {
	DeviceID      string
	IdentityState string
	Lifecycle     string
	// BootEpoch, LastSuccess, Hostname and SysObjectID come from the
	// device's live observation when it is this source's observation of
	// this address; otherwise they are empty.
	BootEpoch           string
	LastSuccess         time.Time
	IdentityConfirmedAt time.Time
	Hostname            string
	SysObjectID         string
	// Ports maps ifIndex to the stable port whose mapping is current in
	// BootEpoch. Frozen or ended mappings are absent (unmapped).
	Ports map[int]string
}

// TargetAttribution reads the attribution of source at address in one
// short read transaction.
func (r *Repository) TargetAttribution(ctx context.Context, ws, source, address string) (Attribution, error) {
	var a Attribution
	err := r.read(ctx, func(tx *sql.Tx) error {
		var err error
		a, err = targetAttribution(ctx, tx, ws, source, address, true)
		return err
	})
	return a, err
}

// targetAttribution reads the attribution inside tx; ports are read only
// when withPorts is set.
func targetAttribution(ctx context.Context, tx *sql.Tx, ws, source, address string, withPorts bool) (Attribution, error) {
	a := Attribution{}
	holder, err := addressHolder(ctx, tx, ws, address)
	if err != nil || holder == "" {
		return a, err
	}
	var lastSuccess, idConfirmed, baseSource, baseAddress sql.NullString
	var host, oid sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT d.identity_state, d.lifecycle, lv.boot_epoch, ifnull(lv.last_success_at, lv.observed_at),
		ifnull(lv.identity_confirmed_at, ''), o.source, o.management_address, json_extract(o.evidence, '$.hostname'), json_extract(o.evidence, '$.sys_object_id')
		FROM devices d JOIN device_live_view lv ON lv.workspace_id=d.workspace_id AND lv.device_id=d.id
		JOIN device_observations o ON o.workspace_id=lv.workspace_id AND o.seq=lv.observation_seq
		WHERE d.workspace_id=? AND d.id=?`, ws, holder).Scan(&a.IdentityState, &a.Lifecycle, &a.BootEpoch, &lastSuccess,
		&idConfirmed, &baseSource, &baseAddress, &host, &oid)
	a.DeviceID = holder
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	if baseSource.String != source || baseAddress.String != address {
		a.BootEpoch = ""
		return a, nil
	}
	a.LastSuccess, a.IdentityConfirmedAt, a.Hostname, a.SysObjectID = parseTS(lastSuccess.String), parseTS(idConfirmed.String), host.String, oid.String
	if a.BootEpoch == "" || !withPorts {
		return a, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT if_index, port_id FROM port_index_map
		WHERE workspace_id=? AND device_id=? AND boot_epoch=? AND valid_to IS NULL`, ws, holder, a.BootEpoch)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	a.Ports = map[int]string{}
	for rows.Next() {
		var idx int
		var port string
		if err := rows.Scan(&idx, &port); err != nil {
			return a, err
		}
		a.Ports[idx] = port
	}
	return a, rows.Err()
}
