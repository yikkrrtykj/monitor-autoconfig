package httpapi

import "testing"

// Route percentiles are bucket upper bounds: never below the true value by
// more than one bucket, never above the observed maximum.
func TestLatencyHistPercentiles(t *testing.T) {
	var h latencyHist
	if a, b, c := h.percentiles(0); a != nil || b != nil || c != nil {
		t.Fatal("no samples must give null percentiles")
	}
	for i := 0; i < 90; i++ {
		h.add(0.8) // bucket <= 1 ms
	}
	for i := 0; i < 9; i++ {
		h.add(40) // bucket <= 50 ms
	}
	h.add(45000) // open bucket
	p50, p95, p99 := h.percentiles(45000)
	if *p50 != 1 || *p95 != 50 || *p99 != 50 {
		t.Fatalf("p50 %v p95 %v p99 %v", *p50, *p95, *p99)
	}
	h.add(45000)
	if _, _, p99 = h.percentiles(45000); *p99 != 45000 {
		t.Fatalf("open bucket must report the maximum, got %v", *p99)
	}
	var small latencyHist
	small.add(3)
	if p50, _, _ := small.percentiles(3); *p50 != 3 {
		t.Fatalf("a bound above the maximum is capped at the maximum, got %v", *p50)
	}
}
