// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	"fmt"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// The vault_git_state words that are not a storage.GitState* kind.
const (
	// gitStateIndexLock: an old index.lock is the only finding.
	gitStateIndexLock = "index-lock"
	// gitStateUnknown: the probe failed, so the state is not known to be clean.
	gitStateUnknown = "unknown"
)

// vaultGitStateRead is how the alert names the reader that serves it in full.
const vaultGitStateRead = "Run `vp check --check vault-git-state`."

// computeVaultGitState returns the bootstrap's word for the vault's git state
// and its alert line, or "" and "" when there is nothing to say. A probe that
// fails says "unknown"; one that does not apply is silent. running reports a
// merge that may be a vp pull's own: no alert, and the uncommitted-changes
// alert is held back too, because the dirt MAY be that merge's.
func computeVaultGitState(vaultRoot string) (state, alert string, running bool) {
	s, skip, err := storage.InspectVaultGitState(vaultRoot)
	switch {
	case err != nil:
		return gitStateUnknown, vaultGitStateUnknownAlert, false
	case skip != "":
		return "", "", false
	case s.MergeMayBeRunning():
		return "", "", true
	}
	state, alert = vaultGitStateAlert(s)
	return state, alert, false
}

// vaultGitStateUnknownAlert carries none of git's error text: the line stays
// bounded, and the check row has the error.
const vaultGitStateUnknownAlert = "⚠ VAULT GIT STATE: vp cannot read the vault's git state. Make no vault write until it can. " + vaultGitStateRead

// vaultGitStateAlert renders the line. An operation fires it; so does an old
// lock, worded as unverified, since age cannot show that no process holds it.
func vaultGitStateAlert(s storage.VaultGitState) (state, alert string) {
	lock := ""
	if s.LockAged() {
		lock = fmt.Sprintf("index.lock is %s old and vp cannot tell whether a git process still holds it", s.LockAge.Round(time.Second))
	}
	switch {
	case s.Kind != "":
		// The unmerged title lists paths; the alert stays one bounded line.
		title := s.Title()
		if s.Kind == storage.GitStateUnmerged {
			title = fmt.Sprintf("the index holds %d unmerged file(s) with no operation marker", len(s.Unmerged))
		}
		if lock != "" {
			title += "; " + lock
		}
		return s.Kind, "🔴 VAULT GIT STATE: " + title + " — " + s.Blocks() + ". Make no vault write until a human resolves it. " + vaultGitStateRead
	case lock != "":
		return gitStateIndexLock, "⚠ VAULT GIT STATE (unverified): " + lock + ". Vault commits fail while it exists. " + vaultGitStateRead
	}
	return "", ""
}
