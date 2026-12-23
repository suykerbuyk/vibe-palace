// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package memory

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

const relMem = "Projects/" + testProject + "/memory"

func nativeBytes(name, typ, body string) string {
	return "---\nname: " + name + "\ndescription: d\nmetadata:\n  type: " + typ + "\n---\n\n" + body + "\n"
}

// nativeWith writes a native dir holding one typed memory per name, plus the
// index.
func nativeWith(t *testing.T, names ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "memory")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		writeFile(t, filepath.Join(dir, n+".md"), nativeBytes(n, "project", "body of "+n))
	}
	writeFile(t, filepath.Join(dir, "MEMORY.md"), "- index\n")
	return dir
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func wantFiles(t *testing.T, what, dir string, want ...string) {
	t.Helper()
	got := files(t, dir)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func run(t *testing.T, vault, native string) (*Result, error) {
	t.Helper()
	return Harvest(Options{VaultRoot: vault, Project: testProject, NativeDir: native})
}

func mustRun(t *testing.T, vault, native string) *Result {
	t.Helper()
	res, err := run(t, vault, native)
	if err != nil {
		t.Fatalf("Harvest: %v", err)
	}
	return res
}

// refusingHook makes every commit in vault fail until the returned func runs.
func refusingHook(t *testing.T, vault string) func() {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the hook is a shell script")
	}
	p := filepath.Join(vault, ".git", "hooks", "pre-commit")
	writeFile(t, p, "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
}

func onBranch(t *testing.T, vault string) []string {
	t.Helper()
	out := gitOut(t, vault, "ls-tree", "--name-only", "main", relMem+"/")
	var names []string
	for _, l := range strings.Fields(out) {
		names = append(names, filepath.Base(l))
	}
	return names
}

func TestHarvest_FailedCommitKeepsNativeThenConverges(t *testing.T) {
	vault, _ := seededGitVault(t)
	native := nativeWith(t, "alpha", "beta")
	allow := refusingHook(t, vault)

	for range 2 {
		if _, err := run(t, vault, native); err == nil {
			t.Fatal("harvest with a refusing commit hook reported no error")
		}
		wantFiles(t, "native after a failed commit", native, "MEMORY.md", "alpha.md", "beta.md")
		wantFiles(t, "vault copies", filepath.Join(vault, relMem), "alpha.md", "beta.md")
	}

	allow()
	res := mustRun(t, vault, native)
	wantFiles(t, "native after the commit", native)
	if !res.Committed || len(res.KeptHostLocal) != 0 {
		t.Errorf("Committed = %v, kept = %v", res.Committed, res.KeptHostLocal)
	}
	if got := onBranch(t, vault); !slices.Equal(got, []string{"alpha.md", "beta.md"}) {
		t.Errorf("on main = %v", got)
	}
}

func TestHarvest_DetachedMidRebaseKeepsNative_AbortRecovers(t *testing.T) {
	vault, _ := seededGitVault(t)
	f := filepath.Join(vault, "f")
	commit := func(body string) {
		writeFile(t, f, body)
		gitRun(t, vault, "add", "f")
		gitRun(t, vault, "commit", "-m", body)
	}
	commit("base")
	gitRun(t, vault, "checkout", "-b", "other")
	commit("theirs")
	gitRun(t, vault, "checkout", "main")
	commit("ours")
	if err := gitTry(vault, "rebase", "other"); err == nil {
		t.Fatal("fixture: the rebase did not stop on a conflict")
	}
	native := nativeWith(t, "alpha")

	res := mustRun(t, vault, native)
	wantFiles(t, "native mid-rebase", native, "MEMORY.md", "alpha.md")
	if !strings.Contains(res.KeptReason, "detached") {
		t.Errorf("KeptReason = %q, want the detached HEAD", res.KeptReason)
	}

	gitRun(t, vault, "rebase", "--abort")
	wantFiles(t, "vault copies after abort", filepath.Join(vault, relMem))
	mustRun(t, vault, native)
	wantFiles(t, "native after abort and harvest", native)
	if got := onBranch(t, vault); !slices.Equal(got, []string{"alpha.md"}) {
		t.Errorf("on main = %v", got)
	}
}

// ignoredCopyVault is a vault whose .gitignore drops alpha's copy, so it is
// written and never committed.
func ignoredCopyVault(t *testing.T) string {
	t.Helper()
	vault, _ := seededGitVault(t)
	writeFile(t, filepath.Join(vault, ".gitignore"), relMem+"/alpha.md\n")
	gitRun(t, vault, "add", ".gitignore")
	gitRun(t, vault, "commit", "-m", "ignore alpha")
	return vault
}

func TestHarvest_UncommittedOrIgnoredCopyIsNotConfirmed(t *testing.T) {
	vault := ignoredCopyVault(t)
	native := nativeWith(t, "alpha", "beta")
	for range 2 {
		res := mustRun(t, vault, native)
		if !strings.Contains(res.KeptReason, "alpha.md is not on refs/heads/main") {
			t.Errorf("KeptReason = %q", res.KeptReason)
		}
	}
	if _, err := os.Stat(filepath.Join(native, "alpha.md")); err != nil {
		t.Error("the ignored copy's original was deleted")
	}
	if _, err := os.Stat(filepath.Join(native, "beta.md")); err == nil {
		t.Error("the committed copy's original was kept")
	}
}

func TestHarvest_IndexKeptWithKeptFiles(t *testing.T) {
	vault := ignoredCopyVault(t)
	native := nativeWith(t, "alpha", "beta")
	res := mustRun(t, vault, native)
	wantFiles(t, "native", native, "MEMORY.md", "alpha.md")
	if !slices.Equal(res.KeptHostLocal, []string{"alpha.md", "MEMORY.md"}) {
		t.Errorf("kept = %v", res.KeptHostLocal)
	}
}

func TestHarvest_RetryMakesOneConflictCopy(t *testing.T) {
	vault, _ := seededGitVault(t)
	mem := filepath.Join(vault, relMem)
	writeFile(t, filepath.Join(mem, "alpha.md"), nativeBytes("alpha", "project", "the vault's own"))
	gitRun(t, vault, "add", relMem)
	gitRun(t, vault, "commit", "-m", "alpha")
	native := nativeWith(t, "alpha")
	allow := refusingHook(t, vault)

	if _, err := run(t, vault, native); err == nil {
		t.Fatal("want the hook's error")
	}
	// Age the copy, so a second one would get a different name.
	got := files(t, mem)
	if len(got) != 2 {
		t.Fatalf("vault memory = %v, want alpha.md and one conflict copy", got)
	}
	copyName := got[slices.IndexFunc(got, func(n string) bool { return n != "alpha.md" })]
	if err := os.Rename(filepath.Join(mem, copyName), filepath.Join(mem, "alpha.harvested-1.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, vault, native); err == nil {
		t.Fatal("want the hook's error")
	}
	wantFiles(t, "vault memory after the retry", mem, "alpha.md", "alpha.harvested-1.md")

	allow()
	mustRun(t, vault, native)
	wantFiles(t, "vault memory", mem, "alpha.md", "alpha.harvested-1.md")
	wantFiles(t, "native", native)
}

func TestHarvest_NativeEditedMidRunIsKept(t *testing.T) {
	vault, _ := seededGitVault(t)
	native := nativeWith(t, "alpha")
	edited := nativeBytes("alpha", "project", "rewritten during the run")
	afterConfirmHook = func(path string) { writeFile(t, path, edited) }
	t.Cleanup(func() { afterConfirmHook = func(string) {} })

	res := mustRun(t, vault, native)
	wantFiles(t, "native", native, "MEMORY.md", "alpha.md")
	if got, _ := os.ReadFile(filepath.Join(native, "alpha.md")); string(got) != edited {
		t.Errorf("native alpha.md = %q, want the edit", got)
	}
	if !strings.Contains(res.KeptReason, "changed") {
		t.Errorf("KeptReason = %q", res.KeptReason)
	}
}

func TestHarvest_NoRepoAndGitDisabledStillDrain(t *testing.T) {
	for name, cfg := range map[string]string{"no repository": "git_enabled = true\n", "git disabled, no .git": "git_enabled = false\n"} {
		t.Run(name, func(t *testing.T) {
			vault := t.TempDir()
			testutil.InitProject(t, vault, testProject)
			harvestHostConfig(t, cfg)
			native := nativeWith(t, "alpha")
			res := mustRun(t, vault, native)
			wantFiles(t, "native", native)
			if len(res.KeptHostLocal) != 0 {
				t.Errorf("kept = %v (%s)", res.KeptHostLocal, res.KeptReason)
			}
		})
	}
}

// TestHarvest_GitDisabledRepositoryKeepsQuietly: a repository with git_enabled
// = false keeps every original, and a repeat writes no new copy and logs no
// warning.
func TestHarvest_GitDisabledRepositoryKeepsQuietly(t *testing.T) {
	vault, _ := seededGitVault(t)
	mem := filepath.Join(vault, relMem)
	writeFile(t, filepath.Join(mem, "alpha.md"), nativeBytes("alpha", "project", "the vault's own"))
	harvestHostConfig(t, "git_enabled = false\n")
	native := nativeWith(t, "alpha")
	writeFile(t, filepath.Join(native, "odd.md"), nativeBytes("odd", "no-such-type", "unclassified"))

	res := mustRun(t, vault, native)
	wantFiles(t, "native", native, "MEMORY.md", "alpha.md", "odd.md")
	if !strings.Contains(res.KeptReason, "git_enabled = false") {
		t.Errorf("KeptReason = %q", res.KeptReason)
	}
	before := files(t, mem)

	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(old) })
	mustRun(t, vault, native)
	wantFiles(t, "vault memory after the repeat", mem, before...)
	if log.Len() != 0 {
		t.Errorf("a repeat over kept originals logged:\n%s", log.String())
	}
}

