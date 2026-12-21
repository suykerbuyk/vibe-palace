// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import "testing"

// GitPathIgnoreVerdicts names the deciding rule, judges a path by pattern even
// when it is tracked, treats a matching negation as NOT ignored, and returns an
// entry for every path asked about.
func TestGitPathIgnoreVerdicts(t *testing.T) {
	dir := initTestRepo(t)
	writeFile(t, dir, ".gitignore", "build/\n/.claude/\n*.log\n!keep.log\n")
	writeFile(t, dir, ".claude/settings.json", "{}\n")
	gitRun(t, dir, "add", "-f", "--", ".gitignore", ".claude/settings.json")
	gitRun(t, dir, "commit", "-q", "-m", "base")

	got, err := GitPathIgnoreVerdicts(dir, []string{
		"build/x", "keep.log", "x.log", "src/a.go", ".claude/settings.json", ":!magic",
	})
	if err != nil {
		t.Fatal(err)
	}
	if v := got["build/x"]; !v.Ignored || v.Source != ".gitignore" || v.Line != 1 || v.Pattern != "build/" {
		t.Errorf("build/x = %+v, want ignored by .gitignore:1 build/", v)
	}
	if v := got["keep.log"]; v.Ignored || v.Pattern != "!keep.log" || v.Line != 4 {
		t.Errorf("keep.log = %+v, want the negation at line 4, not ignored", v)
	}
	if v := got["x.log"]; !v.Ignored || v.Line != 3 {
		t.Errorf("x.log = %+v, want ignored by line 3", v)
	}
	if v := got["src/a.go"]; v != (IgnoreVerdict{}) {
		t.Errorf("src/a.go = %+v, want the zero verdict", v)
	}
	// --no-index: a TRACKED path is judged by pattern, so a broad rule that
	// covers a tracked file is visible here (GitPathIgnored would say "no").
	if v := got[".claude/settings.json"]; !v.Ignored {
		t.Errorf(".claude/settings.json = %+v, want judged by pattern (ignored)", v)
	}
	if v, ok := got[":!magic"]; !ok || v.Ignored {
		t.Errorf(":!magic = %+v present=%v, want a plain name, not ignored", v, ok)
	}
	if _, err := GitPathIgnoreVerdicts(dir, []string{""}); err == nil {
		t.Error("an empty path was accepted")
	}
}

// Edge cases of the -v -z record parser: names with spaces, an escaped "\!" (a
// literal bang, not a negation), a name holding a newline (a zero verdict that
// leaves later records aligned), a "./" spelling, and a batch that holds only a
// negation record.
func TestGitPathIgnoreVerdictsEdgeCases(t *testing.T) {
	dir := initTestRepo(t)
	writeFile(t, dir, ".gitignore", "*.log\n!keep.log\n\\!bang\n\"sp ace/\"\n")
	gitRun(t, dir, "add", "--", ".gitignore")
	gitRun(t, dir, "commit", "-q", "-m", "rules")

	got, err := GitPathIgnoreVerdicts(dir, []string{"a b.log", "!bang", "new\nline", "after.log", "./keep.log"})
	if err != nil {
		t.Fatal(err)
	}
	if v := got["a b.log"]; !v.Ignored || v.Pattern != "*.log" {
		t.Errorf("a name with a space = %+v, want ignored by *.log", v)
	}
	if v := got["!bang"]; !v.Ignored || v.Pattern != "\\!bang" {
		t.Errorf("escaped bang = %+v, want ignored (a literal !bang, not a negation)", v)
	}
	if v := got["new\nline"]; v != (IgnoreVerdict{}) {
		t.Errorf("a newline name = %+v, want the zero verdict", v)
	}
	if v := got["after.log"]; !v.Ignored || v.Pattern != "*.log" {
		t.Errorf("the record after a newline name misaligned: %+v", v)
	}

	only, err := GitPathIgnoreVerdicts(dir, []string{"keep.log"})
	if err != nil {
		t.Fatal(err)
	}
	if v := only["keep.log"]; v.Ignored || v.Pattern != "!keep.log" || v.Line != 2 {
		t.Errorf("a negation-only batch = %+v, want the negation, not ignored", v)
	}
}
