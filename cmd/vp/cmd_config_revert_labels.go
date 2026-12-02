// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"fmt"
	"io"
	"os"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

var configRevertFlags = []cli.FlagDef{
	{Name: "--checkouts-complete", Help: "Attest that every --checkout given is EVERY checkout on this host whose local.toml names a label (required)"},
	{Name: "--checkout", Arg: "DIR", Help: "A checkout whose local.toml loses its `vault` label key (vault_path stays); repeatable"},
	{Name: "--dry-run", Help: "Check everything and show the inventory; write nothing"},
	{Name: "--json", Help: "Print the report as JSON"},
}

// cmdConfigRevertLabels is the thin CLI over storage.RevertLabels.
func cmdConfigRevertLabels() *cli.Command {
	return &cli.Command{
		Name:     "config revert-labels",
		Synopsis: "vp config revert-labels --checkouts-complete [--checkout <dir>...] [--dry-run] [--json]",
		Description: "Undo `vp config convert-bindings` (ADR-018 Decision 13): rewrite every label-valued [project_vaults] entry to its registry " +
			"entry's CURRENT path, and remove the `vault` label key from each --checkout's local.toml (its vault_path stays). vp cannot enumerate " +
			"checkouts, so you must name every checkout of this host whose local.toml carries a label and attest the list is complete with " +
			"--checkouts-complete; without it the command refuses. An unlisted selector is NOT reverted. The promise is SAME-ROOT resolution: " +
			"every binding and checkout resolves to the root it resolved to before, and a restored value is the registry's current spelling of the " +
			"path, not necessarily the text the binding had before conversion. It refuses (writing nothing) on a label that is not in the registry, " +
			"a mirror, a vault that is gone or whose id changed, a registry whose default is not vault_path, and a checkout that would be left with " +
			"no vault_path. The host config and the checkouts are one transaction, rolled back last-written-first, with the .bak semantics of " +
			"`vp config convert-bindings`. It never removes a registry entry: that is `vp vault unregister`, which sees only [project_vaults] " +
			"values and NOT checkout local.toml files, so run this command with a complete inventory BEFORE you unregister. Needs no floor attestation.",
		Flags: configRevertFlags,
		Examples: []cli.Example{
			{Cmd: "vp config revert-labels --checkouts-complete --dry-run", Comment: "Show what would revert (no checkouts have a label selector)"},
			{Cmd: "vp config revert-labels --checkouts-complete --checkout ~/code/rehearsal", Comment: "Revert the bindings and one checkout's local.toml"},
		},
		Run: func(args []string) int {
			return runConfigRevertLabels(args, os.Stdout, os.Stderr)
		},
	}
}

func runConfigRevertLabels(args []string, out, errOut io.Writer) int {
	fv, err := cli.ParseFlags(configRevertFlags, args)
	if err != nil {
		fmt.Fprintf(errOut, "vp config revert-labels: %v\n", err)
		return cli.ExitUser
	}
	if len(fv.Args()) != 0 {
		fmt.Fprintln(errOut, "vp config revert-labels: takes no arguments; it reverts every label binding")
		return cli.ExitUser
	}
	checkouts, err := absCheckouts(fv.GetAll("--checkout"))
	if err != nil {
		fmt.Fprintf(errOut, "vp config revert-labels: %v\n", err)
		return cli.ExitUser
	}
	rep, err := storage.RevertLabels(storage.RevertLabelsRequest{
		Checkouts: checkouts, CheckoutsComplete: fv.Bool("--checkouts-complete"), DryRun: fv.Bool("--dry-run"),
	})
	if err == nil && !fv.Bool("--json") {
		fmt.Fprintln(out, "scope: only the checkouts named with --checkout were inspected; an unlisted local.toml label selector is NOT reverted")
	}
	return printLabelReport("config revert-labels", rep, err, fv.Bool("--json"), out, errOut)
}
