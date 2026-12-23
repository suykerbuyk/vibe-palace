// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// These tests pin that a git command failing on a left-over index.lock names
// the lock and how to check it, that vp never removes it, and that copy and
// delete refuse on it before they write their marker.

func plantIndexLock(t *testing.T, root string) string {
	t.Helper()
	lock := filepath.Join(root, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return lock
}

// assertLockNamed: err carries the guidance, and the lock is still there.
func assertLockNamed(t *testing.T, err error, lock string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error over a planted index.lock")
	}
	for _, want := range []string{"index.lock exists (", "cannot write the index", "check with `", "vp never removes it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
	if !pathPresent(lock) {
		t.Errorf("%s was removed", lock)
	}
}

func assertNotAnnotated(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("the git command did not fail")
	}
	if strings.Contains(err.Error(), "vp never removes it") {
		t.Errorf("a failure the lock did not cause is annotated:\n%v", err)
	}
}

// lockedChange is a repository with one staged new file and a planted lock.
func lockedChange(t *testing.T) (dir, lock string) {
	t.Helper()
	dir = staleStatVault(t, 1)
	writeFile(t, dir, "new.md", "new\n")
	gitRun(t, dir, "add", "new.md")
	return dir, plantIndexLock(t, dir)
}

func TestIndexLock_GitFailureNamesTheLockAndTheCheck(t *testing.T) {
	dir, lock := lockedChange(t)
	_, err := CommitAndPushPaths(dir, "m", []string{"new.md"}, false)
	assertLockNamed(t, err, lock)
	var ge *GitError
	if !errors.As(err, &ge) {
		t.Errorf("the error is no longer a *GitError: %T", err)
	}
}

func TestIndexLock_UnrelatedGitFailureIsNotAnnotated(t *testing.T) {
	t.Run("the lock exists and git does not name it", func(t *testing.T) {
		dir, _ := lockedChange(t)
		_, err := gitCmd(dir, time.Minute, "cat-file", "-t", "no-such-object")
		assertNotAnnotated(t, err)
	})
	t.Run("git names index.lock and there is no lock", func(t *testing.T) {
		dir := staleStatVault(t, 1)
		_, err := gitCmd(dir, time.Minute, "cat-file", "-t", "index.lock")
		if err == nil || !strings.Contains(err.Error(), "index.lock") {
			t.Fatalf("the fixture's git error does not name index.lock: %v", err)
		}
		assertNotAnnotated(t, err)
	})
}

func TestIndexLock_LinkedWorktreeNamesItsOwnLock(t *testing.T) {
	dir := staleStatVault(t, 1)
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, dir, "worktree", "add", "-q", "-b", "side", wt)
	admin := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
	lock := filepath.Join(admin, "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, wt, "new.md", "new\n")
	_, err := gitCmd(wt, time.Minute, "add", "new.md")
	assertLockNamed(t, err, lock)
	if !strings.Contains(err.Error(), filepath.Join("worktrees", "wt", "index.lock")) {
		t.Errorf("the worktree's own lock is not the one named:\n%v", err)
	}
}

func TestIndexLockGuidance_PerOS(t *testing.T) {
	const path = "/v a/it's/.git/index.lock"
	for goos, want := range map[string][]string{
		"linux":   {"`pgrep -af git`", "`rm " + shellQuote(path) + "`"},
		"darwin":  {"`pgrep -fl git`", "`rm " + shellQuote(path) + "`"},
		"windows": {"`Get-Process git*`", "`Remove-Item -LiteralPath '/v a/it''s/.git/index.lock'`"},
	} {
		got := indexLockGuidance(path, 90*time.Second, goos)
		for _, w := range append(want, path+" exists (1m30s old)", "Then follow this command's own recovery steps, or re-run it if it gives none.") {
			if !strings.Contains(got, w) {
				t.Errorf("%s: missing %q in %s", goos, w, got)
			}
		}
	}
	if got := indexLockGuidance(path, -time.Hour, "linux"); !strings.Contains(got, "(0s old)") {
		t.Errorf("a future mtime is not read as new: %s", got)
	}
}

func TestIndexLock_StdinCommitNamesTheLock(t *testing.T) {
	dir, lock := lockedChange(t)
	_, _, err := gitCmdStdin(dir, time.Minute, "message\n", "commit", "-q", "-F", "-")
	assertLockNamed(t, err, lock)
	var ge *GitError
	if !errors.As(err, &ge) {
		t.Errorf("the error is no longer a *GitError: %T", err)
	}
}

