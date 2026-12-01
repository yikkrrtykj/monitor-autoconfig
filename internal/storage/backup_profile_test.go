package storage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestBackupResourceProfile measures backup resource use (F-04). It is
// opt-in (MONITOR_V2_BACKUP_PROFILE=<MiB list>, e.g. "1,45,200") because it
// builds large databases. Peak RSS is the kernel's VmHWM, reset before each
// backup; the Go heap peak is sampled.
func TestBackupResourceProfile(t *testing.T) {
	spec := os.Getenv("MONITOR_V2_BACKUP_PROFILE")
	if spec == "" {
		t.Skip("set MONITOR_V2_BACKUP_PROFILE to a list of database sizes in MiB")
	}
	limit := int64(256 << 20)
	for _, field := range strings.Split(spec, ",") {
		mib, _ := strconv.Atoi(field)
		dir := t.TempDir()
		keys := keyring(t, filepath.Join(dir, "keys"))
		s := openStore(t, filepath.Join(dir, "live.db"), Options{MaxBackupBytes: limit})
		fillTo(t, s, int64(mib)<<20)
		size := dbSize(t, s)
		runtime.GC()
		resetPeakRSS(t)
		var peakHeap uint64
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			var ms runtime.MemStats
			for {
				runtime.ReadMemStats(&ms)
				peakHeap = max(peakHeap, ms.HeapAlloc)
				select {
				case <-stop:
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
		}()
		start := time.Now()
		_, backupDir, err := s.Backup(context.Background(), filepath.Join(dir, "backups"), keys, time.Now())
		elapsed := time.Since(start)
		close(stop)
		<-done
		hwm := peakRSS(t)
		outcome := "ok"
		if err != nil {
			outcome = err.Error()
		}
		t.Logf("db=%.1f MiB limit=%d MiB peak_rss=%.1f MiB peak_heap=%.1f MiB rss/db=%.2f duration=%v result=%s",
			float64(size)/(1<<20), limit>>20, float64(hwm)/(1<<20), float64(peakHeap)/(1<<20), float64(hwm)/float64(size), elapsed.Round(time.Millisecond), outcome)
		modes := []string{"stream", "deep"}
		if m := os.Getenv("MONITOR_V2_VERIFY_MODES"); m != "" {
			modes = strings.Split(m, ",")
		}
		for _, mode := range modes {
			runtime.GC()
			resetPeakRSS(t)
			start := time.Now()
			_, how, verr := VerifyBackupMode(context.Background(), backupDir, keys, limit, "", mode)
			t.Logf("  verify %-6s db=%.1f MiB peak_rss=%.1f MiB duration=%v verification=%s err=%v",
				mode, float64(size)/(1<<20), float64(peakRSS(t))/(1<<20), time.Since(start).Round(time.Millisecond), how, verr)
		}
		s.Close()
	}
}

func fillTo(t *testing.T, s *Store, bytes int64) {
	t.Helper()
	addWorkspace(t, s, "w1")
	seq := 1
	for dbSize(t, s) < bytes {
		err := s.Write(context.Background(), func(tx *sql.Tx) error {
			for i := 0; i < 2000; i++ {
				if _, err := tx.Exec(`INSERT INTO inventory_events (workspace_id, seq, at, kind, subject_id, detail) VALUES ('w1', ?, 'now', 'fill', ?, '{}')`,
					seq, strings.Repeat(fmt.Sprintf("%08d", seq), 120)); err != nil {
					return err
				}
				seq++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func resetPeakRSS(t *testing.T) {
	if err := os.WriteFile("/proc/self/clear_refs", []byte("5"), 0); err != nil {
		t.Skipf("cannot reset peak RSS: %v", err)
	}
}

func peakRSS(t *testing.T) int64 {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "VmHWM:") {
			kb, _ := strconv.ParseInt(strings.Fields(line)[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}
