// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// `vp vault id`: the vault identity backfill and regenerate (ADR-018 Decisions 1
// and 2). A vault born by `vp vault init` or the reconciler already has an id
// (internal/surface/vault_identity.go); this file is for an EXISTING vault.
//
// The backfill is explicit, manual and windowed (operator ruling, 2026-11-28):
//
//	plan -> (digest) -> backfill with --expect
//
// and it follows the lifecycle commands' rules (ADR-013): the vault-root lock,
// a marker before the first write, ONE commit holding exactly the stamp and the
// manifest, and an exact publish to every remote with a rollback. The ORDER
// inside the commit is the point: the surface stamp is written FIRST, so an
// older binary is refused by CheckCompatible before any manifest writer of its
// own could drop the id (surface.StampThenIdentify).

const (
	// identityCommand is the lifecycle marker's command name for the backfill.
	identityCommand = "vault id"
	// identityStampRel is the surface stamp the backfill writes, where
	// CheckCompatible scans (internal/surface/version.go).
	identityStampRel = "Audits/.surface"
)

// VaultIdentityRequest is a backfill request.
type VaultIdentityRequest struct {
	// Name is the vault's shared name (a slug). Required: the operator chooses
	// it, vp does not guess.
	Name string
	// Expect is the digest a dry run printed; the real run refuses on a mismatch.
	Expect string
	DryRun bool
	// Rehearsal permits the backfill of a vault that has NO remote, committing
	// locally. Without it a vault with no remote is refused: a live vault must
	// have its remotes, because the live backfill is a published commit. It is
	// for a remote-stripped rehearsal copy and is refused on a vault that has a
	// remote.
	Rehearsal bool
}

// VaultIdentityPlan is what the backfill would do. Refusals is every reason it
// would not; an empty list means it can run.
type VaultIdentityPlan struct {
	Path     string   `json:"path"`
	Name     string   `json:"name"`
	Branch   string   `json:"branch"`
	Head     string   `json:"head"`
	Remotes  []string `json:"remotes"`
	Files    []string `json:"files"`
	Refusals []string `json:"refusals,omitempty"`
	Digest   string   `json:"digest"`
	// Command is the exact real-run command line, with --expect filled in.
	Command string `json:"command"`
}

// VaultIdentityResult is what a backfill did.
type VaultIdentityResult struct {
	Plan *VaultIdentityPlan `json:"plan"`
	ID   string             `json:"id,omitempty"`
	// Commit is the backfill commit, published to every remote in Plan.Remotes.
	Commit string `json:"commit,omitempty"`
	// Redo is what a pending marker made this run do first.
	Redo RedoOutcome `json:"redo,omitempty"`
	Undo []string    `json:"undo,omitempty"`
}

// PlanVaultIdentity computes the backfill plan under the vault-root lock and
// writes nothing to the vault.
func PlanVaultIdentity(vaultRoot string, req VaultIdentityRequest) (*VaultIdentityPlan, error) {
	held, err := vaultlock.AcquireHeld(vaultRoot, vaultRoot)
	if err != nil {
		return nil, fmt.Errorf("acquire vault commit lock: %w", err)
	}
	defer held.Release()
	return planVaultIdentityLocked(held, req, true)
}

