// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package onboard

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRepoWith(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	root := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	for rel, body := range files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-q", "-m", "team")
	return root
}

func rowText(rows []Outcome) string {
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(r.Summary + "\n")
	}
	return b.String()
}

func TestAgentWiringLeavesTrackedFilesAloneAndNamesTheSkip(t *testing.T) {
	root := gitRepoWith(t, map[string]string{"CLAUDE.md": "# team rules\n\nreal content\n"})
	rows := stepAgentWiring(context.Background(), Request{ProjectDir: root})

	if b, _ := os.ReadFile(filepath.Join(root, "CLAUDE.md")); string(b) != "# team rules\n\nreal content\n" {
		t.Errorf("tracked CLAUDE.md modified:\n%s", b)
	}
	text := rowText(rows)
	if !strings.Contains(text, "CLAUDE.md — tracked by git — not modified") {
		t.Errorf("no row names the skipped tracked CLAUDE.md:\n%s", text)
	}
	if strings.Contains(text, "legacy content") {
		t.Errorf("absorb suggested for a tracked team file:\n%s", text)
	}
	for _, r := range rows {
		if r.Status == Fail {
			t.Errorf("a skip must not fail init: %+v", r)
		}
	}
	// The host-local AGENTS.md is still created and wired.
	if b, _ := os.ReadFile(filepath.Join(root, "AGENTS.md")); !strings.Contains(string(b), "vibe-palace:begin") {
		t.Errorf("host-local AGENTS.md not wired:\n%s", b)
	}
}

