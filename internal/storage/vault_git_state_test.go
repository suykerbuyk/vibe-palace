// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// gitMay runs git and ignores its exit status: a conflicting merge, rebase or
// cherry-pick exits non-zero by design.
func gitMay(dir string, args ...string) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	_ = cmd.Run()
}

// stateRepo is a repository with main and side conflicting on c.md, side two
// commits ahead.
func stateRepo(t *testing.T) string {
	t.Helper()
	dir := initTestRepo(t)
	commit := func(rel, content string) {
		writeFile(t, dir, rel, content)
		gitRun(t, dir, "add", "-A")
		gitRun(t, dir, "commit", "-q", "-m", rel+" "+content)
	}
	commit("c.md", "base\n")
	gitRun(t, dir, "checkout", "-q", "-b", "side")
	commit("c.md", "side\n")
	commit("s.md", "side two\n")
	gitRun(t, dir, "checkout", "-q", "main")
	commit("c.md", "main\n")
	return dir
}

// leaveState drives stateRepo into one unfinished state.
var leaveState = map[string]func(t *testing.T, dir string){
	"": func(*testing.T, string) {},
	GitStateMerge: func(_ *testing.T, dir string) {
		gitMay(dir, "merge", "side")
	},
	GitStateCherryPick: func(_ *testing.T, dir string) {
		gitMay(dir, "cherry-pick", "side~1")
	},
	GitStateRevert: func(t *testing.T, dir string) {
		writeFile(t, dir, "c.md", "main two\n")
		gitRun(t, dir, "commit", "-q", "-am", "main two")
		gitMay(dir, "revert", "--no-edit", "HEAD~1")
	},
	GitStateRebase: func(_ *testing.T, dir string) {
		gitMay(dir, "rebase", "side")
	},
	GitStateSequencer: func(t *testing.T, dir string) {
		gitMay(dir, "cherry-pick", "side~1", "side")
		writeFile(t, dir, "c.md", "resolved\n")
		gitRun(t, dir, "add", "c.md")
		gitRun(t, dir, "commit", "-q", "-m", "concluded")
	},
	GitStateUnmerged: func(_ *testing.T, dir string) {
		gitMay(dir, "cherry-pick", "-n", "side~1")
	},
}

func inspect(t *testing.T, dir string) VaultGitState {
	t.Helper()
	s, skip, err := InspectVaultGitState(dir)
	if err != nil || skip != "" {
		t.Fatalf("InspectVaultGitState: skip=%q err=%v", skip, err)
	}
	return s
}

func ageLock(t *testing.T, lock string, age time.Duration) {
	t.Helper()
	when := time.Now().Add(-age)
	if err := os.Chtimes(lock, when, when); err != nil {
		t.Fatal(err)
	}
}

func TestVaultGitState_EachState(t *testing.T) {
	for kind, leave := range leaveState {
		t.Run("kind="+kind, func(t *testing.T) {
			dir := stateRepo(t)
			leave(t, dir)
			s := inspect(t, dir)
			if s.Kind != kind {
				t.Fatalf("Kind = %q, want %q", s.Kind, kind)
			}
			if (kind == "") != (s.Title() == "" && s.Blocks() == "" && s.Recovery(dir, "r") == nil) {
				t.Errorf("title, blocks and recovery do not match kind %q", kind)
			}
			if kind == GitStateUnmerged && !slices.Equal(s.Unmerged, []string{"c.md", "c.md", "c.md"}) && !slices.Equal(s.Unmerged, []string{"c.md"}) {
				t.Errorf("Unmerged = %v", s.Unmerged)
			}
		})
	}
}

// Every recovery that can --abort says to save the work first, and the ones
// that move HEAD back keep the current commits first.
func TestVaultGitState_RecoveryOrder(t *testing.T) {
	const root, rescue = "/v a", "vp-rescue-x"
	for _, kind := range []string{GitStateMerge, GitStateCherryPick, GitStateRevert, GitStateRebase, GitStateSequencer, GitStateUnmerged} {
		text := strings.Join(VaultGitState{Kind: kind}.Recovery(root, rescue), "\n")
		save := strings.Index(text, "copy every staged, unstaged and untracked file")
		if save < 0 || !strings.Contains(text, "`git -C '/v a' status`") || !strings.Contains(text, "diff --cached`") || !strings.Contains(text, "' diff`") {
			t.Errorf("%s: no save step:\n%s", kind, text)
		}
		for _, destructive := range []string{"--abort`", "restore --staged --worktree", "checkout -- <path>", "restore --staged -- <path>", "restore -- <path>"} {
			if i := strings.Index(text, destructive); i >= 0 && i < save {
				t.Errorf("%s: %q comes before the save step:\n%s", kind, destructive, text)
			}
		}
		if kind != GitStateUnmerged {
			unstage := strings.Index(text, "restore --staged -- <path>`")
			drop := strings.Index(text, "restore -- <path>`")
			on := strings.Index(text, "--continue`")
			if kind == GitStateMerge {
				on = strings.Index(text, "' commit`")
			}
			if unstage < 0 || drop < 0 || unstage > on || drop > on || !strings.Contains(text, "only once copied out") {
				t.Errorf("%s: the steps to go on must first clear the index and unstaged edits:\n%s", kind, text)
			}
		}
		keep := strings.Index(text, "branch "+rescue+" HEAD`")
		switch kind {
		case GitStateCherryPick, GitStateRevert, GitStateSequencer, GitStateRebase:
			if keep < 0 || keep > strings.Index(text, "--continue`") || keep > strings.Index(text, "--abort`") {
				t.Errorf("%s: the rescue branch must come before --continue and --abort:\n%s", kind, text)
			}
		}
		if kind == GitStateRebase && !strings.HasPrefix(text, "vp commits may sit on the detached HEAD.") {
			t.Errorf("the rebase recovery must say that first:\n%s", text)
		}
	}
}

