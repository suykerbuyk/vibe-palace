// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// `vp vault register`, `unregister` and `default` (ADR-018 Decisions 3, 4 and 7;
// R3). They write the HOST config's [vaults.<label>] registry through
// storage.ApplyRegistryEdit and nothing else: no vault file, no git, no index.
// They are host-wide, take no --vault, and are unwrapped (no mutates()): they
// write no vault, so they must stay usable against a vault written by a newer
// binary, as `vault list` is.

const registryWriteNote = "The write is ONE compare-then-replace of the global config (the same write `vp config bind` uses), with " +
	"config.toml.bak as the pre-image and a byte-guarded restore if verification fails. It is not an atomic compare-and-set: " +
	"a concurrent `vp config bind`, `vp config upgrade` or hand edit landing in the instant between the compare and the rename " +
	"is overwritten, so do not run two host-config writers at once. It never creates the config, never writes a vault and " +
	"never runs `git fetch`. Reload your AI host afterwards: a running MCP server resolved its vault at startup."

var vaultRegisterFlags = []cli.FlagDef{
	{Name: "--label", Arg: "LABEL", Help: "The host-local label for the entry (default: the vault's name, else its directory name)"},
	{Name: "--default", Help: "Make this vault the host's default (rewrites vault_path to it)"},
	{Name: "--mirror", Help: "Register this path as a MIRROR of the primary that holds the same vault id: reported only, never a routing, write, default or binding target"},
	{Name: "--relocate", Arg: "LABEL", Help: "The vault the entry LABEL names moved to this path (same id): rewrite the entry, vault_path if it is the default, and every binding that named the old path"},
	{Name: "--adopt-id", Help: "Re-adopt the id this host's registry caches for the vault at <path> into a vault whose vault.toml LOST its id: the identity backfill with the cached id, one published commit, bound to a --dry-run digest (--expect). The only mode that writes the vault"},
	{Name: "--name", Arg: "NAME", Help: "With --adopt-id: the vault's shared name, needed only when its manifest holds none (an existing name is kept, never renamed)"},
	{Name: "--expect", Arg: "DIGEST", Help: "With --adopt-id: the digest a dry run printed. REQUIRED for a real run; it refuses on a mismatch"},
	{Name: "--dry-run", Help: "Check everything and show the change; write nothing"},
	{Name: "--json", Help: "Print the report as JSON"},
}

func cmdVaultRegister() *cli.Command {
	return &cli.Command{
		Name:     "vault register",
		Synopsis: "vp vault register <path> [--label L] [--default] [--mirror | --relocate LABEL | --adopt-id [--name N] [--expect DIGEST]] [--dry-run] [--json]",
		Description: "Record a vault in this host's registry: a [vaults.<label>] entry in the global config with its path and its " +
			"vault id cached (the id is read from the vault's .vibe-palace/vault.toml; a vault with no id registers without one and " +
			"says so). Once any entry exists the registry holds exactly one default, and vault_path is kept equal to it, so the " +
			"first registration on a host also writes the default entry for the existing vault_path, in the same write. " +
			"Per vault id exactly one path is primary: a second path holding an id that is already registered (or is the " +
			"default vault_path, or a binding target) is REFUSED unless it is a mirror (--mirror), and a mirror is never the default or a " +
			"binding target. A path that is already registered is verified, not rewritten: a cached id that no longer matches the vault " +
			"(a swapped mount) refuses, and an entry that cached no id gets it filled. --relocate LABEL records that the vault an entry " +
			"names moved on disk: the new path must hold the same id and the old path must be gone. " +
			"`vp init --vault-path`, `vp vault clone --bind` and `vp config bind` register the vault they use in the same write as their " +
			"binding when that is unambiguous, and refuse on a shared id, a mirror or an identity mismatch. " +
			"Which clone of the quantum vault is primary: the GitHub clone (github.com:suykerbuyk/quantum-vibe-palace-vault), then any GitLab " +
			"clone with --mirror. A vault whose vault.toml lost its id while the registry caches one is refused when opened; repair " +
			"it with `--adopt-id <path> --dry-run`, read the plan (the cached id and the history evidence that it lived in this vault), then " +
			"`--adopt-id <path> --expect <digest>`; adopt BEFORE moving the vault. If no commit of the vault ever assigned the id, restore " +
			"nothing: unregister the entry and register the path again once you accept the vault as the one it was. " +
			registryWriteNote,
		Flags: vaultRegisterFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault register ~/code/quantum-vault-github --label quantum --dry-run", Comment: "Show the change before writing"},
			{Cmd: "vp vault register ~/code/quantum-vault-gitlab --mirror --label quantum-gitlab", Comment: "Record the GitLab clone as a mirror of the registered GitHub primary"},
			{Cmd: "vp vault register ~/new/place --relocate quantum", Comment: "The vault the entry 'quantum' names moved here"},
			{Cmd: "vp vault register ~/code/quantum-vault --adopt-id --dry-run", Comment: "A registered vault lost its id: print the plan, every refusal and the digest, writing nothing"},
			{Cmd: "vp vault register ~/code/quantum-vault --adopt-id --expect v1:0123456789abcdef", Comment: "Re-adopt the cached id, bound to the dry run's digest (the dry run prints this line)"},
		},
		Run: func(args []string) int { return runVaultRegister(args, os.Stdout, os.Stderr) },
	}
}

