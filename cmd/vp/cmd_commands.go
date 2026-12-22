// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/commands"
	vpctx "github.com/suykerbuyk/vibe-palace/internal/context"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/projectignore"
	"github.com/suykerbuyk/vibe-palace/internal/shims"
	"github.com/suykerbuyk/vibe-palace/internal/skills"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

func cmdCommands() *cli.Command {
	return &cli.Command{
		Name:        "commands",
		Synopsis:    "vp commands <command> [flags]",
		Description: "List the commands available for this project, refresh this project's command and skill shims and agent-file blocks, and reset a vault Templates/ override of a built-in command when you name it.",
	}
}

var commandsListFlags = []cli.FlagDef{
	{Name: "--json", Help: "Emit machine-readable JSON instead of a formatted table"},
	{Name: "--project", Arg: "SLUG", Help: "Resolve with project-tier overrides for SLUG"},
	{Name: "--wing", Arg: "SLUG", Help: "Resolve with wing-tier overrides (requires --project)"},
	{Name: "--room", Arg: "SLUG", Help: "Resolve with room-tier overrides (requires --wing)"},
}

func cmdCommandsList() *cli.Command {
	return &cli.Command{
		Name:          "commands list",
		RoutesProject: true,
		Synopsis:      "vp commands list [--json] [--project SLUG [--wing SLUG [--room SLUG]]]",
		Description:   "List every command visible to this project, with the precedence tier that provides it. Mirrors vp_list_commands.",
		Flags:         commandsListFlags,
		Examples: []cli.Example{
			{Cmd: "vp commands list", Comment: "List commands using embedded + vault tiers"},
			{Cmd: "vp commands list --json", Comment: "Emit JSON for scripts"},
			{Cmd: "vp commands list --project myapp", Comment: "Include project-tier overrides"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(commandsListFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp commands list: %v\n", err)
				return cli.ExitUser
			}

			vault, code := openVaultForProjectGated("commands list", fv.Get("--project"), fv.Get("--project") != "", false)
			if code != cli.ExitOK {
				return code
			}
			resolver := vpctx.NewResolver(vault.Root)

			summaries, err := commands.List(
				resolver, "command",
				fv.Get("--project"), fv.Get("--wing"), fv.Get("--room"),
				60,
			)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp commands list: %v\n", err)
				return cli.ExitUser
			}

			if fv.Bool("--json") {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				if err := enc.Encode(summaries); err != nil {
					fmt.Fprintf(os.Stderr, "vp commands list: %v\n", err)
					return cli.ExitSystem
				}
				return cli.ExitOK
			}

			printCommandsTable(os.Stdout, summaries, fv.Get("--project"))
			return cli.ExitOK
		},
	}
}

func printCommandsTable(w io.Writer, summaries []commands.Summary, project string) {
	if len(summaries) == 0 {
		fmt.Fprintln(w, "No commands available.")
		return
	}
	maxName, maxAlias := 0, 0
	for _, s := range summaries {
		if len(s.Name) > maxName {
			maxName = len(s.Name)
		}
		if len(s.Alias) > maxAlias {
			maxAlias = len(s.Alias)
		}
	}
	if project != "" {
		fmt.Fprintf(w, "Commands available for project %q:\n\n", project)
	} else {
		fmt.Fprintln(w, "Commands available:")
		fmt.Fprintln(w)
	}
	for _, s := range summaries {
		fmt.Fprintf(w, "  %-*s  %-*s  %-8s  %s\n",
			maxName, s.Name, maxAlias, s.Alias, s.Source, s.Brief)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, `Use "vp_get_command <name>" (or type vpc-<name> in an AI session)`)
	fmt.Fprintln(w, "to retrieve the full command instructions.")
}

var commandsUpgradeFlags = []cli.FlagDef{
	{Name: "--dry-run", Help: "Print the upgrade plan without writing"},
	{Name: "--overwrite", Help: "Accept every shim and agent-file change without prompting (required in non-TTY); never resets a Templates/ override"},
	{Name: "--only", Arg: "NAME", Help: "Consider only the named command's shims and vault copy"},
}

