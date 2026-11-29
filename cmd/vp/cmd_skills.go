// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/commands"
	vpctx "github.com/suykerbuyk/vibe-palace/internal/context"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// cmdSkills is the top-level dispatcher for `vp skills ...`. It mirrors
// the layout of `vp commands`: the bare `vp skills` command prints
// usage and delegates real work to the sub-subcommands.
func cmdSkills() *cli.Command {
	return &cli.Command{
		Name:        "skills",
		Synopsis:    "vp skills <command> [flags]",
		Description: "List the directory-form skills available for this project, inspect SKILL.md / reference bodies, report vault Templates/skills overrides of built-in skills, and reset one when you name it.",
	}
}

var skillsListFlags = []cli.FlagDef{
	{Name: "--json", Help: "Emit machine-readable JSON instead of a formatted table"},
	{Name: "--project", Arg: "SLUG", Help: "Resolve with project-tier overrides for SLUG"},
	{Name: "--wing", Arg: "SLUG", Help: "Resolve with wing-tier overrides (requires --project)"},
	{Name: "--room", Arg: "SLUG", Help: "Resolve with room-tier overrides (requires --wing)"},
}

// cmdSkillsList mirrors `vp commands list` but for directory-form skills.
// The underlying resolver already knows how to enumerate skills across
// all five precedence tiers; we simply render the same Summary shape.
func cmdSkillsList() *cli.Command {
	return &cli.Command{
		Name:          "skills list",
		RoutesProject: true,
		Synopsis:      "vp skills list [--json] [--project SLUG [--wing SLUG [--room SLUG]]]",
		Description:   "List every directory-form skill visible to this project, with the precedence tier that provides SKILL.md. Mirrors vp_list_skills.",
		Flags:         skillsListFlags,
		Examples: []cli.Example{
			{Cmd: "vp skills list", Comment: "List skills using embedded + vault tiers"},
			{Cmd: "vp skills list --json", Comment: "Emit JSON for scripts"},
			{Cmd: "vp skills list --project myapp", Comment: "Include project-tier overrides"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(skillsListFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp skills list: %v\n", err)
				return cli.ExitUser
			}

			vault, code := openVaultForProjectGated("skills list", fv.Get("--project"), fv.Get("--project") != "", false)
			if code != cli.ExitOK {
				return code
			}
			resolver := vpctx.NewResolver(vault.Root)

			summaries, err := commands.List(
				resolver, "skill",
				fv.Get("--project"), fv.Get("--wing"), fv.Get("--room"),
				60,
			)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp skills list: %v\n", err)
				return cli.ExitUser
			}

			if fv.Bool("--json") {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				if err := enc.Encode(summaries); err != nil {
					fmt.Fprintf(os.Stderr, "vp skills list: %v\n", err)
					return cli.ExitSystem
				}
				return cli.ExitOK
			}

			printSkillsTable(os.Stdout, summaries, fv.Get("--project"))
			return cli.ExitOK
		},
	}
}

func printSkillsTable(w io.Writer, summaries []commands.Summary, project string) {
	if len(summaries) == 0 {
		fmt.Fprintln(w, "No skills available.")
		return
	}
	maxName := 0
	for _, s := range summaries {
		if len(s.Name) > maxName {
			maxName = len(s.Name)
		}
	}
	if project != "" {
		fmt.Fprintf(w, "Skills available for project %q:\n\n", project)
	} else {
		fmt.Fprintln(w, "Skills available:")
		fmt.Fprintln(w)
	}
	for _, s := range summaries {
		fmt.Fprintf(w, "  %-*s  %-8s  %s\n", maxName, s.Name, s.Source, s.Brief)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, `Use "vp skills show <name>" to view SKILL.md and its references,`)
	fmt.Fprintln(w, `or "vp_skill <name>" inside an AI session to activate it.`)
}

var skillsShowFlags = []cli.FlagDef{
	{Name: "--section", Arg: "NAME", Help: "Show a specific reference (references/<NAME>.md) instead of SKILL.md"},
	{Name: "--project", Arg: "SLUG", Help: "Resolve with project-tier overrides for SLUG (default: the project detected from the working directory, as vp_skill resolves it)"},
	{Name: "--no-project", Help: "Skip the project tier: show the vault override or the built-in, even from inside a project that overrides the skill"},
	{Name: "--wing", Arg: "SLUG", Help: "Resolve with wing-tier overrides (requires a project)"},
	{Name: "--room", Arg: "SLUG", Help: "Resolve with room-tier overrides (requires --wing)"},
}

