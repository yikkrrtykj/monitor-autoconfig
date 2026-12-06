package topology

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// ARPLookup reads cached SNMP ARP evidence for attaching servers to edge switch ports.
type ARPLookup interface {
	LookupARPEvidence(ctx context.Context, ws string, now time.Time) ([]collect.ARPEvidenceEntry, error)
}

// FDBLookup reads cached SNMP FDB evidence classified against B0 inventory.
type FDBLookup interface {
	LookupFDBEvidence(ctx context.Context, ws, mac string, pol inventory.FDBEvidencePolicy, now time.Time) ([]collect.FDBEvidenceLocation, error)
}

// SwitchPortRef identifies a present switch/backbone port mapped from (mgmtAddress, ifIndex).
type SwitchPortRef struct {
	DeviceID string
	PortID   string
	PortName string
	LAG      string
}

// loadAttachIndex loads active management addresses of isolated verified servers and
// current (mgmt_address, if_index) -> present non-AP switch ports inside one read tx.
func loadAttachIndex(ctx context.Context, tx *sql.Tx, ws string, g Graph, lags map[string]string) (map[string][]string, map[string]SwitchPortRef, error) {
	hasEdge := make(map[string]bool, len(g.Edges)*2)
	for _, e := range g.Edges {
		hasEdge[e.A.Device] = true
		hasEdge[e.B.Device] = true
	}
	serverAddrs := map[string][]string{}
	sr, err := tx.QueryContext(ctx, `SELECT device_id, address FROM management_addresses WHERE workspace_id=? AND valid_to IS NULL ORDER BY device_id, address`, ws)
	if err != nil {
		return nil, nil, err
	}
	for sr.Next() {
		var devID, addr string
		if err := sr.Scan(&devID, &addr); err != nil {
			sr.Close()
			return nil, nil, err
		}
		n, ok := g.Nodes[devID]
		if !ok || n.Kind != "server" || n.IdentityState != "verified" || n.Lifecycle == "retired" || hasEdge[devID] {
			continue
		}
		serverAddrs[devID] = append(serverAddrs[devID], addr)
	}
	if err := sr.Close(); err != nil {
		return nil, nil, err
	}

	swPorts := map[string]SwitchPortRef{}
	pr, err := tx.QueryContext(ctx, `SELECT m.address, p.device_id, p.id, p.display_name, pim.if_index
		FROM management_addresses m
		JOIN devices d ON d.workspace_id=m.workspace_id AND d.id=m.device_id
		JOIN port_index_map pim ON pim.workspace_id=m.workspace_id AND pim.device_id=m.device_id AND pim.valid_to IS NULL
		JOIN ports p ON p.workspace_id=m.workspace_id AND p.device_id=m.device_id AND p.id=pim.port_id AND p.state='present'
		WHERE m.workspace_id=? AND m.valid_to IS NULL AND d.lifecycle <> 'retired' AND d.kind <> 'ap' AND d.role <> 'ap'`, ws)
	if err != nil {
		return nil, nil, err
	}
	defer pr.Close()
	for pr.Next() {
		var addr string
		var ref SwitchPortRef
		var ifIdx int
		if err := pr.Scan(&addr, &ref.DeviceID, &ref.PortID, &ref.PortName, &ifIdx); err != nil {
			return nil, nil, err
		}
		ref.LAG = lags[ref.PortID]
		swPorts[addr+"|"+strconv.Itoa(ifIdx)] = ref
	}
	return serverAddrs, swPorts, pr.Err()
}

// AttachServers connects verified non-retired server nodes with no existing edges
// using confirmed ARP -> unique confirmed edge FDB evidence. Must be called outside
// any SQLite Store.Read transaction because FDBLookup acquires its own read tx.
func AttachServers(ctx context.Context, ws string, g Graph, serverAddrs map[string][]string, swPorts map[string]SwitchPortRef, arp ARPLookup, fdb FDBLookup, now time.Time) error {
	if arp == nil || fdb == nil || len(serverAddrs) == 0 {
		return nil
	}
	arpRows, err := arp.LookupARPEvidence(ctx, ws, now)
	if err != nil {
		return err
	}
	ipToMACs := map[string]map[string]bool{}
	for _, row := range arpRows {
		if !row.Confirmed || row.Incomplete || row.IP == "" || row.MAC == "" {
			continue
		}
		if ipToMACs[row.IP] == nil {
			ipToMACs[row.IP] = map[string]bool{}
		}
		ipToMACs[row.IP][row.MAC] = true
	}

	hasEdge := make(map[string]bool, len(g.Edges)*2)
	for _, e := range g.Edges {
		hasEdge[e.A.Device] = true
		hasEdge[e.B.Device] = true
	}

	serverIDs := make([]string, 0, len(serverAddrs))
	for id := range serverAddrs {
		serverIDs = append(serverIDs, id)
	}
	sort.Strings(serverIDs)

	for _, serverID := range serverIDs {
		if len(g.Edges) >= MaxEdges {
			break
		}
		n, ok := g.Nodes[serverID]
		if !ok || n.Kind != "server" || n.IdentityState != "verified" || n.Lifecycle == "retired" || hasEdge[serverID] {
			continue
		}
		macSet := map[string]bool{}
		conflictedIP := false
		for _, addr := range serverAddrs[serverID] {
			macs := ipToMACs[addr]
			if len(macs) > 1 {
				conflictedIP = true
				break
			}
			for mac := range macs {
				macSet[mac] = true
			}
		}
		if conflictedIP || len(macSet) != 1 {
			continue
		}
		var mac string
		for m := range macSet {
			mac = m
		}
		locs, err := fdb.LookupFDBEvidence(ctx, ws, mac, inventory.FDBEvidencePolicy{}, now)
		if err != nil {
			continue
		}
		matches := map[string]SwitchPortRef{}
		unmapped := false
		for _, loc := range locs {
			if loc.Evidence.Level != inventory.FDBConfirmed || loc.Evidence.PortRole != inventory.PortRoleEdge {
				continue
			}
			ref, ok := swPorts[fmt.Sprintf("%s|%d", loc.Address, loc.IfIndex)]
			if !ok || ref.DeviceID == serverID {
				unmapped = true
				break
			}
			if _, nodeExists := g.Nodes[ref.DeviceID]; !nodeExists {
				unmapped = true
				break
			}
			matches[ref.DeviceID+"|"+ref.PortID] = ref
		}
		if unmapped || len(matches) != 1 {
			continue
		}
		var ref SwitchPortRef
		for _, r := range matches {
			ref = r
		}
		edgeID := "attach:" + serverID + ":" + ref.DeviceID + ":" + ref.PortID
		g.Edges[edgeID] = Edge{
			ID:       edgeID,
			A:        End{Device: serverID, Port: "mgmt:" + serverID, PortName: "mgmt"},
			B:        End{Device: ref.DeviceID, Port: ref.PortID, PortName: ref.PortName, LAG: ref.LAG},
			Sources:  []string{"arp_fdb"},
			Validity: EvidenceValid,
		}
		hasEdge[serverID] = true
	}
	return nil
}
