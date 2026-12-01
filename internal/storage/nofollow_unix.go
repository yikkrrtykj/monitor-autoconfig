//go:build unix

package storage

import "syscall"

const syscallNoFollow = syscall.O_NOFOLLOW
