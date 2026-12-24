// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/archive/dedupe"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
)

// exitCoverageLost is `vp archive dedupe`'s exit code when the removal commit
// landed and a survivor then stopped covering a deleted archive. It is distinct
// from a refusal (1) and from a system failure (2) so a script can tell "nothing
// was changed" from "a commit landed and needs a recovery".
const exitCoverageLost = 3

var archiveDedupeFlags = []cli.FlagDef{
	{Name: "--project", Short: "-p", Arg: "PROJECT", Help: "Clean one project's transcripts (the notes of EVERY project are still scanned)"},
	{Name: "--all-projects", Help: "Clean every project in the vault"},
	{Name: "--adapter", Arg: "NAME[,NAME]", Help: "Only these adapters; default and the only supported set: " + strings.Join(dedupe.SupportedAdapters(), ", ")},
	{Name: "--apply", Help: "REMOVE the redundant archives and commit the removals (one commit per project, never pushed). Without this the command only reports."},
	{Name: "--allow-local-history", Help: "Also remove archives whose committed bytes exist only in this clone's git history (no remote holds them)"},
	{Name: "--vault", Arg: "PATH|LABEL", Help: "Vault root (path or registered label) to clean (default: the configured vault_path)"},
	{Name: "--json", Help: "Machine-readable report"},
}

func cmdArchiveDedupe() *cli.Command {
	return &cli.Command{
		Name:     "archive dedupe",
		Synopsis: "vp archive dedupe (--project P | --all-projects) [--adapter NAME] [--apply] [--allow-local-history] [--vault PATH|LABEL] [--json]",
		Description: "Remove the older archives of a session that its newest archive provably covers.\n\n" +
			"A session that was archived more than once (a Codex daemon restart; a Claude Code session across days) keeps " +
			"every earlier archive beside the newest. An earlier archive is REDUNDANT when its source bytes are the " +
			"newest archive's bytes, or a byte prefix of them: this command hashes both blobs to prove it, and removes " +
			"only what it proved. It never trusts a manifest's claim.\n\n" +
			"The bare command is a DRY RUN: it prints the plan and changes nothing. --apply executes it: notes that name " +
			"a removed archive are re-pointed to the survivor (compare-and-set, in every project), the survivor gains " +
			"the back-link the victims carried, and the removals are committed locally, one commit per project. It " +
			"never pushes; run `vp vault sync`.\n\n" +
			"An archive is removed only when ALL hold: it is a proven duplicate or prefix; it and the survivor are " +
			"committed and unmodified (git can restore what is removed); every path is reached directly (no symlink); " +
			"the commit holding its bytes is on EVERY remote's live tip, read with `git ls-remote` (otherwise it is " +
			"LOCAL-ONLY and skipped unless --allow-local-history); and no note is left naming it. It never removes " +
			"the newest archive, a distinct archive, an orphan blob, a signed archive or any .bak. The .bak files " +
			"are classified and reported only.\n\n" +
			"Before anything is written it checks, and refuses on, a merge/cherry-pick/revert/rebase in progress, an " +
			"unmerged index, a pending departure, git disabled, a vault nested in another repository, and a held commit lock.\n\n" +
			"EXIT CODES: 0 done (or a dry run); 1 refused, nothing changed; 2 a step failed, every deletion before the " +
			"commit was restored from HEAD; 3 COVERAGE LOST: the removal commit landed and a survivor no longer covers a " +
			"deleted archive (a compaction capture landed between the last check and the commit). Nothing further is " +
			"committed; the report names the commit, every path and the exact recovery command. A crash between the " +
			"commit and that check leaves the same state with nothing to report it: the bytes are safe in remote " +
			"history, the run simply could not say so.",
		Flags: archiveDedupeFlags,
		Examples: []cli.Example{
			{Cmd: "vp archive dedupe --all-projects", Comment: "Report what would be removed (nothing changes)"},
			{Cmd: "vp archive dedupe --all-projects --adapter codex-raw --apply", Comment: "Remove the redundant Codex archives"},
			{Cmd: "vp archive dedupe --project pveforge --apply --allow-local-history", Comment: "Also remove archives only this clone's history holds"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(archiveDedupeFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive dedupe: %v\n", err)
				return cli.ExitUser
			}
			project, all := fv.Get("--project"), fv.Bool("--all-projects")
			if (project == "") == !all {
				fmt.Fprintln(os.Stderr, "vp archive dedupe: pass exactly one of --project P or --all-projects")
				return cli.ExitUser
			}
			var adapters []string
			if a := fv.Get("--adapter"); a != "" {
				known := dedupe.SupportedAdapters()
				for _, name := range strings.Split(a, ",") {
					name = strings.TrimSpace(name)
					ok := false
					for _, k := range known {
						ok = ok || k == name
					}
					if !ok {
						fmt.Fprintf(os.Stderr, "vp archive dedupe: unknown adapter %q (supported: %s)\n", name, strings.Join(known, ", "))
						return cli.ExitUser
					}
					adapters = append(adapters, name)
				}
			}
			root, err := resolveMigrationVaultRoot(fv)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive dedupe: %v\n", err)
				return cli.ExitUser
			}
			if err := refuseUnlessOwnGitRepo(root); err != nil {
				fmt.Fprintf(os.Stderr, "vp archive dedupe: %v\n", err)
				return cli.ExitUser
			}
			// preRun's surfaceGate checked only the CONFIGURED vault; this is the
			// root this run will actually write, however it was resolved.
			if code := enforceSurfaceOnRoot(root); code != cli.ExitOK {
				return code
			}
			opts := dedupe.Options{VaultRoot: root, Adapters: adapters, Apply: fv.Bool("--apply"), AllowLocalHistory: fv.Bool("--allow-local-history")}
			if project != "" {
				opts.Projects = []string{project}
			}
			rep := dedupe.Run(context.Background(), opts)
			if fv.Bool("--json") {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(rep)
			} else {
				dedupe.Render(os.Stdout, rep)
			}
			switch rep.Status {
			case dedupe.StatusOK:
				return cli.ExitOK
			case dedupe.StatusRefused:
				return cli.ExitUser
			case dedupe.StatusCoverageLost:
				return exitCoverageLost
			default:
				return cli.ExitSystem
			}
		},
	}
}
