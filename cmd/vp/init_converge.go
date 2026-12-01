// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/check"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/onboard"
	"github.com/suykerbuyk/vibe-palace/internal/reconcile"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// `vp init` converges a host onto its vault: preflight everything read-only,
// then write (identity, config, vault, registration, binding, onboarding). This
// file holds the identity phase, the target-vault resolution, the restart notice
// and --dry-run. The vault identity itself is R1's (storage.BackfillVaultIdentity),
// registration is R3's and binding is BindProjectVaults: nothing here writes a
// vault or the host config on its own.

// staleMCPCheck is the stale-`vp mcp` probe; a test replaces it.
var staleMCPCheck = check.CheckStaleMCP

// initFirstInstall reports whether the host config does not exist yet.
func initFirstInstall() bool {
	cfg, err := storage.VaultConfigFilePath()
	if err != nil {
		return false
	}
	_, serr := os.Stat(cfg)
	return os.IsNotExist(serr)
}

// initTargetVault is the ONE vault `vp init` converges: --vault-path when given;
// on a first install with none, the default ~/vibe-palace-vault; otherwise the
// vault this project already resolves to through the existing resolver
// (storage.ResolveVaultBinding: its local override, its [project_vaults]
// binding, else the host default). ok is false when none can be named.
func initTargetVault(fv *cli.FlagValues) (path string, ok bool) {
	if raw := fv.Get("--vault-path"); raw != "" {
		abs, err := expandAndAbsPath(raw)
		return abs, err == nil
	}
	if initFirstInstall() {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		return filepath.Join(home, "vibe-palace-vault"), true
	}
	dir := "."
	if pos := fv.Args(); len(pos) > 0 {
		dir = pos[0]
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	res, err := storage.ResolveVaultBinding(dir)
	if err != nil || res.Path == "" {
		return "", false
	}
	return res.Path, true
}

// predictsVaultWrite is the PREFLIGHT's advisory guess whether `initVault` would
// write the (existing) vault at path. It authorises nothing: the write-time proof
// is re-derived under the vault lock (storage.ApplyVaultInitStep).
func predictsVaultWrite(path string, gitEnabled bool) bool {
	cwd, err := os.Getwd()
	if err != nil {
		return false
	}
	p, err := reconcile.NewVault(cwd, reconcile.VaultSeed{VaultPath: path, GitEnabled: gitEnabled}.WithCreate()).Plan(context.Background())
	return err == nil && planWritesVault(p)
}

// identityRow renders a preflight as one status row.
func identityRow(pre *storage.IdentityPreflight) check.Result {
	r := check.Result{Name: "Vault identity", Status: check.Info}
	switch pre.State {
	case storage.IdentityNoVault:
		r.Summary = pre.Path + " does not exist yet: init creates it, born with an id"
	case storage.IdentityHasID:
		r.Summary = "already has an id"
		if pre.Note != "" {
			r.Details = append(r.Details, pre.Note)
		}
	case storage.IdentityNotEligible:
		r.Summary = pre.Note
	case storage.IdentityRecover:
		r.Summary = "an earlier back-fill did not finish publishing: init completes it (the same id)"
		r.Details = append(r.Details, "pending: "+pre.MarkerRerun)
		if pre.MarkerCommit != "" {
			r.Details = append(r.Details, "commit "+pre.MarkerCommit+" to "+strings.Join(pre.Remotes, ", "))
		}
	case storage.IdentityNeedsName:
		r.Status = check.Fail
		r.Summary = fmt.Sprintf("%s has no vault id; init can back-fill it, but its shared name is permanent and is never guessed", pre.Path)
		r.Details = append(r.Details,
			"pass --vault-name NAME (a slug, for example personal or quantum) and run `vp init --vault-name NAME --dry-run` to see the plan",
			"nothing was written")
	case storage.IdentityRefused:
		r.Status = check.Fail
		r.Summary = "the vault identity cannot be back-filled"
		r.Details = append(r.Details, pre.Refusals...)
		r.Details = append(r.Details, "nothing was written")
	case storage.IdentityBackfill:
		r.Summary = fmt.Sprintf("will back-fill: name %s, surface stamp then id in one commit, published to %s",
			pre.Name, remotesText(pre.Plan.Remotes))
		r.Details = append(r.Details, fmt.Sprintf("branch %s at %s; files %s; digest %s",
			pre.Plan.Branch, pre.Plan.Head, strings.Join(pre.Plan.Files, ", "), pre.Plan.Digest))
	}
	return r
}

func remotesText(r []string) string {
	if len(r) == 0 {
		return "no remote (local commit only)"
	}
	return strings.Join(r, ", ")
}

// initIdentityPhase is steps P and I of the converge: preflight the identity and,
// when it is owed and this is not a dry run, apply it. It runs BEFORE the host
// config, the vault step, registration, binding and onboarding. stop is true when
// init must write nothing further.
func initIdentityPhase(fv *cli.FlagValues, target string, firstInstall, dry bool) (rows []check.Result, code int, stop bool) {
	name := fv.Get("--vault-name")
	pre, err := storage.PreflightVaultIdentity(target, name)
	if err != nil {
		return []check.Result{{Name: "Vault identity", Status: check.Fail, Summary: err.Error()}}, cli.ExitSystem, true
	}
	row := identityRow(pre)
	if pre.Blocked() {
		return []check.Result{row}, cli.ExitUser, true
	}
	owed := pre.State == storage.IdentityBackfill || pre.State == storage.IdentityRecover
	// Advisory early refusal of the vault step's write (first install only: that
	// is the one path that runs it on an existing vault). The proof that counts is
	// re-derived under the lock at the write.
	if firstInstall && !owed && pre.State != storage.IdentityNoVault && storage.ExistingGitVault(target) &&
		predictsVaultWrite(target, !fv.Bool("--no-git") && storage.GitAvailable()) {
		head := vaultHead(target)
		if _, _, refusals := storage.VaultLevelRefusals(target, vaultBranch(target), head); len(refusals) > 0 {
			return []check.Result{row, {Name: "Vault", Status: check.Fail,
				Summary: "init would write the vault and it is not clean, level and reachable",
				Details: append(refusals, "nothing was written")}}, cli.ExitUser, true
		}
	}
	rows = append(rows, row)
	if pre.State == storage.IdentityHasID {
		for _, n := range storage.LocalVaultNotes(target) {
			rows = append(rows, check.Result{Name: "Vault state", Status: check.Info, Summary: n})
		}
	}
	if dry || !owed {
		return rows, cli.ExitOK, false
	}
	conv, err := storage.ConvergeVaultIdentity(target, name)
	if err != nil {
		fail := check.Result{Name: "Vault identity", Status: check.Fail, Summary: err.Error()}
		fail.Details = append(fail.Details,
			"nothing else was written: no config, vault step, registration, binding or onboarding",
			"re-run `vp init` once that is fixed; an interrupted publication is completed from its marker")
		c := cli.ExitUser
		if storage.IdentityErrorIsSystem(err) {
			c = cli.ExitSystem
		}
		return []check.Result{fail}, c, true
	}
	done := check.Result{Name: "Vault identity", Status: check.Pass,
		Summary: fmt.Sprintf("id %s, commit %s, published to %s", conv.ID, conv.Commit, remotesText(conv.Remotes))}
	if conv.Redo == storage.RedoPublished {
		done.Summary = fmt.Sprintf("completed the interrupted publication: id %s, commit %s, published to %s", conv.ID, conv.Commit, remotesText(conv.Remotes))
	}
	if len(conv.Undo) > 0 {
		done.Details = append(done.Details, "To undo:")
		for _, l := range conv.Undo {
			done.Details = append(done.Details, "  "+l)
		}
	}
	rows[len(rows)-1] = done
	return rows, cli.ExitOK, false
}

func vaultHead(root string) string {
	h, _ := storage.VaultHead(root)
	return h
}

func vaultBranch(root string) string { return storage.VaultBranch(root) }

// hostStateChanged reports whether any converge row records a write to the host
// config, the vault identity or a binding. A no-op re-run records none.
func hostStateChanged(rows []check.Result) bool {
	for _, r := range rows {
		switch r.Name {
		case "Vault identity", "Vault registry", "Project binding":
			if r.Status == check.Pass {
				return true
			}
		}
	}
	return false
}

// restartRows is the notice owed after init changed what a running `vp mcp`
// resolved at startup, plus the stale-binary row when it is not a pass. Nothing
// when nothing changed. vp cannot restart an AI host and does not try.
func restartRows(rows []check.Result) []check.Result {
	if !hostStateChanged(rows) {
		return nil
	}
	out := []check.Result{{Name: "Restart AI hosts", Status: check.Info,
		Summary: "a running MCP server resolved its vault at startup and will refuse writes (StaleBindingError) until your AI host reloads it"}}
	if r := staleMCPCheck(); r.Status != check.Pass && r.Status != check.Skip {
		out = append(out, r)
	}
	return out
}

// initDryRun prints what a real run would do after the identity preflight, as
// rows: config, vault, registration and binding previews (with their refusals),
// and the onboarding steps with the paths each may write. It writes nothing.
func initDryRun(fv *cli.FlagValues, target string, hasTarget bool, firstInstall bool, pre []check.Result) []check.Result {
	rows := append([]check.Result{}, pre...)
	cfgPath, _ := storage.VaultConfigFilePath()
	if firstInstall {
		rows = append(rows, check.Result{Name: "Global config", Status: check.Info, Summary: "will create " + cfgPath})
	} else {
		rows = append(rows, check.Result{Name: "Global config", Status: check.Info, Summary: cfgPath + " already exists"})
	}
	if hasTarget {
		if _, err := os.Lstat(target); err != nil {
			rows = append(rows, check.Result{Name: "Vault", Status: check.Info, Summary: "will create " + target})
		} else {
			rows = append(rows, check.Result{Name: "Vault", Status: check.Info, Summary: target + " exists"})
		}
	}
	// Registration.
	switch {
	case !hasTarget:
	case firstInstall:
		rows = append(rows, check.Result{Name: "Vault registry", Status: check.Info,
			Summary: "will register " + target + " once the config exists"})
	default:
		rep, err := storage.ApplyRegistryEdit(storage.RegistryEditRequest{DryRun: true, RegistryEdit: storage.RegistryEdit{
			Op: storage.RegOpRegister, Path: target, Implicit: true}})
		switch {
		case errors.Is(err, storage.ErrRegistryNotAVault):
			rows = append(rows, check.Result{Name: "Vault registry", Status: check.Info,
				Summary: "will be registered once " + target + " is a usable vault"})
		case err != nil:
			rows = append(rows, check.Result{Name: "Vault registry", Status: check.Fail, Summary: "REFUSED: " + err.Error()})
		case !rep.Changed:
			rows = append(rows, check.Result{Name: "Vault registry", Status: check.Info, Summary: "already registered as " + rep.Label})
		default:
			rows = append(rows, check.Result{Name: "Vault registry", Status: check.Info, Summary: "will register " + target,
				Details: rep.Lines})
		}
	}
	// Binding.
	if x, apply := tier2BindApplies(fv); apply && !firstInstall {
		req, rows2, _, proceed := initProject(fv)
		rows = append(rows, rows2...)
		if proceed {
			breq := storage.BindVaultsRequest{Slugs: []string{req.Slug}, VaultPath: x, CheckRoot: x, Mode: storage.BindNew, DryRun: true}
			if mp, _, merr := storage.CwdMarker(req.ProjectDir); merr == nil && mp != "" {
				breq.Checkouts = []string{req.ProjectDir}
			}
			rep, err := storage.BindProjectVaults(breq)
			if err != nil {
				rows = append(rows, check.Result{Name: "Project binding", Status: check.Fail, Summary: "REFUSED: " + err.Error()})
			} else {
				rows = append(rows, check.Result{Name: "Project binding", Status: check.Info,
					Summary: "[project_vaults]." + req.Slug + " = " + rep.Vault + " (" + dryFirstLine(rep.Change) + ")",
					Details: rep.Registry})
			}
		}
	}
	// Onboarding: a path list, not a preview of effects.
	req, rows3, _, proceed := initProject(fv)
	if !proceed {
		return append(rows, rows3...)
	}
	on := check.Result{Name: "Onboarding", Status: check.Info, Summary: "will run these steps (effects not previewed)"}
	for _, sp := range onboard.PlannedPaths(req, target) {
		on.Details = append(on.Details, fmt.Sprintf("%s: may write %s", sp.Step, strings.Join(sp.Targets, ", ")))
	}
	return append(rows, on)
}

func dryFirstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}
