package infra

import (
	"math"
	"sort"
	"time"
)

// Gateway ICMP (B1 icmp_* templates, V1 Blackbox jobs with module icmp,
// address in target_ip). Over a 60 s window ending at the refresh:
//   - a valid sample is a probe_success sample whose scrape (up) at the
//     same timestamp was 1; a failed scrape is not a failed probe and
//     never counts as loss;
//   - loss = failed probes / valid samples (nil below MinValidSamples);
//   - RTT = probe_icmp_duration_seconds{phase="rtt"} of successful
//     probes: last, mean and population standard deviation;
//   - state: up (newest valid probe succeeded), lossy (newest failed,
//     fewer than DownConsecutive in a row), down (DownConsecutive or
//     more newest probes failed), stale (newest valid sample older than
//     GatewayFreshAge), unknown (no valid sample).
//
// An ISP gateway that answers does not prove the public route works.
const (
	GatewayWindow    = 60 * time.Second
	GatewayFreshAge  = 15 * time.Second
	MinValidSamples  = 3
	DownConsecutive  = 3
	gatewayChunkSize = 200
)

var gatewayMetrics = []string{"probe_success", "probe_icmp_duration_seconds", "up"}

// GatewayTarget is one ICMP target of the projection.
type GatewayTarget struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Address string `json:"address"`
	Job     string `json:"job"`
	Key     bool   `json:"key"`
	// Origin: configured or isp_inventory (the gateway of a discovered
	// WAN line, V1 ISP_TARGETS_FILE).
	Origin string `json:"origin"`
}

// GatewayTargets returns the configured targets plus the gateways of the
// given WAN lines not already configured as isp_gateway.
func GatewayTargets(cfg []Gateway, lines []Line) []GatewayTarget {
	var out []GatewayTarget
	seen := map[string]bool{}
	for _, g := range cfg {
		out = append(out, GatewayTarget{ID: g.ID, Name: g.Name, Kind: g.Kind, Address: g.Address, Job: g.Job, Key: g.Key, Origin: "configured"})
		seen[g.Job+"|"+g.Address] = true
	}
	for _, l := range lines {
		job := gatewayJobs["isp_gateway"]
		if l.Gateway == "" || !l.Counted() || seen[job+"|"+l.Gateway] || len(out) >= MaxGateways {
			continue
		}
		seen[job+"|"+l.Gateway] = true
		out = append(out, GatewayTarget{ID: "isp-gw:" + l.Gateway, Name: l.Name, Kind: "isp_gateway", Address: l.Gateway, Job: job, Key: true, Origin: "isp_inventory"})
	}
	return out
}

// GatewayQueries groups targets by job and chunks addresses so a request
// stays bounded.
func GatewayQueries(ts []GatewayTarget) []Query {
	byJob := map[string][]string{}
	for _, t := range ts {
		byJob[t.Job] = append(byJob[t.Job], t.Address)
	}
	jobs := make([]string, 0, len(byJob))
	for j := range byJob {
		jobs = append(jobs, j)
	}
	sort.Strings(jobs)
	var out []Query
	for _, j := range jobs {
		addrs := byJob[j]
		sort.Strings(addrs)
		for i := 0; i < len(addrs); i += gatewayChunkSize {
			k := i + gatewayChunkSize
			if k > len(addrs) {
				k = len(addrs)
			}
			sel, err := selector(gatewayMetrics, j, [][3]string{inSet("target_ip", addrs[i:k], false), inSet("phase", []string{"", "rtt"}, false)}, GatewayWindow)
			if err == nil {
				out = append(out, Query{Domain: "gateway", PromQL: sel})
			}
		}
	}
	return out
}

// GatewayResult is the ICMP quality of one target.
type GatewayResult struct {
	GatewayTarget
	State          string   `json:"state"` // up, lossy, down, stale, unknown
	Reason         string   `json:"reason,omitempty"`
	RTTms          *float64 `json:"rtt_ms"`
	RTTMeanMs      *float64 `json:"rtt_mean_ms"`
	RTTStddevMs    *float64 `json:"rtt_stddev_ms"`
	Loss           *float64 `json:"loss"`
	ValidSamples   int      `json:"valid_samples"`
	ScrapeFailures int      `json:"scrape_failures"`
	WindowSeconds  int      `json:"window_seconds"`
	SampleAt       *string  `json:"sample_at"`
	Source         string   `json:"source"`
}