// cmdSkillsShow prints either the stripped SKILL.md body plus a
// references list, or — when --section=<name> is supplied — the raw
// body of that one reference file. The latter matches the MCP
// vp_get_skill_section tool byte-for-byte.
func cmdSkillsShow() *cli.Command {
	return &cli.Command{
		Name:          "skills show",
		RoutesProject: true,
		Synopsis:      "vp skills show <name> [--section NAME] [--project SLUG [--wing SLUG [--room SLUG]] | --no-project]",
		Description:   "Print the SKILL.md body for the named skill along with its reference list. With --section, print just that reference's body. Without --project it resolves the project detected from the working directory, exactly as vp_skill does, so run from a project directory it serves the same tier vp_skill would; --no-project skips that tier. With no vault configured it prints the built-in skill.",
		Flags:         skillsShowFlags,
		Examples: []cli.Example{
			{Cmd: "vp skills show startup-analyst", Comment: "Show SKILL.md + references list"},
			{Cmd: "vp skills show startup-analyst --section capex-opex", Comment: "Show a single reference body"},
			{Cmd: "vp skills show startup-analyst --no-project", Comment: "Show the vault or built-in copy, ignoring this project's override"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(skillsShowFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp skills show: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) != 1 {
				fmt.Fprintln(os.Stderr, "vp skills show: exactly one skill name is required")
				return cli.ExitUser
			}
			name := pos[0]

			cwd, err := os.Getwd()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp skills show: get working directory: %v\n", err)
				return cli.ExitUser
			}
			resolver, scoped, note, code := skillsShowScope(cwd,
				fv.Get("--project"), fv.Bool("--no-project"), fv.Get("--wing"), fv.Get("--room"))
			if note != "" {
				fmt.Fprintln(os.Stderr, note)
			}
			if code != cli.ExitOK {
				return code
			}

			return runSkillsShow(os.Stdout, os.Stderr, resolver, skillsShowOpts{
				Name:    name,
				Section: fv.Get("--section"),
				Project: scoped,
				Wing:    fv.Get("--wing"),
				Room:    fv.Get("--room"),
			})
		},
	}
}

// skillsShowNoVaultNote is the one stderr line `vp skills show` prints when no
// vault is configured and it serves the built-in skill instead of failing.
const skillsShowNoVaultNote = "vp skills show: no vault configured; showing the built-in skill"

// skillsShowScope decides which resolver and project scope `vp skills show`
// runs with. It is the command's testable seam: the persona shims' MCP-less
// fallback runs `vp skills show <name>` from the project directory and must get
// the body vp_skill would serve there.
//
//   - --no-project skips the project tier. Combined with --project, --wing or
//     --room it is a usage error.
//   - An explicit --project wins.
//   - Otherwise the project is storage.(*Vault).DetectedProject(cwd), the same
//     cwd default vp_skill applies through defaultCmdProject.
//   - With no vault configured — the global config file does not exist and no
//     .vibe-palace.toml on the upward walk from cwd sets vault_path — the
//     resolver has no vault root and serves the embedded skill only, with
//     skillsShowNoVaultNote. --project, --wing and --room need a vault, so they
//     are refused there. The degrade is deliberately narrow: a global config
//     without vault_path, a malformed marker, or any other error opening the
//     vault stays a usage error.
//
// note is a line for stderr: the degrade notice when code is ExitOK, or the
// error when it is not.
func skillsShowScope(cwd, project string, noProject bool, wing, room string) (resolver *vpctx.Resolver, scopedProject, note string, code int) {
	if noProject && (project != "" || wing != "" || room != "") {
		return nil, "", "vp skills show: --no-project cannot be combined with --project, --wing or --room", cli.ExitUser
	}
	vault, err := OpenProjectVaultAt(cwd)
	if err != nil {
		// Only the global config read can fail with ErrNotExist here: a cwd
		// marker is read only after the upward walk has found it.
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, "", fmt.Sprintf("vp skills show: %v", err), cli.ExitUser
		}
		if project != "" || wing != "" || room != "" {
			return nil, "", "vp skills show: no vault configured, so --project, --wing and --room have no tier to read; run without them to see the built-in skill", cli.ExitUser
		}
		return vpctx.NewResolver(""), "", skillsShowNoVaultNote, cli.ExitOK
	}
	// An explicit --project reads that project's override tier, which lives in
	// the vault the project routes to (Projects/<slug>/skills), not necessarily
	// the cwd's. Implicit detection stays on the cwd's vault. Either way the
	// vault is gated here, once, because RoutesProject exempts the global gate.
	if project != "" {
		vault, _, code = openVaultForProjectGatedAt(cwd, "skills show", project, true, false)
		if code != cli.ExitOK {
			return nil, "", "", code
		}
	} else {
		surface.EnforceWarnOnly(vault.Root)
	}
	switch {
	case noProject:
		scopedProject = ""
	case project != "":
		scopedProject = project
	default:
		scopedProject = vault.DetectedProject(cwd)
	}
	return vpctx.NewResolver(vault.Root), scopedProject, "", cli.ExitOK
}

