// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/check"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/onboard"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/reconcile"
	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

var initFlags = []cli.FlagDef{
	{Name: "--name", Short: "-n", Arg: "NAME", Help: "Project name (default: auto-detect)"},
	{Name: "--domain", Short: "-d", Arg: "DOMAIN", Help: "Domain (e.g. work, personal, opensource)"},
	{Name: "--tags", Short: "-t", Arg: "TAGS", Help: "Comma-separated tags"},
	{Name: "--vault-path", Short: "-V", Arg: "PATH", Help: "Vault directory (default: ~/vibe-palace-vault)"},
	{Name: "--no-git", Help: "Disable git version tracking for the vault"},
	{Name: "--vault-name", Arg: "NAME", Help: "The vault's shared, permanent name (a slug). REQUIRED when init would back-fill the identity of an existing vault that has none"},
	{Name: "--dry-run", Help: "Print the whole plan, including refusals, and write nothing"},
}

func cmdInit(info cli.BuildInfo) *cli.Command {
	return &cli.Command{
		Name:        "init",
		Synopsis:    "vp init [path] [flags]",
		Description: "Initialize vibe-palace. The positional argument is the project directory (defaults to cwd); vault location is set via --vault-path. Creates global config and vault if needed, then initializes the project. It converges the host onto its vault: it back-fills a vault's identity (id and name) when the vault is already stamped surface 12 or later and --vault-name is given, registers the vault, binds the project when it is not on the default vault, and refuses before writing anything if the vault is not clean and level with its remotes. A re-run on a converged host changes nothing.",
		Flags:       initFlags,
		Examples: []cli.Example{
			{Cmd: "vp init", Comment: "Initialize global config (if needed) and project in current directory"},
			{Cmd: "vp init ~/code/myapp --name myapp --domain work"},
			{Cmd: "vp init --vault-path ~/my-vault", Comment: "Use a custom vault location"},
			{Cmd: "vp init ./myapp --vault-path ~/my-vault", Comment: "Custom project directory AND custom vault"},
			{Cmd: "vp init --no-git", Comment: "Initialize without git version tracking"},
			{Cmd: "vp init --vault-path ~/my-vault --vault-name personal --dry-run", Comment: "Show the whole plan (identity back-fill, registration, binding), writing nothing"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(initFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp init: %v\n", err)
				return cli.ExitUser
			}

			// Validate any user-supplied positional *before* any filesystem
			// writes. A nonexistent positional is almost always a user
			// confusing the positional (project dir) with --vault-path,
			// and continuing would silently create the default vault
			// under $HOME.
			if code, msg := validatePositionalProjectPath(fv.Args()); code != cli.ExitOK {
				fmt.Fprintln(os.Stderr, msg)
				return code
			}

			if vn := fv.Get("--vault-name"); vn != "" {
				if err := surface.ValidateVaultName(vn); err != nil {
					fmt.Fprintf(os.Stderr, "vp init: --vault-name: %v\n", err)
					return cli.ExitUser
				}
			}
			dry := fv.Bool("--dry-run")

			var results []check.Result

			// --- Phases P and I: preflight everything, then the vault identity ---
			// Before ANY write: the host config, the vault step, registration, binding
			// and onboarding all come after it, and an identity refusal stops init
			// here with nothing written.
			firstInstall := initFirstInstall()
			target, hasTarget := initTargetVault(fv)
			if hasTarget {
				idRows, idCode, stop := initIdentityPhase(fv, target, firstInstall, dry)
				if stop {
					results = append(results, idRows...)
					printInitStatus(os.Stdout, info.Version, results)
					return idCode
				}
				results = append(results, idRows...)
			}
			if dry {
				results = initDryRun(fv, target, hasTarget, firstInstall, results)
				printInitStatus(os.Stdout, info.Version, results)
				if anyFailed(results) {
					return cli.ExitUser
				}
				return cli.ExitOK
			}

			// --- Phase 1: Global init (config + vault directory) ---
			globalResults, globalCode := initGlobal(fv)
			results = append(results, globalResults...)
			if globalCode != cli.ExitOK {
				// Global init failed; agent wiring is meaningless without
				// a working install, so surface a single skip row and bail.
				results = append(results, check.Result{
					Name:    "Agent wiring",
					Status:  check.Skip,
					Summary: "skipped — global init failed",
				})
				results = append(results, restartRows(results)...)
				printInitStatus(os.Stdout, info.Version, results)
				return globalCode
			}

			// --- Phases 2-6: project onboarding ---
			// One call, not five: internal/onboard owns the step table, the
			// order, the prerequisites and — the reason it exists — which
			// SURFACE each step writes, so a non-CLI caller can be denied a
			// step out loud instead of quietly doing less.
			req, projectResults, projectCode, proceed := initProject(fv)
			results = append(results, projectResults...)
			if !proceed {
				printInitStatus(os.Stdout, info.Version, results)
				return projectCode
			}

			// The checkout's own identity marker, BEFORE anything resolves a vault.
			// The marker walk goes upward, so without it the resolver reads an
			// ancestor's marker, name and override, and a slug this host binds is
			// not yet visible: the answer then differs from the one every later
			// command gets.
			if err := ensureIdentityMarker(&req); err != nil {
				results = append(results, check.Result{Name: "Project config", Status: check.Fail, Summary: "write identity marker: " + err.Error()})
				printInitStatus(os.Stdout, info.Version, results)
				return cli.ExitSystem
			}

			// Durable per-project vault binding (existing-host --vault-path), BEFORE
			// onboarding scaffolds. It must precede the scaffold: onboarding writes
			// the project INTO the vault it resolves, and BindProjectVaults' BindNew
			// mode refuses a project the default vault already holds — so binding
			// afterwards would be refused on the copy onboarding just created there.
			// The marker written above lets the bind prove the checkout resolves to
			// the slug, so onboarding below scaffolds into the bound vault.
			// A bind Fail is a direct non-zero exit here (not exitWorthyFailure,
			// which only sees onboard.Result.Outcomes), and nothing is scaffolded.
			if bindRows, owed, ok := maybeBindProjectVault(fv, req); owed {
				results = append(results, bindRows...)
				if !ok {
					printInitStatus(os.Stdout, info.Version, results)
					return cli.ExitUser
				}
			} else if ovRows, ok := maybeWriteLocalOverride(fv, req); !ok {
				// U5: --vault-path for a tier-1 case (fresh-host, no-git, untracked,
				// nested, same-as-default) writes the override to the gitignored
				// .vibe-palace/local.toml, beside the marker and BEFORE the resolution
				// below, so tier-1 resolves into it. A write failure is a non-zero exit.
				results = append(results, ovRows...)
				printInitStatus(os.Stdout, info.Version, results)
				return cli.ExitSystem
			} else {
				results = append(results, ovRows...)
			}

			// Resolve the project vault ONCE, here: after the marker, bind and
			// override writes above (each changes the answer) and before project
			// scaffolding and its commit. Onboarding opens the same resolution,
			// so the vault named is the vault written. The guarantee is exactly
			// that: not "before any vault write" (initGlobal creates and commits
			// a new --vault-path vault first, by design).
			pv := newProjectVault(req.ProjectDir)
			req.OpenVault = pv.Open
			initVaultReport(pv.Line())
			results = append(results, pv.Row())

			res, err := onboard.Run(context.Background(), req, onboard.ScopeCLI)
			if err != nil {
				// An accounting failure, never a step failure. It means a step
				// fell through every branch and produced no row at all, which
				// is the one outcome a status table cannot show.
				results = append(results, check.Result{
					Name: "Onboarding", Status: check.Fail, Summary: err.Error(),
				})
				printInitStatus(os.Stdout, info.Version, results)
				return cli.ExitSystem
			}
			results = append(results, onboard.Rows(res)...)
			if exitWorthyFailure(res) != "" || anyFailed(globalResults) {
				projectCode = cli.ExitSystem
			}
			results = append(results, restartRows(results)...)

			printInitStatus(os.Stdout, info.Version, results)
			return projectCode
		},
	}
}

// validatePositionalProjectPath checks that a user-supplied positional
// argument to `vp init` points at an existing directory. It returns
// (ExitOK, "") when the arg is absent or the path exists. A nonexistent
// path returns ExitUser with a hint pointing the user at --vault-path —
// this is the single most common source of confusion (user types the
// vault path as the positional instead of via the flag). Other stat
// errors (EACCES, symlink loops) return ExitSystem with the raw error,
// no hint.
func validatePositionalProjectPath(args []string) (int, string) {
	if len(args) == 0 {
		return cli.ExitOK, ""
	}
	path := args[0]
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return cli.ExitUser, fmt.Sprintf(
				"vp init: path %q does not exist — did you mean --vault-path? (the positional argument is the project directory; --vault-path sets the vault location)",
				path,
			)
		}
		return cli.ExitSystem, fmt.Sprintf("vp init: %v", err)
	}
	return cli.ExitOK, ""
}

