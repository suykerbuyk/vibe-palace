// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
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
	// identityAdoptCommand is the marker's command name for an adopt (`vp vault
	// register --adopt-id`). It is DISTINCT from identityCommand on purpose: a
	// pending marker of the other command is refused before any redo or push, so
	// an adopt can never publish a backfill's freshly minted id (or the reverse).
	identityAdoptCommand = "vault register --adopt-id"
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
	// AdoptID, when set, makes this an ADOPT: the id written is this one (the id
	// the host registry caches for the vault), not a freshly minted one. The
	// planner then refuses a vault that already carries any id and requires that
	// the id once lived in the vault's own manifest history. Set only by
	// ResolveVaultAdopt, never by a caller.
	AdoptID string
	// AdoptLabel is the registry entry the id was taken from (display only).
	AdoptLabel string
	// adoptWarnings are non-refusal findings of the registry selection.
	adoptWarnings []string
}

// VaultIdentityPlan is what the backfill would do. Refusals is every reason it
// would not; an empty list means it can run.
type VaultIdentityPlan struct {
	Path    string   `json:"path"`
	Name    string   `json:"name"`
	Branch  string   `json:"branch"`
	Head    string   `json:"head"`
	Remotes []string `json:"remotes"`
	// Destinations is each remote's effective fetch and push URL, REDACTED: the
	// display and JSON form. The raw values are in dests, which is unexported so
	// that no encoder can reach them.
	Destinations []DestinationView `json:"destinations,omitempty"`
	Files        []string          `json:"files"`
	Refusals     []string          `json:"refusals,omitempty"`
	// AdoptID, AdoptFrom, AdoptSeen and Warnings are set only for an adopt: the id
	// to write, the registry entry it came from, what the vault's own history
	// says about it, and the non-refusal findings.
	AdoptID   string   `json:"adopt_id,omitempty"`
	AdoptFrom string   `json:"adopt_from,omitempty"`
	AdoptSeen string   `json:"adopt_seen,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
	Digest    string   `json:"digest"`
	// Command is the exact real-run command line, with --expect filled in.
	Command string `json:"command"`
	// dests are the raw destinations the digest binds and the pre-push guard
	// compares. Never marshalled, never printed.
	dests []RemoteDestination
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
	plan := &VaultIdentityPlan{Path: root, Name: req.Name, Files: []string{identityStampRel, vaultManifestRel},
		AdoptID: req.AdoptID, AdoptFrom: req.AdoptLabel, Warnings: req.adoptWarnings}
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
		plan.Digest = identityDigest(plan, nil, nil, nil, req.Rehearsal)
		return plan, nil
	}
	// Returned alone, not listed among the refusals: the others are read from a
	// state that is not settled.
	if err := refuseUnfinishedCommit(root, "back-fill the vault identity", outcomeUnchanged); err != nil {
		return nil, err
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
		switch {
		case req.AdoptID == "":
			refuse("%s already carries the vault id %s: the id is minted once", vaultManifestRel, m.ID)
		case m.ID == req.AdoptID:
			refuse("%s already carries the registry's vault id %s: there is nothing to adopt", vaultManifestRel, m.ID)
		default:
			refuse("%s carries the vault id %s, but the registry caches %s: adopt only fills a missing id and never changes one. "+
				"If the vault moved, use `vp vault register <new path> --relocate <label>`; if you accept this as a different vault, "+
				"unregister the entry and register it again", vaultManifestRel, m.ID, req.AdoptID)
		}
	} else if req.AdoptID != "" && m.Name != "" && req.Name != "" && m.Name != req.Name {
		refuse("%s names the vault %q, and an adopt never renames it: drop --name or pass %s", vaultManifestRel, m.Name, m.Name)
	} else if req.AdoptID == "" {
		// A backfill that would mint an id for a vault the host registry caches an
		// id for. Adopt is the remedy and is never guarded. This is reached under
		// the root lock and after read-only probes; nothing has been written.
		if msg := backfillGuard(root); msg != "" {
			refuse("%s", msg)
		}
	}
	plan.Branch = branchOrMain(root)
	head, herr := gitCmd(root, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}")
	if herr != nil {
		refuse("read HEAD: %v", herr)
	}
	plan.Head = head

	// The shared proof (clean, level with every remote, reachable), the same one
	// `vp init` runs before it writes the vault. The cleanliness half excludes
	// vp's own lock sidecars: the lock this plan holds creates one.
	remotes, tips, levelRefusals := VaultLevelRefusals(root, plan.Branch, head)
	plan.Remotes = remotes
	plan.Refusals = append(plan.Refusals, levelRefusals...)
	// Where the commit will be PUBLISHED: each remote's effective fetch and push
	// destination. A tip says what a remote holds, not where `git push <name>`
	// goes, so the digest binds both.
	var dests []RemoteDestination
	if len(remotes) > 0 {
		var derr error
		if dests, derr = RemoteDestinations(root, remotes); derr != nil {
			refuse("%v", derr)
			dests = nil
		}
		plan.dests = dests
		for _, d := range dests {
			plan.Destinations = append(plan.Destinations, d.View())
		}
	}
	switch {
	case len(remotes) == 0 && !req.Rehearsal:
		refuse("%s has no remote: a live vault must have its remotes, because the backfill is a published commit. "+
			"To rehearse on a remote-stripped copy, pass --rehearsal (it only permits a local commit)", root)
	case len(remotes) > 0 && req.Rehearsal:
		refuse("--rehearsal is only for a vault with no remote; %s has: %s", root, strings.Join(remotes, ", "))
	}
	for _, rt := range tips {
		r, tip, _ := strings.Cut(rt, "=")
		if head == "" || tip != head {
			continue // already refused above as unlevel
		}
		if err := remoteTipHasNoIdentity(root, r, plan.Branch, tip); err != nil {
			refuse("%v", err)
		}
	}

	// An adopt writes an id the REGISTRY cached, so before it does, the vault's own
	// history must show that id once lived in this manifest: the cache alone cannot
	// tell this vault from a stranger's disk at the same path. Only for a vault
	// that holds no id (the existing-id refusals above are the answer otherwise).
	if req.AdoptID != "" && err == nil && m.ID == "" {
		introduced, dropped, herr := vaultIDHistory(root, req.AdoptID)
		if herr != nil {
			refuse("%v", herr)
		} else {
			plan.AdoptSeen = historyText(introduced, dropped)
		}
	}

	var manifestBytes []byte
	if b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(vaultManifestRel))); err == nil {
		manifestBytes = b
	}
	plan.Digest = identityDigest(plan, manifestBytes, tips, dests, req.Rehearsal)
	plan.Command = identityCommandLine(root, req.Name, plan.Digest, req.Rehearsal, req.AdoptID != "")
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
// against, the name, the current manifest bytes, every remote's tip and, where
// the commit is PUBLISHED, every remote's effective fetch and push destination.
//
// The layout is versioned: `vault-id/2` when a remote exists (it carries the
// destinations), and `vault-id/1`, byte for byte as before, when none does (a
// rehearsal), so a rehearsal digest is unchanged.
func identityDigest(plan *VaultIdentityPlan, manifest []byte, tips []string, dests []RemoteDestination, rehearsal bool) string {
	h := sha256.New()
	layout := "vault-id/1"
	if len(dests) > 0 {
		layout = "vault-id/2"
	}
	fmt.Fprintf(h, layout+"\nhead=%s\nname=%s\nbranch=%s\nrehearsal=%t\nmanifest=%x\n", plan.Head, plan.Name, plan.Branch, rehearsal, manifest)
	for _, t := range tips {
		fmt.Fprintf(h, "tip=%s\n", t)
	}
	writeDestinations(h, dests)
	// Only an adopt binds the id it will write, so every backfill digest is
	// byte-identical to what it was before adopt existed.
	if plan.AdoptID != "" {
		fmt.Fprintf(h, "adopt=%s\n", plan.AdoptID)
	}
	return "v1:" + hex.EncodeToString(h.Sum(nil))[:16]
}

// writeDestinations hashes each remote's destinations, UNREDACTED, in publish
// order. The NUL and LF delimiters are unambiguous because RemoteDestinations
// refuses any control character in a destination before it gets here.
func writeDestinations(w io.Writer, dests []RemoteDestination) {
	for _, d := range dests {
		fmt.Fprintf(w, "dest=%s", d.Remote)
		for _, u := range d.Fetch {
			fmt.Fprintf(w, "\x00fetch=%s", u)
		}
		for _, u := range d.Push {
			fmt.Fprintf(w, "\x00push=%s", u)
		}
		fmt.Fprint(w, "\n")
	}
}

// identityPushGuard is the pre-push check: it re-resolves one remote's
// destinations and refuses if they are not the planned ones, naming both.
func identityPushGuard(root string, planned []RemoteDestination) func(remote string) error {
	return func(remote string) error {
		var want *RemoteDestination
		for i := range planned {
			if planned[i].Remote == remote {
				want = &planned[i]
			}
		}
		if want == nil {
			return fmt.Errorf("refusing to push to remote %s: it was not in the plan", remote)
		}
		now, err := remoteDestination(root, remote)
		if err != nil {
			return fmt.Errorf("refusing to push to remote %s: cannot re-read its destination: %w", remote, err)
		}
		if !sameDestination(*want, now) {
			return fmt.Errorf("refusing to push to remote %s: its destination changed after the plan.\n  planned: %s\n  now:     %s",
				remote, want.View(), now.View())
		}
		return nil
	}
}

// identityCommandLine is the exact real-run command line: it names the selected
// vault (--vault), so pasting it acts on the vault that was planned and not on
// the configured default, and --rehearsal when that is what was planned.
func identityCommandLine(root, name, digest string, rehearsal, adopt bool) string {
	if adopt {
		parts := []string{"vp", "vault", "register", shellQuote(root), "--adopt-id"}
		if name != "" {
			parts = append(parts, "--name", shellQuote(name))
		}
		return strings.Join(append(parts, "--expect", shellQuote(digest)), " ")
	}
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

	// A backfill and an adopt keep DIFFERENT markers: a pending marker of the other
	// command is refused here, before any redo and before any push.
	markerCommand := identityCommand
	if req.AdoptID != "" {
		markerCommand = identityAdoptCommand
	}
	if m, found, _ := readLifecycleMarker(root); found {
		if m.Command != markerCommand {
			return nil, refuseOnLifecyclePendingStrict(root)
		}
		// A redo publishes the unfinished run's commit whatever id it holds. For an
		// adopt that commit must hold the id the registry caches NOW, or nothing is
		// pushed (the registry may have changed since the interrupted run).
		if req.AdoptID != "" {
			if err := checkPendingAdopt(root, m, req.AdoptID); err != nil {
				return nil, err
			}
		}
		remotes, err := lifecycleRemoteOrder(root)
		if err != nil {
			return nil, err
		}
		out, rm, err := redoLifecycle(held, markerCommand, branchOrMain(root), remotes, identityRollback(root))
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
		return res, fmt.Errorf("refusing: the plan's digest is %s, not the --expect %s: something changed since the dry run; run the dry run again.%s",
			plan.Digest, req.Expect, destinationsNow(plan))
	}

	runID, err := newRunID()
	if err != nil {
		return res, err
	}
	m := lifecycleMarker{Command: markerCommand, RunID: runID, Parent: plan.Head, Rerun: plan.Command}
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

	id := req.AdoptID
	if id == "" {
		id = surface.NewVaultID()
	}
	res.ID = id
	// Stamp first, then id. A failed stamp write returns before the manifest is
	// touched, and the rollback restores whatever was written.
	if err := surface.StampThenIdentify(root, surface.MCPSurfaceVersion, id, req.Name, surface.WriterFingerprint(root)); err != nil {
		return res, abandon(err)
	}
	if head, herr := gitCmd(root, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}"); herr != nil || head != plan.Head {
		return res, abandon(fmt.Errorf("HEAD moved from %s while the backfill was prepared", shortSHA(plan.Head)))
	}
	// Again, immediately before the index is touched.
	if err := refuseUnfinishedCommit(root, "back-fill the vault identity", outcomeUnchanged); err != nil {
		return res, abandon(err)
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
	if req.AdoptID != "" {
		msg = "vault id: adopt the registry's vault id (" + req.Name + ")"
	}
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
		if err := exactPublishGuarded(held, plan.Branch, plan.Remotes, m, rollback, false, identityPushGuard(root, plan.dests)); err != nil {
			return res, err
		}
	} else if err := clearLifecycleMarker(held, runID); err != nil {
		return res, err
	}
	res.Undo = identityUndoLines(root, commit, plan.Remotes, plan.Branch)
	return res, nil
}

// destinationsNow is the tail of a digest-mismatch refusal: each remote's
// CURRENT destinations (redacted), and a pointer at the dry run's own lines. The
// digest is a hash, so the dry run's values cannot be recovered from it.
func destinationsNow(plan *VaultIdentityPlan) string {
	if len(plan.Destinations) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nDestinations now:")
	for _, v := range plan.Destinations {
		b.WriteString("\n  " + v.Remote + "  " + v.String())
	}
	b.WriteString("\nCompare these with the \"Destinations:\" lines your dry run printed: a changed url, pushurl, insteadOf or " +
		"pushInsteadOf, or an added push URL, changes the digest even when every tip is unchanged.")
	return b.String()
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
