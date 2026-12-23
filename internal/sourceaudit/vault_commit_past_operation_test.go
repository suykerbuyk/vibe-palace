// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package sourceaudit

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Five guarded committers clear the floor; the rest are the shapes the rule
// must report.
const vcpoTree = `package storage

func a(v string) { refuseUnfinishedCommit(v); stageAndCommitLocked(v) }
func b(v string) { refuseUnfinishedCommit(v); commitPathspec(v) }
func c(v string) { RefuseWriteToUnfinishedVault(v); commitOnlyPaths(v) }
func d(v string) { refuseUnfinishedCommit(v); commitOnlyPathsFor(v) }
func e(v string) { RefuseWriteToUnfinishedVault(v); gitCmd(v, 1, "commit") }

func stageAndCommitLocked(v string) { commitOnlyPathsFor(v) }
func healDerivedConflicts(v string) { gitCmd(v, 1, "commit", "--no-edit") }

func dropped(v string) { refuseOnPendingDepartures(v); stageAndCommitLocked(v) }
func late(v string)    { commitPathspec(v); refuseUnfinishedCommit(v) }
func raw(v string)     { gitCmdStdin(v, 1, "m", "commit", "-F", "-") }
`

func TestVaultCommitPastOperation_ReportsADroppedGuard(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "internal", "storage", "x.go")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(vcpoTree), 0o644); err != nil {
		t.Fatal(err)
	}
	findings, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var got []string
	for _, f := range findings {
		if f.Kind == KindVaultCommitPastOperation {
			got = append(got, f.Symbol)
		}
	}
	slices.Sort(got)
	want := []string{"storage.dropped", "storage.late", "storage.raw"}
	if !slices.Equal(got, want) {
		t.Errorf("findings = %q, want %q", got, want)
	}
}
