// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// gateMigration stops a `vp migrate` subcommand from writing into a vault with
// an unfinished git operation or unmerged files: an --abort or reset there can
// discard the migration, and its writes mix with a conflict resolution. Every
// subcommand that writes passes through it, on the root it will write, before
// its first change. cmdName is the command's registered name and writes says
// whether this invocation changes anything.
//
// A writing run is refused (cli.ExitUser), with storage's guard, which waits for
// a running vp merge. A dry run is only warned, by the probe that takes no lock:
// a preview must not create a lock sidecar or wait. That probe passes a vault it
// cannot inspect, which a writing run refuses.
func gateMigration(cmdName, root string, writes bool) int {
	if !writes {
		if err := storage.DeferForUnfinishedVault(root, "apply this migration", "this dry run changes nothing"); err != nil {
			fmt.Fprintf(os.Stderr, "vp %s: warning: the write run would be refused: %v\n", cmdName, err)
		}
		return cli.ExitOK
	}
	err := storage.RefuseWriteToUnfinishedVault(root, "migrate the vault", "nothing was changed")
	if err == nil {
		return cli.ExitOK
	}
	fmt.Fprintf(os.Stderr, "vp %s: %v\n", cmdName, err)
	if errors.Is(err, storage.ErrVaultUnfinished) {
		return cli.ExitUser
	}
	return cli.ExitSystem
}

// openMigrationVault returns the vault root of a migration that takes --vault:
// resolveMigrationVaultRoot, the surface fail-stop on that root (preRun gates
// only the configured vault) and gateMigration. A migration takes its root from
// here, so it cannot have one that was not gated.
func openMigrationVault(cmdName string, fv *cli.FlagValues, writes bool) (string, int) {
	root, err := resolveMigrationVaultRoot(fv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "vp %s: %v\n", cmdName, err)
		return "", cli.ExitUser
	}
	if code := enforceSurfaceOnRoot(root); code != cli.ExitOK {
		return "", code
	}
	if code := gateMigration(cmdName, root, writes); code != cli.ExitOK {
		return "", code
	}
	return root, cli.ExitOK
}
