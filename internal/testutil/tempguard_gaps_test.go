// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testutil

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Gaps a mutation pass found in the guard: each test here kills a mutant the
// others let live.

func TestTempGuardRetriesARemoval(t *testing.T) {
	calls := 0
	old := removeAllFn
	defer func() { removeAllFn = old }()
	removeAllFn = func(p string) error {
		if calls++; calls <= 2 { // the plain removal, then the first retry
			return errors.New("busy")
		}
		return os.RemoveAll(p)
	}
	if code, out, _ := guardRun(t, func() int { return 0 }); code != 0 {
		t.Errorf("code=%d out=%q", code, out)
	}
}

func TestTempGuardKeepsTheRunsOwnFailureStatus(t *testing.T) {
	if code, _, _ := guardRun(t, func() int { leave(t, os.TempDir(), "x"); return 3 }); code != 3 {
		t.Errorf("code=%d, want the run's 3", code)
	}
}

func TestTempGuardNestedRunReportsItsOwnSurvivor(t *testing.T) {
	code, out, _ := guardRun(t, func() int {
		outer := os.TempDir()
		return runInTempDir(func() int {
			dir := TempRoot(keptTB{t}, func(d string) bool { return !within(outer, d) })
			t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(dir)) })
			return 0
		})
	})
	if code == 0 {
		t.Errorf("a nested run hid its own survivor: %q", out)
	}
}

func TestTempGuardFailsWhenTheRootCannotBeListed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a mode that stops a listing")
	}
	code, out, base := guardRun(t, func() int {
		leave(t, os.TempDir(), "x")
		if err := os.Chmod(os.TempDir(), 0); err != nil {
			t.Fatal(err)
		}
		return 0
	})
	if code == 0 {
		t.Errorf("an unlistable root passed: %q", out)
	}
	if got := entries(t, base); len(got) != 0 {
		t.Errorf("a mode-000 root was not removed: %v", got)
	}
}

func TestTempGuardRestoresTheOuterRunAfterANestedOne(t *testing.T) {
	code, out, _ := guardRun(t, func() int {
		if _, err := ProcessTempDir("a"); err != nil {
			t.Fatal(err)
		}
		runInTempDir(func() int { return 0 })
		if current.root == "" || len(current.processDirs) != 1 {
			return 9
		}
		return 0
	})
	if code != 0 {
		t.Errorf("code=%d out=%q", code, out)
	}
}

func TestNestedUnderAcceptsADirectoryNamedLikeAParentReference(t *testing.T) {
	marker := t.TempDir()
	dir := filepath.Join(marker, "..x")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !nestedUnder(marker, dir) {
		t.Error("<marker>/..x is inside the marker")
	}
}

func TestTempRootAsksAcceptAndRemovesWhatItRejects(t *testing.T) {
	base := t.TempDir()
	setTemp(t, base)
	dir := TempRoot(t, func(d string) bool { return !within(base, d) })
	if within(base, dir) {
		t.Errorf("a rejected directory was returned: %s", dir)
	}
	if left := entries(t, base); len(left) != 0 {
		t.Errorf("a rejected root was left: %v", left)
	}
}

// A hard link shares its inode with the original, a symlink points at it:
// removal must change the mode of neither target, and must open a directory
// that lacks r, w or x.
func TestRemoveTreeChangesNoFileModeAndOpensEveryDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	work := t.TempDir()
	outside := filepath.Join(work, "outside")
	tree := filepath.Join(work, "tree")
	for _, d := range []string{outside, filepath.Join(tree, "zero"), filepath.Join(tree, "noexec")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		leave(t, d, "f")
	}
	target := filepath.Join(outside, "f")
	for _, err := range []error{
		os.Chmod(target, 0o444),
		os.Link(target, filepath.Join(tree, "noexec", "hard")),
		os.Symlink(outside, filepath.Join(tree, "soft")),
		os.Chmod(filepath.Join(tree, "zero"), 0),
		os.Chmod(filepath.Join(tree, "noexec"), 0o600),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveTree(tree); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o444 {
		t.Errorf("the target outside the tree changed: %v %v", info, err)
	}

	link := filepath.Join(work, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := RemoveTree(link); err == nil {
		t.Error("removing a symlinked root reported nothing")
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) || len(entries(t, outside)) != 1 {
		t.Errorf("want the link gone and its target whole: %v", err)
	}
}