type skillsShowOpts struct {
	Name    string
	Section string
	Project string
	Wing    string
	Room    string
}

// runSkillsShow is the testable core of `vp skills show`. Keeping the
// filesystem / resolver dependencies explicit makes it easy to exercise
// both the SKILL.md path and the --section path from unit tests.
func runSkillsShow(stdout, stderr io.Writer, resolver *vpctx.Resolver, opts skillsShowOpts) int {
	if opts.Section != "" {
		data, source, err := resolver.ResolveSkillSection(
			opts.Name, opts.Section, opts.Project, opts.Wing, opts.Room,
		)
		if err != nil {
			fmt.Fprintf(stderr, "vp skills show: %v\n", err)
			return cli.ExitUser
		}
		fmt.Fprintf(stdout, "# skill: %s | section: %s | source: %s\n\n",
			opts.Name, opts.Section, source)
		stdout.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' {
			fmt.Fprintln(stdout)
		}
		return cli.ExitOK
	}

	sd, source, err := resolver.ResolveSkillDir(
		opts.Name, opts.Project, opts.Wing, opts.Room,
	)
	if err != nil {
		fmt.Fprintf(stderr, "vp skills show: %v\n", err)
		return cli.ExitUser
	}
	fmt.Fprintf(stdout, "# skill: %s | source: %s\n\n", opts.Name, source)
	stdout.Write(sd.SkillMDBody)
	if len(sd.SkillMDBody) > 0 && sd.SkillMDBody[len(sd.SkillMDBody)-1] != '\n' {
		fmt.Fprintln(stdout)
	}
	if len(sd.ReferenceNames) > 0 {
		refs := append([]string(nil), sd.ReferenceNames...)
		sort.Strings(refs)
		fmt.Fprintln(stdout, "\nReferences (fetch with --section=<name>):")
		for _, r := range refs {
			fmt.Fprintf(stdout, "  - %s\n", r)
		}
	}
	return cli.ExitOK
}

var skillsUpgradeFlags = []cli.FlagDef{
	{Name: "--dry-run", Help: "Print the report as a plan table"},
	{Name: "--overwrite", Help: "Accepted for compatibility; there is nothing to accept — vp skills upgrade never resets an override"},
	{Name: "--only", Arg: "NAME", Help: "Report only the named skill (all files under it)"},
	{Name: "--granular", Help: "List per file instead of per skill directory"},
}

