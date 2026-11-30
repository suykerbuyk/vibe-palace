// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/detachlaunch"
	"github.com/suykerbuyk/vibe-palace/internal/hook"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// nonAlphanumericHook matches runs of characters that are not lowercase
// alphanumeric, used for fallback slug generation.
var nonAlphanumericHook = regexp.MustCompile(`[^a-z0-9]+`)

// fallbackSlug derives a lowercase-hyphen slug from the basename of dir.
func fallbackSlug(dir string) string {
	base := filepath.Base(dir)
	s := strings.ToLower(base)
	s = nonAlphanumericHook.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		s = "unknown"
	}
	return s
}

func cmdHook(info cli.BuildInfo) *cli.Command {
	return &cli.Command{
		Name:           "hook",
		Synopsis:       "vp hook",
		Description:    "Claude Code hook handler. Reads hook JSON from stdin and archives the session transcript. Also supports install/uninstall subcommands.",
		BareInvocation: true,
		Run: func(args []string) int {
			return runHook(info)
		},
	}
}

// runHook is the core hook handler invoked when stdin has data.
func runHook(info cli.BuildInfo) int {
	// Detect whether stdin is a terminal.
	if cli.IsTerminal(os.Stdin) {
		// Interactive terminal — print usage.
		//
		// 🔴 NOTE: THIS CHILD LIST IS HAND-MAINTAINED, AND IT IS THE LAST ONE.
		// Every parent's Subcommands is now DERIVED by the registry
		// (cli.Registry.linkSubcommands) and the fifteen literals that used to
		// declare it are gone — including this file's. A reader landing here
		// would reasonably assume this string is derived too. It is not: it is a
		// stored copy of what `hook install` / `hook uninstall` register, and it
		// will go stale the way `vp migrate`'s literal did.
		//
		// It stays because reaching the registry from here is disproportionate to
		// a stderr line: the Run closure receives args and runHook receives a
		// cli.BuildInfo, and neither carries a registry handle, so deriving this
		// would mean threading the registry into Run — a signature change to the
		// cli framework for one usage message.
		//
		// Note also that this is not a second rendering of the parent help but a
		// REPLACEMENT for it: `hook` sets BareInvocation, so dispatchCommand
		// routes a bare `vp hook` to Run instead of rendering the derived parent
		// listing, and this branch fires only when stdin is a terminal. The
		// derived list is still one command away — `vp help hook` prints it — and
		// the registry, not this string, is the source of truth.
		fmt.Fprintln(os.Stderr, "Usage: vp hook\n\nReads Claude Code hook JSON from stdin.\nSubcommands: hook install, hook uninstall")
		return cli.ExitOK
	}

	// Read hook payload from stdin.
	var payload hook.Payload
	if err := json.NewDecoder(os.Stdin).Decode(&payload); err != nil {
		fmt.Fprintf(os.Stderr, "vp hook: invalid JSON on stdin: %v\n", err)
		return cli.ExitUser
	}

	// Detect project slug (fallback to directory basename).
	proj, err := project.DetectProject(payload.CWD)
	if err != nil || proj == "" {
		proj = fallbackSlug(payload.CWD)
	}

	// Open vault from the hook's CWD.
	//
	// The global fallback is for an ABSENT cwd override. It must NEVER run for a
	// REJECTED binding — a swallowed vault_path, or a [project_vaults] entry the
	// resolver refused (ErrVaultBindingRejected covers both, ADR-012): this is
	// the capture path that caused iteration 210, and the
	// global vault is the LIVE vault. An operator who wrote a vault_path meant
	// their work to go somewhere else; falling back here writes the throwaway
	// session into real project history — the precise defect readCwdMarker
	// now refuses, re-entered through the back door. Refuse and capture nothing:
	// a lost capture is recoverable, a polluted history is not.
	vault, err := storage.OpenVaultFromCwd(payload.CWD)
	if err != nil {
		// ErrHostConfigUnreadable joins it: a host config that is there and
		// cannot be read may hold the binding that should have applied. The
		// global fallback below would exit ExitSystem, which blocks the turn,
		// or — if a second read of the same file succeeds — capture a bound
		// project into the live vault.
		if errors.Is(err, storage.ErrVaultBindingRejected) || errors.Is(err, storage.ErrHostConfigUnreadable) {
			// Alarm through the two sanctioned channels — the log and the result
			// body — never the exit code, per the ruling below.
			//
			// Reaching the log takes an explicit step here. Pre-run initLogging()
			// resolves through openProjectVault, which fails on THIS error, so no
			// handler is attached and slog would degrade to stderr: the alarm is
			// missing precisely when it fires. Attaching the global vault's log is
			// not the fallback this branch refuses — it writes one diagnostic line,
			// never session history, and vp_health reads that file.
			// The ONE sanctioned RAW open: it reaches the log file and writes no session
			// history. A verifying open would fail on exactly the registry refusal being
			// logged, and the alarm would be lost where it fires (ADR-018 Decision 8).
			if gv, gerr := storage.OpenVaultGlobal(); gerr == nil {
				initLoggingForVault(gv)
			}
			slog.Error("hook: refusing to capture into the live vault",
				"cwd", payload.CWD, "event", payload.HookEventName, "err", err)
			res := &hook.Result{Event: payload.HookEventName, Error: err.Error()}
			if encErr := json.NewEncoder(os.Stdout).Encode(res); encErr != nil {
				slog.Error("hook: encode result failed", "err", encErr, "event", payload.HookEventName)
			}
			return cli.ExitOK
		}
		// Fallback: try the global vault.
		// VERIFYING: this open captures. A registry whose default does not hold the
		// id it cached must never be captured into by way of a fallback.
		vault, err = storage.OpenVaultGlobalVerified()
		if err != nil {
			// Neither the payload's vault nor the global vault opens, so there is
			// no vault log to reach: write the error to stderr, emit a result body
			// that names it, and return ExitOK — never ExitSystem (2). 2 is Claude
			// Code's reserved BLOCKING code; at Stop it would block the turn and
			// feed stderr to the model on every turn of a deterministically-failing
			// hook, and at SessionEnd it blocks nothing — obnoxious at one end,
			// useless at the other. This mirrors the rejected-binding path above and
			// the ruling in runHook's comment below. (ADR-014 implementation notes.)
			fmt.Fprintf(os.Stderr, "vp hook: cannot open vault: %v\n", err)
			res := &hook.Result{Event: payload.HookEventName, Error: err.Error()}
			if encErr := json.NewEncoder(os.Stdout).Encode(res); encErr != nil {
				fmt.Fprintf(os.Stderr, "vp hook: encode result failed: %v\n", encErr)
			}
			return cli.ExitOK
		}
	}

	// Re-point logging at the vault this hook is actually writing to. The CLI
	// pre-run already initialized a logger, but it resolved the vault from this
	// process's cwd — and the hook's vault comes from the CWD in the payload we
	// only just parsed off stdin. Those differ whenever the hook runs from
	// somewhere other than the project it is capturing, which is the normal
	// case. Without this, the hook's warnings land in a different vault's log.
	initLoggingForVault(vault)

	// Surface check on the vault the hook actually writes to. preRun's
	// surfaceGate exempts the hook (it resolves the CONFIGURED vault, usually a
	// different one), so the hook runs its own warn-only check here, after
	// logging is pointed at this vault. Warn-only: a stale binary must never
	// block a capture — the whole hook stays warn-only, never fail-stop.
	surface.EnforceWarnOnly(vault.Root)

	opts := hook.RunOptions{
		VaultRoot:   vault.Root,
		ProjectSlug: proj,
		VPVersion:   info.Version,
		// The real detached launcher: the hook's last step spawns the
		// pending-archive ingester after it archives (internal/hook).
		Launch: detachlaunch.Launch,
	}

	// A hook failure is reported through the LOG and the result body — never
	// through the exit code. cli.ExitSystem is 2, and 2 is Claude Code's reserved
	// BLOCKING-error code: the hook is installed on SessionEnd, Stop and
	// PreCompact, and Stop fires once per assistant turn. Exiting 2 there blocks
	// the turn and feeds stderr back into the model, so a deterministically-failing
	// hook (bad config, missing dir) would blocking-error on the first turn of
	// every session, forever, in a loop. At SessionEnd the same exit blocks
	// nothing at all — it is a silent shrug. So the exit code is obnoxious at one
	// end and useless at the other, and it is not the alarm. slog is: it reaches
	// vp.log, which vp_health reads.
	result, err := hook.Run(context.Background(), payload, opts)
	if err != nil {
		slog.Error("hook: run failed", "err", err, "event", payload.HookEventName, "cwd", payload.CWD)
		result = &hook.Result{Event: payload.HookEventName, Error: err.Error()}
	}

	// Write result JSON to stdout.
	if encErr := json.NewEncoder(os.Stdout).Encode(result); encErr != nil {
		slog.Error("hook: encode result failed", "err", encErr, "event", payload.HookEventName)
	}
	return cli.ExitOK
}
