package inventory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
)

// Paging bounds (F-07): every list is keyset-paginated on a unique, stable
// key; no list endpoint can return an unbounded result.
const (
	DefaultPageSize = 100
	MaxPageSize     = 500
)

// Page requests items strictly after After (the key of the last item of the
// previous page, "" for the first page).
type Page struct {
	After string
	Limit int
}

func (p Page) limit() (int, error) {
	switch {
	case p.Limit == 0:
		return DefaultPageSize, nil
	case p.Limit < 1 || p.Limit > MaxPageSize:
		return 0, apperr.New(apperr.CodeBadRequest, "limit must be between 1 and 500")
	}
	return p.Limit, nil
}

// Window is a validity interval; To is nil while still valid.
type Window struct {
	From string  `json:"valid_from"`
	To   *string `json:"valid_to"`
}

// EvidenceView is one identity evidence row. Value is the raw evidence; the
// API projection removes it for callers without inventory.identity_values.
type EvidenceView struct {
	Kind       string  `json:"kind"`
	Scope      string  `json:"scope,omitempty"`
	Value      *string `json:"value,omitempty"`
	Confidence string  `json:"confidence"`
	Source     string  `json:"source"`
	Window
}

// AddressView is one management address window.
type AddressView struct {
	Address string `json:"address"`
	Source  string `json:"source"`
	Window
}

// DeviceView is a device with its history.
type DeviceView struct {
	ID            string         `json:"id"`
	Kind          string         `json:"kind"`
	Role          string         `json:"role"`
	IdentityState string         `json:"identity_state"`
	Lifecycle     string         `json:"lifecycle"`
	DisplayName   string         `json:"display_name"`
	CreatedAt     string         `json:"created_at"`
	UpdatedAt     string         `json:"updated_at"`
	LastSeenAt    *string        `json:"last_seen_at"`
	Addresses     []AddressView  `json:"management_addresses"`
	Evidence      []EvidenceView `json:"evidence"`
	// Live is the latest accepted observation (device detail only). It is
	// the current observed state, separate from stable identity and stable
	// ports; for a provisional device under weak continuity it is not proof
	// of physical continuity.
	Live *LiveView `json:"live_observation,omitempty"`
}

// LiveView is the latest accepted observation of a device.
type LiveView struct {
	ObservationSeq     int64             `json:"observation_seq"`
	ObservedAt         string            `json:"observed_at"`
	ReceivedAt         string            `json:"received_at"`
	Source             string            `json:"source"`
	BootEpoch          string            `json:"boot_epoch"`
	Continuity         string            `json:"continuity"`
	CompleteInterfaces bool              `json:"complete_interfaces"`
	Interfaces         []json.RawMessage `json:"interfaces"`
	// B1-R03: ObservedAt is the latest fully persisted observation;
	// LastSuccessAt the latest successful collection (full or low-write
	// refresh); ContentChangedAt when the content last changed;
	// IdentityConfirmedAt the latest observation confirming stable identity
	// (empty for a device never confirmed); RefreshCount the refreshes since
	// ObservedAt. Quality is the base observation's intake quality.
	LastSuccessAt       string `json:"last_success_at"`
	ContentChangedAt    string `json:"content_changed_at"`
	IdentityConfirmedAt string `json:"identity_confirmed_at,omitempty"`
	RefreshCount        int64  `json:"refresh_count"`
	Quality             string `json:"quality"`
}

// IndexView is one ifIndex mapping window.
type IndexView struct {
	IfIndex   int    `json:"if_index"`
	BootEpoch string `json:"boot_epoch"`
	Window
}

// NameView is one display name window.
type NameView struct {
	Name string `json:"name"`
	Window
}

// PortView is a port with its index and name history.
type PortView struct {
	ID          string      `json:"id"`
	DeviceID    string      `json:"device_id"`
	NameKey     string      `json:"name_key"`
	DisplayName string      `json:"display_name"`
	Kind        string      `json:"kind"`
	State       string      `json:"state"`
	LagParentID *string     `json:"lag_parent_id"`
	Indexes     []IndexView `json:"if_index_history"`
	Names       []NameView  `json:"name_history"`
}

// LinkView is a link between two stable ports.
type LinkView struct {
	ID        string   `json:"id"`
	ADeviceID string   `json:"a_device_id"`
	APortID   string   `json:"a_port_id"`
	BDeviceID string   `json:"b_device_id"`
	BPortID   string   `json:"b_port_id"`
	State     string   `json:"state"`
	FirstSeen string   `json:"first_seen"`
	LastSeen  string   `json:"last_seen"`
	ExpiresAt string   `json:"expires_at"`
	Sources   []string `json:"sources"`
}

