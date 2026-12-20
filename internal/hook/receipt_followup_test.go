// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package hook

import (
	"slices"
	"testing"
)

// The receipt-failed row of the launch matrix: the drain WITH --receipt-manifest,
// --first and every owned path, never --commit-only, even when the host opted
// out of committing (the receipt is not a commit; the child re-checks the
// opt-in before it commits).
func TestLaunchReceiptFollowUpCarriesTheReceiptDirective(t *testing.T) {
	const manifest = "Projects/demo/transcripts/2026-12-20-s1.manifest.json"
	launch, calls := newLaunchRecorder()
	owned := NewOwnedSet(t.TempDir(), "demo")
	owned.AddRel(manifest)
	owned.AddRel("Projects/demo/transcripts/2026-12-20-s1.jsonl.zst")

	LaunchReceiptFollowUp(launch, "/vault", "demo", "abc123", manifest, owned)

	if len(*calls) != 1 {
		t.Fatalf("%d launches, want 1", len(*calls))
	}
	args := (*calls)[0].args
	if slices.Contains(args, "--commit-only") {
		t.Errorf("a receipt hand-off must not be --commit-only: %v", args)
	}
	if v, _ := argValue(args, "--receipt-manifest"); v != manifest {
		t.Errorf("--receipt-manifest = %q, want %q", v, manifest)
	}
	if v, _ := argValue(args, "--first"); v != "abc123" {
		t.Errorf("--first = %q", v)
	}
	if n := countOwned(args, manifest); n != 1 {
		t.Errorf("manifest appears %d times in --owned, want 1", n)
	}
}

// The child refuses a manifest that is not owned, so the launcher guarantees it.
func TestLaunchReceiptFollowUpOwnsTheManifestItNames(t *testing.T) {
	const manifest = "Projects/demo/transcripts/2026-12-20-s1.manifest.json"
	launch, calls := newLaunchRecorder()
	LaunchReceiptFollowUp(launch, "/vault", "demo", "abc123", manifest, NewOwnedSet(t.TempDir(), "demo"))
	if len(*calls) != 1 || countOwned((*calls)[0].args, manifest) != 1 {
		t.Fatalf("calls = %v, want one launch that owns the manifest", *calls)
	}
}

func TestLaunchReceiptFollowUpNilLauncherOrNoManifestLaunchesNothing(t *testing.T) {
	LaunchReceiptFollowUp(nil, "/vault", "demo", "abc", "m", nil)
	launch, calls := newLaunchRecorder()
	LaunchReceiptFollowUp(launch, "/vault", "demo", "abc", "", nil)
	if len(*calls) != 0 {
		t.Fatalf("launched %d with no manifest", len(*calls))
	}
}

func countOwned(args []string, rel string) int {
	n := 0
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--owned" && args[i+1] == rel {
			n++
		}
	}
	return n
}
