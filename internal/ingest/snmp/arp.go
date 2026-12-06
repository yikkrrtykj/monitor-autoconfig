package snmp

import (
	"context"
	"net/netip"
	"sort"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// DefaultMaxARPRows bounds one ARP table SNMP walk when Collector.MaxARPRows is unset.
const DefaultMaxARPRows = 16384

// ARPEntry is one validated IPv4 ARP entry read from an L3 agent.
type ARPEntry struct {
	IP      string `json:"ip"`
	MAC     string `json:"mac"`
	IfIndex int    `json:"if_index"`
	Type    int    `json:"type,omitempty"`
	Source  string `json:"source,omitempty"`
}

func (c Collector) arp(ctx context.Context, s *Session, r *Report) {
	maxRows := c.MaxARPRows
	if maxRows <= 0 {
		maxRows = DefaultMaxARPRows
	}
	physTable := true
	t := walkColumns(ctx, s, maxRows, oidIPNetToPhysicalPhysAddress, oidIPNetToPhysicalType)
	var entries []ARPEntry
	bad := 0
	var sawIPv4, sawOther bool
	if t.status == SectionComplete {
		entries, bad, sawIPv4, sawOther = c.parseARPTbl(t, true, r)
	}
	if t.status == SectionEmpty || (t.status == SectionComplete && !sawIPv4 && sawOther) {
		physTable = false
		t = walkColumns(ctx, s, maxRows, oidIPNetToMediaPhysAddress, oidIPNetToMediaType)
		bad = 0
		entries, bad, _, _ = c.parseARPTbl(t, false, r)
	} else if t.status != SectionComplete && t.status != SectionEmpty {
		entries, bad, _, _ = c.parseARPTbl(t, physTable, r)
	}
	r.ARP = entries
	c.finish(r, CapARP, t, len(r.ARP), bad)
}

func (c Collector) parseARPTbl(t table, physTable bool, r *Report) (out []ARPEntry, bad int, sawIPv4, sawOther bool) {
	srcName := "ip_net_to_media"
	if physTable {
		srcName = "ip_net_to_physical"
	}
	for _, idx := range sortedIndexes(t.rows) {
		row := t.rows[idx]
		o, _ := ParseOID(idx)
		var ifIndex int
		var ip netip.Addr
		if physTable {
			if len(o) < 4 || o[0] == 0 {
				bad++
				continue
			}
			if o[1] != 1 { // skip non-IPv4 (e.g. IPv6) cleanly
				sawOther = true
				continue
			}
			sawIPv4 = true
			if o[2] != 4 || len(o) != 7 || o[3] > 255 || o[4] > 255 || o[5] > 255 || o[6] > 255 {
				bad++
				continue
			}
			ifIndex = int(o[0])
			ip = netip.AddrFrom4([4]byte{byte(o[3]), byte(o[4]), byte(o[5]), byte(o[6])})
		} else {
			if len(o) != 5 || o[0] == 0 || o[1] > 255 || o[2] > 255 || o[3] > 255 || o[4] > 255 {
				bad++
				continue
			}
			ifIndex = int(o[0])
			ip = netip.AddrFrom4([4]byte{byte(o[1]), byte(o[2]), byte(o[3]), byte(o[4])})
		}
		if ip.IsMulticast() || ip.IsUnspecified() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
			r.ARPInvalid++
			continue
		}
		typ, okT := intOf(row[1])
		if okT && typ == 2 { // invalid(2)
			r.ARPInvalid++
			continue
		}
		v, okV := row[0]
		mac := ""
		if okV && v.Kind == KindOctets {
			mac = identity.NormalizeMAC(macText(v.Bytes))
		}
		if mac == "" || !identity.UsableChassisMAC(mac) {
			r.ARPInvalid++
			continue
		}
		out = append(out, ARPEntry{IP: ip.String(), MAC: mac, IfIndex: ifIndex, Type: typ, Source: srcName})
	}
	return out, bad, sawIPv4, sawOther
}

// ARPLimits bound the in-memory ARP cache.
type ARPLimits struct {
	MaxDevices        int `json:"max_devices"`
	MaxPerDevice      int `json:"max_entries_per_device"`
	MaxPerWorkspace   int `json:"max_entries_per_workspace"`
	MaxEntries        int `json:"max_entries"`
	MaxDevicesPerWork int `json:"max_devices_per_workspace"`
}

// DefaultARPLimits returns bounded default capacities for ARPCache.
func DefaultARPLimits() ARPLimits {
	return ARPLimits{MaxDevices: 4000, MaxPerDevice: 16384, MaxPerWorkspace: 100000, MaxEntries: 250000, MaxDevicesPerWork: 2000}
}