func TestAgentWiringDoesNotCreateATrackedButAbsentAgentsMd(t *testing.T) {
	root := gitRepoWith(t, map[string]string{"AGENTS.md": "# team agents\n"})
	if out, err := exec.Command("git", "-C", root, "update-index", "--skip-worktree", "AGENTS.md").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := os.Remove(filepath.Join(root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	rows := stepAgentWiring(context.Background(), Request{ProjectDir: root})
	if _, err := os.Stat(filepath.Join(root, "AGENTS.md")); !os.IsNotExist(err) {
		t.Errorf("an empty AGENTS.md was created over the tracked, sparse one: %v", err)
	}
	if !strings.Contains(rowText(rows), "AGENTS.md — tracked by git but absent from the worktree") {
		t.Errorf("no row names the absent tracked AGENTS.md:\n%s", rowText(rows))
	}
}

// Repository identified, tracked-status lookup fails: nothing written, an Info
// row, and init is not failed (D6).
func TestAgentWiringOwnershipUnknownIsAnInfoRowNotAFailure(t *testing.T) {
	root := gitRepoWith(t, map[string]string{"CLAUDE.md": "# team\n"})
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rows := stepAgentWiring(context.Background(), Request{ProjectDir: root})
	if b, _ := os.ReadFile(filepath.Join(root, "CLAUDE.md")); string(b) != "# team\n" {
		t.Errorf("CLAUDE.md modified despite unknown ownership: %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "AGENTS.md")); !os.IsNotExist(err) {
		t.Errorf("AGENTS.md created despite unknown ownership: %v", err)
	}
	var sawUnknown bool
	for _, r := range rows {
		if r.Status == Fail {
			t.Errorf("ownership-unknown must be Info, got Fail: %+v", r)
		}
		if strings.Contains(r.Summary, "could not tell whether it is tracked by git") && r.Status == Info {
			sawUnknown = true
		}
	}
	if !sawUnknown {
		t.Errorf("no Info row says ownership could not be determined:\n%s", rowText(rows))
	}
}

// The plan's §1 fixture through the init step: a tracked .gitignore is not
// modified, the rows name what was skipped and where the rest went.
func TestProjectGitignoreStepLeavesATrackedGitignoreAlone(t *testing.T) {
	root := gitRepoWith(t, map[string]string{
		"CLAUDE.md": "# team\n", ".claude/settings.json": "{}\n", ".gitignore": "node_modules/\n",
	})
	rows := stepProjectGitignore(context.Background(), Request{ProjectDir: root})
	if b, _ := os.ReadFile(filepath.Join(root, ".gitignore")); string(b) != "node_modules/\n" {
		t.Errorf("tracked .gitignore modified:\n%s", b)
	}
	out, err := exec.Command("git", "-C", root, "status", "--porcelain").Output()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("git status --porcelain = %q (%v), want clean", out, err)
	}
	if len(rows) != 1 || rows[0].Status != Pass {
		t.Fatalf("rows = %+v", rows)
	}
	d := strings.Join(rows[0].Details, "\n")
	for _, want := range []string{"info/exclude", "not written: /.claude/ (tracked files under .claude)", "not written: /CLAUDE.md"} {
		if !strings.Contains(d, want) {
			t.Errorf("details lack %q:\n%s", want, d)
		}
	}
}

func TestProjectGitignoreStepPrintsTheLinesWhenItCannotApplyThem(t *testing.T) {
	root := gitRepoWith(t, map[string]string{".gitignore": "node_modules/\n"})
	ex := filepath.Join(root, ".git", "info", "exclude")
	_ = os.MkdirAll(filepath.Dir(ex), 0o755)
	_ = os.Remove(ex)
	if err := os.Mkdir(ex, 0o755); err != nil {
		t.Fatal(err)
	}
	rows := stepProjectGitignore(context.Background(), Request{ProjectDir: root})
	if len(rows) != 1 || rows[0].Status != Info || !strings.Contains(rows[0].Summary, "nothing was written") ||
		!strings.Contains(strings.Join(rows[0].Details, "\n"), "/AGENTS.md") {
		t.Fatalf("rows = %+v", rows)
	}
	if b, _ := os.ReadFile(filepath.Join(root, ".gitignore")); string(b) != "node_modules/\n" {
		t.Error("fell back to the tracked .gitignore")
	}
}

// D1(a): the team tracks CLAUDE.md, so vp's block lands in the local, excluded
// CLAUDE.local.md and the tracked file and the tree stay untouched.
func TestAgentWiringPutsTheBlockInClaudeLocalWhenClaudeMdIsTracked(t *testing.T) {
	root := gitRepoWith(t, map[string]string{"CLAUDE.md": "# team rules\n", ".gitignore": "node_modules/\n"})
	rows := stepAgentWiring(context.Background(), Request{ProjectDir: root})
	if b, _ := os.ReadFile(filepath.Join(root, "CLAUDE.md")); string(b) != "# team rules\n" {
		t.Errorf("tracked CLAUDE.md modified: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "CLAUDE.local.md")); !strings.Contains(string(b), "vibe-palace:begin") {
		t.Errorf("CLAUDE.local.md lacks the block:\n%s", b)
	}
	text := rowText(rows)
	if !strings.Contains(text, "CLAUDE.local.md — block added (CLAUDE.md is tracked by git)") {
		t.Errorf("no row for CLAUDE.local.md:\n%s", text)
	}
	ex, _ := os.ReadFile(filepath.Join(root, ".git", "info", "exclude"))
	if !strings.Contains(string(ex), "/CLAUDE.local.md\n") {
		t.Errorf("not excluded locally:\n%s", ex)
	}
	if b, _ := os.ReadFile(filepath.Join(root, ".gitignore")); string(b) != "node_modules/\n" {
		t.Errorf("a shared .gitignore was written:\n%s", b)
	}
	// AGENTS.md is host-local and untracked, so it is wired (its row is separate).
	st, _ := exec.Command("git", "-C", root, "status", "--porcelain").Output()
	if strings.Contains(string(st), "CLAUDE") || strings.Contains(string(st), " M ") {
		t.Errorf("git status not clean of vp artifacts:\n%s", st)
	}
	// Row Details carry the docs citation and the AGENTS.md caveat.
	var d string
	for _, r := range rows {
		if strings.Contains(r.Summary, "CLAUDE.local.md") {
			d = strings.Join(r.Details, "\n")
		}
	}
	if !strings.Contains(d, "https://code.claude.com/docs/en/memory") || !strings.Contains(d, "not AGENTS.md") {
		t.Errorf("details lack the docs cite / AGENTS.md caveat:\n%s", d)
	}
}

// Sparse checkout with a tracked CLAUDE.md absent: report, create nothing.
func TestAgentWiringCreatesNoClaudeLocalWhenTrackedClaudeMdIsAbsent(t *testing.T) {
	root := gitRepoWith(t, map[string]string{"CLAUDE.md": "# team\n"})
	if out, err := exec.Command("git", "-C", root, "update-index", "--skip-worktree", "CLAUDE.md").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	_ = os.Remove(filepath.Join(root, "CLAUDE.md"))
	rows := stepAgentWiring(context.Background(), Request{ProjectDir: root})
	if _, err := os.Lstat(filepath.Join(root, "CLAUDE.local.md")); !os.IsNotExist(err) {
		t.Errorf("CLAUDE.local.md created for an absent tracked CLAUDE.md: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "CLAUDE.md")); !os.IsNotExist(err) {
		t.Error("CLAUDE.md created")
	}
	if !strings.Contains(rowText(rows), "CLAUDE.md — tracked by git but absent from the worktree") {
		t.Errorf("absent tracked CLAUDE.md not reported:\n%s", rowText(rows))
	}
}

func TestAgentWiringHostLocalClaudeMdGetsNoClaudeLocal(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("# mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stepAgentWiring(context.Background(), Request{ProjectDir: root})
	if _, err := os.Lstat(filepath.Join(root, "CLAUDE.local.md")); !os.IsNotExist(err) {
		t.Errorf("CLAUDE.local.md created when CLAUDE.md is host-local: %v", err)
	}
}
