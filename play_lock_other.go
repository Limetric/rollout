//go:build !unix

package main

import "os"

// On Windows the user's temp directory inherits account-specific ACLs.
// Unix mode bits cannot describe those permissions.
func privateLockDir(os.FileInfo) bool { return true }
