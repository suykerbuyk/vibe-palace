// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package sourceaudit

import (
	"slices"
	"strings"
	"testing"
)

// The package clause is "storage": the rule is scoped by package name.
const gitProcFixture = `package storage

import (
	"context"
	"os/exec"

	"example.com/m/internal/gitproc"
)

// A test seam, like project.removedSlugGit: the first argument is a VARIABLE,
// not the literal "git".
var seamGit = "git"

// BYPASS: the seam variable, run by a bare cmd.Output().
func SeamBare(ctx context.Context) ([]byte, error) {
	cmd := exec.CommandContext(ctx, seamGit, "status")
	return cmd.Output()
}

// BYPASS: the literal form, bare.
func LiteralBare(ctx context.Context) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "status")
	return cmd.CombinedOutput()
}

// BYPASS: chained onto a method, so it cannot be passed to gitproc.
func Chained(ctx context.Context) ([]byte, error) {
	return exec.CommandContext(ctx, "git", "status").Output()
}

// BYPASS: a builder whose caller runs the result bare.
func buildBad(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", "status")
	return cmd
}
func CallerBare(ctx context.Context) ([]byte, error) {
	cmd := buildBad(ctx)
	return cmd.Output()
}

// CLEAN: the seam variable, run through gitproc.
func SeamRun(ctx context.Context) ([]byte, error) {
	cmd := exec.CommandContext(ctx, seamGit, "status")
	return gitproc.Output(cmd)
}

// CLEAN: a builder, and a caller that runs the result through gitproc.
func buildGood(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", "status")
	return cmd
}
func CallerGood(ctx context.Context) ([]byte, error) {
	cmd := buildGood(ctx)
	return gitproc.CombinedOutput(cmd)
}

// BYPASS (mixed use): one branch passes the command to gitproc, another runs the
// SAME command bare. The wrapped branch must not excuse the bare one.
func MixedUse(ctx context.Context, fast bool) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "status")
	if fast {
		return gitproc.Output(cmd)
	}
	return cmd.Output()
}

func other() *exec.Cmd { return nil }

// BYPASS (shadowing): the gitproc call is on a DIFFERENT variable that happens
// to share the name, so it must not excuse the outer command's bare run.
func ShadowWrapsOther(ctx context.Context, x bool) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "status")
	if x {
		cmd := other()
		_, _ = gitproc.Output(cmd)
	}
	return cmd.Output()
}

// CLEAN (shadowing): a bare run on an unrelated shadowing variable does not
// taint the outer command, which is only passed to gitproc.
func ShadowBareOther(ctx context.Context, x bool) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "status")
	if x {
		cmd := other()
		_, _ = cmd.Output()
	}
	return gitproc.Output(cmd)
}

// BYPASS (alias): the command is copied to another variable and the COPY is run
// bare. Following names would miss it; any use other than a direct method call,
// a direct gitproc argument or a builder return marks the command as escaping.
func Alias(ctx context.Context, fast bool) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "status")
	alias := cmd
	if fast {
		return gitproc.Output(cmd) // a wrapped path, so only the escape can be reported
	}
	return alias.Output()
}

func runIt(c *exec.Cmd) ([]byte, error) { return c.Output() }

// BYPASS (passed on): handed to a function that is not gitproc.
func PassedOn(ctx context.Context) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "status")
	return runIt(cmd)
}

// CLEAN: no deadline, so nothing to honour.
func NoContext() ([]byte, error) {
	cmd := exec.Command("git", "status")
	return cmd.Output()
}
`

func gitProcFindingIDs(t *testing.T, src string) []string {
	t.Helper()
	findings, err := Run(writeFixture(t, src))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var out []string
	for _, f := range findings {
		if f.Kind == KindGitExecNoProcGroup {
			out = append(out, f.Symbol)
		}
	}
	return out
}

// Recall: the seam variable (which the literal-"git" rule cannot see), the
// literal, the chained call and the bad builder's caller are all caught.
// Mutation (key on the literal "git" only): storage.SeamBare goes unreported.
func TestGitProcFunnelFlagsBypasses(t *testing.T) {
	got := gitProcFindingIDs(t, gitProcFixture)
	for _, want := range []string{"storage.SeamBare", "storage.LiteralBare", "storage.Chained", "storage.CallerBare", "storage.MixedUse", "storage.ShadowWrapsOther", "storage.Alias", "storage.PassedOn"} {
		if !slices.Contains(got, want) {
			t.Errorf("%s runs a deadline-bearing command outside gitproc and was not flagged.\n  got: %v", want, got)
		}
	}
}

// Precision: a command run through gitproc, a builder whose callers do, and a
// call with no deadline are all clean. In particular the BUILDER itself is not
// flagged: its callers are checked instead (no baseline for newLifecycleGitCmd).
func TestGitProcFunnelDoesNotFlagCleanCode(t *testing.T) {
	got := gitProcFindingIDs(t, gitProcFixture)
	for _, unwanted := range []string{"storage.SeamRun", "storage.CallerGood", "storage.buildGood", "storage.NoContext", "storage.ShadowBareOther", "storage.CallerGood"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("%s is clean and was flagged.\n  got: %v", unwanted, got)
		}
	}
}

// A package outside the scope is not looked at.
func TestGitProcFunnelIgnoresUnscopedPackages(t *testing.T) {
	src := strings.Replace(gitProcFixture, "package storage", "package elsewhere", 1)
	for _, id := range gitProcFindingIDs(t, src) {
		if !strings.HasSuffix(id, "/VACUOUS") {
			t.Errorf("an unscoped package was flagged: %s", id)
		}
	}
}

func TestGitProcFunnelReportsVacuity(t *testing.T) {
	findings, err := Run(writeFixture(t, "package storage\n"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, f := range findings {
		if f.Kind == KindGitExecNoProcGroup && strings.HasSuffix(f.Symbol, "/VACUOUS") {
			if !strings.Contains(f.Detail, "Do NOT baseline this entry") {
				t.Errorf("the vacuity finding must say not to baseline it: %s", f.Detail)
			}
			return
		}
	}
	t.Fatal("a tree with no exec.CommandContext in scope did not report vacuity: the floor is not running")
}
