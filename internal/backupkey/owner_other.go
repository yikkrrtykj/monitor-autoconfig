//go:build !unix

package backupkey

import "os"

func checkOwner(os.FileInfo) error { return nil }