// initGlobal creates the global config and vault directory if they don't
// exist, returning a result row for each logical step plus an exit code.
// Delegates the underlying writes to the GlobalConfig and Vault reconcilers.
//
// It owns exactly those two things. It never reads, writes, prunes or reports
// on <vault>/Templates/: that tree is override-only (ADR-008) and belongs to
// `vp config sync`, which reconciles it, and to `vp commands reset` /
// `vp skills reset`, which remove a named override (keeping a backup) on the
// operator's request — the upgrade commands only report one. A first install
// onto a vault that already holds overrides therefore cannot fail on them, and
// the CLI matches the MCP vp_init tool, which never had a Templates pass.
func initGlobal(fv *cli.FlagValues) ([]check.Result, int) {
	var results []check.Result

	configPath, err := storage.VaultConfigFilePath()
	if err != nil {
		results = append(results, check.Result{
			Name: "Global config", Status: check.Fail, Summary: err.Error(),
		})
		results = append(results, check.Result{Name: "Vault", Status: check.Skip, Summary: "skipped — global config error"})
		return results, cli.ExitSystem
	}

	// When the global config already exists, treat it as authoritative and
	// create no vault. The Vault row reports only what this run computed: the
	// host default vault the config resolves to, or that none is set
	// (existingConfigVaultRow); the Project vault row later states the vault
	// this project actually resolves to.
	//
	// One exception: an explicit --vault-path naming a directory that does not
	// exist yet. That is the operator asking for a new vault, so it gets the
	// same vault the first-install path creates (initVault), not an error and
	// not a bare directory. Only the explicit flag triggers this. A CONFIGURED
	// vault_path that has gone missing may be a deleted or unmounted vault,
	// and init does not recreate an empty one in its place.
	if _, err := os.Stat(configPath); err == nil {
		results = append(results, check.Result{
			Name: "Global config", Status: check.Info,
			Summary: configPath + " (already exists, skipped)",
		})
		newVault, nerr := requestedNewVault(fv.Get("--vault-path"))
		if nerr != nil {
			results = append(results, check.Result{Name: "Vault", Status: check.Fail, Summary: "resolve --vault-path: " + nerr.Error()})
			return results, cli.ExitUser
		}
		if newVault == "" {
			// Report only what was computed here (init_vault_report.go). The old
			// row said "already configured" and checked nothing: it meant "I am
			// not creating a vault", and was printed on a host with no vault_path.
			results = append(results, existingConfigVaultRow(fv))
			if r, ok := noGitInertRow(fv); ok {
				results = append(results, r)
			}
			// The vault this project uses is registered: the one an explicit
			// --vault-path names, else the one the project resolves to (task
			// vp-init-converges-vault-identity-and-registration). The tier-2 bind
			// that follows registers in its own write, so it is skipped here.
			if _, tier2 := tier2BindApplies(fv); !tier2 {
				if x, ok := initTargetVault(fv); ok {
					var regCode int
					results, regCode = registerInitVault(x, results)
					return results, regCode
				}
			}
			return results, cli.ExitOK
		}
		cwd, err := os.Getwd()
		if err != nil {
			results = append(results, check.Result{Name: "Vault", Status: check.Fail, Summary: err.Error()})
			return results, cli.ExitSystem
		}
		gitEnabled, gitNote, gerr := existingInstallGitChoice(newVault, !fv.Bool("--no-git"))
		if gerr != nil {
			results = append(results, check.Result{Name: "Vault", Status: check.Fail, Summary: gerr.Error()})
			return results, cli.ExitSystem
		}
		// A no-git target is NOT a tier-2 bind: it keeps the existing tier-1
		// cwd-marker path (ADR-012 tier-1-for-untracked), so initGlobal still
		// scaffolds the (un-versioned) vault here and onboarding binds the project
		// via the marker's vault_path. The tier-2 git-vault bind — and its
		// git-vault requirement — lives in maybeBindProjectVault, which only
		// engages a standalone stamped git vault differing from the default.
		vaultResults, code := initVault(cwd, newVault, gitEnabled, fv.Get("--vault-name"))
		if gitNote != "" && len(vaultResults) > 0 {
			vaultResults[0].Details = append(vaultResults[0].Details, gitNote)
		}
		// A tier-2 bind registers the vault itself, in the same write as the binding
		// (maybeBindProjectVault); every other case registers here.
		if _, tier2 := tier2BindApplies(fv); !tier2 {
			var regCode int
			vaultResults, regCode = registerInitVault(newVault, vaultResults)
			code = max(code, regCode)
		}
		return append(results, vaultResults...), code
	}

	// Resolved exactly as initProject resolves it: expanded and absolute. A
	// relative --vault-path used to be recorded verbatim in the global config
	// (so it meant a different vault from every other cwd), and the Vault
	// reconciler's locked .gitignore top-up refuses a relative root outright —
	// vaultlock anchors its lock files at an absolute vault root.
	vaultPath := fv.Get("--vault-path")
	if vaultPath != "" {
		abs, aerr := expandAndAbsPath(vaultPath)
		if aerr != nil {
			results = append(results, check.Result{
				Name: "Global config", Status: check.Fail, Summary: "resolve --vault-path: " + aerr.Error(),
			})
			return results, cli.ExitUser
		}
		vaultPath = abs
	} else {
		home, herr := os.UserHomeDir()
		if herr != nil {
			results = append(results, check.Result{
				Name: "Global config", Status: check.Fail, Summary: herr.Error(),
			})
			return results, cli.ExitSystem
		}
		vaultPath = filepath.Join(home, "vibe-palace-vault")
	}
	gitEnabled := !fv.Bool("--no-git")

	cwd, err := os.Getwd()
	if err != nil {
		results = append(results, check.Result{Name: "Global config", Status: check.Fail, Summary: err.Error()})
		return results, cli.ExitSystem
	}

	ctx := context.Background()

	// --- GlobalConfig reconciler ---
	gc := reconcile.NewGlobalConfig(cwd, reconcile.GlobalSeed{
		VaultPath: vaultPath, GitEnabled: gitEnabled,
	}.WithCreate())
	gcPlan, err := gc.Plan(ctx)
	if err != nil {
		results = append(results, check.Result{Name: "Global config", Status: check.Fail, Summary: err.Error()})
		return results, cli.ExitSystem
	}
	if rep, err := gc.Apply(ctx, gcPlan); err != nil || len(rep.Errors) > 0 {
		msg := errOrFirst(err, rep.Errors)
		results = append(results, check.Result{Name: "Global config", Status: check.Fail, Summary: msg})
		return results, cli.ExitSystem
	}
	results = append(results, check.Result{Name: "Global config", Status: check.Pass, Summary: configPath})

	// --- Vault reconciler ---
	vaultResults, code := initVault(cwd, vaultPath, gitEnabled, fv.Get("--vault-name"))
	// The vault this install uses is registered (it is the default on a first
	// install), whether --vault-path named it or it is the default location.
	{
		var regCode int
		vaultResults, regCode = registerInitVault(vaultPath, vaultResults)
		code = max(code, regCode)
	}
	return append(results, vaultResults...), code
}

