package inventory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
)

// Window is a validity interval; To is nil while still valid.
type Window struct {
	From string  `json:"valid_from"`
	To   *string `json:"valid_to"`
}

// EvidenceView is one identity evidence row. Value is omitted unless the
// caller is allowed to see identity values (field-level authorisation).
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
	Addresses     []AddressView  `json:"management_addresses"`
	Evidence      []EvidenceView `json:"evidence"`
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
	ID         string   `json:"id"`
	ADeviceID  string   `json:"a_device_id"`
	APortID    string   `json:"a_port_id"`
	BDeviceID  string   `json:"b_device_id"`
	BPortID    string   `json:"b_port_id"`
	State      string   `json:"state"`
	FirstSeen  string   `json:"first_seen"`
	LastSeen   string   `json:"last_seen"`
	ExpiresAt  string   `json:"expires_at"`
	Sources    []string `json:"sources"`
}

// ReviewView is a pending identity decision.
type ReviewView struct {
	ID         string   `json:"id"`
	Subject    string   `json:"subject"`
	Reason     string   `json:"reason"`
	Candidates []string `json:"candidates"`
	State      string   `json:"state"`
	CreatedAt  string   `json:"created_at"`
}

// BindingView is a business binding window.
type BindingView struct {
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

// Devices lists devices with history for ws.
func (r *Repository) Devices(ctx context.Context, ws string, withValues bool) ([]DeviceView, error) {
	var out []DeviceView
	err := r.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at
			FROM devices WHERE workspace_id=? ORDER BY display_name, id`, ws)
		if err != nil {
			return err
		}
		for rows.Next() {
			var d DeviceView
			if err := rows.Scan(&d.ID, &d.Kind, &d.Role, &d.IdentityState, &d.Lifecycle, &d.DisplayName, &d.CreatedAt, &d.UpdatedAt); err != nil {
				rows.Close()
				return err
			}
			out = append(out, d)
		}
		rows.Close()
		for i := range out {
			if err := fillDevice(ctx, tx, ws, &out[i], withValues); err != nil {
				return err
			}
		}
		return nil
	})
	if out == nil {
		out = []DeviceView{}
	}
	return out, err
}

// Device returns one device or NotFound (also for other workspaces' ids).
func (r *Repository) Device(ctx context.Context, ws, id string, withValues bool) (DeviceView, error) {
	var d DeviceView
	err := r.read(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at
			FROM devices WHERE workspace_id=? AND id=?`, ws, id).Scan(&d.ID, &d.Kind, &d.Role, &d.IdentityState, &d.Lifecycle, &d.DisplayName, &d.CreatedAt, &d.UpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "device not found")
		}
		if err != nil {
			return err
		}
		return fillDevice(ctx, tx, ws, &d, withValues)
	})
	return d, err
}

func fillDevice(ctx context.Context, tx *sql.Tx, ws string, d *DeviceView, withValues bool) error {
	d.Addresses = []AddressView{}
	d.Evidence = []EvidenceView{}
	rows, err := tx.QueryContext(ctx, `SELECT address, source, valid_from, valid_to FROM management_addresses
		WHERE workspace_id=? AND device_id=? ORDER BY valid_from, address`, ws, d.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var a AddressView
		if err := rows.Scan(&a.Address, &a.Source, &a.From, &a.To); err != nil {
			rows.Close()
			return err
		}
		d.Addresses = append(d.Addresses, a)
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, `SELECT kind, scope, value, confidence, source, valid_from, valid_to FROM device_evidence
		WHERE workspace_id=? AND device_id=? ORDER BY valid_from, kind, scope`, ws, d.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e EvidenceView
		var value string
		if err := rows.Scan(&e.Kind, &e.Scope, &value, &e.Confidence, &e.Source, &e.From, &e.To); err != nil {
			return err
		}
		// Hostnames are display data; serials and chassis IDs are identity
		// values shown only to roles that may see them.
		if withValues || e.Kind == "hostname" {
			v := value
			e.Value = &v
		}
		d.Evidence = append(d.Evidence, e)
	}
	return rows.Err()
}

