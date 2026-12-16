//go:build unix

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPlayEditLockRejectsUnsafeDirectories(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	if err := os.Mkdir(shared, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0777); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"relative", shared, link} {
		t.Setenv("ROLLOUT_EDIT_LOCK_DIR", dir)
		if _, err := editLockDir(); err == nil {
			t.Errorf("accepted unsafe lock path %q", dir)
		}
	}
}

func TestPlayEditLockChecksParentBeforeUse(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	if got, err := checkedLockParent(root); err != nil || got != root {
		t.Fatalf("trusted parent = %q, %v", got, err)
	}
	if err := os.Chmod(root, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := checkedLockParent(root); err == nil {
		t.Fatal("accepted a shared writable parent")
	}
	if _, err := checkedLockParent(filepath.Join(root, "missing")); !os.IsNotExist(err) {
		t.Fatalf("missing parent: %v", err)
	}
}
