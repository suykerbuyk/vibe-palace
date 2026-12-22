// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package agentfile

import (
	"fmt"
	"path/filepath"

	"github.com/suykerbuyk/vibe-palace/internal/gitexclude"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// LocalClaudeFile is where vp's managed block goes when the team tracks
// CLAUDE.md: an untracked, locally excluded file Claude Code reads beside it.
//
// Docs acceptance (operator decision D1(a), verified 2026-12-21 against
// https://code.claude.com/docs/en/memory): "Claude Code loads `CLAUDE.md` and
// `CLAUDE.local.md` from your current working directory and the directories above
// it", "It loads alongside `CLAUDE.md` and is treated the same way", and
// "Within each directory, `CLAUDE.local.md` is appended after `CLAUDE.md`".
// Caveat from the same page: `CLAUDE.local.md` counts as a CLAUDE file, so with
// one present Claude reads CLAUDE files only and NOT `AGENTS.md` by default
// (the `claude-md-and-agents-md` Project instructions setting reads both). If
// that page stops saying so, this feature is D1(b): no file and no rule.
const LocalClaudeFile = "CLAUDE.local.md"

// localExcludeLine is the rule written to THIS CLONE's shared info/exclude. A
// personal file never goes into a shared .gitignore, tracked or not.
const localExcludeLine = "/" + LocalClaudeFile

// LocalResult is what EnsureLocalClaude did.
type LocalResult struct {
	Result
	// RuleAdded is true when vp appended the exclude rule (false: the path was
	// already ignored by some rule, or the file is tracked).
	RuleAdded bool
	// Overridden are probe paths still visible to git after the rule landed (a
	// later negation); reported, never trusted.
	Overridden []gitexclude.Override
}

// EnsureLocalClaude wires vp's managed block into CLAUDE.local.md, for a project
// whose CLAUDE.md the team tracks.
//
// Order is the point: the exclude rule goes in FIRST, so the file is never seen
// untracked; and if the rule cannot be written NO file is created (no rule, no
// file). Every guard of the other writers applies: the target is resolved
// against root once and refused outside it or through a link, a tracked
// CLAUDE.local.md is never written (SkippedTracked), an identified repo that
// cannot answer is ErrOwnershipUnknown, and the create is O_EXCL.
func EnsureLocalClaude(root string) (LocalResult, error) {
	target := Target{Path: LocalClaudeFile, DisplayName: LocalClaudeFile}
	_, tracked, err := guard(root, target)
	if err != nil {
		return LocalResult{}, err
	}
	if tracked {
		return LocalResult{Result: Result{Kind: SkippedTracked}}, nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return LocalResult{}, fmt.Errorf("%w: %v", ErrOwnershipUnknown, err)
	}
	var out LocalResult
	v, err := storage.GitPathIgnoreVerdicts(absRoot, []string{LocalClaudeFile})
	if err != nil {
		return LocalResult{}, fmt.Errorf("%s: could not ask git whether it is ignored: %w", LocalClaudeFile, err)
	}
	if !v[LocalClaudeFile].Ignored {
		rep, err := gitexclude.EnsureLines(absRoot, []string{localExcludeLine}, []string{LocalClaudeFile})
		if err != nil && len(rep.Added) == 0 {
			return LocalResult{}, fmt.Errorf("%s: no exclude rule could be written, so no file was created: %w", LocalClaudeFile, err)
		}
		out.RuleAdded = len(rep.Added) > 0
		out.Overridden = rep.Overridden
	}
	res, err := EnsureManaged(root, LocalClaudeFile, LocalClaudeFile)
	if err != nil {
		return out, err
	}
	out.Result = res
	return out, nil
}
