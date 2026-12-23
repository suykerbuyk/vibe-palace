// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"fmt"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

const vaultGitStateRow = "Vault git state"

// CheckVaultGitState reports a vault left mid-merge, mid-cherry-pick,
// mid-revert, mid-rebase, mid-sequence or with unmerged files (Fail), and an
// old index.lock (Info: age cannot show that no process holds it). A merge young
// enough to be a running vp pull is Info with no recovery steps. It repairs
// nothing. A probe that fails is Info, never Pass.
func CheckVaultGitState(vaultRoot string) Result {
	r := Result{Name: vaultGitStateRow}
	if vaultRoot == "" {
		r.Status = Skip
		r.Summary = "no vault configured"
		return r
	}
	s, skip, err := storage.InspectVaultGitState(vaultRoot)
	switch {
	case err != nil:
		r.Status = Info
		r.Summary = fmt.Sprintf("cannot tell whether a git operation is in progress: %v", err)
		return r
	case skip != "":
		r.Status = Skip
		r.Summary = skip
		return r
	}

	aged := s.LockAged()
	young := s.LockPath != "" && !aged
	youngLine := fmt.Sprintf("index.lock present (%s old): a git command may be running", s.LockAge.Round(time.Second))
	agedLine := fmt.Sprintf("index.lock is %s old; vp cannot tell whether a git process still holds it", s.LockAge.Round(time.Second))

	switch {
	case s.MergeMayBeRunning():
		r.Status = Info
		r.Summary = fmt.Sprintf("a merge started %s ago; a vp pull may still be running it: do not abort it, run this check again in a few minutes", s.MergeAge.Round(time.Second))
	case s.Kind != "":
		r.Status = Fail
		r.Summary = s.Title() + ": " + s.Blocks()
		r.Details = append(r.Details, "Make no vault write until this is resolved. vp changes none of it.")
		switch {
		case aged:
			r.Details = append(r.Details, "First the lock, which every command below needs gone: "+agedLine+".", s.LockGuidance())
		case young:
			r.Details = append(r.Details, youngLine+"; wait and run this check again before touching anything.")
		}
		rescue := "vp-rescue-" + time.Now().Format("20060102-150405")
		r.Details = append(r.Details, s.Recovery(vaultRoot, rescue)...)
	case aged:
		r.Status = Info
		r.Summary = agedLine
		r.Details = []string{s.LockGuidance()}
	case young:
		r.Status = Pass
		r.Summary = youngLine
	default:
		r.Status = Pass
		r.Summary = "no unfinished git operation, unmerged file or old index.lock"
	}
	return r
}
