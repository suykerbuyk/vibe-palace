// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testutil

import "strings"

// GoIgnoredDir reports whether a directory with this base name can never hold
// code compiled into vp, by cmd/go's own package-pattern rule: `./...` ignores
// every directory whose name begins with "." or "_", and every directory named
// "testdata" (`go help packages`). third_party and node_modules are added
// because they hold vendored upstream code and JS dependencies, not vp's own
// sources.
//
// It exists for the source-sweep tests that deliberately walk the FILESYSTEM
// from the module root rather than `git ls-files` — an untracked writer is the
// one such a sweep must not miss. A hand-list of dot-directories (.git, .vp, .wt,
// .cache) let the next one through: an operator scratch dir holding a full copy
// of the source tree (.chair-scratch) made the back-link census report every
// writer twice. Under this rule that whole class is skipped by construction,
// while an untracked ordinary directory (internal/newpkg/) is still read,
// because cmd/go would compile it.
//
// 🔴 The caller must NOT apply this to the walk's root itself: the root's base
// name is whatever the caller passed (".." for a relative walk), and a
// dot-prefix check on it skips the entire tree and reports nothing.
func GoIgnoredDir(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return true
	}
	switch name {
	case "testdata", "third_party", "node_modules":
		return true
	}
	return false
}
