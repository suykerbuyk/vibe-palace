// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// `vp init`'s identity step (ADR-018 Decision 2, amended by the operator's
// 2026-12-01 ruling for the init path only). It is glue over R1:
// PreflightVaultIdentity reads and decides without writing, and
// ConvergeVaultIdentity writes through BackfillVaultIdentity bound to its own
// plan's digest. No write path of its own.

// IdentityState is where a vault stands before init's identity step.
type IdentityState string

const (
	// IdentityNoVault: the path does not exist; init creates it, born with an id.
	IdentityNoVault IdentityState = "no-vault"
	// IdentityHasID: the manifest carries an id and no identity marker is pending.
	IdentityHasID IdentityState = "has-id"
	// IdentityRecover: an identity marker from an earlier run is pending: R1's redo
	// completes that run's publication of the SAME id.
	IdentityRecover IdentityState = "recover"
	// IdentityNotEligible: no id, and init does not back-fill it (stamped below
	// the floor, or not a git vault). Not a refusal.
	IdentityNotEligible IdentityState = "not-eligible"
	// IdentityNeedsName: an id-less, eligible vault and no --vault-name.
	IdentityNeedsName IdentityState = "needs-name"
	// IdentityBackfill: an id-less, eligible vault, named, with a clean plan.
	IdentityBackfill IdentityState = "backfill"
	// IdentityRefused: something stops the identity step; Refusals says what.
	IdentityRefused IdentityState = "refused"
)

// IdentityPreflight is the read-only verdict on one vault.
type IdentityPreflight struct {
	State    IdentityState
	Path     string
	Name     string
	Stamp    int // the highest surface stamped in the vault (NotEligible, NeedsName, Backfill)
	Note     string
	Refusals []string
	// Plan is R1's plan for IdentityBackfill (and its refusals for IdentityRefused).
	Plan *VaultIdentityPlan
	// Marker, for IdentityRecover: the pending run's command line and commit.
	MarkerRerun, MarkerCommit string
	Remotes                   []string
}

// Blocked reports whether init must stop before writing anything.
func (p *IdentityPreflight) Blocked() bool {
	switch p.State {
	case IdentityNeedsName, IdentityRefused:
		return true
	}
	return false
}

