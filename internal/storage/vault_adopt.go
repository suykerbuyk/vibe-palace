// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// `vp vault register --adopt-id` (task vault-register-adopt-id, R3b; ADR-018
// Decision 2).
//
// A registered vault whose vault.toml lost its id (an older writer re-encoded the
// manifest) is refused when opened: the host registry caches the id and the vault
// no longer holds it. Adopt writes the CACHED id back. It is the identity
// backfill (vault_identity.go) with the id taken from the registry instead of
// minted, so it inherits every safeguard of the backfill and adds none of its
// own writer. This file holds what is new: choosing the cached id (read-only),
// the evidence that the id once lived in THIS vault, and the check that a pending
// adopt carries the id the registry caches now.

// ResolveVaultAdopt turns a request into an adopt request for the vault at root:
// it reads the host registry (and writes nothing, ever), refuses unless the
// registry names exactly one cached id for this path, and returns the request
// with AdoptID set. The plan and the real run each call it, so an id changed in
// the host config between a dry run and the real run changes the digest.
//
// The registry must pass the FULL open-time gate first (checkRegistryInvariant:
// the entry invariants and vault_path equal to the default entry): an id is not
// taken from a registry the resolver itself would refuse.
func ResolveVaultAdopt(root string, req VaultIdentityRequest) (VaultIdentityRequest, error) {
	st, err := registryOnlyState()
	if err != nil {
		return req, fmt.Errorf("refusing to adopt the vault id: the host config cannot be read: %w", err)
	}
	if len(st.Registry) == 0 {
		return req, errors.New("refusing to adopt the vault id: the host registry has no [vaults] entries, so there is no cached id to adopt. " +
			"A vault that never had an id is given one with `vp vault id --backfill`")
	}
	if err := checkRegistryInvariant(st); err != nil {
		return req, fmt.Errorf("refusing to adopt the vault id: %w", err)
	}
	id, label, warnings, err := registryCachedID(st, root, readVaultFacts)
	if err != nil {
		return req, err
	}
	req.AdoptID, req.AdoptLabel, req.adoptWarnings = id, label, warnings
	// The shared name is already in the manifest when only the id was lost; take it.
	// It is never derived from the registry label (a label is host-local).
	if req.Name == "" {
		if m, merr := surface.ReadVaultManifest(root); merr == nil && m.Name != "" && surface.ValidateVaultName(m.Name) == nil {
			req.Name = m.Name
		}
	}
	return req, nil
}

// registryEntriesAt is the one definition of "the registry entries for this
// path": an entry matches when its path (a `~/` spelling expanded, an absolute
// path required) names root, compared by sameVaultRoot. An entry whose path is
// not absolute never matches. It is pure over st: no vault file, no git. Adopt
// (registryCachedID) and the backfill guard (refuseBackfillOverRegistryID) share
// it, so they cannot disagree about which entry owns a vault.
func registryEntriesAt(st hostState, root string) []RegistryConfigEntry {
	var matches []RegistryConfigEntry
	for _, e := range st.Registry {
		er, perr := bindingTargetPath(e.Path)
		if perr != nil || !sameVaultRoot(er, root) {
			continue
		}
		matches = append(matches, e)
	}
	return matches
}

// registryCachedID selects, by PATH, the id the registry caches for the vault at
// root. It is pure over the host state it is given (facts reads other known
// vaults' manifests for the shared-id census and nothing else). A refusal says
// what is wrong and what to do; warnings are findings that do not refuse.
func registryCachedID(st hostState, root string, facts factsFunc) (id, label string, warnings []string, err error) {
	refuse := func(format string, a ...any) (string, string, []string, error) {
		return "", "", nil, fmt.Errorf("refusing to adopt the vault id of %s: %s", root, fmt.Sprintf(format, a...))
	}
	matches := registryEntriesAt(st, root)
	switch {
	case len(matches) == 0:
		return refuse("the registry has no entry for this path, so there is no cached id to adopt (register it first with `vp vault register`, " +
			"or use `vp vault id --backfill` for a vault that never had an id)")
	case len(matches) > 1:
		return refuse("the registry has %d entries for this path (%s and %s): it is ambiguous which cache to trust", len(matches), matches[0].Label, matches[1].Label)
	}
	e := matches[0]
	switch {
	case e.Mirror:
		return refuse("the entry %q is a mirror, and a mirror is never a write target: adopt into its primary", e.Label)
	case e.ID == "":
		return refuse("the entry %q caches no id, so there is nothing to adopt", e.Label)
	}
	for _, k := range knownPaths(st, facts) {
		if sameVaultRoot(k.Root, root) || k.ID != e.ID {
			continue
		}
		if k.Mirror {
			warnings = append(warnings, fmt.Sprintf("the mirror %q (%s) holds the same id and may carry a newer manifest: consider `vp vault pull` there first", k.Label, k.Written))
			continue
		}
		return refuse("another path, %s, also holds id %s as a primary: two primaries for one id. Resolve that first (register one as a mirror, or unregister it)", k.Written, e.ID)
	}
	return e.ID, e.Label, warnings, nil
}