// planVaultIdentityLocked is the plan under the root lock. checkPending is false
// when the caller has already dealt with its own marker.
func planVaultIdentityLocked(held *vaultlock.Held, req VaultIdentityRequest, checkPending bool) (*VaultIdentityPlan, error) {
	root := held.Root()
	plan := &VaultIdentityPlan{Path: root, Name: req.Name, Files: []string{identityStampRel, vaultManifestRel}}
	refuse := func(format string, a ...any) { plan.Refusals = append(plan.Refusals, fmt.Sprintf(format, a...)) }

	if err := RefuseIfGitDisabled(root, "back-fill the vault identity"); err != nil {
		return nil, err
	}
	if req.Name == "" {
		refuse("--name is required: the vault's shared name is the operator's choice (a slug, for example personal or quantum)")
	} else if err := surface.ValidateVaultName(req.Name); err != nil {
		refuse("%v", err)
	}
	// Before any write, anywhere: neither target may be, or sit behind, a symbolic
	// link, or the stamp and the manifest would be written outside the vault.
	if err := surface.CheckIdentityTargets(root); err != nil {
		refuse("%v", err)
	}
	if state, _ := InspectVaultGit(root); state != VaultGitOK {
		refuse("%s is not the top level of its own git repository: the backfill is a published commit", root)
		plan.Digest = identityDigest(plan, nil, nil, req.Rehearsal)
		return plan, nil
	}
	if checkPending {
		if err := refuseOnLifecyclePendingStrict(root); err != nil {
			refuse("%v", err)
		}
	}
	m, err := surface.ReadVaultManifest(root)
	if err != nil {
		refuse("the manifest cannot be read: %v", err)
	} else if m.ID != "" {
		refuse("%s already carries the vault id %s: the id is minted once", vaultManifestRel, m.ID)
	}
	if dirty, err := HasUncommittedChanges(root); err != nil {
		refuse("cannot tell whether the vault is clean: %v", err)
	} else if dirty {
		refuse("the vault has uncommitted changes; commit or tidy them first (`vp vault tidy`), so the backfill commit holds exactly the stamp and the id")
	}

	plan.Branch = branchOrMain(root)
	head, herr := gitCmd(root, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}")
	if herr != nil {
		refuse("read HEAD: %v", herr)
	}
	plan.Head = head

	remotes, rerr := lifecycleRemoteOrder(root)
	if rerr != nil {
		refuse("%v", rerr)
	}
	plan.Remotes = remotes
	switch {
	case len(remotes) == 0 && !req.Rehearsal:
		refuse("%s has no remote: a live vault must have its remotes, because the backfill is a published commit. "+
			"To rehearse on a remote-stripped copy, pass --rehearsal (it only permits a local commit)", root)
	case len(remotes) > 0 && req.Rehearsal:
		refuse("--rehearsal is only for a vault with no remote; %s has: %s", root, strings.Join(remotes, ", "))
	}
	tips := make([]string, 0, len(remotes))
	for _, r := range remotes {
		tip, terr := liveTip(root, r, plan.Branch)
		if terr != nil {
			refuse("%v", terr)
			continue
		}
		tips = append(tips, r+"="+tip)
		if head != "" && tip != head {
			refuse("%s/%s is %s, HEAD is %s: pull or push first, so that nothing unseen or unpushed exists",
				r, plan.Branch, shortSHA(tip), shortSHA(head))
			continue
		}
		if err := remoteTipHasNoIdentity(root, r, plan.Branch, tip); err != nil {
			refuse("%v", err)
		}
	}

	var manifestBytes []byte
	if b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(vaultManifestRel))); err == nil {
		manifestBytes = b
	}
	plan.Digest = identityDigest(plan, manifestBytes, tips, req.Rehearsal)
	plan.Command = identityCommandLine(root, req.Name, plan.Digest, req.Rehearsal)
	return plan, nil
}

// remoteTipHasNoIdentity proves, from the remote's own copy of the manifest at
// tip, that no id has been published there yet: two hosts that both back-fill
// would otherwise mint two ids. It reads through a blobless snapshot, so the
// manifest blob is fetched FIRST (fetchBlobs); a snapshot read without that
// fetch errors, and an error here REFUSES: it is never read as "no id".
func remoteTipHasNoIdentity(root, remote, branch, tip string) error {
	url, err := gitCmd(root, 10*time.Second, "remote", "get-url", remote)
	if err != nil {
		return fmt.Errorf("remote %s: read its URL: %w", remote, err)
	}
	snap, err := newRemoteSnapshot(url, branch)
	if err != nil {
		return fmt.Errorf("remote %s: cannot read its manifest to rule out a published id: %w", remote, err)
	}
	defer snap.Close()
	return checkSnapshotHasNoIdentity(snap.fetchBlobs, snap.readFile, snap.Tip, remote)
}