// PreflightVaultIdentity decides init's identity step for the vault at root and
// writes nothing to the vault (it takes the root lock, as `vp vault id --dry-run`
// does). name is --vault-name, "" when not given.
func PreflightVaultIdentity(root, name string) (*IdentityPreflight, error) {
	p := &IdentityPreflight{Path: root, Name: name}
	refuse := func(format string, a ...any) (*IdentityPreflight, error) {
		p.State = IdentityRefused
		p.Refusals = append(p.Refusals, fmt.Sprintf(format, a...))
		return p, nil
	}
	st, err := os.Lstat(root)
	switch {
	case errors.Is(err, os.ErrNotExist):
		p.State = IdentityNoVault
		return p, nil
	case err != nil:
		return refuse("cannot read %s: %v", root, err)
	case !st.IsDir():
		// Not init's identity step to judge: the vault step reports it.
		p.State = IdentityNotEligible
		p.Note = "not back-filled: " + root + " is not a directory"
		return p, nil
	}
	if err := surface.CheckCompatible(root); err != nil {
		return refuse("%v", err)
	}
	if name != "" {
		if err := surface.ValidateVaultName(name); err != nil {
			return refuse("--vault-name: %v", err)
		}
	}
	m, merr := surface.ReadVaultManifest(root)
	if merr != nil {
		return refuse("the vault manifest cannot be read: %v", merr)
	}
	if state, _ := InspectVaultGit(root); state != VaultGitOK {
		// No repository of its own, so no marker and no published commit to make.
		switch {
		case m.ID != "":
			p.State = IdentityHasID
		case !fileExists(surface.VaultManifestPath(root)):
			p.State = IdentityNoVault // an empty directory init turns into a vault
		default:
			p.State = IdentityNotEligible
			p.Note = "not back-filled: " + root + " is not the top level of its own git repository, and the back-fill is a published commit"
		}
		return p, nil
	}
	marker, found, kerr := readLifecycleMarker(root)
	if kerr != nil {
		return refuse("the vault's lifecycle marker cannot be read: %v", kerr)
	}
	if found {
		if marker.Command != identityCommand {
			return refuse("%v", refuseOnLifecyclePendingStrict(root))
		}
		p.State = IdentityRecover
		p.MarkerRerun, p.MarkerCommit = marker.Rerun, marker.Commit
		p.Remotes, _ = lifecycleRemoteOrder(root)
		if marker.Commit == "" && name == "" {
			// The redo rolls this run back and starts afresh, which needs the name.
			p.State = IdentityNeedsName
		}
		return p, nil
	}
	if m.ID != "" {
		if name != "" && m.Name != "" && m.Name != name {
			// A name is never renamed: refuse before any later step.
			return refuse("--vault-name %q: the vault already has id %s and the name %q, which init never renames", name, m.ID, m.Name)
		}
		p.State = IdentityHasID
		return p, nil
	}
	// No id. A registry entry that caches one for this path means a backfill would
	// mint over it: refuse now (before any NeedsName prompt), writing nothing.
	if msg := backfillGuard(root); msg != "" {
		return refuse("%s", msg)
	}

	// No id. Is this a vault init may back-fill at all?
	if en, gerr := gitOnFor(root, "back-fill the vault identity"); gerr != nil {
		return refuse("the host config cannot be read: %v", gerr)
	} else if !en {
		p.State = IdentityNotEligible
		p.Note = "not back-filled: git_enabled = false in the host config, and the back-fill is a published commit"
		return p, nil
	}
	stamp, serr := surface.MaxStampSurface(root)
	if serr != nil {
		return refuse("%v", serr)
	}
	p.Stamp = stamp
	if stamp < surface.IdentityFloorSurface {
		p.State = IdentityNotEligible
		p.Note = fmt.Sprintf("not back-filled: the vault is stamped surface %d (< %d), so an older host could still write to it. "+
			"Back-fill it by hand once every host runs this release: vp vault id --backfill --name NAME --dry-run, then the printed --expect command",
			stamp, surface.IdentityFloorSurface)
		return p, nil
	}
	if name == "" {
		// An existing manifest name is NOT read as the answer: a shared, permanent
		// name is never guessed (operator ruling O-1).
		p.State = IdentityNeedsName
		return p, nil
	}
	if m.Name != "" && m.Name != name {
		return refuse("--vault-name %q: the manifest already holds the name %q, which a back-fill never renames", name, m.Name)
	}
	plan, perr := PlanVaultIdentity(root, VaultIdentityRequest{Name: name, DryRun: true})
	if perr != nil {
		return refuse("%v", perr)
	}
	p.Plan = plan
	if len(plan.Refusals) > 0 {
		p.State = IdentityRefused
		p.Refusals = plan.Refusals
		return p, nil
	}
	p.State = IdentityBackfill
	p.Remotes = plan.Remotes
	return p, nil
}

// IdentityConverged is what ConvergeVaultIdentity did.
type IdentityConverged struct {
	State IdentityState
	// Changed is true when this run published or completed an identity.
	Changed bool
	ID      string
	Commit  string
	Remotes []string
	Redo    RedoOutcome
	Undo    []string
}

