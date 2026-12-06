package infra

import (
	"math"
	"sort"
	"strconv"
	"time"
)

// Device resources, only where V1 collects them (docker-compose snmp
// modules, prometheus-gen-config.sh):
//   - CPU: cpmCPUTotal5minRev (percent, 5 min average by the device),
//     job infra-switch-resources, every 120 s; several CPUs (stack
//     members) are reported as max and count;
//   - memory: ciscoMemoryPoolUsed / Free, same job; used fraction of the
//     processor pool (ciscoMemoryPoolType 1); other pools are not mixed in;
//   - uptime: sysUpTime (hundredths of a second), job infra-switch-snmp,
//     every 600 s;
//   - errors / discards: ports of the target on infra-switch-ifmib whose
//     ifIn/OutErrors or ifIn/OutDiscards increased in the window (V1
//     network_ports.py reads these per port).
//
// Anything else (non-Cisco vendors, stack state) is unsupported or
// deferred, never a default value. Real Stack capability is unproven (B1
// deferral).
const (
	ResourceJob   = "infra-switch-resources"
	UptimeJob     = "infra-switch-snmp"
	ErrorsJob     = "infra-switch-ifmib"
	resourceAge   = 360 * time.Second  // 3 x 120 s
	uptimeAge     = 1800 * time.Second // 3 x 600 s
	errorsWindow  = 5 * time.Minute
	processorPool = "1"
)

var errorMetrics = []string{"ifInErrors", "ifOutErrors", "ifInDiscards", "ifOutDiscards"}

func init() {
	for _, m := range errorMetrics {
		allowedRawMetrics[m] = true
	}
}

// ResourceQueries are the bounded requests for all resource targets.
func ResourceQueries(rs []Resource) []Query {
	var addrs []string
	for _, r := range rs {
		if r.Vendor == "cisco" {
			addrs = append(addrs, r.Address)
		}
	}
	if len(addrs) == 0 {
		return nil
	}
	var out []Query
	add := func(metrics []string, job string, window time.Duration) {
		if sel, err := selector(metrics, job, [][3]string{inSet("target_ip", addrs, false)}, window); err == nil {
			out = append(out, Query{Domain: "resource", PromQL: sel})
		}
	}
	add([]string{"cpmCPUTotal5minRev", "ciscoMemoryPoolUsed", "ciscoMemoryPoolFree"}, ResourceJob, resourceAge)
	add([]string{"sysUpTime"}, UptimeJob, uptimeAge)
	add(errorMetrics, ErrorsJob, errorsWindow+time.Minute)
	return out
}

// Value is one resource value with its own quality.
type Value struct {
	Value    *float64 `json:"value"`
	State    string   `json:"state"` // ok, stale, unknown, unsupported
	Reason   string   `json:"reason,omitempty"`
	SampleAt *string  `json:"sample_at"`
}

// DeviceResources is one device.
type DeviceResources struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Vendor  string `json:"vendor"`
	// CPUPercent is the highest CPU (5 min) across the device's CPUs.
	CPUPercent Value `json:"cpu_percent"`
	CPUCount   int   `json:"cpu_count"`
	// MemoryUsedFraction is of the processor pool.
	MemoryUsedFraction Value `json:"memory_used_fraction"`
	UptimeSeconds      Value `json:"uptime_seconds"`
	// ErrorPorts / DiscardPorts count ports whose counters increased in
	// the window; Unknown without interconnect IF-MIB data.
	ErrorPorts   Value  `json:"error_ports"`
	DiscardPorts Value  `json:"discard_ports"`
	Stack        Value  `json:"stack"`
	Source       string `json:"source"`
	// DeviceID is the trusted device bound to the address (B2-R01);
	// Binding names why there is none (values are then Unknown).
	DeviceID string `json:"device_id,omitempty"`
	Binding  string `json:"binding,omitempty"`
}

// ComputeResources computes every device. fetchErr maps a job to its
// request error.
func ComputeResources(rs []Resource, series []Series, fetchErr map[string]string, now time.Time) []DeviceResources {
	out := make([]DeviceResources, 0, len(rs))
	idx := byTarget(series, "target_ip")
	for _, r := range rs {
		d := DeviceResources{ID: r.ID, Name: r.Name, Address: r.Address, Vendor: r.Vendor, Source: ResourceJob + "," + UptimeJob,
			Stack: Value{State: "unsupported", Reason: "stack_capability_unproven"}}
		if r.Vendor != "cisco" {
			u := Value{State: "unsupported", Reason: "no_v1_resource_source_for_vendor"}
			d.CPUPercent, d.MemoryUsedFraction, d.UptimeSeconds, d.ErrorPorts, d.DiscardPorts = u, u, u, u, u
			out = append(out, d)
			continue
		}
		resS, upS, errS := idx[ResourceJob+"|"+r.Address], idx[UptimeJob+"|"+r.Address], idx[ErrorsJob+"|"+r.Address]
		d.CPUPercent, d.CPUCount = cpu(r.Address, resS, fetchErr[ResourceJob], now)
		d.MemoryUsedFraction = memory(r.Address, resS, fetchErr[ResourceJob], now)
		d.UptimeSeconds = uptime(r.Address, upS, fetchErr[UptimeJob], now)
		d.ErrorPorts = portIncreases(r.Address, errS, fetchErr[ErrorsJob], now, "ifInErrors", "ifOutErrors")
		d.DiscardPorts = portIncreases(r.Address, errS, fetchErr[ErrorsJob], now, "ifInDiscards", "ifOutDiscards")
		out = append(out, d)
	}
	return out
}