func TestVaultGitState_YoungLockPasses_OldLockIsAged(t *testing.T) {
	dir := stateRepo(t)
	if s := inspect(t, dir); s.LockPath != "" || s.LockAged() {
		t.Fatalf("no lock: %+v", s)
	}
	lock := plantIndexLock(t, dir)
	if s := inspect(t, dir); s.LockPath == "" || s.LockAged() {
		t.Errorf("a new lock: %+v", s)
	}
	ageLock(t, lock, 6*time.Minute)
	if s := inspect(t, dir); !s.LockAged() {
		t.Errorf("a six-minute lock is not aged: %+v", s)
	}
	ageLock(t, lock, -time.Hour)
	if s := inspect(t, dir); s.LockAge != 0 || s.LockAged() {
		t.Errorf("a future mtime must read as new: %+v", s)
	}
}

func TestVaultGitState_PendingMarkerRaisesTheThreshold(t *testing.T) {
	dir := stateRepo(t)
	held := lockDir(t, dir)
	if err := writeLifecycleMarker(held, lifecycleMarker{Command: copyCommand, RunID: "r", Parent: gitRun(t, dir, "rev-parse", "HEAD"), Rerun: "x"}); err != nil {
		t.Fatal(err)
	}
	lock := plantIndexLock(t, dir)
	ageLock(t, lock, 20*time.Minute)
	if s := inspect(t, dir); !s.LifecyclePending || s.LockAged() {
		t.Errorf("20 min under a pending marker: %+v", s)
	}
	ageLock(t, lock, 36*time.Minute)
	if s := inspect(t, dir); !s.LockAged() {
		t.Errorf("36 min under a pending marker is aged: %+v", s)
	}
}

func TestVaultGitState_LinkedWorktree(t *testing.T) {
	dir := stateRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, dir, "worktree", "add", "-q", "-b", "other", wt, "main")
	gitMay(wt, "merge", "side")
	lock := filepath.Join(gitRun(t, wt, "rev-parse", "--absolute-git-dir"), "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := inspect(t, wt)
	if s.Kind != GitStateMerge || s.LockPath == "" || !strings.Contains(s.LockPath, "worktrees") {
		t.Errorf("state of a linked worktree: %+v", s)
	}
}

func TestVaultGitState_WritesNothingAndKeepsState(t *testing.T) {
	dir := stateRepo(t)
	leaveState[GitStateMerge](t, dir)
	lock := plantIndexLock(t, dir)
	ageLock(t, lock, time.Hour)
	snapshot := func() (out [][]byte) {
		for _, rel := range []string{".git/index", ".git/MERGE_HEAD", "c.md"} {
			b, err := os.ReadFile(filepath.Join(dir, rel))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, b)
		}
		fi, err := os.Stat(lock)
		if err != nil {
			t.Fatal(err)
		}
		return append(out, []byte(fi.ModTime().String()))
	}
	before := snapshot()
	inspect(t, dir)
	for i, after := range snapshot() {
		if !bytes.Equal(before[i], after) {
			t.Errorf("the probe changed item %d", i)
		}
	}
}

