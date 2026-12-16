package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

// The edit key uses the package alone. Product and subscription locks
// keep their existing filenames so older CLI processes still participate.
func playResourceLock(resource, pkg, product string) (*flock.Flock, error) {
	dir, err := stateDir()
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
