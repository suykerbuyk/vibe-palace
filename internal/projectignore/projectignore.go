// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package projectignore decides where vp's host-local ignore lines for a project
// go, given what git says the team owns.
//
// storage.CanonicalProjectGitignorePatterns assumes every vp artifact directory
// (/.claude/, /.grok/, /.agents/) and file belongs to this host alone. In a team
// repository that is false: .claude/settings.json and .claude/skills/** are often
// tracked and shared. An ignore rule over a tracked directory does nothing for
// the files already tracked, but if it is committed it silently hides every NEW
// shared file under it. And appending the rules to a tracked .gitignore is a
// permanent uncommitted diff in a file the team owns.
//
// So, for a project inside a git work tree:
//
//   - a pattern whose cover (the path it names) holds a tracked path is NEVER
//     written anywhere; vp's own emitted names (the vpc-*/vps-* shims, the Grok
//     plugin dir) get narrow globs instead, taken from the shims package's own
//     constants so there is one home for the names (D3);
//   - when .gitignore is tracked it is never edited: the lines go to this clone's
//     shared info/exclude through gitexclude.EnsureLines, append-only, and a line
//     already effectively ignored by any source is not added (D2);
//   - when that cannot be done the lines are returned to be printed and nothing
//     is applied (D2 fallback);
//   - an untracked or absent .gitignore, and a directory that is not a work tree
//     at all, behave exactly as before.
//
// It is its own package because storage cannot import gitexclude (gitexclude
// imports storage for its ignore probing).
package projectignore

