//go:build !unix

package app

// lockDataDir is a no-op where advisory locks are unavailable; V2 deploys on
// Linux only.
func lockDataDir(string) (func(), error) { return func() {}, nil }
