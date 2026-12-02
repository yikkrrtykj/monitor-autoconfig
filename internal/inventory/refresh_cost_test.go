package inventory_test

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// TestRefreshWriteCost measures (B1-R03) the cost of recording an
// unchanged observation of a 48-port switch: a full same-content intake
// write (what keeping the live time correct costs without the low-write
// path) against a low-write refresh. Bytes are the process's write(2)
// count (/proc/self/io wchar: WAL appends, checkpoint-independent).
// Enable with MONITOR_V2_B1_PERF=1.
func TestRefreshWriteCost(t *testing.T) {
	if os.Getenv("MONITOR_V2_B1_PERF") != "1" {
		t.Skip("set MONITOR_V2_B1_PERF=1")
	}
	const n = 500
	var itfs []identity.Interface
	for i := 1; i <= 48; i++ {
		itfs = append(itfs, itf(i, fmt.Sprintf("Gi1/0/%d", i), 6))
	}
	obs := func(minute int) identity.Observation {
		return core(minute, "192.0.2.80", "SER0000080", "core-80", itfs...)
	}
	full := func(repo *inventory.Repository, base inventory.IngestResult, i int) error {
		_, err := repo.IngestWith(ctx, "ws-a", obs(i), inventory.IngestMeta{Quality: "complete", ContentFingerprint: "fp-1", RequireActive: true})
		return err
	}
	refresh := func(repo *inventory.Repository, base inventory.IngestResult, i int) error {
		out, err := repo.RefreshObservation(ctx, "ws-a", refreshReq(obs(0), base.Decision.DeviceID, base.ObservationSeq, "fp-1", i))
		if err == nil && out.Status != inventory.RefreshApplied {
			err = fmt.Errorf("refresh %d: %+v", i, out)
		}
		return err
	}
	runCost(t, "full same-content intake", n, obs, full)
	runCost(t, "low-write refresh", n, obs, refresh)
}

func commits(c, _ int64) int64 { return c }

func wchar(t *testing.T) int64 {
	raw, err := os.ReadFile("/proc/self/io")
	if err != nil {
		t.Skip("no /proc/self/io")
	}
	for _, l := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(l, "wchar: "); ok {
			n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n
		}
	}
	t.Skip("no wchar")
	return 0
}

func runCost(t *testing.T, name string, n int, obs func(int) identity.Observation,
	op func(*inventory.Repository, inventory.IngestResult, int) error) {
	repo, s := setup(t)
	base := ingestFP(t, repo, "ws-a", obs(0), "fp-1")
	var lat []time.Duration
	w0, c0 := wchar(t), commits(s.WriteCounts())
	start := time.Now()
	for i := 1; i <= n; i++ {
		st := time.Now()
		if err := op(repo, base, i); err != nil {
			t.Fatal(err)
		}
		lat = append(lat, time.Since(st))
	}
	wall := time.Since(start)
	w1, c1 := wchar(t), commits(s.WriteCounts())
	sort.Slice(lat, func(a, b int) bool { return lat[a] < lat[b] })
	var rows int64
	_ = s.Reader().QueryRow(`SELECT count(*) FROM device_observations`).Scan(&rows)
	size := fileSize(s.Path()) + fileSize(s.Path()+"-wal")
	lv := liveOf(t, repo, "ws-a", base.Decision.DeviceID)
	t.Logf("B1-R03 write cost %-24s n=%d bytes/op=%d commits=%d observation_rows=%d db+wal=%dKB p50=%s p99=%s ops/s=%.0f live_last_success=%s",
		name, n, (w1-w0)/int64(n), c1-c0, rows, size/1024, lat[n/2].Round(time.Microsecond), lat[n*99/100].Round(time.Microsecond),
		float64(n)/wall.Seconds(), lv.LastSuccessAt)
}

func fileSize(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.Size()
}