// ReviewView is a pending-confirmation record. The stored observation (with
// raw evidence) is not part of the view.
type ReviewView struct {
	ID           string   `json:"id"`
	Subject      string   `json:"subject"`
	ConflictType string   `json:"conflict_type"`
	Reason       string   `json:"reason"`
	Candidates   []string `json:"candidates"`
	State        string   `json:"state"`
	Resolution   *string  `json:"resolution"`
	Occurrences  int      `json:"occurrences"`
	Revision     int64    `json:"revision"`
	FirstSeen    string   `json:"first_seen"`
	LastSeen     string   `json:"last_seen"`
	CreatedAt    string   `json:"created_at"`
}

// BindingView is a business binding window.
type BindingView struct {
	Key         string `json:"key"`
	ServiceID   string `json:"service_id"`
	ServiceName string `json:"service_name"`
	ServiceKind string `json:"service_kind"`
	DeviceID    string `json:"device_id"`
	PortID      string `json:"port_id"`
	Role        string `json:"role"`
	Source      string `json:"source"`
	Window
}

// EventView is one change-log entry.
type EventView struct {
	Seq     int             `json:"seq"`
	At      string          `json:"at"`
	Kind    string          `json:"kind"`
	Subject string          `json:"subject_id"`
	Detail  json.RawMessage `json:"detail"`
}

func (r *Repository) read(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return r.store.Read(ctx, fn)
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func idArgs(ws string, ids []string) []any {
	args := make([]any, 0, len(ids)+1)
	args = append(args, ws)
	for _, id := range ids {
		args = append(args, id)
	}
	return args
}

// next returns the continuation key: present only when the page was full.
func next(n, limit int, last string) string {
	if n == limit {
		return last
	}
	return ""
}

const deviceColumns = `id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at, last_seen_at`

func scanDevice(scan func(...any) error) (DeviceView, error) {
	var d DeviceView
	err := scan(&d.ID, &d.Kind, &d.Role, &d.IdentityState, &d.Lifecycle, &d.DisplayName, &d.CreatedAt, &d.UpdatedAt, &d.LastSeenAt)
	return d, err
}

// DevicesPage lists devices of ws ordered by id, with history fetched in two
// batched queries for the whole page.
func (r *Repository) DevicesPage(ctx context.Context, ws string, page Page) ([]DeviceView, string, error) {
	limit, err := page.limit()
	if err != nil {
		return nil, "", err
	}
	out := []DeviceView{}
	err = r.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+deviceColumns+` FROM devices WHERE workspace_id=? AND id > ? ORDER BY id LIMIT ?`, ws, page.After, limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			d, err := scanDevice(rows.Scan)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		return fillDevices(ctx, tx, ws, out)
	})
	if err != nil {
		return nil, "", err
	}
	last := ""
	if len(out) > 0 {
		last = out[len(out)-1].ID
	}
	return out, next(len(out), limit, last), nil
}