// Ports lists ports of ws, optionally for one device.
func (r *Repository) Ports(ctx context.Context, ws, deviceID string) ([]PortView, error) {
	out := []PortView{}
	err := r.read(ctx, func(tx *sql.Tx) error {
		query := `SELECT p.id, p.device_id, p.name_key, p.display_name, p.kind, p.state,
			(SELECT lag_port_id FROM lag_members m WHERE m.workspace_id=p.workspace_id AND m.member_port_id=p.id AND m.valid_to IS NULL)
			FROM ports p WHERE p.workspace_id=?`
		args := []any{ws}
		if deviceID != "" {
			query += ` AND p.device_id=?`
			args = append(args, deviceID)
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY p.device_id, p.name_key`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var p PortView
			if err := rows.Scan(&p.ID, &p.DeviceID, &p.NameKey, &p.DisplayName, &p.Kind, &p.State, &p.LagParentID); err != nil {
				rows.Close()
				return err
			}
			out = append(out, p)
		}
		rows.Close()
		for i := range out {
			out[i].Indexes, out[i].Names = []IndexView{}, []NameView{}
			idx, err := tx.QueryContext(ctx, `SELECT if_index, boot_epoch, valid_from, valid_to FROM port_index_map WHERE workspace_id=? AND port_id=? ORDER BY valid_from`, ws, out[i].ID)
			if err != nil {
				return err
			}
			for idx.Next() {
				var v IndexView
				if err := idx.Scan(&v.IfIndex, &v.BootEpoch, &v.From, &v.To); err != nil {
					idx.Close()
					return err
				}
				out[i].Indexes = append(out[i].Indexes, v)
			}
			idx.Close()
			names, err := tx.QueryContext(ctx, `SELECT name, valid_from, valid_to FROM port_names WHERE workspace_id=? AND port_id=? ORDER BY valid_from`, ws, out[i].ID)
			if err != nil {
				return err
			}
			for names.Next() {
				var v NameView
				if err := names.Scan(&v.Name, &v.From, &v.To); err != nil {
					names.Close()
					return err
				}
				out[i].Names = append(out[i].Names, v)
			}
			names.Close()
		}
		return nil
	})
	return out, err
}

// Links lists links; expired ones only when includeExpired.
func (r *Repository) Links(ctx context.Context, ws string, includeExpired bool) ([]LinkView, error) {
	out := []LinkView{}
	err := r.read(ctx, func(tx *sql.Tx) error {
		query := `SELECT id, a_device_id, a_port_id, b_device_id, b_port_id, state, first_seen, last_seen, expires_at FROM links WHERE workspace_id=?`
		if !includeExpired {
			query += ` AND state='active'`
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY first_seen, id`, ws)
		if err != nil {
			return err
		}
		for rows.Next() {
			var l LinkView
			if err := rows.Scan(&l.ID, &l.ADeviceID, &l.APortID, &l.BDeviceID, &l.BPortID, &l.State, &l.FirstSeen, &l.LastSeen, &l.ExpiresAt); err != nil {
				rows.Close()
				return err
			}
			out = append(out, l)
		}
		rows.Close()
		for i := range out {
			out[i].Sources = []string{}
			src, err := tx.QueryContext(ctx, `SELECT DISTINCT source FROM link_evidence WHERE workspace_id=? AND link_id=? ORDER BY source`, ws, out[i].ID)
			if err != nil {
				return err
			}
			for src.Next() {
				var s string
				src.Scan(&s)
				out[i].Sources = append(out[i].Sources, s)
			}
			src.Close()
		}
		return nil
	})
	return out, err
}

// Reviews lists identity reviews in ws.
func (r *Repository) Reviews(ctx context.Context, ws string) ([]ReviewView, error) {
	out := []ReviewView{}
	err := r.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, subject, reason, candidates, state, created_at FROM identity_reviews WHERE workspace_id=? ORDER BY created_at, id`, ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v ReviewView
			var candidates string
			if err := rows.Scan(&v.ID, &v.Subject, &v.Reason, &candidates, &v.State, &v.CreatedAt); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(candidates), &v.Candidates); err != nil {
				return err
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	return out, err
}

// Bindings lists business bindings, current and historical.
func (r *Repository) Bindings(ctx context.Context, ws string) ([]BindingView, error) {
	out := []BindingView{}
	err := r.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT b.service_id, s.name, s.kind, b.device_id, b.port_id, b.role, b.source, b.valid_from, b.valid_to
			FROM port_bindings b JOIN business_services s ON s.workspace_id=b.workspace_id AND s.id=b.service_id
			WHERE b.workspace_id=? ORDER BY b.valid_from, b.service_id`, ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v BindingView
			if err := rows.Scan(&v.ServiceID, &v.ServiceName, &v.ServiceKind, &v.DeviceID, &v.PortID, &v.Role, &v.Source, &v.From, &v.To); err != nil {
				return err
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	return out, err
}

// Events returns change-log entries after seq (bounded).
func (r *Repository) Events(ctx context.Context, ws string, after, limit int) ([]EventView, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	out := []EventView{}
	err := r.read(ctx, func(tx *sql.Tx) error {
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
	return out, err
}