func runVaultRegister(args []string, out, errOut io.Writer) int {
	fv, err := cli.ParseFlags(vaultRegisterFlags, args)
	if err != nil {
		fmt.Fprintf(errOut, "vp vault register: %v\n", err)
		return cli.ExitUser
	}
	if len(fv.Args()) != 1 {
		fmt.Fprintln(errOut, "vp vault register: name exactly one vault path")
		return cli.ExitUser
	}
	// The ONLY branch that writes a vault goes first and goes through one function,
	// runVaultAdoptID, which the sourceaudit conditionalGates row names. Nothing else
	// in this file may reach a vault write.
	if fv.Bool("--adopt-id") {
		return runVaultAdoptIDFlags(fv, out, errOut)
	}
	if fv.Get("--name") != "" || fv.Get("--expect") != "" {
		fmt.Fprintln(errOut, "vp vault register: --name and --expect belong to --adopt-id")
		return cli.ExitUser
	}
	path, err := registerPathArg(fv.Args()[0])
	if err != nil {
		fmt.Fprintf(errOut, "vp vault register: %v\n", err)
		return cli.ExitUser
	}
	edit := storage.RegistryEdit{Op: storage.RegOpRegister, Path: path, Label: fv.Get("--label"), Default: fv.Bool("--default"), Mirror: fv.Bool("--mirror")}
	if reloc := fv.Get("--relocate"); reloc != "" {
		if edit.Label != "" || edit.Default || edit.Mirror {
			fmt.Fprintln(errOut, "vp vault register: --relocate takes the entry's label and no other flag but --dry-run and --json")
			return cli.ExitUser
		}
		edit = storage.RegistryEdit{Op: storage.RegOpRelocate, Path: path, Label: reloc}
	}
	return applyRegistryEditCLI("vault register", storage.RegistryEditRequest{RegistryEdit: edit, DryRun: fv.Bool("--dry-run")}, fv.Bool("--json"), out, errOut)
}

var vaultUnregisterFlags = []cli.FlagDef{
	{Name: "--checkout", Arg: "DIR", Help: "A checkout whose local.toml `vault` label selector must not name the entry; repeatable"},
	{Name: "--checkouts-complete", Help: "Attest that every --checkout given is EVERY checkout on this host that selects a vault by label (optional; changes only the scope report)"},
	{Name: "--dry-run", Help: "Check everything and show the change; write nothing"},
	{Name: "--json", Help: "Print the report as JSON"},
}

func cmdVaultUnregister() *cli.Command {
	return &cli.Command{
		Name:     "vault unregister",
		Synopsis: "vp vault unregister <label> [--checkout <dir>...] [--checkouts-complete] [--dry-run] [--json]",
		Description: "Remove a vault's entry from this host's registry. It refuses the default entry (make another entry the default " +
			"first), a primary that still has registered mirrors, and an entry that projects are still bound to. It deletes no vault, " +
			"no binding and no vault_path: it removes one [vaults.<label>] table from the global config. It cannot enumerate checkouts: a " +
			"checkout's .vibe-palace/local.toml may select the vault by label (`vault = \"<label>\"`), and once the entry is gone that selector fails closed. " +
			"Name each checkout with --checkout and it refuses (writing nothing, in a dry run too) while one selects this entry; a listed checkout that " +
			"is missing, has no marker, or has an unreadable or malformed local.toml also refuses. The report says what was inspected: " +
			"--checkouts-complete attests the list is every such checkout, and without it only the listed ones were checked, so run " +
			"`vp config revert-labels` over a complete inventory first. To drop the registry " +
			"entirely, delete the [vaults.*] tables by hand: vault_path is always kept equal to the default and stays valid, so " +
			"an older vp and the pre-registry behavior both keep working (config.toml.bak holds the previous bytes). " + registryWriteNote,
		Flags: vaultUnregisterFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault unregister quantum-gitlab", Comment: "Forget the GitLab mirror"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultUnregisterFlags, args)
			if err != nil || len(fv.Args()) != 1 {
				if err == nil {
					err = fmt.Errorf("name exactly one label")
				}
				fmt.Fprintf(os.Stderr, "vp vault unregister: %v\n", err)
				return cli.ExitUser
			}
			checkouts, err := absCheckouts(fv.GetAll("--checkout"))
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault unregister: %v\n", err)
				return cli.ExitUser
			}
			return applyRegistryEditCLI("vault unregister", storage.RegistryEditRequest{
				RegistryEdit: storage.RegistryEdit{Op: storage.RegOpUnregister, Label: fv.Args()[0]}, DryRun: fv.Bool("--dry-run"),
				Checkouts: checkouts, CheckoutsComplete: fv.Bool("--checkouts-complete")},
				fv.Bool("--json"), os.Stdout, os.Stderr)
		},
	}
}

