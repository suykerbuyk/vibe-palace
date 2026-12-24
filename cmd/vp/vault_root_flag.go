// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// vaultFlagSource is the vault_path source a root carries when --vault named it.
//
// It follows the vocabulary the resolvers already use — "cwd:<file>" and
// "global:<configpath>" (storage.ResolveVaultPath / ResolveGlobalVaultPath):
// a scope, then the thing an operator would look at to change the binding.
// For a flag that thing is the argument itself. Those two are inline literals
// at their only producer; this is a constant at its only producer, here.
const vaultFlagSource = "flag:--vault"

// vaultLabelSource is the source, less the label, when the --vault value was a
// registered label.
const vaultLabelSource = vaultFlagSource + "#label:"

// fromVaultFlag reports whether --vault named the root, by path or by label.
func fromVaultFlag(source string) bool {
	return source == vaultFlagSource || strings.HasPrefix(source, vaultLabelSource)
}

// printLabelChoice says which path a label chose, for the commands that do not
// otherwise print their vault. A path the operator typed needs no echo.
func printLabelChoice(root, source string) {
	if strings.HasPrefix(source, vaultLabelSource) {
		fmt.Fprintf(os.Stderr, "vault_path = %s\nvault_path source = %s\n", root, source)
	}
}

// vaultRootFlag is the --vault flag the vault git family (pull, push, sync,
// commit, tidy, status) shares. The migrate family keeps its own definitions:
// their help text describes a migration's scan, not a git operation.
var vaultRootFlag = cli.FlagDef{
	Name: "--vault",
	Arg:  "PATH|LABEL",
	Help: "Act on the vault at PATH, or registered as LABEL (the top level of its own git repository), instead of the configured vault_path",
}

// resolveVaultRootFlag returns the root a command will operate on and the
// source that bound it: the --vault value when given (a path, tilde-expanded and
// made absolute, source vaultFlagSource; or a registered label, its entry's path,
// source vaultLabelSource+label; storage.SelectVaultByLabel says which),
// otherwise whatever fallback resolves. The
// fallback is for an OMITTED flag only: a given but blank value is refused, so
// an empty shell variable cannot send a command to the configured vault.
//
// A named root is checked against the host registry (storage.CheckVaultWrite):
// a registered mirror, a registered path holding another vault id and an
// invalid registry are refused, in every mode of a writing command, dry runs and
// reports included. readOnly skips the check, and only `vault status` and a
// bare `vault id` pass it: they are how such a vault is looked at. The fallback
// roots are checked by resolution itself.
//
// The fallback is the caller's, deliberately: the migrate family falls back to
// the cwd-aware project vault, the vault git family to the GLOBAL vault only.
// Unifying them would change one family's binding to match the other's.
func resolveVaultRootFlag(fv *cli.FlagValues, readOnly bool, fallback func() (root, source string, err error)) (root, source string, err error) {
	if !fv.IsSet("--vault") {
		return fallback()
	}
	value := fv.Get("--vault")
	if strings.TrimSpace(value) == "" {
		return "", "", fmt.Errorf("--vault is blank: name a vault, or omit the flag")
	}
	abs, byLabel, err := storage.SelectVaultByLabel(value)
	source = vaultFlagSource
	if byLabel {
		source = vaultLabelSource + value
	} else if err == nil {
		abs, err = expandAndAbsPath(value)
	}
	if err != nil {
		return "", "", fmt.Errorf("vault %s: %w", value, err)
	}
	if !readOnly {
		if err := storage.CheckVaultWrite(abs); err != nil {
			return "", "", err
		}
	}
	return abs, source, nil
}

// resolveMigrationVaultRoot returns the vault root a migration will operate on:
// the --vault value when given (tilde-expanded and made absolute), otherwise the
// configured vault.
//
// --vault exists so the repair can be rehearsed against a THROWAWAY COPY of the
// archives before it is pointed at the real ones. That rehearsal is the only way
// to prove "heading-only diff" on real data, and a command that can only ever
// address the live vault cannot be rehearsed at all.
func resolveMigrationVaultRoot(fv *cli.FlagValues) (string, error) {
	root, source, err := resolveVaultRootFlag(fv, false, func() (string, string, error) {
		vault, err := openProjectVault()
		if err != nil {
			return "", "", fmt.Errorf("open vault: %w", err)
		}
		if vault.Root == "" {
			return "", "", fmt.Errorf("no vault configured; pass --vault PATH|LABEL")
		}
		return vault.Root, "", nil
	})
	if err == nil {
		printLabelChoice(root, source)
	}
	return root, err
}

