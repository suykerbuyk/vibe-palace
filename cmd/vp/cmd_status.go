// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/kgread"
	"github.com/suykerbuyk/vibe-palace/internal/palace"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

var statusFlags = []cli.FlagDef{
	{Name: "--project", Short: "-p", Arg: "PROJECT", Help: "Project name (default: auto-detect)"},
	{Name: "--json", Help: "Output JSON"},
}

func cmdStatus() *cli.Command {
	return &cli.Command{
		Name:          "status",
		RoutesProject: true,
		Synopsis:      "vp status [--project P] [--json]",
		Description:   "Show palace overview for a project. Displays the resolved vault path and its source, session count, task summary, and recent activity.",
		Flags:         statusFlags,
		Examples: []cli.Example{
			{Cmd: "vp status", Comment: "Show status for the current project"},
			{Cmd: "vp status -p myapp --json", Comment: "Show status as JSON for a specific project"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(statusFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp status: %v\n", err)
				return cli.ExitUser
			}

			proj := fv.Get("--project")
			if proj == "" {
				proj, _ = project.DetectProject(".")
			}
			if proj == "" {
				fmt.Fprintln(os.Stderr, "vp status: could not detect project (use --project)")
				return cli.ExitUser
			}

			// Resolve ONCE, here: the vault this command reads and the source it
			// reports come from the same resolution, so the printed path is never a
			// vault other than the one actually read. An explicit --project routes to
			// that project's vault (openVaultForProjectGated), and the source says so.
			cwd, err := os.Getwd()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp status: get working directory: %v\n", err)
				return cli.ExitUser
			}
			vault, res, code := openVaultForProjectGatedAt(cwd, "status", proj, fv.Get("--project") != "", false)
			if code != cli.ExitOK {
				return code
			}

			return runStatus(vault, proj, res.Source, res.Warnings, fv.Bool("--json"), os.Stdout)
		},
	}
}

type statusResult struct {
	Project string `json:"project"`
	// VaultPath is the root of the vault this run actually read — vault.Root,
	// never a re-resolution — and VaultPathSource names where that binding came
	// from, in the same cwd:<file> / global:<configpath> vocabulary vp check
	// uses. Both exist so "resolve, don't recall" has a command that answers.
	VaultPath       string `json:"vault_path"`
	VaultPathSource string `json:"vault_path_source"`
	// VaultID and VaultName are the vault's identity (ADR-018 Decision 1), omitted
	// for a vault that has none yet.
	VaultID   string `json:"vault_id,omitempty"`
	VaultName string `json:"vault_name,omitempty"`
	// VaultBindingWarnings are the resolver's advisories about this binding
	// (ADR-012), e.g. a git-origin slug bound on this host while the marker
	// names a different, unbound project.
	VaultBindingWarnings []string            `json:"vault_binding_warnings,omitempty"`
	Palace               *palace.PalaceStats `json:"palace,omitempty"`
	Tasks                int                 `json:"active_tasks"`
	Sessions             int                 `json:"recent_sessions"`
	KG                   *storage.KGStats    `json:"knowledge_graph,omitempty"`
	// ProjectConfigSources are the per-project config files that exist for
	// this project: at most the host-local file, since the vault's per-project
	// file stopped being read (task
	// move-per-project-config-out-of-the-shared-vault). Empty means the project
	// inherits the host global config alone.
	ProjectConfigSources []string `json:"project_config_sources,omitempty"`
}

// runStatus renders the status report. vaultSource is the resolution source for
// vault, supplied by the caller that resolved it; an empty one is reported as
// "unknown" rather than guessed at, because a fabricated source is exactly the
// recalled-instead-of-resolved answer this output exists to replace.
func runStatus(vault *storage.Vault, proj string, vaultSource string, warnings []string, asJSON bool, out io.Writer) int {
	if vaultSource == "" {
		vaultSource = "unknown"
	}
	result := statusResult{Project: proj, VaultPath: vault.Root, VaultPathSource: vaultSource, VaultBindingWarnings: warnings}
	if m, err := surface.ReadVaultManifest(vault.Root); err == nil {
		result.VaultID, result.VaultName = m.ID, m.Name
	}

	if g, err := palace.BuildGraph(vault, proj); err == nil {
		stats := g.Stats()
		result.Palace = &stats
	}

	if tasks, err := vault.ListTasks(proj, false); err == nil {
		result.Tasks = len(tasks)
	}

	if sessions, skipped, err := vault.ListSessions(proj, "", "", 0); err == nil {
		result.Sessions = len(sessions)
		reportSkippedSessions(os.Stderr, "vp status", skipped)
	}

	// Graceful about a project with no knowledge graph; never silent about one
	// that cannot be read. An absent KG block used to mean both at once.
	//
	// No not-exist exemption, because absence does not come back as an error:
	// KGStats returns nil for a project with no graph (measured). Any error
	// here is genuine unreadability. stderr, so JSON output stays parseable.
	if srcs, err := vault.ProjectConfigSources(proj); err == nil {
		result.ProjectConfigSources = srcs
	} else {
		fmt.Fprintf(os.Stderr, "vp status: project config sources unreadable: %v\n", err)
	}

	if stats, err := kgread.KGStats(vault, proj); err == nil {
		result.KG = &stats
	} else {
		fmt.Fprintf(os.Stderr, "vp status: knowledge graph unreadable: %v\n", err)
	}

	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		enc.Encode(result)
		return cli.ExitOK
	}

	fmt.Fprintf(out, "Project: %s\n", result.Project)
	// Byte-identical to CheckConfigAt's detail lines, deliberately: the
	// remediation agents are handed says to grep for vault_path, and one grep
	// must work against either command.
	fmt.Fprintf(out, "vault_path = %s\n", result.VaultPath)
	fmt.Fprintf(out, "vault_path source = %s\n", result.VaultPathSource)
	fmt.Fprintf(out, "vault = %s\n", formatVaultIdentity(result.VaultID, result.VaultName))
	for _, w := range result.VaultBindingWarnings {
		fmt.Fprintf(out, "vault binding warning: %s\n", w)
	}
	if result.Palace != nil {
		fmt.Fprintf(out, "Palace:  %d wings, %d rooms, %d drawers\n",
			result.Palace.Wings, result.Palace.Rooms, result.Palace.Drawers)
	}
	if len(result.ProjectConfigSources) == 0 {
		fmt.Fprintf(out, "project config = none (host global config only)\n")
	} else {
		fmt.Fprintf(out, "project config = %s\n", strings.Join(result.ProjectConfigSources, ", "))
	}
	fmt.Fprintf(out, "Tasks:   %d active\n", result.Tasks)
	fmt.Fprintf(out, "Sessions: %d total\n", result.Sessions)
	if result.KG != nil {
		fmt.Fprintf(out, "KG:      %d entities, %d triples (%d current)\n",
			result.KG.EntityCount, result.KG.TripleCount, result.KG.CurrentFacts)
	}
	return cli.ExitOK
}
