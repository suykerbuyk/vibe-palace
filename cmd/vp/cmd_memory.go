// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"fmt"
	"os"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/memory"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

func cmdMemory() *cli.Command {
	return &cli.Command{
		Name:        "memory",
		Synopsis:    "vp memory <command> [flags]",
		Description: "Manage Claude native auto-memory. Memories live host-local under ~/.claude until harvested into the synced vault at Projects/<project>/memory/.",
	}
}

var memoryHarvestFlags = []cli.FlagDef{
	{Name: "--dry-run", Help: "Classify and report what would be harvested, without mutating anything"},
	{Name: "--no-push", Help: "Commit the harvested memory locally without pushing to remotes"},
}

// printMemoryList prints a counted, indented "label (N):" block for a set of
// harvest rels. An empty set still prints its header so the routed/skipped
// split is always visible.
func printMemoryList(label string, rels []string) {
	fmt.Printf("%s (%d):\n", label, len(rels))
	for _, r := range rels {
		fmt.Printf("  %s\n", r)
	}
}

func cmdMemoryHarvest() *cli.Command {
	return &cli.Command{
		Name:     "memory harvest",
		Synopsis: "vp memory harvest [--dry-run] [--no-push]",
		Description: "Drain Claude's host-local auto-memory for the current working directory " +
			"into the synced vault at Projects/<project>/memory/, commit, then DELETE the " +
			"host-local originals the vault's branch holds (a one-way harvest: the vault becomes " +
			"the single source of truth). A failed commit is an error and deletes nothing. " +
			"Originals are also kept, and listed with the reason, when the branch cannot be shown " +
			"to hold them: a detached HEAD, an ignored path, a vault inside another repository, " +
			"or git_enabled = false on a vault with a .git entry. " +
			"Typed memory files are routed by metadata.type; identical content already in the " +
			"vault is deduped; a same-name file with different content is written with a " +
			".harvested-<ts> suffix rather than clobbered; the MEMORY.md index is dropped " +
			"unless a drained memory file is kept. " +
			"The routed files are committed and pushed to all remotes (downgrading to a " +
			"local-only commit when none are configured); --no-push commits locally only, " +
			"and --dry-run classifies without mutating anything (it cannot foresee a commit that fails or a detached HEAD). A non-Claude host with no " +
			"native memory dir is a clean no-op. While the vault has an unfinished git operation, " +
			"a harvest is deferred: nothing is copied or deleted (a dry run still classifies).",
		Flags: memoryHarvestFlags,
		Examples: []cli.Example{
			{Cmd: "vp memory harvest --dry-run", Comment: "Preview the route/skip split without mutating"},
			{Cmd: "vp memory harvest --no-push", Comment: "Harvest and commit locally only"},
			{Cmd: "vp memory harvest", Comment: "Harvest, commit, and push to all remotes"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(memoryHarvestFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp memory harvest: %v\n", err)
				return cli.ExitUser
			}
			cwd, err := os.Getwd()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp memory harvest: %v\n", err)
				return cli.ExitSystem
			}
			slug, err := project.DetectProject(cwd)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp memory harvest: %v\n", err)
				return cli.ExitUser
			}
			// The PROJECT's vault, resolved from the checkout (ADR-012) — never
			// the global vault alone. Harvest writes Projects/<slug>/memory,
			// deletes the host originals, then commits and pushes: a bound
			// project's memory written into the global vault is a leak into the
			// wrong vault's remote, and is not recoverable by a re-run. A
			// rejected binding is refused here like everywhere else.
			root, _, err := storage.ResolveVaultPath(cwd)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp memory harvest: %v\n", err)
				return cli.ExitUser
			}
			// Refuse to scaffold a phantom vault project from an unmanaged
			// directory: memory.Harvest lazily creates Projects/<slug>/memory/ on
			// first write, and slug is the cwd basename here. Authorize only a
			// marked or already-known project (applies to --dry-run too: an
			// unmanaged dir has no valid harvest target to preview).
			if err := project.RequireKnownProject(slug, root, cwd); err != nil {
				fmt.Fprintf(os.Stderr, "vp memory harvest: %v\n", err)
				return cli.ExitUser
			}
			nativeDir, err := memory.NativeDirFromCwd(cwd)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp memory harvest: %v\n", err)
				return cli.ExitSystem
			}

			res, err := memory.Harvest(memory.Options{
				VaultRoot: root,
				Project:   slug,
				NativeDir: nativeDir,
				DryRun:    fv.Bool("--dry-run"),
				Push:      !fv.Bool("--no-push"),
			})
			// An unreadable git_enabled is the one error Harvest returns WITH its
			// Result: the memory files are routed, only the commit was not
			// attempted. Report what was routed before the error.
			unreadable := err != nil && res != nil && res.CommitState == "config_unreadable"
			if err != nil && !unreadable {
				fmt.Fprintf(os.Stderr, "vp memory harvest: %v\n", err)
				return cli.ExitSystem
			}

			if res.CommitState == "deferred" {
				fmt.Println(res.CommitDetail)
				return cli.ExitOK
			}

			if res.NativeDirMissing {
				fmt.Printf("no native memory dir for %s (%s) — nothing to harvest\n", slug, nativeDir)
				return cli.ExitOK
			}

			fmt.Printf("project: %s\nnative dir: %s\n", slug, res.NativeDir)
			printMemoryList("Routed", res.Routed)
			printMemoryList("Conflicted (written with .harvested-<ts> suffix)", res.Conflicted)
			printMemoryList("Deduped (identical to the vault)", res.DedupSkipped)
			printMemoryList("Index skipped", res.IndexSkipped)
			if len(res.Unclassified) > 0 {
				printMemoryList("Unclassified (defaulted to project)", res.Unclassified)
			}

			if fv.Bool("--dry-run") {
				printMemoryList("Would delete host-local, once the branch holds them", res.DeletedHostLocal)
				printKept("Would keep host-local", res)
				fmt.Println("dry run: nothing was mutated")
				return cli.ExitOK
			}

			printMemoryList("Deleted host-local", res.DeletedHostLocal)
			printKept("Kept host-local", res)
			switch {
			case unreadable:
				fmt.Fprintf(os.Stderr, "vp memory harvest: the memory files are routed; the commit was not attempted: %v\n", err)
				return cli.ExitSystem
			case res.CommitState == "skipped":
				// git_enabled = false is the operator's setting, not a fault: the
				// routed memory stays uncommitted by design, and nothing here
				// commits it.
				fmt.Println("commit skipped: git_enabled = false on this host, so the routed memory is written and not committed")
			case res.Committed:
				fmt.Printf("Committed %s\n", res.CommitSHA)
			default:
				fmt.Println("nothing to commit")
			}
			if res.PushDowngraded {
				fmt.Println("no remotes configured — committed locally only")
			}
			return cli.ExitOK
		},
	}
}

// printKept lists the originals a harvest left in place, and why.
func printKept(header string, res *memory.Result) {
	if len(res.KeptHostLocal) == 0 {
		return
	}
	printMemoryList(header, res.KeptHostLocal)
	fmt.Printf("kept because: %s\n", res.KeptReason)
}