func TestIndexLock_UpdateIndexRollbackNamesTheLock(t *testing.T) {
	t.Run("force-remove", func(t *testing.T) {
		dir, lock := lockedChange(t)
		assertLockNamed(t, restoreIndexEntries(dir, []string{"new.md"}, nil), lock)
	})
	t.Run("index-info", func(t *testing.T) {
		dir := staleStatVault(t, 1)
		const rel = "Projects/bulk/sessions/2026-12-01-n0000-01.md"
		before, err := indexEntriesFor(dir, []string{rel})
		if err != nil {
			t.Fatal(err)
		}
		gitRun(t, dir, "rm", "-q", "--cached", rel)
		lock := plantIndexLock(t, dir)
		assertLockNamed(t, restoreIndexEntries(dir, []string{rel}, before), lock)
	})
}

func TestIndexLock_GitAddNamesTheLock(t *testing.T) {
	for name, add := range map[string]func(string, ...string) error{"add": GitAdd, "add -f": GitAddForce} {
		t.Run(name, func(t *testing.T) {
			dir, lock := lockedChange(t)
			writeFile(t, dir, "more.md", "more\n")
			assertLockNamed(t, add(dir, "more.md"), lock)
		})
	}
}

func TestCopy_PreexistingLockRefusesBeforeTheMarker(t *testing.T) {
	f := newCopyFix(t)
	head := gitRun(t, f.V, "rev-parse", "HEAD")
	lock := plantIndexLock(t, f.V)
	for _, dry := range []bool{true, false} {
		req := f.req("p")
		req.DryRun = dry
		_, err := ApplyCopy(req)
		assertLockNamed(t, err, lock)
		if !errors.Is(err, ErrCopyRefused) {
			t.Errorf("dry=%v: not a refusal: %v", dry, err)
		}
		assertCopyAbsent(t, f, head, "p")
	}
}

func TestDelete_PreexistingLockRefusesBeforeTheMarker(t *testing.T) {
	f := newDelFixture(t, "origin")
	head := f.head(t)
	lock := plantIndexLock(t, f.Dir)
	req := DeleteRequest{Projects: []string{"p"}, Discard: true}
	_, err := PlanDelete(f.Dir, req)
	assertLockNamed(t, err, lock)
	_, err = ApplyDelete(f.Dir, req)
	assertLockNamed(t, err, lock)
	if f.head(t) != head || markerFound(t, f.Dir) || !pathPresent(filepath.Join(f.Dir, "Projects/p")) {
		t.Error("the refused delete changed the vault or left its marker")
	}
}

func TestCopy_RerunOverLockNamesItAndKeepsIt(t *testing.T) {
	f := newCopyFix(t)
	withCopyHook(t, func(stage string, i int, _ string) error {
		if stage == "copied" && i == 1 {
			return errCopySimulatedKill
		}
		return nil
	})
	if _, err := ApplyCopy(f.req("p")); !errors.Is(err, errCopySimulatedKill) {
		t.Fatalf("err = %v", err)
	}
	copyTestHook = nil
	lock := plantIndexLock(t, f.V)
	_, err := ApplyCopy(f.req("p"))
	assertLockNamed(t, err, lock)
	if !markerFound(t, f.V) {
		t.Error("the marker of the unfinished run is gone")
	}
}

func TestDelete_RerunOverLockNamesItAndKeepsIt(t *testing.T) {
	f := newDelFixture(t, "origin")
	seam(t, &deleteAfterRecords, func() error { return errKilled })
	req := DeleteRequest{Projects: []string{"p"}, Discard: true}
	if _, err := ApplyDelete(f.Dir, req); !errors.Is(err, errKilled) {
		t.Fatalf("err = %v", err)
	}
	deleteAfterRecords = func() error { return nil }
	lock := plantIndexLock(t, f.Dir)
	_, err := ApplyDelete(f.Dir, req)
	assertLockNamed(t, err, lock)
	if !markerFound(t, f.Dir) {
		t.Error("the marker of the unfinished run is gone")
	}
}

// A redo that only publishes needs no index, so a lock does not stop it.
func TestCopy_RedoPublishSucceedsWithALockPresent(t *testing.T) {
	f := newCopyFix(t)
	withCopyHook(t, func(stage string, _ int, _ string) error {
		if stage == "publish" {
			return errCopySimulatedKill
		}
		return nil
	})
	if _, err := ApplyCopy(f.req("p")); !errors.Is(err, errCopySimulatedKill) {
		t.Fatalf("err = %v", err)
	}
	copyTestHook = nil
	lock := plantIndexLock(t, f.V)
	res, err := ApplyCopy(f.req("p"))
	if err != nil {
		t.Fatalf("the publishing redo refused over the lock: %v", err)
	}
	if res.Redo != RedoPublished || markerFound(t, f.V) || !pathPresent(lock) {
		t.Fatalf("redo %s", res.Redo)
	}
}

