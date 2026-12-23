// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"

	"github.com/suykerbuyk/vibe-palace/internal/apperr"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// ErrVaultUnfinished is matched by every UnfinishedOperationError.
var ErrVaultUnfinished = errors.New("the vault has an unfinished git operation, or it cannot be told")

// UnfinishedOperationError refuses work in a vault whose git state does not
// allow it. Its message is one line: the action, the state, what was (not)
// done and what to do next.
type UnfinishedOperationError struct {
	line  string
	cause error // why the state cannot be told; nil when it is known
}

func (e *UnfinishedOperationError) Error() string        { return e.line }
func (e *UnfinishedOperationError) Unwrap() error        { return e.cause }
func (e *UnfinishedOperationError) Is(target error) bool { return target == ErrVaultUnfinished }

// unfinishedLine words one refusal. fix ends with the warning its state needs.
func unfinishedLine(vaultPath, verb, outcome, state, fix string, cause error) error {
	return apperr.Caller(&UnfinishedOperationError{
		line: fmt.Sprintf("refusing to %s: %s in %s; %s; %s (vp check --check vault-git-state)",
			verb, state, vaultPath, outcome, fix),
		cause: cause,
	})
}

// cannotTell words a refusal whose state could not be read; it advises no abort.
func cannotTell(vaultPath, verb, outcome, why, fix string, cause error) error {
	return unfinishedLine(vaultPath, verb, outcome, "cannot tell whether a git operation is unfinished ("+why+")", fix, cause)
}

// probeUnfinished runs unfinishedOperation once, taking no lock, and words what
// it found: nil for a vault with nothing unfinished.
func probeUnfinished(vaultPath, verb, outcome string) error {
	op, unmerged, err := unfinishedOperation(vaultPath)
	if err != nil {
		return cannotTell(vaultPath, verb, outcome, err.Error(), "repair the repository", err)
	}
	const abort = " — --abort discards changes to tracked files, so copy them out first"
	switch {
	case op != "":
		return unfinishedLine(vaultPath, verb, outcome, unfinishedState(op), "finish or abort it"+abort, nil)
	case len(unmerged) > 0:
		return unfinishedLine(vaultPath, verb, outcome,
			"conflicted entries are unresolved ("+namePaths(entryPaths(unmerged))+")",
			"resolve or reset them — a reset discards changes to tracked files, so copy them out first", nil)
	}
	return nil
}

// unfinishedState words one of unfinishedOperation's operations.
func unfinishedState(op string) string {
	switch op {
	case "MERGE_HEAD":
		return "a merge is unfinished"
	case "CHERRY_PICK_HEAD":
		return "a cherry-pick is unfinished"
	case "REVERT_HEAD":
		return "a revert is unfinished"
	}
	return op + " is unfinished" // opRebase and opSequencer are already phrases
}

// RefuseWriteToUnfinishedVault is the gate a writer that commits its own write
// runs BEFORE it writes. It refuses while the vault has an unfinished merge,
// cherry-pick, revert, rebase, sequencer or unmerged entries, because a commit
// cannot then be trusted and an --abort can discard the write. It fails closed:
// an unreadable git_enabled, git not available and a broken repository refuse
// too. It passes when the operator disabled git, the vault has no repository,
// or it is nested in another one (vp commits none of these, and their own
// handling stands).
//
// A clean probe takes no lock, so a healthy vault never waits. Anything else is
// probed again under the vault commit lock, which vp's own merges hold, so a
// running one is waited for rather than refused. The lock is released before
// return, so the caller's per-path locks nest under nothing; an operation
// started after the probe is not seen. The caller must hold no vault lock.
func RefuseWriteToUnfinishedVault(vaultPath, verb, outcome string) error {
	if err := RefuseIfGitDisabled(vaultPath, verb); err != nil {
		if errors.Is(err, ErrGitDisabled) {
			return nil
		}
		cfgPath, _ := VaultConfigFilePath()
		return cannotTell(vaultPath, verb, outcome, "git_enabled cannot be read from "+cfgPath, "repair that host config file", err)
	}
	switch state, err := InspectVaultGit(vaultPath); state {
	case VaultNotGit, VaultGitNested:
		return nil
	case VaultGitUnavailable:
		return cannotTell(vaultPath, verb, outcome, "git is not available", "make git available", nil)
	case VaultGitBroken:
		return cannotTell(vaultPath, verb, outcome, fmt.Sprintf("git cannot use the repository: %v", err), "repair the repository", err)
	}
	if probeUnfinished(vaultPath, verb, outcome) == nil {
		return nil
	}
	release, err := vaultlock.Acquire(vaultPath, vaultPath)
	if err != nil {
		return fmt.Errorf("acquire vault commit lock: %w", err)
	}
	defer release()
	return probeUnfinished(vaultPath, verb, outcome)
}

// DeferForUnfinishedVault is the harvest's gate, run in a SessionEnd hook: one
// probe and never the root lock, so the gate cannot make a hook wait. A vp
// merge running at that instant only postpones the harvest. It passes whatever
// it cannot inspect (git disabled or its setting unreadable, no repository, a
// nested, broken or unavailable one): the harvest itself keeps the originals
// there.
func DeferForUnfinishedVault(vaultPath, verb, outcome string) error {
	if RefuseIfGitDisabled(vaultPath, verb) != nil {
		return nil
	}
	if state, _ := InspectVaultGit(vaultPath); state != VaultGitOK {
		return nil
	}
	return probeUnfinished(vaultPath, verb, outcome)
}
