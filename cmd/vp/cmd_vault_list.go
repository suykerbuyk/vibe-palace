// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

var vaultListFlags = []cli.FlagDef{
	{Name: "--json", Help: "Output the versioned registry report as JSON"},
}

// cmdVaultList is `vp vault list`: the vaults this host knows, derived in memory
// from the global vault_path and the [project_vaults] targets (ADR-018, R2).
//
// Read-only and host-wide: it takes no --vault, resolves no cwd vault, writes no
// config and no vault file, fetches nothing and opens no stack.
func cmdVaultList() *cli.Command {
	return &cli.Command{
		Name:     "vault list",
		Synopsis: "vp vault list [--json]",
		Description: "List the vaults this host knows: the global vault_path (the default) and every distinct " +
			"[project_vaults] target, derived in memory. For each vault it shows its label, path, id and name " +
			"(\"id unknown\" for a vault that has none), whether it is the default, whether it is reachable, how many " +
			"Projects/<slug> directories it holds (a directory count, not proof of content; a project with a departure " +
			"record is not counted), its clone head and branch, and its remotes with credentials redacted. " +
			"Two paths that hold one vault id are one vault: when a registered (non-mirror) entry is one of them, or " +
			"else when the default is, it is the primary and the " +
			"others are mirrors, reported only (a mirror is never a routing, write, default or binding target); when the " +
			"default is not among them the group is ambiguous, with no primary, until the operator names the canonical " +
			"clone. Ahead and behind counts come from the cached remote-tracking ref and may be stale; run `vp vault " +
			"status` on a vault for live counts. The command is read-only: it writes no config and no vault file, " +
			"never runs `git fetch`, opens no index and loads no embedder. Findings are the same ones `vp check` reports " +
			"in its Vault registry rows. Label is host-local: the label written in an explicit [vaults.<label>] entry " +
			"of the host config (shown as registered), else derived (the vault's name, else its directory name).",
		Flags: vaultListFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault list", Comment: "Show every vault this host knows"},
			{Cmd: "vp vault list --json", Comment: "Emit the versioned registry report as JSON"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultListFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault list: %v\n", err)
				return cli.ExitUser
			}
			reg, err := storage.DeriveHostRegistry()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault list: %v\n", err)
				if errors.Is(err, storage.ErrVaultBindingRejected) {
					return cli.ExitUser
				}
				return cli.ExitSystem
			}
			if fv.Bool("--json") {
				return printVaultJSON(reg)
			}
			renderVaultRegistry(os.Stdout, reg)
			return cli.ExitOK
		},
	}
}

// renderVaultRegistry writes the human-readable registry: one block per vault,
// each mirror directly under its primary, then the findings.
func renderVaultRegistry(w io.Writer, reg storage.HostRegistry) {
	if len(reg.Vaults) == 0 {
		fmt.Fprintln(w, "no vaults configured on this host")
	}
	for _, v := range reg.Vaults {
		indent := ""
		if v.Role == storage.RoleMirror {
			indent = "  "
		}
		fmt.Fprintf(w, "%s%s  %s\n", indent, v.Label, v.Path)
		fmt.Fprintf(w, "%s  %s\n", indent, describeRegistryVault(v))
		if !v.Reachable {
			fmt.Fprintf(w, "%s  unreachable: %s\n", indent, v.ReachableReason)
			continue
		}
		line := "  "
		if v.Projects != nil {
			line += fmt.Sprintf("%d project(s)", *v.Projects)
		}
		if v.Head != "" {
			line += fmt.Sprintf("  HEAD %s", short7(v.Head))
			if v.Branch != "" {
				line += " (" + v.Branch + ")"
			}
		} else if v.GitNote != "" {
			line += "  git: " + v.GitNote
		}
		fmt.Fprintf(w, "%s%s\n", indent, line)
		for _, r := range v.Remotes {
			fmt.Fprintf(w, "%s  remote %s  %s%s\n", indent, r.Name, r.URL, remoteCounts(r))
		}
		if d := v.Divergence; d != nil && d.Relation != storage.DivergenceSame {
			fmt.Fprintf(w, "%s  differs from its primary: %s\n", indent, d.Relation)
		}
	}
	if len(reg.Findings) > 0 {
		fmt.Fprintln(w, "\nFindings:")
		for _, f := range reg.Findings {
			fmt.Fprintf(w, "  [%s] %s\n", f.Severity, f.Message)
		}
	}
}

// describeRegistryVault is the identity-and-role line of one vault.
func describeRegistryVault(v storage.RegistryVault) string {
	parts := []string{formatVaultIdentity(v.ID, v.Name)}
	role := string(v.Role)
	switch v.Role {
	case storage.RoleMirror:
		role = "mirror of " + v.MirrorOf
		if v.MirrorOf == "" {
			role = "mirror with no primary"
		}
	case storage.RoleAmbiguous:
		role = "ambiguous: several paths hold this id and none is the default; no primary"
	case storage.RoleUnidentified:
		role = ""
	}
	if v.Registered {
		parts = append(parts, "registered")
		switch {
		case v.CachedID == "":
			parts = append(parts, "no cached id")
		case v.ID != v.CachedID:
			parts = append(parts, "cached id "+v.CachedID+" does not match")
		}
	}
	if v.Default {
		parts = append(parts, "default")
	}
	if role != "" {
		parts = append(parts, role)
	}
	if v.LabelCollided {
		parts = append(parts, "label collides with another vault")
	}
	if len(v.BoundProjects) > 0 {
		parts = append(parts, "bound: "+strings.Join(v.BoundProjects, ", "))
	}
	return strings.Join(parts, "; ")
}

func remoteCounts(r storage.RegistryRemote) string {
	if r.Ahead == nil || r.Behind == nil {
		return "  (counts unknown: no cached tracking ref)"
	}
	return fmt.Sprintf("  ahead %d, behind %d (cached)", *r.Ahead, *r.Behind)
}

func short7(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