// ConvergeVaultIdentity runs init's identity step: it re-runs the preflight and
// then either recovers a pending identity marker or back-fills through R1. A
// pending marker is handled BEFORE the id fast path: an interrupted publication
// (one remote accepted, another refused) keeps its local id and its marker, and
// only R1's redo completes it. The error is never swallowed: a caller must stop
// before registering or binding anything.
func ConvergeVaultIdentity(root, name string) (*IdentityConverged, error) {
	pre, err := PreflightVaultIdentity(root, name)
	if err != nil {
		return nil, err
	}
	out := &IdentityConverged{State: pre.State}
	switch pre.State {
	case IdentityNoVault, IdentityHasID, IdentityNotEligible:
		return out, nil
	case IdentityNeedsName:
		return out, fmt.Errorf("%s has no vault id and its shared name is permanent and never guessed: pass --vault-name NAME", root)
	case IdentityRefused:
		return out, errors.New(strings.Join(pre.Refusals, "; "))
	case IdentityRecover:
		res, rerr := BackfillVaultIdentity(root, VaultIdentityRequest{Name: name})
		if res != nil {
			out.Redo = res.Redo
		}
		if res != nil && res.Redo == RedoRolledBack {
			// The pending run had made no commit: R1 rolled it back and then asked for
			// a digest-bound run. Plan and run that, with the name.
			return out, convergeFresh(root, name, out)
		}
		if rerr != nil {
			return out, rerr
		}
		out.fill(res)
		return out, nil
	case IdentityBackfill:
		return out, convergeFresh(root, name, out)
	}
	return out, fmt.Errorf("identity state %q is not handled", pre.State)
}

// convergeFresh plans and runs a back-fill bound to the plan's own digest, which
// is what `--dry-run` then `--expect` does by hand. R1 re-plans under the lock
// and refuses on any change since.
func convergeFresh(root, name string, out *IdentityConverged) error {
	plan, err := PlanVaultIdentity(root, VaultIdentityRequest{Name: name, DryRun: true})
	if err != nil {
		return err
	}
	if len(plan.Refusals) > 0 {
		return errors.New(strings.Join(plan.Refusals, "; "))
	}
	res, err := BackfillVaultIdentity(root, VaultIdentityRequest{Name: name, Expect: plan.Digest})
	if res != nil && out.Redo == "" {
		out.Redo = res.Redo
	}
	if err != nil {
		return err
	}
	out.fill(res)
	return nil
}

func (o *IdentityConverged) fill(res *VaultIdentityResult) {
	o.Changed = true
	o.ID, o.Commit, o.Undo = res.ID, res.Commit, res.Undo
	if res.Plan != nil {
		o.Remotes = res.Plan.Remotes
	}
}

// IdentityErrorIsSystem reports whether err is a failure whose state vp cannot
// vouch for (a publish whose outcome could not be read back), which init exits
// ExitSystem for; every other identity error is a refusal the operator fixes.
func IdentityErrorIsSystem(err error) bool {
	var pe *PublishError
	return errors.As(err, &pe) && pe.Kind == PublishStateUnknown
}

// LocalVaultNotes reports, from LOCAL state only (no network), what a re-run of
// `vp init` that writes nothing should still tell the operator about an
// id-bearing vault: uncommitted changes, and commits the vault's remote-tracking
// refs hold that HEAD does not. It never refuses anything.
func LocalVaultNotes(root string) []string {
	var notes []string
	if state, _ := InspectVaultGit(root); state != VaultGitOK {
		return nil
	}
	if dirt, err := VaultDirtExcludingLocks(root); err == nil && len(dirt) > 0 {
		notes = append(notes, "the vault has uncommitted changes ("+dirtSummary(dirt)+"): run vp vault sync")
	}
	remotes, err := ListRemotes(root)
	if err != nil {
		return notes
	}
	branch := branchOrMain(root)
	for _, r := range remotes {
		out, err := gitCmd(root, 10*time.Second, "rev-list", "--count", "HEAD..refs/remotes/"+r+"/"+branch)
		if err != nil {
			continue
		}
		if n, _ := strconv.Atoi(strings.TrimSpace(out)); n > 0 {
			notes = append(notes, fmt.Sprintf("the vault is %d commit(s) behind %s (from the last fetch): run vp vault sync", n, r))
		}
	}
	return notes
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}
