// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// VaultInitRefusal is ApplyVaultInitStep's refusal: the re-derived plan would
// write the vault, and the vault is not clean, level and reachable. Nothing was
// written.
type VaultInitRefusal struct {
	Vault    string
	Refusals []string
}

func (e *VaultInitRefusal) Error() string {
	return fmt.Sprintf("refusing to write vault %s: %s", e.Vault, strings.Join(e.Refusals, "; "))
}

// VaultInitStep is what `vp init`'s vault step does, as two closures over the
// reconciler (internal/reconcile imports this package, so storage cannot call it
// directly).
type VaultInitStep struct {
	// Plan derives the reconciler's ACTUAL plan now and reports whether it would
	// write anything.
	Plan func() (writes bool, err error)
	// Apply applies the plan Plan just derived and reports whether it wrote.
	Apply func() (wrote bool, err error)
	// Created, when set, reports after Apply whether the vault directory was
	// created by this run (a born-current stamp is committed only then).
	Created func() bool
}

// afterVaultInitApply is a TEST SEAM, nil in production: it runs after the apply
// and before the commit, while ApplyVaultInitStep holds the vault root lock. A
// test uses it to prove no other writer can take the lock there.
var afterVaultInitApply func(root string)

// ApplyVaultInitStep runs `vp init`'s vault step on the vault at root.
//
// For an EXISTING vault that is its own git repository it holds the vault root
// lock from the plan THROUGH the commit:
//
//  1. take the lock;
//  2. re-derive the ACTUAL plan now (a preflight's prediction is advisory only);
//  3. when that plan would write, run the shared clean / level / reachable proof
//     HERE (VaultLevelRefusals) and refuse without writing if it fails;
//  4. apply that same plan;
//  5. commit through CommitVaultInitHeld, which takes the held lock and never
//     re-acquires it (the lock is non-reentrant).
//
// There is no release between the proof and the commit, so another writer
// cannot move HEAD in between. A vault that does not exist yet, or is not its
// own repository, has nothing to be level with: the step runs as it always did
// and commits through CommitVaultInit.
func ApplyVaultInitStep(root string, step VaultInitStep, opts VaultInitCommitOptions) (ScaffoldCommit, error) {
	if !ExistingGitVault(root) {
		_, err := step.Plan()
		if err != nil {
			return ScaffoldCommit{}, err
		}
		wrote, err := step.Apply()
		if err != nil {
			return ScaffoldCommit{}, err
		}
		opts.Wrote = opts.Wrote || wrote
		opts.CreatedVault = opts.CreatedVault || (step.Created != nil && step.Created())
		return CommitVaultInit(root, opts)
	}

	held, err := vaultlock.AcquireHeld(root, root)
	if err != nil {
		return ScaffoldCommit{}, fmt.Errorf("acquire vault commit lock: %w", err)
	}
	defer held.Release()

	writes, err := step.Plan()
	if err != nil {
		return ScaffoldCommit{}, err
	}
	if writes {
		head, _ := gitCmd(root, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}")
		if _, _, refusals := VaultLevelRefusals(root, branchOrMain(root), head); len(refusals) > 0 {
			return ScaffoldCommit{}, &VaultInitRefusal{Vault: root, Refusals: refusals}
		}
	}
	wrote, err := step.Apply()
	if err != nil {
		return ScaffoldCommit{}, err
	}
	if afterVaultInitApply != nil {
		afterVaultInitApply(root)
	}
	opts.Wrote = opts.Wrote || wrote
	opts.CreatedVault = opts.CreatedVault || (step.Created != nil && step.Created())
	return CommitVaultInitHeld(held, opts)
}

// ExistingGitVault reports whether root exists and is the top level of its own
// git repository.
func ExistingGitVault(root string) bool {
	if _, err := os.Lstat(root); err != nil {
		return false
	}
	if en, err := gitOnFor(root, "check the vault"); err != nil || !en {
		return false
	}
	state, _ := InspectVaultGit(root)
	return state == VaultGitOK
}

// IsVaultInitRefusal reports whether err is a *VaultInitRefusal.
func IsVaultInitRefusal(err error) bool {
	var r *VaultInitRefusal
	return errors.As(err, &r)
}

// VaultHead returns the vault's HEAD commit, "" when it has none.
func VaultHead(root string) (string, error) {
	return gitCmd(root, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}")
}

// VaultBranch returns the vault's current branch (main when it cannot be read).
func VaultBranch(root string) string { return branchOrMain(root) }

// gitOnFor reports whether the host policy lets vp use git on the vault at root,
// through the refusal's one reader (RefuseIfGitDisabled): err is non-nil only
// when the policy cannot be read.
func gitOnFor(root, verb string) (bool, error) {
	err := RefuseIfGitDisabled(root, verb)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrGitDisabled):
		return false, nil
	}
	return false, err
}
