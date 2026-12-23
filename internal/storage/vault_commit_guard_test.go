// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/testutil/gitstate"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// bounded fails, rather than hangs, a call that waits on a lock its own caller
// holds.
func bounded(t *testing.T, what string, f func() error) error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- f() }()
	select {
	case err := <-ch:
		return err
	case <-time.After(time.Minute):
		t.Fatalf("%s: hung on a lock", what)
		return nil
	}
}

// guardVault is a committed vault holding one tracked file, one new file to
// commit and one capture artifact to sweep.
func guardVault(t *testing.T) string {
	t.Helper()
	dir := ccVault(t)
	writeFile(t, dir, "tracked.md", "tracked\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "tracked")
	return dir
}

func gitSnapshot(t *testing.T, dir string) string {
	t.Helper()
	index, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	// Status first: git may refresh the index while it reads it.
	status := gitRun(t, dir, "--no-optional-locks", "status", "--porcelain", "-uall", "--", ".", ":!.vp-locks")
	return gitRun(t, dir, "rev-parse", "HEAD") + "\n" + status + "\n" + string(index)
}

// Every committer refuses in every state, before anything is staged; the lock
// holders do so without taking the lock again.
func TestVaultCommit_RefusedInEveryState(t *testing.T) {
	const newFile = "Projects/p/sessions/2026-12-17-s1-01.md"
	withHeld := func(dir string, f func(*vaultlock.Held) error) error {
		held, err := vaultlock.AcquireHeld(dir, dir)
		if err != nil {
			return err
		}
		defer func() { _ = held.Release() }()
		return f(held)
	}
	committers := map[string]func(dir, head string) error{
		"commit": func(dir, _ string) error {
			_, err := CommitAndPushPaths(dir, "m", []string{newFile}, false)
			return err
		},
		"commit and push": func(dir, _ string) error {
			_, err := CommitAndPushPaths(dir, "m", []string{newFile}, true)
			return err
		},
		"tidy":         func(dir, _ string) error { _, err := TidyVault(dir, false); return err },
		"tidy preview": func(dir, _ string) error { _, err := TidyPreview(dir); return err },
		"sync":         func(dir, _ string) error { _, err := SyncVault(dir, nil); return err },
		"sync preview": func(dir, _ string) error { _, _, err := SyncPreview(dir); return err },
		"held local commit": func(dir, _ string) error {
			return withHeld(dir, func(h *vaultlock.Held) error {
				_, err := commitPathsHeldLocal(h, "m", []string{newFile})
				return err
			})
		},
		"locked commit": func(dir, _ string) error {
			return withHeld(dir, func(h *vaultlock.Held) error {
				_, err := commitPathsLocked(h, defaultCommitLimits, "m", "", []string{newFile})
				return err
			})
		},
		"removals": func(dir, _ string) error {
			_, err := CommitRemovals(dir, "m", []string{"tracked.md"})
			return err
		},
		"prune": func(dir, _ string) error {
			_, _, err := pruneMirrors(dir, []string{"tracked.md"}, false, true, acceptOnly(nil, "tracked\n"))
			return err
		},
		"rename": func(dir, head string) error {
			return withHeld(dir, func(h *vaultlock.Held) error {
				_, err := commitRenameLocked(h, RenameCommit{From: "p", To: "q", ExpectHead: head, Message: "m"})
				return err
			})
		},
		"departure": func(dir, head string) error {
			return withHeld(dir, func(h *vaultlock.Held) error {
				_, err := CommitSplitPurgeLocked(h, SplitPurgeCommit{Slugs: []string{"p"}, ExpectHead: head, Message: "m"})
				return err
			})
		},
	}
	for _, state := range gitstate.States {
		t.Run(state, func(t *testing.T) {
			dir := guardVault(t)
			gitstate.Enter(t, dir, state)
			writeFile(t, dir, newFile, "new\n")
			head := gitRun(t, dir, "rev-parse", "HEAD")
			st, _, err := InspectVaultGitState(dir)
			if err != nil || !strings.Contains(st.Blocks(), "vp makes no commit") {
				t.Errorf("Blocks() = %q, %v", st.Blocks(), err)
			}
			for name, commit := range committers {
				before := gitSnapshot(t, dir)
				err := bounded(t, name, func() error { return commit(dir, head) })
				if !errors.Is(err, ErrVaultUnfinished) {
					t.Errorf("%s: %v, want the unfinished-operation refusal", name, err)
					continue
				}
				verb := name
				switch name {
				case "tidy preview", "sync preview":
					verb = strings.Fields(name)[0]
				case "tidy", "sync":
				default:
					verb = ""
				}
				for _, want := range []string{"refusing to " + verb, "discards changes to tracked files", "vp check --check vault-git-state"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%s: %q lacks %q", name, err, want)
					}
				}
				if after := gitSnapshot(t, dir); after != before {
					t.Errorf("%s changed HEAD, the index or the files:\n%q\n->\n%q", name, before, after)
				}
				if _, err := os.Lstat(filepath.Join(dir, "tracked.md")); err != nil {
					t.Errorf("%s removed a file: %v", name, err)
				}
			}
		})
	}
}

