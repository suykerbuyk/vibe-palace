// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"strings"
	"testing"
)

func TestFirstSentence(t *testing.T) {
	rows := []struct{ in, want string }{
		{"Print version, commit, and build date. More text.", "Print version, commit, and build date."},
		{"Migrate files (CLAUDE.md, AGENTS.md). Then more.", "Migrate files (CLAUDE.md, AGENTS.md)."},
		{"Scan ~/.claude/plans/*.md and report. Next.", "Scan ~/.claude/plans/*.md and report."},
		{"Garbage-collect stale .vp-locks litter. Next.", "Garbage-collect stale .vp-locks litter."},
		{"Record [vaults.<label>] entry (v12.2.3). Next.", "Record [vaults.<label>] entry (v12.2.3)."},
		{"Remove an override (e.g. chair/references/x.md) now. Next.", "Remove an override (e.g. chair/references/x.md) now."},
		{"Use it, i.e. like so. Next.", "Use it, i.e. like so."},
		{"A sentence at the end.", "A sentence at the end."},
		{"Ends at a newline.\nSecond line.", "Ends at a newline."},
		{"No period at all", "No period at all"},
		{"Ends in a name.md", "Ends in a name.md"},
		{"", ""},
	}
	for _, r := range rows {
		if got := firstSentence(r.in); got != r.want {
			t.Errorf("firstSentence(%q) = %q, want %q", r.in, got, r.want)
		}
	}
}

// The three renderers that print a one-line summary must not cut it at a
// period inside a name. Mutation: restore strings.IndexByte(desc, '.') in any
// one of them and its assertion fails.
func TestSummariesAreNotCutAtAPeriodInsideAName(t *testing.T) {
	const desc = "Migrate agent files (CLAUDE.md, AGENTS.md) into the vault. Second sentence."
	const whole = "Migrate agent files (CLAUDE.md, AGENTS.md) into the vault."
	child := &Command{Name: "absorb", Synopsis: "vp absorb", Description: desc}
	parent := &Command{Name: "tools", Synopsis: "vp tools", Description: "Parent.", Subcommands: []string{"absorb"}}

	if out := FormatHelpWithSubs(parent, func(string) *Command { return child }); !strings.Contains(out, "      "+whole+"\n") {
		t.Errorf("subcommand listing cut the summary:\n%s", out)
	}
	if out := FormatManPage(parent, []*Command{child}, 1, "2026-01-01", "0"); !strings.Contains(out, "\n"+whole+"\n") {
		t.Errorf("man COMMANDS entry cut the summary:\n%s", out)
	}
	if out := FormatManPage(child, nil, 1, "2026-01-01", "0"); !strings.Contains(out, "vp absorb \\- "+strings.ToLower(strings.TrimSuffix(whole, "."))+"\n") {
		t.Errorf("man NAME line cut the summary:\n%s", out)
	}
	if out := FormatUsage([]*Command{{Name: "absorb", Description: desc}}, BuildInfo{}); !strings.Contains(out, "(CLAUDE.md, AGENTS.md)") {
		t.Errorf("top-level listing cut the summary:\n%s", out)
	}
}