// ARPCounters are cumulative ARP cache counters.
type ARPCounters struct {
	Late                int64 `json:"late"`
	Rejected            int64 `json:"devices_rejected"`
	AttributionDropped  int64 `json:"entries_dropped_attribution_change"`
	Unconfirmed         int64 `json:"unconfirmed_reads"`
	TruncatedDevice     int64 `json:"truncated_device_limit"`
	TruncatedWorkspace  int64 `json:"truncated_workspace_limit"`
	TruncatedGlobal     int64 `json:"truncated_global_limit"`
	Expired             int64 `json:"entries_expired"`
	DevicesExpired      int64 `json:"devices_expired"`
	PeakEntries         int64 `json:"peak_entries"`
	LookupMaxHeldMicros int64 `json:"lookup_max_lock_micros"`
}

// ARPStats summarises the ARP cache.
type ARPStats struct {
	Devices     int            `json:"devices"`
	Entries     int            `json:"entries"`
	Truncated   int            `json:"truncated_devices"`
	Unconfirmed int            `json:"unconfirmed_devices"`
	Limits      ARPLimits      `json:"limits"`
	Workspaces  map[string]int `json:"entries_per_workspace"`
	Counters    ARPCounters    `json:"counters"`
}

type arpKey struct {
	ip      string
	ifIndex int
}

type arpSeen struct {
	mac  string
	seen time.Time
}

type arpDevice struct {
	ws, address string
	attr        FDBAttribution
	readAt      time.Time
	complete    bool
	truncated   bool
	entries     map[arpKey]arpSeen
}

// ARPLocation is one cached IPv4->MAC observation.
type ARPLocation struct {
	Address     string        `json:"address"`
	Attribution string        `json:"attribution"`
	DeviceID    string        `json:"device_id,omitempty"`
	BootEpoch   string        `json:"boot_epoch,omitempty"`
	IP          string        `json:"ip"`
	MAC         string        `json:"mac"`
	IfIndex     int           `json:"if_index"`
	ObservedAt  time.Time     `json:"observed_at"`
	Age         time.Duration `json:"age"`
	Truncated   bool          `json:"truncated,omitempty"`
	Incomplete  bool          `json:"incomplete,omitempty"`
}

// ARPCache is the bounded, workspace-isolated, memory-only SNMP ARP cache.
type ARPCache struct {
	mu     sync.Mutex
	limits ARPLimits
	maxAge time.Duration
	devs   map[string]*arpDevice
	byIP   map[string]map[string]map[*arpDevice]int // ws -> ip -> recs
	byMAC  map[string]map[string]map[*arpDevice]int // ws -> mac -> recs
	perWS  map[string]int
	total  int
	stats  ARPCounters
}

// NewARPCache constructs a bounded ARPCache.
func NewARPCache(limits ARPLimits, maxAge time.Duration) *ARPCache {
	if limits.MaxDevices <= 0 {
		limits = DefaultARPLimits()
	}
	if maxAge <= 0 {
		maxAge = 15 * time.Minute
	}
	return &ARPCache{
		limits: limits, maxAge: maxAge, devs: map[string]*arpDevice{},
		byIP: map[string]map[string]map[*arpDevice]int{}, byMAC: map[string]map[string]map[*arpDevice]int{},
		perWS: map[string]int{},
	}
}

func (c *ARPCache) addIndex(d *arpDevice, k arpKey, v arpSeen) {
	if c.byIP[d.ws] == nil {
		c.byIP[d.ws] = map[string]map[*arpDevice]int{}
	}
	if c.byIP[d.ws][k.ip] == nil {
		c.byIP[d.ws][k.ip] = map[*arpDevice]int{}
	}
	c.byIP[d.ws][k.ip][d]++

	if c.byMAC[d.ws] == nil {
		c.byMAC[d.ws] = map[string]map[*arpDevice]int{}
	}
	if c.byMAC[d.ws][v.mac] == nil {
		c.byMAC[d.ws][v.mac] = map[*arpDevice]int{}
	}
	c.byMAC[d.ws][v.mac][d]++

	c.perWS[d.ws]++
	c.total++
	if int64(c.total) > c.stats.PeakEntries {
		c.stats.PeakEntries = int64(c.total)
	}
}

