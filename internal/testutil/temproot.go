// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TempRoot returns a fresh directory, removed when the test ends, that accept
// approves. It exists for fixtures whose correctness depends on a property of
// the directory's PATH that t.TempDir() cannot promise, because t.TempDir()
// lives wherever TMPDIR says: a TMPDIR under /home (this project's rule is
// that scratch never lives under /tmp) can be long, and can sit inside a git
// work tree. Two such properties are pinned by the tests that use this:
//
//   - a path SHORT enough for a label derived from it (a `file://` URL stored as
//     a departure destination, capped at departure.MaxLabelLen bytes);
//   - a path with NO enclosing .git (`vp init` refuses to make a vault inside
//     one, and git discovery alone cannot be bounded: GIT_CEILING_DIRECTORIES
//     does not stop vp's own ancestor check).
//
// It tries os.TempDir() first, so under a default TMPDIR nothing changes, and
// falls back to /dev/shm, /var/tmp and /tmp only when the property does not
// hold there. A fixture that cannot get an acceptable root fails loudly rather
// than running with a path that makes it fail for an unrelated reason.
func TempRoot(t testing.TB, accept func(dir string) bool) string {
	t.Helper()
	dir, err := tempRootDir(accept)
	if err != nil {
		t.Fatalf("%v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// FileURLTempRoot is TempRoot for a directory whose `file://` URL is at most
// limit bytes: the shape of a bare remote whose URL becomes a departure label
// (limit is departure.MaxLabelLen, passed by the caller so this leaf package
// need not import it). Every fixture that makes a bare remote reached through
// a departure destination uses this one predicate.
func FileURLTempRoot(t testing.TB, limit int) string {
	t.Helper()
	return TempRoot(t, func(d string) bool { return len("file://"+filepath.ToSlash(d)) <= limit })
}

// tempRootDir is TempRoot without a *testing.T: it returns the first fresh
// directory accept approves, or an error when no candidate root qualifies. The
// caller removes it.
func tempRootDir(accept func(dir string) bool) (string, error) {
	for _, base := range []string{os.TempDir(), "/dev/shm", "/var/tmp", "/tmp"} {
		if st, err := os.Stat(base); err != nil || !st.IsDir() {
			continue
		}
		dir, err := os.MkdirTemp(base, "vp")
		if err != nil {
			continue
		}
		if accept(dir) {
			return dir, nil
		}
		_ = os.RemoveAll(dir)
	}
	return "", fmt.Errorf("no temp root satisfies the fixture's path requirement under TMPDIR, /dev/shm, /var/tmp or /tmp")
}

// useGitFreeTempDir points TMPDIR at a directory with no enclosing .git when the
// current one has one, so every t.TempDir() of the package is git-free; a TMPDIR
// that is already git-free is left alone. It returns what to call after m.Run to
// restore TMPDIR and remove the directory. RunHermetic calls it, so every
// package that runs hermetically gets it from one place: `vp init` skips
// `git init` (and a vault commit lands in the wrong repository) when any
// ancestor of the vault holds a .git, and the project's scratch TMPDIR may
// itself sit inside a git work tree.
func useGitFreeTempDir() (restore func(), err error) {
	if NoGitAncestor(os.TempDir()) {
		return func() {}, nil
	}
	dir, err := tempRootDir(NoGitAncestor)
	if err != nil {
		return nil, err
	}
	old, had := os.LookupEnv("TMPDIR")
	if err := os.Setenv("TMPDIR", dir); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return func() {
		if had {
			_ = os.Setenv("TMPDIR", old)
		} else {
			_ = os.Unsetenv("TMPDIR")
		}
		_ = os.RemoveAll(dir)
	}, nil
}

// NoGitAncestor reports whether neither dir nor any directory above it holds a
// .git entry (a directory, or the file a linked worktree or submodule uses).
func NoGitAncestor(dir string) bool {
	for d := filepath.Clean(dir); ; {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return false
		}
		parent := filepath.Dir(d)
		if parent == d {
			return true
		}
		d = parent
	}
}
