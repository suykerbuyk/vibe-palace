// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package gitstate leaves a fixture repository with an unfinished git
// operation. It is apart from testutil because it needs gitenv, whose own tests
// import testutil.
package gitstate

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
)

// States are the states Enter can leave a repository in.
var States = []string{"merge", "cherry-pick", "revert", "rebase", "sequencer", "unmerged"}

// Enter leaves the repository at root (on branch main) with an
// unfinished git operation on one new file, "conflicted", and returns the
// command that ends it. "unmerged" is a conflict with no operation marker.
func Enter(t testing.TB, root, state string) (end func()) {
	t.Helper()
	git := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = gitenv.SafeGitEnv("GIT_EDITOR=true", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t.invalid",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t.invalid")
		return cmd.Run()
	}
	must := func(args ...string) {
		t.Helper()
		if err := git(args...); err != nil {
			t.Fatalf("fixture: git %v: %v", args, err)
		}
	}
	commit := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "conflicted"), []byte(body+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		must("add", "conflicted")
		must("commit", "-q", "-m", body)
	}
	commit("base")
	must("checkout", "-q", "-b", "other")
	commit("theirs")
	commit("theirs again")
	must("checkout", "-q", "main")
	commit("ours")

	var args, abort []string
	switch state {
	case "merge":
		args, abort = []string{"merge", "other"}, []string{"merge", "--abort"}
	case "cherry-pick":
		args, abort = []string{"cherry-pick", "other"}, []string{"cherry-pick", "--abort"}
	case "revert":
		commit("ours again")
		args, abort = []string{"revert", "--no-edit", "HEAD~1"}, []string{"revert", "--abort"}
	case "rebase":
		args, abort = []string{"rebase", "other"}, []string{"rebase", "--abort"}
	case "sequencer":
		args, abort = []string{"cherry-pick", "other~1", "other"}, []string{"cherry-pick", "--abort"}
	case "unmerged":
		args, abort = []string{"cherry-pick", "-n", "other"}, []string{"reset", "-q", "--merge"}
	default:
		t.Fatalf("fixture: unknown git state %q", state)
	}
	if err := git(args...); err == nil {
		t.Fatalf("fixture: git %v did not stop on a conflict", args)
	}
	// git also fails when it refuses to start, over a dirty tracked file say.
	if git("diff", "--cached", "--quiet", "--diff-filter=U") == nil {
		t.Fatalf("fixture: git %v left no conflict", args)
	}
	if state == "sequencer" {
		// Conclude the stopped pick by hand: no *_HEAD stays, the sequence does.
		if err := os.WriteFile(filepath.Join(root, "conflicted"), []byte("resolved\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		must("add", "conflicted")
		must("commit", "-q", "--no-edit")
	}
	return func() { t.Helper(); must(abort...) }
}
