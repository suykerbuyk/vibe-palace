// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/gitproc/gitproctest"
)

// recordingGit installs a stub git that answers `config` at once (the
// core.sshCommand lookup) and records, per invocation, the arguments and the
// GIT_SSH_COMMAND it ran under.
func recordingGit(t *testing.T) (logfile string) {
	t.Helper()
	dir := t.TempDir()
	logfile = filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
if [ "$1" = config ]; then [ -n "$STUB_CORE" ] && { echo "$STUB_CORE"; exit 0; }; exit 1; fi
printf '%s|%s\n' "$*" "$GIT_SSH_COMMAND" >> "$STUB_LOG"
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STUB_LOG", logfile)
	t.Setenv("GIT_SSH_COMMAND", "")
	t.Setenv("GIT_SSH", "")
	return logfile
}

// A network subcommand through gitCmd / gitCmdStdinEnv runs under ssh BatchMode
// and the keepalives, whichever global options precede it; every other
// subcommand is untouched. Mutation: drop the gitNetworkEnv call and the fetch
// rows lose BatchMode; make it unconditional and the status rows gain it.
func TestGitCmdFamilyKeysBatchModeOnTheSubcommand(t *testing.T) {
	vault := t.TempDir()
	rows := []struct {
		name  string
		args  []string
		batch bool
	}{
		{"fetch", []string{"fetch", "origin", "main"}, true},
		{"push", []string{"push", "origin"}, true},
		{"pull", []string{"pull", "--ff-only"}, true},
		{"clone", []string{"clone", "u", "d"}, true},
		{"ls-remote", []string{"ls-remote", "--exit-code", "origin"}, true},
		{"fetch after globals", []string{"-c", "a=b", "-C", ".", "--literal-pathspecs", "fetch", "origin"}, true},
		{"status", []string{"status", "--porcelain"}, false},
		{"commit naming a verb", []string{"commit", "-m", "fetch"}, false},
		{"-c value naming a verb", []string{"-c", "x=fetch", "status"}, false},
	}
	for _, r := range rows {
		for _, via := range []string{"gitCmd", "gitCmdStdinEnv"} {
			t.Run(r.name+"/"+via, func(t *testing.T) {
				log := recordingGit(t)
				if via == "gitCmd" {
					_, _ = gitCmd(vault, 5*time.Second, r.args...)
				} else {
					_, _, _ = gitCmdStdinEnv(vault, 5*time.Second, "", nil, r.args...)
				}
				b, _ := os.ReadFile(log)
				got := string(b)
				if !strings.Contains(got, strings.Join(r.args, " ")+"|") {
					t.Fatalf("the stub did not see the call: %q", got)
				}
				has := strings.Contains(got, "BatchMode=yes") && strings.Contains(got, "ServerAliveInterval=15") && strings.Contains(got, "ConnectTimeout=20")
				if has != r.batch {
					t.Fatalf("BatchMode+keepalives present = %v, want %v (%q)", has, r.batch, got)
				}
			})
		}
	}
}

// The operator's own ssh command is kept, with BatchMode appended after it.
func TestGitCmdNetworkKeepsTheOperatorsSSHCommand(t *testing.T) {
	log := recordingGit(t)
	t.Setenv("GIT_SSH_COMMAND", "ssh -i /k/key -o IdentitiesOnly=yes")
	_, _ = gitCmd(t.TempDir(), 5*time.Second, "fetch", "origin")
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "|ssh -i /k/key -o IdentitiesOnly=yes -o BatchMode=yes") {
		t.Fatalf("the operator's ssh command was not kept first: %q", b)
	}
}

// A network call that stalls returns AT its deadline with nothing left running,
// and says it timed out. Mutation: run gitCmdEnv's command without gitproc and
// the call waits for the stub child's 30 s.
func TestGitCmdNetworkDeadlineEndsTheGroup(t *testing.T) {
	vault := t.TempDir()
	pidfile := gitproctest.Stall(t, "config rev-parse", "") // rev-parse: the credential lookup
	start := time.Now()
	_, err := gitCmd(vault, 500*time.Millisecond, "fetch", "origin")
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("the call returned after %s, want about 500ms", el)
	}
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout", err)
	}
	gitproctest.NoSurvivor(t, pidfile)
}

// A repo-level core.sshCommand is composed too: it rides back as a leading
// `-c core.sshCommand=<it> -o BatchMode=yes ...` before the subcommand, since
// git would otherwise use it and ignore GIT_SSH_COMMAND's absence of BatchMode.
// Mutation: drop gitCmdEnv's use of the returned `-c` prefix and the call has
// no BatchMode at all.
func TestGitCmdNetworkComposesCoreSSHCommand(t *testing.T) {
	log := recordingGit(t)
	t.Setenv("STUB_CORE", "ssh -i /k/repo-key")
	_, _ = gitCmd(t.TempDir(), 5*time.Second, "fetch", "origin")
	b, _ := os.ReadFile(log)
	if !strings.HasPrefix(string(b), "-c core.sshCommand=ssh -i /k/repo-key -o BatchMode=yes") || !strings.Contains(string(b), " fetch origin|") {
		t.Fatalf("core.sshCommand was not composed ahead of the subcommand: %q", b)
	}
}