import (
	"fmt"
	"path"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/gitexclude"
	"github.com/suykerbuyk/vibe-palace/internal/shims"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// Skipped is a canonical pattern that was not written, and why.
type Skipped struct {
	Pattern string
	Why     string
}

// Plan is what vp wants ignored in a project, given git's view of ownership.
type Plan struct {
	// Repo is false for a directory that is not in a git work tree.
	Repo bool
	// GitignoreTracked is true when the project's .gitignore is tracked.
	GitignoreTracked bool
	// Lines are the lines to ensure, in order: canonical patterns whose cover
	// holds no tracked path, then the narrow globs that replaced the rest.
	Lines []string
	// Skipped are the canonical patterns not written because a tracked path is
	// under their cover.
	Skipped []Skipped
}

// Report is what Reconcile did.
type Report struct {
	Plan
	// Target names where the lines went: ".gitignore", ".git/info/exclude" (the
	// shared exclude) or "" when nothing was written.
	Target string
	// Added are lines appended to the shared exclude; AlreadyIgnored are lines
	// skipped because git already ignores their probe paths by another rule.
	Added          []string
	AlreadyIgnored []Skipped
	// Printed are the lines vp could not apply (D2 fallback): the operator adds
	// them. Nothing was written when this is non-empty.
	Printed []string
	// Overridden are probe paths still visible after the lines landed.
	Overridden []gitexclude.Override
}

// narrowGlobs are the vp-owned names inside a directory vp cannot ignore whole.
// Every spelling comes from the shims package's constants.
func narrowGlobs(dir string) []string {
	cmd := "/" + shims.ShimDir + "/" + shims.FilePrefix + "*.md"
	switch dir {
	case ".claude":
		return []string{
			cmd,
			"/" + shims.ClaudeSkillsDir + "/" + shims.FilePrefix + "*/",
			"/" + shims.ClaudeSkillsDir + "/" + shims.SkillFilePrefix + "*/",
		}
	case ".grok":
		return []string{
			"/" + shims.GrokCommandsPluginDir + "/",
			"/" + shims.GrokSkillsDir + "/" + shims.FilePrefix + "*/",
			"/" + shims.GrokSkillsDir + "/" + shims.SkillFilePrefix + "*/",
		}
	case ".agents":
		return []string{
			"/" + shims.CodexSkillsDir + "/" + shims.FilePrefix + "*/",
			"/" + shims.CodexSkillsDir + "/" + shims.SkillFilePrefix + "*/",
		}
	}
	return nil
}

// cover is the path a canonical pattern names: "/.claude/" -> ".claude".
func cover(pattern string) string {
	return strings.Trim(pattern, "/")
}

// Probe returns a representative path a line is meant to ignore, for asking git
// whether the line (or something else) already does.
func Probe(line string) string {
	p := strings.TrimPrefix(line, "/")
	p = strings.ReplaceAll(p, "*", "probe")
	if strings.HasSuffix(p, "/") {
		p += "vp-probe-x"
	}
	return p
}

// BuildPlan asks git what the team owns and returns what vp should ignore.
// A repository that is identified but cannot answer is an error: no write may
// proceed on a guess.
func BuildPlan(root string) (Plan, error) {
	covers := make([]string, 0, len(storage.CanonicalProjectGitignorePatterns)+1)
	covers = append(covers, ".gitignore")
	for _, p := range storage.CanonicalProjectGitignorePatterns {
		covers = append(covers, cover(p))
	}
	own, err := storage.ProjectOwnership(root, covers...)
	if err != nil {
		return Plan{}, fmt.Errorf("project ignore: %w", err)
	}
	if !own.Repo {
		return Plan{Lines: append([]string(nil), storage.CanonicalProjectGitignorePatterns...)}, nil
	}
	pl := Plan{Repo: true, GitignoreTracked: own.IsTracked(".gitignore")}
	seen := map[string]bool{}
	add := func(l string) {
		if !seen[l] {
			seen[l] = true
			pl.Lines = append(pl.Lines, l)
		}
	}
	var globs []string
	for _, p := range storage.CanonicalProjectGitignorePatterns {
		c := cover(p)
		if !own.IsTracked(c) {
			add(p)
			continue
		}
		pl.Skipped = append(pl.Skipped, Skipped{Pattern: p, Why: "tracked files under " + c})
		globs = append(globs, narrowGlobs(path.Clean(c))...)
	}
	for _, g := range globs {
		add(g)
	}
	return pl, nil
}

// Reconcile applies BuildPlan. See the package comment for the routing. An error
// means nothing was written; a Report with Printed set means vp could not apply
// the lines and the operator should.
func Reconcile(root string) (Report, error) {
	pl, err := BuildPlan(root)
	if err != nil {
		return Report{}, err
	}
	rep := Report{Plan: pl}
	switch {
	case !pl.Repo:
		// Not a work tree: today's behavior, exactly.
		if err := storage.ReconcileProjectGitignore(root); err != nil {
			return rep, err
		}
		rep.Target = ".gitignore"
		return rep, nil
	case !pl.GitignoreTracked:
		if err := storage.ReconcileProjectGitignoreLines(root, pl.Lines); err != nil {
			return rep, err
		}
		rep.Target = ".gitignore"
		return rep, nil
	}

	// A tracked .gitignore is the team's: never edited. Skip lines git already
	// ignores by any source (effective matching), then append the rest to the
	// shared exclude in one locked write.
	probes := make([]string, len(pl.Lines))
	for i, l := range pl.Lines {
		probes[i] = Probe(l)
	}
	verdicts, err := storage.GitPathIgnoreVerdicts(root, probes)
	if err != nil {
		rep.Printed = pl.Lines
		return rep, fmt.Errorf("could not ask git what is already ignored: %w", err)
	}
	var need, needProbes []string
	for i, l := range pl.Lines {
		if v := verdicts[probes[i]]; v.Ignored {
			rep.AlreadyIgnored = append(rep.AlreadyIgnored, Skipped{Pattern: l,
				Why: fmt.Sprintf("already ignored by %s:%d %s", v.Source, v.Line, v.Pattern)})
			continue
		}
		need = append(need, l)
		needProbes = append(needProbes, probes[i])
	}
	if len(need) == 0 {
		return rep, nil
	}
	er, err := gitexclude.EnsureLines(root, need, needProbes)
	rep.Added, rep.Overridden = er.Added, er.Overridden
	if len(er.Added) > 0 || len(er.Present) > 0 {
		rep.Target = ".git/info/exclude"
	}
	if err != nil && len(er.Added) == 0 {
		// Nothing landed: hand the lines to the operator (D2 fallback).
		rep.Printed = need
		rep.Target = ""
		return rep, fmt.Errorf("could not write the shared .git/info/exclude: %w", err)
	}
	return rep, err
}

// Rows renders a Report as human lines: the one-line summary, whether it is a
// problem (true: the operator has something to do), and the detail lines. It is
// shared by `vp init` and `vp commands upgrade` so the two say the same thing.
func (r Report) Rows() (summary string, problem bool, details []string) {
	summary = "host-local vp artifacts ignored"
	if len(r.Printed) > 0 {
		summary = "could not apply vp's ignore lines — nothing was written"
		problem = true
		details = append(details, "add these lines to .git/info/exclude (this clone) or your .gitignore:")
		for _, l := range r.Printed {
			details = append(details, "  "+l)
		}
	}
	if r.Target != "" && r.Repo {
		where := r.Target
		if r.Target == ".git/info/exclude" {
			where = "the shared .git/info/exclude (the tracked .gitignore is the team's and is not edited)"
		}
		if len(r.Added) > 0 {
			details = append(details, "added to "+where+": "+strings.Join(r.Added, ", "))
		}
	}
	for _, s := range r.Skipped {
		details = append(details, fmt.Sprintf("not written: %s (%s)", s.Pattern, s.Why))
	}
	for _, s := range r.AlreadyIgnored {
		details = append(details, fmt.Sprintf("skipped %s: %s", s.Pattern, s.Why))
	}
	for _, o := range r.Overridden {
		problem = true
		details = append(details, fmt.Sprintf("still visible to git: %s (%s:%d %s)", o.Path, o.Verdict.Source, o.Verdict.Line, o.Verdict.Pattern))
	}
	if problem && len(r.Printed) == 0 {
		summary = "vp's ignore lines are in place but another rule still shows some of its paths"
	}
	return summary, problem, details
}
