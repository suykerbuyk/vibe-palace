// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package dedupe

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/vaultfs"
)

// victimFile is the only shape of path a cleanup may remove: a transcript
// manifest or blob directly inside a project's transcripts directory.
var victimFile = regexp.MustCompile(`^Projects/[^/]+/transcripts/[^/]+\.(manifest\.json|jsonl\.zst)$`)

// ErrNotAVictim is the guarded remover's refusal.
var ErrNotAVictim = errors.New("dedupe: refusing to remove a path that is not a planned victim file")

// victimSet is the set of vault-relative paths one run has planned to remove,
// each with the sha256 of the bytes the planner read.
type victimSet struct {
	sha map[string]string
}

func newVictimSet() *victimSet { return &victimSet{sha: map[string]string{}} }

func (s *victimSet) add(rel, sha string) { s.sha[rel] = sha }

// removeVictimFile is THE removal site of this package. EVERY deletion a cleanup
// makes goes through it, and TestRemovalCensus asserts that no other removal
// primitive (os.Remove, os.RemoveAll, os.Rename, vaultfs.Delete, vaultfs.Move,
// vaultfs.RemoveNoLock, vaultfs.RenameNoLock, or a subprocess) appears anywhere
// else in the package's code.
//
// It refuses, removing nothing, anything that is:
//   - a .bak or .new file (backups are local-only and unrecoverable: v1 never
//     deletes one, by any flag);
//   - not in the run's planned victim set;
//   - not a transcript manifest or blob of a project;
//   - not reached directly (a symlink component, a non-regular file): vaultfs.Delete
//     follows in-vault symlinks and would unlink the LINK'S TARGET, another
//     project's live archive, while the path-scoped commit named only the link.
//
// The direct-path check runs here, immediately before the remove, so a path
// swapped for a symlink after the plan was made is refused.
func removeVictimFile(root string, set *victimSet, rel string, before func(rel string)) error {
	if strings.HasSuffix(rel, ".bak") || strings.HasSuffix(rel, ".new") {
		return fmt.Errorf("%w: %s is a backup or stage file", ErrNotAVictim, rel)
	}
	sha, planned := set.sha[rel]
	if !planned {
		return fmt.Errorf("%w: %s is not in the plan", ErrNotAVictim, rel)
	}
	if !victimFile.MatchString(rel) {
		return fmt.Errorf("%w: %s is not a project transcript file", ErrNotAVictim, rel)
	}
	if before != nil {
		before(rel)
	}
	if err := vaultfs.CheckDirectPath(root, rel); err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	if _, err := vaultfs.Delete(root, rel, sha); err != nil {
		return fmt.Errorf("remove %s: %w", rel, err)
	}
	return nil
}