// checkSnapshotHasNoIdentity is the decision, separated from the snapshot so a
// test can drive the fetch and the read independently. fetch is the blob fetch
// and read the manifest read. A failed fetch refuses; a read error refuses;
// found=false with a nil error is the only "this tip has no manifest" outcome,
// and a manifest that parses with no id is the only "no id" one.
func checkSnapshotHasNoIdentity(fetch func(commit string, paths []string) error,
	read func(commit, rel string) (string, bool, error), tip, remote string) error {
	if err := fetch(tip, []string{vaultManifestRel}); err != nil {
		return fmt.Errorf("remote %s: cannot fetch its manifest to rule out a published id: %w", remote, err)
	}
	content, found, err := read(tip, vaultManifestRel)
	if err != nil {
		return fmt.Errorf("remote %s: cannot read its manifest to rule out a published id: %w", remote, err)
	}
	if !found {
		return nil
	}
	m, err := surface.ParseVaultManifest([]byte(content))
	if err != nil {
		return fmt.Errorf("remote %s: its manifest cannot be parsed, so a published id cannot be ruled out: %w", remote, err)
	}
	if m.ID != "" {
		return fmt.Errorf("remote %s already carries the vault id %s at %s: another host back-filled; pull instead", remote, m.ID, shortSHA(tip))
	}
	return nil
}

// identityDigest binds what the backfill acts on: the HEAD it was planned
// against, the name, the current manifest bytes and every remote's tip.
func identityDigest(plan *VaultIdentityPlan, manifest []byte, tips []string, rehearsal bool) string {
	h := sha256.New()
	fmt.Fprintf(h, "vault-id/1\nhead=%s\nname=%s\nbranch=%s\nrehearsal=%t\nmanifest=%x\n", plan.Head, plan.Name, plan.Branch, rehearsal, manifest)
	for _, t := range tips {
		fmt.Fprintf(h, "tip=%s\n", t)
	}
	return "v1:" + hex.EncodeToString(h.Sum(nil))[:16]
}

// identityCommandLine is the exact real-run command line: it names the selected
// vault (--vault), so pasting it acts on the vault that was planned and not on
// the configured default, and --rehearsal when that is what was planned.
func identityCommandLine(root, name, digest string, rehearsal bool) string {
	parts := []string{"vp", "vault", "id", "--backfill", "--name", shellQuote(name), "--expect", shellQuote(digest), "--vault", shellQuote(root)}
	if rehearsal {
		parts = append(parts, "--rehearsal")
	}
	return strings.Join(parts, " ")
}

