// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package vaultlock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

var testHookRemovableOpened func() // between open and flock; nil in production

// TryAcquireFileRemovable is TryAcquireFile for a lock file whose holder deletes
// it: release(true) unlinks the file, release(false) leaves it.
//
// Removing a lock file is safe only because of the check after the flock. A
// process that opened the file before the holder unlinked it can lock the dead
// inode once the holder lets go, while a third creates a new file at the same
// path: two holders. So a lock counts only if the path still names the file
// that was locked; otherwise the acquire starts again. The unlink happens only
// while that lock is held, and the held descriptor keeps the inode from being
// reused under the comparison.
func TryAcquireFileRemovable(lockPath string) (release func(remove bool) error, ok bool, err error) {
	surface.GuardTestPathWrite(absOrEmpty(lockPath)) // first statement: nothing is held or created yet
	if !filepath.IsAbs(lockPath) {
		return nil, false, fmt.Errorf("vaultlock: lock path must be absolute, got %q", lockPath)
	}
	for range 100 {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, false, fmt.Errorf("vaultlock: open lock file: %w", err)
		}
		if testHookRemovableOpened != nil {
			testHookRemovableOpened()
		}
		got, err := flockTryExclusive(f)
		if err != nil || !got {
			f.Close()
			if err != nil {
				return nil, false, fmt.Errorf("vaultlock: try acquire lock: %w", err)
			}
			return nil, false, nil
		}
		held, herr := f.Stat()
		named, nerr := os.Lstat(lockPath)
		if herr == nil && nerr == nil && os.SameFile(held, named) {
			unlock := releaser(f)
			return func(remove bool) error {
				var rerr error
				if remove {
					rerr = os.Remove(lockPath) // while still held
				}
				return errors.Join(rerr, unlock())
			}, true, nil
		}
		f.Close()
		if nerr != nil && !errors.Is(nerr, fs.ErrNotExist) {
			return nil, false, fmt.Errorf("vaultlock: stat lock file: %w", nerr)
		}
	}
	return nil, false, nil // removed under us a hundred times: treat as busy
}