func TestVaultGitState_SkipsAndErrors(t *testing.T) {
	t.Run("not a repository", func(t *testing.T) {
		initTestRepo(t) // isolates git's config
		if _, skip, err := InspectVaultGitState(t.TempDir()); err != nil || skip == "" {
			t.Errorf("skip=%q err=%v", skip, err)
		}
	})
	t.Run("nested", func(t *testing.T) {
		dir := stateRepo(t)
		sub := filepath.Join(dir, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, skip, err := InspectVaultGitState(sub); err != nil || !strings.Contains(skip, "inside another") {
			t.Errorf("skip=%q err=%v", skip, err)
		}
	})
	t.Run("broken index", func(t *testing.T) {
		dir := stateRepo(t)
		writeFile(t, dir, ".git/index", "not an index")
		if _, skip, err := InspectVaultGitState(dir); err == nil || skip != "" {
			t.Errorf("a probe that fails must be an error: skip=%q err=%v", skip, err)
		}
	})
}

// failGit puts a git first on PATH that fails any call with arg among its
// arguments; every other call is the real git's.
func failGit(t *testing.T, arg string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub git is a shell script")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not in PATH")
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = " + arg + " ]; then echo 'fatal: stub failure' >&2; exit 128; fi\ndone\nexec " + shellQuote(real) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The guard's refusals, word for word, and its probe order: an operation is
// named before the unmerged entries it left.
func TestRefuseOperationInProgress_EveryRefusalIsUnchanged(t *testing.T) {
	const tail = " is in progress in the vault and vp did not start it; nothing was touched — conclude or abort it by hand first"
	for kind, want := range map[string]string{
		GitStateMerge:      "refusing to pull: a merge (MERGE_HEAD)" + tail,
		GitStateCherryPick: "refusing to pull: a cherry-pick (CHERRY_PICK_HEAD)" + tail,
		GitStateRevert:     "refusing to pull: a revert (REVERT_HEAD)" + tail,
		GitStateRebase:     "refusing to pull: a rebase" + tail,
		GitStateSequencer:  "refusing to pull: a multi-commit cherry-pick or revert (sequencer)" + tail,
		GitStateUnmerged:   "refusing to pull: the index holds conflicted entries vp did not create (",
	} {
		t.Run(kind, func(t *testing.T) {
			dir := stateRepo(t)
			leaveState[kind](t, dir)
			err := refuseOperationInProgress(dir, "pull")
			var unsafe *vaultTreeUnsafeError
			if !errors.As(err, &unsafe) || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("refusal = %v\nwant %s", err, want)
			}
		})
	}
	if err := refuseOperationInProgress(stateRepo(t), "pull"); err != nil {
		t.Errorf("a healthy repository is refused: %v", err)
	}
}

func TestRefuseOperationInProgress_CannotTell(t *testing.T) {
	const head = "refusing to pull: cannot tell whether a git operation is in progress, so nothing was touched: "
	for arg, want := range map[string]string{
		"MERGE_HEAD": head + "locate MERGE_HEAD: ",
		"sequencer":  head + "locate sequencer: ",
		"ls-files":   head + "list unmerged paths: ",
	} {
		t.Run(arg, func(t *testing.T) {
			dir := stateRepo(t)
			failGit(t, arg)
			err := refuseOperationInProgress(dir, "pull")
			var unsafe *vaultTreeUnsafeError
			if !errors.As(err, &unsafe) || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("refusal = %v\nwant %s...", err, want)
			}
			if _, _, err := InspectVaultGitState(dir); err == nil {
				t.Error("the report passes over a probe that failed")
			}
		})
	}
}

func TestVaultGitState_RunningMerge(t *testing.T) {
	dir := stateRepo(t)
	leaveState[GitStateMerge](t, dir)
	head := filepath.Join(dir, ".git", "MERGE_HEAD")
	if s := inspect(t, dir); !s.MergeMayBeRunning() {
		t.Errorf("a new merge: %+v", s)
	}
	ageLock(t, head, vpStateAge-30*time.Second)
	if s := inspect(t, dir); !s.MergeMayBeRunning() {
		t.Errorf("inside the margin: %+v", s)
	}
	ageLock(t, head, vpStateAge+time.Minute)
	if s := inspect(t, dir); s.MergeMayBeRunning() || s.Kind != GitStateMerge {
		t.Errorf("past the margin: %+v", s)
	}
	ageLock(t, head, 0)
	if err := os.MkdirAll(filepath.Join(dir, ".git", "sequencer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if s := inspect(t, dir); s.MergeMayBeRunning() {
		t.Errorf("a merge beside a sequencer is not vp's: %+v", s)
	}
}

// The window covers the capped calls vp makes while it owns MERGE_HEAD: the merge deadline and
// every capped git call of mergeFetchedTip's conflict branch through `merge
// --abort`.
func TestVaultGitState_RunningWindowCoversVpsMerge(t *testing.T) {
	caps := []time.Duration{
		5 * time.Second,  // operationInProgress: MERGE_HEAD
		30 * time.Second, // unmergedPathsZ
		10 * time.Second, // migratedInTree: ls-files
		10 * time.Second, // migratedInTree: cat-file
		30 * time.Second, // dropDerivedPaths: update-index
		gitCommitTimeout, // commit --no-edit
		gitPathTimeout,   // the index.lock note on a failure
		5 * time.Second,  // shortTip
		10 * time.Second, // merge --abort
	}
	longest := mergeTimeout
	for _, c := range caps {
		longest += c
	}
	if vpStateAge < longest {
		t.Errorf("window %s is shorter than the %s of capped calls vp makes while it owns MERGE_HEAD", vpStateAge, longest)
	}
}

// Only a merge is given the running window: vp starts no other operation.
func TestVaultGitState_OnlyAMergeMayBeRunning(t *testing.T) {
	for _, kind := range []string{GitStateCherryPick, GitStateRevert, GitStateRebase, GitStateSequencer, GitStateUnmerged} {
		dir := stateRepo(t)
		leaveState[kind](t, dir)
		if s := inspect(t, dir); s.MergeMayBeRunning() {
			t.Errorf("%s: %+v", kind, s)
		}
	}
}
