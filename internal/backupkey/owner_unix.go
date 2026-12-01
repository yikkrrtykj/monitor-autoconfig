//go:build unix

package backupkey

import (
	"errors"
	"os"
	"syscall"
)

// checkOwner requires the file to belong to the effective user.
func checkOwner(info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot determine owner")
	}
	if int(st.Uid) != os.Geteuid() {
		return errors.New("must be owned by the service user")
	}
	return nil
}
