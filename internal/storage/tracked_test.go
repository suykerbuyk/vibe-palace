// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"os"
	"path/filepath"
	"testing"
)

// trackedFixture builds a throwaway repo with committed CLAUDE.md,
// .claude/settings.json and .claude/skills/team/SKILL.md, plus an untracked
// AGENTS.md and notes.txt.
func trackedFixture(t *testing.T) string {
	t.Helper()
	root := initTestRepo(t)
	writeFixture(t, root, "CLAUDE.md", "team rules\n")
	writeFixture(t, root, ".claude/settings.json", "{}\n")
	writeFixture(t, root, ".claude/skills/team/SKILL.md", "skill\n")
	gitRun(t, root, "add", "CLAUDE.md", ".claude")
	gitRun(t, root, "commit", "-q", "-m", "team files")
	writeFixture(t, root, "AGENTS.md", "mine\n")
	return root
}

func writeFixture(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustOwn(t *testing.T, root string, paths ...string) Ownership {
	t.Helper()
	own, err := ProjectOwnership(root, paths...)
	if err != nil {
		t.Fatalf("ProjectOwnership: %v", err)
	}
	return own
}

func TestProjectOwnershipMatrix(t *testing.T) {
	root := trackedFixture(t)
	// staged-new (tracked), staged deletion (not tracked, D8), sparse entry.
	writeFixture(t, root, "GONE.md", "x\n")
	gitRun(t, root, "add", "GONE.md")
	gitRun(t, root, "commit", "-q", "-m", "gone")
	writeFixture(t, root, "SPARSE.md", "x\n")
	gitRun(t, root, "add", "SPARSE.md")
	gitRun(t, root, "commit", "-q", "-m", "sparse")
	gitRun(t, root, "update-index", "--skip-worktree", "SPARSE.md")
	gitRun(t, root, "rm", "--cached", "-q", "GONE.md") // staged deletion, uncommitted
	writeFixture(t, root, "NEW.md", "x\n")
	gitRun(t, root, "add", "NEW.md") // staged, never committed
	if err := os.Remove(filepath.Join(root, "SPARSE.md")); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		path string
		want bool
	}{
		{"CLAUDE.md", true},
		{filepath.Join(root, "CLAUDE.md"), true}, // absolute spelling
		{".claude", true},                        // directory covering tracked files
		{".claude/settings.json", true},
		{".claude/skills", true},
		{"AGENTS.md", false}, // untracked
		{"notes.txt", false}, // absent and untracked
		{".claude/commands", false},
		{"NEW.md", true},    // staged-new
		{"GONE.md", false},  // staged deletion: index-defined (D8)
		{"SPARSE.md", true}, // skip-worktree, absent from disk
	}
	var paths []string
	for _, c := range cases {
		paths = append(paths, c.path)
	}
	own := mustOwn(t, root, paths...)
	if !own.Repo {
		t.Fatal("Repo = false in a git work tree")
	}
	for _, c := range cases {
		if got := own.IsTracked(c.path); got != c.want {
			t.Errorf("IsTracked(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestProjectOwnershipNotARepoIsToday(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, "CLAUDE.md", "x\n")
	own := mustOwn(t, dir, "CLAUDE.md")
	if own.Repo || own.IsTracked("CLAUDE.md") {
		t.Fatalf("non-repo: Repo=%v tracked=%v, want false/false", own.Repo, own.IsTracked("CLAUDE.md"))
	}
}

func TestProjectOwnershipRefusesAnUnusableRoot(t *testing.T) {
	for name, root := range map[string]string{
		"empty":   "",
		"missing": filepath.Join(t.TempDir(), "nope"),
	} {
		if _, err := ProjectOwnership(root, "CLAUDE.md"); err == nil {
			t.Errorf("%s root: want an error, got none (must never read as not-a-repo)", name)
		}
	}
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ProjectOwnership(f, "x"); err == nil {
		t.Error("a file as root: want an error")
	}
}

// A repo is identified by its marker, so a git that cannot answer is an error,
// never a silent "not a repository".
func TestProjectOwnershipMarkerWithUnusableGitIsAnError(t *testing.T) {
	root := trackedFixture(t)
	// Corrupt HEAD: rev-parse --show-toplevel still works, ls-files too, so break
	// the repository itself the way a half-deleted .git does.
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ProjectOwnership(root, "CLAUDE.md"); err == nil {
		t.Fatal("marker present, git refusing the repo: want an error, got a verdict")
	}
}

func TestProjectOwnershipNoMarkerGitMissingIsNotARepo(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", t.TempDir()) // no git on PATH
	own, err := ProjectOwnership(dir, "CLAUDE.md")
	if err != nil {
		t.Fatalf("no marker, git missing: %v (a repo cannot be proven; today's behavior)", err)
	}
	if own.Repo {
		t.Fatal("Repo = true with no marker and no git")
	}
}

func TestProjectOwnershipMarkerWithGitMissingIsAnError(t *testing.T) {
	root := trackedFixture(t)
	t.Setenv("PATH", t.TempDir())
	if _, err := ProjectOwnership(root, "CLAUDE.md"); err == nil {
		t.Fatal("marker present, git missing: want an error")
	}
}

func TestProjectOwnershipSymlinks(t *testing.T) {
	root := trackedFixture(t)
	// A symlink inside the repo pointing at a tracked file: the alias is owned.
	if err := os.Symlink("CLAUDE.md", filepath.Join(root, "ALIAS.md")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	// An untracked alias of an untracked file stays untracked.
	if err := os.Symlink("AGENTS.md", filepath.Join(root, "MINE.md")); err != nil {
		t.Fatal(err)
	}
	// A TRACKED symlink to a target outside the work tree: the named path is tracked.
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "LINK.md")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "LINK.md")
	// An UNTRACKED symlink to an outside target is not repo-owned.
	if err := os.Symlink(outside, filepath.Join(root, "FREE.md")); err != nil {
		t.Fatal(err)
	}
	own := mustOwn(t, root, "ALIAS.md", "MINE.md", "LINK.md", "FREE.md", outside)
	for path, want := range map[string]bool{
		"ALIAS.md": true, "MINE.md": false, "LINK.md": true, "FREE.md": false, outside: false,
	} {
		if got := own.IsTracked(path); got != want {
			t.Errorf("IsTracked(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestProjectOwnershipGitlink(t *testing.T) {
	root := trackedFixture(t)
	sub := initTestRepo(t)
	gitRun(t, root, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "vendor")
	own := mustOwn(t, root, "vendor")
	if !own.IsTracked("vendor") {
		t.Fatal("an exact submodule gitlink must read as tracked (the exact spec, not only dir/)")
	}
}

func TestProjectOwnershipLinkedWorktreeUsesItsOwnIndex(t *testing.T) {
	root := trackedFixture(t)
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, root, "worktree", "add", "-q", "-b", "other", wt)
	// Untrack CLAUDE.md in the linked worktree's index only.
	gitRun(t, wt, "rm", "--cached", "-q", "CLAUDE.md")
	if mustOwn(t, wt, "CLAUDE.md").IsTracked("CLAUDE.md") {
		t.Error("linked worktree: staged deletion in its own index must read untracked")
	}
	if !mustOwn(t, root, "CLAUDE.md").IsTracked("CLAUDE.md") {
		t.Error("main worktree index is unaffected: CLAUDE.md still tracked")
	}
}

func TestProjectOwnershipProjectInRepoSubdirectory(t *testing.T) {
	root := initTestRepo(t)
	writeFixture(t, root, "svc/CLAUDE.md", "x\n")
	writeFixture(t, root, "svc/AGENTS.md", "x\n")
	gitRun(t, root, "add", "svc/CLAUDE.md")
	gitRun(t, root, "commit", "-q", "-m", "svc")
	svc := filepath.Join(root, "svc")
	own := mustOwn(t, svc, "CLAUDE.md", "AGENTS.md")
	if !own.IsTracked("CLAUDE.md") || own.IsTracked("AGENTS.md") {
		t.Fatalf("subdirectory project: CLAUDE.md=%v AGENTS.md=%v, want true/false",
			own.IsTracked("CLAUDE.md"), own.IsTracked("AGENTS.md"))
	}
}

// An inherited GIT_DIR / GIT_INDEX_FILE / GIT_WORK_TREE must not redirect the
// lookup to another repository: the project's OWN index answers.
func TestProjectOwnershipIgnoresInheritedGitEnvironment(t *testing.T) {
	root := trackedFixture(t)
	other := initTestRepo(t) // tracks nothing of ours
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))
	own := mustOwn(t, root, "CLAUDE.md", ".claude", "AGENTS.md")
	if !own.IsTracked("CLAUDE.md") || !own.IsTracked(".claude") || own.IsTracked("AGENTS.md") {
		t.Fatalf("inherited git env redirected the lookup: %v", own.Tracked)
	}
}

// Under SafeGitEnv (GIT_LITERAL_PATHSPECS=1) a path with glob metacharacters is
// a NAME: a[1].md must not read as tracked because a1.md is.
func TestProjectOwnershipPathsAreNamesNotPatterns(t *testing.T) {
	root := initTestRepo(t)
	writeFixture(t, root, "a1.md", "x\n")
	gitRun(t, root, "add", "a1.md")
	gitRun(t, root, "commit", "-q", "-m", "a1")
	own := mustOwn(t, root, "a[1].md", "a1.md")
	if own.IsTracked("a[1].md") || !own.IsTracked("a1.md") {
		t.Fatalf("glob read as pattern: %v", own.Tracked)
	}
}
