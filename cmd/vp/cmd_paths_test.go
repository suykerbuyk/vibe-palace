// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/worktree"
)

func runPaths(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	return runCapture(t, func() int { return cmdPaths().Run(args) })
}

func pathsExists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestPathsJSONMatchesReconcileLayout(t *testing.T) {
	root := worktreeTestRepo(t)
	code, out, errOut := runPaths(t, "--json")
	if code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var got worktree.PathsReport
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	rep, err := worktree.New(root).Reconcile(worktree.ReconcileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Layout == nil || got.LayoutReport != *rep.Layout {
		t.Errorf("paths --json %+v != reconcile layout %+v", got.LayoutReport, rep.Layout)
	}
	canon, _ := filepath.EvalSymlinks(root)
	if got.Root != canon {
		t.Errorf("root = %q, want %q", got.Root, canon)
	}
	for _, key := range []string{`"root"`, `"wt"`, `"tmp"`, `"legacy_wt"`, `"vp_ignored"`} {
		if !strings.Contains(out, key) {
			t.Errorf("json lacks %s:\n%s", key, out)
		}
	}
}

func TestPathsQueryFormsAreReadOnlyAndScriptSafe(t *testing.T) {
	root := worktreeTestRepo(t)
	_ = os.Remove(filepath.Join(root, ".git", "info", "exclude"))
	canon, _ := filepath.EvalSymlinks(root)
	for flag, want := range map[string]string{
		"--wt":        filepath.Join(canon, ".vp", "wt"),
		"--tmp":       filepath.Join(canon, ".vp", "tmp"),
		"--legacy-wt": filepath.Join(canon, ".wt"),
	} {
		code, out, _ := runPaths(t, flag)
		if code != cli.ExitOK || out != want+"\n" {
			t.Errorf("%s = %d %q, want exactly %q", flag, code, out, want+"\n")
		}
	}
	code, out, _ := runPaths(t)
	if code != cli.ExitOK || !strings.Contains(out, "vp_ignored") || !strings.Contains(out, canon) {
		t.Errorf("default = %d %q", code, out)
	}
	if pathsExists(filepath.Join(root, ".vp")) {
		t.Error("a query form created .vp")
	}
	if b, err := os.ReadFile(filepath.Join(root, ".git", "info", "exclude")); err == nil {
		t.Errorf("a query form wrote the exclude: %q", b)
	}
}

func TestPathsUnitCreatesIgnoredIdempotentlyAndPrintsOnlyThePath(t *testing.T) {
	root := worktreeTestRepo(t)
	_ = os.Remove(filepath.Join(root, ".git", "info", "exclude"))
	canon, _ := filepath.EvalSymlinks(root)
	want := filepath.Join(canon, ".vp", "tmp", "my-unit")

	code, out, errOut := runPaths(t, "--tmp", "--unit", "my-unit")
	if code != cli.ExitOK || out != want+"\n" {
		t.Fatalf("first = %d %q %q", code, out, errOut)
	}
	if fi, err := os.Stat(want); err != nil || !fi.IsDir() {
		t.Fatalf("unit dir missing: %v", err)
	}
	if st, _ := exec.Command("git", "-C", root, "status", "--porcelain").Output(); len(st) != 0 {
		t.Errorf("scratch shows in git status: %q", st)
	}
	code, out, _ = runPaths(t, "--tmp", "--unit", "my-unit")
	if code != cli.ExitOK || out != want+"\n" {
		t.Errorf("repeat = %d %q", code, out)
	}
	ex, _ := os.ReadFile(filepath.Join(root, ".git", "info", "exclude"))
	if n := strings.Count(string(ex), "/.vp/"); n != 1 {
		t.Errorf("exclude has %d /.vp/ lines:\n%s", n, ex)
	}

	// JSON: created true then false, and the layout block alongside.
	_, js, _ := runPaths(t, "--tmp", "--unit", "second", "--json")
	var r1, r2 struct {
		worktree.PathsReport
		worktree.ScratchResult
	}
	if err := json.Unmarshal([]byte(js), &r1); err != nil {
		t.Fatalf("%v\n%s", err, js)
	}
	_, js, _ = runPaths(t, "--tmp", "--unit", "second", "--json")
	_ = json.Unmarshal([]byte(js), &r2)
	if !r1.Created || r2.Created || r1.Unit != "second" || r1.Path != filepath.Join(canon, ".vp", "tmp", "second") || !r1.VPIgnored {
		t.Errorf("json results r1=%+v r2=%+v", r1, r2)
	}
}

// Every refusal exits 1 with NOTHING on stdout and nothing created.
func TestPathsRefusalsExitOneWithEmptyStdout(t *testing.T) {
	root := worktreeTestRepo(t)
	for name, args := range map[string][]string{
		"unit without tmp":     {"--unit", "x"},
		"unit with wt":         {"--wt", "--unit", "x"},
		"two selectors":        {"--wt", "--tmp"},
		"three selectors":      {"--wt", "--tmp", "--legacy-wt"},
		"unknown flag":         {"--nope"},
		"positional":           {"stray"},
		"empty unit":           {"--tmp", "--unit", ""},
		"uppercase slug":       {"--tmp", "--unit", "Foo"},
		"traversal slug":       {"--tmp", "--unit", "../x"},
		"slash slug":           {"--tmp", "--unit", "a/b"},
		"dotdot slug":          {"--tmp", "--unit", ".."},
		"underscore slug":      {"--tmp", "--unit", "a_b"},
		"too-long slug":        {"--tmp", "--unit", strings.Repeat("a", 65)},
		"unit with json fails": {"--json", "--unit", "x"},
	} {
		code, out, errOut := runPaths(t, args...)
		if code != cli.ExitUser || out != "" || errOut == "" {
			t.Errorf("%s: exit %d stdout %q stderr %q, want exit 1, empty stdout, a message", name, code, out, errOut)
		}
	}
	if pathsExists(filepath.Join(root, ".vp")) {
		t.Error("a refusal created .vp")
	}
	if pathsExists(filepath.Join(filepath.Dir(root), "x")) {
		t.Error("traversal escaped the project")
	}
}

func TestPathsRefusesOutsideAGitRepoAndInABareRepo(t *testing.T) {
	worktreeTestRepo(t)
	plain := t.TempDir()
	t.Chdir(plain)
	for _, args := range [][]string{{}, {"--tmp"}, {"--tmp", "--unit", "u"}, {"--json"}} {
		code, out, errOut := runPaths(t, args...)
		if code != cli.ExitUser || out != "" || errOut == "" {
			t.Errorf("non-repo %v: exit %d stdout %q stderr %q", args, code, out, errOut)
		}
	}
	if pathsExists(filepath.Join(plain, ".vp")) {
		t.Error("a non-repo got .vp")
	}
	bare := filepath.Join(t.TempDir(), "b.git")
	if out, err := exec.Command("git", "init", "--bare", "-b", "main", bare).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	t.Chdir(bare)
	if code, out, _ := runPaths(t, "--tmp", "--unit", "u"); code != cli.ExitUser || out != "" {
		t.Errorf("bare: exit %d stdout %q", code, out)
	}
}

func TestPathsRefusesASymlinkedVPDirectory(t *testing.T) {
	root := worktreeTestRepo(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, ".vp")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	code, out, _ := runPaths(t, "--tmp", "--unit", "u")
	if code != cli.ExitUser || out != "" {
		t.Errorf("exit %d stdout %q", code, out)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("the link target was written to: %v", ents)
	}
}

// From inside a linked worktree the answer is the MAIN checkout's.
func TestPathsFromALinkedWorktree(t *testing.T) {
	root := worktreeTestRepo(t)
	if code := cmdWorktreeCreate().Run([]string{"side"}); code != cli.ExitOK {
		t.Fatalf("create exit %d", code)
	}
	canon, _ := filepath.EvalSymlinks(root)
	t.Chdir(filepath.Join(canon, ".vp", "wt", "side"))
	code, out, _ := runPaths(t, "--tmp", "--unit", "from-side")
	want := filepath.Join(canon, ".vp", "tmp", "from-side")
	if code != cli.ExitOK || out != want+"\n" {
		t.Errorf("= %d %q, want %q", code, out, want)
	}
}

func TestPathsIsRegisteredWithAManPageEntry(t *testing.T) {
	registeredCommand(t, "paths")
	found := false
	for _, n := range knownCommands() {
		if n == "paths" {
			found = true
		}
	}
	if !found {
		t.Error("knownCommands lacks paths (no man page)")
	}
}
