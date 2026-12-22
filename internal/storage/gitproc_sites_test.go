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

	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"

	"github.com/suykerbuyk/vibe-palace/internal/gitproc/gitproctest"
)

// Every deadline-bearing git call in this package that runs through gitproc,
// against a stub git that stalls with a TERM-ignoring child holding the pipe.
// Each row interrupts the running command (KillLive) and asserts the call
// returns at once and nothing survives. A site reverted to a bare cmd.Output()
// is never registered, so its row fails. gitCmdEnv and gitCmdStdinEnv are rows
// too (a plain and a network subcommand each); their BatchMode composition is
// pinned in gitcmd_network_test.go.
func TestDeadlineBearingGitSitesRunThroughGitproc(t *testing.T) {
	vault := t.TempDir()
	if err := os.Mkdir(filepath.Join(vault, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		name string
		pass string // subcommands the stub answers at once
		call func()
	}{
		{"lifecycleGitWith", "config", func() { _, _ = lifecycleGit(vault, time.Hour, "status") }},
		{"gitCmdEnv", "config", func() { _, _ = gitCmd(vault, time.Hour, "status") }},
		{"gitCmdEnv/network", "config rev-parse", func() { _, _ = gitCmd(vault, time.Hour, "fetch", "origin") }},
		{"gitCmdStdinEnv", "config", func() { _, _, _ = gitCmdStdin(vault, time.Hour, "", "status") }},
		{"gitCmdStdinEnv/network", "config rev-parse", func() { _, _, _ = gitCmdStdinEnv(vault, time.Hour, "", nil, "push", "origin") }},
		{"lifecycleGitRaw", "config", func() { _, _ = lifecycleGitRaw(vault, time.Hour, "status") }},
		{"footprintHash", "", func() { _, _, _ = footprintHash(vault, "HEAD", "proj") }},
		{"scanPorcelain", "", func() { _, _ = scanPorcelain(vault, time.Hour) }},
		{"scanPorcelainPaths", "", func() { _, _ = scanPorcelainPaths(vault, time.Hour, []string{"a"}) }},
		{"censusGit", "", func() { _, _ = censusGit(vault, "status") }},
		{"gitBlob", "", func() { _, _ = gitBlob(vault, "deadbeef") }},
		{"gitExact", "", func() { _, _, _ = gitExact(vault, time.Hour, "status") }},
		{"departureGit", "", func() { _, _ = departureGit(vault, "status") }},
		{"TrackedDrawerFiles", "", func() { _, _, _ = NewVault(vault).TrackedDrawerFiles("proj") }},
		{"TrackedPalaceLocalFiles", "", func() { _, _ = NewVault(vault).TrackedPalaceLocalFiles() }},
		{"checkoutFootprint", "config ls-tree", func() {
			s := &remoteSnapshot{Dir: vault, root: t.TempDir()}
			_, _ = s.checkoutFootprint("HEAD", []string{"proj"})
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			// `config` (the core.sshCommand lookup), `rev-parse` on a network row
			// (the credential lookup) and, for checkoutFootprint,
			// `ls-tree` answer at once, so the row stalls in the site's own call.
			pidfile := gitproctest.Stall(t, r.pass, "Projects/proj")
			gitproctest.Row(t, pidfile, r.call)
		})
	}
}

// The point of the whole change: a lifecycle call that holds the vault's root
// lock is ended AT its deadline, so the lock is released at the limit and not
// when a stalled child finally exits. A second acquirer must get the lock well
// before the stub child's 30 s sleep is over. (flock is per open file
// description, so a second Acquire in this process excludes exactly as another
// process would.) Mutation: run lifecycleGitWith's command without gitproc and
// the second Acquire waits for the child.
func TestLifecycleDeadlineReleasesTheVaultLock(t *testing.T) {
	vault := t.TempDir()
	gitproctest.Stall(t, "config rev-parse", "") // rev-parse: the credential lookup
	held := make(chan struct{})
	ended := make(chan error, 1)
	go func() {
		release, err := vaultlock.Acquire(vault, vault)
		if err != nil {
			ended <- err
			return
		}
		close(held)
		_, gerr := lifecycleGit(vault, 400*time.Millisecond, "push")
		_ = release()
		ended <- gerr
	}()
	select {
	case <-held:
	case err := <-ended:
		t.Fatalf("holder never took the lock: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("holder never took the lock")
	}
	start := time.Now()
	got := make(chan error, 1)
	go func() {
		release, err := vaultlock.Acquire(vault, vault)
		if err == nil {
			_ = release()
		}
		got <- err
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
		if el := time.Since(start); el > 3*time.Second {
			t.Fatalf("the lock came back after %s", el)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the vault lock was still held 10 s after a 400 ms deadline: the deadline did not end the stalled child")
	}
	if gerr := <-ended; gerr == nil || !strings.Contains(gerr.Error(), "timed out") {
		t.Fatalf("lifecycleGit error = %v, want a timeout", gerr)
	}
}