var vaultDefaultFlags = []cli.FlagDef{
	{Name: "--dry-run", Help: "Check everything and show the change; write nothing"},
	{Name: "--json", Help: "Print the report as JSON"},
}

func cmdVaultDefault() *cli.Command {
	return &cli.Command{
		Name:     "vault default",
		Synopsis: "vp vault default <label> [--dry-run] [--json]",
		Description: "Make a registered vault the host's default: its entry becomes the one marked default and vault_path is rewritten " +
			"to its path, in one write. It refuses an unknown label, a mirror, an unreachable vault, and a vault whose id no longer matches the " +
			"entry's cached id. This changes where every project with no binding of its own resolves, and what the stale-binding and bind " +
			"checks measure against, so it prints how many projects are bound to the old and the new default. " + registryWriteNote,
		Flags: vaultDefaultFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault default quantum --dry-run", Comment: "Show what changing the default would do"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultDefaultFlags, args)
			if err != nil || len(fv.Args()) != 1 {
				if err == nil {
					err = fmt.Errorf("name exactly one label")
				}
				fmt.Fprintf(os.Stderr, "vp vault default: %v\n", err)
				return cli.ExitUser
			}
			return applyRegistryEditCLI("vault default", storage.RegistryEditRequest{
				RegistryEdit: storage.RegistryEdit{Op: storage.RegOpDefault, Label: fv.Args()[0]}, DryRun: fv.Bool("--dry-run")},
				fv.Bool("--json"), os.Stdout, os.Stderr)
		},
	}
}

// registerPathArg makes a path argument fit what the registry stores: a path
// starting with ~/ is kept as written (so a config shared by dotfiles stays portable),
// anything else must become absolute.
func registerPathArg(arg string) (string, error) {
	if strings.TrimSpace(arg) == "" {
		return "", fmt.Errorf("the vault path is empty")
	}
	if arg == "~" || strings.HasPrefix(arg, "~/") {
		return arg, nil
	}
	return filepath.Abs(arg)
}

func applyRegistryEditCLI(name string, req storage.RegistryEditRequest, asJSON bool, out, errOut io.Writer) int {
	rep, err := storage.ApplyRegistryEdit(req)
	if err != nil {
		fmt.Fprintf(errOut, "vp %s: %v\n", name, err)
		renderCheckoutScope(errOut, rep)
		return cli.ExitUser
	}
	if asJSON {
		return printVaultJSON(rep)
	}
	renderRegistryReport(out, rep)
	return cli.ExitOK
}

// renderCheckoutScope prints what an unregister inspected; it prints on every
// outcome, a refusal included.
func renderCheckoutScope(w io.Writer, rep storage.RegistryEditReport) {
	for _, l := range rep.Checkouts {
		fmt.Fprintf(w, "checkout: %s\n", l)
	}
	if rep.CheckoutScope != "" {
		fmt.Fprintf(w, "scope: %s\n", rep.CheckoutScope)
	}
}

func renderRegistryReport(w io.Writer, rep storage.RegistryEditReport) {
	if rep.DryRun {
		fmt.Fprintln(w, "DRY RUN — nothing was written")
	}
	fmt.Fprintf(w, "config: %s\n", rep.ConfigPath)
	if rep.Label != "" {
		fmt.Fprintf(w, "entry:  %s  %s\n", rep.Label, rep.Path)
	}
	switch {
	case !rep.Changed:
		fmt.Fprintf(w, "change: %s\n", strings.Join(rep.Lines, "; "))
	default:
		fmt.Fprintln(w, "change:")
		for _, l := range rep.Lines {
			fmt.Fprintf(w, "  %s\n", l)
		}
	}
	if rep.BackupPath != "" {
		fmt.Fprintf(w, "backup: %s\n", rep.BackupPath)
	}
	for _, p := range rep.Peers {
		fmt.Fprintf(w, "%s: %s", p.Role, p.Path)
		if p.Head != "" {
			fmt.Fprintf(w, "  HEAD %s", short7(p.Head))
			if p.Branch != "" {
				fmt.Fprintf(w, " (%s)", p.Branch)
			}
		}
		fmt.Fprintln(w)
		for _, r := range p.Remotes {
			fmt.Fprintf(w, "  remote %s  %s\n", r.Name, r.URL)
		}
	}
	renderCheckoutScope(w, rep)
	for _, wn := range rep.Warnings {
		fmt.Fprintf(w, "warning: %s\n", wn)
	}
}
