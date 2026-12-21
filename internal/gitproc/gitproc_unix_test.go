// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package gitproc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func within(t *testing.T, what string, limit time.Duration, f func()) time.Duration {
	t.Helper()
	start := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(limit + 8*time.Second):
		t.Fatalf("%s: still blocked after %s (the deadline is not honoured)", what, limit+8*time.Second)
	}
	el := time.Since(start)
	if el > limit {
		t.Errorf("%s took %s, want under %s", what, el, limit)
	}
	return el
}

// Test 1: the deadline ends the whole group, not only git. The stub's child
// ignores TERM and holds stdout; the call must return at the limit and the
// child must be gone.
// Mutations (each fails this test): drop Setpgid; replace Cancel by the default
// Process.Kill; drop the group kill after Wait.
func TestDeadlineKillsTheWholeGroup(t *testing.T) {
	pidfile := stallingGit(t, "wait")
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git")
	var err error
	within(t, "Output", 2*time.Second, func() { _, err = Output(cmd) })
	if err == nil || ctx.Err() == nil {
		t.Fatalf("err = %v, ctx = %v; want a deadline kill", err, ctx.Err())
	}
	if pid := waitPid(t, pidfile); !gone(pid) {
		t.Fatalf("the stub's child (pid %d) survived the deadline", pid)
	}
}

// Test 1b: a child that left the group (setsid) is out of the group kill's
// reach; only WaitDelay lets the call return. Mutation: drop WaitDelay and the
// call blocks until the child's 30 s sleep ends.
func TestWaitDelayReleasesAPipeHeldOutsideTheGroup(t *testing.T) {
	stallingGit(t, "setsid-wait")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git")
	cmd.WaitDelay = 400 * time.Millisecond
	within(t, "Output", 3*time.Second, func() { _, _ = Output(cmd) })
}

// Test 3: git exits and a child still holds the pipe. No deadline fires, so
// exec never calls Cancel; the group kill after Wait is what frees the pipe.
// Mutation: remove the post-Wait kill; the call then waits out WaitDelay
// (set long here) and the child survives.
func TestChildOfAnExitedGitIsKilledAfterWait(t *testing.T) {
	pidfile := stallingGit(t, "exit")
	cmd := exec.CommandContext(context.Background(), "git")
	cmd.WaitDelay = 20 * time.Second
	var out []byte
	var err error
	within(t, "Output", 3*time.Second, func() { out, err = Output(cmd) })
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("out = %q err = %v", out, err)
	}
	noSurvivor(t, pidfile, "the child of an exited git")
}

// Test 4: a git that exited 0 but left a pipe held by a process outside its
// group is a success with a warning, never a failure; a non-zero exit stays an
// error. Mutation: return the raw ErrWaitDelay, and the first half fails.
func TestSuccessfulExitWithAHeldPipeIsSuccessPlusWarning(t *testing.T) {
	stallingGit(t, "setsid-exit")
	var warned []string
	old := OnWarn
	OnWarn = func(m string) { warned = append(warned, m) }
	t.Cleanup(func() { OnWarn = old })

	cmd := exec.CommandContext(context.Background(), "git")
	cmd.WaitDelay = 300 * time.Millisecond
	out, err := Output(cmd)
	if err != nil {
		t.Fatalf("a successful git was reported failed: %v", err)
	}
	if strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("output lost: %q", out)
	}
	if len(warned) != 1 {
		t.Fatalf("warnings = %v, want exactly one", warned)
	}

	t.Setenv("STUB_EXIT", "3")
	cmd = exec.CommandContext(context.Background(), "git")
	cmd.WaitDelay = 300 * time.Millisecond
	_, err = Output(cmd)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("a non-zero exit must stay an error, got %v", err)
	}
}

