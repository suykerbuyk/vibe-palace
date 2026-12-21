// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package worktree

import "path/filepath"

// The per-project, host-local work area (ADR-017, amendment 2026-12-21).
//
// THIS FILE IS THE ONE HOME of these names. TestLayoutNamesHaveOneHome fails
// when another non-test Go file in the module spells them as a string literal,
// so a caller asks Layout for a path and never writes ".vp" or ".wt" itself.
const (
	// vpDir is the project-root directory that holds every vp-owned, host-local,
	// git-ignored work area: <root>/.vp/wt (worktrees) and <root>/.vp/tmp
	// (scratch). Nothing else lives there (operator, 2026-11-23).
	vpDir = ".vp"

	wtSubdir  = "wt"
	tmpSubdir = "tmp"

	// legacyWtDir is the pre-amendment worktree root, <root>/.wt. It is READ
	// (list, remove, reconcile, epic leftovers) and never written: convergence,
	// not migration (operator, 2026-11-23), so a tree created there keeps
	// working until it is finished and reclaimed.
	legacyWtDir = ".wt"

	// vpIgnoreLine is the line EnsureVPIgnored adds to the repository's shared
	// .git/info/exclude. It is root-anchored for the same reason every entry of
	// storage.CanonicalProjectGitignorePatterns is: a bare ".vp/" would also hide
	// a same-named directory deeper in the tree that vp never wrote. storage
	// cannot import this package (this one imports storage), so it spells the same
	// line itself; TestCanonicalIgnoreLineMatchesLayout pins the two together.
	vpIgnoreLine = "/" + vpDir + "/"
)

// Layout derives every project-local path from one project root. Callers on the
// READ side must pass git's canonical main-worktree path (Manager.layout does),
// never a raw, possibly-symlinked Manager.Root: git reports canonical paths, and
// the path-discriminated List compares against them.
type Layout struct {
	Root string
}

// VP is <root>/.vp.
func (l Layout) VP() string { return filepath.Join(l.Root, vpDir) }

// Wt is where a NEW worktree is created: <root>/.vp/wt.
func (l Layout) Wt() string { return filepath.Join(l.Root, vpDir, wtSubdir) }

// Tmp is the scratch root: <root>/.vp/tmp.
func (l Layout) Tmp() string { return filepath.Join(l.Root, vpDir, tmpSubdir) }

// LegacyWt is the pre-amendment worktree root, <root>/.wt (read-only legacy).
func (l Layout) LegacyWt() string { return filepath.Join(l.Root, legacyWtDir) }

// WtRoots returns every directory whose children are vibe-palace worktrees,
// the new root first. Discrimination stays parent-directory EQUALITY against
// each (ADR-017 decision 4), never ancestry.
func (l Layout) WtRoots() []string { return []string{l.Wt(), l.LegacyWt()} }

// IsWtChild reports whether path is a direct child of a worktree root.
func (l Layout) IsWtChild(path string) bool {
	parent := filepath.Dir(path)
	for _, r := range l.WtRoots() {
		if parent == r {
			return true
		}
	}
	return false
}

// IsLegacyChild reports whether path is a direct child of the legacy root.
func (l Layout) IsLegacyChild(path string) bool {
	return filepath.Dir(path) == l.LegacyWt()
}

// ignoreProbes are the paths asked of `git check-ignore` to decide that <root>/.vp/
// is ignored: the .vp DIRECTORY ITSELF (trailing slash, so a directory-only rule
// matches even before it exists) and each concrete directory about to be created
// under it. A rule that matches only some child (say /.vp/.anything) ignores the
// child and leaves .vp/ itself visible in git status, so a synthetic child probe
// is never accepted as proof. under is relative to .vp, e.g. "wt/<name>".
func (l Layout) ignoreProbes(under ...string) []string {
	probes := []string{vpDir + "/"}
	for _, u := range under {
		probes = append(probes, filepath.ToSlash(filepath.Join(vpDir, u))+"/")
	}
	return probes
}
