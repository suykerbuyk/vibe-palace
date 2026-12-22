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