// Tidy and its preview refuse with nothing to sweep too.
func TestTidy_RefusesAnEmptySweepInAnUnfinishedVault(t *testing.T) {
	dir := guardVault(t)
	gitstate.Enter(t, dir, "rebase")
	for name, tidy := range map[string]func() error{
		"tidy":    func() error { _, err := TidyVault(dir, false); return err },
		"preview": func() error { _, err := TidyPreview(dir); return err },
	} {
		if err := tidy(); !errors.Is(err, ErrVaultUnfinished) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A conflicted file is not committed with its markers, and git still knows
// about the revert afterwards.
func TestVaultCommit_NoConflictMarkers_RevertHeadKept(t *testing.T) {
	for _, state := range []string{"rebase", "revert", "unmerged"} {
		dir := guardVault(t)
		end := gitstate.Enter(t, dir, state)
		body := readFile(t, dir, "conflicted")
		if !strings.Contains(body, "<<<<<<<") {
			t.Fatalf("%s fixture has no markers: %q", state, body)
		}
		if _, err := CommitAndPushPaths(dir, "m", []string{"conflicted"}, false); !errors.Is(err, ErrVaultUnfinished) {
			t.Errorf("%s: %v", state, err)
		}
		if got := gitRun(t, dir, "log", "-p", "--all", "-S<<<<<<<", "--format=%s"); got != "" {
			t.Errorf("%s: markers were committed:\n%s", state, got)
		}
		if state == "revert" {
			gitRun(t, dir, "rev-parse", "--verify", "REVERT_HEAD")
		}
		end()
		writeFile(t, dir, "after.md", "after\n")
		res, err := CommitAndPushPaths(dir, "m", []string{"after.md"}, false)
		if err != nil || res.CommitSHA == "" {
			t.Errorf("%s: after the operation ended: %+v, %v", state, res, err)
		}
	}
}

func TestVaultCommit_NotRefused(t *testing.T) {
	commit := func(dir string) error {
		writeFile(t, dir, "n.md", "n\n")
		_, err := CommitAndPushPaths(dir, "m", []string{"n.md"}, false)
		return err
	}
	t.Run("healthy, without the lock being held twice", func(t *testing.T) {
		dir := guardVault(t)
		if err := bounded(t, "removals", func() error {
			if err := os.Remove(filepath.Join(dir, "tracked.md")); err != nil {
				return err
			}
			_, err := CommitRemovals(dir, "m", []string{"tracked.md"})
			return err
		}); err != nil {
			t.Error(err)
		}
		if err := commit(dir); err != nil {
			t.Error(err)
		}
	})
	t.Run("linked worktree", func(t *testing.T) {
		dir := guardVault(t)
		wt := filepath.Join(t.TempDir(), "wt")
		gitRun(t, dir, "worktree", "add", "-q", "--detach", wt)
		gitRun(t, dir, "checkout", "-q", "--detach")
		gitRun(t, wt, "checkout", "-q", "main")
		if err := commit(wt); err != nil {
			t.Error(err)
		}
		gitstate.Enter(t, wt, "rebase")
		if err := commit(wt); !errors.Is(err, ErrVaultUnfinished) {
			t.Errorf("unfinished worktree: %v", err)
		}
	})
	t.Run("no repository", func(t *testing.T) {
		guardVault(t) // isolates HOME
		if err := commit(t.TempDir()); errors.Is(err, ErrVaultUnfinished) {
			t.Error(err)
		}
	})
	t.Run("nested keeps its own refusal", func(t *testing.T) {
		outer := guardVault(t)
		gitstate.Enter(t, outer, "rebase")
		inner := filepath.Join(outer, "inner")
		writeFile(t, inner, "n.md", "n\n")
		err := commit(inner)
		if err == nil || errors.Is(err, ErrVaultUnfinished) {
			t.Errorf("nested: %v", err)
		}
		if err := refuseUnfinishedCommit(inner, "commit", outcomeNotCommitted); err != nil {
			t.Errorf("nested guard: %v", err)
		}
	})
}

// vp's own running merge holds the lock: sync waits for it instead of refusing.
func TestSync_OwnRunningMergeNotRefused(t *testing.T) {
	dir, _ := syncSeedRemote(t)
	end := gitstate.Enter(t, dir, "merge")
	release, err := vaultlock.Acquire(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := SyncVault(dir, []string{"origin"}); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("returned while the merge held the lock: %v", err)
	case <-time.After(time.Second):
	}
	end()
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := bounded(t, "sync", func() error { return <-done }); err != nil {
		t.Errorf("sync: %v", err)
	}
}

// Lifecycle commands refuse before they write, in the states git's own marker
// files do not show.
func TestLifecycle_RefuseBeforeWriting(t *testing.T) {
	for _, state := range []string{"sequencer", "unmerged"} {
		t.Run(state, func(t *testing.T) {
			check := func(t *testing.T, vault string, run func() error) {
				t.Helper()
				gitstate.Enter(t, vault, state)
				before := gitSnapshot(t, vault)
				err := run()
				if !errors.Is(err, ErrVaultUnfinished) || !strings.Contains(err.Error(), "nothing was changed") {
					t.Errorf("err = %v", err)
				}
				if after := gitSnapshot(t, vault); after != before {
					t.Error("the vault changed")
				}
				if markerFound(t, vault) {
					t.Error("a pending marker was left")
				}
			}
			t.Run("copy", func(t *testing.T) {
				f := newCopyFix(t)
				check(t, f.V, func() error { _, err := ApplyCopy(f.req("p")); return err })
			})
			t.Run("delete", func(t *testing.T) {
				f := newDelFixture(t, "origin")
				f.copyToB(t)
				f.pushB(t)
				check(t, f.Dir, func() error { _, err := PlanDelete(f.Dir, f.movedReq()); return err })
			})
			t.Run("rename", func(t *testing.T) {
				f := newRenFix(t)
				check(t, f.V, func() error { _, err := ApplyRename(f.req()); return err })
			})
			t.Run("vault id", func(t *testing.T) {
				v := identityVault(t, "origin")
				check(t, v.Dir, func() error {
					_, err := BackfillVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal"})
					return err
				})
			})
		})
	}
}

// A capture commit and a scaffold commit that meet the guard are skips, not
// failures, and say what stays on disk.
func TestLateCommitters_Skip(t *testing.T) {
	t.Run("capture", func(t *testing.T) {
		dir := ccVault(t)
		ccWriteOwned(t, dir)
		old := captureCommitAfterScanHook
		captureCommitAfterScanHook = func() { gitstate.Enter(t, dir, "rebase") }
		defer func() { captureCommitAfterScanHook = old }()
		res, err := CommitOwnedCaptureArtifacts(dir, []string{ccNote})
		if err != nil || res.Committed || !strings.Contains(res.Skipped, "a rebase is unfinished") {
			t.Errorf("res = %+v, err = %v", res, err)
		}
	})
	t.Run("scaffold", func(t *testing.T) {
		dir := guardVault(t)
		layScaffold(t, dir, "p")
		gitstate.Enter(t, dir, "rebase")
		sc, err := CommitProjectScaffold(dir, "p", ScaffoldCommitOptions{IncludeStamp: true, Wrote: true})
		if err != nil || sc.Committed || !strings.Contains(sc.Skipped, "the files are written but not committed") {
			t.Errorf("sc = %+v, err = %v", sc, err)
		}
	})
	t.Run("vault init", func(t *testing.T) {
		dir := guardVault(t)
		gitstate.Enter(t, dir, "rebase")
		if err := ReconcileVaultGitignore(dir); err != nil {
			t.Fatal(err)
		}
		sc, err := CommitVaultInit(dir, VaultInitCommitOptions{Wrote: true})
		if err != nil || sc.Committed || !strings.Contains(sc.Skipped, "the files are written but not committed") {
			t.Errorf("sc = %+v, err = %v", sc, err)
		}
	})
}