// vaultRootFor resolves the root for a vault git command (pull, push, sync,
// commit, tidy, status), prints the binding to stderr, and runs the
// git_enabled preflight. It returns cli.ExitOK with the root, or the exit code
// the command should return — every failure here is the caller's to fix.
//
// Without --vault this is exactly the old vaultRoot() binding: the GLOBAL
// vault, never a cwd override. With --vault the root must pass
// refuseUnlessOwnGitRepo first, because git walks up from any directory it is
// handed: a --vault naming a subfolder of the live vault would have tidy commit
// into the live vault — the exact outcome the flag exists to prevent.
//
// cmd is the command as registered, and whether it mutates is read from its
// MutatesVault — the flag registerAll sets with mutates() (commit, tidy) and
// preRun's surfaceGate reads — never passed separately, so the two cannot
// disagree. Each caller's constructor hands Run its own *cli.Command for this;
// a command built outside registerAll carries no mutates() and is ungated.
// surfaceGate runs EnforceFailStop in preRun, but against the CONFIGURED
// vault — it cannot see --vault. So when --vault names the root of a mutating
// command, the same fail-stop runs here against the named root, before any
// work: otherwise a copy written by a newer binary would be written by this
// older one, the exact write the gate exists to stop. Without --vault the
// configured root is the one preRun already gated, so it is not re-checked.
//
// git_enabled is still read from the HOST config whichever vault is named:
// it is host policy on whether vp runs git at all, not a property of a vault.
func vaultRootFor(cmd *cli.Command, fv *cli.FlagValues, verb string, readOnly bool) (string, int) {
	cmdName := "vp " + cmd.Name
	root, source, err := resolveVaultRootFlag(fv, readOnly, vaultRootWithSource)
	if err == nil && fromVaultFlag(source) {
		err = refuseUnlessOwnGitRepo(root)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", cmdName, err)
		return "", cli.ExitUser
	}
	fmt.Fprintf(os.Stderr, "vault_path = %s\n", root)
	fmt.Fprintf(os.Stderr, "vault_path source = %s\n", source)
	if cmd.MutatesVault && fromVaultFlag(source) {
		if code := enforceSurfaceOnRoot(root); code != cli.ExitOK {
			return "", code
		}
	}
	if err := storage.RefuseIfGitDisabled(root, verb); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", cmdName, err)
		return "", cli.ExitUser
	}
	return root, cli.ExitOK
}