// registerInitVault registers the vault `vp init --vault-path` just created or
// found, in ONE write of the global config through the shared registry splice
// (ADR-018 Decision 7). The vault, and so its id, exists only after initVault, and
// the config already exists by then, so this is a second write after the config's
// creation: a crash between them leaves a valid config with no [vaults], which
// works as before and which `vp vault register` finishes.
//
// 🔴 THE GATE IS THE VAULT ROW, NEVER THE EXIT CODE. initVault can return ExitOK
// with a [FAIL] Vault row (a failed commit, commitVaultInit), and a vault whose
// init did not finish is not one to record. It registers only when the Vault row
// exists and is not a FAIL.
//
// A refusal (the vault holds an id another known path holds, ...) is a FAIL row
// with ExitUser. It never undoes what init already created: the vault and the
// config are valid and untouched, and the row says how to register by hand.
func registerInitVault(path string, rows []check.Result) ([]check.Result, int) {
	vaultRow := -1
	for i, r := range rows {
		if r.Name == "Vault" {
			vaultRow = i
		}
	}
	if vaultRow < 0 || rows[vaultRow].Status == check.Fail {
		return rows, cli.ExitOK
	}
	rep, err := storage.ApplyRegistryEdit(storage.RegistryEditRequest{RegistryEdit: storage.RegistryEdit{
		Op: storage.RegOpRegister, Path: path, Implicit: true}})
	if errors.Is(err, storage.ErrRegistryNotAVault) {
		// Nothing to record, not an ambiguity: init does not stamp a vault it did not
		// create, so a cloned vault may hold no manifest yet. Say so; do not fail init.
		return append(rows, check.Result{
			Name: "Vault registry", Status: check.Info,
			Summary: "not registered: " + path + " is not a usable vault yet",
			Details: []string{"once it is one (`vp vault init`, or a clone that carries .vibe-palace/vault.toml), run `vp vault register " + path + "`."},
		}), cli.ExitOK
	}
	if err != nil {
		return append(rows, check.Result{
			Name: "Vault registry", Status: check.Fail,
			Summary: err.Error(),
			Details: []string{"the vault and the global config were created and are valid; the vault is not in the registry. Register it by hand with `vp vault register " + path + "`."},
		}), cli.ExitUser
	}
	row := check.Result{Name: "Vault registry", Status: check.Pass, Summary: "registered " + rep.Label + " (" + rep.Path + ")"}
	if !rep.Changed {
		row.Status, row.Summary = check.Info, "already registered as "+rep.Label
	}
	if rep.Changed {
		row.Details = append(row.Details, rep.Lines...) // a no-op's line repeats the summary
	}
	return append(rows, row), cli.ExitOK
}

