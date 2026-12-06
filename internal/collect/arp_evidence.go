package collect

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// ARPEvidenceEntry is one cached SNMP ARP entry checked against current B0 device attribution.
type ARPEvidenceEntry struct {
	Address    string    `json:"address"`
	DeviceID   string    `json:"device_id,omitempty"`
	BootEpoch  string    `json:"boot_epoch,omitempty"`
	IP         string    `json:"ip"`
	MAC        string    `json:"mac"`
	IfIndex    int       `json:"if_index"`
	ObservedAt time.Time `json:"observed_at"`
	Confirmed  bool      `json:"confirmed"`
	Incomplete bool      `json:"incomplete,omitempty"`
	Truncated  bool      `json:"truncated,omitempty"`
}

// DeviceSeatPort is a stage switch seat port discovered from IF-MIB ifAlias ("team X-Y").
type DeviceSeatPort struct {
	Team      int    `json:"team"`
	Seat      int    `json:"seat"`
	Address   string `json:"device"`
	DeviceID  string `json:"device_id"`
	BootEpoch string `json:"boot_epoch"`
	IfIndex   int    `json:"if_index"`
	PortID    string `json:"port_id"`
	PortName  string `json:"port_name"`
	// OperStatus is the IF-MIB ifOperStatus of the port at the collection
	// (1 up; 0 not reported).
	OperStatus int `json:"oper_status,omitempty"`
}

type seatDevicePorts struct {
	ws, address string
	deviceID    string
	bootEpoch   string
	updatedAt   time.Time
	ports       []DeviceSeatPort
}

// seatAliasRe is V1 TEAM_RE (generate-player-targets.py): "team X-Y" anywhere
// in the alias, first match (re.search), case-insensitive.
var seatAliasRe = regexp.MustCompile(`(?i)team\s*0*(\d+)\s*[-_]\s*0*(\d+)`)

// parseSeatAlias returns the team and seat an ifAlias names. V2 additionally
// bounds team to 1..999 and seat to 1..99.
func parseSeatAlias(alias string) (team, seat int, ok bool) {
	m := seatAliasRe.FindStringSubmatch(alias)
	if m == nil {
		return 0, 0, false
	}
	team, err1 := strconv.Atoi(m[1])
	seat, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || team < 1 || team > 999 || seat < 1 || seat > 99 {
		return 0, 0, false
	}
	return team, seat, true
}

func (e *Engine) runARP(ctx context.Context, info sched.RunInfo, ws string, t Target) sched.Outcome {
	s, err := e.session(ctx, t)
	if err != nil {
		return sched.Outcome{Status: sched.StatusError, ErrorCategory: snmp.Category(err)}
	}
	r := snmp.Collector{MaxARPRows: e.d.MaxARPRows}.Collect(ctx, s, map[string]bool{snmp.CapSystem: true, snmp.CapARP: true})
	_ = s.Close()
	e.hook("network_done")
	out := outcomeOf(r)
	if !r.SystemOK {
		return out
	}
	sec := r.Sections[snmp.CapARP]
	if sec.Status == snmp.SectionUnsupported || sec.Status == snmp.SectionNotRequested {
		return out
	}
	sub, end, ok := e.commit(ctx, info)
	if !ok {
		out.Status, out.ErrorCategory = sched.StatusCanceled, "commit_refused"
		return out
	}
	defer end()
	e.count(e.gaps, "arp_invalid", int64(r.ARPInvalid))
	address := t.Address.String()
	attr, err := e.attribute(sub, ws, address, r)
	if err != nil {
		e.count(e.counters, "arp_attribution_errors", 1)
		out.Status, out.ErrorCategory = sched.StatusError, "attribution"
		return out
	}
	if !attr.Confirmed {
		e.count(e.gaps, "arp_unconfirmed_attribution", 1)
	}
	if !e.workspaceActive(sub, ws) {
		e.count(e.counters, "arp_publish_refused_inactive", 1)
		e.d.ARP.ForgetWorkspace(ws)
		e.forgetSeatPortsWorkspace(ws)
		out.Status, out.ErrorCategory = sched.StatusCanceled, "workspace_inactive"
		return out
	}
	res := e.d.ARP.Update(ws, address, attr, r.Finished, r.ARP, sec.Usable())
	if !e.workspaceActive(sub, ws) {
		e.count(e.counters, "arp_publish_withdrawn_inactive", 1)
		e.d.ARP.ForgetWorkspace(ws)
		e.forgetSeatPortsWorkspace(ws)
		out.Status, out.ErrorCategory = sched.StatusCanceled, "workspace_inactive"
		return out
	}
	switch {
	case res.Rejected:
		e.count(e.counters, "arp_devices_rejected", 1)
	case res.Late:
		e.count(e.counters, "arp_late", 1)
	}
	if res.Truncated {
		e.count(e.gaps, "arp_truncated", 1)
	}
	return out
}

