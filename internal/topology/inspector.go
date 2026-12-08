package topology

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"net/url"
	"sort"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
)

// Inspector detail (B3-R06). Everything here is loaded at refresh time in
// the same read transaction as the graph, or copied from the B2 snapshot
// already in memory; a read only serialises it (no I/O). Fields without a
// trusted source are stated as unknown with a reason, never invented.

// InfraSource returns the current B2 infrastructure snapshot of a
// Workspace (in-memory; nil when B2 is off).
type InfraSource func(ws string) (*infra.Snapshot, bool)

// Port operational values that B3 does not collect as current values: the
// interface state, speed, errors and discards of an arbitrary port are only
// available as history (B0 metric templates). SVI / Tunnel interfaces carry
// the B2 interface state.
const (
	OperUnknown        = "unknown"
	ReasonNotPublished = "port_operational_values_not_published_by_b3"
	ReasonB2Interface  = "b2_interface_state"
	// ReasonPortMetrics: the state comes from the C9 port counters.
	ReasonPortMetrics = "port_metrics"
)

// IndexWindow is the current ifIndex mapping of a port.
type IndexWindow struct {
	IfIndex   int    `json:"if_index"`
	BootEpoch string `json:"boot_epoch"`
	Since     string `json:"since"`
}

// PortComponent is the stack member or module a port is on.
type PortComponent struct {
	Class string `json:"class"`
	Slot  string `json:"slot"`
}

// PortBinding is a current business binding of a port.
type PortBinding struct {
	ServiceID string `json:"service_id"`
	Service   string `json:"service"`
	Kind      string `json:"kind"`
	Role      string `json:"role"`
	Source    string `json:"source"`
}

// PortOperational is the current operational state of a port.
type PortOperational struct {
	Status    string  `json:"status"`
	SampledAt *string `json:"sampled_at"`
	SpeedBPS  *string `json:"speed_bps"`
	Errors    *string `json:"errors"`
	Discards  *string `json:"discards"`
	Source    string  `json:"source"`
	Reason    string  `json:"reason,omitempty"`
}

// PortMetricsSource reads the current values of ports of a Workspace at a
// topology refresh (bounded batch requests, attributed through the B0/B2
// binding history; never at a GET). V2.0-C C9 / C-R01.
type PortMetricsSource func(ctx context.Context, ws string, subjects []infra.PortSubject, now time.Time) (map[string]infra.PortMetrics, error)

// portKey is the subject key of a port.
func portKey(dev, port string) string { return dev + "|" + port }

// applyPortMetrics measures every port with a current ifIndex on a device
// with an IPv4 management address and attaches the values as Live; a port
// whose state no other source published takes the counters' state. A
// failed binding read or query marks the ports unknown (never a stale or
// zero rate).
func applyPortMetrics(ctx context.Context, ws string, src PortMetricsSource, meta map[string]nodeMeta, now time.Time) error {
	var subjects []infra.PortSubject
	for dev, m := range meta {
		target := ""
		for _, a := range m.ManagementAddresses {
			if ad, err := netip.ParseAddr(a); err == nil && ad.Is4() {
				target = ad.String()
				break
			}
		}
		if target == "" {
			continue
		}
		for _, p := range m.Ports {
			if p.Index == nil {
				continue
			}
			subjects = append(subjects, infra.PortSubject{Key: portKey(dev, p.ID), DeviceID: dev, PortID: p.ID, Address: target, IfIndex: p.Index.IfIndex})
		}
	}
	if len(subjects) == 0 {
		return nil
	}
	measured := make(map[string]bool, len(subjects))
	for _, sub := range subjects {
		measured[sub.Key] = true
	}
	got, err := src(ctx, ws, subjects, now)
	failReason := "query_failed"
	if errors.Is(err, infra.ErrPortBindingRead) {
		failReason = "binding_read_failed"
	}
	for dev, m := range meta {
		for i := range m.Ports {
			p := &m.Ports[i]
			k := portKey(dev, p.ID)
			var v infra.PortMetrics
			if !measured[k] {
				continue
			}
			if err != nil {
				v = infra.UnknownPortMetrics("source", failReason)
			} else if v0, ok := got[k]; ok {
				v = v0
			} else {
				v = infra.UnknownPortMetrics("source", "not_measured")
			}
			lv := v
			p.Live = &lv
			if p.Operational.Reason == ReasonNotPublished && v.Status != OperUnknown {
				p.Operational = PortOperational{Status: v.Status, SampledAt: v.SampledAt, Source: v.Source, Reason: ReasonPortMetrics}
			}
		}
		meta[dev] = m
	}
	return err
}

