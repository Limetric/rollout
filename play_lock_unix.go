//go:build unix

package main

import (
	"os"
	"syscall"
)

// A predictable directory in a shared temp root could be pre-created
// by another account. Check ownership before opening any lock file.
func privateLockDir(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && info.Mode().Perm()&0077 == 0
}