// LookupARPEvidence returns fresh cached ARP entries for ws, re-verified in one
// B0 read transaction against active workspace and current device/boot_epoch identity.
func (e *Engine) LookupARPEvidence(ctx context.Context, ws string, now time.Time) ([]ARPEvidenceEntry, error) {
	locs := e.d.ARP.SnapshotWorkspace(ws, now)
	var claims []inventory.FDBClaim
	var idx []int
	seenAddr := map[string]int{}
	for i, l := range locs {
		if l.Attribution == snmp.FDBConfirmed {
			k := l.Address + "|" + l.DeviceID + "|" + l.BootEpoch
			if _, ok := seenAddr[k]; !ok {
				seenAddr[k] = len(claims)
				claims = append(claims, inventory.FDBClaim{Address: l.Address, DeviceID: l.DeviceID, Epoch: l.BootEpoch})
			}
			idx = append(idx, i)
		}
	}
	active, verdicts, err := e.d.Inventory.VerifyFDBClaims(ctx, ws, snmp.ObservationSource, claims)
	if err != nil {
		return nil, err
	}
	if !active {
		e.d.ARP.ForgetWorkspace(ws)
		e.forgetSeatPortsWorkspace(ws)
		e.count(e.counters, "arp_lookup_inactive", 1)
		return nil, nil
	}
	badClaims := map[string]bool{}
	for n, verdict := range verdicts {
		if verdict != inventory.FDBClaimCurrent {
			c := claims[n]
			badClaims[c.Address+"|"+c.DeviceID+"|"+c.Epoch] = true
			e.count(e.counters, "arp_lookup_"+verdict, 1)
		}
	}
	out := make([]ARPEvidenceEntry, len(locs))
	for i, l := range locs {
		conf := l.Attribution == snmp.FDBConfirmed && !badClaims[l.Address+"|"+l.DeviceID+"|"+l.BootEpoch]
		ent := ARPEvidenceEntry{
			Address: l.Address, IP: l.IP, MAC: l.MAC, IfIndex: l.IfIndex,
			ObservedAt: l.ObservedAt, Confirmed: conf, Incomplete: l.Incomplete, Truncated: l.Truncated,
		}
		if conf {
			ent.DeviceID, ent.BootEpoch = l.DeviceID, l.BootEpoch
		}
		out[i] = ent
	}
	_ = idx
	return out, nil
}

func (e *Engine) clearSeatPorts(ws, address string) {
	e.mu.Lock()
	delete(e.seatPorts, ws+"|"+address)
	e.mu.Unlock()
}

func (e *Engine) forgetSeatPortsWorkspace(ws string) {
	prefix := ws + "|"
	e.mu.Lock()
	for k := range e.seatPorts {
		if strings.HasPrefix(k, prefix) {
			delete(e.seatPorts, k)
		}
	}
	e.mu.Unlock()
}

// updateSeatPorts records seat ports parsed from IF-MIB ifAlias when inventory
// acceptance & B0 attribution confirm current verified device, epoch, and port mappings.
func (e *Engine) updateSeatPorts(ctx context.Context, ws, address string, r snmp.Report) {
	if !r.Sections[snmp.CapIfMIB].Usable() {
		return
	}
	attr, err := e.attribute(ctx, ws, address, r)
	if err != nil || !attr.Confirmed || attr.DeviceID == "" {
		e.clearSeatPorts(ws, address)
		return
	}
	var found []DeviceSeatPort
	for _, itf := range r.Interfaces {
		if itf.IfIndex <= 0 {
			continue
		}
		portID := attr.Ports[itf.IfIndex]
		if portID == "" {
			continue
		}
		team, seat, ok := parseSeatAlias(itf.Alias)
		if !ok {
			continue
		}
		found = append(found, DeviceSeatPort{
			Team: team, Seat: seat, Address: address, DeviceID: attr.DeviceID,
			BootEpoch: attr.Epoch, IfIndex: itf.IfIndex, PortID: portID, PortName: itf.Name, OperStatus: itf.OperStatus,
		})
	}
	e.mu.Lock()
	if len(found) == 0 {
		delete(e.seatPorts, ws+"|"+address)
	} else {
		e.seatPorts[ws+"|"+address] = seatDevicePorts{
			ws: ws, address: address, deviceID: attr.DeviceID, bootEpoch: attr.Epoch,
			updatedAt: r.Finished, ports: found,
		}
	}
	e.mu.Unlock()
}

// LookupDeviceSeatPorts returns discovered switch seat ports whose device
// identity, boot epoch, and port-to-ifIndex mapping are still current in B0.
func (e *Engine) LookupDeviceSeatPorts(ctx context.Context, ws string) ([]DeviceSeatPort, error) {
	e.mu.Lock()
	var cand []DeviceSeatPort
	prefix := ws + "|"
	for k, sp := range e.seatPorts {
		if strings.HasPrefix(k, prefix) {
			cand = append(cand, sp.ports...)
		}
	}
	e.mu.Unlock()
	if len(cand) == 0 {
		if active, _, err := e.d.Inventory.VerifyFDBClaims(ctx, ws, snmp.ObservationSource, nil); err != nil {
			return nil, err
		} else if !active {
			e.forgetSeatPortsWorkspace(ws)
			return nil, nil
		}
		return nil, nil
	}
	claims := make([]inventory.FDBClaim, len(cand))
	for i, sp := range cand {
		claims[i] = inventory.FDBClaim{Address: sp.Address, DeviceID: sp.DeviceID, Epoch: sp.BootEpoch, IfIndex: sp.IfIndex, PortID: sp.PortID}
	}
	active, verdicts, err := e.d.Inventory.VerifyFDBClaims(ctx, ws, snmp.ObservationSource, claims)
	if err != nil {
		return nil, err
	}
	if !active {
		e.forgetSeatPortsWorkspace(ws)
		return nil, nil
	}
	var out []DeviceSeatPort
	for i, sp := range cand {
		if verdicts[i] == inventory.FDBClaimCurrent {
			out = append(out, sp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Team != out[j].Team {
			return out[i].Team < out[j].Team
		}
		if out[i].Seat != out[j].Seat {
			return out[i].Seat < out[j].Seat
		}
		if out[i].Address != out[j].Address {
			return out[i].Address < out[j].Address
		}
		return out[i].IfIndex < out[j].IfIndex
	})
	return out, nil
}