// BackfillVaultIdentity gives an existing vault its id and name: the surface
// stamp first, then the id, in ONE commit of exactly those two files, published
// to every remote. A vault with no remote gets the commit locally (so the
// backfill can be rehearsed on a remote-stripped copy).
func BackfillVaultIdentity(vaultRoot string, req VaultIdentityRequest) (*VaultIdentityResult, error) {
	held, err := vaultlock.AcquireHeld(vaultRoot, vaultRoot)
	if err != nil {
		return nil, fmt.Errorf("acquire vault commit lock: %w", err)
	}
	defer held.Release()
	root := held.Root()
	res := &VaultIdentityResult{}

	if m, found, _ := readLifecycleMarker(root); found {
		if m.Command != identityCommand {
			return nil, refuseOnLifecyclePendingStrict(root)
		}
		remotes, err := lifecycleRemoteOrder(root)
		if err != nil {
			return nil, err
		}
		out, rm, err := redoLifecycle(held, identityCommand, branchOrMain(root), remotes, identityRollback(root))
		if err != nil {
			return nil, err
		}
		res.Redo = out
		if out == RedoPublished {
			res.Commit = rm.Commit
			res.Undo = identityUndoLines(root, rm.Commit, remotes, branchOrMain(root))
			if mm, merr := surface.ReadVaultManifest(root); merr == nil {
				res.ID = mm.ID
			}
			res.Plan = &VaultIdentityPlan{Path: root, Name: req.Name, Remotes: remotes}
			return res, nil
		}
	}

	plan, err := planVaultIdentityLocked(held, req, false)
	if err != nil {
		return nil, err
	}
	res.Plan = plan
	if len(plan.Refusals) > 0 {
		return res, fmt.Errorf("refusing to back-fill the vault identity: %s", strings.Join(plan.Refusals, "; "))
	}
	// A real run is bound to a dry run's digest: without --expect it refuses.
	if req.Expect == "" {
		return res, fmt.Errorf("refusing: a backfill is bound to a dry run. Run it with --dry-run, read the plan, then pass its digest: %s", plan.Command)
	}
	if req.Expect != plan.Digest {
		return res, fmt.Errorf("refusing: the plan's digest is %s, not the --expect %s: something changed since the dry run; run the dry run again", plan.Digest, req.Expect)
	}

	runID, err := newRunID()
	if err != nil {
		return res, err
	}
	m := lifecycleMarker{Command: identityCommand, RunID: runID, Parent: plan.Head, Rerun: plan.Command}
	// The marker before the first write (ADR-013 rule 1).
	if err := writeLifecycleMarker(held, m); err != nil {
		return res, err
	}
	rollback := identityRollback(root)
	abandon := func(cause error) error {
		if rerr := rollback(); rerr != nil {
			return fmt.Errorf("%w; and the rollback failed: %v (the marker is kept; re-run: %s)", cause, rerr, m.Rerun)
		}
		if cerr := clearLifecycleMarker(held, runID); cerr != nil {
			return fmt.Errorf("%w; and clearing the marker failed: %v", cause, cerr)
		}
		return cause
	}

	id := surface.NewVaultID()
	res.ID = id
	// Stamp first, then id. A failed stamp write returns before the manifest is
	// touched, and the rollback restores whatever was written.
	if err := surface.StampThenIdentify(root, surface.MCPSurfaceVersion, id, req.Name, surface.WriterFingerprint(root)); err != nil {
		return res, abandon(err)
	}
	if head, herr := gitCmd(root, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}"); herr != nil || head != plan.Head {
		return res, abandon(fmt.Errorf("HEAD moved from %s while the backfill was prepared", shortSHA(plan.Head)))
	}
	// The stamp is a NEW file on a vault that had none, and a pathspec commit
	// only takes paths git knows: stage exactly the two paths, by name.
	for _, rel := range plan.Files {
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			continue
		}
		if _, err := gitCmd(root, 10*time.Second, "add", "-f", "--", rel); err != nil {
			return res, abandon(fmt.Errorf("stage %s: %w", rel, err))
		}
	}
	msg := "vault id: back-fill the vault identity (" + req.Name + ")"
	if err := commitOnlyPathsFor(root, held, gitCommitTimeout, msg, plan.Files); err != nil {
		return res, abandon(fmt.Errorf("commit the identity: %w", err))
	}
	commit, herr := gitCmd(root, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}")
	if herr != nil {
		return res, fmt.Errorf("read the backfill commit: %w (the marker is kept; re-run: %s)", herr, m.Rerun)
	}
	if err := setLifecycleMarkerCommit(held, runID, commit); err != nil {
		return res, fmt.Errorf("record the backfill commit in the marker: %w (re-run: %s)", err, m.Rerun)
	}
	m.Commit = commit
	if perr := identityPostcheck(root, commit, plan.Files); perr != nil {
		if rerr := rollBackRun(held, m, rollback); rerr != nil {
			return res, fmt.Errorf("postcheck: %w; and the rollback failed: %v", perr, rerr)
		}
		return res, fmt.Errorf("refusing: the backfill commit failed its postcheck and was reset: %w", perr)
	}
	res.Commit = commit
	if len(plan.Remotes) > 0 {
		if err := exactPublish(held, plan.Branch, plan.Remotes, m, rollback, false); err != nil {
			return res, err
		}
	} else if err := clearLifecycleMarker(held, runID); err != nil {
		return res, err
	}
	res.Undo = identityUndoLines(root, commit, plan.Remotes, plan.Branch)
	return res, nil
}