func cmdCommandsUpgrade() *cli.Command {
	return &cli.Command{
		Name:        "commands upgrade",
		Synopsis:    "vp commands upgrade [--dry-run] [--overwrite] [--only NAME]",
		Description: "Bring this project's vp-owned files up to date: the .claude/commands/vpc-*.md shims (and the Grok twins), the vps-* skill shims, the managed blocks in agent files (CLAUDE.md, AGENTS.md, …), the project .gitignore and the commit hook. Each change is prompted (accept, skip, accept-all) unless --overwrite is given. A vault Templates/commands/ override of a built-in is listed as [keep] and never changed, in any mode — `vp commands reset NAME` removes one on request. Project/wing/room overrides are never touched.",
		Flags:       commandsUpgradeFlags,
		Examples: []cli.Example{
			{Cmd: "vp commands upgrade", Comment: "Interactive upgrade of shims and agent-file blocks"},
			{Cmd: "vp commands upgrade --dry-run", Comment: "Show the plan without writing"},
			{Cmd: "vp commands upgrade --overwrite", Comment: "Accept every shim and agent-file change without prompting"},
			{Cmd: "vp commands upgrade --only restart", Comment: "Consider only the restart command's shims"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(commandsUpgradeFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp commands upgrade: %v\n", err)
				return cli.ExitUser
			}
			return runCommandsUpgrade(commandsUpgradeOpts{
				DryRun:    fv.Bool("--dry-run"),
				Overwrite: fv.Bool("--overwrite"),
				Only:      fv.Get("--only"),
				Stdin:     os.Stdin,
				Stdout:    os.Stdout,
				Stderr:    os.Stderr,
			})
		},
	}
}

type commandsUpgradeOpts struct {
	DryRun    bool
	Overwrite bool
	Only      string
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
	// InteractiveOverride, when non-nil, forces interactive on/off for tests.
	InteractiveOverride *bool
	// VaultRootOverride, when non-empty, bypasses openProjectVault().
	// Test-only seam.
	VaultRootOverride string
	// ProjectRootOverride, when non-empty, replaces os.Getwd() for agent-block
	// scanning. Test-only seam.
	ProjectRootOverride string
}

func runCommandsUpgrade(opts commandsUpgradeOpts) int {
	vaultRoot := opts.VaultRootOverride
	if vaultRoot == "" {
		vault, err := openProjectVault()
		if err != nil {
			fmt.Fprintf(opts.Stderr, "vp commands upgrade: %v\n", err)
			return cli.ExitUser
		}
		vaultRoot = vault.Root
	}
	resolver := vpctx.NewResolver(vaultRoot)

	plan, err := commands.Plan(resolver, commands.PlanOptions{Only: opts.Only})
	if err != nil {
		fmt.Fprintf(opts.Stderr, "vp commands upgrade: %v\n", err)
		return cli.ExitUser
	}

	// The template plan is a REPORT. An override (a vault Templates/ copy that
	// differs from the built-in) is the operator's, and this command never
	// writes or removes a Templates/ file: it lists each one as kept and names
	// the reset verb that removes it on request. An override is therefore not
	// pending work — though the shim drift it causes (a changed brief) is, and
	// is counted with the shims below.
	// A stale copy (an earlier shipped version of a built-in) is neither: it
	// is vp's bytes, which `vp config sync` prunes, and it shadows the
	// current built-in until then — reported, never counted as kept.
	overrides, stale, unchanged, unneeded, custom := 0, 0, 0, 0, 0
	for _, c := range plan {
		switch c.Kind {
		case commands.ChangeOverride:
			overrides++
		case commands.ChangeStale:
			stale++
		case commands.ChangeUnchanged:
			unchanged++
		case commands.ChangeUnneeded:
			// Counted apart from unchanged on purpose: "unchanged" means a
			// vault copy was compared and matched, "unneeded" means there is
			// no vault copy and none is wanted. Folding them would report a
			// comparison that never happened.
			unneeded++
		}
	}
	// Count vault-only (custom) templates: listed by resolver as source=vault
	// but not in the embedded name set.
	embeddedNames, _ := resolver.ListEmbedded("command")
	embeddedSet := map[string]bool{}
	for _, n := range embeddedNames {
		embeddedSet[n] = true
	}
	allVault, _ := resolver.ListResourcesScoped("command", "", "", "")
	for _, ri := range allVault {
		if ri.Source == "vault" && !embeddedSet[ri.Name] {
			custom++
		}
	}

	// Scan agent files (CLAUDE.md, AGENTS.md, …) for stale managed blocks.
	// Skip when --only is set so targeted template updates don't sweep in
	// unrelated agent-file rewrites.
	projectRoot := opts.ProjectRootOverride
	if projectRoot == "" {
		projectRoot, _ = os.Getwd()
	}
	var blockChanges []commands.BlockChange
	if opts.Only == "" && projectRoot != "" {
		bc, err := commands.ScanAgentBlocks(projectRoot)
		if err != nil {
			fmt.Fprintf(opts.Stderr, "vp commands upgrade: scan agent blocks: %v\n", err)
		} else {
			blockChanges = bc
		}
	}
	pendingBlocks := 0
	for _, b := range blockChanges {
		if blockActionable(b) {
			pendingBlocks++
		}
	}

	// Slash-command shims: compute the plan against the project root so we
	// can present shim drift alongside template + agent-block drift. Scoped
	// by --only to the matching shim (Stale entries for other names are
	// filtered out so a targeted run never sweeps unrelated state).
	shimPlan, shimErr := planShims(resolver, projectRoot, opts.Only)
	if shimErr != nil {
		fmt.Fprintf(opts.Stderr, "vp commands upgrade: shim plan: %v\n", shimErr)
	}

	// Grok native command shims (first-class /vpc-* via .grok/plugins/...).
	// Emitted only when Grok is detected, using identical bodies.
	var grokShimPlan []shims.Change
	if shims.GrokPresent(projectRoot) {
		var gerr error
		grokShimPlan, gerr = planGrokCommandShims(resolver, projectRoot, opts.Only)
		if gerr != nil {
			fmt.Fprintf(opts.Stderr, "vp commands upgrade: grok shim plan: %v\n", gerr)
		}
	}
	shimAdd, shimUpd, shimStale, shimCustom := 0, 0, 0, 0
	for _, c := range shimPlan {
		switch c.Kind {
		case shims.New:
			shimAdd++
		case shims.Modified:
			shimUpd++
		case shims.Stale:
			shimStale++
		case shims.CustomChange:
			shimCustom++
		}
	}
	grokShimAdd, grokShimUpd, grokShimStale, grokShimCustom := 0, 0, 0, 0
	for _, c := range grokShimPlan {
		switch c.Kind {
		case shims.New:
			grokShimAdd++
		case shims.Modified:
			grokShimUpd++
		case shims.Stale:
			grokShimStale++
		case shims.CustomChange:
			grokShimCustom++
		}
	}
	pendingShims := shimAdd + shimUpd + shimStale + grokShimAdd + grokShimUpd + grokShimStale

	// Per-project skill shims: ClaudeSkill always; CursorRule when a Cursor
	// layout is present. Planned against the project root so we can present
	// skill-shim drift alongside command-shim drift, then prompt + apply it
	// through the same UX. Scoped by --only the same way command shims are.
	skillPlan, skillErr := planSkillShims(resolver, projectRoot, opts.Only)
	if skillErr != nil {
		fmt.Fprintf(opts.Stderr, "vp commands upgrade: skill shim plan: %v\n", skillErr)
	}
	skillAdd, skillUpd, skillStale, skillCustom := 0, 0, 0, 0
	for _, c := range skillPlan {
		switch c.Kind {
		case shims.New:
			skillAdd++
		case shims.Modified:
			skillUpd++
		case shims.Stale:
			skillStale++
		case shims.CustomChange:
			skillCustom++
		}
	}
	pendingSkillShims := skillAdd + skillUpd + skillStale

	if opts.DryRun {
		printUpgradePlan(opts.Stdout, plan)
		printBlockPlan(opts.Stdout, blockChanges)
		printShimPlan(opts.Stdout, shimPlan)
		if len(grokShimPlan) > 0 {
			printGrokCommandShimPlan(opts.Stdout, grokShimPlan)
		}
		printSkillShimPlan(opts.Stdout, skillPlan)
		fmt.Fprintf(opts.Stdout,
			"\nSummary (dry run): %d override(s) kept, %d stale cop(y/ies) pending a prune by vp config sync, %d unchanged, %d unneeded, %d custom, %d agent-file block(s) need updating, shims: %d new, %d updated, %d stale, %d custom, grok shims: %d new, %d updated, %d stale, %d custom, skill shims: %d new, %d updated, %d stale, %d custom.\n",
			overrides, stale, unchanged, unneeded, custom, pendingBlocks,
			shimAdd, shimUpd, shimStale, shimCustom,
			grokShimAdd, grokShimUpd, grokShimStale, grokShimCustom,
			skillAdd, skillUpd, skillStale, skillCustom)
		if pendingBlocks+pendingShims+pendingSkillShims > 0 {
			return cli.ExitUser // non-zero — manual review required
		}
		return cli.ExitOK
	}

	printCommandKeepLines(opts.Stdout, plan)

	interactive := cli.IsTerminal(os.Stdin) && !opts.Overwrite
	if opts.InteractiveOverride != nil {
		interactive = *opts.InteractiveOverride && !opts.Overwrite
	}
	if !opts.Overwrite && !interactive {
		// Non-interactive and not --overwrite: refuse to silently write.
		// But we still proceed if there is nothing to do.
		if pendingBlocks+pendingShims+pendingSkillShims == 0 {
			switch {
			case overrides > 0 || stale > 0:
				fmt.Fprintf(opts.Stdout, "Agent blocks and shims match; %s. Nothing to do.\n", keptAndStale(overrides, stale))
			default:
				fmt.Fprintln(opts.Stdout, "All embedded templates, agent blocks, and shims match. Nothing to do.")
			}
			return cli.ExitOK
		}
		fmt.Fprintln(opts.Stderr,
			"vp commands upgrade: stdin is not a terminal and --overwrite was not set.")
		fmt.Fprintln(opts.Stderr,
			"Re-run with --overwrite to accept every shim and agent-file change (it never resets a Templates/ override), or --dry-run to preview.")
		return cli.ExitUser
	}

	reader := bufio.NewReader(opts.Stdin)
	acceptAll := opts.Overwrite
	acceptedCount, skippedCount := 0, 0

	// Agent-file managed blocks: collect acceptances using the same prompt.
	acceptedBlocks := make([]commands.BlockChange, 0, len(blockChanges))
	for _, b := range blockChanges {
		if !blockActionable(b) {
			switch b.Kind {
			case commands.BlockTracked:
				fmt.Fprintf(opts.Stdout, "[skip] agent-block %s (tracked by git — not modified)\n", b.Target.DisplayName)
			case commands.BlockOutsideRoot:
				fmt.Fprintf(opts.Stdout, "[skip] agent-block %s (resolves outside the project root — not modified)\n", b.Target.DisplayName)
			case commands.BlockOwnershipUnknown:
				fmt.Fprintf(opts.Stdout, "[skip] agent-block %s (could not tell whether it is tracked by git — not modified)\n", b.Target.DisplayName)
			}
			continue
		}
		if acceptAll {
			acceptedBlocks = append(acceptedBlocks, b)
			acceptedCount++
			fmt.Fprintf(opts.Stdout, "[accept] agent-block %s (%s)\n",
				b.Target.DisplayName, b.Kind)
			continue
		}
		fmt.Fprintf(opts.Stdout, "\n=== agent-block %s (%s) ===\n",
			b.Target.DisplayName, b.Kind)
		if b.Kind == commands.BlockStale {
			fmt.Fprintf(opts.Stdout, "Present sha=%s → expected sha=%s\n",
				b.PresentSha, b.ExpectedSha)
		} else {
			fmt.Fprintf(opts.Stdout, "No managed block present; one will be appended (sha=%s).\n",
				b.ExpectedSha)
		}
		choice, err := cli.PromptChoice(opts.Stdout, reader)
		if err != nil {
			fmt.Fprintf(opts.Stderr, "vp commands upgrade: %v\n", err)
			return cli.ExitSystem
		}
		switch choice {
		case "a":
			acceptedBlocks = append(acceptedBlocks, b)
			acceptedCount++
		case "A":
			acceptedBlocks = append(acceptedBlocks, b)
			acceptedCount++
			acceptAll = true
		case "s":
			skippedCount++
		case "q":
			fmt.Fprintln(opts.Stdout, "Aborting — no further changes applied.")
			return applyAndReport(opts.Stdout, opts.Stderr, projectRoot, acceptedBlocks, nil, nil, nil,
				acceptedCount, skippedCount, custom, overrides, stale, shimCustom, grokShimCustom, skillCustom)
		}
	}

	// Slash-command shims: per-entry prompts for New / Modified / Stale.
	// Unchanged and CustomChange entries never surface here. Stale prompts
	// make deletion consequence explicit; only accepted entries reach Apply.
	acceptedShims := make([]shims.Change, 0, len(shimPlan))
	acceptedGrokShims := make([]shims.Change, 0, len(grokShimPlan))
	for _, s := range shimPlan {
		if s.Kind == shims.UnchangedChange || s.Kind == shims.CustomChange {
			continue
		}
		if acceptAll {
			acceptedShims = append(acceptedShims, s)
			acceptedCount++
			fmt.Fprintf(opts.Stdout, "[accept] shim %s (%s)\n", s.Name, s.Kind)
			continue
		}
		fmt.Fprintf(opts.Stdout, "\n=== shim %s (%s) ===\n", s.Name, s.Kind)
		switch s.Kind {
		case shims.New:
			fmt.Fprintf(opts.Stdout, "%s will be created.\n", s.Path)
		case shims.Modified:
			fmt.Fprintf(opts.Stdout, "%s body is stale (prev sha=%s); will be rewritten.\n",
				s.Path, s.PrevSha)
		case shims.Stale:
			fmt.Fprintf(opts.Stdout,
				"%s no longer maps to a known command (sha=%s); accept to delete.\n",
				s.Path, s.PrevSha)
		}
		choice, err := cli.PromptChoice(opts.Stdout, reader)
		if err != nil {
			fmt.Fprintf(opts.Stderr, "vp commands upgrade: %v\n", err)
			return cli.ExitSystem
		}
		switch choice {
		case "a":
			acceptedShims = append(acceptedShims, s)
			acceptedCount++
		case "A":
			acceptedShims = append(acceptedShims, s)
			acceptedCount++
			acceptAll = true
		case "s":
			skippedCount++
		case "q":
			fmt.Fprintln(opts.Stdout, "Aborting — no further changes applied.")
			return applyAndReport(opts.Stdout, opts.Stderr, projectRoot, acceptedBlocks, acceptedShims, nil, nil,
				acceptedCount, skippedCount, custom, overrides, stale, shimCustom, grokShimCustom, skillCustom)
		}
	}

	// Grok command shims (under .grok/plugins/...): same prompt UX.
	for _, s := range grokShimPlan {
		if s.Kind == shims.UnchangedChange || s.Kind == shims.CustomChange {
			continue
		}
		if acceptAll {
			acceptedGrokShims = append(acceptedGrokShims, s)
			acceptedCount++
			fmt.Fprintf(opts.Stdout, "[accept] grok-shim %s (%s)\n", s.Name, s.Kind)
			continue
		}
		fmt.Fprintf(opts.Stdout, "\n=== grok-shim %s (%s) ===\n", s.Name, s.Kind)
		switch s.Kind {
		case shims.New:
			fmt.Fprintf(opts.Stdout, "%s will be created.\n", s.Path)
		case shims.Modified:
			fmt.Fprintf(opts.Stdout, "%s body is stale (prev sha=%s); will be rewritten.\n",
				s.Path, s.PrevSha)
		case shims.Stale:
			fmt.Fprintf(opts.Stdout,
				"%s no longer maps to a known command (sha=%s); accept to delete.\n",
				s.Path, s.PrevSha)
		}
		choice, err := cli.PromptChoice(opts.Stdout, reader)
		if err != nil {
			fmt.Fprintf(opts.Stderr, "vp commands upgrade: %v\n", err)
			return cli.ExitSystem
		}
		switch choice {
		case "a":
			acceptedGrokShims = append(acceptedGrokShims, s)
			acceptedCount++
		case "A":
			acceptedGrokShims = append(acceptedGrokShims, s)
			acceptedCount++
			acceptAll = true
		case "s":
			skippedCount++
		case "q":
			fmt.Fprintln(opts.Stdout, "Aborting — no further changes applied.")
			return applyAndReport(opts.Stdout, opts.Stderr, projectRoot, acceptedBlocks, acceptedShims, acceptedGrokShims, nil,
				acceptedCount, skippedCount, custom, overrides, stale, shimCustom, grokShimCustom, skillCustom)
		}
	}

	// Per-project skill shims: per-entry prompts for New / Modified / Stale,
	// mirroring the command-shim loop above. Unchanged and CustomChange
	// entries never surface here; only accepted entries reach ApplySkills.
	acceptedSkillShims := make([]shims.SkillChange, 0, len(skillPlan))
	for _, s := range skillPlan {
		if s.Kind == shims.UnchangedChange || s.Kind == shims.CustomChange {
			continue
		}
		if acceptAll {
			acceptedSkillShims = append(acceptedSkillShims, s)
			acceptedCount++
			fmt.Fprintf(opts.Stdout, "[accept] skill-shim %s %s (%s)\n", s.Target, s.Name, s.Kind)
			continue
		}
		fmt.Fprintf(opts.Stdout, "\n=== skill-shim %s %s (%s) ===\n", s.Target, s.Name, s.Kind)
		switch s.Kind {
		case shims.New:
			fmt.Fprintf(opts.Stdout, "%s will be created.\n", s.Path)
		case shims.Modified:
			fmt.Fprintf(opts.Stdout, "%s body is stale (prev sha=%s); will be rewritten.\n",
				s.Path, s.PrevSha)
		case shims.Stale:
			fmt.Fprintf(opts.Stdout,
				"%s no longer maps to a known skill (sha=%s); accept to delete.\n",
				s.Path, s.PrevSha)
		}
		choice, err := cli.PromptChoice(opts.Stdout, reader)
		if err != nil {
			fmt.Fprintf(opts.Stderr, "vp commands upgrade: %v\n", err)
			return cli.ExitSystem
		}
		switch choice {
		case "a":
			acceptedSkillShims = append(acceptedSkillShims, s)
			acceptedCount++
		case "A":
			acceptedSkillShims = append(acceptedSkillShims, s)
			acceptedCount++
			acceptAll = true
		case "s":
			skippedCount++
		case "q":
			fmt.Fprintln(opts.Stdout, "Aborting — no further changes applied.")
			return applyAndReport(opts.Stdout, opts.Stderr, projectRoot, acceptedBlocks, acceptedShims, acceptedGrokShims, acceptedSkillShims,
				acceptedCount, skippedCount, custom, overrides, stale, shimCustom, grokShimCustom, skillCustom)
		}
	}

	return applyAndReport(opts.Stdout, opts.Stderr, projectRoot, acceptedBlocks, acceptedShims, acceptedGrokShims, acceptedSkillShims,
		acceptedCount, skippedCount, custom, overrides, stale, shimCustom, grokShimCustom, skillCustom)
}

// applyAndReport applies the accepted vp-owned changes — agent blocks, shims,
// the project .gitignore and the commit hook — and prints the Done line. It
// writes nothing under the vault's Templates/: overrides is only counted.
func applyAndReport(w, errw io.Writer, projectRoot string, acceptedBlocks []commands.BlockChange, acceptedShims, acceptedGrokShims []shims.Change, acceptedSkillShims []shims.SkillChange, acceptedCount, skippedCount, custom, overrides, stale, shimCustom, grokShimCustom, skillCustom int) int {
	if err := commands.ApplyAgentBlocks(acceptedBlocks); err != nil {
		fmt.Fprintf(errw, "apply agent blocks: %v\n", err)
		return cli.ExitSystem
	}
	// Only user-approved Stale entries are in acceptedShims, so it is safe
	// to allow removal — Apply will only touch what the caller passed.
	rep, err := shims.Apply(acceptedShims, shims.ApplyOptions{AllowStaleRemoval: true})
	if err != nil {
		fmt.Fprintf(errw, "apply shims: %v\n", err)
		return cli.ExitSystem
	}
	grokRep, err := shims.Apply(acceptedGrokShims, shims.ApplyOptions{AllowStaleRemoval: true})
	if err != nil {
		fmt.Fprintf(errw, "apply grok shims: %v\n", err)
		return cli.ExitSystem
	}
	// Skill shims ride the same contract: only user-approved Stale entries
	// reach here, so AllowStaleRemoval cleans up a removed skill's shim.
	skillRep, _, err := shims.ApplySkills(acceptedSkillShims, shims.ApplyOptions{AllowStaleRemoval: true})
	if err != nil {
		fmt.Fprintf(errw, "apply skill shims: %v\n", err)
		return cli.ExitSystem
	}
	// Reconcile the project repo-root .gitignore so existing projects
	// self-heal (ignore host-local vp artifacts) without a full re-init.
	// Append-only and idempotent; non-fatal — log and carry on.
	if projectRoot != "" {
		rep, err := projectignore.Reconcile(projectRoot)
		if err != nil {
			slog.Error("project gitignore reconcile error", "err", err)
		}
		summary, problem, details := rep.Rows()
		switch {
		case problem:
			fmt.Fprintf(errw, "vp commands upgrade: %s\n", summary)
			for _, d := range details {
				fmt.Fprintf(errw, "  %s\n", d)
			}
		case len(rep.Skipped) > 0:
			for _, d := range details {
				if strings.HasPrefix(d, "skipped ") { // already ignored: not news on a re-run
					continue
				}
				fmt.Fprintf(w, "[ignore] %s\n", d)
			}
		}
		// Same reason, same posture: install the post-commit commit.msg
		// reaper so an existing clone gets it without a full re-init. It is
		// idempotent and refuses rather than clobbers, so it is safe on the
		// upgrade path; a refusal is logged, never fatal.
		if rep := storage.InstallPostCommitHook(projectRoot); rep.Status != storage.HookInstalled &&
			rep.Status != storage.HookCurrent {
			slog.Warn("post-commit hook not installed", "reason", rep.Detail)
		}
	}
	fmt.Fprintf(w,
		"\nDone. %d accepted, %d skipped, %d custom (untouched). Shims: %d added, %d updated, %d removed, %d custom. Grok shims: %d added, %d updated, %d removed, %d custom. Skill shims: %d added, %d updated, %d removed, %d custom.\n",
		acceptedCount, skippedCount, custom,
		rep.Added, rep.Updated, rep.Removed, shimCustom,
		grokRep.Added, grokRep.Updated, grokRep.Removed, grokShimCustom,
		skillRep.Added, skillRep.Updated, skillRep.Removed, skillCustom)
	if overrides > 0 || stale > 0 {
		fmt.Fprintf(w, "%s.\n", keptAndStale(overrides, stale))
	}
	return cli.ExitOK
}

// keptAndStale is the upgrade commands' report of vault Templates/ copies of
// built-ins: the overrides kept, and the stale copies (earlier shipped
// versions) that shadow the current built-in until `vp config sync` prunes
// them. Either half is omitted when zero.
func keptAndStale(overrides, stale int) string {
	var halves []string
	if overrides > 0 {
		halves = append(halves, fmt.Sprintf("%d override(s) of built-ins kept", overrides))
	}
	if stale > 0 {
		halves = append(halves, fmt.Sprintf("%d stale cop(y/ies) of built-ins pending a prune by vp config sync", stale))
	}
	return strings.Join(halves, "; ")
}

// blockActionable reports whether an agent-file block change is something upgrade
// may write: a file git tracks (or may track) is reported, never offered.
func blockActionable(b commands.BlockChange) bool {
	switch b.Kind {
	case commands.BlockCurrent, commands.BlockTracked, commands.BlockOwnershipUnknown, commands.BlockOutsideRoot:
		return false
	}
	return true
}

func printBlockPlan(w io.Writer, changes []commands.BlockChange) {
	if len(changes) == 0 {
		return
	}
	fmt.Fprintln(w, "\nAgent-file managed blocks:")
	for _, c := range changes {
		switch c.Kind {
		case commands.BlockMissing:
			fmt.Fprintf(w, "  missing   %s  (will add sha=%s)\n",
				c.Target.DisplayName, c.ExpectedSha)
		case commands.BlockStale:
			fmt.Fprintf(w, "  stale     %s  (%s → %s)\n",
				c.Target.DisplayName, c.PresentSha, c.ExpectedSha)
		case commands.BlockCurrent:
			fmt.Fprintf(w, "  current   %s\n", c.Target.DisplayName)
		case commands.BlockTracked:
			fmt.Fprintf(w, "  tracked   %s  (tracked by git — not modified)\n", c.Target.DisplayName)
		case commands.BlockOutsideRoot:
			fmt.Fprintf(w, "  outside   %s  (resolves outside the project root — not modified)\n", c.Target.DisplayName)
		case commands.BlockOwnershipUnknown:
			fmt.Fprintf(w, "  unknown   %s  (could not tell whether it is tracked by git — not modified)\n", c.Target.DisplayName)
		}
	}
}

// planGrokCommandShims builds the Grok plugin command shim plan (parallel
// to planShims). When only is non-empty the plan is filtered.
func planGrokCommandShims(resolver *vpctx.Resolver, projectRoot, only string) ([]shims.Change, error) {
	if projectRoot == "" {
		return nil, nil
	}
	slug, _ := project.DetectProject(projectRoot)
	summaries, err := commands.List(resolver, "command", slug, "", "", 60)
	if err != nil {
		return nil, err
	}
	plan, err := shims.PlanGrokCommands(summaries, projectRoot)
	if err != nil {
		return nil, err
	}
	if only == "" {
		return plan, nil
	}
	filtered := plan[:0]
	for _, c := range plan {
		if c.Name == only {
			filtered = append(filtered, c)
		}
	}
	return filtered, nil
}

// planShims builds the shim plan for projectRoot. When only is non-empty,
// the plan is filtered to the matching command name so a targeted upgrade
// does not sweep in unrelated Stale/Custom entries.
func planShims(resolver *vpctx.Resolver, projectRoot, only string) ([]shims.Change, error) {
	if projectRoot == "" {
		return nil, nil
	}
	// Detect the owning project so project-scoped commands enter the desired
	// set (and render a project="<slug>" param). Empty slug on failure ->
	// global-only, preserving prior behavior.
	slug, _ := project.DetectProject(projectRoot)
	summaries, err := commands.List(resolver, "command", slug, "", "", 60)
	if err != nil {
		return nil, err
	}
	plan, err := shims.Plan(summaries, projectRoot)
	if err != nil {
		return nil, err
	}
	if only == "" {
		return plan, nil
	}
	filtered := plan[:0]
	for _, c := range plan {
		if c.Name == only {
			filtered = append(filtered, c)
		}
	}
	return filtered, nil
}

// planSkillShims builds the combined per-project skill-shim plan across every
// detected skill target (ClaudeSkill always; CursorRule when a Cursor layout
// is present). Builds the same item set and target selection that onboarding's
// shim step drives through shims.Reconcile (internal/onboard/steps.go), but
// returns a flat plan so runCommandsUpgrade can present, prompt, and apply it
// through the same UX as command shims. NOTE the two are not equivalent:
// shims.Reconcile suppresses the Claude targets when the host's user-global
// Claude surface is healthy, and this plan does not. When only is
// non-empty the plan is filtered to the matching skill name so a targeted
// upgrade does not sweep in unrelated skills.
func planSkillShims(resolver *vpctx.Resolver, projectRoot, only string) ([]shims.SkillChange, error) {
	if projectRoot == "" {
		return nil, nil
	}
	items, err := skillShimItems(resolver)
	if err != nil {
		return nil, err
	}
	targets := []shims.TargetKind{shims.ClaudeSkill}
	if shims.CursorPresent(projectRoot) {
		targets = append(targets, shims.CursorRule)
	}
	var plan []shims.SkillChange
	for _, target := range targets {
		changes, err := shims.PlanSkills(target, items, projectRoot)
		if err != nil {
			return nil, err
		}
		plan = append(plan, changes...)
	}
	// GrokSkill: when Grok is detected, append the per-persona vps-* shims
	// AND the /vpc command hub so the same dry-run/prompt/apply flow handles
	// them. The hub's Name is "vpc", so `--only vpc` correctly targets it.
	if shims.GrokPresent(projectRoot) {
		grokChanges, err := shims.PlanSkills(shims.GrokSkill, items, projectRoot)
		if err != nil {
			return nil, err
		}
		plan = append(plan, grokChanges...)
		hub, err := shims.PlanGrokHub(projectRoot)
		if err != nil {
			return nil, err
		}
		plan = append(plan, hub)
	}
	codexChanges, err := planCodexSkillShims(resolver, projectRoot, only)
	if err != nil {
		return nil, err
	}
	plan = append(plan, codexChanges...)
	if only == "" {
		return plan, nil
	}
	filtered := plan[:0]
	for _, c := range plan {
		if c.Name == only || strings.TrimPrefix(strings.TrimPrefix(c.Name, "vpc-"), "vps-") == only {
			filtered = append(filtered, c)
		}
	}
	return filtered, nil
}

func planCodexSkillShims(resolver *vpctx.Resolver, projectRoot, only string) ([]shims.SkillChange, error) {
	if projectRoot == "" {
		return nil, nil
	}
	items, err := skillShimItems(resolver)
	if err != nil {
		return nil, err
	}
	codexItems := make([]shims.SkillItem, 0, len(items))
	for _, item := range items {
		item.Name = "vps-" + item.Name
		codexItems = append(codexItems, item)
	}
	slug, _ := project.DetectProject(projectRoot)
	summaries, err := commands.List(resolver, "command", slug, "", "", 60)
	if err != nil {
		return nil, err
	}
	for _, summary := range summaries {
		if only != "" && only != summary.Name && only != summary.Alias {
			continue
		}
		codexItems = append(codexItems, shims.SkillItem{
			Name:        summary.Alias,
			Frontmatter: skills.SkillFrontmatter{Description: summary.Brief},
		})
	}
	return shims.PlanSkills(shims.CodexSkill, codexItems, projectRoot)
}

// skillShimItems resolves the skill set into the SkillItem inputs the
// ClaudeSkill/CursorRule renderers need. Same item-building contract as
// shims.Reconcile's skillItems: unresolvable skills are skipped silently.
func skillShimItems(resolver *vpctx.Resolver) ([]shims.SkillItem, error) {
	names, err := resolver.ListResourcesScoped("skill", "", "", "")
	if err != nil {
		return nil, err
	}
	items := make([]shims.SkillItem, 0, len(names))
	for _, ri := range names {
		sd, _, err := resolver.ResolveSkillDir(ri.Name, "", "", "")
		if err != nil {
			continue
		}
		items = append(items, shims.SkillItem{
			Name:        ri.Name,
			Frontmatter: sd.Frontmatter,
		})
	}
	return items, nil
}

// printSkillShimPlan renders the skill-shim plan for --dry-run, mirroring
// printShimPlan's layout so command and skill drift read consistently.
func printSkillShimPlan(w io.Writer, plan []shims.SkillChange) {
	if len(plan) == 0 {
		return
	}
	fmt.Fprintln(w, "\nSkill shims:")
	for _, c := range plan {
		switch c.Kind {
		case shims.New:
			fmt.Fprintf(w, "  new       %s\n", c.Path)
		case shims.Modified:
			fmt.Fprintf(w, "  modified  %s  (prev sha=%s)\n", c.Path, c.PrevSha)
		case shims.UnchangedChange:
			fmt.Fprintf(w, "  unchanged %s\n", c.Path)
		case shims.Stale:
			fmt.Fprintf(w, "  stale     %s  (sha=%s — prompts for removal)\n",
				c.Path, c.PrevSha)
		case shims.CustomChange:
			fmt.Fprintf(w, "  custom    %s  (left untouched)\n", c.Path)
		}
	}
}

// printShimChanges renders a command-shim plan under the given header. Shared
// by the Claude (printShimPlan) and Grok (printGrokCommandShimPlan) paths so
// the row formatting stays in one place.
func printShimChanges(w io.Writer, header string, plan []shims.Change) {
	if len(plan) == 0 {
		return
	}
	fmt.Fprintln(w, header)
	for _, c := range plan {
		switch c.Kind {
		case shims.New:
			fmt.Fprintf(w, "  new       %s\n", c.Path)
		case shims.Modified:
			fmt.Fprintf(w, "  modified  %s  (prev sha=%s)\n", c.Path, c.PrevSha)
		case shims.UnchangedChange:
			fmt.Fprintf(w, "  unchanged %s\n", c.Path)
		case shims.Stale:
			fmt.Fprintf(w, "  stale     %s  (sha=%s — prompts for removal)\n",
				c.Path, c.PrevSha)
		case shims.CustomChange:
			fmt.Fprintf(w, "  custom    %s  (left untouched)\n", c.Path)
		}
	}
}

func printShimPlan(w io.Writer, plan []shims.Change) {
	printShimChanges(w, "\nSlash-command shims:", plan)
}

func printGrokCommandShimPlan(w io.Writer, plan []shims.Change) {
	printShimChanges(w, "\nGrok command shims (.grok/plugins/vibe-palace/commands/):", plan)
}

func printUpgradePlan(w io.Writer, plan []commands.Change) {
	fmt.Fprintln(w, "Upgrade plan:")
	for _, c := range plan {
		switch c.Kind {
		case commands.ChangeOverride:
			fmt.Fprintf(w, "  override  %s  (vault %s, embedded %s; kept — vp commands reset %s removes it)\n",
				c.Name, c.VaultHash, c.EmbeddedHash, c.Name)
		case commands.ChangeStale:
			fmt.Fprintf(w, "  %s\n", staleLine("Templates/commands/"+c.Name+".md"))
		case commands.ChangeUnchanged:
			fmt.Fprintf(w, "  unchanged %s\n", c.Name)
		case commands.ChangeUnneeded:
			fmt.Fprintf(w, "  unneeded  %s  (no local override; embedded floor serves it)\n", c.Name)
		}
	}
}

// staleLine is the one row for a stale copy, in the dry-run plan and in the
// report alike.
func staleLine(rel string) string {
	return "[stale] " + rel + " — an earlier shipped version of the built-in; vp config sync prunes it"
}

// printCommandKeepLines prints one [keep] line per vault Templates/commands/
// override of a built-in — what it is, and the only command that removes it —
// and one [stale] line per earlier shipped version, which `vp config sync`
// prunes.
func printCommandKeepLines(w io.Writer, plan []commands.Change) {
	for _, c := range plan {
		if c.Kind == commands.ChangeStale {
			fmt.Fprintln(w, staleLine("Templates/commands/"+c.Name+".md"))
			continue
		}
		if c.Kind != commands.ChangeOverride {
			continue
		}
		fmt.Fprintf(w, "[keep] Templates/commands/%s.md — override of a built-in (vault %s, embedded %s); vp commands upgrade never resets one — to remove it: vp commands reset %s\n",
			c.Name, c.VaultHash, c.EmbeddedHash, c.Name)
	}
}
