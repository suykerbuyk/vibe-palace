// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
)

// `vp commands upgrade --overwrite` re-wires agent-file blocks. In a team repo it
// must leave a tracked CLAUDE.md byte-identical, say so, and still wire the
// host-local AGENTS.md.
func TestRunCommandsUpgrade_OverwriteLeavesTrackedAgentFilesAlone(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	gitBin, _ := exec.LookPath("git")
	grokOff(t) // empties PATH so no grok binary is found; git is re-added below
	bin := t.TempDir()
	if err := os.Symlink(gitBin, filepath.Join(bin, "git")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	t.Setenv("PATH", bin)
	vault := t.TempDir()
	proj := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(gitBin, append([]string{"-C", proj}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	const team = "# team rules\n"
	if err := os.WriteFile(filepath.Join(proj, "CLAUDE.md"), []byte(team), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "CLAUDE.md")
	git("commit", "-q", "-m", "team")
	if err := os.WriteFile(filepath.Join(proj, "AGENTS.md"), []byte("# mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := runCommandsUpgrade(commandsUpgradeOpts{
		Overwrite: true, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb,
		VaultRootOverride: vault, ProjectRootOverride: proj,
	}); code != cli.ExitOK {
		t.Fatalf("--overwrite: exit %d\n%s\n%s", code, out.String(), errb.String())
	}
	if b, _ := os.ReadFile(filepath.Join(proj, "CLAUDE.md")); string(b) != team {
		t.Errorf("tracked CLAUDE.md modified:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(proj, "AGENTS.md")); !strings.Contains(string(b), "vibe-palace:begin") {
		t.Errorf("host-local AGENTS.md not wired:\n%s", b)
	}
	if !strings.Contains(out.String(), "[skip] agent-block CLAUDE.md (tracked by git — not modified)") {
		t.Errorf("the plan does not name the skipped tracked file:\n%s", out.String())
	}
}
