// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Selector registry — the single, shared source of the named, cheap checks.
//
// This registry used to live unexported in cmd/vp (package main), which made it
// unreachable from internal/tools by any spelling of an import: the MCP surface
// could only expose a check by hand-writing a second wrapper per check, and a
// second wrapper is a second registry of check names that diverges the first
// time a check is added to one side only. It lives here so `vp check --check`
// and the vp_check MCP tool dispatch the SAME map.
//
// RunSelected is deliberately PURE: it never consults the process working
// directory. The CLI resolves the vault from cwd and passes the root in; the
// MCP tool passes the vault bound at registration. `vp mcp` is long-lived and
// its cwd is the host's launch directory, not the project the agent is working
// in, so re-resolving here would reintroduce the wrong-vault / silent-skip class
// the bound-vault pattern already solved.
//
// Nothing here reaches check.Run, and nothing here loads the embedder — that is
// the entire reason the selector path exists.

package check

import (
	"fmt"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// Producers maps a selector name to a light, dependency-light producer.
// Designed to grow one cheap check at a time. The string arg is the resolved
// vault path (cheap to compute; "" when unresolved — CheckSurface and
// CheckVaultFilesystem tolerate it on their own terms, every other producer is
// wrapped in a guard that degrades to Skip).
//
// Adding an entry here MUST also add it to ProducerOrder; TestProducerOrderCoversProducers
// fails the build otherwise.
var Producers = map[string]func(vaultRoot string) []Result{
	"surface": func(vaultRoot string) []Result { return []Result{CheckSurface(vaultRoot)} },
	// CheckVaultFilesystem takes the root directly, like CheckSurface, and
	// already guards the empty root itself (vaultfs.go) by returning the same
	// Skip/"no vault configured" row the wrapped producers below synthesize —
	// so no wrapper guard is needed here, and the degradation contract still
	// holds.
	"vault-filesystem": func(vaultRoot string) []Result { return []Result{CheckVaultFilesystem(vaultRoot)} },
	// vault-git-state takes the root directly and guards the empty one itself.
	// The delivery templates halt vault writes on its Fail.
	"vault-git-state": func(vaultRoot string) []Result { return []Result{CheckVaultGitState(vaultRoot)} },
	"stray-scaffolds": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: "Stray scaffolds", Status: Skip, Summary: "no vault configured"}}
		}
		return []Result{CheckStrayScaffolds(storage.NewVault(vaultRoot))}
	},
	// palace-local-only is stray-scaffolds' palace-side sibling: host-local,
	// report-only, and deliberately absent from the delivery check lists — see
	// CheckPalaceLocalOnly for why.
	"palace-local-only": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: "Palace local-only", Status: Skip, Summary: "no vault configured"}}
		}
		return []Result{CheckPalaceLocalOnly(storage.NewVault(vaultRoot))}
	},
	// vault-project-config lists every retired Projects/<slug>/config.toml still
	// on disk. Like palace-local-only it is deliberately absent from the
	// delivery check lists — see CheckVaultProjectConfig and
	// CheckPalaceLocalOnly for why.
	"vault-project-config": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: "Vault project config", Status: Skip, Summary: "no vault configured"}}
		}
		return []Result{CheckVaultProjectConfig(vaultRoot)}
	},
	// surface-merge-driver scans the vault tree for a .gitattributes naming the
	// deleted vp-surface driver. It never reads git config — see the file's
	// scope note for why a host-local answer would be worse than none.
	"surface-merge-driver": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: "Surface merge driver", Status: Skip, Summary: "no vault configured"}}
		}
		return []Result{CheckSurfaceMergeDriver(storage.NewVault(vaultRoot))}
	},
	"resume-caps": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: "Resume caps", Status: Skip, Summary: "no vault configured"}}
		}
		return []Result{CheckResumeCaps(storage.NewVault(vaultRoot))}
	},
	"resume-refs": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: "Resume refs", Status: Skip, Summary: "no vault configured"}}
		}
		return []Result{CheckResumeRefs(storage.NewVault(vaultRoot))}
	},
	"vault-abs-paths": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: "Vault abs paths", Status: Skip, Summary: "no vault configured"}}
		}
		return []Result{CheckVaultAbsPaths(storage.NewVault(vaultRoot))}
	},
	"iteration-headings": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: "Iteration headings", Status: Skip, Summary: "no vault configured"}}
		}
		return []Result{CheckIterationHeadings(storage.NewVault(vaultRoot))}
	},
	// template-drift guards its own empty root (it has nothing to compare a
	// vault copy against without one) and aggregates the per-resource rows the
	// CLI prints into a single row — see CheckTemplateDrift.
	"template-drift": func(vaultRoot string) []Result { return []Result{CheckTemplateDrift(vaultRoot)} },
	// host-surfaces does not need a vault — it inspects $HOME plugin trees.
	"host-surfaces": func(string) []Result { return CheckHostSurfaces() },
	"codex-host": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: "Codex host", Status: Skip, Summary: "no vault configured"}}
		}
		return CheckCodexHost()
	},
	// codex-orphans is host-local like stale-mcp: it reads CODEX_HOME and /proc
	// as well as the vault. It is a vp check producer rather than a vp audit
	// vault dimension BECAUSE it is host-local -- the audit's baseline is
	// committed and shared, so one machine's orphans would reach every other
	// host as accepted debt.
	"codex-orphans": func(vaultRoot string) []Result {
		if vaultRoot == "" {
			return []Result{{Name: codexOrphansRow, Status: Skip, Summary: "no vault configured"}}
		}
		return CheckCodexOrphans(vaultRoot)
	},
	// writer-identity needs the root only to HASH it — it reports the resulting
	// fingerprint and never the path itself.
	"writer-identity": func(vaultRoot string) []Result {
		return []Result{CheckWriterIdentity(vaultRoot)}
	},
	// vault-registry is host-wide: it derives the effective vault registry from
	// the host config and reads each known vault's manifest, Projects/ listing
	// and local git state. It ignores vaultRoot and writes nothing.
	"vault-registry": func(string) []Result { return CheckVaultRegistry() }, // no caller cwd: host-wide rows only
	// stale-mcp inspects this machine's process table, not the vault.
	"stale-mcp": func(string) []Result { return []Result{CheckStaleMCP()} },
	// release-version inspects the running binary's own stamped version, not
	// the vault.
	"release-version": func(string) []Result { return []Result{CheckReleaseVersion()} },
}

