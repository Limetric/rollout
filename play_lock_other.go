//go:build !unix

package main

import "os"

// On Windows the user's profile directory inherits account-specific ACLs.
// Unix mode bits cannot describe those permissions.
func trustedLockDir(os.FileInfo, os.FileMode) bool { return true }
