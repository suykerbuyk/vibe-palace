// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package departure

import (
	"context"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/gitproc/gitproctest"
)

// residueGitRun runs through gitproc; see internal/storage's
// TestDeadlineBearingGitSitesRunThroughGitproc.
func TestResidueGitRunsThroughGitproc(t *testing.T) {
	dir := t.TempDir()
	gitproctest.Row(t, gitproctest.Stall(t, "", ""), func() {
		_, _, _ = residueGitRun(context.Background(), dir, "status")
	})
}
