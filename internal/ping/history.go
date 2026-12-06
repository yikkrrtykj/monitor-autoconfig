package ping

import (
	"context"
	"encoding/csv"
	"errors"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// History bounds (V1 bigscreen/ping/model.js: maxCompared 4, maxRaw
// 3600 s, maxHistory 7 d, 240 overview buckets).
const (
	MaxCompared    = 4
	MaxRawSpan     = time.Hour
	MaxHistorySpan = 7 * 24 * time.Hour
	HistoryBuckets = 240
	// maxRawSamples bounds one raw read (V1 24 000 expected probes).
	maxRawSamples = 24_000
	// MaxHistoryInFlight bounds concurrent history reads process wide.
	MaxHistoryInFlight = 4
)

// Presets are the fixed history windows.
var Presets = map[string]time.Duration{
	"5m": 5 * time.Minute, "15m": 15 * time.Minute, "30m": 30 * time.Minute,
	"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour,
}

// RangeReader is the Prometheus access of history reads: server-built
// selectors only (no PromQL reaches a client).
type RangeReader interface {
	QueryRawSamples(ctx context.Context, promql string, at time.Time) ([]prom.RawSeries, error)
	QueryRange(ctx context.Context, promql string, start, end time.Time, step time.Duration) ([]prom.RawSeries, error)
}

// HistoryRequest is a validated history request.
type HistoryRequest struct {
	Keys       []string
	Start, End time.Time
}

// ParseHistory validates keys and a preset or a bounded custom range.
func ParseHistory(keys []string, preset, start, end string, now time.Time) (HistoryRequest, error) {
	bad := func(m string) (HistoryRequest, error) { return HistoryRequest{}, apperr.New(apperr.CodeBadRequest, m) }
	if len(keys) == 0 || len(keys) > MaxCompared {
		return bad("between 1 and 4 targets")
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if k == "" || len(k) > 128 || seen[k] {
			return bad("invalid or repeated target")
		}
		seen[k] = true
	}
	r := HistoryRequest{Keys: keys}
	switch {
	case preset != "" && start == "" && end == "":
		d, ok := Presets[preset]
		if !ok {
			return bad("unknown range")
		}
		r.End = now.Truncate(time.Second)
		r.Start = r.End.Add(-d)
	case preset == "" && start != "" && end != "":
		s, err1 := time.Parse(time.RFC3339, start)
		e, err2 := time.Parse(time.RFC3339, end)
		if err1 != nil || err2 != nil {
			return bad("start and end must be RFC 3339")
		}
		r.Start, r.End = s.UTC().Truncate(time.Second), e.UTC().Truncate(time.Second)
		if !r.End.After(r.Start) || r.End.After(now.Add(time.Minute)) || r.End.Sub(r.Start) > MaxHistorySpan || now.Sub(r.Start) > MaxHistorySpan+time.Hour {
			return bad("range must be ordered, not in the future and at most 7 d within the last 7 d")
		}
	default:
		return bad("give a range or start and end")
	}
	return r, nil
}

// Stats summarise one segment. Percentiles come only from raw samples;
// an aggregated read reports them as null with PercentileSource
// "unavailable" (never interpolated from bucket aggregates).
type Stats struct {
	Probes           int      `json:"probes"`
	Failures         int      `json:"failures"`
	ScrapeFailures   int      `json:"scrape_failures"`
	Loss             *float64 `json:"loss"`
	RTTSamples       int      `json:"rtt_samples"`
	RTTMinMs         *float64 `json:"rtt_min_ms"`
	RTTMaxMs         *float64 `json:"rtt_max_ms"`
	RTTAvgMs         *float64 `json:"rtt_avg_ms"`
	RTTP50Ms         *float64 `json:"rtt_p50_ms"`
	RTTP95Ms         *float64 `json:"rtt_p95_ms"`
	RTTP99Ms         *float64 `json:"rtt_p99_ms"`
	PercentileSource string   `json:"percentile_source"`
}

// RawPoint is one probe.
type RawPoint struct {
	At    string   `json:"at"`
	Valid bool     `json:"valid"`
	OK    bool     `json:"ok"`
	RTTms *float64 `json:"rtt_ms"`
}

// Bucket is one downsampled interval: min, max, count, failures and the
// sample-weighted mean (sum / count), never a mean of means.
type Bucket struct {
	From           string   `json:"from"`
	To             string   `json:"to"`
	Probes         int      `json:"probes"`
	Failures       int      `json:"failures"`
	ScrapeFailures int      `json:"scrape_failures"`
	RTTSamples     int      `json:"rtt_samples"`
	RTTMinMs       *float64 `json:"rtt_min_ms"`
	RTTMaxMs       *float64 `json:"rtt_max_ms"`
	RTTAvgMs       *float64 `json:"rtt_avg_ms"`
	rttSum         float64
}

// HistorySegment is the history of one probed address: for a custom DNS
// target one resolution generation (never merged with another).
type HistorySegment struct {
	Generation int64      `json:"generation"`
	Address    string     `json:"address"`
	From       string     `json:"from"`
	To         string     `json:"to"`
	Mode       string     `json:"mode"` // raw | aggregate
	StepSecond int        `json:"step_seconds,omitempty"`
	Stats      Stats      `json:"stats"`
	Points     []RawPoint `json:"points,omitempty"`
	Buckets    []Bucket   `json:"buckets,omitempty"`
}

// HistorySeries is the history of one compared target.
type HistorySeries struct {
	Key      string           `json:"key"`
	Name     string           `json:"name"`
	Job      string           `json:"job"`
	Group    string           `json:"group"`
	Segments []HistorySegment `json:"segments"`
}

// HistoryResult is a whole history read.
type HistoryResult struct {
	Start  string          `json:"start"`
	End    string          `json:"end"`
	Series []HistorySeries `json:"series"`
}

// Window is one address window of a target (a generation for custom DNS).
type Window struct {
	Generation int64
	Address    string
	From, To   time.Time
}

// WindowSource lists the resolution windows of a custom target.
type WindowSource interface {
	Windows(ctx context.Context, ws, id string, from, to time.Time) ([]Segment, error)
}

// History reads the history of targets of a published view.
type Historian struct {
	Reader  RangeReader
	Windows WindowSource
	Timeout time.Duration
	sem     chan struct{}
}

// NewHistorian returns a historian with its global concurrency bound.
func NewHistorian(r RangeReader, w WindowSource) *Historian {
	return &Historian{Reader: r, Windows: w, Timeout: 5 * time.Second, sem: make(chan struct{}, MaxHistoryInFlight)}
}

func quoteSet(vals []string) string {
	return strconv.Quote(strings.Join(vals, "|"))
}

// matcher builds the label matcher of one target address (values are
// validated: catalogue job, canonical IPv4, UUID custom id).
func matcher(t Target, addr string) (string, error) {
	j, ok := JobByName(t.Job)
	if !ok {
		return "", errors.New("unknown job")
	}
	if _, err := ParseIPv4(addr); err != nil {
		return "", err
	}
	m := "job=" + strconv.Quote(j.Name) + "," + j.AddrLabel + "=" + strconv.Quote(addr)
	if t.CustomID != "" {
		if !ValidCustomID(t.CustomID) {
			return "", errors.New("invalid custom id")
		}
		m += ",custom_id=" + strconv.Quote(t.CustomID)
	}
	return m, nil
}

// Read resolves the windows of every target and reads each window.
func (h *Historian) Read(ctx context.Context, ws string, v *View, req HistoryRequest, interval func(job string) time.Duration) (HistoryResult, error) {
	select {
	case h.sem <- struct{}{}:
		defer func() { <-h.sem }()
	default:
		return HistoryResult{}, apperr.New(apperr.CodeRateLimited, "too many history reads")
	}
	ctx, cancel := context.WithTimeout(ctx, h.Timeout)
	defer cancel()
	out := HistoryResult{Start: timefmt.Format(req.Start), End: timefmt.Format(req.End)}
	for _, k := range req.Keys {
		t, ok := v.Target(k)
		if !ok {
			return out, apperr.New(apperr.CodeNotFound, "ping target not found")
		}
		if t.Scope != "ok" {
			return out, apperr.New(apperr.CodeConflict, "target is not attributable to this workspace")
		}
		wins := []Window{{Address: t.Address, From: req.Start, To: req.End}}
		if t.CustomID != "" && t.Generation > 0 && h.Windows != nil {
			segs, err := h.Windows.Windows(ctx, ws, t.CustomID, req.Start, req.End)
			if err != nil {
				return out, apperr.New(apperr.CodeUnavailable, "resolution history unavailable")
			}
			wins = wins[:0]
			for _, s := range segs {
				from, to := s.Bounds()
				if to.IsZero() || to.After(req.End) {
					to = req.End
				}
				if from.Before(req.Start) {
					from = req.Start
				}
				if to.After(from) {
					wins = append(wins, Window{Generation: s.Generation, Address: s.IP, From: from, To: to})
				}
			}
		}
		hs := HistorySeries{Key: t.Key, Name: t.Name, Job: t.Job, Group: t.Group, Segments: []HistorySegment{}}
		for _, w := range wins {
			seg, err := h.segment(ctx, t.Target, w, interval(t.Job))
			if err != nil {
				return out, err
			}
			hs.Segments = append(hs.Segments, seg)
		}
		out.Series = append(out.Series, hs)
	}
	return out, nil
}

func queryErr(err error, ctx context.Context) error {
	var qe *prom.QueryError
	if errors.As(err, &qe) {
		if qe.Kind == "too_large" || qe.Kind == "too_many_series" {
			return apperr.New(apperr.CodeBadRequest, "history too large: shorten the range")
		}
		return apperr.New(apperr.CodeUnavailable, "history source "+qe.Kind)
	}
	if ctx.Err() != nil {
		return apperr.New(apperr.CodeUnavailable, "history source timeout")
	}
	return apperr.New(apperr.CodeUnavailable, "history source unavailable")
}

func (h *Historian) segment(ctx context.Context, t Target, w Window, interval time.Duration) (HistorySegment, error) {
	seg := HistorySegment{Generation: w.Generation, Address: w.Address, From: timefmt.Format(w.From), To: timefmt.Format(w.To)}
	m, err := matcher(t, w.Address)
	if err != nil {
		return seg, apperr.New(apperr.CodeBadRequest, "invalid target")
	}
	span := w.To.Sub(w.From)
	if span <= MaxRawSpan {
		if interval <= 0 {
			interval = time.Second
		}
		if int(span/interval)*3 > maxRawSamples*3 {
			return seg, apperr.New(apperr.CodeBadRequest, "history too large: shorten the range")
		}
		secs := int(math.Ceil(span.Seconds()))
		q := `{__name__=~"up|probe_success|probe_icmp_duration_seconds",` + m + `,phase=~"rtt|"}[` + strconv.Itoa(secs) + `s]`
		raw, err := h.Reader.QueryRawSamples(ctx, q, w.To)
		if err != nil {
			return seg, queryErr(err, ctx)
		}
		seg.Mode = "raw"
		seg.Points, seg.Stats = rawStats(raw, w.From, w.To)
		return seg, nil
	}
	step := time.Duration(math.Ceil(span.Seconds()/HistoryBuckets)) * time.Second
	seg.Mode, seg.StepSecond = "aggregate", int(step/time.Second)
	b, err := h.aggregate(ctx, m, w, step, interval)
	if err != nil {
		return seg, err
	}
	seg.Buckets, seg.Stats = b, bucketStats(b)
	return seg, nil
}

// rawStats aligns up / probe_success / rtt per scrape (B2 rule: a probe
// counts only with up == 1 and a 0/1 probe at the same timestamp; RTT only
// for a successful probe) within (from, to].
func rawStats(raw []prom.RawSeries, from, to time.Time) ([]RawPoint, Stats) {
	type acc struct {
		up, ok, rtt       float64
		hasUp, hasP, hasR bool
	}
	byT := map[int64]*acc{}
	get := func(ms int64) *acc {
		a := byT[ms]
		if a == nil {
			a = &acc{}
			byT[ms] = a
		}
		return a
	}
	for _, s := range raw {
		name := s.Labels["__name__"]
		if name == "probe_icmp_duration_seconds" && s.Labels["phase"] != "rtt" {
			continue
		}
		for _, p := range s.Samples {
			ms := int64(p.T*1000 + 0.5)
			at := time.UnixMilli(ms)
			if !at.After(from) || at.After(to) {
				continue
			}
			a := get(ms)
			switch name {
			case "up":
				a.up, a.hasUp = p.V, true
			case "probe_success":
				a.ok, a.hasP = p.V, true
			case "probe_icmp_duration_seconds":
				a.rtt, a.hasR = p.V, true
			}
		}
	}
	keys := make([]int64, 0, len(byT))
	for k, a := range byT {
		if a.hasUp {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	var st Stats
	var rtts []float64
	pts := make([]RawPoint, 0, len(keys))
	for _, k := range keys {
		a := byT[k]
		p := RawPoint{At: timefmt.Format(time.UnixMilli(k).UTC())}
		if a.up == 1 && a.hasP && (a.ok == 0 || a.ok == 1) {
			p.Valid, p.OK = true, a.ok == 1
			st.Probes++
			if !p.OK {
				st.Failures++
			} else if a.hasR && a.rtt > 0 && !math.IsInf(a.rtt, 0) && !math.IsNaN(a.rtt) {
				ms := a.rtt * 1000
				p.RTTms = &ms
				rtts = append(rtts, ms)
			}
		} else {
			st.ScrapeFailures++
		}
		pts = append(pts, p)
	}
	finishStats(&st, rtts)
	return pts, st
}

func fptr(v float64) *float64 { return &v }

func percentile(sorted []float64, q float64) float64 {
	// nearest-rank on raw samples
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	return sorted[i]
}

func finishStats(st *Stats, rtts []float64) {
	if st.Probes > 0 {
		st.Loss = fptr(float64(st.Failures) / float64(st.Probes))
	}
	st.RTTSamples = len(rtts)
	st.PercentileSource = "raw"
	if len(rtts) == 0 {
		return
	}
	sort.Float64s(rtts)
	sum := 0.0
	for _, v := range rtts {
		sum += v
	}
	st.RTTMinMs, st.RTTMaxMs, st.RTTAvgMs = fptr(rtts[0]), fptr(rtts[len(rtts)-1]), fptr(sum/float64(len(rtts)))
	st.RTTP50Ms, st.RTTP95Ms, st.RTTP99Ms = fptr(percentile(rtts, 0.5)), fptr(percentile(rtts, 0.95)), fptr(percentile(rtts, 0.99))
}

// aggregate reads per-bucket count / failures / scrape failures and the
// RTT min / max / sum / count of successful probes. Buckets are anchored
// at the window end; the first bucket never reaches before the window.
func (h *Historian) aggregate(ctx context.Context, m string, w Window, step, interval time.Duration) ([]Bucket, error) {
	s := strconv.Itoa(int(step / time.Second))
	// Blackbox ICMP emits rtt = 0 for a failed probe, so the sum and the
	// maximum over the raw range are exact for successful probes and the
	// number of RTT samples is the number of successful probes. Only the
	// minimum needs the failures (0) excluded: a subquery at half the
	// probe interval (never coarser than the probes, so no probe is
	// skipped without scrape jitter).
	res := max(interval/2, time.Second)
	rttSel := `probe_icmp_duration_seconds{` + m + `,phase="rtt"}`
	fields := map[string]string{
		"count":   `count_over_time(probe_success{` + m + `}[` + s + `s])`,
		"ok":      `sum_over_time(probe_success{` + m + `}[` + s + `s])`,
		"up":      `count_over_time(up{` + m + `}[` + s + `s])`,
		"up_ok":   `sum_over_time(up{` + m + `}[` + s + `s])`,
		"rtt_sum": `sum_over_time(` + rttSel + `[` + s + `s])`,
		"rtt_max": `max_over_time(` + rttSel + `[` + s + `s])`,
		"rtt_min": `min_over_time((` + rttSel + ` > 0)[` + s + `s:` + strconv.Itoa(int(res/time.Millisecond)) + `ms])`,
	}
	n := int(w.To.Sub(w.From) / step)
	first := w.To.Add(-time.Duration(n) * step)
	vals := map[string]map[int64]float64{}
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		rs, err := h.Reader.QueryRange(ctx, fields[name], first.Add(step), w.To, step)
		if err != nil {
			return nil, queryErr(err, ctx)
		}
		if len(rs) > 1 {
			return nil, apperr.New(apperr.CodeConflict, "ambiguous series for target")
		}
		vals[name] = map[int64]float64{}
		for _, r := range rs {
			for _, p := range r.Samples {
				vals[name][int64(p.T*1000+0.5)] = p.V
			}
		}
	}
	var out []Bucket
	for to := first.Add(step); !to.After(w.To); to = to.Add(step) {
		from := to.Add(-step)
		ms := to.UnixMilli()
		b := Bucket{From: timefmt.Format(from), To: timefmt.Format(to)}
		cnt, ok := vals["count"][ms], vals["ok"][ms]
		b.Probes, b.Failures = int(cnt), int(cnt-ok)
		b.ScrapeFailures = int(vals["up"][ms] - vals["up_ok"][ms])
		if nr := ok; nr > 0 && vals["rtt_max"][ms] > 0 {
			b.RTTSamples, b.rttSum = int(nr), vals["rtt_sum"][ms]*1000
			b.RTTMaxMs = fptr(vals["rtt_max"][ms] * 1000)
			if v, has := vals["rtt_min"][ms]; has {
				b.RTTMinMs = fptr(v * 1000)
			}
			b.RTTAvgMs = fptr(b.rttSum / nr)
		}
		out = append(out, b)
	}
	return out, nil
}

func bucketStats(bs []Bucket) Stats {
	st := Stats{PercentileSource: "unavailable"}
	sum := 0.0
	for _, b := range bs {
		st.Probes += b.Probes
		st.Failures += b.Failures
		st.ScrapeFailures += b.ScrapeFailures
		if b.RTTSamples > 0 {
			st.RTTSamples += b.RTTSamples
			sum += b.rttSum
			if b.RTTMinMs != nil && (st.RTTMinMs == nil || *b.RTTMinMs < *st.RTTMinMs) {
				st.RTTMinMs = fptr(*b.RTTMinMs)
			}
			if st.RTTMaxMs == nil || *b.RTTMaxMs > *st.RTTMaxMs {
				st.RTTMaxMs = fptr(*b.RTTMaxMs)
			}
		}
	}
	if st.Probes > 0 {
		st.Loss = fptr(float64(st.Failures) / float64(st.Probes))
	}
	if st.RTTSamples > 0 {
		st.RTTAvgMs = fptr(sum / float64(st.RTTSamples))
	}
	return st
}

// csvSafe neutralises spreadsheet formulas (CSV injection).
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func num(p *float64) string {
	if p == nil {
		return ""
	}
	return strconv.FormatFloat(*p, 'f', 3, 64)
}

// WriteCSV streams the result, one row per raw point or bucket.
func WriteCSV(w io.Writer, r HistoryResult) error {
	cw := csv.NewWriter(w)
	if err := cw.Write([]string{"target_key", "name", "job", "generation", "address", "mode", "from", "to", "valid", "ok",
		"probes", "failures", "scrape_failures", "rtt_samples", "rtt_min_ms", "rtt_avg_ms", "rtt_max_ms"}); err != nil {
		return err
	}
	for _, s := range r.Series {
		for _, g := range s.Segments {
			base := []string{csvSafe(s.Key), csvSafe(s.Name), s.Job, strconv.FormatInt(g.Generation, 10), csvSafe(g.Address), g.Mode}
			for _, p := range g.Points {
				row := append(append([]string{}, base...), p.At, p.At, strconv.FormatBool(p.Valid), strconv.FormatBool(p.OK), "", "", "", "", num(p.RTTms), num(p.RTTms), num(p.RTTms))
				if err := cw.Write(row); err != nil {
					return err
				}
			}
			for _, b := range g.Buckets {
				row := append(append([]string{}, base...), b.From, b.To, "", "", strconv.Itoa(b.Probes), strconv.Itoa(b.Failures),
					strconv.Itoa(b.ScrapeFailures), strconv.Itoa(b.RTTSamples), num(b.RTTMinMs), num(b.RTTAvgMs), num(b.RTTMaxMs))
				if err := cw.Write(row); err != nil {
					return err
				}
			}
			cw.Flush()
			if err := cw.Error(); err != nil {
				return err
			}
		}
	}
	cw.Flush()
	return cw.Error()
}
