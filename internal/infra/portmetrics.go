package infra

import (
	"context"
	"sort"
	"strconv"
	"time"
)

// V2.0-C C9: current operational state, traffic, error and discard rates of
// any port, for the Inspector. The values are computed at the topology
// refresh from the stored interface counters of the V1 switch ifmib job
// (snmp_exporter: target_ip + ifIndex); a GET only reads the published
// result and never queries Prometheus or starts an SNMP walk. Rates use
// the B2-R02 counter rules: a counter reset, a discontinuity change, a gap
// or a non-integer value yields no rate (never a negative or huge "rate"),
// and the reason is explicit.

// PortJob is the job carrying per-port interface counters.
const PortJob = "infra-switch-ifmib"

// portCounterMetrics are the counters of a port.
var portCounterMetrics = []string{"ifHCInOctets", "ifHCOutOctets", "ifInErrors", "ifOutErrors", "ifInDiscards", "ifOutDiscards"}

func init() {
	for _, m := range portCounterMetrics {
		allowedRawMetrics[m] = true
	}
}

// PortMetricsWindow is the sample window read per refresh; PortMaxAge the
// staleness bound of a current value (V1 switch ifmib, as business VLAN).
const (
	PortMetricsWindow = 3 * time.Minute
	PortMaxAge        = 95 * time.Second
	// MaxPortSubjects bounds the ports of one refresh.
	MaxPortSubjects = 2048
)

// PortSubject is one port to measure: the device's current management
// address (target_ip) and the port's current ifIndex.
type PortSubject struct {
	Key     string // caller's key (device|port)
	Target  string
	IfIndex string
}

// PortMetrics are the current values of one port. A nil value means no
// trustworthy value (with Reason), never zero.
type PortMetrics struct {
	Status      string   `json:"status"` // up, down, unknown
	SampledAt   *string  `json:"sampled_at"`
	InBPS       *float64 `json:"in_bps"`
	OutBPS      *float64 `json:"out_bps"`
	InErrors    *float64 `json:"in_errors_per_s"`
	OutErrors   *float64 `json:"out_errors_per_s"`
	InDiscards  *float64 `json:"in_discards_per_s"`
	OutDiscards *float64 `json:"out_discards_per_s"`
	// Validity: valid (every rate computed), partial, unknown or stale.
	Validity string `json:"validity"`
	// Continuity of the computed rates: confirmed (counter discontinuity
	// evidence at every sample used) or unverified; empty without rates.
	Continuity string `json:"continuity,omitempty"`
	// Reasons per field without a value (counter_reset, discontinuity,
	// gap, invalid, no_samples, stale, ...).
	Reasons map[string]string `json:"reasons,omitempty"`
	Source  string            `json:"source"`
}

// PortMetricsQuery is the one bounded selector of a refresh.
func PortMetricsQuery(subjects []PortSubject) (string, bool) {
	if len(subjects) == 0 {
		return "", false
	}
	var targets, idx []string
	for _, s := range subjects {
		if _, ok := ipv4(s.Target); !ok || !isUint(s.IfIndex) {
			continue
		}
		targets = append(targets, s.Target)
		idx = append(idx, s.IfIndex)
	}
	if len(targets) == 0 {
		return "", false
	}
	metrics := append(append([]string{}, portCounterMetrics...), "ifOperStatus", "ifCounterDiscontinuityTime")
	sel, err := selector(metrics, PortJob, [][3]string{inSet("target_ip", targets, false), inSet("ifIndex", idx, false)}, PortMetricsWindow)
	return sel, err == nil
}

