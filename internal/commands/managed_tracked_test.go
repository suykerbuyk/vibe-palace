// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/agentfile"
	"github.com/suykerbuyk/vibe-palace/internal/commands"
)

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func putFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(body), 0o644))
}

// A team repo: CLAUDE.md tracked; AGENTS.md and .github/copilot-instructions.md
// host-local.
func teamProject(t *testing.T) string {
	t.Helper()
	proj := t.TempDir()
	gitIn(t, proj, "init", "-q", "-b", "main")
	putFile(t, proj, "CLAUDE.md", "# team\n")
	gitIn(t, proj, "add", "CLAUDE.md")
	gitIn(t, proj, "commit", "-q", "-m", "team")
	putFile(t, proj, "AGENTS.md", "# mine\n")
	putFile(t, proj, ".github/copilot-instructions.md", "# mine too\n")
	return proj
}

func TestScanAgentBlocksReportsTrackedAndCarriesTheScanRoot(t *testing.T) {
	proj := teamProject(t)
	changes, err := commands.ScanAgentBlocks(proj)
	must(t, err)
	got := map[string]commands.BlockChangeKind{}
	for _, c := range changes {
		got[c.Target.DisplayName] = c.Kind
		if c.Root != proj {
			t.Errorf("%s: Root = %q, want the scan root %q (not the file's own directory)", c.Target.DisplayName, c.Root, proj)
		}
	}
	if got["CLAUDE.md"] != commands.BlockTracked {
		t.Errorf("tracked CLAUDE.md: %q, want %q", got["CLAUDE.md"], commands.BlockTracked)
	}
	if got["AGENTS.md"] != commands.BlockMissing || got[".github/copilot-instructions.md"] != commands.BlockMissing {
		t.Errorf("host-local files: %v, want both missing", got)
	}
}

func TestApplyAgentBlocksNeverWritesATrackedFile(t *testing.T) {
	proj := teamProject(t)
	changes, err := commands.ScanAgentBlocks(proj)
	must(t, err)
	// A caller that forges a rewritable kind for the tracked file is still stopped
	// by the guard inside Wire.
	for i := range changes {
		if changes[i].Target.DisplayName == "CLAUDE.md" {
			changes[i].Kind = commands.BlockMissing
		}
	}
	must(t, commands.ApplyAgentBlocks(changes))
	if b, _ := os.ReadFile(filepath.Join(proj, "CLAUDE.md")); string(b) != "# team\n" {
		t.Errorf("tracked CLAUDE.md modified: %q", b)
	}
	for _, f := range []string{"AGENTS.md", ".github/copilot-instructions.md"} {
		if _, present, _ := agentfile.ScanBlock(filepath.Join(proj, f)); !present {
			t.Errorf("host-local %s was not wired", f)
		}
	}
}

// A tracked CLAUDE.md that is a symlink to a file OUTSIDE the work tree: the
// canonical path is not in the repo, so a root derived from it is not a repo at
// all. The scan root is what makes the guard see the tracked name.
func TestApplyAgentBlocksUsesTheScanRootNotTheFilesOwnDirectory(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "shared-claude.md")
	must(t, os.WriteFile(outside, []byte("# shared\n"), 0o644))
	proj := t.TempDir()
	gitIn(t, proj, "init", "-q", "-b", "main")
	must(t, os.Symlink(outside, filepath.Join(proj, "CLAUDE.md")))
	gitIn(t, proj, "add", "CLAUDE.md")
	gitIn(t, proj, "commit", "-q", "-m", "link")

	changes, err := commands.ScanAgentBlocks(proj)
	must(t, err)
	if len(changes) != 1 || changes[0].Kind != commands.BlockOutsideRoot {
		t.Fatalf("changes = %+v, want one outside-root (a link out of the project is never written)", changes)
	}
	changes[0].Kind = commands.BlockMissing // forged: Wire's own guard still refuses
	if err := commands.ApplyAgentBlocks(changes); err == nil {
		t.Error("a forged change for a link out of the project must be refused")
	}
	if b, _ := os.ReadFile(outside); string(b) != "# shared\n" {
		t.Errorf("symlink target outside the tree was modified: %q", b)
	}
}

func TestApplyAgentBlocksRefusesAChangeWithNoRoot(t *testing.T) {
	proj := t.TempDir()
	putFile(t, proj, "CLAUDE.md", "# x\n")
	targets, _ := agentfile.Detect(proj)
	err := commands.ApplyAgentBlocks([]commands.BlockChange{{Target: targets[0], Kind: commands.BlockMissing}})
	if err == nil {
		t.Fatal("a change with no project root must be an error, not a root guessed from the file's directory")
	}
	if b, _ := os.ReadFile(filepath.Join(proj, "CLAUDE.md")); string(b) != "# x\n" {
		t.Errorf("file modified: %q", b)
	}
}

// A tracked CLAUDE.md: the scan offers CLAUDE.local.md as the managed target, and
// applying it creates the local file (with its exclude rule) and nothing else.
func TestScanAndApplyUseClaudeLocalWhenClaudeMdIsTracked(t *testing.T) {
	proj := teamProject(t)
	changes, err := commands.ScanAgentBlocks(proj)
	must(t, err)
	got := map[string]commands.BlockChangeKind{}
	for _, c := range changes {
		got[c.Target.DisplayName] = c.Kind
	}
	if got["CLAUDE.md"] != commands.BlockTracked || got[agentfile.LocalClaudeFile] != commands.BlockMissing {
		t.Fatalf("kinds = %v, want CLAUDE.md tracked and CLAUDE.local.md missing", got)
	}
	must(t, commands.ApplyAgentBlocks(changes))
	if b, _ := os.ReadFile(filepath.Join(proj, "CLAUDE.md")); string(b) != "# team\n" {
		t.Errorf("tracked CLAUDE.md modified: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(proj, agentfile.LocalClaudeFile)); !strings.Contains(string(b), "vibe-palace:begin") {
		t.Errorf("CLAUDE.local.md not wired:\n%s", b)
	}
	again, err := commands.ScanAgentBlocks(proj)
	must(t, err)
	for _, c := range again {
		if c.Target.DisplayName == agentfile.LocalClaudeFile && c.Kind != commands.BlockCurrent {
			t.Errorf("after apply CLAUDE.local.md is %q, want current", c.Kind)
		}
	}
	// Current block but the exclude rule gone: not "current", so upgrade heals it.
	must(t, os.WriteFile(filepath.Join(proj, ".git", "info", "exclude"), nil, 0o644))
	healed, err := commands.ScanAgentBlocks(proj)
	must(t, err)
	for _, c := range healed {
		if c.Target.DisplayName == agentfile.LocalClaudeFile && c.Kind != commands.BlockMissing {
			t.Errorf("without its exclude rule CLAUDE.local.md is %q, want missing (re-apply heals)", c.Kind)
		}
	}
}

func TestScanHasNoLocalTargetWhenClaudeMdIsNotTracked(t *testing.T) {
	proj := t.TempDir()
	gitIn(t, proj, "init", "-q", "-b", "main")
	putFile(t, proj, "CLAUDE.md", "# mine\n")
	changes, err := commands.ScanAgentBlocks(proj)
	must(t, err)
	for _, c := range changes {
		if c.Target.DisplayName == agentfile.LocalClaudeFile {
			t.Errorf("CLAUDE.local.md offered though CLAUDE.md is host-local: %+v", c)
		}
	}
}
