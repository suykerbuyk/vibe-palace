// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/worktree"
)

var pathsFlags = []cli.FlagDef{
	{Name: "--wt", Help: "Print only the worktree root (<root>/.vp/wt)"},
	{Name: "--tmp", Help: "Print only the scratch root (<root>/.vp/tmp)"},
	{Name: "--legacy-wt", Help: "Print only the legacy worktree root (<root>/.wt, read-only)"},
	{Name: "--unit", Arg: "SLUG", Help: "With --tmp, create <root>/.vp/tmp/<slug> (git-ignored, idempotent) and print it"},
	{Name: "--json", Help: "Output JSON"},
}

// cmdPaths is registered UNWRAPPED, like the worktree commands: it targets the
// PROJECT repo, never the vault. Without --unit it is strictly read-only.
func cmdPaths() *cli.Command {
	return &cli.Command{
		Name:     "paths",
		Synopsis: "vp paths [--wt | --tmp | --legacy-wt] [--unit <slug>] [--json]",
		Description: "Print where this project keeps worktrees and scratch, so a brief never hardcodes a " +
			"path: worktrees under <root>/.vp/wt (a legacy <root>/.wt is still read), scratch under " +
			"<root>/.vp/tmp. The query forms are read-only and create nothing, not even the git-ignore line. " +
			"`--tmp --unit <slug>` is the one creating form: it makes <root>/.vp/tmp/<slug> through the same " +
			"locked, rollback-safe transaction as `vp worktree create`, guarantees .vp/ is git-ignored " +
			"(through .git/info/exclude, never a tracked file), is idempotent, and prints the absolute path. " +
			"The slug must be a valid slug (lowercase letters, digits, hyphens). It refuses outside a git " +
			"work tree, through a symlinked .vp, .vp/tmp or unit directory, and over an unignored .vp/ that " +
			"holds content. Every refusal exits 1 with nothing on stdout.",
		Flags: pathsFlags,
		Examples: []cli.Example{
			{Cmd: "vp paths", Comment: "Show the worktree, scratch and legacy roots"},
			{Cmd: "vp paths --tmp", Comment: "Print the scratch root only"},
			{Cmd: "vp paths --tmp --unit my-unit", Comment: "Create and print .vp/tmp/my-unit"},
			{Cmd: "vp paths --json", Comment: "Emit {root,wt,tmp,legacy_wt,vp_ignored} for scripting"},
		},
		Run: func(args []string) int {
			fail := func(err error) int {
				fmt.Fprintf(os.Stderr, "vp paths: %v\n", err)
				return cli.ExitUser
			}
			fv, err := cli.ParseFlags(pathsFlags, args)
			if err != nil {
				return fail(err)
			}
			if len(fv.Args()) != 0 {
				return fail(fmt.Errorf("takes no positional arguments"))
			}
			picked := 0
			for _, f := range []string{"--wt", "--tmp", "--legacy-wt"} {
				if fv.Bool(f) {
					picked++
				}
			}
			if picked > 1 {
				return fail(fmt.Errorf("--wt, --tmp and --legacy-wt are mutually exclusive"))
			}
			unit := fv.Get("--unit")
			if fv.IsSet("--unit") && !fv.Bool("--tmp") {
				return fail(fmt.Errorf("--unit requires --tmp"))
			}
			if fv.IsSet("--unit") && unit == "" {
				return fail(fmt.Errorf("--unit needs a slug"))
			}
			mgr, err := worktreeManager()
			if err != nil {
				return fail(err)
			}

			var scratch *worktree.ScratchResult
			if fv.IsSet("--unit") {
				res, err := mgr.EnsureScratch(unit)
				if err != nil {
					return fail(err)
				}
				scratch = &res
			}
			rep, err := mgr.Paths()
			if err != nil {
				return fail(err)
			}

			switch {
			case fv.Bool("--json"):
				var v any = rep
				if scratch != nil {
					v = struct {
						worktree.PathsReport
						worktree.ScratchResult
					}{rep, *scratch}
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(v)
			case scratch != nil:
				fmt.Println(scratch.Path)
			case fv.Bool("--wt"):
				fmt.Println(rep.Wt)
			case fv.Bool("--tmp"):
				fmt.Println(rep.Tmp)
			case fv.Bool("--legacy-wt"):
				fmt.Println(rep.LegacyWt)
			default:
				yn := "no"
				if rep.VPIgnored {
					yn = "yes"
				}
				fmt.Printf("root       %s\nwt         %s\ntmp        %s\nlegacy_wt  %s\nvp_ignored %s\n",
					rep.Root, rep.Wt, rep.Tmp, rep.LegacyWt, yn)
			}
			return cli.ExitOK
		},
	}
}