// identityPostcheck proves the commit holds what it was meant to. Every file in
// it must be one of want, and the manifest must be there. The stamp must be there
// TOO, unless the PARENT already holds a published stamp at this surface or
// higher: that stamp already refuses an older writer, so the commit is the
// manifest alone and the stamp-and-id pair is satisfied by what was published
// before. A manifest-only commit over a parent with no such stamp fails: nothing
// published would gate an older binary.
func identityPostcheck(root, commit string, want []string) error {
	out, err := gitCmd(root, 10*time.Second, "diff-tree", "--no-commit-id", "--name-only", "-r", commit)
	if err != nil {
		return fmt.Errorf("list the backfill commit's files: %w", err)
	}
	files := strings.Fields(out)
	for _, f := range files {
		if !slices.Contains(want, f) {
			return fmt.Errorf("the backfill commit holds %s, which is not one of %s", f, strings.Join(want, ", "))
		}
	}
	if !slices.Contains(files, vaultManifestRel) {
		return fmt.Errorf("the backfill commit does not hold %s", vaultManifestRel)
	}
	if slices.Contains(files, identityStampRel) {
		return nil
	}
	blob, err := gitCmd(root, 10*time.Second, "show", commit+"^:"+identityStampRel)
	if err != nil {
		return fmt.Errorf("the backfill commit holds %s alone, and its parent has no published %s to gate an older writer",
			vaultManifestRel, identityStampRel)
	}
	var st struct {
		Surface int `toml:"surface"`
	}
	if _, derr := toml.Decode(blob, &st); derr != nil || st.Surface < surface.MCPSurfaceVersion {
		return fmt.Errorf("the backfill commit holds %s alone, and its parent's %s is at surface %d, below %d: nothing published gates an older writer",
			vaultManifestRel, identityStampRel, st.Surface, surface.MCPSurfaceVersion)
	}
	return nil
}

// identityRollback restores the stamp and the manifest to their pre-run state
// through git, never a raw file write: a file HEAD holds is checked out from
// HEAD, and one HEAD does not hold (the stamp, on a vault that had none) is
// cleaned. HEAD is the run's parent whether or not the commit was made and reset.
func identityRollback(root string) func() error {
	return func() error {
		for _, rel := range []string{identityStampRel, vaultManifestRel} {
			if _, err := gitCmd(root, 10*time.Second, "cat-file", "-e", "HEAD:"+rel); err == nil {
				if _, err := gitCmd(root, 10*time.Second, "checkout", "HEAD", "--", rel); err != nil {
					return fmt.Errorf("restore %s: %w", rel, err)
				}
				continue
			}
			// Not in HEAD: drop it from the index too (it may have been staged for
			// the commit), then remove the file.
			if _, err := gitCmd(root, 10*time.Second, "rm", "-f", "-q", "--cached", "--ignore-unmatch", "--", rel); err != nil {
				return fmt.Errorf("unstage %s: %w", rel, err)
			}
			if _, err := gitCmd(root, 10*time.Second, "clean", "-fq", "--", rel); err != nil {
				return fmt.Errorf("remove %s: %w", rel, err)
			}
		}
		return nil
	}
}

func identityUndoLines(root, commit string, remotes []string, branch string) []string {
	out := []string{"git -C " + shellQuote(root) + " revert --no-edit " + commit}
	for _, r := range remotes {
		out = append(out, "git -C "+shellQuote(root)+" push "+r+" "+branch)
	}
	return out
}

// RegenerateVaultIdentity replaces an existing vault's id with a fresh one, for a
// rehearsal copy (`cp -r`, then every remote stripped) whose manifest still
// carries the original's id. It REFUSES while any remote is configured: a
// published id is the vault's identity and must not change. It writes the
// manifest only; the copy is not committed.
func RegenerateVaultIdentity(vaultRoot string) (string, error) {
	held, err := vaultlock.AcquireHeld(vaultRoot, vaultRoot)
	if err != nil {
		return "", fmt.Errorf("acquire vault commit lock: %w", err)
	}
	defer held.Release()
	root := held.Root()
	if err := refuseOnLifecyclePendingStrict(root); err != nil {
		return "", err
	}
	remotes, err := ListRemotes(root)
	if err != nil {
		return "", fmt.Errorf("list remotes: %w", err)
	}
	if len(remotes) > 0 {
		return "", fmt.Errorf("refusing to regenerate the id of a vault with a remote (%s): a published id is the vault's identity; "+
			"regenerate only a rehearsal copy whose remotes have been stripped", strings.Join(remotes, ", "))
	}
	return surface.RegenerateVaultID(root)
}
