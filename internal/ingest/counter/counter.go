// Package counter turns two raw counter samples into an explicitly
// classified increment (B1-5). Prometheus rate() silently treats every
// decrease as a reset; V2 business projections need to know whether an
// increment is real (normal, 32-bit wrap) or must not be computed (reset,
// reboot, gap, undetermined), and must keep the raw value and its own
// sample time apart from any evaluation instant.
package counter

import (
	"math"
	"time"
)

// Kind classifies the step between two samples.
type Kind string

const (
	// Normal: same counter run, value did not decrease.
	Normal Kind = "normal"
	// Wrap: a 32-bit counter decreased inside one known boot epoch and the
	// wrapped increment is plausible (rate within MaxRate).
	Wrap Kind = "wrap"
	// Reset: a 64-bit counter decreased inside one known boot epoch. A
	// Counter64 cannot wrap between polls (2^64 octets at 400 Gb/s takes
	// over 11 years), so the counter was cleared; the increment is unknown.
	Reset Kind = "reset"
	// Reboot: the boot epochs differ; the counter restarted with the agent
	// and the increment across the reboot is unknown.
	Reboot Kind = "reboot"
	// Gap: the samples are further apart than MaxGap; no rate is computed
	// across missing polls (never zero-filled, never interpolated).
	Gap Kind = "gap"
	// Undetermined: a decrease that cannot be attributed (unknown epoch, or
	// an implausible 32-bit wrap); no increment.
	Undetermined Kind = "undetermined"
	// Invalid: out-of-order or duplicate sample times, NaN/negative input.
	Invalid Kind = "invalid"
)

// Sample is one raw counter reading. At is the collection time of the
// value (Prometheus sample timestamp or SNMP response time), never a query
// evaluation instant. Epoch is the agent boot epoch (snmp.EpochTracker);
// empty when unknown.
type Sample struct {
	Value uint64
	At    time.Time
	Epoch string
}

// Rules bound the classification.
type Rules struct {
	// Bits is the counter width: 32 or 64.
	Bits int
	// MaxGap is the largest distance between samples that still yields an
	// increment (typically 2.5 x the poll period).
	MaxGap time.Duration
	// MaxRate is the largest plausible increment per second (for octets,
	// the interface speed / 8). 0 disables the plausibility check for
	// normal steps; a 32-bit wrap always needs it.
	MaxRate float64
}

// Step is the classified step from Prev to Cur. Raw values and their
// sample times are kept; Delta and Rate exist only when HasDelta.
type Step struct {
	Kind     Kind
	Prev     Sample
	Cur      Sample
	HasDelta bool
	Delta    uint64
	// Rate is Delta per second of raw sample time (Cur.At - Prev.At).
	Rate float64
}

// Classify classifies one step.
func Classify(prev, cur Sample, r Rules) Step {
	st := Step{Prev: prev, Cur: cur}
	if (r.Bits != 32 && r.Bits != 64) || !cur.At.After(prev.At) {
		st.Kind = Invalid
		return st
	}
	if r.Bits == 32 && (prev.Value > math.MaxUint32 || cur.Value > math.MaxUint32) {
		st.Kind = Invalid
		return st
	}
	elapsed := cur.At.Sub(prev.At)
	if r.MaxGap > 0 && elapsed > r.MaxGap {
		st.Kind = Gap
		return st
	}
	sameEpoch := prev.Epoch != "" && prev.Epoch == cur.Epoch
	if prev.Epoch != "" && cur.Epoch != "" && prev.Epoch != cur.Epoch {
		st.Kind = Reboot
		return st
	}
	var delta uint64
	switch {
	case cur.Value >= prev.Value:
		delta = cur.Value - prev.Value
		st.Kind = Normal
	case !sameEpoch:
		st.Kind = Undetermined
		return st
	case r.Bits == 64:
		st.Kind = Reset
		return st
	default:
		delta = (math.MaxUint32 - prev.Value) + cur.Value + 1
		if r.MaxRate <= 0 || float64(delta)/elapsed.Seconds() > r.MaxRate {
			st.Kind = Undetermined
			return st
		}
		st.Kind = Wrap
	}
	rate := float64(delta) / elapsed.Seconds()
	if r.MaxRate > 0 && rate > r.MaxRate {
		// More than the link can carry: a reset followed by fast growth or
		// a replaced counter; never report it as traffic.
		st.Kind = Undetermined
		return st
	}
	st.HasDelta, st.Delta, st.Rate = true, delta, rate
	return st
}

// Series classifies consecutive samples (sorted by At). Steps never
// invent values: a missing poll is a Gap step, not a zero.
func Series(samples []Sample, r Rules) []Step {
	if len(samples) < 2 {
		return nil
	}
	out := make([]Step, 0, len(samples)-1)
	for i := 1; i < len(samples); i++ {
		out = append(out, Classify(samples[i-1], samples[i], r))
	}
	return out
}

// FromFloat converts a Prometheus sample value (float64) to a counter
// value. Prometheus stores float64, so a Counter64 above 2^53 has already
// lost precision there; ok is false for NaN, negative or non-integral
// input and for values beyond exact float64 integers.
func FromFloat(v float64) (uint64, bool) {
	if math.IsNaN(v) || v < 0 || v != math.Trunc(v) || v > 1<<53 {
		return 0, false
	}
	return uint64(v), true
}
