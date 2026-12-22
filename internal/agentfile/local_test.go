// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package agentfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"context"

	"github.com/suykerbuyk/vibe-palace/internal/gitexclude"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

func excludeText(t *testing.T, root string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(root, ".git", "info", "exclude"))
	return string(b)
}

func TestEnsureLocalClaudeWiresAnExcludedUntrackedFile(t *testing.T) {
	root := teamRepo(t) // tracked CLAUDE.md
	res, err := EnsureLocalClaude(root)
	if err != nil || res.Kind != Added || !res.RuleAdded {
		t.Fatalf("EnsureLocalClaude = %+v, %v; want Added with the rule", res, err)
	}
	b, _ := os.ReadFile(filepath.Join(root, LocalClaudeFile))
	if !strings.Contains(string(b), "vibe-palace:begin") {
		t.Errorf("block not written:\n%s", b)
	}
	if c, _ := os.ReadFile(filepath.Join(root, "CLAUDE.md")); string(c) != "# team claude\n" {
		t.Errorf("tracked CLAUDE.md modified: %q", c)
	}
	if strings.Count(excludeText(t, root), "/CLAUDE.local.md\n") != 1 {
		t.Errorf("exclude rule not exactly once:\n%s", excludeText(t, root))
	}
	if gitignoreText(t, root) != "" {
		t.Errorf("a shared .gitignore was written:\n%s", gitignoreText(t, root))
	}
	st := gitStatus(t, root)
	if strings.Contains(st, "CLAUDE.local.md") || strings.Contains(st, " M ") {
		t.Errorf("git status shows the local file or a modification:\n%s", st)
	}
	// Idempotent: second run changes nothing and adds no second rule.
	res2, err := EnsureLocalClaude(root)
	if err != nil || res2.Kind != Unchanged || res2.RuleAdded {
		t.Fatalf("second run = %+v, %v; want Unchanged, no rule", res2, err)
	}
	if strings.Count(excludeText(t, root), "/CLAUDE.local.md\n") != 1 {
		t.Error("rule duplicated")
	}
}

func TestEnsureLocalClaudeNeverWritesATrackedLocalFile(t *testing.T) {
	root := teamRepo(t)
	put(t, root, LocalClaudeFile, "# the team tracks this one\n")
	git(t, root, "add", LocalClaudeFile)
	git(t, root, "commit", "-q", "-m", "local")
	before := snapshot(t, root)
	res, err := EnsureLocalClaude(root)
	if err != nil || res.Kind != SkippedTracked {
		t.Fatalf("= %+v, %v; want SkippedTracked", res, err)
	}
	same(t, before, snapshot(t, root), "EnsureLocalClaude on a tracked CLAUDE.local.md")
	if strings.Contains(excludeText(t, root), "CLAUDE.local.md") {
		t.Error("an exclude rule was written for a tracked file")
	}
}

// No rule, no file: when the exclude cannot be written nothing is created.
func TestEnsureLocalClaudeCreatesNoFileWhenTheRuleCannotBeWritten(t *testing.T) {
	root := teamRepo(t)
	release, err := vaultlock.AcquireFileWithTimeout(context.Background(),
		filepath.Join(root, ".git", gitexclude.LockName), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()
	old := gitexclude.LockBudget
	gitexclude.LockBudget = 50 * time.Millisecond
	defer func() { gitexclude.LockBudget = old }()
	if _, err := EnsureLocalClaude(root); err == nil {
		t.Fatal("want an error")
	}
	if _, err := os.Lstat(filepath.Join(root, LocalClaudeFile)); !os.IsNotExist(err) {
		t.Errorf("a file was created without its exclude rule: %v", err)
	}
}

func TestEnsureLocalClaudeKeepsTheGuardsOfTheOtherWriters(t *testing.T) {
	// A link out of the project.
	root := teamRepo(t)
	outside := filepath.Join(t.TempDir(), "o.md")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, LocalClaudeFile)); err != nil {
		t.Skip(err)
	}
	if _, err := EnsureLocalClaude(root); !errors.Is(err, ErrOutsideRoot) {
		t.Errorf("symlink out: err = %v, want ErrOutsideRoot", err)
	}
	if b, _ := os.ReadFile(outside); string(b) != "x" {
		t.Error("the file outside was written")
	}
	// Dangling.
	root2 := teamRepo(t)
	if err := os.Symlink(filepath.Join(t.TempDir(), "ghost"), filepath.Join(root2, LocalClaudeFile)); err != nil {
		t.Skip(err)
	}
	if _, err := EnsureLocalClaude(root2); !errors.Is(err, ErrOutsideRoot) {
		t.Errorf("dangling: err = %v, want ErrOutsideRoot", err)
	}
	// Unknown ownership.
	root3 := teamRepo(t)
	if err := os.WriteFile(filepath.Join(root3, ".git", "HEAD"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureLocalClaude(root3); !errors.Is(err, ErrOwnershipUnknown) {
		t.Errorf("unknown ownership: err = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root3, LocalClaudeFile)); !os.IsNotExist(err) {
		t.Error("file created despite unknown ownership")
	}
}

// A rule vp did not write (a later negation) can still show the file: reported.
func TestEnsureLocalClaudeReportsALaterNegation(t *testing.T) {
	root := teamRepo(t)
	put(t, root, ".gitignore", "!/CLAUDE.local.md\n")
	git(t, root, "add", ".gitignore")
	git(t, root, "commit", "-q", "-m", "negate")
	res, err := EnsureLocalClaude(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Overridden) != 1 || !strings.Contains(res.Overridden[0].Verdict.Pattern, "!") {
		t.Errorf("Overridden = %+v, want the negation reported", res.Overridden)
	}
}

func gitignoreText(t *testing.T, root string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	return string(b)
}

func gitStatus(t *testing.T, root string) string {
	t.Helper()
	out, err := exec_(root, "status", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	return out
}
