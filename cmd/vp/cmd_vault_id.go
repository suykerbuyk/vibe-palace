// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

var vaultIDFlags = []cli.FlagDef{
	vaultRootFlag,
	{Name: "--backfill", Help: "Give a vault that has no id its id and name: write the surface stamp, then the id, in one published commit. Refused (no marker, manifest, stamp, commit or push is written) when the host registry caches an id for the vault: use `vp vault register <path> --adopt-id`"},
	{Name: "--name", Arg: "NAME", Help: "With --backfill: the vault's shared name, a slug (lowercase letters, digits, hyphens), for example personal"},
	{Name: "--expect", Arg: "DIGEST", Help: "With --backfill: the digest a dry run printed. REQUIRED for a real run; it refuses on a mismatch"},
	{Name: "--rehearsal", Help: "With --backfill: permit a vault that has no remote (a remote-stripped rehearsal copy), committing locally. Refused on a vault that has a remote"},
	{Name: "--dry-run", Help: "With --backfill: print the plan, every refusal, the push targets and the digest, writing nothing"},
	{Name: "--regenerate", Help: "Replace the id of a rehearsal copy whose remotes have been stripped (refused while any remote is configured)"},
	{Name: "--json", Help: "Output JSON"},
}

// formatVaultIdentity renders a vault's identity on one line; "id unknown" for a
// vault that has none yet.
func formatVaultIdentity(id, name string) string {
	switch {
	case id == "" && name == "":
		return "id unknown"
	case id == "":
		return "id unknown, name " + name
	case name == "":
		return "id " + id
	}
	return "id " + id + ", name " + name
}

func cmdVaultID() *cli.Command {
	// Run hands c to vaultRootFor, which reads its registered MutatesVault.
	var c *cli.Command
	c = &cli.Command{
		Name:     "vault id",
		Synopsis: "vp vault id [--backfill --name NAME (--dry-run | --expect DIGEST) [--rehearsal]] [--regenerate] [--vault PATH|LABEL] [--json]",
		Description: "Show a vault's identity, or give an existing vault one. A vault carries an immutable id (a UUID v4) " +
			"and a shared name in .vibe-palace/vault.toml (ADR-018); a vault created by `vp vault init` or `vp init` already has both. " +
			"With no mode flag this prints them (\"id unknown\" for a vault that has none) and writes nothing. " +
			"--backfill is for an EXISTING vault and is an explicit, manual operation: it writes the surface stamp (Audits/.surface) " +
			"FIRST, so an older vp is refused before it could drop the id, then the id and name, and commits exactly those two files " +
			"and publishes the commit to every remote. It refuses unless the vault is its own clean repository, HEAD equals every remote, " +
			"and no remote already carries an id; it refuses when Audits or .vibe-palace is a symbolic link (it would write outside the vault). " +
			"It also refuses (writing nothing) a vault whose path is a host-registry entry that caches an id: a new id would make this host refuse the vault as a different one, " +
			"so re-adopt the cached id with `vp vault register <path> --adopt-id --dry-run` instead; to back-fill it anyway, unregister the entry first. " +
			"Run it only after every host runs this release and every AI harness has restarted. " +
			"A live vault must have its remotes: a vault with none is refused unless --rehearsal is passed, which is for a remote-stripped copy and commits locally. " +
			"--dry-run prints the plan, each remote's effective fetch and push destination (credentials redacted) and a digest; the digest binds those destinations as well as each remote's tip, so a repointed remote is refused; a real run REQUIRES that digest as --expect. " +
			"--regenerate replaces the id of a rehearsal copy (cp -r, then remotes removed), which would otherwise duplicate the original's id; " +
			"it refuses while any remote is configured.",
		Flags: vaultIDFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault id", Comment: "Show this vault's id and name"},
			{Cmd: "vp vault id --backfill --name personal --dry-run", Comment: "Print the plan, any refusal and the digest, writing nothing"},
			{Cmd: "vp vault id --backfill --name personal --expect v1:0123456789abcdef", Comment: "Back-fill the identity, bound to the dry run's digest (the dry run prints this line, with --vault)"},
			{Cmd: "vp vault id --backfill --name personal --rehearsal --dry-run --vault ~/scratch/vault-copy", Comment: "Plan the backfill of a remote-stripped rehearsal copy"},
			{Cmd: "vp vault id --regenerate --vault ~/scratch/vault-copy", Comment: "Give a remote-stripped rehearsal copy its own id"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultIDFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault id: %v\n", err)
				return cli.ExitUser
			}
			backfill, regen := fv.Bool("--backfill"), fv.Bool("--regenerate")
			if backfill && regen {
				fmt.Fprintln(os.Stderr, "vp vault id: --backfill and --regenerate are different operations; pass one")
				return cli.ExitUser
			}
			if !backfill && (fv.Get("--name") != "" || fv.Get("--expect") != "" || fv.Bool("--dry-run") || fv.Bool("--rehearsal")) {
				fmt.Fprintln(os.Stderr, "vp vault id: --name, --expect, --dry-run and --rehearsal belong to --backfill")
				return cli.ExitUser
			}
			root, code := vaultRootFor(c, fv, "id", !backfill && !regen)
			if code != cli.ExitOK {
				return code
			}
			if backfill && !fv.Bool("--dry-run") && fv.Get("--expect") == "" {
				fmt.Fprintln(os.Stderr, "vp vault id: a real backfill requires --expect <digest>: run it with --dry-run, read the plan, then pass its digest")
				return cli.ExitUser
			}
			switch {
			case backfill:
				return runVaultIDBackfill(root, fv.Get("--name"), fv.Get("--expect"), fv.Bool("--dry-run"), fv.Bool("--rehearsal"), fv.Bool("--json"))
			case regen:
				id, err := storage.RegenerateVaultIdentity(root)
				if err != nil {
					fmt.Fprintf(os.Stderr, "vp vault id: %v\n", err)
					return cli.ExitUser
				}
				if fv.Bool("--json") {
					return printVaultJSON(map[string]string{"id": id})
				}
				fmt.Printf("regenerated: id %s\nThe manifest is changed and not committed.\n", id)
				return cli.ExitOK
			default:
				m, err := surface.ReadVaultManifest(root)
				if err != nil {
					fmt.Fprintf(os.Stderr, "vp vault id: %v\n", err)
					return cli.ExitSystem
				}
				if fv.Bool("--json") {
					return printVaultJSON(map[string]string{"id": m.ID, "name": m.Name})
				}
				fmt.Println(formatVaultIdentity(m.ID, m.Name))
				return cli.ExitOK
			}
		},
	}
	return c
}

