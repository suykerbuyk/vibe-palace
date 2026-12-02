// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// `vp vault register <path> --adopt-id` (task vault-register-adopt-id, R3b).
//
// It is the ONE mode of `vault register` that writes a vault: the identity
// backfill (storage.BackfillVaultIdentity) with the id taken from the host
// registry's cache. Everything in this file that can reach a vault write is
// reached through runVaultAdoptID alone, and internal/sourceaudit pins that
// (conditionalGates): plain register must stay a host-config writer.
//
// The surface gate is the same pair `vault id` has. cli.Command's
// MutatesVaultWhenFlag makes the pre-run hook fail-stop the CONFIGURED vault
// for an invocation carrying --adopt-id; runVaultAdoptID, as its first act,
// fail-stops the NAMED vault (vaultRootFor's --vault arm), so a direct call of it
// is gated too.

// runVaultAdoptIDFlags validates the flags of an --adopt-id invocation and runs it.
func runVaultAdoptIDFlags(fv *cli.FlagValues, out, errOut io.Writer) int {
	for _, f := range []string{"--label", "--relocate"} {
		if fv.Get(f) != "" {
			fmt.Fprintf(errOut, "vp vault register: --adopt-id cannot be combined with %s\n", f)
			return cli.ExitUser
		}
	}
	for _, f := range []string{"--default", "--mirror"} {
		if fv.Bool(f) {
			fmt.Fprintf(errOut, "vp vault register: --adopt-id cannot be combined with %s\n", f)
			return cli.ExitUser
		}
	}
	dryRun := fv.Bool("--dry-run")
	if !dryRun && fv.Get("--expect") == "" {
		fmt.Fprintln(errOut, "vp vault register: a real --adopt-id requires --expect <digest>: run it with --dry-run, read the plan, then pass its digest")
		return cli.ExitUser
	}
	if dryRun && fv.Get("--expect") != "" {
		fmt.Fprintln(errOut, "vp vault register: --dry-run and --expect are different steps; pass one")
		return cli.ExitUser
	}
	return runVaultAdoptID(fv.Args()[0], fv.Get("--name"), fv.Get("--expect"), dryRun, fv.Bool("--json"), out, errOut)
}

// runVaultAdoptID re-adopts the registry's cached id into the vault at rawPath.
func runVaultAdoptID(rawPath, name, expect string, dryRun, asJSON bool, out, errOut io.Writer) int {
	root, err := expandAndAbsPath(rawPath)
	if err == nil {
		err = refuseUnlessOwnGitRepo(root)
	}
	if err != nil {
		fmt.Fprintf(errOut, "vp vault register: %v\n", err)
		return cli.ExitUser
	}
	// The named vault's surface fail-stop, before anything is read or written.
	if code := enforceSurfaceOnRoot(root); code != cli.ExitOK {
		return code
	}
	if err := storage.RefuseIfGitDisabled(root, "adopt the vault id"); err != nil {
		fmt.Fprintf(errOut, "vp vault register: %v\n", err)
		return cli.ExitUser
	}

	req, rerr := storage.ResolveVaultAdopt(root, storage.VaultIdentityRequest{Name: name, Expect: expect, DryRun: dryRun})
	if rerr != nil {
		// The registry side refuses before there is a plan: a dry run reports it as
		// the plan's refusal, a real run as the error.
		if dryRun {
			plan := &storage.VaultIdentityPlan{Path: root, Refusals: []string{rerr.Error()}}
			if asJSON {
				_ = printVaultJSON(plan)
			} else {
				printVaultIDPlan(plan)
			}
			return cli.ExitUser
		}
		fmt.Fprintf(errOut, "vp vault register: %v\n", rerr)
		return cli.ExitUser
	}

	if dryRun {
		plan, err := storage.PlanVaultIdentity(root, req)
		if err != nil {
			fmt.Fprintf(errOut, "vp vault register: %v\n", err)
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
		fmt.Fprintf(out, "adopted: id %s, name %s\ncommit %s\n", res.ID, req.Name, res.Commit)
		if res.Plan != nil && len(res.Plan.Remotes) > 0 {
			fmt.Fprintf(out, "published to: %s\n", strings.Join(res.Plan.Remotes, ", "))
		} else {
			fmt.Fprintln(out, "no remote configured: the commit is local only")
		}
		fmt.Fprintln(out, "The host config was not changed. Reload your AI host: a running MCP server refused this vault at startup.")
		if len(res.Undo) > 0 {
			fmt.Fprintln(out, "To undo:")
			for _, l := range res.Undo {
				fmt.Fprintln(out, "  "+l)
			}
		}
	}
	if err != nil {
		fmt.Fprintf(errOut, "vp vault register: %v\n", err)
		if res != nil && res.Plan != nil && len(res.Plan.Refusals) > 0 {
			return cli.ExitUser
		}
		var pend *storage.LifecyclePendingError
		if errors.As(err, &pend) {
			return cli.ExitUser
		}
		return cli.ExitSystem
	}
	return cli.ExitOK
}