// initVault runs the Vault reconciler in init's create mode — mkdir, git init
// (when gitEnabled), the canonical .gitignore and the data-format stamp — and
// renders its one Vault row. It is the ONE vault creator `vp init` has: the
// first-install path calls it after writing the global config, and the
// existing-install path calls it for an explicit --vault-path that does not
// exist yet, so both produce the same fully formed vault.
func initVault(cwd, vaultPath string, gitEnabled bool, vaultName string) ([]check.Result, int) {
	var results []check.Result
	ctx := context.Background()

	vaultRow := check.Result{Name: "Vault", Status: check.Pass, Summary: vaultPath}

	gitWanted := gitEnabled
	gitOK := !gitWanted || storage.GitAvailable()
	if gitWanted && !gitOK {
		vaultRow.Details = append(vaultRow.Details, "git not found in PATH — vault version tracking disabled")
	}
	v := reconcile.NewVault(cwd, reconcile.VaultSeed{
		VaultPath: vaultPath, GitEnabled: gitWanted && gitOK, Name: vaultName,
	}.WithCreate())

	var (
		vPlan reconcile.Plan
		rep   reconcile.Report
		out   vaultStepOutcome
	)
	// errVaultStepFailed stops ApplyVaultInitStep before its commit: a failed
	// vault step commits nothing (the rows below say why).
	errVaultStepFailed := errors.New("the vault step failed")
	step := storage.VaultInitStep{
		Plan: func() (bool, error) {
			p, err := v.Plan(ctx)
			if err != nil {
				return false, err
			}
			vPlan = p
			return planWritesVault(p), nil
		},
		Apply: func() (bool, error) {
			r, err := v.Apply(ctx, vPlan)
			if err != nil {
				return false, fmt.Errorf("create vault: %w", err)
			}
			rep = r
			out = classifyVaultStep(vPlan, rep)
			if out.mkdirErr != "" || len(out.failures) > 0 {
				return false, errVaultStepFailed
			}
			return rep.Created+rep.Updated > 0, nil
		},
		Created: func() bool { return planCreatesVault(vPlan, vaultPath) },
	}

	created := false
	var vc storage.ScaffoldCommit
	var cerr error
	if gitWanted && gitOK {
		// The vault root lock is held from the plan through the commit for an
		// EXISTING vault (storage.ApplyVaultInitStep): the level proof runs on the
		// plan that is actually applied, under the same lock the commit uses.
		vc, cerr = storage.ApplyVaultInitStep(vaultPath, step, storage.VaultInitCommitOptions{CreatedVault: false})
		created = planCreatesVault(vPlan, vaultPath)
	} else {
		if _, perr := step.Plan(); perr != nil {
			cerr = perr
		} else if _, aerr := step.Apply(); aerr != nil {
			cerr = aerr
		}
	}
	switch {
	case storage.IsVaultInitRefusal(cerr):
		results = append(results, check.Result{Name: "Vault", Status: check.Fail, Summary: cerr.Error(),
			Details: []string{"nothing was written to the vault; fix that, then re-run `vp init`"}})
		return results, cli.ExitUser
	case errors.Is(cerr, errVaultStepFailed):
		if out.mkdirErr != "" {
			results = append(results, check.Result{Name: "Vault", Status: check.Fail, Summary: out.mkdirErr})
			return results, cli.ExitSystem
		}
		vaultRow.Status = check.Fail
		vaultRow.Details = append(vaultRow.Details, out.failures...)
		results = append(results, vaultRow)
		return results, cli.ExitSystem
	case cerr != nil && !(gitWanted && gitOK):
		results = append(results, check.Result{Name: "Vault", Status: check.Fail, Summary: cerr.Error()})
		return results, cli.ExitSystem
	}
	if len(out.failures) == 0 {
		vaultRow.Details = append(vaultRow.Details, out.notes...)
	}
	if gitWanted && gitOK {
		if out.gitInitErr != "" {
			vaultRow.Details = append(vaultRow.Details, "git init failed: "+out.gitInitErr)
		} else {
			for _, a := range vPlan.Actions {
				if a.Kind == reconcile.ActionCreate && filepath.Base(a.Target) == ".git" {
					vaultRow.Details = append(vaultRow.Details, "git repository initialized")
					break
				}
			}
		}
		vaultRow = vaultCommitRow(vaultPath, created, vc, cerr, vaultRow)
	} else if out.gitInitErr != "" {
		vaultRow.Details = append(vaultRow.Details, "git init failed: "+out.gitInitErr)
	}
	results = append(results, vaultRow)
	return results, cli.ExitOK
}

// planWritesVault reports whether the vault reconciler's plan would write
// anything (a create or an update), as opposed to a plan of no-ops.
func planWritesVault(p reconcile.Plan) bool {
	for _, a := range p.Actions {
		if a.Kind == reconcile.ActionCreate || a.Kind == reconcile.ActionUpdate {
			return true
		}
	}
	return false
}