// ProducerOrder is the DECLARED order the producers run in when the caller does
// not name them — cheapest and most structural first, so a reader sees the
// surface verdict before the per-project advisories.
//
// This is a correctness requirement, not presentation polish. Go randomizes map
// iteration, and the default-all path below is the first iteration of Producers
// anywhere in the tree (the CLI has always walked the caller's comma-list, so
// order was caller-specified). Without a declared order the MCP checks[] array
// and the CLI table would reorder between identical runs, which makes agent
// narration irreproducible and output-comparing tests flap.
//
// The vault-wide, structural checks come first — the filesystem probe and the
// scaffold scan describe the vault ITSELF — and the per-project resume
// advisories follow. That is also the relative order `vp check`'s full suite
// emits them in (cmd/vp/cmd_check.go, gatherCheckResults), so a reader
// comparing an MCP `checks[]` array against the CLI table sees one sequence
// rather than two arbitrary ones.
//
// `surface` is the one deliberate divergence: it leads here (cheapest, and the
// verdict everything else is read under) but the full suite emits it LAST, as
// the closing line of the report. That is precisely why gatherCheckResults
// cannot just dispatch this slice wholesale — doing so would reorder `vp
// check`'s long-standing output.
var ProducerOrder = []string{
	"surface",
	"vault-filesystem",
	"vault-git-state",
	"stray-scaffolds",
	"palace-local-only",
	"vault-project-config",
	"surface-merge-driver",
	"resume-caps",
	"resume-refs",
	"vault-abs-paths",
	"iteration-headings",
	"template-drift",
	"host-surfaces",
	"codex-host",
	"codex-orphans",
	"writer-identity",
	"vault-registry",
	"stale-mcp",
	"release-version",
}

// RunSelected runs the named checks against the supplied vault root and returns
// their results in order.
//
// filter is a comma-separated list of Producers keys. An empty (or all-blank)
// filter selects EVERY producer, in ProducerOrder — agents and templates omit
// optional arguments constantly, so "omitted" must mean "the whole cheap suite",
// never a user-facing error on the happy path. An explicitly supplied list that
// names nothing runnable (e.g. ",,") keeps the CLI's long-standing
// "no checks selected" error. An unknown name is always an error.
//
// vaultRoot is passed in, never resolved here — see the package comment.
func RunSelected(vaultRoot string, filter string) ([]Result, error) {
	if strings.TrimSpace(filter) == "" {
		results := make([]Result, 0, len(ProducerOrder))
		for _, name := range ProducerOrder {
			results = append(results, Producers[name](vaultRoot)...)
		}
		return results, nil
	}

	var results []Result
	for raw := range strings.SplitSeq(filter, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		prod, ok := Producers[name]
		if !ok {
			return nil, fmt.Errorf("unknown check: %s", name)
		}
		results = append(results, prod(vaultRoot)...)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("no checks selected")
	}
	return results, nil
}
