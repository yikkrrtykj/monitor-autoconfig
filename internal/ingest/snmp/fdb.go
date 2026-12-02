package snmp

import (
	"sort"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// FDBCache is the bounded, shared forwarding-table cache (B1-6). It is
// memory only: forwarding entries churn too fast for SQLite and are
// evidence for later projections (server attachment, player seats), not
// identity. A complete read replaces a switch's entries; a partial read
// only adds or refreshes entries and never removes one.
type FDBCache struct {
	mu           sync.Mutex
	maxPerDevice int
	maxDevices   int
	maxAge       time.Duration
	devs         map[string]*fdbDevice
}

type fdbKey struct {
	mac string
	fid int
}

type fdbSeen struct {
	ifIndex int
	seen    time.Time
}

type fdbDevice struct {
	ws, address, deviceID string
	readAt                time.Time
	truncated             bool
	entries               map[fdbKey]fdbSeen
}

// NewFDBCache returns a cache bounded by devices and entries per device.
// Entries not seen within maxAge are ignored and pruned.
func NewFDBCache(maxDevices, maxPerDevice int, maxAge time.Duration) *FDBCache {
	return &FDBCache{maxDevices: maxDevices, maxPerDevice: maxPerDevice, maxAge: maxAge, devs: map[string]*fdbDevice{}}
}

func devKey(ws, address string) string { return ws + "|" + address }

// UpdateResult reports what an update did.
type UpdateResult struct {
	Applied   bool `json:"applied"`
	Late      bool `json:"late,omitempty"`
	Truncated bool `json:"truncated,omitempty"`
	Rejected  bool `json:"rejected,omitempty"` // device limit reached
	Entries   int  `json:"entries"`
}

// Update applies one read of a switch's table taken at readAt.
func (c *FDBCache) Update(ws, address, deviceID string, readAt time.Time, entries []FDBEntry, complete bool) UpdateResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := devKey(ws, address)
	d, ok := c.devs[key]
	if !ok {
		if len(c.devs) >= c.maxDevices {
			return UpdateResult{Rejected: true}
		}
		d = &fdbDevice{ws: ws, address: address, entries: map[fdbKey]fdbSeen{}}
		c.devs[key] = d
	}
	if readAt.Before(d.readAt) {
		// A read older than what is cached never rolls the table back.
		return UpdateResult{Late: true, Entries: len(d.entries)}
	}
	if complete {
		d.entries = map[fdbKey]fdbSeen{}
		d.truncated = false
	}
	d.deviceID, d.readAt = deviceID, readAt
	for _, e := range entries {
		mac := identity.NormalizeMAC(e.MAC)
		if mac == "" {
			continue
		}
		k := fdbKey{mac, e.FDBID}
		if _, exists := d.entries[k]; !exists && len(d.entries) >= c.maxPerDevice {
			d.truncated = true
			continue
		}
		d.entries[k] = fdbSeen{ifIndex: e.IfIndex, seen: readAt}
	}
	for k, v := range d.entries {
		if readAt.Sub(v.seen) > c.maxAge {
			delete(d.entries, k)
		}
	}
	return UpdateResult{Applied: true, Truncated: d.truncated, Entries: len(d.entries)}
}

// FDBLocation is where a MAC was learned.
type FDBLocation struct {
	Address  string        `json:"address"`
	DeviceID string        `json:"device_id,omitempty"`
	IfIndex  int           `json:"if_index"`
	FDBID    int           `json:"fdb_id,omitempty"`
	Age      time.Duration `json:"age"`
	// PortMACs is how many MACs the same port carries: one MAC on a port
	// is edge evidence, many is an uplink or shared segment. Callers
	// decide; the cache does not.
	PortMACs int `json:"port_macs"`
	// Truncated warns that the switch's table was cut at the bound.
	Truncated bool `json:"truncated,omitempty"`
}

// Lookup returns every fresh location of mac in the Workspace.
func (c *FDBCache) Lookup(ws, mac string, now time.Time) []FDBLocation {
	mac = identity.NormalizeMAC(mac)
	if mac == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []FDBLocation
	for _, d := range c.devs {
		if d.ws != ws {
			continue
		}
		perPort := map[int]int{}
		var hits []fdbKey
		for k, v := range d.entries {
			if now.Sub(v.seen) > c.maxAge {
				continue
			}
			perPort[v.ifIndex]++
			if k.mac == mac {
				hits = append(hits, k)
			}
		}
		for _, k := range hits {
			v := d.entries[k]
			out = append(out, FDBLocation{Address: d.address, DeviceID: d.deviceID, IfIndex: v.ifIndex, FDBID: k.fid,
				Age: now.Sub(v.seen), PortMACs: perPort[v.ifIndex], Truncated: d.truncated})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Address != out[j].Address {
			return out[i].Address < out[j].Address
		}
		return out[i].FDBID < out[j].FDBID
	})
	return out
}

// Forget drops one switch (removed from configuration).
func (c *FDBCache) Forget(ws, address string) {
	c.mu.Lock()
	delete(c.devs, devKey(ws, address))
	c.mu.Unlock()
}

// ForgetWorkspace drops a Workspace's entries.
func (c *FDBCache) ForgetWorkspace(ws string) {
	c.mu.Lock()
	for k, d := range c.devs {
		if d.ws == ws {
			delete(c.devs, k)
		}
	}
	c.mu.Unlock()
}

// FDBStats summarises the cache.
type FDBStats struct {
	Devices   int `json:"devices"`
	Entries   int `json:"entries"`
	Truncated int `json:"truncated_devices"`
}

// Stats returns the cache size.
func (c *FDBCache) Stats() FDBStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := FDBStats{Devices: len(c.devs)}
	for _, d := range c.devs {
		s.Entries += len(d.entries)
		if d.truncated {
			s.Truncated++
		}
	}
	return s
}
