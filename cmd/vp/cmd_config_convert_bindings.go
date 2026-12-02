// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

var configConvertFlags = []cli.FlagDef{
	{Name: "--floor-confirmed", Help: "Attest that every host and harness runs the first release that resolves labels, restarted (required)"},
	{Name: "--checkout", Arg: "DIR", Help: "A checkout whose gitignored .vibe-palace/local.toml selector is rewritten to the dual-key form; repeatable"},
	{Name: "--dry-run", Help: "Check everything and show the inventory; write nothing"},
	{Name: "--json", Help: "Print the report as JSON"},
}

// cmdConfigConvertBindings is the thin CLI over storage.ConvertBindings.
func cmdConfigConvertBindings() *cli.Command {
	return &cli.Command{
		Name:     "config convert-bindings",
		Synopsis: "vp config convert-bindings --floor-confirmed [--checkout <dir>...] [--dry-run] [--json]",
		Description: "Convert this host's path-valued [project_vaults] entries to registry LABELS (ADR-018 Decision 12), so a binding follows its " +
			"[vaults.<label>] entry through a `vp vault register --relocate`. The label floor is the first release that resolves labels: a binary " +
			"older than that REFUSES a label binding, so EVERY host and harness must run the floor release and be restarted BEFORE you convert. " +
			"vp cannot see other hosts: you attest it with --floor-confirmed, and the local preflight then requires this binary to be at or past " +
			"the floor, no stale `vp mcp` process on this host, and a registry that derives. The inventory is every entry (would convert / " +
			"already label / refused). ANY refusal refuses the whole run with nothing written: an entry whose vault is not registered, is a mirror, " +
			"caches no id or a different id than the vault holds, is named by two entries, is the host's default vault, or is stale; a host with no " +
			"[vaults] registry. Each --checkout's local.toml is rewritten to the DUAL-KEY form: it keeps vault_path (a binary older than the floor " +
			"reads only that, and would silently ignore a lone `vault` key and fall through to another vault) and gains vault = \"<label>\", which " +
			"wins here; the two disagreeing is a refusal. The host config and the checkouts are written as ONE transaction: if a later file or the " +
			"verification fails, every file already written is put back, last written first, and the host config last, each only if it still holds " +
			"what this command wrote. Every file written keeps a <file>.bak of its pre-transaction bytes; the previous .bak generation is overwritten, " +
			"as `vp config bind` already does. Idempotent: a re-run with everything converted writes nothing. It never touches vault_path (the " +
			"mirror of the default entry stays; retiring it is a separate, later step). It never runs from a hook. Reload your AI host afterwards. " +
			"To undo: `vp config revert-labels`.",
		Flags: configConvertFlags,
		Examples: []cli.Example{
			{Cmd: "vp config convert-bindings --floor-confirmed --dry-run", Comment: "Show every binding and what would change; write nothing"},
			{Cmd: "vp config convert-bindings --floor-confirmed --checkout ~/code/rehearsal", Comment: "Convert the bindings and one checkout's local.toml"},
		},
		Run: func(args []string) int {
			return runConfigConvertBindings(args, os.Stdout, os.Stderr)
		},
	}
}

func runConfigConvertBindings(args []string, out, errOut io.Writer) int {
	fv, err := cli.ParseFlags(configConvertFlags, args)
	if err != nil {
		fmt.Fprintf(errOut, "vp config convert-bindings: %v\n", err)
		return cli.ExitUser
	}
	if len(fv.Args()) != 0 {
		fmt.Fprintln(errOut, "vp config convert-bindings: takes no arguments; it converts every binding")
		return cli.ExitUser
	}
	checkouts, err := absCheckouts(fv.GetAll("--checkout"))
	if err != nil {
		fmt.Fprintf(errOut, "vp config convert-bindings: %v\n", err)
		return cli.ExitUser
	}
	if err := labelFloorPreflight(fv.Bool("--floor-confirmed"), errOut); err != nil {
		fmt.Fprintf(errOut, "vp config convert-bindings: %v\n", err)
		return cli.ExitUser
	}
	rep, err := storage.ConvertBindings(storage.ConvertBindingsRequest{Checkouts: checkouts, DryRun: fv.Bool("--dry-run")})
	return printLabelReport("config convert-bindings", rep, err, fv.Bool("--json"), out, errOut)
}

// absCheckouts expands ~ and makes each --checkout absolute.
func absCheckouts(in []string) ([]string, error) {
	var out []string
	for _, c := range in {
		if c == "~" || strings.HasPrefix(c, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("--checkout %s: %v", c, err)
			}
			c = filepath.Join(home, c[1:])
		}
		abs, err := filepath.Abs(c)
		if err != nil {
			return nil, fmt.Errorf("--checkout %s: %v", c, err)
		}
		out = append(out, abs)
	}
	return out, nil
}

// printLabelReport prints a migration report, then its error. The inventory is
// printed even when the run was refused: a refusal's evidence is that list.
func printLabelReport(name string, rep storage.LabelMigrationReport, runErr error, asJSON bool, out, errOut io.Writer) int {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(errOut, "vp %s: %v\n", name, err)
			return cli.ExitSystem
		}
	} else {
		if rep.DryRun {
			fmt.Fprintln(out, "DRY RUN — nothing was written")
		}
		if rep.ConfigPath != "" {
			fmt.Fprintf(out, "config: %s\n", rep.ConfigPath)
		}
		for _, b := range rep.Bindings {
			line := fmt.Sprintf("binding %s: %s", b.Slug, b.State)
			if b.To != "" && b.To != b.From {
				line += fmt.Sprintf(" (%s -> %s)", b.From, b.To)
			}
			if b.Why != "" {
				line += ": " + b.Why
			}
			fmt.Fprintln(out, line)
		}
		for _, c := range rep.Checkouts {
			line := fmt.Sprintf("checkout %s: %s", c.Checkout, c.State)
			if c.Why != "" {
				line += ": " + c.Why
			}
			fmt.Fprintln(out, line)
		}
		if rep.BackupPath != "" {
			fmt.Fprintf(out, "backup: %s (each written file also keeps <file>.bak, its pre-transaction bytes)\n", rep.BackupPath)
		}
		for _, w := range rep.Warnings {
			fmt.Fprintf(out, "warning: %s\n", w)
		}
	}
	if runErr != nil {
		fmt.Fprintf(errOut, "vp %s: %v\n", name, runErr)
		return cli.ExitUser
	}
	return cli.ExitOK
}