// HistoryLink is a read-only history query of the subject (server-built
// template; the reader still needs metrics.read).
type HistoryLink struct {
	Template string `json:"template"`
	Path     string `json:"path"`
}

// DeviceComponent is an active stack member or module.
type DeviceComponent struct {
	Class  string `json:"class"`
	Slot   string `json:"slot"`
	Model  string `json:"model,omitempty"`
	Role   string `json:"role,omitempty"`
	Serial string `json:"serial,omitempty"` // identity value
	Source string `json:"source"`
	Since  string `json:"since"`
}

// Freshness is the device's latest accepted collection.
type Freshness struct {
	Source             string `json:"source"`
	ObservedAt         string `json:"observed_at"`
	LastSuccessAt      string `json:"last_success_at,omitempty"`
	BootEpoch          string `json:"boot_epoch"`
	Continuity         string `json:"continuity"`
	CompleteInterfaces bool   `json:"complete_interfaces"`
}

// InfraExcerpt is the device's part of the B2 snapshot (same values and
// states as /infra, never recomputed).
type InfraExcerpt struct {
	Available        bool                   `json:"available"`
	BuiltAt          string                 `json:"built_at,omitempty"`
	ConfigGeneration int64                  `json:"config_generation,omitempty"`
	Resources        *infra.DeviceResources `json:"resources"`
	WANLines         []infra.WANLine        `json:"wan_lines"`
	Tunnels          []infra.BCItem         `json:"tunnels"`
	SVIs             []infra.BCItem         `json:"svis"`
	// History links each WAN line, Tunnel and SVI with a known port to its
	// interface history (B3-R01; the metrics API enforces attribution).
	History []ItemHistory `json:"history"`
}

// ItemHistory is the history of one B2 item.
type ItemHistory struct {
	Kind  string        `json:"kind"` // wan_line, tunnel, svi
	ID    string        `json:"id"`
	Port  string        `json:"port_id"`
	Links []HistoryLink `json:"links"`
}

var itemTemplates = map[string][]string{
	"wan_line": {"firewall_interface_traffic", "firewall_interface_raw"},
	"tunnel":   {"firewall_interface_traffic", "firewall_interface_raw"},
	"svi":      {"switch_port_traffic", "switch_port_health"},
}

func metricPath(template, ws, device, port string) string {
	q := url.Values{"device": {device}}
	if port != "" {
		q.Set("port", port)
	}
	return "/api/v2/workspaces/" + url.PathEscape(ws) + "/metrics/" + template + "?" + q.Encode()
}