func (c *ARPCache) removeEntry(d *arpDevice, k arpKey) {
	v, ok := d.entries[k]
	if !ok {
		return
	}
	delete(d.entries, k)
	if recs := c.byIP[d.ws][k.ip]; recs != nil {
		if recs[d]--; recs[d] <= 0 {
			delete(recs, d)
		}
		if len(recs) == 0 {
			delete(c.byIP[d.ws], k.ip)
		}
	}
	if len(c.byIP[d.ws]) == 0 {
		delete(c.byIP, d.ws)
	}
	if recs := c.byMAC[d.ws][v.mac]; recs != nil {
		if recs[d]--; recs[d] <= 0 {
			delete(recs, d)
		}
		if len(recs) == 0 {
			delete(c.byMAC[d.ws], v.mac)
		}
	}
	if len(c.byMAC[d.ws]) == 0 {
		delete(c.byMAC, d.ws)
	}
	if c.perWS[d.ws]--; c.perWS[d.ws] <= 0 {
		delete(c.perWS, d.ws)
	}
	c.total--
}

func (c *ARPCache) clear(d *arpDevice) int {
	n := len(d.entries)
	for k := range d.entries {
		c.removeEntry(d, k)
	}
	return n
}

func (c *ARPCache) dropDevice(key string, d *arpDevice) {
	c.clear(d)
	delete(c.devs, key)
}

func (c *ARPCache) workspaceShare(ws string) int {
	seen := map[string]bool{ws: true}
	for _, d := range c.devs {
		seen[d.ws] = true
	}
	return min(c.limits.MaxPerWorkspace, c.limits.MaxEntries/len(seen))
}

func (c *ARPCache) wsDevices(ws string) int {
	n := 0
	for _, d := range c.devs {
		if d.ws == ws {
			n++
		}
	}
	return n
}

// Update applies one read of an agent's ARP table taken at readAt.
func (c *ARPCache) Update(ws, address string, attr FDBAttribution, readAt time.Time, entries []ARPEntry, complete bool) UpdateResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !attr.Confirmed {
		attr = FDBAttribution{Epoch: attr.Epoch}
		c.stats.Unconfirmed++
	}
	key := devKey(ws, address)
	d, ok := c.devs[key]
	if !ok {
		if len(c.devs) >= c.limits.MaxDevices || c.wsDevices(ws) >= c.limits.MaxDevicesPerWork {
			c.stats.Rejected++
			return UpdateResult{Rejected: true}
		}
		d = &arpDevice{ws: ws, address: address, entries: map[arpKey]arpSeen{}}
		c.devs[key] = d
	}
	if !readAt.After(d.readAt) {
		c.stats.Late++
		return UpdateResult{Late: true, Entries: len(d.entries)}
	}
	res := UpdateResult{Applied: true}
	switch {
	case !d.attr.same(attr) && len(d.entries) > 0:
		res.Discarded = c.clear(d)
		c.stats.AttributionDropped += int64(res.Discarded)
		d.truncated = false
		d.complete = complete
	case complete || !attr.Confirmed:
		c.clear(d)
		d.truncated = false
		d.complete = complete
	default:
		d.complete = false
	}
	d.attr, d.readAt = attr, readAt
	wsCap := c.workspaceShare(ws)
	for _, e := range entries {
		ip, err := netip.ParseAddr(e.IP)
		mac := identity.NormalizeMAC(e.MAC)
		if err != nil || !ip.Is4() || ip.IsMulticast() || ip.IsUnspecified() || !identity.UsableChassisMAC(mac) {
			continue
		}
		k := arpKey{ip: ip.String(), ifIndex: e.IfIndex}
		v := arpSeen{mac: mac, seen: readAt}
		if old, exists := d.entries[k]; exists {
			if old.mac != v.mac {
				c.removeEntry(d, k)
			} else {
				d.entries[k] = v
				continue
			}
		}
		switch {
		case len(d.entries) >= c.limits.MaxPerDevice:
			c.stats.TruncatedDevice++
		case c.perWS[ws] >= wsCap:
			c.stats.TruncatedWorkspace++
		case c.total >= c.limits.MaxEntries:
			c.stats.TruncatedGlobal++
		default:
			d.entries[k] = v
			c.addIndex(d, k, v)
			continue
		}
		d.truncated = true
		d.complete = false
	}
	for k, v := range d.entries {
		if readAt.Sub(v.seen) > c.maxAge {
			c.removeEntry(d, k)
			c.stats.Expired++
		}
	}
	res.Truncated, res.Entries = d.truncated, len(d.entries)
	return res
}

func (c *ARPCache) buildLoc(d *arpDevice, k arpKey, v arpSeen, now time.Time) ARPLocation {
	loc := ARPLocation{
		Address: d.address, Attribution: FDBUnconfirmed, IP: k.ip, MAC: v.mac, IfIndex: k.ifIndex,
		ObservedAt: v.seen, Age: now.Sub(v.seen), Truncated: d.truncated, Incomplete: !d.complete || d.truncated,
	}
	if d.attr.Confirmed {
		loc.Attribution, loc.DeviceID, loc.BootEpoch = FDBConfirmed, d.attr.DeviceID, d.attr.Epoch
	}
	return loc
}

