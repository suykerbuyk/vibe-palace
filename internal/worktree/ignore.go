// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package worktree

import (
	"fmt"
	"os"

	"github.com/suykerbuyk/vibe-palace/internal/gitexclude"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// IgnoreGuard is the result of EnsureVPIgnored. It HOLDS the exclude lock until
// Commit or Rollback, so a failed create can take back exactly the line it added
// without un-ignoring a worktree another vp create made in the meantime. It is a
// thin wrapper over gitexclude.Tx, which owns the lock, the append and the
// byte-exact rollback; this package owns only the .vp/ policy on top.
type IgnoreGuard struct {
	tx *gitexclude.Tx
}

// Added reports whether this call changed the exclude file.
func (g *IgnoreGuard) Added() bool { return g != nil && g.tx.Added() }

// Commit keeps whatever the guard added and releases the lock. It is idempotent.
func (g *IgnoreGuard) Commit() error {
	if g == nil {
		return nil
	}
	return g.tx.Commit()
}

// Rollback removes exactly the bytes this call appended (nothing else, so a line
// an operator added meanwhile survives) and releases the lock. When this call
// created info/exclude and the file is empty afterwards, the file is removed so
// the pre-call state is restored byte for byte. It is idempotent.
func (g *IgnoreGuard) Rollback() error {
	if g == nil {
		return nil
	}
	return g.tx.Rollback()
}

// EnsureVPIgnored guarantees that <root>/.vp/ is ignored by git before the
// caller creates anything under it. It is THE shared helper: every vp path that
// creates under .vp/ (worktree create; the scratch helper) goes through it, so
// no project needs a tracked .gitignore edit to be safe, and none is made.
//
// root must be the repository's main-worktree path. When .vp/ is already ignored
// (a tracked .gitignore, a whitelist-style ignore, an earlier call) nothing is
// written. Otherwise the repository's SHARED info/exclude (the common git dir, so
// it is the same file from any linked worktree) gets one appended line.
//
// It REFUSES, writing nothing, when .vp/ exists, is not ignored and holds
// content: that content is not vp's to hide.
//
// under names the concrete directories (relative to .vp, e.g. "wt/<name>") the
// caller is about to create; each must be ignored too, in addition to .vp/
// itself, and a child-only rule never counts as ignoring .vp/.
//
// The returned guard holds a lock until Commit or Rollback. The caller commits
// when its create succeeded and rolls back when it did not.
func EnsureVPIgnored(root string, under ...string) (*IgnoreGuard, error) {
	l := Layout{Root: root}
	tx, err := gitexclude.Open(root)
	if err != nil {
		return nil, err
	}
	g := &IgnoreGuard{tx: tx}
	fail := func(err error) (*IgnoreGuard, error) {
		_ = g.Rollback()
		return nil, err
	}

	ignored, err := vpIsIgnored(l, under)
	if err != nil {
		return fail(err)
	}
	if ignored {
		return g, nil
	}

	if ents, derr := os.ReadDir(l.VP()); derr == nil && len(ents) > 0 {
		return fail(fmt.Errorf("%s exists, is not ignored by git and holds content (%d entries): "+
			"vp will not hide it. Add %q to .gitignore or .git/info/exclude yourself, or move it away",
			l.VP(), len(ents), vpIgnoreLine))
	}

	lines, err := tx.Lines()
	if err != nil {
		return fail(err)
	}
	for _, line := range lines {
		if line == vpIgnoreLine {
			return fail(fmt.Errorf("%s already lists %q but git does not ignore %s "+
				"(a later rule or a negation overrides it); fix that rule", tx.Path(), vpIgnoreLine, l.VP()))
		}
	}
	if err := tx.Append(vpIgnoreLine); err != nil {
		return fail(err)
	}

	// Prove the line took effect; an unverified guard is the silent-guard defect.
	if ok, err := vpIsIgnored(l, under); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("added %q to %s but git still does not ignore %s (overridden by a later rule?)",
				vpIgnoreLine, tx.Path(), l.VP())
		}
		return fail(err)
	}
	return g, nil
}

// vpIsIgnored asks git whether <root>/.vp/ is ignored: the directory itself AND
// every concrete directory in under, all of which must be ignored. It reuses
// storage.GitPathIgnored, the one sanctioned owner of `git check-ignore` (the
// command refuses vp's literal-pathspec mode, and sourceaudit's
// literal-pathspec-opt-out rule allows the opt-out nowhere else).
func vpIsIgnored(l Layout, under []string) (bool, error) {
	for _, probe := range l.ignoreProbes(under...) {
		ignored, err := storage.GitPathIgnored(l.Root, probe)
		if err != nil {
			return false, fmt.Errorf("git check-ignore: %w", err)
		}
		if !ignored {
			return false, nil
		}
	}
	return true, nil
}
