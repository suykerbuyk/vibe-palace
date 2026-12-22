// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcphost

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/agentfile"
)

func teamRepoWithAgents(t *testing.T) string {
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
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# team agents\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "AGENTS.md")
	run("commit", "-q", "-m", "team")
	return root
}

// codex/grok/zed installs wire AGENTS.md through ensureAgentsFile; a tracked
// one is the team's.
func TestEnsureAgentsFileLeavesATrackedAgentsMdAlone(t *testing.T) {
	root := teamRepoWithAgents(t)
	res, err := ensureAgentsFile(root)
	if err != nil || res.Kind != agentfile.SkippedTracked {
		t.Fatalf("ensureAgentsFile = %+v, %v; want SkippedTracked", res, err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "AGENTS.md")); string(b) != "# team agents\n" {
		t.Errorf("tracked AGENTS.md modified: %q", b)
	}
}

func TestEnsureAgentsFileDoesNotCreateATrackedButAbsentAgentsMd(t *testing.T) {
	root := teamRepoWithAgents(t)
	if out, err := exec.Command("git", "-C", root, "update-index", "--skip-worktree", "AGENTS.md").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := os.Remove(filepath.Join(root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	res, err := ensureAgentsFile(root)
	if err != nil || res.Kind != agentfile.SkippedTracked {
		t.Fatalf("ensureAgentsFile = %+v, %v; want SkippedTracked", res, err)
	}
	if _, err := os.Stat(filepath.Join(root, "AGENTS.md")); !os.IsNotExist(err) {
		t.Errorf("an empty AGENTS.md was created in place of the tracked one: %v", err)
	}
}
