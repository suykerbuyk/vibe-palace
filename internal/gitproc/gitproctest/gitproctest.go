// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

// Package gitproctest is the shared test support for the per-site tests that
// pin every deadline-bearing git call to internal/gitproc. It is imported only
// from _test files.
//
// A site test puts a stub `git` first on PATH that stalls the way a git with a
// stuck ssh child does (the stub's child ignores TERM and holds the output
// pipe), runs the site in a goroutine, waits until the command is running,
// calls gitproc.KillLive and asserts that the site returned within a second and
// that the stub's child is gone. A site that does not run its command through
// gitproc is never registered, so KillLive misses it and the row fails: the
// site's own limit (30 minutes, for some) is never waited for.
package gitproctest

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/gitproc"
)

// Stall installs the stub and returns the file the stub's child writes its pid
// to. Subcommands named in passThrough ("ls-tree", ...) print `passOut` and exit
// 0 at once; every other invocation stalls. It uses t.Setenv, so the test must
// not be parallel.
func Stall(t *testing.T, passThrough, passOut string) (pidfile string) {
	t.Helper()
	dir := t.TempDir()
	pidfile = filepath.Join(dir, "child.pid")
	script := `#!/bin/sh
for a in "$@"; do
  case " $STUB_PASS " in *" $a "*) printf '%s\n' "$STUB_PASS_OUT"; exit 0 ;; esac
done
( trap '' TERM HUP; exec sleep 30 ) &
# $! is the background child's pid; $$ in the subshell would be the leader's.
echo $! > "$STUB_PIDFILE"
wait
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STUB_PASS", passThrough)
	t.Setenv("STUB_PASS_OUT", passOut)
	t.Setenv("STUB_PIDFILE", pidfile)
	t.Cleanup(func() {
		if pid := readPid(pidfile); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return pidfile
}

func readPid(pidfile string) int {
	b, err := os.ReadFile(pidfile)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

func alive(pid int) bool { return aliveIn("/proc", pid) }

// aliveIn is alive over a given procfs root. A zombie is not alive. On a host
// with a procfs, a pid with NO entry is gone: kill(pid, 0) is no fallback there,
// because it can still succeed for an instant while the exited process is being
// released and its /proc entry is already removed (the verdict then flaps from
// "gone" to "alive", which failed the survivor checks under load). Only a host
// without a procfs falls back to kill(pid, 0).
func aliveIn(procRoot string, pid int) bool {
	if pid <= 0 {
		return false
	}
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err == nil {
		s := string(b)
		if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
			return s[i+2] != 'Z'
		}
	} else if _, serr := os.Stat(filepath.Join(procRoot, "self")); serr == nil {
		return false // a procfs exists and has no entry for pid
	}
	return syscall.Kill(pid, 0) == nil
}

// Row runs call (one migrated site, with the stub installed by Stall) and
// asserts the property in the package comment.
func Row(t *testing.T, pidfile string, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); call() }()

	var pid int
	for end := time.Now().Add(5 * time.Second); pid == 0 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		pid = readPid(pidfile)
	}
	if pid == 0 {
		t.Fatal("the stub's child never started: the site did not run git")
	}
	for end := time.Now().Add(time.Second); gitproc.LiveGroups() == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	gitproc.KillLive()
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("the site did not return after KillLive: its command is not run through gitproc, so it is not registered, and its deadline kills only git")
	}
	waitGone(t, pid, "the stub's child (pid %d) survived")
}

// waitGone polls until pid is not alive, for at most two seconds, and fails
// with msg on the SAME verdict it stopped on (never a second look that could
// disagree with the first).
func waitGone(t *testing.T, pid int, msg string) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if !alive(pid) {
			return
		}
		if !time.Now().Before(end) {
			t.Fatalf(msg, pid)
		}
	}
}

// NoSurvivor asserts that the stub's child (the pid Stall's stub wrote) is gone
// within two seconds. It fails if the stub never started a child.
func NoSurvivor(t *testing.T, pidfile string) {
	t.Helper()
	pid := readPid(pidfile)
	if pid == 0 {
		t.Fatal("the stub's child never started: the call did not run git")
	}
	waitGone(t, pid, "the stub's child (pid %d) survived the call's deadline")
}
