// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package onboard

import "testing"

// Every onboarding step must say what it may write: a step added to the table
// without an entry would be invisible to `vp init --dry-run`.
func TestPlannedPathsCoverEveryStep(t *testing.T) {
	got := PlannedPaths(Request{Slug: "p", ProjectDir: "/work/p"}, "/vault")
	steps := Steps()
	if len(got) != len(steps) {
		t.Fatalf("PlannedPaths has %d steps, table has %d", len(got), len(steps))
	}
	for i, sp := range got {
		if sp.Step != steps[i].Name {
			t.Errorf("step %d = %s, want %s", i, sp.Step, steps[i].Name)
		}
		if len(sp.Targets) == 0 {
			t.Errorf("step %s lists no paths", sp.Step)
		}
	}
}