// SnapshotWorkspace returns every fresh cached ARP entry for ws sorted deterministically.
func (c *ARPCache) SnapshotWorkspace(ws string, now time.Time) []ARPLocation {
	c.mu.Lock()
	held := time.Now()
	var out []ARPLocation
	for _, d := range c.devs {
		if d.ws != ws {
			continue
		}
		for k, v := range d.entries {
			if now.Sub(v.seen) > c.maxAge {
				continue
			}
			out = append(out, c.buildLoc(d, k, v, now))
		}
	}
	if us := time.Since(held).Microseconds(); us > c.stats.LookupMaxHeldMicros {
		c.stats.LookupMaxHeldMicros = us
	}
	c.mu.Unlock()
	sortARPLocations(out)
	return out
}

// LookupByIP returns every fresh ARP entry for ipv4 in ws.
func (c *ARPCache) LookupByIP(ws, ip string, now time.Time) []ARPLocation {
	a, err := netip.ParseAddr(ip)
	if err != nil || !a.Is4() {
		return nil
	}
	ip = a.String()
	c.mu.Lock()
	held := time.Now()
	var out []ARPLocation
	for d := range c.byIP[ws][ip] {
		for k, v := range d.entries {
			if k.ip != ip || now.Sub(v.seen) > c.maxAge {
				continue
			}
			out = append(out, c.buildLoc(d, k, v, now))
		}
	}
	if us := time.Since(held).Microseconds(); us > c.stats.LookupMaxHeldMicros {
		c.stats.LookupMaxHeldMicros = us
	}
	c.mu.Unlock()
	sortARPLocations(out)
	return out
}

// LookupByMAC returns every fresh ARP entry matching mac in ws.
func (c *ARPCache) LookupByMAC(ws, mac string, now time.Time) []ARPLocation {
	mac = identity.NormalizeMAC(mac)
	if mac == "" {
		return nil
	}
	c.mu.Lock()
	held := time.Now()
	var out []ARPLocation
	for d := range c.byMAC[ws][mac] {
		for k, v := range d.entries {
			if v.mac != mac || now.Sub(v.seen) > c.maxAge {
				continue
			}
			out = append(out, c.buildLoc(d, k, v, now))
		}
	}
	if us := time.Since(held).Microseconds(); us > c.stats.LookupMaxHeldMicros {
		c.stats.LookupMaxHeldMicros = us
	}
	c.mu.Unlock()
	sortARPLocations(out)
	return out
}

func sortARPLocations(out []ARPLocation) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].IP != out[j].IP {
			return out[i].IP < out[j].IP
		}
		if out[i].MAC != out[j].MAC {
			return out[i].MAC < out[j].MAC
		}
		if out[i].Address != out[j].Address {
			return out[i].Address < out[j].Address
		}
		return out[i].IfIndex < out[j].IfIndex
	})
}

// Expire drops entries older than maxAge and empty stale devices.
func (c *ARPCache) Expire(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, d := range c.devs {
		for k, v := range d.entries {
			if now.Sub(v.seen) > c.maxAge {
				c.removeEntry(d, k)
				c.stats.Expired++
			}
		}
		if len(d.entries) == 0 && now.Sub(d.readAt) > c.maxAge {
			delete(c.devs, key)
			c.stats.DevicesExpired++
		}
	}
}

// Forget drops one device's ARP entries.
func (c *ARPCache) Forget(ws, address string) {
	c.mu.Lock()
	if d, ok := c.devs[devKey(ws, address)]; ok {
		c.dropDevice(devKey(ws, address), d)
	}
	c.mu.Unlock()
}

// ForgetWorkspace drops every ARP entry belonging to ws.
func (c *ARPCache) ForgetWorkspace(ws string) {
	c.mu.Lock()
	for k, d := range c.devs {
		if d.ws == ws {
			c.dropDevice(k, d)
		}
	}
	c.mu.Unlock()
}

// Stats returns cache occupancy and counters.
func (c *ARPCache) Stats() ARPStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := ARPStats{Devices: len(c.devs), Entries: c.total, Limits: c.limits, Counters: c.stats, Workspaces: map[string]int{}}
	for ws, n := range c.perWS {
		s.Workspaces[ws] = n
	}
	for _, d := range c.devs {
		if d.truncated {
			s.Truncated++
		}
		if !d.attr.Confirmed {
			s.Unconfirmed++
		}
	}
	return s
}
