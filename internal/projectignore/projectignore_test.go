// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package projectignore

import (
	"context"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/gitexclude"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func put(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// teamRepo is the plan's §1 fixture: tracked CLAUDE.md, .claude/settings.json,
// .claude/skills/team/SKILL.md and .gitignore.
func teamRepo(t *testing.T, gitignore string) string {
	t.Helper()
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	put(t, root, "CLAUDE.md", "# team\n")
	put(t, root, ".claude/settings.json", "{}\n")
	put(t, root, ".claude/skills/team/SKILL.md", "skill\n")
	if gitignore != "" {
		put(t, root, ".gitignore", gitignore)
	}
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "team")
	return root
}

func exclude(t *testing.T, root string) string { return read(t, root, ".git/info/exclude") }

func ignored(t *testing.T, root, rel string) bool {
	t.Helper()
	v, err := storage.GitPathIgnoreVerdicts(root, []string{rel})
	if err != nil {
		t.Fatal(err)
	}
	return v[rel].Ignored
}

func count(s, line string) int {
	n := 0
	for _, l := range strings.Split(s, "\n") {
		if l == line {
			n++
		}
	}
	return n
}

func TestTrackedGitignoreIsNeverEditedAndLinesGoToTheSharedExclude(t *testing.T) {
	root := teamRepo(t, "node_modules/\n")
	rep, err := Reconcile(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, root, ".gitignore"); got != "node_modules/\n" {
		t.Fatalf("tracked .gitignore modified:\n%s", got)
	}
	if rep.Target != ".git/info/exclude" {
		t.Errorf("Target = %q", rep.Target)
	}
	ex := exclude(t, root)
	for _, want := range []string{"/AGENTS.md", "/commit.msg", "/.grok/", "/.agents/", "/.vibe-palace/", "/.vp/",
		"/.claude/commands/vpc-*.md", "/.claude/skills/vpc-*/", "/.claude/skills/vps-*/"} {
		if count(ex, want) != 1 {
			t.Errorf("exclude lacks %q exactly once:\n%s", want, ex)
		}
	}
	for _, never := range []string{"/.claude/", "/CLAUDE.md"} {
		if count(ex, never) != 0 {
			t.Errorf("a pattern covering a tracked path was written: %q", never)
		}
	}
	var skipped []string
	for _, s := range rep.Skipped {
		skipped = append(skipped, s.Pattern)
	}
	if strings.Join(skipped, " ") != "/CLAUDE.md /.claude/" {
		t.Errorf("Skipped = %v, want /CLAUDE.md and /.claude/ with reasons", skipped)
	}
	// Behaviour: shims hidden, a teammate's new shared skill still visible, and
	// the tree has no modified tracked path.
	put(t, root, ".claude/commands/vpc-restart.md", "x\n")
	put(t, root, ".claude/skills/vps-chair/SKILL.md", "x\n")
	put(t, root, ".claude/skills/team2/SKILL.md", "x\n")
	st := git(t, root, "status", "--porcelain")
	if strings.Contains(st, "vpc-restart") || strings.Contains(st, "vps-chair") {
		t.Errorf("vp's shims are visible to git:\n%s", st)
	}
	if !strings.Contains(st, "?? .claude/skills/team2/") {
		t.Errorf("a new shared skill is hidden:\n%s", st)
	}
	if strings.Contains(st, " M ") {
		t.Errorf("a tracked path is modified:\n%s", st)
	}
}

func TestReconcileIsIdempotentAndConcurrencySafe(t *testing.T) {
	root := teamRepo(t, "node_modules/\n")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Reconcile(root); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	first := exclude(t, root)
	for _, l := range strings.Split(strings.TrimSpace(first), "\n") {
		if strings.HasPrefix(l, "/") && count(first, l) != 1 {
			t.Errorf("line %q appears %d times", l, count(first, l))
		}
	}
	rep, err := Reconcile(root)
	if err != nil || len(rep.Added) != 0 {
		t.Fatalf("second run: added %v err %v", rep.Added, err)
	}
	if exclude(t, root) != first {
		t.Error("a converged run changed the exclude file")
	}
}