func isUint(s string) bool {
	if s == "" || len(s) > 10 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ReadPortMetrics queries the counters of subjects at now (one request)
// and computes their current values.
func ReadPortMetrics(ctx context.Context, r Reader, subjects []PortSubject, now time.Time) (map[string]PortMetrics, error) {
	if len(subjects) > MaxPortSubjects {
		subjects = subjects[:MaxPortSubjects]
	}
	q, ok := PortMetricsQuery(subjects)
	if !ok {
		return map[string]PortMetrics{}, nil
	}
	raw, err := r.QueryRawSamples(ctx, q, now)
	if err != nil {
		return nil, err
	}
	return ComputePortMetrics(convert(raw), subjects, now), nil
}

// ComputePortMetrics computes the current values of each subject from
// raw series (pure: tests and the refresh use the same function).
func ComputePortMetrics(series []Series, subjects []PortSubject, now time.Time) map[string]PortMetrics {
	type key struct{ target, idx, name string }
	by := map[key][]Sample{}
	for _, s := range series {
		if s.Labels["job"] != PortJob {
			continue
		}
		k := key{s.Labels["target_ip"], s.Labels["ifIndex"], s.Labels["__name__"]}
		by[k] = append(by[k], s.Samples...)
	}
	rules := RateRules{Mode: ModeWindow, Window: time.Minute + 30*time.Second, MaxGap: 75 * time.Second, MaxAge: PortMaxAge}
	out := make(map[string]PortMetrics, len(subjects))
	for _, sub := range subjects {
		get := func(name string) []Sample {
			s := append([]Sample(nil), by[key{sub.Target, sub.IfIndex, name}]...)
			sort.Slice(s, func(i, j int) bool { return s[i].At.Before(s[j].At) })
			return s
		}
		disc := get("ifCounterDiscontinuityTime")
		// The discontinuity value at each sample is part of the
		// continuity key: a change is a break, never traffic.
		segment := func(at time.Time) (string, bool) {
			v, ok := valueAtOrBefore(disc, at, 0)
			if !ok {
				return "", true // no discontinuity evidence: unverified, not invalid
			}
			return formatFloat(v), true
		}
		confirmed := func(at time.Time) bool {
			_, ok := valueAtOrBefore(disc, at, 0)
			return ok
		}
		m := PortMetrics{Status: "unknown", Validity: "unknown", Reasons: map[string]string{}, Source: "prometheus:" + PortJob}
		oper := get("ifOperStatus")
		if n := len(oper); n > 0 && now.Sub(oper[n-1].At) <= PortMaxAge {
			switch oper[n-1].V {
			case 1:
				m.Status = "up"
			case 2:
				m.Status = "down"
			}
			ts := oper[n-1].At.UTC().Format(time.RFC3339Nano)
			m.SampledAt = &ts
		} else if n > 0 {
			m.Reasons["status"] = "stale"
		} else {
			m.Reasons["status"] = "no_samples"
		}
		fields := []struct {
			name, field string
			dst         **float64
			scale       float64
		}{
			{"ifHCInOctets", "in_bps", &m.InBPS, 1},
			{"ifHCOutOctets", "out_bps", &m.OutBPS, 1},
			{"ifInErrors", "in_errors_per_s", &m.InErrors, 1.0 / 8},
			{"ifOutErrors", "out_errors_per_s", &m.OutErrors, 1.0 / 8},
			{"ifInDiscards", "in_discards_per_s", &m.InDiscards, 1.0 / 8},
			{"ifOutDiscards", "out_discards_per_s", &m.OutDiscards, 1.0 / 8},
		}
		have, unverified := 0, false
		for _, f := range fields {
			samples := get(f.name)
			if len(samples) == 0 {
				m.Reasons[f.field] = "no_samples"
				continue
			}
			d := ComputeDirection(samples, Evidence{Segment: segment, Confirmed: confirmed}, rules, now, now)
			if d.BPS == nil {
				m.Reasons[f.field] = directionReason(d)
				continue
			}
			v := *d.BPS * f.scale
			*f.dst = &v
			have++
			if d.Continuity != "confirmed" {
				unverified = true
			}
		}
		switch {
		case have == len(fields):
			m.Validity = "valid"
		case have > 0:
			m.Validity = "partial"
		case m.Reasons["status"] == "stale":
			m.Validity = "stale"
		}
		if have > 0 {
			m.Continuity = "confirmed"
			if unverified {
				m.Continuity = "unverified"
			}
		}
		if len(m.Reasons) == 0 {
			m.Reasons = nil
		}
		out[sub.Key] = m
	}
	return out
}

// valueAtOrBefore is the newest sample at or before at (within maxAge when > 0).
func valueAtOrBefore(s []Sample, at time.Time, maxAge time.Duration) (float64, bool) {
	i := sort.Search(len(s), func(i int) bool { return s[i].At.After(at) })
	if i == 0 {
		return 0, false
	}
	if maxAge > 0 && at.Sub(s[i-1].At) > maxAge {
		return 0, false
	}
	return s[i-1].V, true
}

func formatFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// directionReason names why a direction has no current value: the kind
// of counter break (reset, discontinuity, reboot, gap, invalid) when the
// window has one, otherwise the rate rules' reason.
func directionReason(d Direction) string {
	if d.Reason == "counter_break_in_window" || d.Reason == "" {
		// The continuity key is ifCounterDiscontinuityTime: a key change
		// (counter.Reboot) is a counter discontinuity of this port.
		for _, k := range [][2]string{{"reboot", "discontinuity"}, {"reset", "reset"}, {"undetermined", "reset"}, {"gap", "gap"}, {"invalid", "invalid"}, {"duplicate", "invalid"}} {
			if d.Steps[k[0]] > 0 {
				return k[1]
			}
		}
	}
	if d.Reason != "" {
		return d.Reason
	}
	return "insufficient_samples"
}
