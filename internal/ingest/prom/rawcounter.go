package prom

import (
	"math"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/counter"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// CounterSamples pairs the raw counter series of a template (values) with
// the series of their own sample times (timestamp() of the same selector)
// by evaluation instant, and returns one counter.Sample per distinct
// source sample, ordered by sample time (B1-R01). An instant selector
// repeats the newest sample for up to the lookback, so consecutive points
// can carry one sample: treating them as separate polls would invent a
// zero increment across missing polls. Points without a sample time, with
// a non-integral or negative value, or whose sample time is not after the
// previous one are counted as invalid and skipped. epoch is the boot epoch
// the caller established for the whole range ("" when unknown: a decrease
// is then Undetermined, never traffic).
func CounterSamples(values, sampleTimes []Point, epoch string) ([]counter.Sample, int) {
	at := make(map[string]float64, len(sampleTimes))
	for _, p := range sampleTimes {
		at[p.T] = p.V
	}
	var out []counter.Sample
	invalid := 0
	var last time.Time
	for _, p := range values {
		ts, ok := at[p.T]
		v, okv := counter.FromFloat(p.V)
		if !ok || !okv || math.IsNaN(ts) || ts <= 0 {
			invalid++
			continue
		}
		sampleAt := time.UnixMilli(int64(math.Round(ts * 1000))).UTC()
		if eval, err := timefmt.Parse(p.T); err != nil || sampleAt.After(eval) {
			invalid++
			continue
		}
		switch {
		case len(out) > 0 && sampleAt.Equal(last):
			if out[len(out)-1].Value != v {
				invalid++ // one sample time, two values: not one source sample
			}
			continue
		case len(out) > 0 && sampleAt.Before(last):
			invalid++
			continue
		}
		out = append(out, counter.Sample{Value: v, At: sampleAt, Epoch: epoch})
		last = sampleAt
	}
	return out, invalid
}
