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
// The directory is a child of a fresh root, and the root is what gets removed,
// so a sibling the test makes by renaming it (dir+".away") goes too.
//
// It tries os.TempDir() first, so under a default TMPDIR nothing changes, and
// falls back to /dev/shm, /var/tmp and /tmp only when the property does not
// hold there. A fixture that cannot get an acceptable root fails loudly rather
// than running with a path that makes it fail for an unrelated reason.
func TempRoot(t testing.TB, accept func(dir string) bool) string {
	t.Helper()
	root, dir, err := tempRootDir(accept)
	if err != nil {
		t.Fatalf("%v", err)
	}
	recordTempRoot(root)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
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

// fallbackTempBases are tried when os.TempDir() does not have the property a
// caller needs.
var fallbackTempBases = []string{"/dev/shm", "/var/tmp", "/tmp"}

// tempRootDir is TempRoot without a *testing.T: it returns the first fresh
// directory accept approves and the root to remove, or an error when no
// candidate root qualifies.
func tempRootDir(accept func(dir string) bool) (root, dir string, err error) {
	for _, base := range append([]string{os.TempDir()}, fallbackTempBases...) {
		if st, err := os.Stat(base); err != nil || !st.IsDir() {
			continue
		}
		root, err := os.MkdirTemp(base, "vp")
		if err != nil {
			continue
		}
		dir := filepath.Join(root, "vp")
		if err := os.Mkdir(dir, 0o700); err == nil && accept(dir) {
			return root, dir, nil
		}
		_ = os.RemoveAll(root)
	}
	return "", "", fmt.Errorf("no temp root satisfies the fixture's path requirement under TMPDIR, /dev/shm, /var/tmp or /tmp")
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
