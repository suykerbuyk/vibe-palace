// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testutil

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// The temp guard: RunHermetic gives every test binary one directory for
// TMPDIR, fails the package if a test left anything in it, and removes it. It
// covers a run that reaches the end of m.Run. A panic, a -timeout or a signal
// ends the process first; scripts/gate-tmp.sh cleans up after those.

// tempRootMarker names the guarded directory to the test binary's own
// subprocesses, so a helper that re-enters TestMain leaves the check to its
// parent.
const tempRootMarker = "VP_TEST_TMPROOT"

// tempRun is what one guarded run has to account for.
type tempRun struct {
	root        string   // the guarded directory in effect, owned or inherited
	processDirs []string // ProcessTempDir results, removed before the check
	tempRoots   []string // TempRoot fixtures, which must be gone by the check
}

var (
	tempMu  sync.Mutex
	current = &tempRun{}

	guardOut      io.Writer = os.Stderr
	removeAllFn             = os.RemoveAll
	removeBackoff           = 100 * time.Millisecond
)

// ProcessTempDir returns a directory that lives as long as the test binary,
// for something built once and shared by many tests (the vp binary). The
// guard removes it after m.Run and does not count it as a leak.
func ProcessTempDir(pattern string) (string, error) {
	tempMu.Lock()
	defer tempMu.Unlock()
	// Under the package root even when the calling test has moved TMPDIR
	// somewhere that is removed when that test ends.
	dir, err := os.MkdirTemp(current.root, pattern)
	if err != nil {
		return "", err
	}
	current.processDirs = append(current.processDirs, dir)
	return dir, nil
}

func recordTempRoot(dir string) {
	tempMu.Lock()
	defer tempMu.Unlock()
	current.tempRoots = append(current.tempRoots, dir)
}

// runInTempDir is the temp guard around run, which returns an exit code.
func runInTempDir(run func() int) int {
	tempMu.Lock()
	outer := current
	current = &tempRun{}
	tempMu.Unlock()
	defer func() {
		tempMu.Lock()
		current = outer
		tempMu.Unlock()
	}()

	restore, err := usePackageTempDir()
	if err != nil {
		fmt.Fprintf(guardOut, "testutil.RunHermetic: %v\n", err)
		return 2
	}
	code := run()
	if !restore() {
		return failed(code)
	}
	return code
}

// usePackageTempDir points TMPDIR at a new directory with no enclosing .git
// (`vp init` skips `git init`, and a vault commit lands in the wrong
// repository, when any ancestor of the vault holds one; the project's scratch
// TMPDIR may itself sit inside a git work tree). It also unsets GOTMPDIR,
// which t.TempDir would use in preference to TMPDIR.
//
// A process whose marker names a directory that holds its TMPDIR is nested
// under a guarded run: it creates nothing and checks nothing there, because
// its parent does both.
//
// restore runs the checks, removes what this run owns, restores the
// environment, and reports whether the run left nothing behind.
func usePackageTempDir() (restore func() bool, err error) {
	root, owned := os.Getenv(tempRootMarker), false
	if !nestedUnder(root, os.TempDir()) {
		if root, err = newPackageRoot(); err != nil {
			return nil, err
		}
		owned = true
	}

	vars := []string{"TMPDIR", tempRootMarker, "GOTMPDIR"}
	if runtime.GOOS == "windows" {
		vars = append(vars, "TMP", "TEMP")
	}
	old := map[string]*string{}
	for _, k := range vars {
		if v, ok := os.LookupEnv(k); ok {
			old[k] = &v
		} else {
			old[k] = nil
		}
	}
	putBack := func() {
		for k, v := range old {
			if v == nil {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, *v)
			}
		}
	}

	if err := os.Unsetenv("GOTMPDIR"); err != nil {
		return nil, err
	}
	if owned {
		for _, k := range vars {
			if k == "GOTMPDIR" {
				continue
			}
			if err := os.Setenv(k, root); err != nil {
				putBack()
				_ = os.RemoveAll(root)
				return nil, err
			}
		}
	}
	tempMu.Lock()
	run := current
	run.root = root
	tempMu.Unlock()

	return func() bool {
		defer putBack()
		return checkRun(run, owned)
	}, nil
}