func TestHarvest_UnreadableSettingAndUnusableRepositoryKeep(t *testing.T) {
	check := func(t *testing.T, vault, native, why string) {
		t.Helper()
		res, _ := run(t, vault, native)
		wantFiles(t, "native", native, "MEMORY.md", "alpha.md")
		if res == nil || !strings.Contains(res.KeptReason, why) {
			t.Errorf("result = %+v, want a kept reason naming %q", res, why)
		}
	}
	t.Run("unreadable setting", func(t *testing.T) {
		vault, _ := seededGitVault(t)
		harvestHostConfig(t, "GIT_ENABLED = false\n")
		check(t, vault, nativeWith(t, "alpha"), "cannot be read")
	})
	t.Run("broken repository", func(t *testing.T) {
		vault := t.TempDir()
		testutil.InitProject(t, vault, testProject)
		writeFile(t, filepath.Join(vault, ".git"), "gitdir: /nonexistent\n")
		check(t, vault, nativeWith(t, "alpha"), "cannot use")
	})
	t.Run("git unavailable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("PATH stripping")
		}
		vault, _ := seededGitVault(t)
		native := nativeWith(t, "alpha")
		t.Setenv("PATH", t.TempDir())
		check(t, vault, native, "not available")
	})
	t.Run("nested", func(t *testing.T) {
		outer := newGitVault(t)
		vault := filepath.Join(outer, "vault")
		testutil.InitProject(t, vault, testProject)
		native := nativeWith(t, "alpha")
		if _, err := run(t, vault, native); err == nil {
			t.Fatal("a nested vault's commit was not refused")
		}
		wantFiles(t, "native after the refusal", native, "MEMORY.md", "alpha.md")
		// The owner commits: nothing is dirty, and it is still not vp's proof.
		gitRun(t, outer, "add", "-A")
		gitRun(t, outer, "commit", "-m", "owner")
		check(t, vault, native, "inside another repository")
	})
}

func TestHarvest_DryRunReportsWhatWouldBeKept(t *testing.T) {
	vault, _ := seededGitVault(t)
	harvestHostConfig(t, "git_enabled = false\n")
	native := nativeWith(t, "alpha")
	res, err := Harvest(Options{VaultRoot: vault, Project: testProject, NativeDir: native, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.DeletedHostLocal) != 0 || !slices.Equal(res.KeptHostLocal, []string{"alpha.md", "MEMORY.md"}) {
		t.Errorf("would delete %v, keep %v", res.DeletedHostLocal, res.KeptHostLocal)
	}
}

func gitTry(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	return cmd.Run()
}