// historyText is the plan's one-line account of the id's history evidence.
func historyText(introduced, dropped string) string {
	if introduced == dropped {
		return "the id changes in this vault's vault.toml at " + shortSHA(introduced)
	}
	return fmt.Sprintf("introduced in %s, dropped by %s", shortSHA(introduced), shortSHA(dropped))
}

// gitVersionProbe reports `git --version` for the vault. It is a seam: the
// unsupported-git refusal is tested with a stub.
var gitVersionProbe = func(root string) (string, error) {
	return gitCmd(root, 10*time.Second, "--version")
}

var gitVersionRE = regexp.MustCompile(`(\d+)\.(\d+)`)

// gitHonoursNoLazyFetch reports whether this git acts on GIT_NO_LAZY_FETCH
// (2.45.0 and later). A version that cannot be read counts as "no".
func gitHonoursNoLazyFetch(root string) (bool, string) {
	out, err := gitVersionProbe(root)
	if err != nil {
		return false, "unknown"
	}
	m := gitVersionRE.FindStringSubmatch(out)
	if m == nil {
		return false, strings.TrimSpace(out)
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	return maj > 2 || (maj == 2 && min >= 45), m[0]
}

// vaultIsPartialClone reports whether the vault's object store can be missing
// objects git would fetch on its own: a promisor remote, or a partial-clone
// extension. A config read that fails other than "no such key" is an error and
// counts as partial (never as "complete").
func vaultIsPartialClone(root string) (bool, error) {
	out, err := gitCmd(root, 10*time.Second, "config", "--get-regexp", `^(remote\..*\.promisor|extensions\.partialclone)$`)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return false, nil // no such key
		}
		return true, err
	}
	for _, line := range strings.Split(out, "\n") {
		key, val, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch {
		case key == "extensions.partialclone" && val != "":
			return true, nil
		case strings.HasSuffix(key, ".promisor") && strings.EqualFold(val, "true"):
			return true, nil
		}
	}
	return false, nil
}

