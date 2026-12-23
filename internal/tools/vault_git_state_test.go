// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	vpctx "github.com/suykerbuyk/vibe-palace/internal/context"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

func gitStateBootstrap(t *testing.T, vault *storage.Vault) BootstrapResult {
	t.Helper()
	tool := BootstrapContextTool(vpctx.NewResolver(vault.Root), vault, nil)
	return bootstrapResult(t, tool, `{"project":"test-proj"}`)
}

// mergeConflict leaves the vault mid-merge on x.md.
func mergeConflict(t *testing.T, root string) {
	t.Helper()
	write := func(content string) {
		if err := os.WriteFile(filepath.Join(root, "x.md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		gitVaultRun(t, root, "add", "x.md")
		gitVaultRun(t, root, "commit", "-q", "-m", content)
	}
	write("base")
	gitVaultRun(t, root, "checkout", "-q", "-b", "side")
	write("side")
	gitVaultRun(t, root, "checkout", "-q", "main")
	write("main")
	_ = exec.Command("git", "-C", root, "merge", "side").Run() // conflicts, by design
}

// ageMerge makes MERGE_HEAD too old to be a running vp pull.
func ageMerge(t *testing.T, root string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(root, ".git", "MERGE_HEAD"), old, old); err != nil {
		t.Fatal(err)
	}
}

func TestBootstrap_GitStateAlertSilentWhenHealthy(t *testing.T) {
	vault := newGitBackedTestVault(t)
	check := func(when string) {
		br := gitStateBootstrap(t, vault)
		if br.VaultGitState != "" || strings.Contains(br.PostBootstrapInstructions, "VAULT GIT STATE") {
			t.Errorf("%s: %q %s", when, br.VaultGitState, br.PostBootstrapInstructions)
		}
	}
	check("healthy")
	if err := os.WriteFile(filepath.Join(vault.Root, ".git", "index.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	check("a new lock")
}

func TestBootstrap_GitStateAlertReplacesVaultDirt(t *testing.T) {
	vault := newGitBackedTestVault(t)
	mergeConflict(t, vault.Root)
	ageMerge(t, vault.Root)
	br := gitStateBootstrap(t, vault)
	if br.VaultGitState != "merge" {
		t.Fatalf("vault_git_state = %q", br.VaultGitState)
	}
	if br.VaultDirt == nil {
		t.Fatal("the structured vault_dirt field must stay")
	}
	text := br.PostBootstrapInstructions
	if !strings.HasPrefix(text, "🔴 VAULT GIT STATE: a merge (MERGE_HEAD) is unfinished — ") ||
		!strings.Contains(text, "Make no vault write") || !strings.Contains(text, "vp check --check vault-git-state") {
		t.Errorf("alert: %s", text)
	}
	if strings.Contains(text, "VAULT DIRT") {
		t.Errorf("the dirt line must be replaced: %s", text)
	}
}

func TestBootstrap_AgedLockAlertsAsUnverifiedAndStopsAdvisories(t *testing.T) {
	vault := newGitBackedTestVault(t)
	lock := filepath.Join(vault.Root, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	br := gitStateBootstrap(t, vault)
	if br.VaultGitState != gitStateIndexLock || br.VaultDirt != nil {
		t.Fatalf("vault_git_state = %q dirt=%v", br.VaultGitState, br.VaultDirt)
	}
	if !strings.HasPrefix(br.PostBootstrapInstructions, "⚠ VAULT GIT STATE (unverified): index.lock is 1h0m") {
		t.Errorf("alert: %s", br.PostBootstrapInstructions)
	}
	if br.VaultStaleness != nil || br.AuditStaleness != nil || br.Health != nil {
		t.Errorf("a stop suppresses the advisories: %+v", br)
	}
	if _, err := os.Lstat(lock); err != nil {
		t.Error("the lock was removed")
	}
}

// A merge vp may still be running alarms nobody, and the uncommitted-changes
// alert is held back, because the dirt may be that merge's.
func TestBootstrap_GitStateAlertSilentForARunningMerge(t *testing.T) {
	vault := newGitBackedTestVault(t)
	mergeConflict(t, vault.Root)
	br := gitStateBootstrap(t, vault)
	if br.VaultGitState != "" || br.VaultDirt == nil {
		t.Fatalf("vault_git_state = %q dirt=%v", br.VaultGitState, br.VaultDirt)
	}
	for _, line := range []string{"VAULT GIT STATE", "VAULT DIRT"} {
		if strings.Contains(br.PostBootstrapInstructions, line) {
			t.Errorf("%s fired: %s", line, br.PostBootstrapInstructions)
		}
	}
}

func TestBootstrap_GitStateProbeErrorSaysUnknown(t *testing.T) {
	vault := newGitBackedTestVault(t)
	if err := os.WriteFile(filepath.Join(vault.Root, ".git", "index"), []byte("not an index"), 0o644); err != nil {
		t.Fatal(err)
	}
	br := gitStateBootstrap(t, vault)
	if br.VaultGitState != gitStateUnknown {
		t.Fatalf("vault_git_state = %q", br.VaultGitState)
	}
	if !strings.HasPrefix(br.PostBootstrapInstructions, "⚠ VAULT GIT STATE: vp cannot read the vault's git state. ") ||
		!strings.Contains(br.PostBootstrapInstructions, "vp check --check vault-git-state") {
		t.Errorf("alert: %s", br.PostBootstrapInstructions)
	}
	if br.VaultStaleness != nil || br.AuditStaleness != nil || br.Health != nil {
		t.Errorf("a stop suppresses the advisories: %+v", br)
	}
}

// The ceiling fixture models the field with its widest word.
func TestVaultGitStateWordsFitTheCeilingFixture(t *testing.T) {
	widest := worstCaseStopClass().VaultGitState
	for _, word := range []string{storage.GitStateMerge, storage.GitStateCherryPick, storage.GitStateRevert,
		storage.GitStateRebase, storage.GitStateSequencer, storage.GitStateUnmerged, gitStateIndexLock, gitStateUnknown} {
		if len(word) > len(widest) {
			t.Errorf("%q is wider than the fixture's %q", word, widest)
		}
	}
}

// A vault with nothing to read is silent, not "unknown".
func TestBootstrap_GitStateSkipIsSilent(t *testing.T) {
	vault, resolver := testSetup(t)
	br := bootstrapResult(t, BootstrapContextTool(resolver, vault, nil), `{"project":"test-proj"}`)
	if br.VaultGitState != "" || strings.Contains(br.PostBootstrapInstructions, "VAULT GIT STATE") {
		t.Errorf("non-git vault: %q %s", br.VaultGitState, br.PostBootstrapInstructions)
	}
}
