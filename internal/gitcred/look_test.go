// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package gitcred

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
)

const secretURL = "https://u:FAKE@h.invalid/r"

func repo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	git(t, dir, "init", "-q", "-b", "main")
	return dir
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitenv.SafeGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func look(dir string, argv ...string) Verdict { return Look(dir, gitenv.SafeGitEnv(), argv) }

// Each place git can take a URL from is read.
func TestLookReadsEverySource(t *testing.T) {
	file := func(t *testing.T, dir, rel, body string) {
		p := filepath.Join(dir, ".git", rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	config := func(kv ...string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			for i := 0; i < len(kv); i += 2 {
				git(t, dir, "config", "--add", kv[i], kv[i+1])
			}
		}
	}
	for name, tc := range map[string]struct {
		setup func(*testing.T, string)
		argv  []string
	}{
		"argument":           {nil, []string{"ls-remote", secretURL}},
		"argument after =":   {nil, []string{"push", "--repo=" + secretURL}},
		"url":                {config("remote.a.url", secretURL), []string{"fetch", "a"}},
		"second url":         {config("remote.a.url", "/x", "remote.a.url", secretURL), []string{"fetch"}},
		"pushurl":            {config("remote.a.url", "/x", "remote.a.pushurl", secretURL), []string{"push"}},
		"insteadOf":          {config("url.https://u:FAKE@h.invalid/.insteadOf", "s:", "remote.a.url", "s:r"), []string{"fetch"}},
		"insteadOf on arg":   {config("url.https://u:FAKE@h.invalid/.insteadOf", "s:"), []string{"ls-remote", "s:r"}},
		"rewrite to secret":  {config("url.u:.insteadOf", "s:", "remote.a.url", "s:FAKE@h.invalid:r"), []string{"fetch"}},
		"pushInsteadOf":      {config("url.https://u:FAKE@h.invalid/.pushInsteadOf", "s:", "remote.a.url", "s:r"), []string{"push"}},
		"branch remote":      {config("branch.main.remote", secretURL), []string{"pull"}},
		"branch pushremote":  {config("branch.main.pushremote", secretURL), []string{"push"}},
		"remote.pushdefault": {config("remote.pushdefault", secretURL), []string{"push"}},
		"submodule url":      {config("submodule.s.url", secretURL), []string{"fetch"}},
		"legacy remotes":     {func(t *testing.T, d string) { file(t, d, "remotes/old", "URL: "+secretURL+"\n") }, []string{"fetch", "old"}},
		"legacy branches":    {func(t *testing.T, d string) { file(t, d, "branches/br", secretURL+"\n") }, []string{"fetch", "br"}},
		"-c override":        {nil, []string{"-c", "remote.z.url=" + secretURL, "fetch", "z"}},
		// Two rules share a prefix; the second holds the credential.
		"second base of a prefix": {config("url./x/.insteadOf", "p:", "url.https://u:FAKE@h.invalid/.pushInsteadOf", "p:", "remote.a.url", "p:r"), []string{"push"}},
		// fetch still uses the raw URL a push rule rewrites away.
		"raw url beside its rewrite": {config("url./clean/.pushInsteadOf", "https://u:FAKE@h.invalid/", "remote.a.url", secretURL), []string{"fetch"}},
		"legacy Push line":           {func(t *testing.T, d string) { file(t, d, "remotes/old", "Push: https://h.invalid/r?t=FAKE\n") }, []string{"push", "old"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := repo(t)
			if tc.setup != nil {
				tc.setup(t, dir)
			}
			v := look(dir, tc.argv...)
			if v.notice == "" || strings.Contains(v.notice, "FAKE") || !strings.Contains(v.notice, "may carry a credential") {
				t.Errorf("notice %q", v.notice)
			}
		})
	}
}

// The lookup sees the command's own -C and environment.
func TestLookUsesTheCommandsDirAndEnv(t *testing.T) {
	dir := repo(t)
	git(t, dir, "config", "remote.a.url", secretURL)
	if v := Look("", gitenv.SafeGitEnv(), []string{"-C", dir, "fetch"}); v.notice == "" {
		t.Error("-C ignored")
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git", "remotes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "remotes", "old"), []byte("URL: ssh://u:FAKE@h.invalid/l\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "config", "--unset", "remote.a.url")
	if v := Look(filepath.Dir(dir), gitenv.SafeGitEnv(), []string{"-C", filepath.Base(dir), "fetch"}); v.notice == "" {
		t.Error("legacy file under a relative -C missed")
	}
	clean := repo(t)
	env := gitenv.SafeGitEnv("GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=remote.e.url", "GIT_CONFIG_VALUE_0="+secretURL)
	if v := Look(clean, env, []string{"fetch"}); v.notice == "" {
		t.Error("environment config ignored")
	}
}

func TestLookShowsCleanAndLocalCommands(t *testing.T) {
	dir := repo(t)
	git(t, dir, "config", "remote.a.url", "git@h.invalid:r")
	for _, argv := range [][]string{
		{"fetch", "a"},
		{"push", "a", "HEAD:refs/heads/a@b"},
		{"push", "a", "0123abc:refs/heads/a@b"},
		{"ls-remote", "a", "refs/heads/main"},
	} {
		if v := look(dir, argv...); v.notice != "" {
			t.Errorf("%v withheld: %s", argv, v.notice)
		}
	}
	// A local command is not looked at, whatever the repository holds.
	git(t, dir, "config", "remote.b.url", secretURL)
	for _, argv := range [][]string{{"show", "HEAD"}, {"remote", "-v"}, {"config", "--get", "remote.b.url"}, {"merge", "x"}} {
		if v := look(dir, argv...); v.notice != "" {
			t.Errorf("local %v looked at: %s", argv, v.notice)
		}
	}
}

func stub(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestLookFailsClosed(t *testing.T) {
	t.Run("config fails", func(t *testing.T) {
		stub(t, "exit 3")
		if v := look(t.TempDir(), "fetch"); !strings.Contains(v.notice, "could not read") {
			t.Errorf("notice %q", v.notice)
		}
	})
	t.Run("rev-parse is killed", func(t *testing.T) {
		old := lookupBudget
		lookupBudget = 300 * time.Millisecond
		t.Cleanup(func() { lookupBudget = old })
		stub(t, `case "$*" in *rev-parse*) exec sleep 30;; esac`)
		if v := look(t.TempDir(), "fetch"); !strings.Contains(v.notice, "timed out") {
			t.Errorf("notice %q", v.notice)
		}
	})
	// ONE budget for both calls: each alone fits it, the two together do not.
	t.Run("one shared budget", func(t *testing.T) {
		old := lookupBudget
		lookupBudget = 500 * time.Millisecond
		t.Cleanup(func() { lookupBudget = old })
		stub(t, "sleep 0.35")
		if v := look(t.TempDir(), "fetch"); !strings.Contains(v.notice, "timed out") {
			t.Errorf("notice %q", v.notice)
		}
	})
}

func TestApply(t *testing.T) {
	sha := strings.Repeat("a", 40)
	refs := "ref: refs/heads/main\tHEAD\n" + sha + "\tHEAD\n" + sha + "\trefs/tags/v1^{}\n" +
		strings.Repeat("b", 64) + "\trefs/heads/sha256"
	v := Verdict{notice: "N", subcommand: "ls-remote"}
	if out, _ := v.Apply("warning: FAKE\n"+refs, "x", "", false); out != refs {
		t.Errorf("ls-remote kept %q", out)
	}
	if out, detail := v.Apply("fatal: FAKE", "fatal: FAKE", "fatal: FAKE", true); out != "N" || detail != "N" {
		t.Errorf("failure: %q %q", out, detail)
	}
	if out, detail := v.Apply("", "", "", true); out != "" || detail != "" {
		t.Errorf("empty output became %q %q", out, detail)
	}
	if out, detail := (Verdict{}).Apply("r", "o", "d", true); out != "o" || detail != "d" {
		t.Errorf("zero verdict: %q %q", out, detail)
	}
}

// A -C value spelled like the subcommand is not the subcommand.
func TestLookSplitsAtTheSubcommandNotAnOptionValue(t *testing.T) {
	clean := repo(t)
	parent := filepath.Dir(clean)
	if err := os.Rename(clean, filepath.Join(parent, "fetch")); err != nil {
		t.Fatal(err)
	}
	git(t, filepath.Join(parent, "fetch"), "config", "remote.origin.url", "git@h.invalid:r")
	if v := Look(parent, gitenv.SafeGitEnv(), []string{"-C", "fetch", "fetch", "origin"}); v.notice != "" {
		t.Errorf("a clean repository was withheld: %s", v.notice)
	}
}

// Several -C apply in order, as git applies them.
func TestLookAppliesEveryDashC(t *testing.T) {
	dir := repo(t)
	for _, p := range []string{filepath.Join(dir, "a", "b"), filepath.Join(dir, ".git", "remotes")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "remotes", "old"), []byte("URL: "+secretURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := Look(filepath.Dir(dir), gitenv.SafeGitEnv(), []string{"-C", filepath.Base(dir), "-C", "a", "-C", "b", "fetch", "old"})
	if !strings.Contains(v.notice, "may carry") {
		t.Errorf("notice %q", v.notice)
	}
}

// A legacy file or directory that cannot be read withholds.
func TestLookFailsClosedOnUnreadableLegacyRemotes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 0 file")
	}
	for _, what := range []string{"file", "directory"} {
		t.Run(what, func(t *testing.T) {
			dir := repo(t)
			remotes := filepath.Join(dir, ".git", "remotes")
			if err := os.MkdirAll(remotes, 0o755); err != nil {
				t.Fatal(err)
			}
			old := filepath.Join(remotes, "old")
			if err := os.WriteFile(old, []byte("URL: /x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			locked := old
			if what == "directory" {
				locked = remotes
			}
			if err := os.Chmod(locked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
			if v := look(dir, "fetch"); !strings.Contains(v.notice, "could not read") {
				t.Errorf("notice %q", v.notice)
			}
		})
	}
}