// Device returns one device or NotFound (also for other workspaces' ids).
func (r *Repository) Device(ctx context.Context, ws, id string) (DeviceView, error) {
	var d DeviceView
	err := r.read(ctx, func(tx *sql.Tx) error {
		var err error
		d, err = scanDevice(tx.QueryRowContext(ctx, `SELECT `+deviceColumns+` FROM devices WHERE workspace_id=? AND id=?`, ws, id).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "device not found")
		}
		if err != nil {
			return err
		}
		list := []DeviceView{d}
		if err := fillDevices(ctx, tx, ws, list); err != nil {
			return err
		}
		d = list[0]
		var live LiveView
		var complete int
		var itfs string
		var confirmed sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT lv.observation_seq, lv.observed_at, lv.received_at, lv.source, lv.boot_epoch, lv.continuity,
			lv.complete_interfaces, lv.interfaces, ifnull(lv.last_success_at, lv.observed_at), ifnull(lv.content_changed_at, lv.observed_at),
			lv.identity_confirmed_at, lv.refresh_count, ifnull(o.quality, 'unspecified')
			FROM device_live_view lv LEFT JOIN device_observations o ON o.workspace_id=lv.workspace_id AND o.seq=lv.observation_seq
			WHERE lv.workspace_id=? AND lv.device_id=?`, ws, id).Scan(&live.ObservationSeq, &live.ObservedAt,
			&live.ReceivedAt, &live.Source, &live.BootEpoch, &live.Continuity, &complete, &itfs, &live.LastSuccessAt, &live.ContentChangedAt,
			&confirmed, &live.RefreshCount, &live.Quality)
		live.IdentityConfirmedAt = confirmed.String
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		live.CompleteInterfaces = complete == 1
		if err := json.Unmarshal([]byte(itfs), &live.Interfaces); err != nil {
			return err
		}
		if live.Interfaces == nil {
			live.Interfaces = []json.RawMessage{}
		}
		d.Live = &live
		return nil
	})
	return d, err
}

func fillDevices(ctx context.Context, tx *sql.Tx, ws string, devices []DeviceView) error {
	if len(devices) == 0 {
		return nil
	}
	index := map[string]int{}
	ids := make([]string, len(devices))
	for i := range devices {
		devices[i].Addresses, devices[i].Evidence = []AddressView{}, []EvidenceView{}
		index[devices[i].ID] = i
		ids[i] = devices[i].ID
	}
	rows, err := tx.QueryContext(ctx, `SELECT device_id, address, source, valid_from, valid_to FROM management_addresses
		WHERE workspace_id=? AND device_id IN (`+placeholders(len(ids))+`) ORDER BY device_id, valid_from, address`, idArgs(ws, ids)...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var device string
		var a AddressView
		if err := rows.Scan(&device, &a.Address, &a.Source, &a.From, &a.To); err != nil {
			rows.Close()
			return err
		}
		devices[index[device]].Addresses = append(devices[index[device]].Addresses, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, `SELECT device_id, kind, scope, value, confidence, source, valid_from, valid_to FROM device_evidence
		WHERE workspace_id=? AND device_id IN (`+placeholders(len(ids))+`) ORDER BY device_id, valid_from, kind, scope`, idArgs(ws, ids)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var device, value string
		var e EvidenceView
		if err := rows.Scan(&device, &e.Kind, &e.Scope, &value, &e.Confidence, &e.Source, &e.From, &e.To); err != nil {
			return err
		}
		e.Value = &value
		devices[index[device]].Evidence = append(devices[index[device]].Evidence, e)
	}
	return rows.Err()
}

// PortsPage lists ports of ws (optionally of one device) ordered by id, with
// LAG parent, ifIndex and name history batched per page.
func (r *Repository) PortsPage(ctx context.Context, ws, deviceID string, page Page) ([]PortView, string, error) {
	limit, err := page.limit()
	if err != nil {
		return nil, "", err
	}
	out := []PortView{}
	err = r.read(ctx, func(tx *sql.Tx) error {
		query := `SELECT id, device_id, name_key, display_name, kind, state FROM ports WHERE workspace_id=? AND id > ?`
		args := []any{ws, page.After}
		if deviceID != "" {
			query += ` AND device_id=?`
			args = append(args, deviceID)
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY id LIMIT ?`, append(args, limit)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var p PortView
			if err := rows.Scan(&p.ID, &p.DeviceID, &p.NameKey, &p.DisplayName, &p.Kind, &p.State); err != nil {
				rows.Close()
				return err
			}
			p.Indexes, p.Names = []IndexView{}, []NameView{}
			out = append(out, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		return fillPorts(ctx, tx, ws, out)
	})
	if err != nil {
		return nil, "", err
	}
	last := ""
	if len(out) > 0 {
		last = out[len(out)-1].ID
	}
	return out, next(len(out), limit, last), nil
}

