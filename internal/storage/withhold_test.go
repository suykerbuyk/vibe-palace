// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Forms git rewrites before printing: no rule over its text can mask them.
func TestRunnersWithholdRewrittenCredentials(t *testing.T) {
	noProxy(t)
	// Stand-in ssh: echoes every argument, as ssh's errors echo the user.
	t.Setenv("GIT_SSH_COMMAND", `f(){ for a; do echo "$a: Permission denied (publickey)." >&2; done; exit 255; }; f`)
	t.Setenv("GIT_SSH_VARIANT", "simple")
	dir := initTestRepo(t)
	for _, url := range []string{
		"git://u:p%40h.invalid/x",
		"git://user%40corp.invalid:FAKEPW@h.invalid/x",
		"git://u:FAKE%2FPW@h.invalid/x",
		"ssh://user%40corp.invalid:FAKEPW@h.invalid/x",
		"ssh://git%40corp.invalid:FAKEPW@h.invalid/x",
		"ssh://u:p%20FAKEPW@h.invalid/x",
		"ssh://u:FAKE%2FPW@h.invalid/x",
		"ssh://u:FAKE PW@h.invalid/x",
		"u:FA/KEPW@h.invalid:r",
		"https://127.0.0.1:1?t=FA@FAKEKE/x",
		"https://u:pa/FAKE@127.0.0.1:1/r",
	} {
		for name, run := range map[string]func() (string, error){
			"gitCmd push": func() (string, error) { return gitCmd(dir, time.Minute, "push", url, "main") },
			"lifecycle":   func() (string, error) { return lifecycleGit(dir, time.Minute, "ls-remote", url) },
			"stdin": func() (string, error) {
				o, _, err := gitCmdStdin(dir, time.Minute, "", "ls-remote", url)
				return o, err
			},
			"raw": func() (string, error) {
				o, err := lifecycleGitRaw(dir, time.Minute, "ls-remote", url)
				// stdout stays raw; only the failure's detail is git's text.
				if len(o) != 0 {
					return string(o), err
				}
				return "git output withheld", err
			},
		} {
			out, err := run()
			all := out + "\n" + fmt.Sprint(err)
			if err == nil || !strings.Contains(all, "git output withheld") {
				t.Errorf("%s %s: not withheld: %s", name, url, all)
			}
			for _, secret := range []string{"FAKE", "PW@", "u:p@", "KEPW"} {
				if strings.Contains(all, secret) {
					t.Errorf("%s %s leaks %q: %s", name, url, secret, all)
				}
			}
		}
	}
}

// With a flagged remote the parsed ref lines are exactly git's, and a clean
// repository's output is exactly git's.
func TestRunnersKeepRefsAndCleanOutput(t *testing.T) {
	dir := initTestRepo(t)
	bare := t.TempDir() + "/r?token=FAKEQ.git"
	gitRun(t, dir, "init", "-q", "--bare", "-b", "main", bare)
	gitRun(t, dir, "push", "-q", fileURL(bare), "main", "HEAD:refs/heads/a@b")
	gitRun(t, dir, "tag", "-a", "-m", "v", "v1")
	gitRun(t, dir, "push", "-q", fileURL(bare), "v1")
	direct := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = SafeGitEnv("GIT_TERMINAL_PROMPT=0")
		out, err := cmd.Output() // stdout only: the ref lines
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	gitRun(t, dir, "remote", "add", "origin", fileURL(bare))
	for _, args := range [][]string{
		{"ls-remote", "origin"},
		{"ls-remote", "--exit-code", "origin", "refs/heads/a@b"},
		{"ls-remote", "--symref", "--", fileURL(bare), "HEAD"},
		{"ls-remote", "--tags", "origin"},
	} {
		want := direct(args...)
		for name, run := range map[string]func() (string, error){
			"gitCmd":    func() (string, error) { return gitCmd(dir, time.Minute, args...) },
			"lifecycle": func() (string, error) { return lifecycleGit(dir, time.Minute, args...) },
		} {
			if got, err := run(); err != nil || got != want || want == "" {
				t.Errorf("%s %v: %q, %v; want %q", name, args, got, err, want)
			}
		}
	}
	// A successful push and fetch say nothing of git's.
	gitRun(t, dir, "commit", "-q", "--allow-empty", "-m", "more")
	out, err := gitCmd(dir, time.Minute, "push", "origin", "main")
	if err != nil || !strings.HasPrefix(out, "git output withheld") || strings.Contains(out, "FAKE") {
		t.Errorf("push: %q, %v", out, err)
	}
	if got := gitRun(t, bare, "rev-parse", "main"); got != gitRun(t, dir, "rev-parse", "HEAD") {
		t.Error("the push did not land")
	}
	// A local command keeps its value.
	if got, err := gitCmd(dir, time.Minute, "config", "--get", "remote.origin.url"); err != nil || got != fileURL(bare) {
		t.Errorf("config --get: %q, %v", got, err)
	}

	gitRun(t, dir, "remote", "set-url", "origin", "/nonexistent/repo")
	out, err = gitCmd(dir, time.Minute, "fetch", "origin")
	if err == nil || !strings.Contains(out, "fatal:") || strings.Contains(out, "withheld") {
		t.Errorf("clean failure: %q, %v", out, err)
	}
}

