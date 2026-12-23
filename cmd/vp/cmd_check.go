// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/check"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	vpctx "github.com/suykerbuyk/vibe-palace/internal/context"
	"github.com/suykerbuyk/vibe-palace/internal/embedder"
	mcpkg "github.com/suykerbuyk/vibe-palace/internal/mcp"
	"github.com/suykerbuyk/vibe-palace/internal/mcphost"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/reconcile"
	"github.com/suykerbuyk/vibe-palace/internal/search"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/tools"
)

// mcpHostRegistry supplies the hosts behind the full suite's "MCP host" rows.
// It is a variable only so the cmd/vp tests can substitute stub hosts:
// mcphost.Registry's Grok host runs the real `grok mcp list`, which writes the
// developer's ~/.grok. Production never reassigns it.
var mcpHostRegistry = mcphost.Registry

var checkFlags = []cli.FlagDef{
	{Name: "--json", Help: "Output JSON"},
	{Name: "--check", Help: "Run only the named check(s) (comma-separated list; e.g. surface, resume-caps)", Arg: "NAME"},
}

func cmdCheck(info cli.BuildInfo) *cli.Command {
	return &cli.Command{
		Name:     "check",
		Synopsis: "vp check [--json] [--check NAME[,NAME...]]",
		// The selectable-name list is JOINED FROM check.ProducerOrder, never
		// typed out: a hand-written copy is a second registry of check names,
		// and this one had already gone stale once by omitting checks the
		// registry accepted.
		Description: "Verify installation, config, vault, embedder, surface compatibility, project detection, and vault hygiene (vault filesystem, stray scaffolds, retired per-project vault configs, resume.md size/row caps, host-local plan refs, host-rooted absolute paths, inviolable-core size floor, resume pin-marker coverage, project ignore lines including a rule that would hide new files under a tracked directory, the commit.msg hook, Codex host wiring). Reports pass/fail status for each component. With --check, runs only the named check(s) via selective execution — skipping the expensive embedder load and tool-registry build — for fast scripting / AI preflights. Selectable names: " + strings.Join(check.ProducerOrder, ", ") + ".",
		Flags:       checkFlags,
		Examples: []cli.Example{
			{Cmd: "vp check", Comment: "Run all installation checks"},
			{Cmd: "vp check --json", Comment: "Emit machine-readable results (exit_code 1 on any failure)"},
			{Cmd: "vp check --check surface --json", Comment: "Fast surface-only preflight (used by restart/wrap)"},
			{Cmd: "vp check --check resume-caps", Comment: "Warn on any project resume.md over its size/row caps"},
			{Cmd: "vp check --check resume-refs", Comment: "Warn on any resume.md committing a host-local ~/.claude/plans/… path"},
			{Cmd: "vp check --check vault-abs-paths", Comment: "Warn on any resume.md/workflow.md committing a host-rooted absolute path (/home/…, C:\\…) — true on one machine, false everywhere else"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(checkFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp check: %v\n", err)
				return cli.ExitUser
			}
			return runCheck(info, fv)
		},
	}
}

// runSelectedChecks resolves the vault from the process working directory —
// the CLI's contract, and the CLI's alone — and hands the root plus the raw
// filter to the shared selector registry in internal/check.
//
// The registry itself (check.Producers / check.RunSelected) used to live here,
// unexported in package main, where no MCP tool could reach it. It moved down
// so `vp check --check` and the vp_check MCP tool dispatch one map instead of
// two that drift. Only the cwd resolution stayed behind: check.RunSelected is
// pure, and the MCP tool passes the vault bound at registration instead.
//
// Unknown name → error (caller maps to ExitUser).
func runSelectedChecks(filter string) ([]check.Result, error) {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	// A REJECTED config file is reported; an ABSENT one still degrades to "".
	//
	// This path never runs CheckConfigAt — it dispatches the producer registry
	// directly — so nothing else in a `vp check --check …` run would mention a
	// rejected .vibe-palace.toml. Degrading it to "" makes every producer emit
	// "no vault configured", which reads as an unconfigured machine rather than
	// as a config pointing at the wrong vault: the silent-skip class this
	// command exists to catch.
	//
	// The absent case must NOT be promoted to an error. An un-set-up machine
	// has no global config, ResolveVaultPath fails, and `vp check --check
	// surface` is exactly the preflight that has to keep working there.
	vaultRoot := ""
	vp, _, perr := storage.ResolveVaultPath(cwd)
	switch {
	case perr == nil:
		vaultRoot = vp
	case errors.Is(perr, storage.ErrVaultBindingRejected):
		return nil, perr
	case errors.Is(perr, storage.ErrHostConfigUnreadable):
		// A host config that is there and unreadable is not "unconfigured",
		// and not a binding refusal either: run the preflight anyway and lead
		// with a row that names the file, so the report is never silent about
		// why every vault-backed row below degraded.
		rows, err := check.RunSelected("", filter)
		if err != nil {
			return nil, err
		}
		config := check.Result{Name: "Config", Status: check.Fail,
			Summary: "host config unreadable", Details: []string{perr.Error()}}
		return append([]check.Result{config}, rows...), nil
	}
	return check.RunSelected(vaultRoot, filter)
}

// isSurfaceOnly reports whether the filter, after splitting/trimming and
// dropping empties, is exactly the set {"surface"} — the case where the JSON
// binary block can skip the expensive registeredToolCount() build.
func isSurfaceOnly(filter string) bool {
	seen := map[string]struct{}{}
	for raw := range strings.SplitSeq(filter, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		seen[name] = struct{}{}
	}
	if len(seen) != 1 {
		return false
	}
	_, ok := seen["surface"]
	return ok
}

// runCheck renders the diagnostic results either as the human-readable table
// (with a trailing failure count → exit code) or, with --json, as the stable
// JSONReport (exit_code carried on the report).
func runCheck(info cli.BuildInfo, fv *cli.FlagValues) int {
	asJSON := fv.Bool("--json")
	filter := fv.Get("--check")

	var results []check.Result
	surfaceOnly := false
	if filter != "" {
		var err error
		results, err = runSelectedChecks(filter)
		if err != nil {
			fmt.Fprintf(os.Stderr, "vp check: %v\n", err)
			return cli.ExitUser
		}
		surfaceOnly = isSurfaceOnly(filter)
	} else {
		results = gatherCheckResults()
	}

	if asJSON {
		var bi check.JSONBinaryInfo
		if surfaceOnly {
			bi = check.JSONBinaryInfo{
				Surface: surface.MCPSurfaceVersion, // free constant — NOT 0
				Commit:  info.Commit,               // already in hand
				Tools:   0,                         // skip registeredToolCount(): the only expensive field
			}
		} else {
			bi = binaryInfo(info)
		}
		report := check.ToJSON(results, bi)
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(report)
		if report.ExitCode != 0 {
			return cli.ExitUser
		}
		return cli.ExitOK
	}

	n := check.Print(os.Stdout, info.Version, results)
	if n > 0 {
		return cli.ExitUser
	}
	return cli.ExitOK
}

// gatherCheckResults runs every diagnostic check and returns the ordered
// results, shared by both the human and --json renderings of `vp check`.
//
// It delegates the four reconciled artifacts (global config, vault directory,
// vault settings, cwd-project) to their reconcilers' Check()
// methods so vp check and vp config sync see the same world. Embedder,
// agent-drift, and surface checks stay inline — none has a reconciler
// (Embedder is intentionally excluded; agent drift belongs to vp commands
// upgrade; surface mirrors the runtime gate).
//
// Two of its dependencies reach host state, and each goes through a seam the
// tests substitute: the Embedder row constructs through newVaultEmbedder (the
// ~90 MB ONNX model), and the MCP host rows ask mcpHostRegistry (whose Grok
// host runs the real `grok` CLI). A new dependency that reaches host state —
// spawns a binary, loads a model, touches the network — gets a seam too;
// otherwise every full-suite test in cmd/vp reaches it.
func gatherCheckResults() []check.Result {
	var results []check.Result
	ctx := context.Background()

	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}

	// --- GlobalConfig (+ staleness) ---
	gc := reconcile.NewGlobalConfig(cwd, reconcile.GlobalSeed{})
	gcRows := gc.Check(ctx)
	results = append(results, gcRows...)
	globalOK := len(gcRows) > 0 && gcRows[0].Status != check.Fail

	// --- Vault (+ git) ---
	var vault *storage.Vault
	vaultOK := false
	if !globalOK {
		results = append(results,
			check.Result{Name: "Vault", Status: check.Skip},
			check.Result{Name: "Settings", Status: check.Skip},
			check.Result{Name: "Embedder", Status: check.Skip},
		)
	} else {
		vr := reconcile.NewVault(cwd, reconcile.VaultSeed{})
		vRows := vr.Check(ctx)
		results = append(results, vRows...)
		vaultOK = len(vRows) > 0 && vRows[0].Status != check.Fail
		if vaultOK {
			if vaultPath, _, perr := storage.ResolveVaultPath(cwd); perr == nil && vaultPath != "" {
				vault = storage.NewVault(vaultPath)
				// Templates/ drift, as ONE aggregate row.
				//
				// This used to append the TemplateTree reconciler's
				// per-resource rows — one per embedded template, ~38 of
				// them, all reading "served from embedded floor" on a
				// healthy vault. That shape is also why drift was
				// CLI-only: the registry serves a row an agent reads,
				// and 38 rows is not one.
				//
				// check.CheckTemplateDrift wraps the SAME classification
				// (the reconciler now delegates to it too) and names the
				// drifting resources in Details, so nothing actionable is
				// lost — only the pass-row noise. Per-resource planning
				// detail still lives in `vp config sync --dry-run`, which
				// is where an operator goes to act on drift.
				results = append(results, check.CheckTemplateDrift(vaultPath))

				// Vault-wide: flag a vault sitting on a filesystem that rejects
				// ":" in filenames (NTFS/exFAT), reported plainly here rather
				// than surfacing as a cryptic write failure later.
				results = append(results, check.CheckVaultFilesystem(vaultPath))

				// Vault-wide: fail a vault left mid-merge, mid-rebase or with
				// unmerged files; report an old index.lock. Never repairs.
				results = append(results, check.CheckVaultGitState(vaultPath))

				// Vault-wide: report the writer fingerprint this host writes
				// under, so which-notes-are-mine is COMPUTED rather than
				// inferred. Quiet (Pass) unless this host has written nothing
				// while other identities exist.
				results = append(results, check.CheckWriterIdentity(vaultPath))

				// Vault-wide: flag scaffold-only orphan projects (stray
				// `vp init` / un-isolated test residue like Projects/p).
				results = append(results, check.CheckStrayScaffolds(vault))

				// Vault-wide, host-local: palace/<slug>/ directories holding
				// nothing outside machine-local .local/ — what a pulled
				// deletion leaves behind. Report-only, never Fail.
				results = append(results, check.CheckPalaceLocalOnly(vault))

				// Vault-wide, host-local: embed caches of projects that moved
				// to another vault and are still on this host. Report-only,
				// never Fail; the same predicate a pull deletes by.
				results = append(results, check.CheckDepartedCaches(vault))

				// Vault-wide: list every retired Projects/<slug>/config.toml
				// still on disk, committed or not. Report-only, never Fail.
				results = append(results, check.CheckVaultProjectConfig(vaultPath))

				// Vault-wide: fail a .gitattributes naming the deleted
				// vp-surface merge driver. git emits NO diagnostic for an
				// attribute naming an undefined driver — it silently text
				// merges — so this is the one vault-hygiene row that is a
				// hard Fail rather than an advisory Info.
				results = append(results, check.CheckSurfaceMergeDriver(vault))

				// Vault-wide: flag resume.md files that have outgrown the
				// wrap-time caps. Advisory only — with the typed resume
				// editors retired, no write path can enforce a cap, so
				// detection is all that is on offer.
				results = append(results, check.CheckResumeCaps(vault))

				// Vault-wide: flag resume.md files that commit a host-local
				// plan reference (~/.claude/plans/… or an absolute
				// /…/.claude/plans/… path) — dead weight in a shared,
				// committed artifact. Advisory only, never Fail.
				results = append(results, check.CheckResumeRefs(vault))

				// Vault-wide: flag host-rooted absolute paths committed into
				// the ADR-009 core (resume.md + workflow.md). The vault syncs
				// to every machine, so such a path is a fact about the ONE host
				// that wrote it — and a stale one that still exists as an empty
				// directory reads as plausible instead of failing loudly, which
				// is the iter 188 bug this check was commissioned for. Advisory
				// only, never Fail: rewriting the pointer is a human judgement
				// about what the document meant to say.
				results = append(results, check.CheckVaultAbsPaths(vault))

				// Vault-wide: flag iterations.md headings the writer would not
				// have emitted — a framed entry that is not "## Iteration N —",
				// a numbered heading that is not canonical, and a title that
				// repeats its own "Iteration N —" prefix. The first class is
				// the load-bearing one: a framed orphan is invisible to the
				// numbered parser, so ParseEntries glues its whole narrative
				// onto the previous entry and vp_get_iteration answers for that
				// N with two iterations' text and reports success. Advisory
				// only, never Fail: assigning an iteration number to an orphan
				// is a human judgement the migration refuses to make itself.
				results = append(results, check.CheckIterationHeadings(vault))
			}
		}
	}

	// --- Host vault registry (host-wide, read-only) ---
	//
	// The vaults this host knows (vault_path plus the [project_vaults] targets),
	// derived in memory: duplicate ids, mirror divergence, unreachable vaults.
	// It reads local state only and writes nothing, so it runs whenever the
	// global config row is not a Fail, whichever vault the cwd resolves to.
	if globalOK {
		// The CLI has a cwd: it adds the contextual new-project row. The MCP check has none.
		cwd, _ := os.Getwd()
		results = append(results, check.CheckVaultRegistry(check.WithCwd(cwd))...)
	}

	// --- VaultSettings + Embedder + project scaffold ---
	if globalOK {
		if !vaultOK || vault == nil {
			results = append(results,
				check.Result{Name: "Settings", Status: check.Skip},
				check.Result{Name: "Embedder", Status: check.Skip},
			)
		} else {
			// Settings — call CheckSettings directly so we can reuse cfg
			// for CheckEmbedder. The VaultSettings reconciler wraps the
			// same primitive, so the row is identical.
			cfg, sRow := check.CheckSettings(vault)
			results = append(results, sRow)

			// The cwd's project slug, for the project-scoped rows below.
			slug, _ := project.DetectProject(cwd)

			// Phase 4: per-project scaffold check. Only the current
			// project's scaffold state is surfaced here — config sync
			// enumerates every project under Projects/ in its default
			// scope, but vp check stays project-local for parity with
			// the rest of its rows.
			if slug != "" {
				scaffold := reconcile.NewTemplateTree(vault.Root, "Projects/"+slug,
					reconcile.TemplateTreeSeed{Mode: reconcile.TemplateModeScaffold})
				results = append(results, scaffold.Check(ctx)...)

				// Summarization queue (advisory — cwd-scoped, project-repo-rooted,
				// same class as CheckAgentDrift/CheckProjectGitignore/
				// CheckGitPostCommitHook below: it needs cwd's actual project
				// repo path, which check.Producers' vault-rooted selector
				// registry structurally doesn't carry, so it is deliberately
				// NOT registered there and does not run in the
				// `vp check --check NAME` selective path.
				results = append(results, check.CheckSummarizationQueue(vault, cwd, slug))
			}

			if sRow.Status == check.Fail {
				results = append(results, check.Result{Name: "Embedder", Status: check.Skip})
			} else {
				check.ProgressLine(os.Stderr, "Embedder", "loading model (first run downloads ~90MB)...")
				results = append(results, check.CheckEmbedder(func() (embedder.Embedder, error) {
					return newVaultEmbedder(vault, cfg)
				}))
			}
		}
	}

	// --- CwdProject ---
	if !globalOK {
		results = append(results, check.CheckProject())
	} else {
		cp := reconcile.NewCwdProject(cwd, reconcile.CwdProjectSeed{})
		results = append(results, cp.Check(ctx)...)
	}

	// --- Agent drift (not reconciled — owned by vp commands upgrade) ---
	results = append(results, check.CheckAgentDrift(cwd))

	// --- Project-root .gitignore (advisory — reconciled by vp init /
	// vp commands upgrade, surfaced here when canonical entries are missing). ---
	results = append(results, check.CheckProjectGitignore(cwd))

	// --- Committed .vibe-palace.toml carrying vault_path (advisory, ADR-012:
	// a tracked marker is identity only; the host binding lives in
	// [project_vaults]). ---
	results = append(results, check.CheckTrackedMarkerVaultPath(cwd))

	// --- Git post-commit hook (advisory — installed by vp init /
	// vp commands upgrade / wrap-time ingest, surfaced here when absent).
	//
	// This is the only surface that reports it: the MCP vp_check runs the
	// vault-bound producer registry, which has no project repo in hand and
	// must not consult the server's cwd. ---
	results = append(results, check.CheckGitPostCommitHook(cwd))

	// --- MCP host registration (advisory — one row per detected host:
	// Claude/Grok/Zed/Codex, reporting whether vibe-palace is registered). ---
	results = append(results, check.CheckMCPHosts(mcpHostRegistry())...)
	// Codex hook/skill policy is distinct from executable MCP registration;
	// this read-only check reports only the user-global Codex layer it owns.
	results = append(results, check.CheckCodexHost()...)
	// Codex rollouts on this host with no archive in the vault. It needs the
	// vault root, resolved the same way the Surface row below resolves it; an
	// unresolvable vault yields "" and the check degrades to Skip on its own
	// terms, exactly as the producer-registry wrapper does.
	//
	// 🔴 This call is NOT optional bookkeeping. `vp check --check NAME`
	// dispatches check.Producers while a bare `vp check` calls these functions
	// directly, so a producer added to the registry alone is reachable over MCP
	// and silent on the surface a human reads — which is where this row's Fail
	// status is the gate. TestCheckFullSuiteEmitsEveryProducerRow caught
	// exactly that omission on the first full run of this unit.
	codexOrphansVault := ""
	if vaultPath, _, perr := storage.ResolveVaultPath(cwd); perr == nil {
		codexOrphansVault = vaultPath
	}
	results = append(results, check.CheckCodexOrphans(codexOrphansVault)...)

	// --- User-global slash surfaces (advisory — vp mcp install emit). ---
	results = append(results, check.CheckHostSurfaces()...)

	// --- Stale MCP server image (advisory — make install is not enough). ---
	results = append(results, check.CheckStaleMCP())

	// --- Release version vs MCPSurfaceVersion (advisory here; the real gate
	// is the release.yml CI guard on the pushed tag). ---
	results = append(results, check.CheckReleaseVersion())

	// --- Surface compatibility — last check, mirroring the runtime gate so
	// the binary-vs-vault verdict reads as the closing line of the report. ---
	//
	// A REJECTED config does not degrade to "": CheckSurface("") reports "no
	// vault configured", and that is the unconfigured-machine reading this
	// conversion exists to stop — printed here as the report's CLOSING LINE,
	// where it would be the last thing an operator sees after Config already
	// Failed for the real reason.
	if _, _, perr := storage.ResolveVaultPath(cwd); errors.Is(perr, storage.ErrVaultBindingRejected) {
		results = append(results, check.Result{
			Name: "Surface", Status: check.Skip,
			Summary: "not evaluated — vault path rejected (see Config above)",
		})
		return results
	}
	surfaceVault := ""
	if vaultPath, _, perr := storage.ResolveVaultPath(cwd); perr == nil {
		surfaceVault = vaultPath
	}
	results = append(results, check.CheckSurface(surfaceVault))

	return results
}

// binaryInfo assembles the JSON binary-metadata block: this binary's MCP
// surface version, the count of registered MCP tools, and the build commit.
func binaryInfo(info cli.BuildInfo) check.JSONBinaryInfo {
	return check.JSONBinaryInfo{
		Surface: surface.MCPSurfaceVersion,
		Tools:   registeredToolCount(),
		Commit:  info.Commit,
	}
}

// registeredToolCount counts the MCP tools this binary exposes. It registers
// the full tool set against a throwaway registry — a nil embedder is harmless
// because tool constructors only stash the engine, never call it at
// registration — so the count is deterministic and needs no real vault,
// embedder, or model download.
func registeredToolCount() int {
	v := storage.NewVault("")
	srv := mcpkg.NewServer(v)
	eng := search.NewEngine(nil, v, storage.Config{})
	tools.RegisterAll(srv.Registry(), vpctx.NewResolver(""), v, eng)
	return len(srv.Registry().List())
}
