// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

// Command gatetmp runs a command with TMPDIR and GOTMPDIR set to a private
// directory that it removes afterwards, so a test run leaves nothing in the
// temp directory. The Makefile builds it and runs the test targets through it.
//
// The directory is <base>/vp-gate-<uid>/<key>, one per checkout, because go
// test's cache keys on the TMPDIR a test reads. A flock on <key>.lock, held for
// the whole run, is what makes it this run's: the kernel drops it however the
// holder dies, so whatever is found under a free lock is nobody's and is
// removed. A second run of the same checkout gets a random directory.
package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

const grace = 5 * time.Second // between TERM and KILL for what the command left

func main() {
	// Caught before anything is made, so no signal cuts setup or cleanup short.
	// An ignored HUP or INT (nohup, a background job) stays ignored.
	sigs := make(chan os.Signal, 16)
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		if !signal.Ignored(s) {
			signal.Notify(sigs, s)
		}
	}
	// A closed stderr pipe must not end the run before the cleanup.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	os.Exit(gate(sigs, os.Args[1:], os.Stderr))
}

// gate runs args in a fresh temp directory and returns the status to exit with.
func gate(sigs <-chan os.Signal, args []string, log io.Writer) (code int) {
	say := func(format string, a ...any) { fmt.Fprintf(log, "gatetmp: "+format+"\n", a...) }
	if len(args) == 0 {
		say("usage: gatetmp command [argument...]")
		return 2
	}
	dir, done, err := runDir(say)
	if err != nil {
		say("%v", err)
		return 2
	}
	defer func() {
		if err := done(); err != nil {
			say("cleanup failed: %v", err)
			if code == 0 {
				code = 1
			}
		}
	}()
	select {
	case s := <-sigs: // arrived during setup
		return 128 + int(s.(syscall.Signal))
	default:
	}
	return run(sigs, args, dir, say)
}

// runDir makes this run's directory; done removes it and what held it.
func runDir(say func(string, ...any)) (dir string, done func() error, err error) {
	base, err := tempBase()
	if err != nil {
		return "", nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", nil, err
	}
	parent := filepath.Join(base, fmt.Sprintf("vp-gate-%d", os.Getuid()))
	sum := sha256.Sum256([]byte(cwd))
	name := fmt.Sprintf("%x", sum[:6])
	// Go round again when a race is lost: a finishing run removed the empty
	// parent, or another run's sweep locked the new random name first.
	for range 50 {
		if err = os.Mkdir(parent, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", nil, err
		}
		if !private(parent) {
			if _, err := os.Lstat(parent); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			break
		}
		dir, done, err = claim(parent, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			_ = os.Remove(parent) // ours, and empty unless another run is in it
			return "", nil, err
		}
		if done == nil {
			if !strings.HasPrefix(name, "run-") {
				say("another run of this checkout is live (or its directory cannot be emptied); go test will not reuse cached results")
			}
			name = fmt.Sprintf("run-%x", rand.Uint64())
			continue
		}
		sweep(parent)
		return dir, done, nil
	}
	say("cannot use %s as a private directory; go test will not reuse cached results", parent)
	if dir, err = os.MkdirTemp(base, "vp-gate-run-*"); err != nil {
		return "", nil, err
	}
	return dir, func() error { return testutil.RemoveTree(dir) }, nil
}

// claim locks parent/name.lock and makes parent/name empty. done is nil if the
// directory is not to be had.
func claim(parent, name string) (string, func() error, error) {
	dir := filepath.Join(parent, name)
	release, ok, err := vaultlock.TryAcquireFileRemovable(dir + ".lock")
	if !ok {
		return "", nil, err
	}
	if err := testutil.RemoveTree(dir); err != nil {
		return "", nil, release(false)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", nil, errors.Join(err, release(true))
	}
	return dir, func() error {
		err := testutil.RemoveTree(dir)
		// A directory that stayed keeps its lock file, so sweep finds it.
		err = errors.Join(err, release(err == nil))
		_ = os.Remove(parent) // only succeeds once it is empty
		return err
	}, nil
}

// sweep removes what dead runs left: every directory whose lock is free.
func sweep(parent string) {
	// Not filepath.Glob: a '*' or '[' in TMPDIR would reach into another base.
	entries, _ := os.ReadDir(parent)
	for _, e := range entries {
		lock := filepath.Join(parent, e.Name())
		if !strings.HasSuffix(lock, ".lock") {
			continue
		}
		if release, ok, _ := vaultlock.TryAcquireFileRemovable(lock); ok {
			_ = release(testutil.RemoveTree(strings.TrimSuffix(lock, ".lock")) == nil)
		}
	}
}

// private reports whether dir is a real directory of ours that nobody else can
// enter. A setgid bit, inherited from the base, is fine.
func private(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// tempBase is TMPDIR resolved, or a system directory if that lies in a git tree,
// where tests that expect no repository above their fixtures would fail.
func tempBase() (string, error) {
	for _, dir := range []string{os.TempDir(), "/dev/shm", "/var/tmp", "/tmp"} {
		abs, err := filepath.Abs(dir)
		if err == nil {
			abs, err = filepath.EvalSymlinks(abs)
		}
		if err != nil {
			if dir == os.TempDir() {
				return "", fmt.Errorf("temp directory: %w", err)
			}
			continue
		}
		if testutil.NoGitAncestor(abs) {
			return abs, nil
		}
	}
	return "", errors.New("no temp directory outside a git work tree")
}

// run runs the command in its own process group, passes signals on to it, and
// ends whatever it leaves running.
func run(sigs <-chan os.Signal, args []string, dir string, say func(string, ...any)) int {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "TMPDIR="+dir, "GOTMPDIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		say("%v", err)
		return 127
	}
	group := -cmd.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	interrupts := 0
	for {
		select {
		case s := <-sigs:
			sig := s.(syscall.Signal)
			if sig == syscall.SIGINT {
				if interrupts++; interrupts > 1 {
					sig = syscall.SIGKILL
				}
			}
			_ = syscall.Kill(group, sig)
			_ = syscall.Kill(group, syscall.SIGCONT) // a stopped command acts on it only once continued
		case <-exited:
			endGroup(group, say)
			status := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if status.Signaled() {
				return 128 + int(status.Signal())
			}
			return status.ExitStatus()
		}
	}
}

func endGroup(group int, say func(string, ...any)) {
	if syscall.Kill(group, 0) != nil {
		return
	}
	say("processes the command started are still running; ending them")
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		_ = syscall.Kill(group, sig)
		for end := time.Now().Add(grace); syscall.Kill(group, 0) == nil && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
	}
}
