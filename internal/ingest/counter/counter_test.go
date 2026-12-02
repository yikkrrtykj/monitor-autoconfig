package counter

import (
	"math"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func s(v uint64, sec int, epoch string) Sample {
	return Sample{Value: v, At: t0.Add(time.Duration(sec) * time.Second), Epoch: epoch}
}

func TestClassify(t *testing.T) {
	r64 := Rules{Bits: 64, MaxGap: 150 * time.Second, MaxRate: 125e6}
	r32 := Rules{Bits: 32, MaxGap: 150 * time.Second, MaxRate: 125e6}
	cases := []struct {
		name      string
		prev, cur Sample
		r         Rules
		kind      Kind
		delta     uint64
	}{
		{"normal", s(100, 0, "e1"), s(700, 60, "e1"), r64, Normal, 600},
		{"flat", s(100, 0, "e1"), s(100, 60, "e1"), r64, Normal, 0},
		{"normal unknown epoch", s(100, 0, ""), s(700, 60, ""), r64, Normal, 600},
		{"64-bit decrease is reset, not wrap", s(math.MaxUint64-10, 0, "e1"), s(5, 60, "e1"), r64, Reset, 0},
		{"32-bit wrap", s(math.MaxUint32-9, 0, "e1"), s(5, 60, "e1"), r32, Wrap, 15},
		{"32-bit implausible wrap (100 Mb/s link)", s(10, 0, "e1"), s(5, 60, "e1"), Rules{Bits: 32, MaxRate: 12.5e6}, Undetermined, 0},
		{"32-bit wrap needs max rate", s(math.MaxUint32-9, 0, "e1"), s(5, 60, "e1"), Rules{Bits: 32}, Undetermined, 0},
		{"reboot", s(900, 0, "e1"), s(5, 60, "e2"), r64, Reboot, 0},
		{"reboot even when increasing", s(5, 0, "e1"), s(900, 60, "e2"), r64, Reboot, 0},
		{"decrease with unknown epoch", s(900, 0, ""), s(5, 60, ""), r64, Undetermined, 0},
		{"gap", s(100, 0, "e1"), s(700, 600, "e1"), r64, Gap, 0},
		{"out of order", s(100, 60, "e1"), s(700, 0, "e1"), r64, Invalid, 0},
		{"duplicate time", s(100, 0, "e1"), s(700, 0, "e1"), r64, Invalid, 0},
		{"too fast for link", s(0, 0, "e1"), s(1e12, 60, "e1"), r64, Undetermined, 0},
		{"32-bit value out of range", s(1<<33, 0, "e1"), s(1<<33+1, 60, "e1"), r32, Invalid, 0},
		{"bad width", s(1, 0, "e1"), s(2, 60, "e1"), Rules{Bits: 16}, Invalid, 0},
	}
	for _, c := range cases {
		st := Classify(c.prev, c.cur, c.r)
		if st.Kind != c.kind || st.Delta != c.delta || st.HasDelta != (c.kind == Normal || c.kind == Wrap) {
			t.Errorf("%s: got %+v", c.name, st)
		}
		if st.Prev != c.prev || st.Cur != c.cur {
			t.Errorf("%s: raw samples not kept", c.name)
		}
	}
	st := Classify(s(100, 0, "e1"), s(700, 60, "e1"), r64)
	if st.Rate != 10 {
		t.Fatalf("rate uses raw sample time: %v", st.Rate)
	}
}

func TestSeriesNeverFills(t *testing.T) {
	r := Rules{Bits: 64, MaxGap: 90 * time.Second}
	steps := Series([]Sample{s(0, 0, "e"), s(60, 60, "e"), s(600, 600, "e"), s(660, 660, "e")}, r)
	want := []Kind{Normal, Gap, Normal}
	if len(steps) != 3 {
		t.Fatal(steps)
	}
	for i, k := range want {
		if steps[i].Kind != k {
			t.Fatalf("step %d = %s", i, steps[i].Kind)
		}
	}
	if Series([]Sample{s(1, 0, "")}, r) != nil {
		t.Fatal("one sample has no step")
	}
}

func TestFromFloat(t *testing.T) {
	for _, v := range []float64{math.NaN(), -1, 1.5, 1 << 54} {
		if _, ok := FromFloat(v); ok {
			t.Errorf("%v accepted", v)
		}
	}
	if v, ok := FromFloat(12345); !ok || v != 12345 {
		t.Fatal(v)
	}
}