// vaultIDHistory is the evidence that id once lived in THIS vault's manifest.
//
// `git log -S<id>` lists the commits where the NUMBER OF OCCURRENCES of the string
// in the path changes. For an id that was dropped that is the commit that
// introduced it AND the commit that removed it, newest first: so dropped is the
// first line and introduced the last. It is not "the last commit that carried the
// id".
//
// Incomplete history is never proof. A shallow clone that shows no occurrence is
// refused (the occurrence may lie below the boundary; an occurrence that IS shown
// is affirmative evidence, because a boundary can hide history but cannot invent
// a match). A partial (promisor) clone is refused unless git can be told to leave
// missing objects alone (2.45+); with it, a missing blob makes the walk fail and
// the failure refuses. No object is ever fetched on the walk's behalf.
func vaultIDHistory(root, id string) (introduced, dropped string, err error) {
	partial, perr := vaultIsPartialClone(root)
	if partial {
		if perr != nil {
			return "", "", fmt.Errorf("the vault's clone type cannot be read (%v), so its history cannot be trusted to be complete", perr)
		}
		if ok, ver := gitHonoursNoLazyFetch(root); !ok {
			return "", "", fmt.Errorf("the vault is a partial (promisor) clone and git %s is older than 2.45, which cannot be told to leave missing objects alone: "+
				"the history walk could fetch objects into the vault by itself. Upgrade git, or make the history complete (a full clone), and retry", ver)
		}
	}
	shallow, serr := gitCmd(root, 10*time.Second, "rev-parse", "--is-shallow-repository")
	if serr != nil {
		return "", "", fmt.Errorf("read whether the vault's history is shallow: %w", serr)
	}
	out, lerr := gitCmdEnv(root, 30*time.Second, []string{snapshotNoLazyFetch},
		"log", "--format=%H", "-S"+id, "--", vaultManifestRel)
	if lerr != nil {
		return "", "", fmt.Errorf("the vault's manifest history cannot be read completely (a partial clone with objects missing?): %w. "+
			"Make the history complete (a full clone) and retry", lerr)
	}
	commits := strings.Fields(out)
	if len(commits) == 0 {
		if partial {
			return "", "", fmt.Errorf("the vault is a partial (promisor) clone and its manifest history shows no occurrence of the cached id, but objects may be missing, " +
				"so that cannot be taken as proof that it never lived here. Make the history complete (a full clone) and retry")
		}
		if shallow == "true" {
			return "", "", fmt.Errorf("the vault's history is shallow, so the id's absence cannot be taken as proof that it never lived here: "+
				"run `git -C %s fetch --unshallow`, then retry", root)
		}
		return "", "", fmt.Errorf("the cached id %s never appears in this vault's %s history: this may be a different vault than the one the entry was "+
			"registered for. If you accept it as the vault, unregister the entry and register it again", id, vaultManifestRel)
	}
	// `-S` counts occurrences of the STRING: a comment, another key's value or a
	// longer token that contains the id changes the count too. So a hit is not yet
	// evidence: the manifest at the introduction commit must ASSIGN the id (its id
	// field, parsed as checkPendingAdopt parses a manifest), never merely mention it.
	introduced, dropped = commits[len(commits)-1], commits[0]
	blob, berr := gitCmd(root, 10*time.Second, "show", introduced+":"+vaultManifestRel)
	if berr != nil {
		return "", "", fmt.Errorf("the manifest at %s, where the cached id first appears, cannot be read (%v), so that cannot be taken as proof it lived here", shortSHA(introduced), berr)
	}
	pm, perr := surface.ParseVaultManifest([]byte(blob))
	if perr != nil {
		return "", "", fmt.Errorf("the manifest at %s, where the cached id first appears, cannot be parsed (%v), so that cannot be taken as proof it lived here", shortSHA(introduced), perr)
	}
	if pm.ID != id {
		return "", "", fmt.Errorf("the cached id %s appears in this vault's %s history first at %s, but not as the manifest's id there (a comment, another key or part of a longer token): "+
			"that is not proof the id lived in this vault. If you accept this vault as the one the entry was registered for, unregister the entry and register it again", id, vaultManifestRel, shortSHA(introduced))
	}
	return introduced, dropped, nil
}

// checkPendingAdopt is the id check on a pending ADOPT marker, run before any
// redo, so nothing is pushed unless the unfinished run's commit carries the id
// the registry caches now. The commit is the marker's own; when the run died
// before recording it and HEAD is past the run's parent, HEAD (the redo adopts
// it only if it carries the run's trailer). A run that never committed has
// nothing to compare: the redo rolls it back.
func checkPendingAdopt(root string, m lifecycleMarker, want string) error {
	commit := m.Commit
	if commit == "" {
		head, err := gitCmd(root, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return fmt.Errorf("read HEAD: %w", err)
		}
		if head == m.Parent {
			return nil
		}
		commit = head
	}
	blob, err := gitCmd(root, 10*time.Second, "show", commit+":"+vaultManifestRel)
	if err != nil {
		return fmt.Errorf("refusing to resume the unfinished adopt: its commit %s has no readable %s (%v); nothing was pushed", shortSHA(commit), vaultManifestRel, err)
	}
	pm, err := surface.ParseVaultManifest([]byte(blob))
	if err != nil {
		return fmt.Errorf("refusing to resume the unfinished adopt: the manifest in %s cannot be parsed (%v); nothing was pushed", shortSHA(commit), err)
	}
	if pm.ID != want {
		got := pm.ID
		if got == "" {
			got = "no id"
		}
		return fmt.Errorf("refusing to resume the unfinished adopt: its commit %s carries %s but the registry caches %s now; nothing was pushed. "+
			"Fix the registry, or undo the unpublished commit by hand (the marker names the run: %s)", shortSHA(commit), got, want, m.Rerun)
	}
	return nil
}
