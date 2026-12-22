// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package vaultlock

import (
	"os"
	"path/filepath"
	"testing"
)

// B opens the file, A removes it and lets go, C makes and holds a new one, then
// B locks: B must not come away holding the unlinked inode.
func TestTryAcquireFileRemovableRejectsAFileRemovedUnderIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	releaseA, ok, err := TryAcquireFileRemovable(path)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	var releaseC func(bool) error
	testHookRemovableOpened = func() {
		testHookRemovableOpened = nil
		if err := releaseA(true); err != nil {
			t.Error(err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Error("release(true) left the lock file")
		}
		if releaseC, ok, err = TryAcquireFileRemovable(path); !ok {
			t.Fatal(ok, err)
		}
	}
	defer func() { testHookRemovableOpened = nil }()
	if _, ok, err := TryAcquireFileRemovable(path); ok || err != nil {
		t.Fatal("two holders: B locked a file that is no longer at the path", err)
	}
	if err := releaseC(false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("release(false) removed the file: %v", err)
	}
}
