// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package absorb

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func trackedClaudeRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "CLAUDE.md"), []byte(checkersFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "CLAUDE.md")
	run("commit", "-q", "-m", "team claude")
	return repo
}

// Absorbing a tracked team file would move shared content into a personal vault
// and rewrite the team's file: the planner reads nothing from it and the writer
// backs up and rewrites nothing.
func TestApplyLeavesATrackedSourceAlone(t *testing.T) {
	v := seedVaultProject(t, "checkers01")
	repo := trackedClaudeRepo(t)
	plan, err := BuildPlan(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Sources) != 1 || !plan.Sources[0].Tracked || len(plan.Items) != 0 {
		t.Fatalf("plan = %+v, want one tracked source and no items", plan)
	}
	report, err := Apply(plan, WriteOptions{Vault: v, Project: "checkers01", ProjectRoot: repo,
		Now: time.Date(2026, 4, 12, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.TrackedSkipped) != 1 || len(report.SourceRewritten) != 0 || len(report.SourceBackedUp) != 0 {
		t.Errorf("report = %+v, want CLAUDE.md in TrackedSkipped only", report)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "CLAUDE.md")); string(b) != checkersFixture {
		t.Error("tracked CLAUDE.md was modified")
	}
	if _, err := os.Stat(filepath.Join(repo, ".vibe-palace")); !os.IsNotExist(err) {
		t.Errorf("a backup directory was made for a tracked file: %v", err)
	}
}

// The writer re-asks: a plan whose source is NOT marked tracked (stale, or
// hand-built) must still not reach the file. This is the guard that sits ahead
// of the backup and the atomicfile.Write rewrite, both of which precede Wire.
func TestRewriteSourceFileRefusesATrackedFileBeforeBackupAndRewrite(t *testing.T) {
	repo := trackedClaudeRepo(t)
	ps := PlannedSource{
		AbsPath: filepath.Join(repo, "CLAUDE.md"), DisplayPath: "CLAUDE.md",
		Original: []byte(checkersFixture), Supported: true, Tracked: false,
	}
	_, err := rewriteSourceFile(ps, WriteOptions{ProjectRoot: repo, Now: time.Now()})
	if err == nil || !strings.Contains(err.Error(), "tracked by git") {
		t.Fatalf("err = %v, want a tracked-by-git refusal", err)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "CLAUDE.md")); string(b) != checkersFixture {
		t.Error("tracked CLAUDE.md was rewritten")
	}
	if _, err := os.Stat(filepath.Join(repo, ".vibe-palace")); !os.IsNotExist(err) {
		t.Errorf("a backup was written before the guard: %v", err)
	}
}

// A CLAUDE.md that is a link out of the project is not the project's to read or
// rewrite: the planner lists it as left untouched and the writer never reaches
// it, even from a hand-built plan.
func TestAbsorbRefusesASourceOutsideTheProjectRoot(t *testing.T) {
	v := seedVaultProject(t, "checkers01")
	repo := t.TempDir()
	outside := filepath.Join(t.TempDir(), "shared.md")
	if err := os.WriteFile(outside, []byte(checkersFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "CLAUDE.md")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	plan, err := BuildPlan(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 0 {
		t.Fatalf("items = %d, want none from a link out of the project", len(plan.Items))
	}
	report, err := Apply(plan, WriteOptions{Vault: v, Project: "checkers01", ProjectRoot: repo,
		Now: time.Date(2026, 4, 12, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.SourceRewritten) != 0 || len(report.SourceBackedUp) != 0 {
		t.Errorf("report = %+v, want nothing rewritten", report)
	}
	if b, _ := os.ReadFile(outside); string(b) != checkersFixture {
		t.Error("the file outside the project was modified")
	}

	// Hand-built plan: absolute-outside and `../` escape sources.
	for name, abs := range map[string]string{
		"absolute outside": outside,
		"dotdot escape":    filepath.Join(repo, "..", filepath.Base(filepath.Dir(outside)), "shared.md"),
	} {
		ps := PlannedSource{AbsPath: abs, DisplayPath: "CLAUDE.md", Original: []byte(checkersFixture), Supported: true}
		if _, err := rewriteSourceFile(ps, WriteOptions{ProjectRoot: repo, Now: time.Now()}); err == nil {
			t.Errorf("%s: rewriteSourceFile succeeded, want a refusal", name)
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != checkersFixture {
		t.Error("the file outside the project was rewritten")
	}
	if _, err := os.Stat(filepath.Join(repo, ".vibe-palace")); !os.IsNotExist(err) {
		t.Errorf("a backup was written before the guard: %v", err)
	}
}
