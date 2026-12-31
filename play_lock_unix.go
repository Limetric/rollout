//go:build unix

package main

import (
	"os"
	"syscall"
)

// Other users must not be able to reserve or replace the lock directory.
func trustedLockDir(info os.FileInfo, forbidden os.FileMode) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && info.Mode().Perm()&forbidden == 0
}
