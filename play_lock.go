package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"time"

	"github.com/gofrs/flock"
)

// The edit key uses the package alone. Product and subscription locks
// keep their existing filenames so older CLI processes still participate.
func playResourceLock(resource, pkg, product string) (*flock.Flock, error) {
	var dir string
	var err error
	if resource == "edit" {
		dir, err = editLockDir()
	} else {
		dir, err = stateDir()
	}
	if err != nil {
		return nil, fmt.Errorf("locate %s lock: %w", resource, err)
	}
	key := sha256.Sum256([]byte(pkg + "\x00" + product))
	return flock.New(filepath.Join(dir, fmt.Sprintf("%s-%x.lock", resource, key))), nil
}

func acquirePriceLock(ctx context.Context, resource, pkg, product string) (*flock.Flock, error) {
	return acquirePlayLock(ctx, resource, pkg, product)
}

func acquirePlayLock(ctx context.Context, resource, pkg, product string) (*flock.Flock, error) {
	lock, err := playResourceLock(resource, pkg, product)
	if err != nil {
		return nil, err
	}
	if ok, err := lock.TryLockContext(ctx, 50*time.Millisecond); err != nil {
		return nil, fmt.Errorf("lock Play %s for %s: %w", resource, pkg, err)
	} else if !ok {
		return nil, fmt.Errorf("%s busy — try again", resource)
	}
	return lock, nil
}

// Both read and write edits use the same path, even if only one caller
// can write local state. Never fall back to a second lock namespace.
func editLockDir() (string, error) {
	dir := os.Getenv("ROLLOUT_EDIT_LOCK_DIR")
	if dir == "" {
		parent, err := editLockParent()
		if err != nil {
			return "", fmt.Errorf("set ROLLOUT_EDIT_LOCK_DIR to a writable private directory: %w", err)
		}
		dir = filepath.Join(parent, ".rollout-edit-locks")
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("set ROLLOUT_EDIT_LOCK_DIR to an absolute path")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("set ROLLOUT_EDIT_LOCK_DIR to a writable private directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || !trustedLockDir(info, 0077) {
		return "", fmt.Errorf("set ROLLOUT_EDIT_LOCK_DIR to a private directory owned by the current user, check %q", dir)
	}
	return dir, nil
}

// Use the OS account, independent of process-specific temp and config
// settings. Never create a missing parent or switch paths on a lock error.
func editLockParent() (string, error) {
	if runtime.GOOS == "linux" {
		dir := fmt.Sprintf("/run/user/%d", os.Geteuid())
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			return checkedLockParent(dir)
		}
	}
	account, err := user.Current()
	if err != nil {
		return "", err
	}
	return checkedLockParent(account.HomeDir)
}

func checkedLockParent(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("missing absolute account directory")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || !trustedLockDir(info, 0022) {
		return "", fmt.Errorf("unsafe edit lock parent %q", dir)
	}
	return dir, nil
}