// vaultRootForBinding is vaultRootFor for the vault GIT family
// (pull/push/sync/commit/tidy/status): without --vault it resolves the target
// the cwd-aware way (ADR-012 rule 6, amended 2026-10-12) via
// vaultBindingRootWithSource, so `cd`-ing into a project operates on that
// project's own vault instead of the global one. An explicit --vault still
// overrides (source flag:--vault).
//
// Two things differ from vaultRootFor, both load-bearing:
//
//   - refuseUnlessOwnGitRepo(root) runs on the RESOLVED ROOT for EVERY source,
//     not only --vault, for the mutating/transport commands. A cwd — or even a
//     global root — that resolves to a subfolder of another repository would
//     otherwise let a git op write into the wrong tree, because git walks up
//     from whatever directory it is handed. This is the one check that covers
//     `vault sync`'s nested-repo case even though sync is registered unwrapped.
//     Read-only `vault status` passes guardOwnRepo=false, so the guard is
//     skipped for a RESOLVED (cwd/binding/global) nested vault — its bounded,
//     ref-only fetch carve-out on a vault deliberately nested inside another
//     repository is the M1 decision (not the write-into-the-wrong-tree harm the
//     guard exists to stop) — see TestVaultStatusStillWorksOnNestedVault. An
//     EXPLICIT `--vault <subfolder>` is still refused for status too (source ==
//     vaultFlagSource below), because naming a subfolder is always an error.
//   - A parity note prints to stderr whenever the resolved source is not global,
//     because the MCP vp_vault_* tools resolve the server's startup-bound vault
//     and are NOT made project-aware by this change (the deferred Option C).
//     The note fires on all six commands, status included.
//
// enforceSurfaceOnRoot still runs only for a MutatesVault command (commit,
// tidy): pull/push/sync are registered unwrapped on purpose (transport, not
// authorship) and the newer .surface stamps that raise a vault's version arrive
// BY pull, so gating pull on the stamp would lock a host out of ever reaching it.
func vaultRootForBinding(cmd *cli.Command, fv *cli.FlagValues, verb string, guardOwnRepo bool) (string, int) {
	cmdName := "vp " + cmd.Name
	// guardOwnRepo is false for `vault status` alone, the one read in this family.
	root, source, err := resolveVaultRootFlag(fv, !guardOwnRepo, vaultBindingRootWithSource)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", cmdName, err)
		return "", cli.ExitUser
	}
	// The nested-repo guard runs for the mutating/transport commands on every
	// source, and for read-only status ONLY when --vault named the root
	// explicitly: an explicit --vault subfolder is always an error (git would
	// write into the enclosing repo), while status's M1 carve-out is specifically
	// about a RESOLVED (cwd/binding/global) vault deliberately nested — that read
	// is bounded and allowed.
	if guardOwnRepo || fromVaultFlag(source) {
		if err := refuseUnlessOwnGitRepo(root); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", cmdName, err)
			return "", cli.ExitUser
		}
	}
	fmt.Fprintf(os.Stderr, "vault_path = %s\n", root)
	fmt.Fprintf(os.Stderr, "vault_path source = %s\n", source)
	if !strings.HasPrefix(source, "global:") {
		how := "resolved this project's own vault from the working directory"
		if fromVaultFlag(source) {
			how = "--vault chose this vault"
		}
		fmt.Fprintf(os.Stderr, "note: %s (source %s); "+
			"the MCP vp_vault_* tools still act on the server's startup-bound vault, not this one\n", how, source)
	}
	if cmd.MutatesVault {
		if code := enforceSurfaceOnRoot(root); code != cli.ExitOK {
			return "", code
		}
	}
	if err := storage.RefuseIfGitDisabled(root, verb); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", cmdName, err)
		return "", cli.ExitUser
	}
	return root, cli.ExitOK
}

// enforceSurfaceOnRoot is surfaceGate's fail-stop for a root the caller
// resolved itself: it returns cli.ExitSystem, with the gate's error on stderr,
// when root carries a surface stamp newer than this binary (VP_SURFACE_GATE=warn
// downgrades that to a warning, as in preRun), and cli.ExitOK otherwise.
//
// It exists because preRun gates only the CONFIGURED vault. A mutating command
// that writes to any other root — one named by --vault, or one a migration
// resolves — must call this on that root before its first write. It assumes
// nothing about how root was resolved.
func enforceSurfaceOnRoot(root string) int {
	if err := surface.EnforceFailStop(root); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return cli.ExitSystem
	}
	return cli.ExitOK
}

// refuseUnlessOwnGitRepo admits a vault root only when git sees it as the top
// level of its own work tree (storage.VaultGitOK), and names the state in every
// refusal. Its callers are the vault git family's --vault path and the
// project-config retirement's --apply, so the messages name the vault, not the
// flag that may or may not have supplied it. It is POSITIVE on purpose: storage.RefuseIfNestedVaultGit returns nil
// for every state except VaultGitNested, so it would admit a directory that is
// not under git at all, a broken repository, or one git cannot run against.
//
// The default refuses, so a VaultGit state added later fails closed here.
func refuseUnlessOwnGitRepo(root string) error {
	state, err := storage.InspectVaultGit(root)
	switch state {
	case storage.VaultGitOK:
		if err == nil {
			return nil
		}
		return fmt.Errorf("vault %s: git cannot use this repository: %w", root, err)
	case storage.VaultNotGit:
		if _, serr := os.Stat(root); serr != nil {
			return fmt.Errorf("vault %s: not a git repository: %w", root, serr)
		}
		return fmt.Errorf("vault %s: not a git repository (no .git at or above it)", root)
	case storage.VaultGitNested:
		top, _ := storage.GitTopLevel(root)
		if top == "" {
			top = "an enclosing repository"
		}
		return fmt.Errorf("vault %s: inside another repository (%s), not the top level of its own", root, top)
	case storage.VaultGitBroken:
		return fmt.Errorf("vault %s: git cannot use this repository: %v", root, err)
	case storage.VaultGitUnavailable:
		return fmt.Errorf("vault %s: a .git exists but git is not on PATH", root)
	default:
		return fmt.Errorf("vault %s: unrecognised git state %d; refusing", root, state)
	}
}
