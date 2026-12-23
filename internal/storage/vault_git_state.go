// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

// The report half of the vault's git state: what `vp check` and the bootstrap
// say about a vault left mid-operation or holding an old index.lock. It reads
// only. The probes are the merge guard's own (unfinishedOperation), so a report
// and a refusal cannot disagree.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Kinds of unfinished git state (VaultGitState.Kind).
const (
	GitStateMerge      = "merge"
	GitStateCherryPick = "cherry-pick"
	GitStateRevert     = "revert"
	GitStateRebase     = "rebase"
	GitStateSequencer  = "sequencer"
	GitStateUnmerged   = "unmerged"
)

// vpStateAge is how old index.lock or MERGE_HEAD may be while it can still be
// vp's own, at work. A younger one is not reported as left behind. While a
// lifecycle marker is pending, its bulk steps may run for lifecycleBulkTimeout,
// so that is added for the lock.
//
// For a merge, the budget is the capped calls vp makes while it owns MERGE_HEAD,
// from mergeFetchedTip through `merge --abort`: the merge 120 s (mergeTimeout); the operation probe
// 5; unmerged paths 30; the derived heal's marker reads 10+10, index removal 30
// and `commit --no-edit` 10; the note on a failure that names index.lock 10;
// the tip 5; the abort 10. That is 240 s, and 290 s with gitproc's 5 s wait on
// each of the ten calls. No git call repeats per file. The heal does delete
// each derived file through vaultfs.Delete, which waits on that path's advisory
// lock with no deadline, so no fixed sum holds while another writer holds one.
const vpStateAge = 5 * time.Minute

// VaultGitState is what InspectVaultGitState found.
type VaultGitState struct {
	// Kind is one of the GitState* kinds, or "" when nothing is unfinished.
	Kind string
	// Unmerged holds the conflicted paths when Kind is GitStateUnmerged.
	Unmerged []string
	// MergeAge is how old MERGE_HEAD is, when Kind is GitStateMerge.
	MergeAge time.Duration
	// LockPath is the index.lock that exists, or "".
	LockPath string
	LockAge  time.Duration
	// LifecyclePending: a vault lifecycle command is unfinished or running.
	LifecyclePending bool
}

// LockAged reports a lock old enough to report. Age says nothing about whether
// a process holds it, so it is never called stale.
func (s VaultGitState) LockAged() bool {
	limit := vpStateAge
	if s.LifecyclePending {
		limit += lifecycleBulkTimeout
	}
	return s.LockPath != "" && s.LockAge > limit
}

// Recovery is what a person does about an unfinished state in the vault at
// root, in order. vp runs none of it. rescue is the branch name it offers for
// the current commits.
func (s VaultGitState) Recovery(root, rescue string) []string {
	git := "git -C " + shellQuote(root) + " "
	cmd := func(args string) string { return "`" + git + args + "`" }
	save := "save your work: run " + cmd("status") + ", " + cmd("diff --cached") + " and " + cmd("diff") +
		", and copy every staged, unstaged and untracked file you want to keep out of the vault."
	beforeAbort := "Before you continue, commit or --abort, " + save + " An abort can discard staged changes, and unstaged ones too."
	// --continue and commit take the whole index, and rebase refuses over any
	// unstaged edit.
	beforeGoingOn := "To continue or commit, first unstage your own files, which would otherwise go into the commit: " + cmd("restore --staged -- <path>") +
		". If git then refuses over local changes (a rebase does over any unstaged edit), drop them with " + cmd("restore -- <path>") +
		", only once copied out, and copy your files back afterwards."
	keep := "First keep the current commits: " + cmd("branch "+rescue+" HEAD") + "."

	switch s.Kind {
	case GitStateMerge:
		return []string{
			"If a vp pull or sync is still running, wait for it to end first. " + beforeAbort,
			beforeGoingOn,
			"Then finish the merge (resolve the files, " + cmd("add <path>") + ", " + cmd("commit") + ") or drop it: " + cmd("merge --abort") + ".",
			"If git refuses the abort because a file is not up to date, copy that file out, restore it with " + cmd("checkout -- <path>") + " and abort again.",
		}
	case GitStateCherryPick:
		return []string{keep, beforeAbort, beforeGoingOn,
			"Then resolve the files, " + cmd("add <path>") + " and " + cmd("cherry-pick --continue") + ", or drop it: " + cmd("cherry-pick --abort") + "."}
	case GitStateRevert:
		return []string{keep, beforeAbort, beforeGoingOn,
			"Then resolve the files, " + cmd("add <path>") + " and " + cmd("revert --continue") + ", or drop it: " + cmd("revert --abort") + "."}
	case GitStateSequencer:
		return []string{keep, beforeAbort, beforeGoingOn,
			cmd("status") + " says whether it is a cherry-pick or a revert. Then " + cmd("cherry-pick --continue") + " or " + cmd("cherry-pick --abort") +
				" (" + cmd("revert --continue") + " or " + cmd("revert --abort") + " for a revert).",
			"A commit made after the sequence stopped stays on " + rescue + " if the abort rewinds past it."}
	case GitStateRebase:
		return []string{
			"vp commits may sit on the detached HEAD. FIRST look: " + cmd("log --oneline -20 HEAD") + ", and keep them: " + cmd("branch "+rescue+" HEAD") + ".",
			beforeAbort,
			beforeGoingOn,
			"Only then " + cmd("rebase --continue") + " (after resolving) or " + cmd("rebase --abort") + ".",
			"After an abort, bring back any commit that is only on " + rescue + " with " + cmd("cherry-pick <sha>") + ".",
		}
	case GitStateUnmerged:
		return []string{
			"Before changing anything, " + save,
			"Then resolve each file and " + cmd("add <path>") + ". To discard a file's changes instead, only after you have copied it out: " +
				cmd("restore --staged --worktree -- <path>") + ".",
		}
	}
	return nil
}