// planCreatesVault reports whether the plan creates the vault directory itself.
func planCreatesVault(p reconcile.Plan, vaultPath string) bool {
	for _, a := range p.Actions {
		if a.Kind == reconcile.ActionCreate && a.Target == vaultPath {
			return true
		}
	}
	return false
}

// vaultCommitRow renders the outcome of the vault step's commit (made by
// storage.ApplyVaultInitStep) on the Vault row. It is the former commitVaultInit,
// which committed what the vault step just wrote — the vault
// .gitignore and, on a vault this plan created, its data-format stamp —
// through storage.CommitVaultInit, and renders the outcome on the Vault row the
// way the project scaffold's commit renders on its own.
//
// A failed commit turns the row [FAIL] but does NOT stop init: the vault is on
// disk and usable, and the project steps still run. cmdInit exits non-zero for
// any [FAIL] row from this phase. git_enabled = false, an unreadable host
// config and a vault that is not its own repository are Details lines, as for
// the scaffold. Dirty files whose bytes vp cannot vouch for are left exactly as
// they are and named.
func vaultCommitRow(vaultPath string, created bool, vc storage.ScaffoldCommit, err error, row check.Result) check.Result {
	switch {
	case errors.Is(err, storage.ErrGitDisabled) || errors.Is(err, storage.ErrGitConfigUnreadable):
		row.Details = append(row.Details, "not committed: "+err.Error())
		return row
	case err != nil:
		paths := vc.Paths
		if len(paths) == 0 {
			paths = []string{".gitignore"}
			if created {
				paths = append(paths, ".vibe-palace/vault.toml")
			}
		}
		row.Status = check.Fail
		row.Details = append(row.Details,
			"the vault files this step wrote ("+strings.Join(paths, ", ")+") are on disk but their commit failed: "+err.Error(),
			"vp_vault_sync refuses while these files are uncommitted; to finish: "+
				storage.VaultInitCommitRemedy(vaultPath, paths))
		return row
	}
	if vc.Skipped != "" {
		row.Details = append(row.Details, "not committed: "+vc.Skipped)
	}
	if vc.Committed {
		sha := vc.SHA
		if len(sha) > 9 {
			sha = sha[:9]
		}
		row.Details = append(row.Details, fmt.Sprintf("committed %s to the vault, local only: %s", sha, strings.Join(vc.Paths, ", ")))
	}
	if len(vc.Kept) > 0 {
		row.Details = append(row.Details, "left uncommitted — not the bytes vp wrote, so vp does not commit them: "+
			strings.Join(vc.Kept, ", ")+"; review and commit or restore them — vp_vault_sync refuses until then")
	}
	return row
}

// requestedNewVault returns the absolute --vault-path when the flag names a
// path that does not exist, and "" when the flag is empty or the path exists
// (in any form — what is there is onboarding's to judge, not a reason to
// create). Only ENOENT means "create"; any other stat error is returned rather
// than read as absent.
func requestedNewVault(flag string) (string, error) {
	if flag == "" {
		return "", nil
	}
	abs, err := expandAndAbsPath(flag)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(abs); err == nil {
		return "", nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return abs, nil
}

// existingInstallGitChoice decides whether a vault created on an EXISTING
// install gets a git repository. The first-install path records --no-git into
// the global config it writes, so its choice and the host policy agree by
// construction. Here the host config already exists and its git_enabled is the
// operator's policy for this machine: --no-git can only narrow it, never widen
// it. The policy is read through storage.RefuseIfGitDisabled, its one reader;
// git_enabled = false yields a vault without a repository and a note saying so,
// and an unreadable policy fails closed.
func existingInstallGitChoice(vaultPath string, wanted bool) (bool, string, error) {
	if !wanted {
		return false, "", nil
	}
	err := storage.RefuseIfGitDisabled(vaultPath, "initialise the new vault's git repository")
	switch {
	case err == nil:
		return true, "", nil
	case errors.Is(err, storage.ErrGitDisabled):
		return false, "git_enabled = false in the host config — vault created without a git repository", nil
	default:
		return false, "", err
	}
}

// sameVaultRootClean reports whether two vault roots name the same tree. It
// mirrors storage.sameVaultRoot (unexported): Clean first, then EvalSymlinks
// only if that disagrees, so a symlink resolving to the same tree is not treated
// as a different vault.
func sameVaultRootClean(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		return false
	}
	return ra == rb
}

// tier2BindApplies decides whether `vp init --vault-path X` on this host should
// write a durable tier-2 [project_vaults] binding, rather than the existing
// tier-1 cwd-marker (ADR-012 tier-1-for-untracked). It engages ONLY when X is a
// standalone, stamped GIT vault that differs from the host default:
//
//   - --vault-path unset, or --no-git, or host git disabled → tier 1 (no bind).
//   - X not the top level of its own git work tree (nested, or not a repo) →
//     tier 1 (the existing nested/untracked init path is preserved).
//   - X IS the host default vault (fresh-host, where initGlobal just set the
//     default to X) → tier 1, no redundant binding.
//
// A no-default-vault host still returns apply=true for a git-vault X, so the
// bind's own pre-check refuses it with a clear message rather than silently
// writing a tier-1 marker to a host that cannot resolve a default.
func tier2BindApplies(fv *cli.FlagValues) (x string, apply bool) {
	raw := fv.Get("--vault-path")
	if strings.TrimSpace(raw) == "" {
		return "", false
	}
	abs, err := expandAndAbsPath(raw)
	if err != nil {
		return "", false
	}
	if fv.Bool("--no-git") {
		return abs, false
	}
	if en, _, gerr := existingInstallGitChoice(abs, true); gerr != nil || !en {
		return abs, false // host git disabled → tier-1 cwd marker
	}
	if state, serr := storage.InspectVaultGit(abs); serr != nil || state != storage.VaultGitOK {
		return abs, false // nested / not-a-repo → tier-1 (keeps nested-vault init)
	}
	if global, _, gerr := storage.ResolveGlobalVaultPath(); gerr == nil && sameVaultRootClean(abs, global) {
		return abs, false // X is the host default vault → no redundant binding
	}
	return abs, true
}