// Test 5 (registry): a running command is registered; KillLive ends it. This is
// the property the per-site tests in other packages rely on: a site that does
// not go through gitproc is never registered, so KillLive misses it.
func TestKillLiveEndsARegisteredGroup(t *testing.T) {
	pidfile := stallingGit(t, "wait")
	cmd := exec.CommandContext(context.Background(), "git")
	done := make(chan error, 1)
	go func() { _, err := Output(cmd); done <- err }()
	waitPid(t, pidfile)
	for end := time.Now().Add(2 * time.Second); LiveGroups() == 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	if LiveGroups() != 1 {
		t.Fatalf("LiveGroups = %d, want 1", LiveGroups())
	}
	KillLive()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("KillLive did not end the command")
	}
	if LiveGroups() != 0 {
		t.Fatalf("LiveGroups = %d after the command ended", LiveGroups())
	}
}

// F2: a command started after KillAll must not survive; registration after the
// close kills its group at once. Mutation: drop the closed flag and the call
// blocks until the child's 30 s sleep ends.
func TestCommandStartedAfterKillAllIsKilledAtOnce(t *testing.T) {
	pidfile := stallingGit(t, "wait")
	KillAll()
	t.Cleanup(func() { mu.Lock(); closed = false; mu.Unlock() })
	cmd := exec.CommandContext(context.Background(), "git")
	within(t, "Output", 2*time.Second, func() { _, _ = Output(cmd) })
	noSurvivor(t, pidfile, "the child of a command started after KillAll")
}

func TestOutputCarriesStderrOnAnExitError(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "sh", "-c", "echo out; echo boom >&2; exit 4")
	out, err := Output(cmd)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 4 || !bytes.Contains(ee.Stderr, []byte("boom")) || string(out) != "out\n" {
		t.Fatalf("out=%q err=%v stderr=%q", out, err, func() []byte {
			if ee != nil {
				return ee.Stderr
			}
			return nil
		}())
	}
	cmd = exec.CommandContext(context.Background(), "sh", "-c", "echo a; echo b >&2")
	both, err := CombinedOutput(cmd)
	if err != nil || len(both) != 4 {
		t.Fatalf("CombinedOutput = %q, %v", both, err)
	}
}

// helperEnv marks a re-executed test binary as the signal helper.
const helperEnv = "GITPROC_SIGNAL_HELPER"

// TestSignalHelper is not a test: the parent re-executes the test binary to run
// it as a vp-like process that installs the handlers and runs a stalled git.
func TestSignalHelper(t *testing.T) {
	mode := os.Getenv(helperEnv)
	if mode == "" {
		t.Skip("helper process only")
	}
	if mode == "ignore-hup" {
		// What nohup, or a background job, hands vp: HUP already ignored.
		signalIgnoreHUP()
	}
	InstallSignalHandlers()
	var ign []string
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		if signal.Ignored(s) {
			ign = append(ign, s.String())
		}
	}
	fmt.Println("ready ignored=" + strings.Join(ign, ","))
	go func() {
		// The git group is registered once LiveGroups is 1: the state the parent
		// must see before it signals, not a guess at how long that takes.
		for LiveGroups() == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		fmt.Println("registered")
	}()
	_, _ = Output(exec.CommandContext(context.Background(), "git"))
	os.Exit(0)
}