// The lookup has its own time: it never eats the command's deadline.
func TestLookupRunsOutsideTheCommandDeadline(t *testing.T) {
	dir := initTestRepo(t)
	stubGit(t, `case "$*" in *"config --null --list"*) sleep 1;; *ls-remote*) sleep 1;; esac
exec REALGIT "$@"`)
	for name, run := range map[string]func() (string, error){
		"gitCmd":    func() (string, error) { return gitCmd(dir, 1800*time.Millisecond, "ls-remote", dir) },
		"lifecycle": func() (string, error) { return lifecycleGit(dir, 1800*time.Millisecond, "ls-remote", dir) },
		"raw": func() (string, error) {
			o, err := lifecycleGitRaw(dir, 1800*time.Millisecond, "ls-remote", dir)
			return string(o), err
		},
		"stdin": func() (string, error) {
			o, _, err := gitCmdStdin(dir, 1800*time.Millisecond, "", "ls-remote", dir)
			return o, err
		},
	} {
		if _, err := run(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The core.sshCommand read happens once per lifecycle call, and is bounded.
func TestLifecycleReadsCoreSSHCommandOnce(t *testing.T) {
	dir := initTestRepo(t)
	log := filepath.Join(t.TempDir(), "calls")
	stubGit(t, `echo "$*" >> '`+log+`'
exec REALGIT "$@"`)
	for name, run := range map[string]func(){
		"lifecycle network": func() { _, _ = lifecycleGit(dir, time.Minute, "ls-remote", dir) },
		"lifecycle local":   func() { _, _ = lifecycleGit(dir, time.Minute, "status") },
		"raw network":       func() { _, _ = lifecycleGitRaw(dir, time.Minute, "ls-remote", dir) },
	} {
		_ = os.Remove(log)
		run()
		b, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(b), "config --get core.sshCommand"); n != 1 {
			t.Errorf("%s read core.sshCommand %d times:\n%s", name, n, b)
		}
	}
}

// A hung read counts as an unset key: vp's own BatchMode ssh command applies.
func TestCoreSSHCommandReadIsBounded(t *testing.T) {
	old := coreSSHReadTimeout
	coreSSHReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { coreSSHReadTimeout = old })
	t.Setenv("GIT_SSH_COMMAND", "")
	t.Setenv("GIT_SSH", "")
	os.Unsetenv("GIT_SSH_COMMAND")
	os.Unsetenv("GIT_SSH")
	stubGit(t, `case "$*" in *core.sshCommand*) exec sleep 30;; esac
exec REALGIT "$@"`)
	start := time.Now()
	extra, pre := lifecycleGitExtra(t.TempDir())
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("the read took %s", el)
	}
	if all := strings.Join(append(extra, pre...), " "); !strings.Contains(all, "BatchMode=yes") {
		t.Errorf("extra %v pre %v", extra, pre)
	}
}
