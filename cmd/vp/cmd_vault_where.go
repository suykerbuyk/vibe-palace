// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

var vaultWhereFlags = []cli.FlagDef{
	{Name: "--json", Help: "Output the versioned placement report as JSON"},
}

// cmdVaultWhere is `vp vault where <slug>`: which vault routing sends a project to, and
// why (ADR-018 Decision 6, R4b). Read-only and host-wide, like `vp vault list`: it
// writes nothing, opens no stack and loads no embedder, and discovery's probe runs no git
// (validating a stored binding may inspect the project tree with git, as every resolution does).
func cmdVaultWhere() *cli.Command {
	return &cli.Command{
		Name:     "vault where",
		Synopsis: "vp vault where <slug> [--json]",
		Description: "Say which vault a project is placed in, and why. This is the answer `--project <slug>` and the MCP " +
			"project parameter get, because it IS the same decision (storage.PlaceProject). A stored [project_vaults] binding " +
			"is authoritative. An unbound project goes to the one vault that holds Projects/<slug>/ without a departure " +
			"record; to the default vault when no vault holds it (a new project; `vp check` warns about it on a host with " +
			"two or more registered vaults); and it is REFUSED, naming the vaults and the remedy, when more than one vault " +
			"holds it, when only a mirror holds it, when only this checkout's own unregistered vault_path vault holds it, or " +
			"when a vault's inventory is unknown (offline or unreadable) so it cannot be ruled out as the holder. Mirrors " +
			"are never counted as holders. For each vault the report shows its label, path, role, whether it holds the " +
			"project and whether a departure record names it. Discovery is built once, at the start of the command, " +
			"by listing Projects/ and Audits/departures of each registered vault: a project created in another vault " +
			"after a long-running `vp mcp serve` started is invisible to that server until it is reloaded. The checkout's " +
			"own vault is resolved from the current directory, as for any command. Read-only: it writes no config and " +
			"no vault file and opens no index. Discovery's probe runs no git; validating a stored binding may inspect the " +
			"project tree with git, as every resolution does. A checkout whose own vault resolution is refused (for example a " +
			"local.toml vault_path that disagrees with the host binding) makes this command refuse with that error too.",
		Flags: vaultWhereFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault where chimera", Comment: "Show where chimera is placed, or why it is refused"},
			{Cmd: "vp vault where chimera --json", Comment: "Emit the versioned placement report (version 1)"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultWhereFlags, args)
			if err != nil || len(fv.Args()) != 1 {
				fmt.Fprintln(os.Stderr, "usage: vp vault where <slug> [--json]")
				return cli.ExitUser
			}
			return runVaultWhere(fv.Args()[0], fv.Bool("--json"), os.Stdout, os.Stderr)
		},
	}
}

func runVaultWhere(slugArg string, asJSON bool, out, errOut io.Writer) int {
	if err := slug.Validate(slugArg); err != nil {
		fmt.Fprintf(errOut, "vp vault where: %v\n", err)
		return cli.ExitUser
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(errOut, "vp vault where: %v\n", err)
		return cli.ExitSystem
	}
	// A resolution that FOUND a binding and refused it (or could not read the host config)
	// must refuse here too, with the resolver's own text: placing the slug from the host
	// default instead would answer for a vault this checkout does not use. There is no
	// "no binding of its own" error to fall back on: ResolveVaultBinding already falls
	// through to the host default itself, so any error it returns is a refusal.
	res, err := storage.ResolveVaultBinding(cwd)
	if err != nil {
		fmt.Fprintf(errOut, "vp vault where: %v\n", err)
		if errors.Is(err, storage.ErrHostConfigUnreadable) {
			return cli.ExitSystem
		}
		return cli.ExitUser
	}
	snap, err := startupRoutingSnapshot(context.Background(), res)
	if err != nil {
		fmt.Fprintf(errOut, "vp vault where: %v\n", err)
		return cli.ExitUser
	}
	p := storage.PlaceProject(slugArg, res.Path, snap)
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(p); err != nil {
			fmt.Fprintf(errOut, "vp vault where: encode result: %v\n", err)
			return cli.ExitSystem
		}
		if p.Err != nil {
			fmt.Fprintf(errOut, "vp vault where: %v\n", p.Err)
			return cli.ExitUser
		}
		return cli.ExitOK
	}
	renderPlacement(out, p, res)
	if p.Err != nil {
		fmt.Fprintf(errOut, "vp vault where: %v\n", p.Err)
		return cli.ExitUser
	}
	return cli.ExitOK
}

func renderPlacement(w io.Writer, p storage.Placement, startup storage.Resolution) {
	fmt.Fprintf(w, "project  %s\n", p.Slug)
	fmt.Fprintf(w, "verdict  %s\n", p.Verdict)
	if p.Root != "" {
		label := ""
		if p.Label != "" {
			label = p.Label + "  "
		}
		fmt.Fprintf(w, "vault    %s%s\n", label, p.Root)
	}
	fmt.Fprintf(w, "why      %s\n", p.Reason)
	if p.Binding != nil {
		state := p.Binding.Target
		if p.Binding.Broken {
			state = "BROKEN: " + p.Binding.Reason
		}
		fmt.Fprintf(w, "binding  %s\n", state)
	}
	if len(p.Vaults) > 0 {
		fmt.Fprintln(w, "\nvaults:")
		for _, v := range p.Vaults {
			var tags []string
			if v.Role != "" {
				tags = append(tags, v.Role)
			}
			if v.Startup {
				tags = append(tags, "this checkout's own vault_path, unregistered")
			}
			switch {
			case !v.Available:
				tags = append(tags, "inventory unknown: "+v.Why)
			case v.Holds:
				tags = append(tags, "holds the project")
			case v.Departed:
				tags = append(tags, "departure record names the project")
			default:
				tags = append(tags, "does not hold it")
			}
			label := v.Label
			if label == "" {
				label = "-"
			}
			fmt.Fprintf(w, "  %-18s %s  [%s]\n", label, v.Path, joinTags(tags))
		}
	}
	fmt.Fprintf(w, "\n(started from %s; discovery is as fresh as this command's start)\n", startup.Path)
}

func joinTags(tags []string) string {
	s := ""
	for i, t := range tags {
		if i > 0 {
			s += "; "
		}
		s += t
	}
	return s
}
