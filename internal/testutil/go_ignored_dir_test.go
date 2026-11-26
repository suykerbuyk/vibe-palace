// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testutil

import "testing"

// TestGoIgnoredDir pins the cmd/go package-pattern rule the repo-walking
// source sweeps prune by: a dot or underscore prefix, or testdata, is never
// compiled; an ordinary name — including an untracked new package — is read.
func TestGoIgnoredDir(t *testing.T) {
	for name, want := range map[string]bool{
		".git":           true,
		".wt":            true,
		".cache":         true,
		".chair-scratch": true,
		"_scratch":       true,
		"testdata":       true,
		"third_party":    true,
		"node_modules":   true,
		"internal":       false,
		"zzprobe":        false,
		"archive":        false,
		"vp":             false,
		"testdatax":      false,
	} {
		if got := GoIgnoredDir(name); got != want {
			t.Errorf("GoIgnoredDir(%q) = %v, want %v", name, got, want)
		}
	}
}
