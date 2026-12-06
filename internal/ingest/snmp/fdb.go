package snmp

import (
	"sort"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// FDBCache is the bounded, shared forwarding-table cache (B1-6, B1-R02).
// It is memory only: forwarding entries churn too fast for SQLite and are
// evidence for later projections (server attachment, player seats), not
// identity.
//
// Every record (one Workspace and management address) carries the
// attribution of the read that produced it: the device the database showed
// holding the address, the boot epoch the read continued, and whether that
// continuity was proven (Confirmed). Rules:
//   - A read with a different attribution (another device, another epoch,
//     or unconfirmed on either side) discards every earlier entry first:
//     entries are never inherited across physical devices, reboots or
//     unproven continuity.
//   - Only a confirmed read of the same device and epoch may merge into the
//     record (a partial read adds or refreshes, a complete read replaces).
//     An unconfirmed read always replaces the record and is served without
//     device or port.
//   - Every entry is bound to the stable port its ifIndex mapped to in the
//     read that saw it. A merge drops the earlier entries whose binding is
//     not the new read's mapping (module swap, ifIndex reuse, frozen or
//     restored mapping): an entry is never re-attributed to another
//     physical port by a later partial read.
//   - What the cache serves is what the last read proved. Whether that is
//     still current (identity decisions, port mappings or the Workspace
//     changed since) is checked by the caller against the database at
//     lookup time (collect.Engine.LookupFDB).
//
// Confidence: a confirmed read is tied to the device by system continuity
// only (same sysName and sysObjectID, sysUpTime continuing the accepted
// boot epoch of the verified device the database shows at the address).
// An FDB read does not read serials or ENTITY data, so it is not new
// physical identity evidence: a swap that keeps the name, model and an
// uptime consistent with the epoch is not seen until the next inventory
// run.
//   - A read not newer than the record is late and ignored.
//   - Entries are bounded per device, per Workspace and globally; a read
//     beyond a bound is truncated (counted), never evicting another
//     Workspace's entries.
type FDBCache struct {
	mu     sync.Mutex
	limits FDBLimits
	maxAge time.Duration
	devs   map[string]*fdbDevice
	// macs indexes records by Workspace and MAC: Lookup costs the hits,
	// not the cache size.
	macs  map[string]map[string]map[*fdbDevice]int // ws -> mac -> record -> entries of that MAC
	perWS map[string]int                           // entries per Workspace
	total int
	stats FDBCounters
}

// FDBLimits bound the cache.
type FDBLimits struct {
	MaxDevices        int `json:"max_devices"`
	MaxPerDevice      int `json:"max_entries_per_device"`
	MaxPerWorkspace   int `json:"max_entries_per_workspace"`
	MaxEntries        int `json:"max_entries"`
	MaxDevicesPerWork int `json:"max_devices_per_workspace"`
}

// DefaultFDBLimits: at most 500 000 entries in all (about 230 MB at the
// measured ~470 B per entry with the MAC index), 250 000 per Workspace
// (lowered to an equal share of the global bound when several Workspaces
// hold entries) and 50 000 per device, so the 2 000 × 50 000 per-device
// product is never a resource target.
func DefaultFDBLimits() FDBLimits {
	return FDBLimits{MaxDevices: 4000, MaxPerDevice: 50000, MaxPerWorkspace: 250000, MaxEntries: 500000, MaxDevicesPerWork: 2000}
}

// FDBAttribution is what the read is attributed to.
type FDBAttribution struct {
	DeviceID string
	Epoch    string
	// Confirmed: the database shows DeviceID holding the address with a
	// stable (verified) identity and the read continues its boot epoch and
	// system identity. Unconfirmed reads carry no device or ports.
	Confirmed bool
	// Ports maps ifIndex to the stable port current in Epoch (frozen or
	// ended mappings are absent).
	Ports map[int]string
}

func (a FDBAttribution) same(b FDBAttribution) bool {
	return a.Confirmed && b.Confirmed && a.DeviceID == b.DeviceID && a.Epoch == b.Epoch
}

type fdbKey struct {
	mac string
	fid int
}

type fdbSeen struct {
	ifIndex int
	port    string // stable port of ifIndex in the read that saw the entry ("" unmapped or unconfirmed)
	seen    time.Time
}

type fdbDevice struct {
	ws, address string
	attr        FDBAttribution
	readAt      time.Time
	complete    bool
	truncated   bool
	entries     map[fdbKey]fdbSeen
	perPort     map[int]int
}

// NewFDBCache returns a cache with the given limits. Entries not seen
// within maxAge are ignored and pruned.
func NewFDBCache(limits FDBLimits, maxAge time.Duration) *FDBCache {
	return &FDBCache{limits: limits, maxAge: maxAge, devs: map[string]*fdbDevice{},
		macs: map[string]map[string]map[*fdbDevice]int{}, perWS: map[string]int{}}
}

func devKey(ws, address string) string { return ws + "|" + address }

// UpdateResult reports what an update did.
type UpdateResult struct {
	Applied   bool `json:"applied"`
	Late      bool `json:"late,omitempty"`
	Truncated bool `json:"truncated,omitempty"`
	Rejected  bool `json:"rejected,omitempty"` // device limit reached
	// Discarded counts earlier entries dropped because the attribution
	// changed (no inheritance).
	Discarded int `json:"discarded,omitempty"`
	Entries   int `json:"entries"`
}

// FDBCounters are cumulative cache counters (fixed names).
type FDBCounters struct {
	Late                int64 `json:"late"`
	Rejected            int64 `json:"devices_rejected"`
	AttributionDropped  int64 `json:"entries_dropped_attribution_change"`
	PortRemapDropped    int64 `json:"entries_dropped_port_remap"`
	Unconfirmed         int64 `json:"unconfirmed_reads"`
	TruncatedDevice     int64 `json:"truncated_device_limit"`
	TruncatedWorkspace  int64 `json:"truncated_workspace_limit"`
	TruncatedGlobal     int64 `json:"truncated_global_limit"`
	Expired             int64 `json:"entries_expired"`
	DevicesExpired      int64 `json:"devices_expired"`
	PeakEntries         int64 `json:"peak_entries"`
	LookupMaxHeldMicros int64 `json:"lookup_max_lock_micros"`
}

func (c *FDBCache) addIndex(d *fdbDevice, k fdbKey, v fdbSeen) {
	byMAC := c.macs[d.ws]
	if byMAC == nil {
		byMAC = map[string]map[*fdbDevice]int{}
		c.macs[d.ws] = byMAC
	}
	recs := byMAC[k.mac]
	if recs == nil {
		recs = map[*fdbDevice]int{}
		byMAC[k.mac] = recs
	}
	recs[d]++
	d.perPort[v.ifIndex]++
	c.perWS[d.ws]++
	c.total++
	if int64(c.total) > c.stats.PeakEntries {
		c.stats.PeakEntries = int64(c.total)
	}
}

func (c *FDBCache) removeEntry(d *fdbDevice, k fdbKey) {
	v, ok := d.entries[k]
	if !ok {
		return
	}
	delete(d.entries, k)
	if d.perPort[v.ifIndex]--; d.perPort[v.ifIndex] <= 0 {
		delete(d.perPort, v.ifIndex)
	}
	if recs := c.macs[d.ws][k.mac]; recs != nil {
		if recs[d]--; recs[d] <= 0 {
			delete(recs, d)
		}
		if len(recs) == 0 {
			delete(c.macs[d.ws], k.mac)
		}
	}
	if c.perWS[d.ws]--; c.perWS[d.ws] <= 0 {
		delete(c.perWS, d.ws)
	}
	if len(c.macs[d.ws]) == 0 {
		delete(c.macs, d.ws)
	}
	c.total--
}

func (c *FDBCache) clear(d *fdbDevice) int {
	n := len(d.entries)
	for k := range d.entries {
		c.removeEntry(d, k)
	}
	return n
}

func (c *FDBCache) dropDevice(key string, d *fdbDevice) {
	c.clear(d)
	delete(c.devs, key)
}

// workspaceShare is the most entries a Workspace may hold: the
// per-Workspace bound, lowered to an equal share of the global bound among
// the Workspaces holding devices (fairness: a Workspace over its share
// shrinks to it on its next complete read, so the global bound cannot
// starve a Workspace that arrives later).
func (c *FDBCache) workspaceShare(ws string) int {
	seen := map[string]bool{ws: true}
	for _, d := range c.devs {
		seen[d.ws] = true
	}
	return min(c.limits.MaxPerWorkspace, c.limits.MaxEntries/len(seen))
}

func (c *FDBCache) wsDevices(ws string) int {
	n := 0
	for _, d := range c.devs {
		if d.ws == ws {
			n++
		}
	}
	return n
}

// Update applies one read of a switch's table taken at readAt.
func (c *FDBCache) Update(ws, address string, attr FDBAttribution, readAt time.Time, entries []FDBEntry, complete bool) UpdateResult {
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
		d = &fdbDevice{ws: ws, address: address, entries: map[fdbKey]fdbSeen{}, perPort: map[int]int{}}
		c.devs[key] = d
	}
	if !readAt.After(d.readAt) {
		// A read not newer than what is cached never rolls the table back.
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
		// A partial merge in the same device and epoch: an earlier entry
		// stays only while its ifIndex still maps to the port it was
		// bound to.
		d.complete = false
		for k, v := range d.entries {
			if v.port != attr.Ports[v.ifIndex] {
				c.removeEntry(d, k)
				c.stats.PortRemapDropped++
			}
		}
	}
	d.attr, d.readAt = attr, readAt
	wsCap := c.workspaceShare(ws)
	for _, e := range entries {
		mac := identity.NormalizeMAC(e.MAC)
		if mac == "" {
			continue
		}
		k := fdbKey{mac, e.FDBID}
		v := fdbSeen{ifIndex: e.IfIndex, port: attr.Ports[e.IfIndex], seen: readAt}
		if old, exists := d.entries[k]; exists {
			if old.ifIndex != v.ifIndex || old.port != v.port {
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

// Attribution values of a location.
const (
	FDBConfirmed   = "confirmed"
	FDBUnconfirmed = "unconfirmed"
)

// FDBLocation is where a MAC was learned.
type FDBLocation struct {
	Address string `json:"address"`
	// Attribution: confirmed (DeviceID, BootEpoch and PortID are stable
	// identity) or unconfirmed (an independent observation of whatever
	// answered at Address: no device, no port).
	Attribution string `json:"attribution"`
	// Evidence is how a confirmed attribution was proven: always
	// "system_continuity" (see FDBCache: not physical identity evidence).
	Evidence  string `json:"evidence,omitempty"`
	DeviceID  string `json:"device_id,omitempty"`
	BootEpoch string `json:"boot_epoch,omitempty"`
	IfIndex   int    `json:"if_index"`
	// PortID is the stable port of IfIndex in BootEpoch; empty when the
	// mapping is frozen, ended or unknown (PortMapped false).
	PortID     string `json:"port_id,omitempty"`
	PortMapped bool   `json:"port_mapped"`
	FDBID      int    `json:"fdb_id,omitempty"`
	// ObservedAt is the read that last saw the entry (collection time).
	ObservedAt time.Time     `json:"observed_at"`
	Age        time.Duration `json:"age"`
	// PortMACs is how many MACs the same port carries: one MAC on a port
	// is edge evidence, many is an uplink or shared segment. Callers
	// decide; the cache does not.
	PortMACs int `json:"port_macs"`
	// Truncated warns that the switch's table was cut at a bound.
	Truncated bool `json:"truncated,omitempty"`
	// Incomplete warns that the switch's FDB walk was partial or truncated
	// and cannot prove edge-port status or absence from another port.
	Incomplete bool `json:"incomplete,omitempty"`
	// Historical is set when a lookup-time check found the confirmed
	// attribution no longer current: the location is then served as
	// unconfirmed (identity changed) or without a port (mapping changed),
	// and what the read had proven is kept here as history only.
	Historical *FDBHistory `json:"historical,omitempty"`
}

// FDBHistory is a confirmed attribution that is no longer current.
type FDBHistory struct {
	Reason    string `json:"reason"`
	DeviceID  string `json:"device_id"`
	BootEpoch string `json:"boot_epoch"`
	PortID    string `json:"port_id,omitempty"`
}

// EvidenceContinuity is the evidence of a confirmed FDB attribution.
const EvidenceContinuity = "system_continuity"

// Lookup returns every fresh location of mac in the Workspace. It costs
// the number of hits (indexed), not the cache size.
func (c *FDBCache) Lookup(ws, mac string, now time.Time) []FDBLocation {
	mac = identity.NormalizeMAC(mac)
	if mac == "" {
		return nil
	}
	c.mu.Lock()
	held := time.Now()
	var out []FDBLocation
	for d := range c.macs[ws][mac] {
		for k, v := range d.entries {
			if k.mac != mac || now.Sub(v.seen) > c.maxAge {
				continue
			}
			loc := FDBLocation{Address: d.address, Attribution: FDBUnconfirmed, IfIndex: v.ifIndex, FDBID: k.fid,
				ObservedAt: v.seen, Age: now.Sub(v.seen), PortMACs: d.perPort[v.ifIndex], Truncated: d.truncated,
				Incomplete: !d.complete || d.truncated}
			if d.attr.Confirmed {
				loc.Attribution, loc.Evidence, loc.DeviceID, loc.BootEpoch = FDBConfirmed, EvidenceContinuity, d.attr.DeviceID, d.attr.Epoch
				loc.PortID, loc.PortMapped = v.port, v.port != ""
			}
			out = append(out, loc)
		}
	}
	if us := time.Since(held).Microseconds(); us > c.stats.LookupMaxHeldMicros {
		c.stats.LookupMaxHeldMicros = us
	}
	c.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Address != out[j].Address {
			return out[i].Address < out[j].Address
		}
		return out[i].FDBID < out[j].FDBID
	})
	return out
}

// Expire drops entries not seen within maxAge and records left empty
// (memory is reclaimed even for switches that stopped answering).
func (c *FDBCache) Expire(now time.Time) {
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

// Forget drops one switch (removed from configuration).
func (c *FDBCache) Forget(ws, address string) {
	c.mu.Lock()
	if d, ok := c.devs[devKey(ws, address)]; ok {
		c.dropDevice(devKey(ws, address), d)
	}
	c.mu.Unlock()
}

// ForgetWorkspace drops a Workspace's entries.
func (c *FDBCache) ForgetWorkspace(ws string) {
	c.mu.Lock()
	for k, d := range c.devs {
		if d.ws == ws {
			c.dropDevice(k, d)
		}
	}
	c.mu.Unlock()
}

// FDBStats summarises the cache.
type FDBStats struct {
	Devices     int            `json:"devices"`
	Entries     int            `json:"entries"`
	Truncated   int            `json:"truncated_devices"`
	Unconfirmed int            `json:"unconfirmed_devices"`
	Limits      FDBLimits      `json:"limits"`
	Workspaces  map[string]int `json:"entries_per_workspace"`
	Counters    FDBCounters    `json:"counters"`
}

// Stats returns the cache size.
func (c *FDBCache) Stats() FDBStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := FDBStats{Devices: len(c.devs), Entries: c.total, Limits: c.limits, Counters: c.stats, Workspaces: map[string]int{}}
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
