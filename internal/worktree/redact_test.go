// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package worktree

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A failing git that names a credentialed URL (a lazy fetch during `worktree
// add` would) must not put it in runGit's output or error.
func TestRunGitFailureIsRedacted(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"fatal: unable to access 'https://u:FAKE@h.invalid/r?token=FAKE/'\" >&2; exit 128\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := runGit(t.TempDir(), "worktree", "add", "x")
	if err == nil {
		t.Fatal("the stub git succeeded")
	}
	for what, text := range map[string]string{"output": out, "error": err.Error()} {
		if strings.Contains(text, "FAKE") || !strings.Contains(text, "h.invalid/r") {
			t.Errorf("%s: %s", what, text)
		}
	}
}

// A network command through runGit withholds git's text for a flagged URL.
func TestRunGitWithholdsAFlaggedRemote(t *testing.T) {
	dir := t.TempDir()
	out, err := runGit(dir, "ls-remote", "ssh://u%3AFAKE@h.invalid?x=1")
	if all := out + fmt.Sprint(err); err == nil || strings.Contains(all, "FAKE") || !strings.Contains(all, "git output withheld") {
		t.Errorf("%s", all)
	}
}