// MergeMayBeRunning reports a merge young enough to be a vp pull still at
// work, with nothing else found. A young index.lock beside it is that merge's
// own; an old one is a finding of its own.
func (s VaultGitState) MergeMayBeRunning() bool {
	return s.Kind == GitStateMerge && s.MergeAge < vpStateAge && !s.LockAged()
}

// LockGuidance is how to check the lock's holder and clear it.
func (s VaultGitState) LockGuidance() string {
	return indexLockGuidance(s.LockPath, s.LockAge, runtime.GOOS)
}

// Title names the unfinished state, "" when there is none.
func (s VaultGitState) Title() string {
	switch s.Kind {
	case GitStateMerge:
		return "a merge (MERGE_HEAD) is unfinished"
	case GitStateCherryPick:
		return "a cherry-pick (CHERRY_PICK_HEAD) is unfinished"
	case GitStateRevert:
		return "a revert (REVERT_HEAD) is unfinished"
	case GitStateRebase:
		return "a rebase is unfinished"
	case GitStateSequencer:
		return "a multi-commit cherry-pick or revert (sequencer) is unfinished"
	case GitStateUnmerged:
		return "the index holds unmerged files with no operation marker (" + namePaths(s.Unmerged) + ")"
	}
	return ""
}

// Blocks says what the state does to vp's writes. Git does not refuse a commit
// in every state, and a commit that goes through there is the hazard.
func (s VaultGitState) Blocks() string {
	switch s.Kind {
	case GitStateMerge, GitStateCherryPick:
		return "git refuses vp's commits, and vp pull and sync refuse"
	case GitStateRevert:
		return "vp pull and sync refuse; a vp commit can still succeed, and git then forgets the revert"
	case GitStateRebase:
		return "vp pull and sync refuse; vp commits can still succeed on the detached HEAD, where --abort orphans them"
	case GitStateSequencer:
		return "vp pull and sync refuse; vp commits can still succeed on top of the half-done sequence"
	case GitStateUnmerged:
		return "vp pull and sync refuse; vp commits of other files can still succeed"
	}
	return ""
}

// InspectVaultGitState reads the unfinished git state of the vault at root.
// skip, when not empty, is why there is nothing to read: the vault is not its
// own git repository, or the host disables git. It takes no lock and writes
// nothing.
func InspectVaultGitState(root string) (s VaultGitState, skip string, err error) {
	if err := RefuseIfGitDisabled(root, "read the vault's git state"); err != nil {
		if errors.Is(err, ErrGitDisabled) {
			return s, "git is disabled on this host", nil
		}
		return s, "", err
	}
	switch state, gerr := InspectVaultGit(root); state {
	case VaultGitOK:
	case VaultNotGit:
		return s, "the vault is not a git repository", nil
	case VaultGitNested:
		return s, "the vault is inside another git repository", nil
	default:
		if gerr == nil {
			gerr = errors.New("git is not available")
		}
		return s, "", fmt.Errorf("git cannot read the vault's repository: %w", gerr)
	}

	op, entries, err := unfinishedOperation(root)
	if err != nil {
		return s, "", err
	}
	switch op {
	case "":
		if len(entries) > 0 {
			s.Kind, s.Unmerged = GitStateUnmerged, entryPaths(entries)
		}
	case "MERGE_HEAD":
		s.Kind = GitStateMerge
	case "CHERRY_PICK_HEAD":
		s.Kind = GitStateCherryPick
	case "REVERT_HEAD":
		s.Kind = GitStateRevert
	case opRebase:
		s.Kind = GitStateRebase
	case opSequencer:
		s.Kind = GitStateSequencer
	default:
		return s, "", fmt.Errorf("unknown git operation %q", op)
	}

	lock, err := indexLockPath(root)
	if err != nil {
		return s, "", err
	}
	switch fi, err := os.Lstat(lock); {
	case err == nil:
		s.LockPath, s.LockAge = lock, max(time.Since(fi.ModTime()), 0)
	case !errors.Is(err, fs.ErrNotExist):
		return s, "", fmt.Errorf("stat %s: %w", lock, err)
	}
	if s.Kind == GitStateMerge {
		if err := s.readMergeAge(root); err != nil {
			return s, "", err
		}
	}
	// An unreadable marker still means a lifecycle command did not finish.
	_, s.LifecyclePending, _ = readLifecycleMarker(root)
	return s, "", nil
}

// readMergeAge sets MergeAge from MERGE_HEAD's mtime. A merge beside a
// sequencer is not one vp started (its guard refuses over a sequencer), so it
// is given no young age; a MERGE_HEAD gone since the probe is no merge.
func (s *VaultGitState) readMergeAge(root string) error {
	p, err := gitCmd(root, gitPathTimeout, "rev-parse", "--git-path", "MERGE_HEAD")
	if err != nil {
		return fmt.Errorf("locate MERGE_HEAD: %w", err)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		s.Kind = ""
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", p, err)
	}
	seq, err := sequencerInProgress(root)
	if err != nil {
		return err
	}
	if seq {
		s.MergeAge = vpStateAge
		return nil
	}
	s.MergeAge = max(time.Since(fi.ModTime()), 0)
	return nil
}
