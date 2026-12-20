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
	launchIngester(launch, vaultRoot, projectSlug, firstSHA, owned, commitOnly, "")
}

// launchIngester is LaunchArchiveIngester plus the optional receipt hand-off:
// a non-empty receiptManifest adds `--receipt-manifest REL`, which tells the
// child to write that archive's receipt (retrying for up to 30 s) before it
// commits and ingests. REL must also be one of owned; the child refuses it
// otherwise.
func launchIngester(launch detachlaunch.LaunchFunc, vaultRoot, projectSlug, firstSHA string, owned []string, commitOnly bool, receiptManifest string) {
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
	if receiptManifest != "" {
		args = append(args, "--receipt-manifest", receiptManifest)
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
//   - archive ok, receipt ok: the usual drain (--first), carrying --owned when
//     there are any;
//   - archive ok, receipt FAILED (LaunchReceiptFollowUp): the same drain plus
//     --receipt-manifest, so the child writes the receipt itself (30 s of
//     retries, no hook ceiling), commits it with the pair, then ingests. This
//     used to be --commit-only, which committed a bare pair and wrote nothing;
//   - owned non-empty but no ingest wanted (the archive failed): a --commit-only
//     child, so the artifacts are still committed without a drain racing a
//     missing note;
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

// LaunchReceiptFollowUp is the receipt-failed row of the launch matrix: the
// archive pair is on disk and the hook could not write the receipt inside its
// budget. It launches the drain with --first, every --owned path, and
// --receipt-manifest manifestRel (vault-relative; it is added to the owned list
// if the hook's set somehow lacks it, because the child refuses a manifest that
// is not owned).
//
// owned is passed even when the host opted out of committing capture
// artifacts: the receipt is not a commit and must still be written, and the
// child's own commit step (CommitOwnedCaptureArtifacts) re-checks that opt-in
// and leaves the files uncommitted.
func LaunchReceiptFollowUp(launch detachlaunch.LaunchFunc, vaultRoot, projectSlug, firstSHA, manifestRel string, owned *OwnedSet) {
	if launch == nil || manifestRel == "" {
		return
	}
	var paths []string
	if owned != nil {
		paths = owned.Paths()
	}
	has := false
	for _, p := range paths {
		has = has || p == manifestRel
	}
	if !has {
		paths = append(paths, manifestRel)
	}
	launchIngester(launch, vaultRoot, projectSlug, firstSHA, paths, false, manifestRel)
}
