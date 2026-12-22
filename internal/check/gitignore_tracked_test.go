// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/projectignore"
)

func gitT(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func putT(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// teamProj: tracked .claude/settings.json, and a committed .gitignore with gi.
func teamProj(t *testing.T, gi string) string {
	t.Helper()
	root := t.TempDir()
	gitT(t, root, "init", "-q", "-b", "main")
	putT(t, root, ".claude/settings.json", "{}\n")
	putT(t, root, "CLAUDE.md", "# team\n")
	putT(t, root, ".gitignore", gi)
	gitT(t, root, "add", "-A")
	gitT(t, root, "add", "-f", ".claude") // tracked even when a rule matches it
	gitT(t, root, "commit", "-q", "-m", "team")
	return root
}

func text(r Result) string { return r.Summary + "\n" + strings.Join(r.Details, "\n") }

func TestCheckProjectGitignoreNamesACommittedRuleHidingTrackedPaths(t *testing.T) {
	root := teamProj(t, "/.claude/\n")
	if _, err := projectignore.Reconcile(root); err != nil { // everything else converged
		t.Fatal(err)
	}
	r := CheckProjectGitignore(root)
	if r.Status != Info || !strings.Contains(r.Summary, "hides new files under a tracked directory") {
		t.Fatalf("result = %+v, want an Info row about a hiding rule", r)
	}
	d := text(r)
	for _, want := range []string{".claude/ holds tracked files", ".gitignore:1", "/.claude/", "(committed)"} {
		if !strings.Contains(d, want) {
			t.Errorf("missing %q in:\n%s", want, d)
		}
	}
	if strings.Contains(d, "vp init") || strings.Contains(d, "vp commands upgrade") {
		t.Errorf("the remedy must not suggest the commands that create the rule:\n%s", d)
	}
}

func TestCheckProjectGitignoreDistinguishesUncommittedAndLocalRules(t *testing.T) {
	root := teamProj(t, "node_modules/\n")
	putT(t, root, ".gitignore", "node_modules/\n/.claude/\n") // worktree only
	if d := text(CheckProjectGitignore(root)); !strings.Contains(d, "(uncommitted)") {
		t.Errorf("want uncommitted:\n%s", d)
	}
	putT(t, root, ".gitignore", "node_modules/\n")
	if err := os.WriteFile(filepath.Join(root, ".git/info/exclude"), []byte("/.claude/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := text(CheckProjectGitignore(root))
	if !strings.Contains(d, "local exclude, this clone only") {
		t.Errorf("want a local-exclude verdict from info/exclude:\n%s", d)
	}
}

func TestCheckProjectGitignoreHonoursANegation(t *testing.T) {
	root := teamProj(t, "/.claude/*\n!/.claude/vp-probe-x\n")
	if r := CheckProjectGitignore(root); strings.Contains(text(r), "hides") {
		t.Errorf("a negated probe must not read as hidden:\n%s", text(r))
	}
}

func TestCheckProjectGitignorePassesWhenATrackedCoverWasSkippedOnPurpose(t *testing.T) {
	root := teamProj(t, "node_modules/\n")
	if _, err := projectignore.Reconcile(root); err != nil {
		t.Fatal(err)
	}
	r := CheckProjectGitignore(root)
	if r.Status != Pass {
		t.Fatalf("status = %v: %s", r.Status, text(r))
	}
	if !strings.Contains(text(r), "broad pattern /.claude/ not written: tracked files under .claude") {
		t.Errorf("the deliberate skip is not explained:\n%s", text(r))
	}
}

// Missing-lines is effective: a line vp wants is "present" when ANY source ignores
// its path, and absent otherwise, even if the text is in some file.
func TestCheckProjectGitignoreMissingIsJudgedEffectivelyAcrossBothFiles(t *testing.T) {
	root := teamProj(t, "node_modules/\n")
	r := CheckProjectGitignore(root) // nothing reconciled yet
	if r.Status != Info || !strings.Contains(text(r), "missing: /AGENTS.md") {
		t.Fatalf("want /AGENTS.md missing:\n%s", text(r))
	}
	if err := os.WriteFile(filepath.Join(root, ".git/info/exclude"), []byte("/AGENTS.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d := text(CheckProjectGitignore(root)); strings.Contains(d, "missing: /AGENTS.md") {
		t.Errorf("a line ignored via info/exclude must not read as missing:\n%s", d)
	}
}

func TestCheckProjectGitignoreNeverWrites(t *testing.T) {
	root := teamProj(t, "/.claude/\n")
	before := map[string]string{}
	snap := func(m map[string]string) {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && !strings.Contains(p, "/.git/objects") && !strings.HasSuffix(p, "/.git/index") && !strings.Contains(p, "/.git/logs") {
				b, _ := os.ReadFile(p)
				m[p] = string(b)
			}
			return nil
		})
	}
	snap(before)
	CheckProjectGitignore(root)
	after := map[string]string{}
	snap(after)
	for p, v := range before {
		if after[p] != v {
			t.Errorf("%s changed", p)
		}
	}
	if len(after) != len(before) {
		t.Error("files appeared or vanished")
	}
}

// A rule from git's global excludes is this HOST's, not the repository's: it is
// classified local with its real source, never "uncommitted".
func TestCheckProjectGitignoreClassifiesAGlobalExcludeAsLocal(t *testing.T) {
	root := teamProj(t, "node_modules/\n")
	global := filepath.Join(t.TempDir(), "global-ignore")
	if err := os.WriteFile(global, []byte("# mine\n/.claude/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, []byte("[core]\n\texcludesFile = "+global+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	d := text(CheckProjectGitignore(root))
	if !strings.Contains(d, "global git excludes, this host only") || strings.Contains(d, "uncommitted") ||
		!strings.Contains(d, global+":2") {
		t.Errorf("want the global file and line, classified host-level:\n%s", d)
	}
}

// git's default global file ($XDG_CONFIG_HOME/git/ignore) needs no config entry.
func TestCheckProjectGitignoreClassifiesTheXDGDefaultGlobalExcludeAsLocal(t *testing.T) {
	root := teamProj(t, "node_modules/\n")
	xdg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(xdg, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "git", "ignore"), []byte("/.claude/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	d := text(CheckProjectGitignore(root))
	if !strings.Contains(d, "global git excludes, this host only") || strings.Contains(d, "uncommitted") {
		t.Errorf("XDG default global excludes not classified local:\n%s", d)
	}
}

// With a hiding rule present the upgrade/init advice is withheld, even when
// entries are also missing: that command cannot fix the rule.
func TestCheckProjectGitignoreWithholdsTheReconcileAdviceWhenARuleHides(t *testing.T) {
	root := teamProj(t, "/.claude/\n") // hides; nothing reconciled, so entries are missing too
	r := CheckProjectGitignore(root)
	d := text(r)
	if !strings.Contains(d, "hides new files") || !strings.Contains(d, "missing: /AGENTS.md") {
		t.Fatalf("fixture should show both a hiding rule and missing entries:\n%s", d)
	}
	if strings.Contains(d, "vp commands upgrade") || strings.Contains(d, "vp init") || strings.Contains(d, "--overwrite") {
		t.Errorf("advice that cannot fix a hiding rule is present:\n%s", d)
	}
	// Missing-only results still carry it.
	root2 := teamProj(t, "node_modules/\n")
	if d2 := text(CheckProjectGitignore(root2)); !strings.Contains(d2, "vp commands upgrade --overwrite") {
		t.Errorf("a missing-only result lost its remedy:\n%s", d2)
	}
}

// The local file vp's block lives in must be excluded; a visible one is reported,
// and a tracked or absent one is not.
func TestCheckProjectGitignoreReportsAVisibleClaudeLocal(t *testing.T) {
	root := teamProj(t, "node_modules/\n") // CLAUDE.md tracked
	if _, err := projectignore.Reconcile(root); err != nil {
		t.Fatal(err)
	}
	if d := text(CheckProjectGitignore(root)); strings.Contains(d, "CLAUDE.local.md") {
		t.Errorf("no CLAUDE.local.md yet, nothing to report:\n%s", d)
	}
	putT(t, root, "CLAUDE.local.md", "# mine\n")
	r := CheckProjectGitignore(root)
	if r.Status != Info || !strings.Contains(text(r), "missing: /CLAUDE.local.md") {
		t.Fatalf("a visible CLAUDE.local.md must be reported:\n%s", text(r))
	}
	if err := os.WriteFile(filepath.Join(root, ".git/info/exclude"), []byte("/CLAUDE.local.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d := text(CheckProjectGitignore(root)); strings.Contains(d, "missing: /CLAUDE.local.md") {
		t.Errorf("an excluded CLAUDE.local.md must not be reported:\n%s", d)
	}
}

// The drift row must not send the operator to `vp absorb` for a file git tracks:
// absorb refuses it. An untracked file with hand-written content still gets it.
func TestAgentDriftRemedyIsCorrectForATrackedFile(t *testing.T) {
	root := teamProj(t, "node_modules/\n") // CLAUDE.md "# team" is tracked and has content outside a block
	d := text(CheckAgentDrift(root))
	if !strings.Contains(d, "CLAUDE.md (tracked by git, or ownership unknown") {
		t.Fatalf("tracked file not labelled:\n%s", d)
	}
	if strings.Contains(d, "vp absorb` to migrate") || strings.Contains(d, "Run `vp absorb`") {
		t.Errorf("a tracked file is sent to absorb, which refuses it:\n%s", d)
	}
	// Untracked with content: unchanged advice.
	root2 := t.TempDir()
	gitT(t, root2, "init", "-q", "-b", "main")
	putT(t, root2, "CLAUDE.md", "# mine\n")
	d2 := text(CheckAgentDrift(root2))
	if !strings.Contains(d2, "Run `vp absorb` to migrate") || strings.Contains(d2, "tracked by git") {
		t.Errorf("an untracked file lost its absorb remedy:\n%s", d2)
	}
	// Mixed: both lines, each for its own file.
	putT(t, root, "AGENTS.md", "# mine\n")
	d3 := text(CheckAgentDrift(root))
	if !strings.Contains(d3, "Run `vp absorb` to migrate") || !strings.Contains(d3, "CLAUDE.md (tracked by git, or ownership unknown") {
		t.Errorf("mixed case wrong:\n%s", d3)
	}
}

func TestAgentDriftNeverSendsAnUnansweredOwnershipToAbsorb(t *testing.T) {
	root := teamProj(t, "node_modules/\n")
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d := text(CheckAgentDrift(root)); strings.Contains(d, "Run `vp absorb`") {
		t.Errorf("unknown ownership was sent to absorb:\n%s", d)
	}
}