// maybeBindProjectVault writes the durable tier-2 [project_vaults] binding for an
// existing-host `vp init --vault-path X` when tier2BindApplies, or reports that
// none is owed (the tier-1 cwd-marker path handled it). It runs BEFORE
// onboarding scaffolds, and after ensureIdentityMarker: BindProjectVaults'
// Checkouts proof reads the checkout's own [project].name. Returns
// (rows, owed, ok).
func maybeBindProjectVault(fv *cli.FlagValues, req onboard.Request) (rows []check.Result, owed, ok bool) {
	x, apply := tier2BindApplies(fv)
	if !apply {
		return nil, false, true
	}
	fail := func(summary string) ([]check.Result, bool, bool) {
		return []check.Result{{Name: "Project binding", Status: check.Fail, Summary: summary}}, true, false
	}

	// Pre-check: X is a git repo (tier2BindApplies required VaultGitOK) but must
	// also be a vp vault — carrying the data-format stamp. A standalone git repo
	// that was never `vp vault init`ed is refused, pointing there.
	if format, ferr := surface.ReadFormat(x); ferr != nil || format != surface.RequiredDataFormat {
		return fail(x + " is a git repository but not an initialised vault (no data-format stamp); run `vp vault init " + x + "` first, then `vp config bind " + req.Slug + " --vault " + x + "`")
	}

	// Pre-check: a checkout marker that already sets vault_path and disagrees
	// with X. BindProjectVaults does not catch this — the tier1/tier2 clash is
	// only refused later by the resolver (resolve.go:124) — so a silent write
	// here would leave the project unresolvable.
	_, markerVP, merr := storage.CwdMarker(req.ProjectDir)
	if merr == nil && markerVP != "" {
		if expanded, xerr := expandAndAbsPath(markerVP); xerr == nil && !sameVaultRootClean(expanded, x) {
			return fail("the checkout's .vibe-palace.toml sets vault_path " + expanded + ", which differs from " + x +
				"; remove it (a tracked marker is identity only, ADR-012) or bind with `vp config bind " + req.Slug + " --vault " + x + "`")
		}
	}

	// Pre-check: BindProjectVaults needs a host default vault_path (it refuses
	// otherwise), so there is nothing to bind against without one.
	if _, _, gerr := storage.ResolveGlobalVaultPath(); gerr != nil {
		return fail("host has no default vault_path; `vp config bind` cannot bind until one exists: " + gerr.Error())
	}

	// Write the binding. Checkouts:[projectDir] makes verifyBind prove the bound
	// slug resolves through the marker's [project].name from the checkout.
	rep, err := storage.BindProjectVaults(storage.BindVaultsRequest{
		Slugs:     []string{req.Slug},
		VaultPath: x,
		CheckRoot: x,
		Mode:      storage.BindNew,
		Checkouts: []string{req.ProjectDir},
	})
	if err != nil {
		return fail(err.Error() + " — bind manually with `vp config bind " + req.Slug + " --vault " + x + "`")
	}
	status := check.Pass
	if rep.Change == "already bound" && len(rep.Registry) == 0 {
		status = check.Info // a re-run: nothing was written
	}
	return []check.Result{{
		Name:    "Project binding",
		Status:  status,
		Summary: "[project_vaults]." + req.Slug + " = " + rep.Vault,
	}}, true, true
}

// ensureIdentityMarker writes req.ProjectDir's identity-only marker when that
// directory has none, and records the signal the directory showed before the
// write. It looks at that directory alone, never the upward walk: an ancestor's
// marker is not this project's. An existing marker is left as it is. Only a
// marker that does not exist is created; one that cannot be examined, including
// a symlink to nothing, is an error.
func ensureIdentityMarker(req *onboard.Request) error {
	path := filepath.Join(req.ProjectDir, project.ConfigFileName)
	_, err := os.Stat(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return err // nil: the checkout already has its own marker
	}
	if _, lerr := os.Lstat(path); lerr == nil {
		return fmt.Errorf("%s is a symlink to nothing: %w", path, err)
	}
	signal := project.DetectSignal(req.ProjectDir)
	if _, err := storage.WriteCwdProjectConfig(req.ProjectDir, req.Slug, req.Domain, req.Tags, ""); err != nil {
		return err
	}
	req.SignalBeforeMarker = signal
	return nil
}