// startHelper runs the signal helper and returns once it has installed its
// handlers AND its stalled git group is registered. The parent's own signal
// dispositions are not the helper's business: a harness run under nohup, a
// background job or some make setups hands this binary SIGHUP/SIGINT ignored,
// and an ignored signal is inherited across exec, which (correctly, F1) leaves
// the helper's handler uninstalled and the signal a no-op. So the parent catches
// those signals across Start (a caught signal reverts to default on exec) and the
// helper reports what it actually got; "plain" must get none ignored.
func startHelper(t *testing.T, mode string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSignalHelper$")
	cmd.Env = append(os.Environ(), helperEnv+"="+mode)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	catch := make(chan os.Signal, 1)
	signal.Notify(catch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	err = cmd.Start() // Start returns after the exec, so the dispositions are fixed
	signal.Stop(catch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	lines := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	for _, want := range []string{"ready", "registered"} {
		select {
		case l, ok := <-lines:
			if !ok || !strings.HasPrefix(l, want) {
				t.Fatalf("helper said %q (open=%v), want %q", l, ok, want)
			}
			if want == "ready" && mode == "plain" && l != "ready ignored=" {
				t.Fatalf("helper inherited an ignored signal (%q): the harness must hand it default dispositions", l)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("helper never reported %q", want)
		}
	}
	return cmd
}

// Test 8 (i): an interrupt reaches vp: every live git group dies, and vp dies by
// the SAME signal (a shell sees WIFSIGNALED, not exit 130).
// Mutation: drop KillAll from the handler and the child survives.
func TestInterruptKillsGitGroupsAndDiesByTheSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			pidfile := stallingGit(t, "wait")
			h := startHelper(t, "plain")
			pid := waitPid(t, pidfile)
			if err := h.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			err := h.Wait()
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("helper ended %v, want death by %v", err, sig)
			}
			ws, ok := ee.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != sig {
				t.Fatalf("helper status %v, want killed by %v", ee, sig)
			}
			if !gone(pid) {
				t.Fatalf("the git child (pid %d) survived the %v", pid, sig)
			}
		})
	}
}

// F1: a signal that was already ignored at startup stays ignored: no handler is
// installed for it, so nohup / background jobs keep working. Mutation: drop the
// signal.Ignored check; the HUP then kills the git group and the helper.
func TestIgnoredSignalIsLeftIgnored(t *testing.T) {
	pidfile := stallingGit(t, "wait")
	h := startHelper(t, "ignore-hup")
	pid := waitPid(t, pidfile)
	if err := h.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if !alive(pid) {
		t.Fatal("an ignored HUP killed the git group")
	}
	if err := syscall.Kill(h.Process.Pid, 0); err != nil {
		t.Fatalf("an ignored HUP killed the helper: %v", err)
	}
}

// A child that holds stdin open while a large stdin is being written: the
// deadline's Cancel must end the whole group AT the deadline. os/exec's Wait
// otherwise waits for the stdin copy to drain (up to WaitDelay), and a group
// kill that only happens after Wait would arrive late.
// Mutation (drop the custom Cancel): Wait blocks for WaitDelay, the call takes
// seconds, and this test fails.
func TestBlockedStdinDoesNotDelayTheGroupKill(t *testing.T) {
	pidfile := stallingGit(t, "stdin-wait")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git")
	cmd.Stdin = bytes.NewReader(make([]byte, 8<<20)) // far more than a pipe holds; the child never reads
	cmd.WaitDelay = 4 * time.Second
	within(t, "Output with a blocked stdin", 1500*time.Millisecond, func() { _, _ = Output(cmd) })
	if pid := waitPid(t, pidfile); !gone(pid) {
		t.Fatalf("the child (pid %d) survived", pid)
	}
}

// The stub's pid file names the background CHILD, not the shell leader, and the
// child is the sleeping process: every "child is gone" assertion in this
// package depends on it. Mutation (write $$ instead of $!): the pid is the
// leader's and this fails.
func TestStubRecordsTheChildNotTheLeader(t *testing.T) {
	pidfile := stallingGit(t, "wait")
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "git")
	done := make(chan struct{})
	go func() { defer close(done); _, _ = Output(cmd) }()
	pid := waitPid(t, pidfile)
	var leader int
	for end := time.Now().Add(3 * time.Second); leader == 0 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		leader = readPid(filepath.Join(filepath.Dir(pidfile), "leader.pid"))
	}
	if leader == 0 || pid == leader {
		t.Fatalf("child pid %d, leader pid %d: the pid file must hold the child", pid, leader)
	}
	if comm, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm"); err == nil && strings.TrimSpace(string(comm)) != "sleep" {
		t.Fatalf("pid %d is %q, want the sleeping child", pid, strings.TrimSpace(string(comm)))
	}
	cancel()
	<-done
	if !gone(pid) {
		t.Fatalf("the child (pid %d) survived", pid)
	}
}