func fillPorts(ctx context.Context, tx *sql.Tx, ws string, ports []PortView) error {
	if len(ports) == 0 {
		return nil
	}
	index := map[string]int{}
	ids := make([]string, len(ports))
	for i := range ports {
		index[ports[i].ID] = i
		ids[i] = ports[i].ID
	}
	in := `(` + placeholders(len(ids)) + `)`
	rows, err := tx.QueryContext(ctx, `SELECT member_port_id, lag_port_id FROM lag_members WHERE workspace_id=? AND valid_to IS NULL AND member_port_id IN `+in, idArgs(ws, ids)...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var member, lag string
		if err := rows.Scan(&member, &lag); err != nil {
			rows.Close()
			return err
		}
		l := lag
		ports[index[member]].LagParentID = &l
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, `SELECT port_id, if_index, boot_epoch, valid_from, valid_to FROM port_index_map WHERE workspace_id=? AND port_id IN `+in+` ORDER BY port_id, valid_from`, idArgs(ws, ids)...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var port string
		var v IndexView
		if err := rows.Scan(&port, &v.IfIndex, &v.BootEpoch, &v.From, &v.To); err != nil {
			rows.Close()
			return err
		}
		ports[index[port]].Indexes = append(ports[index[port]].Indexes, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, `SELECT port_id, name, valid_from, valid_to FROM port_names WHERE workspace_id=? AND port_id IN `+in+` ORDER BY port_id, valid_from`, idArgs(ws, ids)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var port string
		var v NameView
		if err := rows.Scan(&port, &v.Name, &v.From, &v.To); err != nil {
			return err
		}
		ports[index[port]].Names = append(ports[index[port]].Names, v)
	}
	return rows.Err()
}

// LinksPage lists links ordered by id; expired ones only when includeExpired.
func (r *Repository) LinksPage(ctx context.Context, ws string, includeExpired bool, page Page) ([]LinkView, string, error) {
	limit, err := page.limit()
	if err != nil {
		return nil, "", err
	}
	out := []LinkView{}
	err = r.read(ctx, func(tx *sql.Tx) error {
		query := `SELECT id, a_device_id, a_port_id, b_device_id, b_port_id, state, first_seen, last_seen, expires_at FROM links WHERE workspace_id=? AND id > ?`
		if !includeExpired {
			query += ` AND state='active'`
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY id LIMIT ?`, ws, page.After, limit)
		if err != nil {
			return err
		}
		index := map[string]int{}
		var ids []string
		for rows.Next() {
			var l LinkView
			if err := rows.Scan(&l.ID, &l.ADeviceID, &l.APortID, &l.BDeviceID, &l.BPortID, &l.State, &l.FirstSeen, &l.LastSeen, &l.ExpiresAt); err != nil {
				rows.Close()
				return err
			}
			l.Sources = []string{}
			index[l.ID] = len(out)
			ids = append(ids, l.ID)
			out = append(out, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(ids) == 0 {
			return err
		}
		src, err := tx.QueryContext(ctx, `SELECT DISTINCT link_id, source FROM link_evidence WHERE workspace_id=? AND link_id IN (`+placeholders(len(ids))+`) ORDER BY link_id, source`, idArgs(ws, ids)...)
		if err != nil {
			return err
		}
		defer src.Close()
		for src.Next() {
			var link, source string
			if err := src.Scan(&link, &source); err != nil {
				return err
			}
			out[index[link]].Sources = append(out[index[link]].Sources, source)
		}
		return src.Err()
	})
	if err != nil {
		return nil, "", err
	}
	last := ""
	if len(out) > 0 {
		last = out[len(out)-1].ID
	}
	return out, next(len(out), limit, last), nil
}

// ReviewsPage lists reviews ordered by id, optionally only one state.
func (r *Repository) ReviewsPage(ctx context.Context, ws, state string, page Page) ([]ReviewView, string, error) {
	limit, err := page.limit()
	if err != nil {
		return nil, "", err
	}
	if state != "" && state != "pending" && state != "resolved" {
		return nil, "", apperr.New(apperr.CodeBadRequest, "state must be pending or resolved")
	}
	out := []ReviewView{}
	err = r.read(ctx, func(tx *sql.Tx) error {
		query := `SELECT id, subject, conflict_type, reason, candidates, state, resolution, occurrences, revision, ifnull(first_seen, created_at),
			ifnull(last_seen, created_at), created_at FROM identity_reviews WHERE workspace_id=? AND id > ?`
		args := []any{ws, page.After}
		if state != "" {
			query += ` AND state=?`
			args = append(args, state)
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY id LIMIT ?`, append(args, limit)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v ReviewView
			var candidates string
			if err := rows.Scan(&v.ID, &v.Subject, &v.ConflictType, &v.Reason, &candidates, &v.State, &v.Resolution, &v.Occurrences, &v.Revision,
				&v.FirstSeen, &v.LastSeen, &v.CreatedAt); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(candidates), &v.Candidates); err != nil {
				return err
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, "", err
	}
	last := ""
	if len(out) > 0 {
		last = out[len(out)-1].ID
	}
	return out, next(len(out), limit, last), nil
}

// BindingsPage lists business bindings, current and historical, in insertion order.
func (r *Repository) BindingsPage(ctx context.Context, ws string, page Page) ([]BindingView, string, error) {
	limit, err := page.limit()
	if err != nil {
		return nil, "", err
	}
	after := int64(0)
	if page.After != "" {
		if after, err = strconv.ParseInt(page.After, 10, 64); err != nil || after < 0 {
			return nil, "", apperr.New(apperr.CodeBadRequest, "invalid page position")
		}
	}
	out := []BindingView{}
	var lastKey int64
	err = r.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT b.rowid, b.service_id, s.name, s.kind, b.device_id, b.port_id, b.role, b.source, b.valid_from, b.valid_to
			FROM port_bindings b JOIN business_services s ON s.workspace_id=b.workspace_id AND s.id=b.service_id
			WHERE b.workspace_id=? AND b.rowid > ? ORDER BY b.rowid LIMIT ?`, ws, after, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v BindingView
			if err := rows.Scan(&lastKey, &v.ServiceID, &v.ServiceName, &v.ServiceKind, &v.DeviceID, &v.PortID, &v.Role, &v.Source, &v.From, &v.To); err != nil {
				return err
			}
			v.Key = strconv.FormatInt(lastKey, 10)
			out = append(out, v)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, "", err
	}
	return out, next(len(out), limit, strconv.FormatInt(lastKey, 10)), nil
}

// EventsPage returns change-log entries after a sequence number.
func (r *Repository) EventsPage(ctx context.Context, ws string, page Page) ([]EventView, string, error) {
	limit, err := page.limit()
	if err != nil {
		return nil, "", err
	}
	after := int64(0)
	if page.After != "" {
		if after, err = strconv.ParseInt(page.After, 10, 64); err != nil || after < 0 {
			return nil, "", apperr.New(apperr.CodeBadRequest, "invalid page position")
		}
	}
	out := []EventView{}
	err = r.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT seq, at, kind, subject_id, detail FROM inventory_events WHERE workspace_id=? AND seq>? ORDER BY seq LIMIT ?`, ws, after, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v EventView
			var detail string
			if err := rows.Scan(&v.Seq, &v.At, &v.Kind, &v.Subject, &detail); err != nil {
				return err
			}
			v.Detail = json.RawMessage(detail)
			out = append(out, v)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, "", err
	}
	last := ""
	if len(out) > 0 {
		last = strconv.Itoa(out[len(out)-1].Seq)
	}
	return out, next(len(out), limit, last), nil
}

// ObservationStats summarises the observation log (no raw evidence).
type ObservationStats struct {
	Total        int64            `json:"total"`
	Dispositions map[string]int64 `json:"dispositions"`
}

// ObservationsFor counts observations of one device by disposition.
func (r *Repository) ObservationsFor(ctx context.Context, ws, deviceID string) (ObservationStats, error) {
	stats := ObservationStats{Dispositions: map[string]int64{}}
	err := r.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT disposition, count(*) FROM device_observations WHERE workspace_id=? AND device_id=? GROUP BY disposition`, ws, deviceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var disposition string
			var n int64
			if err := rows.Scan(&disposition, &n); err != nil {
				return err
			}
			stats.Dispositions[disposition] = n
			stats.Total += n
		}
		return rows.Err()
	})
	return stats, err
}

// LatestEpoch returns the boot epoch and observation time of the newest
// accepted observation from source at address (B1-4: a collector restart
// re-seeds its boot epoch tracker from here instead of declaring a reboot).
func (r *Repository) LatestEpoch(ctx context.Context, ws, source, address string) (string, time.Time, bool, error) {
	var epoch, observed string
	err := r.read(ctx, func(tx *sql.Tx) error {
		// The newest observation, or its later low-write refresh (B1-R03:
		// the live view's last success of the same base observation).
		return tx.QueryRowContext(ctx, `SELECT o.boot_epoch, max(o.observed_at, ifnull(lv.last_success_at, '')) FROM device_observations o
			LEFT JOIN device_live_view lv ON lv.workspace_id=o.workspace_id AND lv.device_id=o.device_id AND lv.observation_seq=o.seq
			WHERE o.workspace_id=? AND o.management_address=? AND o.source=? AND o.boot_epoch<>'' ORDER BY o.seq DESC LIMIT 1`,
			ws, address, source).Scan(&epoch, &observed)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, false, nil
	}
	if err != nil {
		return "", time.Time{}, false, err
	}
	return epoch, parseTS(observed), true, nil
}
