// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// lockSidecarRel is the one directory vp's advisory-lock sidecars live in.
const lockSidecarRel = ".vp-locks"

// lockSidecarName matches the two sidecar files vaultlock creates under
// lockSidecarRel: the GC coordination file ".gc" and a hash-named
// "<64 lowercase hex>.lock". Anything else under that directory is NOT vp's
// artifact and stays dirt.
var lockSidecarName = regexp.MustCompile(`^(\.gc|[0-9a-f]{64}\.lock)$`)

// isLockSidecar reports whether the vault-relative, slash-separated path is one
// of vp's host-local lock sidecars.
func isLockSidecar(rel string) bool {
	dir, name, ok := strings.Cut(rel, "/")
	return ok && dir == lockSidecarRel && lockSidecarName.MatchString(name)
}

// VaultDirtExcludingLocks is the ONE cleanliness proof for a lifecycle-style
// write to a vault: the `git status` entries of the work tree, minus vp's own
// host-local lock sidecars (".vp-locks/.gc" and ".vp-locks/<hash>.lock").
//
// 🔴 WHY THE EXCLUSION. Taking the vault root lock creates those sidecars, and
// only a CANONICAL .gitignore ignores them. On a vault whose .gitignore predates
// that line, the lock a planner takes would show its own sidecar as an untracked
// file and refuse a clean vault. The exclusion is deliberately narrow: another
// file under .vp-locks/, or a lock-looking name anywhere else, is real dirt.
//
// A path that is not in a git work tree returns no dirt (as HasUncommittedChanges
// does). Each entry is the raw porcelain "XY path" text.
func VaultDirtExcludingLocks(vaultPath string) ([]string, error) {
	if _, err := gitCmd(vaultPath, 5*time.Second, "rev-parse", "--is-inside-work-tree"); err != nil {
		return nil, nil
	}
	out, _, err := gitCmdStdin(vaultPath, 10*time.Second, "", "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}
	var dirt []string
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		e := fields[i]
		if len(e) < 4 {
			continue
		}
		xy, path := e[:2], e[3:]
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			i++ // the rename's source path is the next field
		}
		if xy == "??" && isLockSidecar(path) {
			continue
		}
		dirt = append(dirt, e)
	}
	return dirt, nil
}

// VaultLevelRefusals is the proof every WRITE to a vault's shared history owes:
// the work tree is clean (VaultDirtExcludingLocks), HEAD is level with every
// remote's live tip, and every remote is reachable. It returns the remotes it
// found (in publish order), their "remote=tip" pairs and every refusal; an empty
// refusal list is a pass. It writes nothing. A vault with no remote has nothing
// to be level with and passes (a caller that requires a remote says so itself).
//
// It is the shared body of the identity back-fill's plan, `vp init`'s preflight
// and `vp init`'s write-time proof, so the three cannot disagree.
func VaultLevelRefusals(root, branch, head string) (remotes, tips, refusals []string) {
	refuse := func(format string, a ...any) { refusals = append(refusals, fmt.Sprintf(format, a...)) }
	if dirt, err := VaultDirtExcludingLocks(root); err != nil {
		refuse("cannot tell whether the vault is clean: %v", err)
	} else if len(dirt) > 0 {
		refuse("the vault has uncommitted changes (%s); commit or tidy them first (`vp vault tidy`)", dirtSummary(dirt))
	}
	rs, rerr := lifecycleRemoteOrder(root)
	if rerr != nil {
		refuse("%v", rerr)
		return nil, nil, refusals
	}
	remotes = rs
	for _, r := range remotes {
		tip, terr := liveTip(root, r, branch)
		if terr != nil {
			refuse("%v", terr)
			continue
		}
		tips = append(tips, r+"="+tip)
		if head != "" && tip != head {
			refuse("%s/%s is %s, HEAD is %s: pull or push first (`vp vault sync`), so that nothing unseen or unpushed exists",
				r, branch, shortSHA(tip), shortSHA(head))
		}
	}
	return remotes, tips, refusals
}

func dirtSummary(dirt []string) string {
	const max = 3
	if len(dirt) <= max {
		return strings.Join(dirt, ", ")
	}
	return strings.Join(dirt[:max], ", ") + fmt.Sprintf(", and %d more", len(dirt)-max)
}