// loadInspectorDetail fills the port and device detail of the graph nodes.
func loadInspectorDetail(ctx context.Context, tx *sql.Tx, ws string, g Graph, meta map[string]nodeMeta, lags map[string]string) error {
	inGraph := func(dev string) bool { _, ok := g.Nodes[dev]; return ok }
	members := map[string][]string{}
	for m, l := range lags {
		members[l] = append(members[l], m)
	}
	idx := map[string]IndexWindow{}
	rows, err := tx.QueryContext(ctx, `SELECT port_id, if_index, boot_epoch, valid_from FROM port_index_map WHERE workspace_id=? AND valid_to IS NULL`, ws)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p string
		var w IndexWindow
		if err := rows.Scan(&p, &w.IfIndex, &w.BootEpoch, &w.Since); err != nil {
			rows.Close()
			return err
		}
		idx[p] = w
	}
	if err := rows.Close(); err != nil {
		return err
	}
	comp := map[string]PortComponent{}
	if rows, err = tx.QueryContext(ctx, `SELECT port_id, class, slot FROM port_components WHERE workspace_id=? AND valid_to IS NULL`, ws); err != nil {
		return err
	}
	for rows.Next() {
		var p string
		var c PortComponent
		if err := rows.Scan(&p, &c.Class, &c.Slot); err != nil {
			rows.Close()
			return err
		}
		comp[p] = c
	}
	if err := rows.Close(); err != nil {
		return err
	}
	binds := map[string][]PortBinding{}
	if rows, err = tx.QueryContext(ctx, `SELECT b.port_id, b.service_id, s.name, s.kind, b.role, b.source FROM port_bindings b
		JOIN business_services s ON s.workspace_id=b.workspace_id AND s.id=b.service_id
		WHERE b.workspace_id=? AND b.valid_to IS NULL ORDER BY b.service_id`, ws); err != nil {
		return err
	}
	for rows.Next() {
		var p string
		var b PortBinding
		if err := rows.Scan(&p, &b.ServiceID, &b.Service, &b.Kind, &b.Role, &b.Source); err != nil {
			rows.Close()
			return err
		}
		binds[p] = append(binds[p], b)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for dev, m := range meta {
		for i := range m.Ports {
			p := &m.Ports[i]
			if w, ok := idx[p.ID]; ok {
				w := w
				p.Index = &w
			}
			if c, ok := comp[p.ID]; ok {
				c := c
				p.Component = &c
			}
			p.Bindings = binds[p.ID]
			if ms := members[p.ID]; len(ms) > 0 {
				p.Members = append([]string(nil), ms...)
				sort.Strings(p.Members)
			}
			p.Operational = PortOperational{Status: OperUnknown, Source: "none", Reason: ReasonNotPublished}
			p.History = []HistoryLink{
				{Template: "interface_traffic", Path: metricPath("interface_traffic", ws, dev, p.ID)},
				{Template: "interface_errors", Path: metricPath("interface_errors", ws, dev, p.ID)},
			}
		}
		meta[dev] = m
	}
	if rows, err = tx.QueryContext(ctx, `SELECT device_id, class, slot, model, role, serial, source, valid_from FROM device_components
		WHERE workspace_id=? AND valid_to IS NULL ORDER BY device_id, class, slot`, ws); err != nil {
		return err
	}
	for rows.Next() {
		var dev string
		var c DeviceComponent
		if err := rows.Scan(&dev, &c.Class, &c.Slot, &c.Model, &c.Role, &c.Serial, &c.Source, &c.Since); err != nil {
			rows.Close()
			return err
		}
		if !inGraph(dev) {
			continue
		}
		m := meta[dev]
		m.Components = append(m.Components, c)
		meta[dev] = m
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if rows, err = tx.QueryContext(ctx, `SELECT device_id, source, observed_at, ifnull(last_success_at, ''), boot_epoch, continuity, complete_interfaces
		FROM device_live_view WHERE workspace_id=?`, ws); err != nil {
		return err
	}
	for rows.Next() {
		var dev string
		var f Freshness
		var complete int
		if err := rows.Scan(&dev, &f.Source, &f.ObservedAt, &f.LastSuccessAt, &f.BootEpoch, &f.Continuity, &complete); err != nil {
			rows.Close()
			return err
		}
		if !inGraph(dev) {
			continue
		}
		f.CompleteInterfaces = complete == 1
		m := meta[dev]
		m.Freshness = &f
		meta[dev] = m
	}
	return rows.Close()
}

// applyInfra copies each device's part of the B2 snapshot and overlays the
// B2 interface state on the SVI / Tunnel ports it names.
func applyInfra(ws string, meta map[string]nodeMeta, s *infra.Snapshot) {
	for dev, m := range meta {
		x := &InfraExcerpt{WANLines: []infra.WANLine{}, Tunnels: []infra.BCItem{}, SVIs: []infra.BCItem{}, History: []ItemHistory{}}
		link := func(kind, id, port string) {
			if port == "" {
				return
			}
			h := ItemHistory{Kind: kind, ID: id, Port: port}
			for _, tpl := range itemTemplates[kind] {
				h.Links = append(h.Links, HistoryLink{Template: tpl, Path: metricPath(tpl, ws, dev, port)})
			}
			x.History = append(x.History, h)
		}
		m.Infra = x
		meta[dev] = m
		if s == nil {
			continue
		}
		x.Available, x.BuiltAt, x.ConfigGeneration = true, s.BuiltAt, s.ConfigGeneration
		for i := range s.Resources {
			if s.Resources[i].DeviceID == dev {
				r := s.Resources[i]
				x.Resources = &r
				break
			}
		}
		for _, l := range s.WAN.Lines {
			if l.DeviceID == dev {
				x.WANLines = append(x.WANLines, l)
				link("wan_line", l.ID, l.PortID)
			}
		}
		overlay := func(it infra.BCItem) {
			for i := range m.Ports {
				p := &m.Ports[i]
				if it.PortID == "" || p.ID != it.PortID {
					continue
				}
				p.Operational = PortOperational{Status: it.InterfaceStatus, SampledAt: it.InterfaceSampleAt, Source: it.Source, Reason: ReasonB2Interface}
			}
		}
		for _, it := range s.RemoteOB.Items {
			if it.DeviceID == dev {
				x.Tunnels = append(x.Tunnels, it)
				link("tunnel", it.ID, it.PortID)
				overlay(it)
			}
		}
		for _, it := range s.VLANs.Items {
			if it.DeviceID == dev {
				x.SVIs = append(x.SVIs, it)
				link("svi", it.ID, it.PortID)
				overlay(it)
			}
		}
	}
}
