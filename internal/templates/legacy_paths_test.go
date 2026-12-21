// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package templates

import (
	"regexp"
	"strings"
	"testing"
)

// legacyPathRE finds a spelling of the pre-.vp layout in shipped text: the
// legacy worktree root `.wt` (as a whole word) and the ad hoc scratch dir
// `.build/chair`.
var legacyPathRE = regexp.MustCompile(`(^|[^\w])\.wt\b|\.build/chair`)

// legacyAllow lists, per shipped file, the EXACT substrings that may still name a
// legacy path: they are the lines that say a tree an older vp made under .wt/ is
// still managed, or the one held convention. Every other occurrence fails, so
// wrapped prose cannot defeat the lint, and an allowance that no longer matches
// anything fails too (a stale allowance is a hole).
var legacyAllow = map[string][]string{
	"commands/execute-plan.md": {"a tree an older vp made under `<root>/.wt/` stays managed"},
	"commands/wrap.md":         {"(or the legacy `<root>/.wt/`)"},
	"skills/epic-orchestrator/references/prompt-implement.md": {"-not -path './.wt/*'"},
	"skills/chair/references/worktrees-and-composer.md":       {"a tree an older vp put under `<root>/.wt/<name>`"},
	// HELD for the operator (task one-project-local-vp-dir-for-worktrees-and-scratch,
	// "U4 plan review rulings"): changing the chair's scratch convention is
	// operator-binding. Delete this allowance when that ruling lands.
	"skills/chair/references/dispatch-files-and-live-infra.md": {"`.build/chair/<unit>-brief.md`"},
}

// factualPointers are the shipped files whose worktree text follows from the
// ADR-017 amendment; each must name the new layout.
var factualPointers = map[string]string{
	"commands/execute-plan.md":                                ".vp/wt",
	"commands/wrap.md":                                        ".vp/wt",
	"skills/epic-orchestrator/SKILL.md":                       ".vp/wt",
	"skills/epic-orchestrator/references/prompt-implement.md": "-not -path './.vp/*'",
	"skills/chair/references/worktrees-and-composer.md":       ".vp/wt",
}

func TestShippedTextNamesNoLegacyWorktreePath(t *testing.T) {
	res, err := WalkEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]string{}
	for _, r := range res {
		byPath[r.RelPath] = string(r.Bytes)
		allowed := legacyAllow[r.RelPath]
		for i, line := range strings.Split(string(r.Bytes), "\n") {
			rest := line
			for _, a := range allowed {
				rest = strings.ReplaceAll(rest, a, "")
			}
			if legacyPathRE.MatchString(rest) {
				t.Errorf("%s:%d names a legacy path (.wt or .build/chair): %s", r.RelPath, i+1, strings.TrimSpace(line))
			}
		}
	}
	for file, allowed := range legacyAllow {
		for _, a := range allowed {
			if !strings.Contains(byPath[file], a) {
				t.Errorf("stale allowance: %s no longer contains %q", file, a)
			}
		}
	}
	for f, want := range factualPointers {
		if !strings.Contains(byPath[f], want) {
			t.Errorf("%s does not contain %q", f, want)
		}
	}
}