// A lock that appears after the preflight meets the annotation where git fails.
func TestCopy_LockAfterThePreflightIsNamed(t *testing.T) {
	f := newCopyFix(t)
	var lock string
	withCopyHook(t, func(stage string, _ int, _ string) error {
		if stage == "commit" {
			lock = plantIndexLock(t, f.V)
		}
		return nil
	})
	_, err := ApplyCopy(f.req("p"))
	assertLockNamed(t, err, lock)
	// Both the failed `git add` and the failed rollback reset carry it.
	add, rollback, ok := strings.Cut(err.Error(), "rolling back also failed")
	if !ok || !strings.Contains(add, "vp never removes it") || !strings.Contains(rollback, "vp never removes it") {
		t.Errorf("want the guidance on the add and on the rollback:\n%v", err)
	}
}

func TestDelete_LockAfterThePreflightIsNamed(t *testing.T) {
	f := newDelFixture(t, "origin")
	var lock string
	seam(t, &deleteAfterPlan, func() { lock = plantIndexLock(t, f.Dir) })
	_, err := ApplyDelete(f.Dir, DeleteRequest{Projects: []string{"p"}, Discard: true})
	assertLockNamed(t, err, lock)
	rm, rollback, ok := strings.Cut(err.Error(), "and the rollback")
	if !ok || !strings.Contains(rm, "vp never removes it") || !strings.Contains(rollback, "vp never removes it") {
		t.Errorf("want the guidance on the git rm and on the rollback:\n%v", err)
	}
}

// stallGit puts a git first on PATH that, for sub, leaves index.lock and
// outlives any deadline; every other call is the real git's.
func stallGit(t *testing.T, sub string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub git is a shell script")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not in PATH")
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = " + sub + " ]; then : > .git/index.lock; exec sleep 60; fi\ndone\nexec " + shellQuote(real) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A git killed at its deadline names no lock, so the subcommand decides.
func TestIndexLock_KilledIndexWriterNamesTheLock(t *testing.T) {
	const limit = 2 * time.Second
	for name, run := range map[string]func(dir string) error{
		"gitCmd": func(dir string) error {
			_, err := gitCmd(dir, limit, "add", "new.md")
			return err
		},
		"gitCmdStdin": func(dir string) error {
			_, _, err := gitCmdStdin(dir, limit, "new.md\n", "add", "--pathspec-from-file=-")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := staleStatVault(t, 1)
			writeFile(t, dir, "new.md", "new\n")
			stallGit(t, "add")
			err := run(dir)
			assertLockNamed(t, err, filepath.Join(dir, ".git", "index.lock"))
			var ge *GitError
			if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &ge) {
				t.Errorf("the timeout's chain or type changed: %T %v", err, err)
			}
		})
	}
}

func TestIndexLock_KilledReadOrNetworkCommandIsNotAnnotated(t *testing.T) {
	for _, command := range []string{"status", "fetch", "stash list"} {
		t.Run(command, func(t *testing.T) {
			dir := staleStatVault(t, 1)
			args := strings.Fields(command)
			stallGit(t, args[0])
			_, err := gitCmd(dir, 2*time.Second, args...)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("the command did not time out: %v", err)
			}
			if !pathPresent(filepath.Join(dir, ".git", "index.lock")) {
				t.Fatal("no lock is present")
			}
			assertNotAnnotated(t, err)
		})
	}
}

// Today's behaviour, kept: an interrupted init that no remote holds is redone
// from nothing, lock and all, because that run made the directory.
func TestInitVault_RerunOverALockSucceeds(t *testing.T) {
	for name, seamAt := range map[string]*func() error{"after the marker": &initAfterMarker, "after the commit": &initAfterCommit} {
		t.Run(name, func(t *testing.T) {
			initEnv(t)
			origin, github := twoEmptyRemotes(t)
			path := filepath.Join(t.TempDir(), "v")
			old := *seamAt
			t.Cleanup(func() { *seamAt = old })
			*seamAt = func() error { return errKilledInit }
			if _, err := InitVault(context.Background(), initReq(path, origin, github)); !errors.Is(err, errKilledInit) {
				t.Fatalf("err = %v", err)
			}
			*seamAt = old
			lock := plantIndexLock(t, path)
			rep, err := InitVault(context.Background(), initReq(path, origin, github))
			if err != nil {
				t.Fatalf("the re-run over a lock failed: %v", err)
			}
			if pathPresent(lock) || gitRun(t, origin, "rev-parse", "main") != rep.Commit {
				t.Errorf("want a fresh, published vault: lock=%v", pathPresent(lock))
			}
		})
	}
}
