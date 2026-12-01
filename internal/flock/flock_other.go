//go:build !unix

package flock

import (
	"errors"
	"os"
)

// V2 runs on Linux only; other platforms refuse rather than run unlocked.
func openLockFile(path string) (*os.File, error) {
	return nil, errors.New("advisory locks are not supported on this platform")
}

func tryLock(*os.File, bool) error { return errors.New("unsupported") }
func unlock(*os.File) error        { return nil }
