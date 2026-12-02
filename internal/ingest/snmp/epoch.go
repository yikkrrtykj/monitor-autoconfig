package snmp

import (
	"strconv"
	"strings"
	"sync"
	"time"
)

// Boot epoch verdicts (COLLECTION-CONTRACT "sysUpTime 与重启"). A verdict
// is about time only: none of them implies a physical replacement, which
// only identity evidence (serial, chassis ID) can show.
const (
	EpochFirst        = "first"        // no earlier evidence for this target
	EpochSame         = "same"         // boot time unchanged within tolerance
	EpochWrapped      = "wrapped"      // 32-bit sysUpTime wrapped (497.1 days); same boot
	EpochRebooted     = "rebooted"     // booted after the previous observation
	EpochUndetermined = "undetermined" // inconsistent clocks or uptime: new epoch, flagged
)

// wrapPeriod is 2^32 hundredths of a second.
const wrapPeriod = time.Duration(1<<32) * 10 * time.Millisecond

const epochPrefix = "sb-"

// epochState is what the tracker remembers per target.
type epochState struct {
	epoch    string
	boot     time.Time // boot reference of the epoch
	lastSeen time.Time // newest observation time in this epoch
}

// EpochSeed is the newest stored evidence for a target (after a restart).
type EpochSeed struct {
	Epoch      string
	ObservedAt time.Time
}

// EpochTracker derives a stable boot epoch from sysUpTime. Boot time is
// observedAt - uptime; the epoch is unchanged while the boot time stays
// within tolerance (or moves by whole 32-bit wrap periods). It is bounded:
// at most max targets are remembered.
type EpochTracker struct {
	mu   sync.Mutex
	m    map[string]epochState
	max  int
	seed func(key string) (EpochSeed, bool)
}

// NewEpochTracker returns a tracker; seed (optional) supplies the stored
// epoch after a restart so that a process restart is not a reboot.
func NewEpochTracker(max int, seed func(key string) (EpochSeed, bool)) *EpochTracker {
	return &EpochTracker{m: map[string]epochState{}, max: max, seed: seed}
}

func tolerance(elapsed time.Duration) time.Duration {
	if elapsed < 0 {
		elapsed = -elapsed
	}
	// Network delay plus agent clock drift (0.1%).
	return 5*time.Second + elapsed/1000
}

func epochName(boot time.Time, undetermined bool) string {
	s := epochPrefix + strconv.FormatInt(boot.Unix(), 10)
	if undetermined {
		s += "-u"
	}
	return s
}

// parseEpoch returns the boot reference encoded in an epoch name.
func parseEpoch(s string) (time.Time, bool) {
	if !strings.HasPrefix(s, epochPrefix) {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(s, epochPrefix), "-u"), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(n, 0).UTC(), true
}

// Resolve returns the epoch for an observation of key at observedAt with
// the given sysUpTime ticks.
func (t *EpochTracker) Resolve(key string, observedAt time.Time, ticks uint32) (string, string) {
	boot := observedAt.Add(-time.Duration(ticks) * 10 * time.Millisecond)
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, ok := t.m[key]
	if !ok && t.seed != nil {
		if s, found := t.seed(key); found {
			if b, parsed := parseEpoch(s.Epoch); parsed {
				prev, ok = epochState{epoch: s.Epoch, boot: b, lastSeen: s.ObservedAt}, true
			}
		}
	}
	verdict := EpochFirst
	next := epochState{epoch: epochName(boot, false), boot: boot, lastSeen: observedAt}
	if ok {
		verdict = classifyBoot(prev, boot, observedAt)
		switch verdict {
		case EpochSame, EpochWrapped:
			next = epochState{epoch: prev.epoch, boot: prev.boot, lastSeen: maxTime(prev.lastSeen, observedAt)}
		case EpochUndetermined:
			next.epoch = epochName(boot, true)
		}
	}
	if _, exists := t.m[key]; !exists && len(t.m) >= t.max {
		// Bounded: forget an arbitrary entry (it will be re-seeded).
		for k := range t.m {
			delete(t.m, k)
			break
		}
	}
	t.m[key] = next
	return next.epoch, verdict
}

// Forget drops a target (removed from configuration).
func (t *EpochTracker) Forget(key string) {
	t.mu.Lock()
	delete(t.m, key)
	t.mu.Unlock()
}

func classifyBoot(prev epochState, boot, observedAt time.Time) string {
	d := boot.Sub(prev.boot)
	tol := tolerance(observedAt.Sub(prev.boot))
	if d.Abs() <= tol {
		return EpochSame
	}
	if d > 0 {
		k := (d + wrapPeriod/2) / wrapPeriod
		if k >= 1 && (d-k*wrapPeriod).Abs() <= tol*time.Duration(k) {
			return EpochWrapped
		}
		// A later boot time is a reboot only if it lies after the last
		// time this epoch was seen up; otherwise the agent contradicts
		// what we observed.
		if boot.After(prev.lastSeen.Add(-tol)) {
			return EpochRebooted
		}
	}
	return EpochUndetermined
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
