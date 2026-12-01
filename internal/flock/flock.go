// Package flock provides advisory, process-scoped file locks used to
// coordinate processes sharing one data directory. Locks are released by the
// kernel when the holding process exits, including on SIGKILL.
package flock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// ErrBusy is returned when a lock is held elsewhere and the wait expired.
var ErrBusy = errors.New("lock held by another process")

// Lock is one held lock on one open file.
type Lock struct {
	file *os.File
	path string
}

// pollInterval is how often a waiting acquisition retries.
const pollInterval = 25 * time.Millisecond

// Acquire opens (creating with 0600) path and locks it, shared or exclusive.
// wait=0 tries once; otherwise it retries until wait elapses or ctx ends.
func Acquire(ctx context.Context, path string, exclusive bool, wait time.Duration) (*Lock, error) {
	file, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err := tryLock(file, exclusive)
		if err == nil {
			return &Lock{file: file, path: path}, nil
		}
		if !errors.Is(err, ErrBusy) {
			file.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if wait <= 0 || time.Now().After(deadline) {
			file.Close()
			return nil, ErrBusy
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// Shared converts an exclusive lock to a shared one. The conversion is not
// atomic on Linux; callers that need atomicity hold a separate gate lock.
func (l *Lock) Shared() error { return tryLock(l.file, false) }

// Release unlocks and closes the file.
func (l *Lock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = unlock(l.file)
	_ = l.file.Close()
	l.file = nil
}

// TryLockFile takes an exclusive lock on an already open file without
// waiting; ErrBusy means another process holds it. The lock lasts until
// the file is closed or the process exits.
func TryLockFile(f *os.File) error { return tryLock(f, true) }