// ComputeGateways computes every target. fetchErr maps a job to the
// error of its request(s).
func ComputeGateways(ts []GatewayTarget, series []Series, fetchErr map[string]string, now time.Time) []GatewayResult {
	out := make([]GatewayResult, 0, len(ts))
	from := now.Add(-GatewayWindow)
	idx := byTarget(series, "target_ip")
	for _, t := range ts {
		r := GatewayResult{GatewayTarget: t, State: "unknown", WindowSeconds: int(GatewayWindow / time.Second), Source: "blackbox_icmp:" + t.Job}
		if e := fetchErr[t.Job]; e != "" {
			r.Reason = "source_error"
			out = append(out, r)
			continue
		}
		mine := idx[t.Job+"|"+t.Address]
		base := map[string]string{"job": t.Job, "target_ip": t.Address}
		succ := pick(mine, with(base, "__name__", "probe_success"))
		upS := pick(mine, with(base, "__name__", "up"))
		rtt := pick(mine, with(with(base, "__name__", "probe_icmp_duration_seconds"), "phase", "rtt"))
		if len(succ) > 1 || len(upS) > 1 || len(rtt) > 1 {
			r.Reason = "duplicate_series"
			out = append(out, r)
			continue
		}
		var probes []Sample
		ups := samplesOf(upS)
		for _, s := range ups {
			if !s.At.After(from) || s.At.After(now) {
				continue
			}
			if s.V != 1 {
				r.ScrapeFailures++
			}
		}
		for _, s := range samplesOf(succ) {
			if !s.At.After(from) || s.At.After(now) {
				continue
			}
			if u, ok := valueAt(ups, s.At); !ok || u != 1 || (s.V != 0 && s.V != 1) {
				continue
			}
			probes = append(probes, s)
		}
		r.ValidSamples = len(probes)
		if len(probes) == 0 {
			if len(samplesOf(succ)) > 0 {
				r.State, r.Reason = "stale", "no_valid_sample_in_window"
			} else {
				r.Reason = "no_samples"
			}
			out = append(out, r)
			continue
		}
		lastP := probes[len(probes)-1]
		s := stamp(lastP.At)
		r.SampleAt = &s
		failed := 0
		for _, p := range probes {
			if p.V == 0 {
				failed++
			}
		}
		if len(probes) >= MinValidSamples {
			l := float64(failed) / float64(len(probes))
			r.Loss = &l
		}
		var rtts []float64
		rs := samplesOf(rtt)
		for _, p := range probes {
			if p.V != 1 {
				continue
			}
			if v, ok := valueAt(rs, p.At); ok && v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
				rtts = append(rtts, v*1000)
			}
		}
		if n := len(rtts); n > 0 {
			if lastP.V == 1 {
				if v, ok := valueAt(rs, lastP.At); ok {
					ms := v * 1000
					r.RTTms = &ms
				}
			}
			var sum float64
			for _, v := range rtts {
				sum += v
			}
			mean := sum / float64(n)
			var sq float64
			for _, v := range rtts {
				sq += (v - mean) * (v - mean)
			}
			sd := math.Sqrt(sq / float64(n))
			r.RTTMeanMs, r.RTTStddevMs = &mean, &sd
		}
		switch {
		case now.Sub(lastP.At) > GatewayFreshAge:
			r.State, r.Reason = "stale", "newest_probe_too_old"
			r.RTTms = nil
		case lastP.V == 1:
			r.State = "up"
		default:
			run := 0
			for i := len(probes) - 1; i >= 0 && probes[i].V == 0; i-- {
				run++
			}
			if run >= DownConsecutive {
				r.State = "down"
			} else {
				r.State = "lossy"
			}
		}
		out = append(out, r)
	}
	return out
}

// ReachabilityOf returns the ICMP facts of the given jobs by address
// (firewall VIP / unit jobs for HA, remote jobs for tunnels). A lossy
// target still answers: up.
func ReachabilityOf(rs []GatewayResult, jobs ...string) map[string]Reachability {
	out := map[string]Reachability{}
	for _, r := range rs {
		if !inStrings(jobs, r.Job) {
			continue
		}
		st := r.State
		if st == "lossy" {
			st = "up"
		}
		out[r.Address] = Reachability{State: st, SampleAt: r.SampleAt}
	}
	return out
}

func inStrings(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