// maybeWriteLocalOverride (U5) writes the tier-1 vault override to the gitignored
// <projectDir>/.vibe-palace/local.toml for an existing/fresh-host `vp init
// --vault-path X` that is NOT a tier-2 git-vault bind — the fresh-host, no-git,
// untracked, nested and same-as-default cases the OLD code wrote into the tracked
// marker (ADR-012 tier-1-for-untracked). It is the faithful relocation of that
// write: the host path lives in a gitignored file, never the committed marker
// (R3). Co-location holds — marker and override land in the same directory — so
// the resolver honors it via ReadLocalOverrideInDir.
//
// It returns ([]check.Result, ok). ok=false carries a Fail row for a write error
// (a non-zero init exit). No --vault-path, or a tier-2 case, is a no-op (nil,true);
// the caller only reaches here on the non-tier-2 branch, and the --vault-path guard
// keeps a plain `vp init` untouched.
//
// `.vibe-palace/` is gitignored by the existing onboarding reconciler
// (storage.ReconcileProjectGitignore / CanonicalProjectGitignorePatterns); this
// does not invent a new ignore path.
func maybeWriteLocalOverride(fv *cli.FlagValues, req onboard.Request) ([]check.Result, bool) {
	raw := fv.Get("--vault-path")
	if strings.TrimSpace(raw) == "" {
		return nil, true
	}
	if _, tier2 := tier2BindApplies(fv); tier2 {
		return nil, true // the tier-2 bind (maybeBindProjectVault) owns this case
	}
	x, err := expandAndAbsPath(raw)
	if err != nil {
		// initProject already validated --vault-path, so this is belt-and-braces.
		return []check.Result{{Name: "Project binding", Status: check.Fail, Summary: "resolve --vault-path: " + err.Error()}}, false
	}
	overridePath := filepath.Join(req.ProjectDir, project.LocalOverrideName)
	if err := os.MkdirAll(filepath.Dir(overridePath), 0o755); err != nil {
		return []check.Result{{Name: "Project binding", Status: check.Fail, Summary: "create .vibe-palace dir: " + err.Error()}}, false
	}
	body := "# Host-local vault override for this checkout (ADR-012 Option (b)).\n" +
		"# A path is a fact about one host, so this file is gitignored and never committed;\n" +
		"# the tracked .vibe-palace.toml stays identity-only. Managed by `vp init`.\n" +
		fmt.Sprintf("vault_path = %q\n", x)
	if cur, rerr := os.ReadFile(overridePath); rerr == nil && string(cur) == body {
		// A re-run: the file already says exactly this, so it is not rewritten.
		return []check.Result{{
			Name:    "Project binding",
			Status:  check.Info,
			Summary: "tier-1 override " + project.LocalOverrideName + " = " + x + " (already set)",
		}}, true
	}
	if err := os.WriteFile(overridePath, []byte(body), 0o644); err != nil {
		return []check.Result{{Name: "Project binding", Status: check.Fail, Summary: "write " + project.LocalOverrideName + ": " + err.Error()}}, false
	}
	return []check.Result{{
		Name:    "Project binding",
		Status:  check.Pass,
		Summary: "tier-1 override " + project.LocalOverrideName + " = " + x,
	}}, true
}

// vaultStepOutcome is initGlobal's reading of the Vault reconciler's Plan and
// Report.
type vaultStepOutcome struct {
	mkdirErr   string   // the vault directory itself could not be created
	gitInitErr string   // advisory: rendered as a Details line under [pass]
	failures   []string // the step failed: [FAIL] Vault and ExitSystem
	notes      []string // work that happened, for the row's Details
}

// classifyVaultStep triages the Vault step by error IDENTITY, never by message
// text. Tolerating a failure is the exception and has to be named: a
// reconcile.VaultApplyError for the git repository (a Details line under
// [pass], as it has always been) or for the data-format stamp (logged — a
// stamp hiccup must not abort vault init). Everything else fails the step: a
// .gitignore that could not be created or topped up, and any error this
// function does not recognise, however it is worded. The old triage matched
// message prefixes, so rewording "top up .gitignore" in another package would
// have silently turned a failed vault write into a log line under [pass].
//
// A .gitignore failure is a FAILED step, not hygiene: the canonical lines keep
// host-local .bak/.new sidecars, .vp-locks/ and palace/.local/ out of the vault
// repo, and every other host inherits whatever this one commits (operator
// ruling, 2581f4b: a failed vault-side step exits non-zero). It used to exit 2
// anyway, one step later, when the Templates pass re-ran the same write — that
// pass is gone, so the Vault step has to say it.
//
// A Skip in init's seeded plan is a failure too: in that mode the reconciler
// plans a Skip only for something it cannot act on — an unreadable .gitignore,
// or a vault path that is not a directory.
func classifyVaultStep(p reconcile.Plan, rep reconcile.Report) vaultStepOutcome {
	var out vaultStepOutcome
	for _, a := range p.Actions {
		if a.Kind == reconcile.ActionSkip {
			out.failures = append(out.failures, a.Summary)
		}
	}
	for _, e := range rep.Errors {
		var ve *reconcile.VaultApplyError
		if !errors.As(e, &ve) {
			out.failures = append(out.failures, e.Error())
			continue
		}
		switch ve.Artifact {
		case reconcile.VaultArtifactGit:
			out.gitInitErr = e.Error()
		case reconcile.VaultArtifactFormatStamp:
			slog.Error("vault reconciler error", "err", e)
		case reconcile.VaultArtifactDir:
			if out.mkdirErr == "" {
				out.mkdirErr = e.Error()
			}
		default:
			out.failures = append(out.failures, e.Error())
		}
	}
	out.notes = rep.Notes
	return out
}

// anyFailed reports whether any row is [FAIL]. Global init returns ExitOK over
// one failure it does not stop for — the vault's own commit (commitVaultInit) —
// and this is what still makes that run exit non-zero.
func anyFailed(rows []check.Result) bool {
	for _, r := range rows {
		if r.Status == check.Fail {
			return true
		}
	}
	return false
}

// errOrFirst returns err.Error() if err is non-nil, else the first error
// from errs. Used to surface a single message from a reconciler Apply
// result that may report failures via either return value.
func errOrFirst(err error, errs []error) string {
	if err != nil {
		return err.Error()
	}
	if len(errs) > 0 {
		return errs[0].Error()
	}
	return ""
}

