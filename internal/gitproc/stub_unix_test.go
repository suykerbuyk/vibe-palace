// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package gitproc

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// StallingGit puts a stub `git` first on PATH (t.Setenv: the caller must not be
// parallel) that behaves like a git whose child outlives it, and returns the
// file the stub's child writes its pid to. The stub's child ignores TERM and
// HUP, so only a SIGKILL ends it. STUB_MODE selects the shape:
//
//	stdin-wait   like wait, and the child also holds the leader's standard input open
//	wait         the leader waits for the child (a stalled ssh under a live git)
//	exit         the leader exits 0 at once; the child keeps the output pipe
//	setsid-wait  the child leaves the process group (setsid); the leader waits
//	setsid-exit  the child leaves the group; the leader prints ok and exits 0
//
// STUB_EXIT, when set, is the leader's exit status in the *-exit modes.
//

func stallingGit(t *testing.T, mode string) (pidfile string) {
	t.Helper()
	dir := t.TempDir()
	pidfile = filepath.Join(dir, "child.pid")
	script := `#!/bin/sh
echo $$ > "$STUB_LEADERFILE"
exec 3<&0
case "$STUB_MODE" in
  stdin-wait) ( trap '' TERM HUP; exec sleep 30 <&3 ) & ;; # the child holds the leader's stdin pipe
  setsid-*) ( trap '' TERM HUP; exec setsid sleep 30 ) & ;;
  *)        ( trap '' TERM HUP; exec sleep 30 ) & ;;
esac
# $! is the background CHILD's pid (the subshell execs into sleep, so it is the
# sleeping process); $$ inside the subshell would be the leader's own.
echo $! > "$STUB_PIDFILE"
case "$STUB_MODE" in
  wait|stdin-wait|setsid-wait) wait ;;
  setsid-exit) while [ ! -s "$STUB_PIDFILE" ]; do sleep 0.05; done; sleep 0.3; echo ok; exit "${STUB_EXIT:-0}" ;;
  *) echo ok; exit "${STUB_EXIT:-0}" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STUB_MODE", mode)
	t.Setenv("STUB_PIDFILE", pidfile)
	t.Setenv("STUB_LEADERFILE", filepath.Join(dir, "leader.pid"))
	t.Cleanup(func() { killPidfile(pidfile) })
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

func killPidfile(pidfile string) {
	if pid := readPid(pidfile); pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// alive reports whether pid is a running process (a zombie awaiting its reaper
// is not alive).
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

// waitPid waits for the stub's child to record its pid.
func waitPid(t *testing.T, pidfile string) int {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if pid := readPid(pidfile); pid > 0 {
			return pid
		}
	}
	t.Fatal("the stub's child never started")
	return 0
}

// gone waits briefly for pid to be reaped or killed.
func gone(pid int) bool {
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if !alive(pid) {
			return true
		}
	}
	return false
}

// noSurvivor fails when the stub's child is still running after the call has
// returned. A child killed before it wrote its pid file is gone; a surviving one
// writes the file within the grace period.
func noSurvivor(t *testing.T, pidfile, what string) {
	t.Helper()
	time.Sleep(400 * time.Millisecond)
	if pid := readPid(pidfile); pid > 0 && !gone(pid) {
		t.Fatalf("%s (pid %d) survived", what, pid)
	}
}
