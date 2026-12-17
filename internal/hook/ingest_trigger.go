// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package hook

import (
	"log/slog"
	"path/filepath"

	"github.com/suykerbuyk/vibe-palace/internal/detachlaunch"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// LaunchArchiveIngester spawns the DETACHED pending-archive drain for the
// archive a host hook has just created, and returns immediately. The hook never
// embeds the ingest: it only spawns and returns (ADR-014 decision 7).
//
// 🔴 firstSHA is a source_sha256, NEVER a path. `vp drain archives` validates
// --first and, when it is not a hash, logs "--first is not a source_sha256;
// ignored" and drains UNORDERED (cmd/vp/cmd_drain_archives.go). That is a
// silent downgrade — the command still succeeds — so passing a manifest path
// here produces no error anywhere and only shows up as a drain that did not
// prioritise the archive that triggered it. The hash makes a ledger this
// trigger creates leave its own archive out of the baseline set.
//
// A nil launch spawns nothing, which is the library/test default: a hook
// library test must never re-exec the test binary. See
// detachlaunch.ErrRefusedTestBinary for why that is a fork bomb and not merely
// untidy.
//
// Non-fatal in every branch. The archive and its receipt are already durable by
// the time this runs; a failure to START the indexer must not turn a successful
// capture into a failed hook, so the only report is one Warn.
//
// owned, when non-empty, is the list of vault-relative capture artifacts this
// hook run wrote. They travel as repeated `--owned` argv flags and the child
// commits exactly those (storage.CommitOwnedCaptureArtifacts) BEFORE it
// ingests; commitOnly skips the ingest. An empty firstSHA omits --first.
func LaunchArchiveIngester(launch detachlaunch.LaunchFunc, vaultRoot, projectSlug, firstSHA string, owned []string, commitOnly bool) {
	if launch == nil {
		return
	}
	args := []string{"drain", "archives", "--vault-root", vaultRoot, "--project", projectSlug}
	if firstSHA != "" {
		args = append(args, "--first", firstSHA)
	}
	for _, rel := range owned {
		args = append(args, "--owned", rel)
	}
	if commitOnly {
		args = append(args, "--commit-only")
	}
	logPath := filepath.Join(storage.NewVault(vaultRoot).VaultLocalDir(), "ingester.log")
	if _, err := launch("", args, logPath); err != nil {
		slog.Warn("hook: could not launch the archive ingester (non-fatal)",
			"project", projectSlug, "error", err)
	}
}

// LaunchCaptureFollowUp is the one place the launch matrix lives, shared by
// the Claude and Codex SessionEnd hooks:
//
//   - archive ok: the usual drain (--first), carrying --owned when there are any;
//   - owned non-empty but no ingest wanted (the archive failed, or the host's
//     receipt did): a --commit-only child, so the artifacts are still committed
//     without a drain racing a missing note;
//   - nothing owned and no archive: no launch.
//
// owned is dropped when the host has opted out of committing capture
// artifacts. The transcript-tier opt-in is NOT consulted here: the tier is
// applied inside the child's ingest, after the commit.
func LaunchCaptureFollowUp(launch detachlaunch.LaunchFunc, vaultRoot, projectSlug, firstSHA string, archiveOK bool, owned *OwnedSet) {
	if launch == nil {
		return
	}
	var paths []string
	if owned != nil {
		if list := owned.Paths(); len(list) > 0 && OptedIn() {
			paths = list
		}
	}
	switch {
	case archiveOK:
		LaunchArchiveIngester(launch, vaultRoot, projectSlug, firstSHA, paths, false)
	case len(paths) > 0:
		LaunchArchiveIngester(launch, vaultRoot, projectSlug, "", paths, true)
	}
}