func TestSharedExcludeIsSeenByALinkedWorktree(t *testing.T) {
	root := teamRepo(t, "node_modules/\n")
	if _, err := Reconcile(root); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, root, "worktree", "add", "-q", "-b", "other", wt)
	put(t, wt, ".claude/commands/vpc-x.md", "x\n")
	if !ignored(t, wt, ".claude/commands/vpc-x.md") {
		t.Error("the linked worktree does not see the shared exclude")
	}
}

func TestExcludeWithoutAFinalNewlineKeepsItsLastLine(t *testing.T) {
	root := teamRepo(t, "node_modules/\n")
	if err := os.WriteFile(filepath.Join(root, ".git/info/exclude"), []byte("my-own-rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Reconcile(root); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(exclude(t, root), "my-own-rule\n/") {
		t.Errorf("the operator's unterminated line was merged with ours:\n%s", exclude(t, root))
	}
}

func TestAnUntrackedGitignoreStillTakesTheLinesMinusConflicts(t *testing.T) {
	root := teamRepo(t, "")
	if _, err := Reconcile(root); err != nil {
		t.Fatal(err)
	}
	gi := read(t, root, ".gitignore")
	if count(gi, "/.claude/") != 0 || count(gi, "/CLAUDE.md") != 0 {
		t.Errorf("a pattern covering a tracked path was written:\n%s", gi)
	}
	for _, want := range []string{"/AGENTS.md", "/.grok/", "/.claude/commands/vpc-*.md", "/.claude/skills/vps-*/"} {
		if count(gi, want) != 1 {
			t.Errorf(".gitignore lacks %q:\n%s", want, gi)
		}
	}
	if exclude(t, root) != read(t, root, ".git/info/exclude") || strings.Contains(exclude(t, root), "/AGENTS.md") {
		t.Error("an untracked .gitignore must not route to the exclude")
	}
}

// Nothing tracked under any cover, .gitignore untracked: byte-identical to today.
func TestNothingTrackedIsByteIdenticalToTheOldReconcile(t *testing.T) {
	a := t.TempDir()
	git(t, a, "init", "-q", "-b", "main")
	b := t.TempDir()
	git(t, b, "init", "-q", "-b", "main")
	if _, err := Reconcile(a); err != nil {
		t.Fatal(err)
	}
	if err := storage.ReconcileProjectGitignore(b); err != nil {
		t.Fatal(err)
	}
	if read(t, a, ".gitignore") != read(t, b, ".gitignore") {
		t.Errorf("differs:\n%s\n--\n%s", read(t, a, ".gitignore"), read(t, b, ".gitignore"))
	}
}

func TestNotAWorkTreeIsTheOldBehaviour(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	if _, err := Reconcile(a); err != nil {
		t.Fatal(err)
	}
	if err := storage.ReconcileProjectGitignore(b); err != nil {
		t.Fatal(err)
	}
	if read(t, a, ".gitignore") == "" || read(t, a, ".gitignore") != read(t, b, ".gitignore") {
		t.Error("non-repo behaviour changed")
	}
}

// A line git already ignores by another rule is not added (effective matching).
func TestALineAlreadyEffectivelyIgnoredIsNotAdded(t *testing.T) {
	root := teamRepo(t, "/AGENTS.md\n")
	rep, err := Reconcile(root)
	if err != nil {
		t.Fatal(err)
	}
	if count(exclude(t, root), "/AGENTS.md") != 0 {
		t.Error("/AGENTS.md was added although the tracked .gitignore already ignores it")
	}
	found := false
	for _, s := range rep.AlreadyIgnored {
		found = found || (s.Pattern == "/AGENTS.md" && strings.Contains(s.Why, ".gitignore:1"))
	}
	if !found {
		t.Errorf("AlreadyIgnored = %+v, want /AGENTS.md with its source", rep.AlreadyIgnored)
	}
}

// A later negation still shows a shim path: reported with the rule, never trusted,
// and the lines stay (append-only, no rollback).
func TestALaterNegationIsReportedAndTheLinesStay(t *testing.T) {
	root := teamRepo(t, "!/.claude/commands/vpc-*.md\n")
	rep, err := Reconcile(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Overridden) != 1 || !strings.Contains(rep.Overridden[0].Path, ".claude/commands/vpc-probe.md") ||
		!strings.Contains(rep.Overridden[0].Verdict.Pattern, "!") {
		t.Fatalf("Overridden = %+v, want the vpc command probe with its negation", rep.Overridden)
	}
	if count(exclude(t, root), "/.claude/commands/vpc-*.md") != 1 {
		t.Error("the line was rolled back; reconcile is append-only")
	}
	if _, problem, _ := rep.Rows(); !problem {
		t.Error("an overridden line must be a row the operator sees")
	}
}

// D2 fallback: when the shared exclude cannot be written, print the lines and
// apply nothing — never fall back to the tracked .gitignore.
func TestWhenTheExcludeCannotBeWrittenTheLinesArePrinted(t *testing.T) {
	root := teamRepo(t, "node_modules/\n")
	ex := filepath.Join(root, ".git/info/exclude")
	if err := os.MkdirAll(filepath.Dir(ex), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(ex)
	if err := os.Mkdir(ex, 0o755); err != nil { // a directory where the file should be
		t.Fatal(err)
	}
	rep, err := Reconcile(root)
	if err == nil || len(rep.Printed) == 0 {
		t.Fatalf("err=%v printed=%v, want an error and printed lines", err, rep.Printed)
	}
	if read(t, root, ".gitignore") != "node_modules/\n" {
		t.Error("fell back to editing the tracked .gitignore")
	}
	summary, problem, details := rep.Rows()
	if !problem || !strings.Contains(summary, "nothing was written") || !strings.Contains(strings.Join(details, "\n"), "/AGENTS.md") {
		t.Errorf("rows = %q %v %v", summary, problem, details)
	}
}

func TestAnIdentifiedRepoThatCannotAnswerWritesNothing(t *testing.T) {
	root := teamRepo(t, "node_modules/\n")
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := exclude(t, root)
	if _, err := Reconcile(root); err == nil {
		t.Fatal("want an error")
	}
	if exclude(t, root) != before || read(t, root, ".gitignore") != "node_modules/\n" {
		t.Error("something was written despite unknown ownership")
	}
}

// The narrow globs come from the shims package's own names.
func TestNarrowGlobsCoverTheShimPathsVpActuallyEmits(t *testing.T) {
	root := teamRepo(t, "node_modules/\n")
	put(t, root, ".grok/settings.json", "{}\n")
	git(t, root, "add", ".grok")
	git(t, root, "commit", "-q", "-m", "grok")
	put(t, root, ".agents/skills/x/SKILL.md", "x\n")
	git(t, root, "add", ".agents")
	git(t, root, "commit", "-q", "-m", "agents")
	if _, err := Reconcile(root); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		".claude/commands/vpc-restart.md", ".claude/skills/vpc-restart/SKILL.md", ".claude/skills/vps-chair/SKILL.md",
		".grok/plugins/vibe-palace/commands/vpc-restart.md", ".grok/skills/vps-chair/SKILL.md", ".grok/skills/vpc-wrap/SKILL.md",
		".agents/skills/vps-chair/SKILL.md", ".agents/skills/vpc-wrap/SKILL.md",
	} {
		if !ignored(t, root, p) {
			t.Errorf("vp's own path is visible: %s", p)
		}
	}
	for _, p := range []string{".claude/skills/team2/SKILL.md", ".grok/other.md", ".agents/skills/team2/SKILL.md"} {
		if ignored(t, root, p) {
			t.Errorf("a teammate's path is hidden: %s", p)
		}
	}
}

// Git can read the exclude but vp cannot take its lock (another holder, budget
// spent): the Open-failure branch of the D2 fallback prints the lines.
func TestAHeldExcludeLockPrintsTheLinesToo(t *testing.T) {
	root := teamRepo(t, "node_modules/\n")
	release, err := vaultlock.AcquireFileWithTimeout(context.Background(),
		filepath.Join(root, ".git", gitexclude.LockName), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()
	old := gitexclude.LockBudget
	gitexclude.LockBudget = 50 * time.Millisecond
	defer func() { gitexclude.LockBudget = old }()

	rep, err := Reconcile(root)
	if err == nil || len(rep.Printed) == 0 || len(rep.Added) != 0 {
		t.Fatalf("err=%v printed=%v added=%v", err, rep.Printed, rep.Added)
	}
	if read(t, root, ".gitignore") != "node_modules/\n" || strings.Contains(exclude(t, root), "/AGENTS.md") {
		t.Error("something was written")
	}
}