// initProject resolves the project directory, applies the ONE gate that decides
// whether onboarding may run there at all, resolves identity, and builds the
// onboard.Request the step table is driven with.
//
// It performs NO writes of its own: cwd-project and project-scaffold are
// steps in internal/onboard, alongside the five wiring steps that used to be
// phases 2-6 below.
//
// # There used to be a SECOND gate here, and deleting it is the point
//
// `vp init` returned early the moment <dir>/.vibe-palace.toml existed, on the
// premise that a project carrying a marker is a project that has been
// onboarded. That premise was false for every project the MCP vp_init tool
// touched: it wrote a two-line marker and two task directories and nothing
// else, and the marker it wrote then told `vp init` there was nothing left to
// do. A CLI run against such a project was a permanent no-op, so the vault's
// commands/skills scaffold could never appear.
//
// The DetectSignal gate below is a different gate and stays. It answers "is
// this a project directory at all", which is a question about the directory,
// not a claim about work already done.
//
// Returns the request, the rows produced before onboarding starts, an exit
// code, and whether onboarding should run at all.
func initProject(fv *cli.FlagValues) (onboard.Request, []check.Result, int, bool) {
	var results []check.Result

	dir := "."
	if positional := fv.Args(); len(positional) > 0 {
		dir = positional[0]
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		results = append(results, check.Result{Name: "Project config", Status: check.Fail, Summary: err.Error()})
		return onboard.Request{}, results, cli.ExitSystem, false
	}

	// The vault opener (req.OpenVault) is installed by the caller, after the
	// bind / override writes: see newProjectVault. It walks up from the PROJECT
	// directory (req.ProjectDir), not the process cwd — see the comment on the
	// shim step in internal/onboard/steps.go.

	signal := project.DetectSignal(dir)
	if signal == project.SignalNone {
		results = append(results, check.Result{
			Name:    "Project config",
			Status:  check.Skip,
			Summary: "not a project directory (no .git, .vibe-palace.toml, or known manifest)",
		})
		return onboard.Request{}, results, cli.ExitOK, false
	}

	name := fv.Get("--name")
	if name == "" {
		name, _ = project.DetectProject(dir)
	}
	if name == "" {
		name = filepath.Base(dir)
	}
	if err := slug.ValidateCreatable(name); err != nil {
		results = append(results, check.Result{
			Name:    "Project config",
			Status:  check.Fail,
			Summary: fmt.Sprintf("invalid project name %q: %v", name, err),
		})
		return onboard.Request{}, results, cli.ExitUser, false
	}

	// R3 (ADR-012 Option (b) / U4): vp init NEVER writes vault_path into the
	// tracked .vibe-palace.toml. A committed marker is identity only, and the U4
	// resolver refuses a tracked marker that carries vault_path — so writing it
	// here would brick the checkout the operator just made on its first commit.
	// --vault-path is still validated and still drives the host default (fresh
	// host) and the tier-2 git-vault bind (maybeBindProjectVault). The gitignored
	// .vibe-palace/local.toml override writer for the remaining tier-1 cases is U5;
	// until it lands, vaultPathOverride stays "" (identity-only marker).
	var vaultPathOverride string
	if vp := fv.Get("--vault-path"); vp != "" {
		// expandAndAbsPath stays CLI-side: --vault-path is a flag, and four
		// other cmd/vp callers use it. Kept for its validation side effect.
		if _, err := expandAndAbsPath(vp); err != nil {
			results = append(results, check.Result{
				Name:    "Project config",
				Status:  check.Fail,
				Summary: "resolve --vault-path: " + err.Error(),
			})
			return onboard.Request{}, results, cli.ExitUser, false
		}
	}

	var tagsList []string
	if t := fv.Get("--tags"); t != "" {
		for tag := range strings.SplitSeq(t, ",") {
			if trimmed := strings.TrimSpace(tag); trimmed != "" {
				tagsList = append(tagsList, trimmed)
			}
		}
	}

	return onboard.Request{
		Slug:              name,
		ProjectDir:        dir,
		Domain:            fv.Get("--domain"),
		Tags:              tagsList,
		VaultPathOverride: vaultPathOverride,
	}, results, cli.ExitOK, true
}

// exitWorthyFailure names the first failed step that must make `vp init` exit
// non-zero, or "" when the run is clean enough to report success.
//
// Two classes qualify, and the boundary is deliberate (operator ruling,
// 2026-09-10):
//
//   - cwd-project, because the project marker is what `vp init` fundamentally
//     exists to write, and this has always been the exit code's meaning.
//   - any SideVault step, because a failed project-scaffold means the vault
//     was NOT written — and before this change that failure
//     rendered as a Details line under a [pass] row, so nothing surfaced it at
//     all. Promoting it to a [FAIL] row while still exiting 0 would leave the
//     table saying FAIL, the summary counting a FAIL, and `vp init && ...`
//     seeing success.
//
// Working-tree and host-global steps stay ADVISORY. A missing ~/.claude or an
// unwritable AGENTS.md is a row the operator should read, not a reason to break
// a build that only needed the vault side to land.
func exitWorthyFailure(res onboard.Result) string {
	side := make(map[string]onboard.Side, len(onboard.Steps()))
	for _, st := range onboard.Steps() {
		side[st.Name] = st.Side
	}
	for _, oc := range res.Outcomes {
		if oc.Status != check.Fail {
			continue
		}
		if oc.Step == "cwd-project" || side[oc.Step] == onboard.SideVault {
			return oc.Step
		}
	}
	return ""
}

// printInitStatus renders the end-of-run status table. Mirrors check.Print's
// vocabulary but carries the init-specific header and summary line.
func printInitStatus(w *os.File, version string, results []check.Result) {
	fmt.Fprintf(w, "\nvp init — vibe-palace %s\n\n", version)
	check.PrintRows(w, results)

	var pass, fail, skip, info int
	for _, r := range results {
		switch r.Status {
		case check.Pass:
			pass++
		case check.Fail:
			fail++
		case check.Skip:
			skip++
		case check.Info:
			info++
		}
	}
	fmt.Fprintln(w)
	parts := []string{}
	ok := pass + info
	if ok > 0 {
		parts = append(parts, fmt.Sprintf("%d ok", ok))
	}
	if skip > 0 {
		parts = append(parts, fmt.Sprintf("%d skip", skip))
	}
	if fail > 0 {
		parts = append(parts, fmt.Sprintf("%d FAIL", fail))
	}
	fmt.Fprintf(w, "Summary: %s. Re-run `vp init` anytime — it is idempotent.\n", strings.Join(parts, ", "))
}

// expandAndAbsPath expands a leading tilde and resolves to an absolute path.
func expandAndAbsPath(p string) (string, error) {
	if len(p) > 0 && p[0] == '~' {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			p = home
		} else if len(p) > 1 && p[1] == '/' {
			p = filepath.Join(home, p[2:])
		}
	}
	return filepath.Abs(p)
}
