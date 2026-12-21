// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package project

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/gitproc/gitproctest"
)

// Each deadline-bearing git call in this package runs through gitproc; see
// internal/storage's TestDeadlineBearingGitSitesRunThroughGitproc.
func TestGitSitesRunThroughGitproc(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(repo, ".vibe-palace.toml")
	if err := os.WriteFile(marker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		name string
		call func()
	}{
		{"removedSlugGitOut", func() { _, _ = removedSlugGitOut(context.Background(), repo, "status") }},
		{"IsTrackedMarker", func() { _, _ = IsTrackedMarker(marker) }},
		{"gitRemoteName", func() { _, _, _ = gitRemoteName(repo) }},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			gitproctest.Row(t, gitproctest.Stall(t, "", ""), r.call)
		})
	}
}
