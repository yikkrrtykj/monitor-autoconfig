// Package testutil provides isolated stores for tests.
package testutil

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// Store opens a fresh database in a temporary directory.
func Store(t testing.TB) *storage.Store {
	t.Helper()
	s, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "monitor.db"), storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// Workspace creates a Workspace with default settings.
func Workspace(t testing.TB, s *storage.Store, id string) {
	t.Helper()
	if _, err := workspace.New(s).Create(context.Background(), id, "Workspace "+id, workspace.DefaultSettings(), "test", "test", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
}

// Clock returns a deterministic time base plus minutes.
func Clock(minutes int) time.Time {
	return time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC).Add(time.Duration(minutes) * time.Minute)
}