// nestedUnder reports whether marker is an existing directory that is tmp or
// holds it.
func nestedUnder(marker, tmp string) bool {
	if marker == "" {
		return false
	}
	if st, err := os.Stat(marker); err != nil || !st.IsDir() {
		return false
	}
	rel, err := filepath.Rel(marker, tmp)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// newPackageRoot makes the guarded directory: under os.TempDir() when that is
// outside any git work tree, else under the first fallback that is.
func newPackageRoot() (string, error) {
	for _, base := range append([]string{os.TempDir()}, fallbackTempBases...) {
		if !NoGitAncestor(base) {
			continue
		}
		if dir, err := os.MkdirTemp(base, "vpt-"); err == nil {
			return dir, nil
		}
	}
	return "", fmt.Errorf("no git-free temp directory under TMPDIR, /dev/shm, /var/tmp or /tmp")
}

// checkRun removes what run owns and reports every leftover.
func checkRun(run *tempRun, owned bool) bool {
	tempMu.Lock()
	defer tempMu.Unlock()
	clean := true
	complain := func(format string, args ...any) {
		clean = false
		fmt.Fprintf(guardOut, "testutil.RunHermetic: "+format+"\n", args...)
	}
	remove := func(dir string) {
		if err := RemoveTree(dir); err != nil {
			complain("could not remove %s: %v", dir, err)
		}
	}

	for _, dir := range run.tempRoots {
		if _, err := os.Lstat(dir); err == nil {
			complain("a TempRoot fixture outlived its test: %s", dir)
			remove(dir)
		}
	}
	for _, dir := range run.processDirs {
		remove(dir)
	}
	if !owned {
		return clean
	}
	left, err := os.ReadDir(run.root)
	if err != nil {
		complain("cannot list the package temp directory %s: %v", run.root, err)
	}
	if len(left) > 0 {
		complain("tests left %d entries in the package temp directory %s. Create temp files under "+
			"t.TempDir(), or testutil.ProcessTempDir for one shared by the whole binary (a helper "+
			"subprocess that builds its own environment should pass %s on):", len(left), run.root, tempRootMarker)
		for _, e := range left {
			fmt.Fprintf(guardOut, "  %s\n", describeEntry(run.root, e))
		}
	}
	remove(run.root)
	return clean
}

func describeEntry(root string, e fs.DirEntry) string {
	info, err := e.Info()
	if err != nil {
		return e.Name()
	}
	return fmt.Sprintf("%s (%s, %d bytes)", e.Name(), info.Mode(), info.Size())
}

// RemoveTree removes dir and everything under it, for the guard and for
// internal/testinfra/gatetmp. Only if a plain removal fails does it make
// directories writable and searchable and never changes a file's mode, so a hard link does not carry a chmod
// outside dir; it follows no symlink, and if dir itself is one it removes the
// link and reports that. It retries briefly, because Windows refuses to delete
// a file a dying child still holds.
func RemoveTree(dir string) error {
	if info, err := os.Lstat(dir); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		if err := os.Remove(dir); err != nil {
			return err
		}
		return fmt.Errorf("%s was replaced by a symlink; removed the link only", dir)
	}
	err := removeAllFn(dir)
	if err == nil {
		return nil // nothing needed a chmod
	}
	wait := removeBackoff
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(wait)
			wait *= 2
		}
		// WalkDir does not follow symlinks, and calls this before it reads a
		// directory, so one of mode 000 is opened up in time.
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				if info, err := d.Info(); err == nil && info.IsDir() && info.Mode().Perm()&0o700 != 0o700 {
					_ = os.Chmod(path, info.Mode().Perm()|0o700)
				}
			}
			return nil
		})
		if err = removeAllFn(dir); err == nil {
			return nil
		}
	}
	return err
}
