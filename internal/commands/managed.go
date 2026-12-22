// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/suykerbuyk/vibe-palace/internal/agentfile"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// BlockChangeKind classifies how an agent file's managed block compares to
// the embedded (source-of-truth) block.
type BlockChangeKind string

const (
	// BlockMissing means the agent file has no managed block yet.
	BlockMissing BlockChangeKind = "missing"
	// BlockStale means the block is present but its sha differs from embedded.
	BlockStale BlockChangeKind = "stale"
	// BlockCurrent means the block matches the embedded sha.
	BlockCurrent BlockChangeKind = "current"
	// BlockTracked means git tracks the file: it is the team's, so it is never
	// offered for a rewrite and never applied.
	BlockTracked BlockChangeKind = "tracked"
	// BlockOwnershipUnknown means a repository was identified but git could not
	// say whether the file is tracked; it is treated like BlockTracked (fail
	// closed) and reported.
	BlockOwnershipUnknown BlockChangeKind = "ownership-unknown"
	// BlockOutsideRoot means the file resolves outside the project root (a
	// symlink out of the project); it is never written.
	BlockOutsideRoot BlockChangeKind = "outside-root"
)

// BlockChange describes a single agent file's managed-block status.
type BlockChange struct {
	// Root is the project root the scan ran against. ApplyAgentBlocks wires
	// against it; deriving a root from Target.Path is wrong for
	// .github/copilot-instructions.md and for a symlinked file whose canonical
	// path lives elsewhere.
	Root string
	// Target is the detected agent file (CLAUDE.md, AGENTS.md, …).
	Target agentfile.Target
	// Kind is the comparison result.
	Kind BlockChangeKind
	// PresentSha is the sha currently in the agent file; empty when Missing.
	PresentSha string
	// ExpectedSha is the sha the embedded block would install.
	ExpectedSha string
}

// ScanAgentBlocks walks the detected agent files under projectRoot and
// returns one BlockChange per file. Files without a managed block are
// returned as BlockMissing so upgrade can offer to add them.
func ScanAgentBlocks(projectRoot string) ([]BlockChange, error) {
	targets, _ := agentfile.Detect(projectRoot)
	expected := agentfile.ExpectedSha()

	out := make([]BlockChange, 0, len(targets))
	for _, t := range targets {
		tracked, terr := agentfile.IsTracked(projectRoot, t)
		if terr != nil {
			kind := BlockOwnershipUnknown
			if errors.Is(terr, agentfile.ErrOutsideRoot) {
				kind = BlockOutsideRoot
			}
			out = append(out, BlockChange{Root: projectRoot, Target: t, Kind: kind, ExpectedSha: expected})
			continue
		}
		if tracked {
			out = append(out, BlockChange{Root: projectRoot, Target: t, Kind: BlockTracked, ExpectedSha: expected})
			continue
		}
		sha, present, err := agentfile.ScanBlock(t.Path)
		if err != nil {
			return nil, err
		}
		bc := BlockChange{
			Root:        projectRoot,
			Target:      t,
			PresentSha:  sha,
			ExpectedSha: expected,
		}
		switch {
		case !present:
			bc.Kind = BlockMissing
		case sha == expected:
			bc.Kind = BlockCurrent
		default:
			bc.Kind = BlockStale
		}
		out = append(out, bc)
	}
	// A tracked CLAUDE.md is the team's: vp's block lives in CLAUDE.local.md instead
	// (untracked, locally excluded). Scan it as the managed target.
	for _, c := range out {
		if c.Kind == BlockTracked && c.Target.DisplayName == "CLAUDE.md" {
			out = append(out, scanLocalClaude(projectRoot, expected))
			break
		}
	}
	return out, nil
}

// scanLocalClaude classifies CLAUDE.local.md as the managed target.
func scanLocalClaude(projectRoot, expected string) BlockChange {
	t := agentfile.Target{
		Path:        filepath.Join(projectRoot, agentfile.LocalClaudeFile),
		DisplayName: agentfile.LocalClaudeFile,
	}
	bc := BlockChange{Root: projectRoot, Target: t, ExpectedSha: expected}
	tracked, err := agentfile.IsTracked(projectRoot, t)
	switch {
	case errors.Is(err, agentfile.ErrOutsideRoot):
		bc.Kind = BlockOutsideRoot
		return bc
	case err != nil:
		bc.Kind = BlockOwnershipUnknown
		return bc
	case tracked:
		bc.Kind = BlockTracked
		return bc
	}
	sha, present, err := agentfile.ScanBlock(t.Path)
	switch {
	case err != nil || !present:
		bc.Kind = BlockMissing
	case sha == expected:
		bc.Kind, bc.PresentSha = BlockCurrent, sha
		// Current only if git also ignores it; otherwise re-applying heals the rule.
		if v, verr := storage.GitPathIgnoreVerdicts(projectRoot, []string{agentfile.LocalClaudeFile}); verr != nil || !v[agentfile.LocalClaudeFile].Ignored {
			bc.Kind = BlockMissing
		}
	default:
		bc.Kind, bc.PresentSha = BlockStale, sha
	}
	return bc
}

// ApplyAgentBlocks re-wires each target using the agentfile atomic-write path.
// Callers pass only the BlockChanges they want to apply (stale or missing);
// any BlockCurrent entry is skipped here too so callers can safely pass the
// raw ScanAgentBlocks result.
//
// Thin wrapper over agentfile.WireAll with WithTargets — the orchestrator
// owns the Wire loop so all three wiring call sites share one code path.
func ApplyAgentBlocks(changes []BlockChange) error {
	// Group by the root each change was scanned against.
	var roots []string
	byRoot := map[string][]agentfile.Target{}
	for _, c := range changes {
		switch c.Kind {
		case BlockCurrent, BlockTracked, BlockOwnershipUnknown, BlockOutsideRoot:
			continue
		}
		if c.Root == "" {
			return fmt.Errorf("apply agent block for %s: change carries no project root", c.Target.DisplayName)
		}
		if c.Target.DisplayName == agentfile.LocalClaudeFile {
			// Created (with its local exclude rule) rather than wired in place.
			if _, err := agentfile.EnsureLocalClaude(c.Root); err != nil {
				return err
			}
			continue
		}
		if _, ok := byRoot[c.Root]; !ok {
			roots = append(roots, c.Root)
		}
		byRoot[c.Root] = append(byRoot[c.Root], c.Target)
	}
	for _, root := range roots {
		outcomes, _, err := agentfile.WireAll(root, agentfile.WithTargets(byRoot[root]...))
		if err != nil {
			return err
		}
		for _, oc := range outcomes {
			if oc.Err != nil {
				return oc.Err
			}
		}
	}
	return nil
}
