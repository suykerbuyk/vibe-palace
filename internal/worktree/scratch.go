// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package worktree

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	slugpkg "github.com/suykerbuyk/vibe-palace/internal/slug"
)

// PathsReport is `vp paths`: where this project's worktrees and scratch live. It
// carries the same fields as the reconcile report's layout block (one producer,
// layoutReport), plus the canonical project root.
type PathsReport struct {
	Root string `json:"root"`
	LayoutReport
}

// ScratchResult is the answer of EnsureScratch.
type ScratchResult struct {
	Unit string `json:"unit"`
	Path string `json:"path"`
	// Created is true only for the call that made the directory; a repeat call, or
	// the loser of a concurrent race, reports false.
	Created bool `json:"created"`
}

// layoutReport is the one builder of the layout block, shared by Reconcile and
// Paths so the CLI, the MCP report and `vp paths` cannot disagree.
func layoutReport(l Layout) LayoutReport {
	ignored, _ := vpIsIgnored(l, nil)
	return LayoutReport{Wt: l.Wt(), Tmp: l.Tmp(), LegacyWt: l.LegacyWt(), VPIgnored: ignored}
}

// Paths reports the canonical worktree and scratch locations of the project.
// It is strictly read-only: it creates nothing, not even the ignore line. It
// requires a git repository and never answers from a raw cwd.
func (m *Manager) Paths() (PathsReport, error) {
	if err := m.ensureWorkTreeRepo(); err != nil {
		return PathsReport{}, err
	}
	l := m.layout()
	return PathsReport{Root: l.Root, LayoutReport: layoutReport(l)}, nil
}

// EnsureScratch returns <root>/.vp/tmp/<unit>, creating it if needed, through the
// same locked, rollback-safe transaction as `worktree create` (underVP): .vp/ is
// guaranteed git-ignored before anything is made, a refusal leaves the shared
// exclude untouched, and a failure removes exactly what this call created. It is
// idempotent: an existing unit directory is returned with Created false (and the
// ignore guarantee is re-verified). The unit must be a valid slug, so no path
// separator or traversal can reach the filesystem.
func (m *Manager) EnsureScratch(unit string) (ScratchResult, error) {
	if err := slugpkg.Validate(unit); err != nil {
		return ScratchResult{}, fmt.Errorf("invalid scratch unit %q: %w", unit, err)
	}
	if err := m.ensureWorkTreeRepo(); err != nil {
		return ScratchResult{}, err
	}
	l := m.layout()
	target := filepath.Join(l.Tmp(), unit)
	if err := checkScratchPath(l, target); err != nil {
		return ScratchResult{}, err
	}
	res := ScratchResult{Unit: unit, Path: target}
	err := m.underVP(l, filepath.Join(tmpSubdir, unit), func() error {
		// Re-check inside the lock: the preflight above ran before it was held.
		if err := checkScratchPath(l, target); err != nil {
			return err
		}
		if err := os.MkdirAll(l.Tmp(), 0o755); err != nil {
			return fmt.Errorf("create %s: %w", l.Tmp(), err)
		}
		switch err := os.Mkdir(target, 0o755); {
		case err == nil:
			res.Created = true
		case os.IsExist(err):
			// Already there (an earlier call, or a concurrent one that won).
		default:
			return fmt.Errorf("create %s: %w", target, err)
		}
		return checkScratchPath(l, target)
	})
	if err != nil {
		return ScratchResult{}, err
	}
	return res, nil
}

// checkScratchPath refuses a .vp, .vp/tmp or unit path that exists but is not a
// real directory. Lstat, never Stat: a symlink at any level would send scratch
// (and the ignore probe) somewhere else, and is refused rather than followed.
func checkScratchPath(l Layout, target string) error {
	for _, p := range []string{l.VP(), l.Tmp(), target} {
		fi, err := os.Lstat(p)
		switch {
		case err == nil && fi.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("%s is a symlink: vp will not create scratch through it; replace it with a real directory", p)
		case err == nil && !fi.IsDir():
			return fmt.Errorf("%s exists and is not a directory", p)
		case err != nil && !os.IsNotExist(err):
			return fmt.Errorf("stat %s: %w", p, err)
		}
	}
	return nil
}

// ensureWorkTreeRepo is ensureRepo plus a refusal of a bare repository: a bare
// repo has no project root to hold .vp/, and a path built under it would be
// invented rather than reported.
func (m *Manager) ensureWorkTreeRepo() error {
	if err := m.ensureRepo(); err != nil {
		return err
	}
	out, err := runGit(m.Root, "rev-parse", "--is-bare-repository")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "true" {
		return fmt.Errorf("%s is a bare repository: it has no project root to hold .vp/", m.Root)
	}
	return nil
}