func freshValue(s []Sample, maxAge time.Duration, now time.Time) (Sample, string) {
	last, ok := latest(s)
	switch {
	case !ok:
		return Sample{}, "unknown"
	case now.Sub(last.At) > maxAge || last.At.After(now):
		return last, "stale"
	case math.IsNaN(last.V) || math.IsInf(last.V, 0):
		return last, "unknown"
	}
	return last, "ok"
}

func valueOf(v float64, at time.Time) Value {
	s := stamp(at)
	return Value{Value: &v, State: "ok", SampleAt: &s}
}

func cpu(addr string, series []Series, fetchErr string, now time.Time) (Value, int) {
	if fetchErr != "" {
		return Value{State: "unknown", Reason: "source_error"}, 0
	}
	ss := pick(series, map[string]string{"__name__": "cpmCPUTotal5minRev", "job": ResourceJob, "target_ip": addr})
	if len(ss) == 0 {
		return Value{State: "unknown", Reason: "no_samples"}, 0
	}
	seen := map[string]bool{}
	var maxV float64
	var at time.Time
	for _, s := range ss {
		idx := s.Labels["cpmCPUTotalIndex"]
		if seen[idx] {
			return Value{State: "unknown", Reason: "duplicate_series"}, 0
		}
		seen[idx] = true
		last, st := freshValue(s.Samples, resourceAge, now)
		if st != "ok" || last.V < 0 || last.V > 100 {
			// One stale or invalid CPU makes the device maximum unknown.
			return Value{State: map[bool]string{true: "stale", false: "unknown"}[st == "stale"], Reason: "cpu_" + st}, len(ss)
		}
		if last.V >= maxV {
			maxV = last.V
		}
		if last.At.After(at) {
			at = last.At
		}
	}
	return valueOf(maxV, at), len(ss)
}

func memory(addr string, series []Series, fetchErr string, now time.Time) Value {
	if fetchErr != "" {
		return Value{State: "unknown", Reason: "source_error"}
	}
	base := map[string]string{"job": ResourceJob, "target_ip": addr, "ciscoMemoryPoolType": processorPool}
	used := pick(series, with(base, "__name__", "ciscoMemoryPoolUsed"))
	free := pick(series, with(base, "__name__", "ciscoMemoryPoolFree"))
	if len(used) == 0 || len(free) == 0 {
		return Value{State: "unknown", Reason: "processor_pool_missing"}
	}
	if len(used) > 1 || len(free) > 1 {
		return Value{State: "unknown", Reason: "duplicate_series"}
	}
	u, su := freshValue(used[0].Samples, resourceAge, now)
	f, sf := freshValue(free[0].Samples, resourceAge, now)
	if su != "ok" || sf != "ok" {
		state := "unknown"
		if su == "stale" || sf == "stale" {
			state = "stale"
		}
		return Value{State: state, Reason: "memory_not_fresh"}
	}
	if !u.At.Equal(f.At) || u.V < 0 || f.V < 0 || u.V+f.V <= 0 {
		// Used and free must come from one scrape.
		return Value{State: "unknown", Reason: "memory_samples_inconsistent"}
	}
	return valueOf(u.V/(u.V+f.V), u.At)
}

func uptime(addr string, series []Series, fetchErr string, now time.Time) Value {
	if fetchErr != "" {
		return Value{State: "unknown", Reason: "source_error"}
	}
	ss := pick(series, map[string]string{"__name__": "sysUpTime", "job": UptimeJob, "target_ip": addr})
	if len(ss) != 1 {
		return Value{State: "unknown", Reason: map[bool]string{true: "no_samples", false: "duplicate_series"}[len(ss) == 0]}
	}
	last, st := freshValue(ss[0].Samples, uptimeAge, now)
	if st != "ok" || last.V < 0 {
		return Value{State: st, Reason: "uptime_" + st}
	}
	return valueOf(last.V/100, last.At)
}

// portIncreases counts ports whose given counters increased within the
// window. A decrease (reset) is not an increase; a port with fewer than
// two samples is not judged; with no port judged the value is Unknown.
func portIncreases(addr string, series []Series, fetchErr string, now time.Time, metrics ...string) Value {
	if fetchErr != "" {
		return Value{State: "unknown", Reason: "source_error"}
	}
	from := now.Add(-errorsWindow)
	judged, bad := map[string]bool{}, map[string]bool{}
	var newest time.Time
	for _, s := range series {
		if s.Labels["job"] != ErrorsJob || s.Labels["target_ip"] != addr || !inStrings(metrics, s.Labels["__name__"]) {
			continue
		}
		var in []Sample
		for _, p := range s.Samples {
			if p.At.After(from) && !p.At.After(now) {
				in = append(in, p)
			}
		}
		if len(in) < 2 {
			continue
		}
		port := s.Labels["ifIndex"]
		judged[port] = true
		for i := 1; i < len(in); i++ {
			if in[i].V > in[i-1].V {
				bad[port] = true
			}
		}
		if l := in[len(in)-1].At; l.After(newest) {
			newest = l
		}
	}
	if len(judged) == 0 {
		return Value{State: "unknown", Reason: "no_interface_counters"}
	}
	keys := make([]string, 0, len(bad))
	for k := range bad {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	v := valueOf(float64(len(keys)), newest)
	v.Reason = "ports_judged=" + strconv.Itoa(len(judged))
	return v
}