// cmdSkillsUpgrade reports how the vault's Templates/skills/ copies compare to
// the built-in skills. It writes nothing: a vault override of a built-in skill
// is the operator's and is listed as [keep], and `vp skills reset NAME` is the
// only command that removes one. The skill SHIMS a project carries are `vp
// commands upgrade`'s.
func cmdSkillsUpgrade() *cli.Command {
	return &cli.Command{
		Name:        "skills upgrade",
		Synopsis:    "vp skills upgrade [--dry-run] [--overwrite] [--only NAME] [--granular]",
		Description: "Report every vault Templates/skills/ override of a built-in skill, one [keep] line per skill (per file with --granular). It never writes or removes a Templates/ file, in any mode: `vp skills reset NAME` removes an override on request, keeping a backup. Project skill shims are refreshed by `vp commands upgrade`.",
		Flags:       skillsUpgradeFlags,
		Examples: []cli.Example{
			{Cmd: "vp skills upgrade", Comment: "List the vault's skill overrides, one line per skill"},
			{Cmd: "vp skills upgrade --dry-run", Comment: "Show the comparison as a plan table"},
			{Cmd: "vp skills upgrade --only startup-analyst", Comment: "Report a single skill's files"},
			{Cmd: "vp skills upgrade --granular", Comment: "List per file instead of per skill"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(skillsUpgradeFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp skills upgrade: %v\n", err)
				return cli.ExitUser
			}
			return runSkillsUpgrade(skillsUpgradeOpts{
				DryRun:    fv.Bool("--dry-run"),
				Overwrite: fv.Bool("--overwrite"),
				Only:      fv.Get("--only"),
				Granular:  fv.Bool("--granular"),
				Stdout:    os.Stdout,
				Stderr:    os.Stderr,
			})
		},
	}
}

type skillsUpgradeOpts struct {
	DryRun    bool
	Overwrite bool
	Only      string
	Granular  bool
	Stdout    io.Writer
	Stderr    io.Writer
	// VaultRootOverride, when non-empty, bypasses openProjectVault().
	VaultRootOverride string
}

// skillGroupID returns the skill name for a nested skill-file change — the
// first path segment before the first "/" in c.Name. It groups SKILL.md and
// every reference of one skill into one line of the report.
func skillGroupID(c commands.Change) string {
	n := c.Name
	if before, _, ok := strings.Cut(n, "/"); ok {
		return before
	}
	return n
}

// runSkillsUpgrade is report-only. It reads the vault and prints; it never
// reads stdin and never writes, so every mode exits 0 unless the plan cannot
// be built.
func runSkillsUpgrade(opts skillsUpgradeOpts) int {
	vaultRoot := opts.VaultRootOverride
	if vaultRoot == "" {
		vault, err := openProjectVault()
		if err != nil {
			fmt.Fprintf(opts.Stderr, "vp skills upgrade: %v\n", err)
			return cli.ExitUser
		}
		vaultRoot = vault.Root
	}
	resolver := vpctx.NewResolver(vaultRoot)

	plan, err := commands.Plan(resolver, commands.PlanOptions{
		ResourceTypes: []string{"skill"},
		Only:          opts.Only,
	})
	if err != nil {
		fmt.Fprintf(opts.Stderr, "vp skills upgrade: %v\n", err)
		return cli.ExitUser
	}

	overrides, stale, unchanged, unneeded := 0, 0, 0, 0
	for _, c := range plan {
		switch c.Kind {
		case commands.ChangeOverride:
			overrides++
		case commands.ChangeStale:
			// vp's bytes pending a prune by vp config sync; not kept.
			stale++
		case commands.ChangeUnchanged:
			unchanged++
		case commands.ChangeUnneeded:
			// See cmd_commands.go: unneeded is not unchanged.
			unneeded++
		}
	}

	if opts.Overwrite {
		fmt.Fprintln(opts.Stdout, "--overwrite: nothing to accept — vp skills upgrade never resets an override; use vp skills reset NAME")
	}

	if opts.DryRun {
		printSkillsUpgradePlan(opts.Stdout, plan, opts.Granular)
		fmt.Fprintf(opts.Stdout,
			"\nSummary (dry run): %d override(s) kept, %d stale cop(y/ies) pending a prune by vp config sync, %d unchanged, %d unneeded.\n",
			overrides, stale, unchanged, unneeded)
		return cli.ExitOK
	}

	printSkillKeepLines(opts.Stdout, plan, opts.Granular)
	switch {
	case overrides == 0 && stale == 0:
		fmt.Fprintln(opts.Stdout, "No vault Templates/skills override of a built-in skill. Nothing to do.")
	case overrides == 0:
		fmt.Fprintf(opts.Stdout, "\nNo vault Templates/skills override of a built-in skill; %d stale cop(y/ies) of built-in skill files pending a prune by vp config sync. Nothing was written.\n", stale)
	default:
		fmt.Fprintf(opts.Stdout, "\nDone. %d override file(s) of built-in skills kept; nothing was written.\n", overrides)
		if stale > 0 {
			fmt.Fprintf(opts.Stdout, "%d stale cop(y/ies) of built-in skill files pending a prune by vp config sync.\n", stale)
		}
	}
	return cli.ExitOK
}

// printSkillKeepLines prints the [keep] report: one line per skill with an
// override, naming the files that differ, or one line per file when granular;
// and one [stale] line per earlier shipped version of a built-in skill file,
// which `vp config sync` prunes.
func printSkillKeepLines(w io.Writer, plan []commands.Change, granular bool) {
	for _, c := range plan {
		if c.Kind == commands.ChangeStale {
			fmt.Fprintln(w, staleLine("Templates/skills/"+c.Name))
		}
	}
	if granular {
		for _, c := range plan {
			if c.Kind != commands.ChangeOverride {
				continue
			}
			fmt.Fprintf(w, "[keep] Templates/skills/%s — override of a built-in (vault %s, embedded %s); vp skills upgrade never resets one — to remove it: vp skills reset %s\n",
				c.Name, c.VaultHash, c.EmbeddedHash, c.Name)
		}
		return
	}
	var order []string
	files := map[string][]string{}
	for _, c := range plan {
		if c.Kind != commands.ChangeOverride {
			continue
		}
		id := skillGroupID(c)
		if _, ok := files[id]; !ok {
			order = append(order, id)
		}
		files[id] = append(files[id], strings.TrimPrefix(c.Name, id+"/"))
	}
	for _, id := range order {
		fmt.Fprintf(w, "[keep] Templates/skills/%s/ — override of a built-in (%d file(s) differ: %s); vp skills upgrade never resets one — to remove it: vp skills reset %s\n",
			id, len(files[id]), strings.Join(files[id], ", "), id)
	}
}

// printSkillsUpgradePlan emits a dry-run-style plan. When granular is
// false, entries are grouped by skill directory so the user sees one
// block per skill.
func printSkillsUpgradePlan(w io.Writer, plan []commands.Change, granular bool) {
	if len(plan) == 0 {
		fmt.Fprintln(w, "No embedded skill files to compare.")
		return
	}
	fmt.Fprintln(w, "Skills upgrade plan:")
	if granular {
		for _, c := range plan {
			printPlanLine(w, "  ", c.Name, skillGroupID(c), c)
		}
		return
	}
	// Group by skill (first segment). Within each group, list member
	// files in their plan-order.
	type grp struct {
		id     string
		member []commands.Change
	}
	var groups []grp
	idx := map[string]int{}
	for _, c := range plan {
		id := skillGroupID(c)
		if i, ok := idx[id]; ok {
			groups[i].member = append(groups[i].member, c)
			continue
		}
		idx[id] = len(groups)
		groups = append(groups, grp{id: id, member: []commands.Change{c}})
	}
	for _, g := range groups {
		fmt.Fprintf(w, "  skill %s:\n", g.id)
		for _, c := range g.member {
			printPlanLine(w, "    ", strings.TrimPrefix(c.Name, g.id+"/"), g.id, c)
		}
	}
}

// printPlanLine prints one skill-file row of the plan, labelled label and
// indented by indent. An override row names the reset that removes it.
func printPlanLine(w io.Writer, indent, label, skill string, c commands.Change) {
	switch c.Kind {
	case commands.ChangeOverride:
		fmt.Fprintf(w, "%soverride  %s  (vault %s, embedded %s; kept — vp skills reset %s removes it)\n",
			indent, label, c.VaultHash, c.EmbeddedHash, skill)
	case commands.ChangeStale:
		fmt.Fprintf(w, "%s%s\n", indent, staleLine("Templates/skills/"+c.Name))
	case commands.ChangeUnchanged:
		fmt.Fprintf(w, "%sunchanged %s\n", indent, label)
	case commands.ChangeUnneeded:
		fmt.Fprintf(w, "%sunneeded  %s  (no local override; embedded floor serves it)\n", indent, label)
	}
}
