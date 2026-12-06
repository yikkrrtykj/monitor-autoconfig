package ping

import (
	"math"
	"sort"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Origins of a target.
const (
	OriginConfigured = "configured"
	OriginInventory  = "inventory"
	OriginCustom     = "custom"
	OriginPlayer     = "player"
)

// Target is one ICMP target of a Workspace.
type Target struct {
	// Key is unique within the Workspace snapshot and stable for the
	// lifetime of the target identity: job|address for infrastructure and
	// player targets; custom:<id>:<generation> for custom targets (a new
	// address or generation is a new key, never a continuation).
	Key      string `json:"key"`
	ID       string `json:"id"`
	Job      string `json:"job"`
	Category string `json:"category"`
	Group    string `json:"group"`
	Name     string `json:"name"`
	Address  string `json:"address"`
	Origin   string `json:"origin"`
	DeviceID string `json:"device_id,omitempty"`
	// Custom targets.
	CustomID    string `json:"custom_id,omitempty"`
	CustomGroup string `json:"custom_group,omitempty"`
	Generation  int64  `json:"generation,omitempty"`
	// NotBefore: samples at or before it belong to another generation.
	NotBefore time.Time `json:"-"`
	// Player targets.
	Team    int    `json:"team,omitempty"`
	Seat    int    `json:"seat,omitempty"`
	Network string `json:"network,omitempty"`
	// Scope: ok, or why the target's series cannot be attributed to this
	// Workspace (held_by_other_workspace).
	Scope string `json:"scope"`
}

// Point is one probe of the realtime trend: RTT in ms for a valid
// successful probe; nil for a failed probe (OK false) or a hole (Valid
// false: failed scrape or missing probe).
type Point struct {
	At    string   `json:"at"`
	Valid bool     `json:"valid"`
	OK    bool     `json:"ok"`
	RTTms *float64 `json:"rtt_ms"`
}

// MaxTrendPoints bounds the realtime trend of one target.
const MaxTrendPoints = 300

// Result is the computed state of one target: the B2 gateway result
// (state, reachability, quality, RTT, loss, coverage, valid samples,
// consecutive failures, sample time) plus the Ping identity.
type Result struct {
	Target
	State               string   `json:"state"`
	Reason              string   `json:"reason,omitempty"`
	Reachability        string   `json:"reachability"`
	ReachabilityReason  string   `json:"reachability_reason,omitempty"`
	Quality             string   `json:"quality"`
	QualityReason       string   `json:"quality_reason,omitempty"`
	RTTms               *float64 `json:"rtt_ms"`
	RTTMeanMs           *float64 `json:"rtt_mean_ms"`
	RTTStddevMs         *float64 `json:"rtt_stddev_ms"`
	RTTSamples          int      `json:"rtt_samples"`
	Loss                *float64 `json:"loss"`
	Coverage            float64  `json:"coverage"`
	ValidSamples        int      `json:"valid_samples"`
	ScrapeFailures      int      `json:"scrape_failures"`
	ConsecutiveFailures int      `json:"consecutive_failures"`
	WindowSeconds       int      `json:"window_seconds"`
	IntervalSeconds     float64  `json:"interval_seconds"`
	SampleAt            *string  `json:"sample_at"`
	// ValidUntil: the result is current trusted health only until this
	// time (newest sample + fresh age, binding validity, DNS TTL).
	ValidUntil   *string `json:"valid_until,omitempty"`
	Source       string  `json:"source"`
	InfraCounted bool    `json:"infra_counted"`
	Trend        []Point `json:"-"`
}

// Input is everything one computation needs.
type Input struct {
	Targets   []Target
	Series    []infra.Series
	FetchErr  map[string]string // job -> classified error
	LossPct   float64
	RTTMs     float64
	Intervals map[string]time.Duration
}

func gatewayTarget(t Target) infra.GatewayTarget {
	j, _ := JobByName(t.Job)
	g := infra.GatewayTarget{ID: t.Key, Name: t.Name, Kind: t.Group, Address: t.Address, Job: t.Job,
		Key: InfraCounted(t.Category), Origin: t.Origin, Scope: t.Scope, AddrLabel: j.AddrLabel, NotBefore: t.NotBefore}
	if t.CustomID != "" {
		g.Match = map[string]string{"custom_id": t.CustomID, "instance": t.CustomID}
	}
	return g
}

// Compute computes every target with the B2 ICMP rules.
func Compute(in Input, now time.Time) []Result {
	gts := make([]infra.GatewayTarget, len(in.Targets))
	for i, t := range in.Targets {
		gts[i] = gatewayTarget(t)
	}
	loss, rtt := in.LossPct, in.RTTMs
	gr := infra.ComputeGateways(gts, in.Series, in.FetchErr, infra.ICMPQuality{LossPct: &loss, RTTMs: &rtt}, in.Intervals, now)
	idx := indexSeries(in.Series)
	out := make([]Result, len(gr))
	for i, g := range gr {
		t := in.Targets[i]
		r := Result{Target: t, State: g.State, Reason: g.Reason, Reachability: g.Reachability, ReachabilityReason: g.ReachabilityReason,
			Quality: g.Quality, QualityReason: g.QualityReason, RTTms: g.RTTms, RTTMeanMs: g.RTTMeanMs, RTTStddevMs: g.RTTStddevMs,
			RTTSamples: g.RTTSamples, Loss: g.Loss, Coverage: g.Coverage, ValidSamples: g.ValidSamples, ScrapeFailures: g.ScrapeFailures,
			ConsecutiveFailures: g.ConsecutiveFailures, WindowSeconds: g.WindowSeconds, IntervalSeconds: g.IntervalSeconds,
			SampleAt: g.SampleAt, Source: g.Source, InfraCounted: InfraCounted(t.Category)}
		if t.Scope == "ok" || t.Scope == "" {
			r.Trend = trend(idx, gts[i], now)
		}
		out[i] = r
	}
	SortTargets(out)
	return out
}

type seriesIndex map[string][]infra.Series

func indexSeries(all []infra.Series) seriesIndex {
	idx := seriesIndex{}
	for _, s := range all {
		for _, label := range []string{"target_ip", "instance"} {
			if v := s.Labels[label]; v != "" {
				k := s.Labels["job"] + "|" + label + "|" + v
				idx[k] = append(idx[k], s)
			}
		}
	}
	return idx
}

func (idx seriesIndex) one(g infra.GatewayTarget, label, metric string) ([]infra.Sample, bool) {
	var found []infra.Sample
	n := 0
	for _, s := range idx[g.Job+"|"+label+"|"+g.Address] {
		if s.Labels["__name__"] != metric {
			continue
		}
		if metric == "probe_icmp_duration_seconds" && s.Labels["phase"] != "rtt" {
			continue
		}
		ok := true
		for k, v := range g.Match {
			if s.Labels[k] != v {
				ok = false
			}
		}
		if ok {
			found, n = s.Samples, n+1
		}
	}
	return found, n == 1
}

// trend lists the probes of the loss window in time order, with the same
// validity rule as the computation (up == 1 and a 0/1 probe at the same
// scrape). Duplicate series yield no trend.
func trend(idx seriesIndex, g infra.GatewayTarget, now time.Time) []Point {
	label := g.AddrLabel
	if label == "" {
		label = "target_ip"
	}
	ups, ok1 := idx.one(g, label, "up")
	ps, ok2 := idx.one(g, label, "probe_success")
	rs, _ := idx.one(g, label, "probe_icmp_duration_seconds")
	if !ok1 || !ok2 {
		return nil
	}
	from := now.Add(-infra.LossWindow(g.Job))
	if g.NotBefore.After(from) {
		from = g.NotBefore
	}
	at := func(s []infra.Sample, t time.Time) (float64, bool) {
		i := sort.Search(len(s), func(i int) bool { return !s[i].At.Before(t) })
		if i < len(s) && s[i].At.Equal(t) {
			return s[i].V, true
		}
		return 0, false
	}
	var out []Point
	for _, u := range ups {
		if !u.At.After(from) || u.At.After(now) {
			continue
		}
		p := Point{At: timefmt.Format(u.At)}
		if v, ok := at(ps, u.At); u.V == 1 && ok && (v == 0 || v == 1) {
			p.Valid, p.OK = true, v == 1
			if p.OK {
				if x, ok := at(rs, u.At); ok && x >= 0 && !math.IsInf(x, 0) && !math.IsNaN(x) {
					ms := x * 1000
					p.RTTms = &ms
				}
			}
		}
		out = append(out, p)
	}
	if len(out) > MaxTrendPoints {
		out = out[len(out)-MaxTrendPoints:]
	}
	return out
}

// GroupSummary counts the targets of one group by state.
type GroupSummary struct {
	Group        string `json:"group"`
	Total        int    `json:"total"`
	Up           int    `json:"up"`
	Degraded     int    `json:"degraded"`
	Down         int    `json:"down"`
	Unknown      int    `json:"unknown"`
	Stale        int    `json:"stale"`
	InfraCounted bool   `json:"infra_counted"`
}

// Anomaly is one target that is not plainly up.
type Anomaly struct {
	Key    string `json:"key"`
	Group  string `json:"group"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// Summarize counts groups in wall order and lists anomalies (down first,
// then degraded, stale, unknown; V1 order inside).
func Summarize(rs []Result) ([]GroupSummary, []Anomaly) {
	byGroup := map[string]*GroupSummary{}
	for _, r := range rs {
		g := byGroup[r.Group]
		if g == nil {
			g = &GroupSummary{Group: r.Group, InfraCounted: r.InfraCounted}
			byGroup[r.Group] = g
		}
		g.Total++
		switch r.State {
		case "up":
			g.Up++
		case "degraded":
			g.Degraded++
		case "down":
			g.Down++
		case "stale":
			g.Stale++
		default:
			g.Unknown++
		}
	}
	groups := make([]GroupSummary, 0, len(byGroup))
	for _, g := range byGroup {
		groups = append(groups, *g)
	}
	sort.Slice(groups, func(i, j int) bool { return GroupRank(groups[i].Group) < GroupRank(groups[j].Group) })
	rank := map[string]int{"down": 0, "degraded": 1, "stale": 2, "unknown": 3}
	var an []Anomaly
	for _, r := range rs {
		if r.State == "up" {
			continue
		}
		an = append(an, Anomaly{Key: r.Key, Group: r.Group, Name: r.Name, State: r.State, Reason: r.Reason})
	}
	sort.SliceStable(an, func(i, j int) bool { return rank[an[i].State] < rank[an[j].State] })
	return groups, an
}

// StateExpired marks a Ping result consumed after its ValidUntil
// (B3-R2-4): it is never current trusted health, whatever its last state.
const StateExpired = "expired"

// Expired reports whether the result is past its validity at now.
func (r Result) Expired(now time.Time) bool {
	if r.ValidUntil == nil {
		return false
	}
	vu, err := timefmt.Parse(*r.ValidUntil)
	return err != nil || !vu.After(now)
}

// ExpireResults returns the results of a Ping view consumed at now with
// every result past its own validity, or all of them when the view itself
// is past its validity, marked StateExpired (a copy; the published view is
// immutable).
func ExpireResults(results []Result, viewValidUntil, now time.Time) []Result {
	out := make([]Result, len(results))
	all := !viewValidUntil.After(now)
	for i, r := range results {
		if all || r.Expired(now) {
			r.State = StateExpired
		}
		out[i] = r
	}
	return out
}