func runVaultIDBackfill(root, name, expect string, dryRun, rehearsal, asJSON bool) int {
	req := storage.VaultIdentityRequest{Name: name, Expect: expect, DryRun: dryRun, Rehearsal: rehearsal}
	if dryRun {
		plan, err := storage.PlanVaultIdentity(root, req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "vp vault id: %v\n", err)
			return cli.ExitSystem
		}
		if asJSON {
			if code := printVaultJSON(plan); code != cli.ExitOK {
				return code
			}
		} else {
			printVaultIDPlan(plan)
		}
		if len(plan.Refusals) > 0 {
			return cli.ExitUser
		}
		return cli.ExitOK
	}
	res, err := storage.BackfillVaultIdentity(root, req)
	if asJSON && res != nil {
		if code := printVaultJSON(res); code != cli.ExitOK {
			return code
		}
	} else if res != nil && err == nil {
		fmt.Printf("back-filled: id %s, name %s\ncommit %s\n", res.ID, name, res.Commit)
		if len(res.Plan.Remotes) > 0 {
			fmt.Printf("published to: %s\n", strings.Join(res.Plan.Remotes, ", "))
		} else {
			fmt.Println("no remote configured: the commit is local only")
		}
		if len(res.Undo) > 0 {
			fmt.Println("To undo:")
			for _, l := range res.Undo {
				fmt.Println("  " + l)
			}
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "vp vault id: %v\n", err)
		if res != nil && res.Plan != nil && len(res.Plan.Refusals) > 0 {
			return cli.ExitUser
		}
		return cli.ExitSystem
	}
	return cli.ExitOK
}

func printVaultIDPlan(p *storage.VaultIdentityPlan) {
	fmt.Printf("Vault:   %s\nName:    %s\nBranch:  %s\nHEAD:    %s\n", p.Path, p.Name, p.Branch, p.Head)
	if p.AdoptID != "" {
		fmt.Printf("Adopt:   id %s, cached by the registry entry %q\n", p.AdoptID, p.AdoptFrom)
		if p.AdoptSeen != "" {
			fmt.Printf("History: %s\n", p.AdoptSeen)
		}
		for _, w := range p.Warnings {
			fmt.Println("Warning: " + w)
		}
	}
	fmt.Println("Files (one commit; the stamp is written first):")
	for _, f := range p.Files {
		fmt.Println("  " + f)
	}
	if len(p.Remotes) == 0 {
		fmt.Println("Push to: none (no remote configured: the commit is local only)")
	} else {
		fmt.Printf("Push to: %s\n", strings.Join(p.Remotes, ", "))
		if len(p.Destinations) > 0 {
			fmt.Println("Destinations (bound by the digest):")
			for _, d := range p.Destinations {
				fmt.Printf("  %s  %s\n", d.Remote, d.String())
			}
		}
	}
	if len(p.Refusals) > 0 {
		fmt.Println("Refusals:")
		for _, r := range p.Refusals {
			fmt.Println("  " + r)
		}
		return
	}
	fmt.Printf("Digest:  %s\nTo run:  %s\n", p.Digest, p.Command)
}
