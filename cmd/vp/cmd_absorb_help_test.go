// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"strings"
	"testing"
)

// The help must not promise to rewrite every source: a git-tracked source is the
// team's and is left untouched (internal/absorb/planner.go: Tracked; writer.go
// refuses to rewrite one). Mutation: restore the old unconditional sentence and
// the tracked-source assertion fails.
func TestAbsorbHelpSaysATrackedSourceIsLeftUntouched(t *testing.T) {
	d := cmdAbsorb().Description
	for _, want := range []string{
		"Source files that git does not track are rewritten",
		"A source file that git tracks is a shared team file",
		"left untouched",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("absorb help lacks %q:\n%s", want, d)
		}
	}
	if strings.Contains(d, "Source files are rewritten") {
		t.Errorf("absorb help still says every source is rewritten:\n%s", d)
	}
}
