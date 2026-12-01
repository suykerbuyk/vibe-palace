// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/check"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/context"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/reconcile"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/templates"
)

// markProjectDir writes a minimal go.mod in dir so DetectSignal classifies
// it as a project. Use this for tests that work with fresh tmpdirs and
// expect vp init to create .vibe-palace.toml.
func markProjectDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module test\n"), 0o644); err != nil {
		t.Fatalf("mark project dir: %v", err)
	}
}

// initTestEnv isolates an init test from the developer's real machine.
//
// Three host-global roots must be redirected, because os.UserHomeDir and
// os.UserConfigDir each resolve differently per GOOS and .goreleaser.yml
// builds linux, darwin and windows:
//
//   - HOME redirects os.UserHomeDir on Unix, which is how `vp init` reaches
//     hook.Install() and rewrites ~/.claude/settings.json. USERPROFILE is
//     the Windows spelling of the same thing.
//   - XDG_CONFIG_HOME redirects the global config on Linux ONLY. On macOS
//     os.UserConfigDir reads ~/Library/Application Support and on Windows
//     %AppData%; neither consults XDG. macOS is covered anyway because that
//     path hangs off HOME — Windows is not.
//   - APPDATA is therefore required for the Windows global config. See
//     internal/integration/vaultlock_crossprocess_test.go, which sets it
//     after all 16 children escaped an XDG-only sandbox on 2026-07-26.
//
// Every var is set unconditionally; the ones that do not apply to the
// running GOOS are inert rather than wrong.
//
// Scope: this closes the ~/.claude and global-config routes. The full
// `vp check` suite's two host routes are closed elsewhere: its tests use
// healthyCheckEnv / unconfiguredCheckEnv (check_testenv_test.go), which stub
// the MCP host registry (mcpHostRegistry, whose Grok host would run the real
// `grok` and write ~/.grok) and route the Embedder row through the
// newVaultEmbedder seam, stubbed or forbidden.
//
// Both dirs are returned. Tests whose premise is "run vp init at a path
// equal to $HOME" must use the returned homeDir rather than installing a
// home of their own: two homes disagreeing would silently flip them onto the
// opposite branch while still passing.
//
// If preCreateConfig is true, writes a minimal config so global init is
// skipped (tests that focus on project init).
func initTestEnv(t *testing.T, preCreateConfig bool) (configDir, homeDir string) {
	t.Helper()
	configDir = t.TempDir()
	homeDir = t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", configDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	// A committer identity, as a real host has one: `vp init` commits the
	// project scaffold it lays down (storage.CommitProjectScaffold), and with a
	// sandboxed HOME git finds none, which init reports as a failed SideVault
	// step. Tests about a missing identity unset these (isolateGitIdentity).
	for k, v := range testCommitterIdentity {
		t.Setenv(k, v)
	}

	if preCreateConfig {
		vpDir := filepath.Join(configDir, "vibe-palace")
		os.MkdirAll(vpDir, 0o755)
		vaultDir := t.TempDir()
		// A real host's default vault carries its manifest. A bind registers the
		// vault it binds to and, on a host with no registry yet, the default too
		// (ADR-018 Decision 7), which needs that manifest to read the default's id.
		if err := surface.WriteFormat(vaultDir, surface.RequiredDataFormat); err != nil {
			t.Fatal(err)
		}
		content := `vault_path = "` + vaultDir + `"` + "\ngit_enabled = true\n"
		os.WriteFile(filepath.Join(vpDir, "config.toml"), []byte(content), 0o644)
	}
	return configDir, homeDir
}

// testCommitterIdentity is the git identity initTestEnv gives every test.
var testCommitterIdentity = map[string]string{
	"GIT_AUTHOR_NAME": "Test", "GIT_AUTHOR_EMAIL": "test@example.com",
	"GIT_COMMITTER_NAME": "Test", "GIT_COMMITTER_EMAIL": "test@example.com",
}

// realHome is the process's actual home directory, captured at package init
// — i.e. before any test's t.Setenv can shadow it. Nothing in cmd/vp reads
// HOME at init time, so evaluating it here is safe.
var realHome, _ = os.UserHomeDir()

// TestInitTestEnvSandboxesHostGlobals is the regression lock on the harness
// itself: if initTestEnv ever stops sandboxing HOME, `vp init` in the tests
// below would reach hook.Install() and rewrite the developer's real
// ~/.claude/settings.json.
func TestInitTestEnvSandboxesHostGlobals(t *testing.T) {
	configDir, homeDir := initTestEnv(t, false)

	got, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	if got != homeDir {
		t.Errorf("os.UserHomeDir() = %q, want the sandboxed %q", got, homeDir)
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != configDir {
		t.Errorf("XDG_CONFIG_HOME = %q, want the sandboxed %q", xdg, configDir)
	}
	// APPDATA is what os.UserConfigDir reads on Windows and USERPROFILE what
	// os.UserHomeDir reads there; neither XDG_CONFIG_HOME nor HOME reaches
	// them, so the lock has to cover both explicitly or the Windows half of
	// the sandbox can rot without any test noticing.
	if appData := os.Getenv("APPDATA"); appData != configDir {
		t.Errorf("APPDATA = %q, want the sandboxed %q", appData, configDir)
	}
	if userProfile := os.Getenv("USERPROFILE"); userProfile != homeDir {
		t.Errorf("USERPROFILE = %q, want the sandboxed %q", userProfile, homeDir)
	}
	if realHome == "" {
		t.Skip("real home dir unknown; cannot assert isolation from it")
	}
	if homeDir == realHome {
		t.Errorf("sandboxed home %q is the real home %q", homeDir, realHome)
	}
	if configDir == filepath.Join(realHome, ".config") {
		t.Errorf("sandboxed config dir %q is the real one", configDir)
	}
}

// TestSetupTestVaultEnvSandboxesHostGlobals is the same lock for the other
// cmd/vp helper. setupTestVaultEnv returns only the vault root, so the
// assertions read the environment rather than a returned path.
func TestSetupTestVaultEnvSandboxesHostGlobals(t *testing.T) {
	setupTestVaultEnv(t)

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	if realHome != "" && home == realHome {
		t.Errorf("os.UserHomeDir() = %q, the real home", home)
	}
	if os.Getenv("USERPROFILE") != home {
		t.Errorf("USERPROFILE = %q, want %q", os.Getenv("USERPROFILE"), home)
	}
	configDir := os.Getenv("XDG_CONFIG_HOME")
	if configDir == "" || (realHome != "" && configDir == filepath.Join(realHome, ".config")) {
		t.Errorf("XDG_CONFIG_HOME = %q, want a sandboxed dir", configDir)
	}
	if os.Getenv("APPDATA") != configDir {
		t.Errorf("APPDATA = %q, want %q", os.Getenv("APPDATA"), configDir)
	}
	// The model cache is sandboxed with the rest: no setupTestVaultEnv test
	// may construct the model (forbidVaultEmbedder), so there is nothing a
	// host cache would keep warm.
	if want := filepath.Join(home, ".cache"); os.Getenv("XDG_CACHE_HOME") != want {
		t.Errorf("XDG_CACHE_HOME = %q, want %q under the sandboxed home",
			os.Getenv("XDG_CACHE_HOME"), want)
	}
}

func TestInitCreatesConfig(t *testing.T) {
	initTestEnv(t, true) // skip global init
	dir := t.TempDir()
	markProjectDir(t, dir)
	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{dir, "--name", "test-proj"})
	if code != cli.ExitOK {
		t.Errorf("exit code = %d", code)
	}

	configPath := filepath.Join(dir, project.ConfigFileName)
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("config not created: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, `name = "test-proj"`) {
		t.Errorf("config missing project name: %s", content)
	}
	// The richer template carries a [meta] schema-version block.
	if !strings.Contains(content, "[meta]") {
		t.Errorf("cwd config missing [meta] block: %s", content)
	}
	if !strings.Contains(content, "version_major = 1") {
		t.Errorf("cwd config missing version_major: %s", content)
	}
	// Identity-only marker (ADR-012 Option (b)): the tracked marker must carry
	// no active vault_path — the resolver refuses a git-tracked marker that does.
	if strings.Contains(content, "\nvault_path = ") {
		t.Errorf("tracked marker must be identity-only (no active vault_path): %s", content)
	}
}

// After a successful init, the vault holds the project's commands/skills
// scaffold and NO Projects/<slug>/config.toml: that per-project vault config is
// retired, and vp init was its main writer (task
// move-per-project-config-out-of-the-shared-vault, criterion A4).
func TestInitCreatesNoVaultProjectConfig(t *testing.T) {
	configDir, _ := initTestEnv(t, true)
	// Read the vault path set by initTestEnv.
	globalData, err := os.ReadFile(filepath.Join(configDir, "vibe-palace", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	// Crude extract — the helper wrote: vault_path = "<path>"
	vaultDir := ""
	for line := range strings.SplitSeq(string(globalData), "\n") {
		if after, ok := strings.CutPrefix(line, "vault_path = "); ok {
			vaultDir = strings.Trim(after, `"`)
			break
		}
	}
	if vaultDir == "" {
		t.Fatal("could not determine vault path from global config")
	}

	dir := t.TempDir()
	markProjectDir(t, dir)
	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{dir, "--name", "vp-init-proj"})
	if code != cli.ExitOK {
		t.Fatalf("exit code = %d", code)
	}

	vpCfg := filepath.Join(vaultDir, "Projects", "vp-init-proj", "config.toml")
	if _, err := os.Lstat(vpCfg); !os.IsNotExist(err) {
		t.Errorf("%s exists (lstat err: %v), want absent: vp init must not write the retired per-project vault config", vpCfg, err)
	}
	for _, rel := range []string{"commands/README.md", "skills/README.md"} {
		p := filepath.Join(vaultDir, "Projects", "vp-init-proj", filepath.FromSlash(rel))
		if _, err := os.Stat(p); err != nil {
			t.Errorf("vp init did not scaffold %s: %v", p, err)
		}
	}
}

func TestInitWithDomainAndTags(t *testing.T) {
	initTestEnv(t, true)
	dir := t.TempDir()
	markProjectDir(t, dir)
	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{dir, "--name", "myapp", "--domain", "work", "--tags", "go,cli"})
	if code != cli.ExitOK {
		t.Errorf("exit code = %d", code)
	}

	data, _ := os.ReadFile(filepath.Join(dir, project.ConfigFileName))
	content := string(data)
	if !strings.Contains(content, `domain = "work"`) {
		t.Errorf("missing domain: %s", content)
	}
	if !strings.Contains(content, "tags") {
		t.Errorf("missing tags: %s", content)
	}
}

// foldSpace collapses every run of whitespace (including a wrapped line's own
// newline + hanging indent) to a single space, so a substring check against
// check.PrintRows-rendered output tests the logical phrase a reader sees
// rather than the physical line layout writeEntry's word-wrap produced.
func foldSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

// TestInitFailsOnMalformedMarker is the CLI-side twin of
// internal/onboard's TestOnboardRun_MalformedMarkerFails.
//
// It was TestInitRefusesOverwrite, and both its name and its premise stopped
// being true when the marker gate came out. The gate returned ExitOK the
// moment a .vibe-palace.toml existed, whatever was in it; the fixture's file
// contains the single word "exists", which is not valid TOML. With the gate
// gone, Plan sees a file missing every canonical key and plans an Update, and
// storage.PresentKeys — a line scanner — cannot tell the difference. So the
// same fixture now exercises the parse gate instead: a Fail row naming the
// file and the verbatim parse error, and a non-zero exit.
//
// The setup is kept verbatim on purpose. It is the exact shape an operator
// produces by hand-editing the marker and getting it wrong.
func TestInitFailsOnMalformedMarker(t *testing.T) {
	initTestEnv(t, true)
	dir := t.TempDir()
	// Create existing project config.
	os.WriteFile(filepath.Join(dir, project.ConfigFileName), []byte("exists"), 0o644)

	var code int
	out := captureStdout(t, func() {
		cmd := cmdInit(cli.BuildInfo{Version: "test"})
		code = cmd.Run([]string{dir, "--name", "test"})
	})
	if code == cli.ExitOK {
		t.Errorf("exit code = %d, want non-OK: the marker does not parse", code)
	}
	if !strings.Contains(out, "[FAIL] Project config") {
		t.Errorf("expected a [FAIL] Project config row:\n%s", out)
	}
	// Two DISTINCT failures, not one. cwd-project names the file the operator
	// can fix; project-scaffold, the first vault-side step, names the vault
	// that could not be opened because of it. Collapsing them would send the
	// operator to repair the wrong thing.
	if !strings.Contains(out, "[FAIL] Project templates") {
		t.Errorf("expected a separate [FAIL] Project templates row:\n%s", out)
	}
	cfgPath := filepath.Join(dir, project.ConfigFileName)
	if !strings.Contains(out, cfgPath) {
		t.Errorf("Fail row does not name the file to fix (%s):\n%s", cfgPath, out)
	}
	// Only this check is exposed to check.PrintRows's word-wrap: cfgPath (a
	// path, one atomic word) and the two "[FAIL] ..." tag+Name lines above are
	// never wrapped or split by writeEntry, but this Summary's variable-length
	// cfgPath prefix can shift where "is not valid TOML" wraps — fold
	// whitespace before checking it. See
	// testinitfailsonmalformedmarker-flakes-on-tempdir-path-length.
	if !strings.Contains(foldSpace(out), "not valid TOML") {
		t.Errorf("Fail row does not say the file is unparseable:\n%s", out)
	}
	// The operator's bytes survive, in place or as the .bak the host-local
	// upgrade branch writes before appending.
	recovered := false
	for _, p := range []string{cfgPath, cfgPath + ".bak"} {
		if data, err := os.ReadFile(p); err == nil && string(data) == "exists" {
			recovered = true
		}
	}
	if !recovered {
		t.Errorf("original bytes not recoverable from %s or its .bak", cfgPath)
	}
}

// TestNotValidTOMLSurvivesWrapBoundary proves the fix in
// TestInitFailsOnMalformedMarker deterministically, rather than relying on
// t.TempDir()'s random path length to happen to reproduce the split. It
// drives check.PrintRows directly with a synthetic Fail row shaped exactly
// like internal/onboard/steps.go's Summary (a variable-length path prefix
// immediately before "is not valid TOML"), sweeping the prefix length so the
// wrap boundary is forced into every possible position at least once.
func TestNotValidTOMLSurvivesWrapBoundary(t *testing.T) {
	const suffix = " is not valid TOML: toml: line 1: expected '.' or '=', but got '\\n' instead"
	sawSplit := false
	for pad := 0; pad <= 100; pad++ {
		path := strings.Repeat("p", 40+pad) + "/.vibe-palace.toml"
		var buf bytes.Buffer
		check.PrintRows(&buf, []check.Result{{
			Name: "Project config", Status: check.Fail, Summary: path + suffix,
		}})
		rendered := buf.String()
		if !strings.Contains(rendered, "not valid TOML") {
			sawSplit = true
		}
		if !strings.Contains(foldSpace(rendered), "not valid TOML") {
			t.Fatalf("pad=%d (path len %d): folded output still does not contain the phrase:\n%s",
				pad, len(path), rendered)
		}
	}
	if !sawSplit {
		t.Fatal("fixture never reproduced a wrap split across the 0..100 pad sweep — " +
			"widen the range or adjust the suffix so this test still proves what it claims " +
			"(that the split is real, not that it never happens to occur)")
	}
}

func TestInitInvalidName(t *testing.T) {
	initTestEnv(t, true)
	dir := t.TempDir()
	markProjectDir(t, dir)
	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{dir, "--name", "INVALID NAME!"})
	if code != cli.ExitUser {
		t.Errorf("exit code = %d, want %d (invalid name)", code, cli.ExitUser)
	}
}

// TestInitRejectsReservedDeviceName pins the fix for
// slug-validate-accepts-windows-reserved-device-names: `vp init con` (and any
// other Windows-reserved device name) must be refused AT CREATION with a
// non-zero exit, not silently degraded to a skip somewhere downstream — and no
// Projects/<name>/ directory must exist in the vault afterward.
func TestInitRejectsReservedDeviceName(t *testing.T) {
	for _, reserved := range []string{"con", "aux", "com1"} {
		t.Run(reserved, func(t *testing.T) {
			configDir, _ := initTestEnv(t, true)
			globalData, err := os.ReadFile(filepath.Join(configDir, "vibe-palace", "config.toml"))
			if err != nil {
				t.Fatal(err)
			}
			vaultDir := ""
			for line := range strings.SplitSeq(string(globalData), "\n") {
				if after, ok := strings.CutPrefix(line, "vault_path = "); ok {
					vaultDir = strings.Trim(after, `"`)
					break
				}
			}
			if vaultDir == "" {
				t.Fatal("could not determine vault path from global config")
			}

			dir := t.TempDir()
			markProjectDir(t, dir)
			cmd := cmdInit(cli.BuildInfo{Version: "test"})
			code := cmd.Run([]string{dir, "--name", reserved})
			if code != cli.ExitUser {
				t.Errorf("exit code = %d, want %d (reserved device name %q)", code, cli.ExitUser, reserved)
			}

			// Refused at creation, not just reported: the cwd-side marker
			// must not exist either.
			if _, err := os.Stat(filepath.Join(dir, project.ConfigFileName)); err == nil {
				t.Errorf("%s was written despite the reserved name being refused", project.ConfigFileName)
			}
			if _, err := os.Stat(filepath.Join(vaultDir, "Projects", reserved)); err == nil {
				t.Errorf("Projects/%s was created in the vault despite the reserved name being refused", reserved)
			}
		})
	}
}

func TestInitAutoDetectsName(t *testing.T) {
	initTestEnv(t, true)
	dir := filepath.Join(t.TempDir(), "my-project")
	os.MkdirAll(dir, 0o755)
	markProjectDir(t, dir)

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{dir})
	if code != cli.ExitOK {
		t.Errorf("exit code = %d", code)
	}

	data, _ := os.ReadFile(filepath.Join(dir, project.ConfigFileName))
	if !strings.Contains(string(data), "my-project") {
		t.Errorf("expected auto-detected name: %s", data)
	}
}

func TestInitBadFlags(t *testing.T) {
	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{"--unknown-flag"})
	if code != cli.ExitUser {
		t.Errorf("exit code = %d, want %d (bad flags)", code, cli.ExitUser)
	}
}

func TestInitGlobalAndProject(t *testing.T) {
	configDir, _ := initTestEnv(t, false) // no pre-created config
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{projDir, "--name", "myapp", "--vault-path", vaultDir})
	if code != cli.ExitOK {
		t.Fatalf("exit code = %d", code)
	}

	// Global config must exist.
	globalConfig := filepath.Join(configDir, "vibe-palace", "config.toml")
	if _, err := os.Stat(globalConfig); err != nil {
		t.Errorf("global config not created: %v", err)
	}

	// Project config must exist.
	projConfig := filepath.Join(projDir, project.ConfigFileName)
	if _, err := os.Stat(projConfig); err != nil {
		t.Errorf("project config not created: %v", err)
	}
}

func TestInitSkipsExistingConfig(t *testing.T) {
	configDir, _ := initTestEnv(t, true) // pre-create config

	// Read the existing config content.
	globalConfig := filepath.Join(configDir, "vibe-palace", "config.toml")
	before, _ := os.ReadFile(globalConfig)

	projDir := t.TempDir()
	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	cmd.Run([]string{projDir, "--name", "test"})

	// Config must not have been overwritten. Plain `vp init` now registers the
	// vault the project resolves to (task vp-init-converges-vault-identity-and-
	// registration), which appends a [vaults.*] entry; every line the operator
	// already had must survive it.
	after, _ := os.ReadFile(globalConfig)
	for _, l := range strings.Split(strings.TrimSpace(string(before)), "\n") {
		if l != "" && !strings.Contains(string(after), l) {
			t.Errorf("global config was overwritten: the line %q is gone:\n%s", l, after)
		}
	}
}

func TestInitVaultPathFlag(t *testing.T) {
	configDir, _ := initTestEnv(t, false)
	vaultDir := filepath.Join(t.TempDir(), "custom-vault")

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	// Run from a temp dir (not home) so project init is attempted but fails gracefully.
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	code := cmd.Run([]string{projDir, "--vault-path", vaultDir, "--name", "test"})
	if code != cli.ExitOK {
		t.Fatalf("exit code = %d", code)
	}

	// Verify config has custom vault path.
	data, _ := os.ReadFile(filepath.Join(configDir, "vibe-palace", "config.toml"))
	if !strings.Contains(string(data), vaultDir) {
		t.Errorf("config does not contain custom vault path %s: %s", vaultDir, data)
	}

	// Vault directory must have been created.
	if _, err := os.Stat(vaultDir); err != nil {
		t.Errorf("vault directory not created: %v", err)
	}

	// ADR-012 Option (b) / U4 (R3 fold-in): the cwd marker is IDENTITY-ONLY — it
	// must NOT carry an active vault_path.
	cwdFile := filepath.Join(projDir, project.ConfigFileName)
	cwdData, err := os.ReadFile(cwdFile)
	if err != nil {
		t.Fatalf("cwd config not created: %v", err)
	}
	for _, line := range strings.Split(string(cwdData), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "vault_path") {
			t.Errorf("cwd marker carries an active vault_path (ADR-012 Option (b) forbids it):\n%q\nmarker:\n%s", line, cwdData)
		}
	}
	// U5: the tier-1 override lives in the gitignored .vibe-palace/local.toml.
	override, err := os.ReadFile(filepath.Join(projDir, ".vibe-palace", "local.toml"))
	if err != nil {
		t.Fatalf("U5 must write the override to .vibe-palace/local.toml: %v", err)
	}
	if !strings.Contains(string(override), "vault_path = \""+vaultDir+"\"") {
		t.Errorf("local.toml override missing vault_path = %q:\n%s", vaultDir, override)
	}
}

// When the global config already exists and --vault-path names a vault that
// becomes a real git vault differing from the host default, vp init writes a
// durable tier-2 [project_vaults] binding (ADR-012 rule 6, amended 2026-10-12),
// NOT a tracked cwd-marker vault_path (rule 2) — this is the work/personal split
// use case on its current, git-vault footing. (The no-git / untracked / nested
// variant keeps the tier-1 marker; see TestInitNoGitFlag and
// TestInitIntoANestedVaultDoesNotFail.)
func TestInitVaultPathWritesCwdOverride(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	configDir, _ := initTestEnv(t, true) // global config already exists (git_enabled = true)
	altVault := filepath.Join(t.TempDir(), "alt-vault")

	projDir := t.TempDir()
	markProjectDir(t, projDir)
	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{projDir, "--vault-path", altVault, "--name", "alt-proj"})
	if code != cli.ExitOK {
		t.Fatalf("exit code = %d", code)
	}

	// The global config carries the durable [project_vaults] binding; its own
	// vault_path is NOT rewritten to altVault.
	globalData, _ := os.ReadFile(filepath.Join(configDir, "vibe-palace", "config.toml"))
	if !strings.Contains(string(globalData), "alt-proj = \""+altVault+"\"") {
		t.Errorf("global config missing the [project_vaults] binding:\n%s", globalData)
	}
	if strings.Contains(string(globalData), "vault_path = \""+altVault+"\"") {
		t.Errorf("global vault_path was rewritten to the override path:\n%s", globalData)
	}

	// The tracked marker is identity only — no active vault_path (rule 2).
	cwdData, err := os.ReadFile(filepath.Join(projDir, project.ConfigFileName))
	if err != nil {
		t.Fatalf("cwd config not created: %v", err)
	}
	for _, line := range strings.Split(string(cwdData), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "vault_path") {
			t.Errorf("cwd marker must be identity-only (no active vault_path):\n%s", cwdData)
			break
		}
	}

	// And resolving from the project dir picks up the binding (tier 2).
	path, source, err := storage.ResolveVaultPath(projDir)
	if err != nil {
		t.Fatalf("ResolveVaultPath: %v", err)
	}
	if path != altVault {
		t.Errorf("resolved path = %q, want %q", path, altVault)
	}
	if !strings.HasPrefix(source, "binding:") {
		t.Errorf("source = %q, want binding: prefix", source)
	}
}

func TestInitNoGitFlag(t *testing.T) {
	configDir, _ := initTestEnv(t, false)
	projDir := t.TempDir()
	vaultDir := filepath.Join(t.TempDir(), "vault")

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{projDir, "--no-git", "--name", "test", "--vault-path", vaultDir})
	if code != cli.ExitOK {
		t.Fatalf("exit code = %d", code)
	}

	data, _ := os.ReadFile(filepath.Join(configDir, "vibe-palace", "config.toml"))
	if !strings.Contains(string(data), "git_enabled = false") {
		t.Errorf("config should have git_enabled = false: %s", data)
	}
}

// captureStdout runs fn while redirecting os.Stdout to a pipe and returns
// the captured bytes. It is the minimum plumbing needed to assert on the
// status table that `vp init` renders at end-of-run.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() {
		buf := make([]byte, 0, 4096)
		tmp := make([]byte, 4096)
		for {
			n, err := r.Read(tmp)
			if n > 0 {
				buf = append(buf, tmp[:n]...)
			}
			if err != nil {
				break
			}
		}
		done <- string(buf)
	}()
	fn()
	_ = w.Close()
	os.Stdout = orig
	return <-done
}

// TestInitStatusTableRendered verifies that vp init writes a status table
// with the expected [pass|skip] rows and summary line to stdout.
//
// # The byte-compatibility promise was dropped when onboarding moved to
// # internal/onboard, and these are the rows that changed
//
// The step table made three things visible that the old inline orchestration
// hid, and each is asserted below rather than left to be discovered:
//
//  1. VAULT-PROJECT IS ITS OWN ROW. It used to be a Details line appended to
//     the Project config row, and ONLY on failure — a successful
//     vault-project write rendered nothing at all. It is a Step now, so it
//     gets a row in both directions.
//  2. PROJECT-SCAFFOLD GAINS A SKIP. It already had a "Project templates" row,
//     but when vault-project failed the old code simply did not render one
//     (cmd_init.go's `if vaultProjectOK` guard). With Needs it produces a Skip
//     naming the prerequisite.
//  3. A RE-INIT REPORTS THREE OMISSIONS. See TestInitFreshThenIdempotent.
func TestInitStatusTableRendered(t *testing.T) {
	initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")

	out := captureStdout(t, func() {
		cmd := cmdInit(cli.BuildInfo{Version: "test"})
		if code := cmd.Run([]string{projDir, "--name", "alpha", "--vault-path", vaultDir, "--no-git"}); code != cli.ExitOK {
			t.Fatalf("exit code = %d", code)
		}
	})

	wantFragments := []string{
		"vp init — vibe-palace test",
		"[pass] Global config",
		"[pass] Vault",
		"[pass] Project config",
		"go.mod detected",
		// Unchanged in the happy path — pinned here because change (2) above
		// gives this row a second, Skip spelling. It is the only vault-side
		// row since the Vault project row retired with the file it wrote.
		"[pass] Project templates",
		// init manages AGENTS.md as a host-local bootstrap shim, so even a
		// fresh tmpdir reports an Agent wiring row for it. The copilot
		// candidate still produces a [skip] row (.github/ absent).
		"Agent wiring",
		"AGENTS.md",
		"[skip] Agent wiring",
		"Summary:",
		"it is idempotent",
	}
	for _, frag := range wantFragments {
		if !strings.Contains(out, frag) {
			t.Errorf("missing %q in output:\n%s", frag, out)
		}
	}
	// init has no Templates pass, so a first install has no Templates row.
	if strings.Contains(out, "] Templates:") {
		t.Errorf("unexpected Templates row:\n%s", out)
	}
	if strings.Contains(out, "Vault project") || strings.Contains(out, "Projects/alpha/config.toml") {
		t.Errorf("init still reports the retired per-project vault config:\n%s", out)
	}
}

// TestInitFreshThenIdempotent proves the three-stage sequence from the
// Phase 1 plan: a fresh init creates all artifacts, a re-run on the same
// directory is idempotent (no overwrites, still ExitOK), and the status
// table on the second run reports [info] for the already-present rows.
func TestInitFreshThenIdempotent(t *testing.T) {
	initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")
	args := []string{projDir, "--name", "alpha", "--vault-path", vaultDir, "--no-git"}

	// Stage 1: fresh run creates the full fileset.
	out1 := captureStdout(t, func() {
		cmd := cmdInit(cli.BuildInfo{Version: "test"})
		if code := cmd.Run(args); code != cli.ExitOK {
			t.Fatalf("stage 1 exit = %d", code)
		}
	})
	if !strings.Contains(out1, "[pass] Project config") {
		t.Errorf("stage 1 missing [pass] Project config row:\n%s", out1)
	}

	cwdCfg := filepath.Join(projDir, project.ConfigFileName)
	before, err := os.ReadFile(cwdCfg)
	if err != nil {
		t.Fatalf("stage 1 did not create %s: %v", cwdCfg, err)
	}

	// Stage 2: idempotent re-run — exit OK, no overwrite, both global and
	// project configs report [info] (already exists).
	out2 := captureStdout(t, func() {
		cmd := cmdInit(cli.BuildInfo{Version: "test"})
		if code := cmd.Run(args); code != cli.ExitOK {
			t.Fatalf("stage 2 exit = %d", code)
		}
	})
	after, _ := os.ReadFile(cwdCfg)
	if string(before) != string(after) {
		t.Error("stage 2 overwrote existing project config")
	}
	if !strings.Contains(out2, "[info] Global config") {
		t.Errorf("stage 2 missing [info] Global config row:\n%s", out2)
	}
	// CHANGED, deliberately, and this is the whole point of deleting the
	// marker gate. Stage 2 used to render three [skip] rows: the gate saw
	// <dir>/.vibe-palace.toml, declared the project onboarded, and returned
	// three Omissions pointing at `vp config sync`. That is what made `vp init`
	// a permanent no-op over any project whose marker was written by something
	// other than `vp init` — every project the MCP vp_init tool ever touched.
	//
	// The three project-config steps now RUN on a re-init and report the truth:
	// nothing to do. [info] Global config above stays a skip row, because that
	// is a DIFFERENT gate (does this machine have a vibe-palace at all) and it
	// is deliberately kept — see TestInitSkipsExistingConfig.
	for _, want := range []string{
		"[pass] Project config",
		// [info], not [pass], and the wording is the point. The step RAN — it
		// is no longer gated away — and it reports what it found rather than
		// what it would have done: "scaffolded …" printed unconditionally is a
		// claim about work this run did not do, which is the same
		// report-more-than-you-did defect in miniature.
		"[info] Project templates",
		"already present — nothing to scaffold",
	} {
		if !strings.Contains(out2, want) {
			t.Errorf("stage 2 missing %q:\n%s", want, out2)
		}
	}
	for _, unwanted := range []string{
		"[skip] Vault project",
		"[skip] Project templates",
		"vp config sync --tier project --cwd",
		// The converged run must not claim it scaffolded anything.
		"scaffolded Projects/alpha",
	} {
		if strings.Contains(out2, unwanted) {
			t.Errorf("stage 2 still carries the deleted marker gate's %q:\n%s", unwanted, out2)
		}
	}
	// The vault-side artifacts a re-init used to skip must be present and
	// unchanged — the file-level statement of the same property.
	for _, rel := range []string{
		filepath.Join("Projects", "alpha", "commands", "README.md"),
		filepath.Join("Projects", "alpha", "skills", "README.md"),
	} {
		if _, err := os.Stat(filepath.Join(vaultDir, rel)); err != nil {
			t.Errorf("stage 2: vault artifact %s missing: %v", rel, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(vaultDir, "Projects", "alpha", "config.toml")); !os.IsNotExist(err) {
		t.Errorf("stage 2: Projects/alpha/config.toml exists (lstat err: %v); nothing writes the retired vault config", err)
	}
	// And the advisory says what a re-init deliberately does NOT do.
	for _, want := range []string{"vp commands upgrade", "vp commands reset", "vp skills reset"} {
		if !strings.Contains(out2, want) {
			t.Errorf("stage 2 missing upgrade advisory %q:\n%s", want, out2)
		}
	}
	// The five downstream steps still RUN on a re-init — that is what makes
	// `vp init` idempotent rather than inert.
	for _, want := range []string{"Agent wiring", "Slash-command shims", "Project .gitignore"} {
		if !strings.Contains(out2, want) {
			t.Errorf("stage 2 missing downstream row %q:\n%s", want, out2)
		}
	}
}

// TestInitMatchesConfigSyncDryRun proves the Phase 3 acceptance criterion:
// after `vp init`, running `vp config sync --dry-run` reports no actionable
// drift across the config tiers — the two commands' reconcilers see the
// same world.
func TestInitMatchesConfigSyncDryRun(t *testing.T) {
	initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	if code := cmd.Run([]string{projDir, "--name", "parity", "--vault-path", vaultDir, "--no-git"}); code != cli.ExitOK {
		t.Fatalf("init exit = %d", code)
	}

	out := captureStdout(t, func() {
		if code := runConfigSync([]string{"--project-root", projDir, "--dry-run"}); code != cli.ExitOK {
			t.Fatalf("config sync --dry-run exit = %d", code)
		}
	})
	if strings.Contains(out, "[Create]") || strings.Contains(out, "[Update]") {
		t.Errorf("config sync after init reported actionable drift:\n%s", out)
	}
}

// TestInitDetectsManifestOnlyProject confirms that vp init treats a
// directory with only a go.mod (no .git) as a project — the multi-manifest
// heuristic added in Phase 1.
func TestInitDetectsManifestOnlyProject(t *testing.T) {
	initTestEnv(t, true)
	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Explicitly no .git dir.

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	if code := cmd.Run([]string{projDir, "--name", "manifest-only"}); code != cli.ExitOK {
		t.Fatalf("exit code = %d", code)
	}

	if _, err := os.Stat(filepath.Join(projDir, project.ConfigFileName)); err != nil {
		t.Errorf("project config not created on manifest-only dir: %v", err)
	}
}

// TestInitForceSkipInSandboxedHome verifies that when cwd resolves to
// the user's $HOME, project init is force-skipped regardless of any
// project signals present. initTestEnv sandboxes $HOME to a tmpdir so the
// test does not touch the developer's real home.
//
// This is the sole cover for the force-skip branch. A second test,
// TestInitSkipsProjectInHomeDir, was deleted once HOME became sandboxed:
// it planted no project signal, so it exercised the "no signal" skip and
// never the $HOME one its name claimed. Planting a signal to fix it would
// have made it a duplicate of this test, which asserts the stronger
// property — the skip fires even WITH a go.mod present.
func TestInitForceSkipInSandboxedHome(t *testing.T) {
	_, fakeHome := initTestEnv(t, true)

	// Even with a go.mod present, running init *at* $HOME must skip.
	if err := os.WriteFile(filepath.Join(fakeHome, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() {
		cmd := cmdInit(cli.BuildInfo{Version: "test"})
		if code := cmd.Run([]string{fakeHome, "--name", "should-not-exist"}); code != cli.ExitOK {
			t.Fatalf("exit code = %d", code)
		}
	})

	if _, err := os.Stat(filepath.Join(fakeHome, project.ConfigFileName)); err == nil {
		t.Error("project config should not be created at $HOME")
	}
	if !strings.Contains(out, "[skip] Project config") {
		t.Errorf("expected [skip] Project config row for $HOME, got:\n%s", out)
	}
}

// TestInitEmitsShims verifies that vp init writes a vpc-<name>.md shim into
// .claude/commands/ for every command the resolver reports, that the files
// carry the shim marker, and that re-running init is a no-op (Apply records
// every file as Unchanged).
func TestInitEmitsShims(t *testing.T) {
	// initTestEnv isolates HOME so live user-global surfaces do not trigger
	// the Phase 4b skip path (GlobalSurfacesHealthy).
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg"))
	configDir, _ := initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	if code := cmd.Run([]string{projDir, "--name", "shimtest", "--vault-path", vaultDir}); code != cli.ExitOK {
		t.Fatalf("first init exit code = %d", code)
	}
	_ = configDir // silence unused

	shimDir := filepath.Join(projDir, ".claude", "commands")
	entries, err := os.ReadDir(shimDir)
	if err != nil {
		t.Fatalf("read shim dir: %v", err)
	}
	var shimFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "vpc-") && strings.HasSuffix(e.Name(), ".md") {
			shimFiles = append(shimFiles, e.Name())
		}
	}
	if len(shimFiles) == 0 {
		t.Fatalf("no vpc-*.md shims emitted in %s", shimDir)
	}

	// Spot-check: the first shim must carry the marker.
	first := filepath.Join(shimDir, shimFiles[0])
	body, err := os.ReadFile(first)
	if err != nil {
		t.Fatalf("read shim %s: %v", first, err)
	}
	if !strings.Contains(string(body), "vibe-palace:shim v=") {
		t.Errorf("shim %s missing marker:\n%s", first, body)
	}

	// Status row appears in init output.
	out := captureStdout(t, func() {
		cmd2 := cmdInit(cli.BuildInfo{Version: "test"})
		if code := cmd2.Run([]string{projDir, "--name", "shimtest"}); code != cli.ExitOK {
			t.Fatalf("second init exit code = %d", code)
		}
	})
	if !strings.Contains(out, "Slash-command shims") {
		t.Errorf("expected Slash-command shims status row in:\n%s", out)
	}
	// Second run must be all-unchanged (idempotent).
	if !strings.Contains(out, "added 0") || !strings.Contains(out, "updated 0") {
		t.Errorf("second init should be idempotent; got:\n%s", out)
	}
}

// TestInitManagesAgentsFile verifies that `vp init` treats AGENTS.md like a
// host-local vp-managed bootstrap shim: it is created (even when absent from a
// fresh project), carries the managed vibe-palace block, and is gitignored.
func TestInitManagesAgentsFile(t *testing.T) {
	initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	if code := cmd.Run([]string{projDir, "--name", "agentstest", "--vault-path", vaultDir}); code != cli.ExitOK {
		t.Fatalf("init exit code = %d", code)
	}

	// AGENTS.md created and carries the managed block.
	agents, err := os.ReadFile(filepath.Join(projDir, "AGENTS.md"))
	if err != nil {
		t.Fatalf("AGENTS.md not created: %v", err)
	}
	if !strings.Contains(string(agents), "<!-- vibe-palace:begin ") {
		t.Errorf("AGENTS.md missing managed block:\n%s", agents)
	}

	// Project .gitignore ignores the host-local AGENTS.md shim.
	gi, err := os.ReadFile(filepath.Join(projDir, ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	if !strings.Contains(string(gi), "/AGENTS.md") {
		t.Errorf(".gitignore missing /AGENTS.md:\n%s", gi)
	}
}

// TestInitShimsCustomFileLeftAlone verifies that a user-authored
// .claude/commands/vpc-mine.md without our marker is reported as custom
// and never overwritten by init.
func TestInitShimsCustomFileLeftAlone(t *testing.T) {
	initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")

	shimDir := filepath.Join(projDir, ".claude", "commands")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customPath := filepath.Join(shimDir, "vpc-mine.md")
	customBody := "# my hand-rolled shim — keep me\n"
	if err := os.WriteFile(customPath, []byte(customBody), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	if code := cmd.Run([]string{projDir, "--name", "customtest", "--vault-path", vaultDir}); code != cli.ExitOK {
		t.Fatalf("init exit code = %d", code)
	}

	got, err := os.ReadFile(customPath)
	if err != nil {
		t.Fatalf("read custom shim: %v", err)
	}
	if string(got) != customBody {
		t.Errorf("custom shim was modified:\n got: %q\nwant: %q", got, customBody)
	}
}

// TestInitShimsSkippedWhenNoProject verifies initShimWiring emits no row
// when the project config could not be created — here because the target dir
// carries no project signal. (It does NOT reach the $HOME force-skip: the
// sandboxed home is a bare tmpdir, so DetectSignal returns SignalNone from
// the marker walk, never from isForceSkipDir. TestInitForceSkipInSandboxedHome
// is the cover for that branch.) The agent-wiring skip row is the
// user-visible signal; the shim row must stay silent rather than echo a
// redundant skip.
func TestInitShimsSkippedWhenNoProject(t *testing.T) {
	_, fakeHome := initTestEnv(t, true)

	out := captureStdout(t, func() {
		cmd := cmdInit(cli.BuildInfo{Version: "test"})
		if code := cmd.Run([]string{fakeHome, "--name", "x"}); code != cli.ExitOK {
			t.Fatalf("exit code = %d", code)
		}
	})
	if strings.Contains(out, "Slash-command shims") {
		t.Errorf("did not expect Slash-command shims row when project init skipped:\n%s", out)
	}
}

// TestInitWritesNoTemplatesTree pins that `vp init` has no Templates pass at
// all. Templates/ is override-only (ADR-008): the embedded floor is served
// directly, so a fresh install has nothing to put there — and init does not
// even create the directory or the lock, because it never writes, prunes or
// reconciles that tree. `vp config sync` owns it. The vault .gitignore still carries every
// canonical pattern, now written by the Vault step alone.
func TestInitWritesNoTemplatesTree(t *testing.T) {
	initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")

	out := captureStdout(t, func() {
		cmd := cmdInit(cli.BuildInfo{Version: "test"})
		if code := cmd.Run([]string{projDir, "--name", "tpl-test", "--vault-path", vaultDir, "--no-git"}); code != cli.ExitOK {
			t.Fatalf("exit code = %d", code)
		}
	})

	if _, err := os.Stat(filepath.Join(vaultDir, "Templates")); !os.IsNotExist(err) {
		t.Errorf("init created <vault>/Templates (stat err=%v); it must not touch that tree", err)
	}
	if _, err := os.Stat(filepath.Join(vaultDir, ".vibe-palace", "templates.lock")); !os.IsNotExist(err) {
		t.Errorf("init created the retired .vibe-palace/templates.lock (stat err=%v); no vp from this release writes it", err)
	}
	if strings.Contains(out, "] Templates:") {
		t.Errorf("init still renders a Templates row:\n%s", out)
	}

	// The embedded floor still resolves a command byte-for-byte.
	content, source, err := context.NewResolver(vaultDir).Resolve("command:wrap", "")
	if err != nil {
		t.Fatalf("resolve command:wrap: %v", err)
	}
	if source != "embedded" {
		t.Errorf("command:wrap resolved from %q, want embedded", source)
	}
	if content == "" {
		t.Error("command:wrap resolved empty from embedded floor")
	}

	// .gitignore must contain every canonical pattern (including the *.bak /
	// *.new sidecar patterns) — the Vault step wrote it.
	giData, err := os.ReadFile(filepath.Join(vaultDir, ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	gi := string(giData)
	for _, want := range storage.CanonicalGitignorePatterns {
		if !strings.Contains(gi, want) {
			t.Errorf(".gitignore missing pattern %q; got:\n%s", want, gi)
		}
	}
}

// TestInitIgnoresVaultTemplateOverrides is the regression lock for defect A:
// a first install onto a vault that already holds Templates/ files must not
// fail on them, must not prune them, and must not touch them at all.
//
// At 2581f4b this exited 2 — "[FAIL] Templates: template_tree Apply: received
// ActionPrompt ... orchestrator must resolve Prompt actions before Apply" —
// with the global config already written, so the next run took the
// config-exists gate and exited 0 without ever looking again. The mirror is
// chosen to sort BEFORE both overrides, so that old pass had already pruned it
// by the time it failed: the byte-identity assertion bites there too, not only
// the exit code.
func TestInitIgnoresVaultTemplateOverrides(t *testing.T) {
	initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")

	resources, err := templates.WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded: %v", err)
	}
	// Plan order is WalkEmbedded order, so the first command sorts before the
	// others in the plan.
	var cmds []templates.Resource
	for _, res := range resources {
		if strings.HasPrefix(res.RelPath, "commands/") {
			cmds = append(cmds, res)
		}
	}
	if len(cmds) < 3 {
		t.Fatalf("need at least 3 embedded commands to seed three cases, have %d", len(cmds))
	}
	mirror, stale, noLock := cmds[0], cmds[1], cmds[len(cmds)-1]

	// A byte-identical mirror, which a sync would prune.
	seedTemplateOverride(t, vaultDir, mirror.RelPath, mirror.Bytes)
	// An operator's override.
	seedTemplateOverride(t, vaultDir, stale.RelPath, []byte("# my tracked override\n"))
	// A second, hand-written override.
	noLockPath := filepath.Join(vaultDir, "Templates", filepath.FromSlash(noLock.RelPath))
	if err := os.WriteFile(noLockPath, []byte("# my hand-written override\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	seeded := map[string][]byte{}
	for _, res := range []templates.Resource{mirror, stale, noLock} {
		p := filepath.Join(vaultDir, "Templates", filepath.FromSlash(res.RelPath))
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		seeded[p] = b
	}
	// A retired templates.lock an old binary left: init must not touch it.
	lockPath := filepath.Join(vaultDir, ".vibe-palace", "templates.lock")
	lockBefore := []byte("[entries]\n  [entries.\"Templates/" + stale.RelPath + "\"]\n    embedded_sha = \"" + strings.Repeat("0", 64) + "\"\n")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, lockBefore, 0o644); err != nil {
		t.Fatal(err)
	}

	var code int
	out := captureStdout(t, func() {
		code = cmdInit(cli.BuildInfo{Version: "test"}).Run(
			[]string{projDir, "--name", "overrides", "--vault-path", vaultDir, "--no-git"})
	})
	// Errorf, not Fatalf: at 2581f4b the file assertions below are the ones
	// that show what the old pass did before it failed (it pruned the mirror),
	// so they must still run when the exit code is wrong.
	if code != cli.ExitOK {
		t.Errorf("first install over a vault with Templates/ overrides: exit = %d, want ExitOK\n%s", code, out)
	}
	if strings.Contains(out, "] Templates:") {
		t.Errorf("init rendered a Templates row:\n%s", out)
	}
	for _, want := range []string{"[pass] Project config", "[pass] Project templates"} {
		if !strings.Contains(out, want) {
			t.Errorf("onboarding did not run: missing %q\n%s", want, out)
		}
	}

	for p, want := range seeded {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Errorf("seeded %s is gone: %v", p, err)
			continue
		}
		if string(got) != string(want) {
			t.Errorf("seeded %s was rewritten", p)
		}
	}
	_ = filepath.WalkDir(filepath.Join(vaultDir, "Templates"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && (strings.HasSuffix(p, ".bak") || strings.HasSuffix(p, ".new")) {
			t.Errorf("init left a sidecar under Templates/: %s", p)
		}
		return nil
	})
	lockAfter, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("templates.lock is gone: %v", err)
	}
	if string(lockAfter) != string(lockBefore) {
		t.Errorf("templates.lock was rewritten:\nbefore:\n%s\nafter:\n%s", lockBefore, lockAfter)
	}
}

// TestInitTopsUpExistingVaultGitignore pins the one effect of the deleted
// Templates pass that had to survive it: a first install onto an existing
// vault whose .gitignore lacks canonical lines gets them — now from the Vault
// step, reported as a Details line, and only when something was added.
func TestInitTopsUpExistingVaultGitignore(t *testing.T) {
	initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	vaultDir := filepath.Join(t.TempDir(), "vault")
	if err := os.MkdirAll(vaultDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// One custom line first, then half the canonical set.
	var seedLines []string
	for i, p := range storage.CanonicalGitignorePatterns {
		if i%2 == 0 {
			seedLines = append(seedLines, p)
		}
	}
	const custom = "my-scratch/"
	gi := filepath.Join(vaultDir, ".gitignore")
	if err := os.WriteFile(gi, []byte(custom+"\n"+strings.Join(seedLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantAdded := len(storage.CanonicalGitignorePatterns) - len(seedLines)
	args := []string{projDir, "--name", "topup", "--vault-path", vaultDir, "--no-git"}

	out := captureStdout(t, func() {
		if code := cmdInit(cli.BuildInfo{Version: "test"}).Run(args); code != cli.ExitOK {
			t.Fatalf("exit = %d", code)
		}
	})
	detail := fmt.Sprintf("vault .gitignore: added %d canonical line(s)", wantAdded)
	if !strings.Contains(out, detail) {
		t.Errorf("Vault row missing %q:\n%s", detail, out)
	}
	data, err := os.ReadFile(gi)
	if err != nil {
		t.Fatal(err)
	}
	if first, _, _ := strings.Cut(string(data), "\n"); first != custom {
		t.Errorf("custom line moved or was lost; first line = %q:\n%s", first, data)
	}
	missing, err := storage.MissingVaultGitignorePatterns(vaultDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 0 {
		t.Errorf("canonical lines still missing after init: %v", missing)
	}

	// A second first install — global config removed so the Vault step runs
	// again — finds nothing to add: no Details line, and no rewrite.
	cfgPath, err := storage.VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(gi)
	if err != nil {
		t.Fatal(err)
	}
	out2 := captureStdout(t, func() {
		if code := cmdInit(cli.BuildInfo{Version: "test"}).Run(args); code != cli.ExitOK {
			t.Fatalf("second run exit = %d", code)
		}
	})
	if strings.Contains(out2, "vault .gitignore: added") {
		t.Errorf("second run reported a top-up that had nothing to add:\n%s", out2)
	}
	after, err := os.Stat(gi)
	if err != nil {
		t.Fatal(err)
	}
	// The writer replaces by rename, so any rewrite changes the inode.
	if !os.SameFile(before, after) {
		t.Error("a complete vault .gitignore was rewritten")
	}
}

// TestInitResolvesARelativeVaultPath pins that a relative --vault-path is made
// absolute before anything uses it, exactly as initProject resolves it. The
// Vault step's .gitignore top-up runs under vaultlock, which refuses a relative
// root, so without this a first install onto an existing vault with a partial
// .gitignore exited 2 ("vaultlock: vaultRoot must be absolute"); and the global
// config recorded the relative path verbatim, so it named a different vault
// from every other working directory.
func TestInitResolvesARelativeVaultPath(t *testing.T) {
	configDir, _ := initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "relvault"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "relvault", ".gitignore"), []byte("my-custom-line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	wantVault := filepath.Join(cwd, "relvault")

	var code int
	out := captureStdout(t, func() {
		code = cmdInit(cli.BuildInfo{Version: "test"}).Run(
			[]string{projDir, "--name", "relvault", "--vault-path", "relvault", "--no-git"})
	})
	if code != cli.ExitOK {
		t.Fatalf("relative --vault-path first install: exit = %d, want ExitOK\n%s", code, out)
	}
	missing, err := storage.MissingVaultGitignorePatterns(wantVault)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 0 {
		t.Errorf("vault .gitignore not topped up; still missing %v", missing)
	}
	cfg, err := os.ReadFile(filepath.Join(configDir, "vibe-palace", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg), `vault_path = "`+wantVault+`"`) {
		t.Errorf("global config does not record the absolute vault path %q:\n%s", wantVault, cfg)
	}
}

// TestInitFailsWhenVaultPathIsARegularFile pins the message for a vault path
// that exists but is not a directory: it names the vault path, rather than
// reporting an unreadable ".gitignore" beneath a file.
func TestInitFailsWhenVaultPathIsARegularFile(t *testing.T) {
	initTestEnv(t, false)
	projDir := t.TempDir()
	markProjectDir(t, projDir)
	notADir := filepath.Join(t.TempDir(), "vault")
	if err := os.WriteFile(notADir, []byte("i am a file\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var code int
	out := captureStdout(t, func() {
		code = cmdInit(cli.BuildInfo{Version: "test"}).Run(
			[]string{projDir, "--name", "filevault", "--vault-path", notADir, "--no-git"})
	})
	if code != cli.ExitSystem {
		t.Errorf("exit = %d, want ExitSystem\n%s", code, out)
	}
	if !strings.Contains(out, "[FAIL] Vault") || !strings.Contains(out, "vault path is not a directory") {
		t.Errorf("want a [FAIL] Vault row naming the vault path:\n%s", out)
	}
	if strings.Contains(out, ".gitignore") {
		t.Errorf("the failure blames .gitignore rather than the vault path:\n%s", out)
	}
}

// TestClassifyVaultStep_TriagesByIdentityNotMessage pins that the Vault step's
// fatal/non-fatal split keys on reconcile.VaultApplyError's Artifact, never on
// message text, and that anything unrecognised fails. A reworded or re-wrapped
// message must not be able to downgrade a failed vault write to a log line.
func TestClassifyVaultStep_TriagesByIdentityNotMessage(t *testing.T) {
	gitignoreErr := &reconcile.VaultApplyError{
		Artifact: reconcile.VaultArtifactGitignore, Op: "some entirely reworded operation", Err: errors.New("boom"),
	}
	cases := []struct {
		name    string
		err     error
		fatal   bool
		gitInit bool
	}{
		{"typed .gitignore error, reworded", gitignoreErr, true, false},
		{"typed .gitignore error, re-wrapped", fmt.Errorf("different words entirely: %w", gitignoreErr), true, false},
		{"untyped error that LOOKS like the stamp", errors.New("stamp vault data format: nope"), true, false},
		{"untyped error of any wording", errors.New("anything at all"), true, false},
		{"typed data-format stamp error", &reconcile.VaultApplyError{
			Artifact: reconcile.VaultArtifactFormatStamp, Op: "x", Err: errors.New("y")}, false, false},
		{"typed git init error", &reconcile.VaultApplyError{
			Artifact: reconcile.VaultArtifactGit, Op: "x", Err: errors.New("y")}, false, true},
		// Tolerance must survive wrapping too. A plain type assertion would
		// see these as unrecognised and fail the step; errors.As finds the
		// typed error inside the wrap.
		{"typed data-format stamp error, re-wrapped", fmt.Errorf("while creating the vault: %w",
			&reconcile.VaultApplyError{Artifact: reconcile.VaultArtifactFormatStamp, Op: "x", Err: errors.New("y")}), false, false},
		{"typed git init error, re-wrapped", fmt.Errorf("while creating the vault: %w",
			&reconcile.VaultApplyError{Artifact: reconcile.VaultArtifactGit, Op: "x", Err: errors.New("y")}), false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := classifyVaultStep(reconcile.Plan{}, reconcile.Report{Errors: []error{tc.err}})
			if got := len(out.failures) > 0 || out.mkdirErr != ""; got != tc.fatal {
				t.Errorf("fatal = %v, want %v (outcome %+v)", got, tc.fatal, out)
			}
			if got := out.gitInitErr != ""; got != tc.gitInit {
				t.Errorf("git-init advisory = %v, want %v (outcome %+v)", got, tc.gitInit, out)
			}
		})
	}

	// A Skip in init's seeded plan is something the reconciler could not act on.
	out := classifyVaultStep(reconcile.Plan{Actions: []reconcile.Action{
		{Kind: reconcile.ActionSkip, Summary: "cannot read vault .gitignore: x"},
	}}, reconcile.Report{})
	if len(out.failures) != 1 {
		t.Errorf("a planned Skip must fail the step, got %+v", out)
	}
	// Notes pass through only as reported.
	out = classifyVaultStep(reconcile.Plan{}, reconcile.Report{Notes: []string{"vault .gitignore: added 3 canonical line(s)"}})
	if len(out.notes) != 1 || len(out.failures) != 0 {
		t.Errorf("notes: got %+v", out)
	}
}

// TestInitFailsWhenVaultGitignoreCannotBeReconciled pins the exit code the
// deleted Templates pass used to supply by accident. That pass re-ran the
// .gitignore write and turned its failure into "[FAIL] Templates" and exit 2;
// with the pass gone, the Vault step must fail on its own — a [FAIL] Vault row
// and ExitSystem, never a Details line under [pass] (operator ruling, 2581f4b).
func TestInitFailsWhenVaultGitignoreCannotBeReconciled(t *testing.T) {
	cases := []struct {
		name string
		seed func(t *testing.T, vaultDir string)
		want string
	}{
		{
			// Unreadable: Plan returns a Skip carrying the reason.
			name: "unreadable",
			seed: func(t *testing.T, vaultDir string) {
				if err := os.MkdirAll(filepath.Join(vaultDir, ".gitignore"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			want: "cannot read vault .gitignore",
		},
		{
			// Readable but the top-up cannot be written: the vault root is
			// read-only, so neither the lock nor the temp file can be created.
			name: "top-up write fails",
			seed: func(t *testing.T, vaultDir string) {
				if os.Geteuid() == 0 {
					t.Skip("root ignores directory permissions")
				}
				if err := os.WriteFile(filepath.Join(vaultDir, ".gitignore"), []byte("custom/\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(vaultDir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(vaultDir, 0o755) })
			},
			want: "top up .gitignore",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			initTestEnv(t, false)
			projDir := t.TempDir()
			markProjectDir(t, projDir)
			vaultDir := filepath.Join(t.TempDir(), "vault")
			if err := os.MkdirAll(vaultDir, 0o755); err != nil {
				t.Fatal(err)
			}
			tc.seed(t, vaultDir)

			var code int
			out := captureStdout(t, func() {
				code = cmdInit(cli.BuildInfo{Version: "test"}).Run(
					[]string{projDir, "--name", "gifail", "--vault-path", vaultDir, "--no-git"})
			})
			if code != cli.ExitSystem {
				t.Errorf("exit = %d, want ExitSystem\n%s", code, out)
			}
			if !strings.Contains(out, "[FAIL] Vault") {
				t.Errorf("want a [FAIL] Vault row:\n%s", out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("Vault row does not carry %q:\n%s", tc.want, out)
			}
			if strings.Contains(out, "[pass] Vault") {
				t.Errorf("a failed .gitignore reconcile rendered under [pass]:\n%s", out)
			}
		})
	}
}

// TestInitScaffoldsCurrentProject (Phase 4) verifies that vp init
// creates Projects/<slug>/commands/ and Projects/<slug>/skills/ with
// README stubs rendered via templates.RenderReadmeStub.
func TestInitScaffoldsCurrentProject(t *testing.T) {
	configDir, _ := initTestEnv(t, true)
	globalData, _ := os.ReadFile(filepath.Join(configDir, "vibe-palace", "config.toml"))
	vaultDir := ""
	for line := range strings.SplitSeq(string(globalData), "\n") {
		if after, ok := strings.CutPrefix(line, "vault_path = "); ok {
			vaultDir = strings.Trim(after, `"`)
			break
		}
	}
	if vaultDir == "" {
		t.Fatal("could not determine vault path")
	}

	dir := t.TempDir()
	markProjectDir(t, dir)
	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	if code := cmd.Run([]string{dir, "--name", "scaffold-proj"}); code != cli.ExitOK {
		t.Fatalf("exit code = %d", code)
	}

	projBase := filepath.Join(vaultDir, "Projects", "scaffold-proj")
	for _, kind := range []string{"commands", "skills"} {
		subDir := filepath.Join(projBase, kind)
		if info, err := os.Stat(subDir); err != nil || !info.IsDir() {
			t.Errorf("missing dir %s: %v", subDir, err)
			continue
		}
		readmePath := filepath.Join(subDir, "README.md")
		body, err := os.ReadFile(readmePath)
		if err != nil {
			t.Errorf("missing README %s: %v", readmePath, err)
			continue
		}
		if string(body) != templates.RenderReadmeStub(kind) {
			t.Errorf("%s README body mismatch", kind)
		}
	}
}

// TestInitScaffoldPreservesUserOverrides (Phase 4): a user-authored
// override file in Projects/<slug>/commands/foo.md must survive vp
// init. Scaffold mode is write-if-absent.
func TestInitScaffoldPreservesUserOverrides(t *testing.T) {
	configDir, _ := initTestEnv(t, true)
	globalData, _ := os.ReadFile(filepath.Join(configDir, "vibe-palace", "config.toml"))
	vaultDir := ""
	for line := range strings.SplitSeq(string(globalData), "\n") {
		if after, ok := strings.CutPrefix(line, "vault_path = "); ok {
			vaultDir = strings.Trim(after, `"`)
			break
		}
	}
	// Pre-create the override before running init.
	overridePath := filepath.Join(vaultDir, "Projects", "pre-existing", "commands", "foo.md")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	const userBody = "# user command override\nhello\n"
	if err := os.WriteFile(overridePath, []byte(userBody), 0o644); err != nil {
		t.Fatalf("write override: %v", err)
	}

	dir := t.TempDir()
	markProjectDir(t, dir)
	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	if code := cmd.Run([]string{dir, "--name", "pre-existing"}); code != cli.ExitOK {
		t.Fatalf("exit code = %d", code)
	}

	got, err := os.ReadFile(overridePath)
	if err != nil {
		t.Fatalf("override gone: %v", err)
	}
	if string(got) != userBody {
		t.Errorf("override clobbered: got %q", got)
	}
}

// captureStderr swaps os.Stderr for a pipe, runs fn, and returns whatever
// fn wrote to stderr. Restores os.Stderr on return.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w
	defer func() { os.Stderr = orig }()

	done := make(chan string, 1)
	go func() {
		var sb strings.Builder
		chunk := make([]byte, 4096)
		for {
			n, rerr := r.Read(chunk)
			if n > 0 {
				sb.Write(chunk[:n])
			}
			if rerr != nil {
				break
			}
		}
		done <- sb.String()
	}()

	fn()
	_ = w.Close()
	return <-done
}

// TestInitBogusPositionalFailsBeforeWrites proves that Fix 1 aborts before
// any filesystem writes when a user-supplied positional doesn't exist.
// This is the regression lock: if the existence check ever slides back down
// into initProject, the short-circuit assertions below will fail because
// initGlobal would have already written the config + vault.
func TestInitBogusPositionalFailsBeforeWrites(t *testing.T) {
	// initTestEnv redirects HOME so the default-vault fallback can't clobber
	// the developer's real $HOME if the fix ever regresses.
	configDir, fakeHome := initTestEnv(t, false) // no pre-existing global config

	bogus := filepath.Join(t.TempDir(), "does-not-exist")

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	var code int
	stderr := captureStderr(t, func() {
		code = cmd.Run([]string{bogus})
	})

	if code != cli.ExitUser {
		t.Errorf("exit code = %d, want %d (ExitUser)", code, cli.ExitUser)
	}
	if !strings.Contains(stderr, "--vault-path") {
		t.Errorf("stderr missing --vault-path hint: %q", stderr)
	}
	if !strings.Contains(stderr, "does not exist") {
		t.Errorf("stderr missing 'does not exist': %q", stderr)
	}

	// Protective assertions: no side effects.
	if _, err := os.Stat(filepath.Join(configDir, "vibe-palace", "config.toml")); !os.IsNotExist(err) {
		t.Errorf("global config was created despite bogus positional: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(fakeHome, "vibe-palace-vault")); !os.IsNotExist(err) {
		t.Errorf("default vault was created despite bogus positional: err=%v", err)
	}
}

// TestInitPositionalPermissionDeniedReturnsSystemExit checks that non-ENOENT
// stat errors (here: an unreadable parent dir) surface as ExitSystem
// without the "did you mean" hint. The hint would mis-attribute a real
// filesystem problem to user error.
func TestInitPositionalPermissionDeniedReturnsSystemExit(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root — mode 0o000 does not deny root")
	}
	initTestEnv(t, false)

	// Build an unreadable parent with an inaccessible child path.
	parent := filepath.Join(t.TempDir(), "locked")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatalf("mkdir parent: %v", err)
	}
	child := filepath.Join(parent, "proj")
	// Drop execute perms on parent so stat(child) returns EACCES.
	if err := os.Chmod(parent, 0o000); err != nil {
		t.Fatalf("chmod parent: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	var code int
	stderr := captureStderr(t, func() {
		code = cmd.Run([]string{child})
	})

	if code != cli.ExitSystem {
		t.Errorf("exit code = %d, want %d (ExitSystem)", code, cli.ExitSystem)
	}
	if strings.Contains(stderr, "--vault-path") {
		t.Errorf("stderr should not carry 'did you mean --vault-path' hint for permission errors: %q", stderr)
	}
}

// TestInitPositionalValidDirStillWorks regression-locks the happy path.
// A user-supplied positional pointing at a real, project-marked dir must
// continue to succeed exactly as before Fix 1.
func TestInitPositionalValidDirStillWorks(t *testing.T) {
	initTestEnv(t, true) // pre-created global config, skips initGlobal writes
	dir := t.TempDir()
	markProjectDir(t, dir)

	cmd := cmdInit(cli.BuildInfo{Version: "test"})
	code := cmd.Run([]string{dir, "--name", "happy-path"})
	if code != cli.ExitOK {
		t.Errorf("exit code = %d, want ExitOK", code)
	}

	if _, err := os.Stat(filepath.Join(dir, project.ConfigFileName)); err != nil {
		t.Errorf(".vibe-palace.toml missing on happy-path init: %v", err)
	}
}

// TestInitShimVaultFollowsTheProjectDirNotTheProcessCwd covers the behaviour
// change d55774b made and nothing asserted.
//
// The slash-command shim step used to resolve its vault with openProjectVault()
// — a walk up from the PROCESS CWD. So `vp init /some/other/project` mirrored
// the command surface of whatever vault the shell happened to be standing in,
// into a project bound to a different one. The step takes req.OpenVault() now,
// which walks up from the PROJECT DIRECTORY.
//
// The two vaults are made distinguishable by seeding each with a command
// template the other does not have, so the assertion is "which vault's commands
// landed", not "did anything land".
func TestInitShimVaultFollowsTheProjectDirNotTheProcessCwd(t *testing.T) {
	// Per-project no-git vault routing moved from the tracked marker (U4/R3) to the
	// gitignored .vibe-palace/local.toml (U5): each --vault-path --no-git project is
	// bound via its own co-located override, so shims still come from the PROJECT's
	// vault, not the process cwd's. This test is unchanged in intent.
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg"))
	initTestEnv(t, false)

	// A fully initialised project bound to vault A, which we then stand in.
	cwdVault := filepath.Join(t.TempDir(), "cwd-vault")
	cwdProj := t.TempDir()
	markProjectDir(t, cwdProj)
	if code := cmdInit(cli.BuildInfo{Version: "test"}).Run(
		[]string{cwdProj, "--name", "cwdproj", "--vault-path", cwdVault, "--no-git"},
	); code != cli.ExitOK {
		t.Fatalf("seed init exit = %d", code)
	}

	// A second project bound to vault B. init has no Templates pass (and
	// Templates/ is override-only anyway) — seed both vaults' command surfaces
	// by hand so each carries a name the other cannot produce.
	otherVault := filepath.Join(t.TempDir(), "other-vault")
	seedCommand := func(vaultRoot, name string) {
		t.Helper()
		dir := filepath.Join(vaultRoot, "Templates", "commands")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		body := "# " + name + "\n\nSeeded for the vault-binding assertion.\n"
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte(body), 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	seedCommand(cwdVault, "only-in-cwd-vault")
	seedCommand(otherVault, "only-in-other-vault")

	otherProj := t.TempDir()
	markProjectDir(t, otherProj)

	t.Chdir(cwdProj)
	if code := cmdInit(cli.BuildInfo{Version: "test"}).Run(
		[]string{otherProj, "--name", "otherproj", "--vault-path", otherVault, "--no-git"},
	); code != cli.ExitOK {
		t.Fatalf("init exit = %d", code)
	}

	shimDir := filepath.Join(otherProj, ".claude", "commands")
	if _, err := os.Stat(filepath.Join(shimDir, "vpc-only-in-other-vault.md")); err != nil {
		entries, _ := os.ReadDir(shimDir)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("shims did not come from the PROJECT's vault: vpc-only-in-other-vault.md missing (%v); dir holds %v", err, names)
	}
	if _, err := os.Stat(filepath.Join(shimDir, "vpc-only-in-cwd-vault.md")); err == nil {
		t.Error("shims came from the PROCESS CWD's vault: vpc-only-in-cwd-vault.md was emitted into a project bound to another vault")
	}
}

// TestInitExitsNonZeroOnVaultSideFailure pins the operator ruling of
// 2026-09-10: a failed SideVault step must make `vp init` exit non-zero.
//
// Before internal/onboard, a vault-project failure rendered as a Details line
// appended to a [pass] row, so nothing surfaced it. Promoting it to its own
// [FAIL] row while still exiting 0 would leave the table saying FAIL, the
// summary counting a FAIL, and `vp init && ...` seeing success.
//
// Working-tree and host-global failures stay advisory and are NOT covered here
// -- that asymmetry is the ruling, not an oversight.
func TestInitExitsNonZeroOnVaultSideFailure(t *testing.T) {
	configDir, _ := initTestEnv(t, false)

	// A vault_path pointing at a regular file: the marker writes fine, so
	// cwd-project passes, and the vault side is what fails.
	notAVault := filepath.Join(t.TempDir(), "notavault")
	if err := os.WriteFile(notAVault, []byte("i am a file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vpDir := filepath.Join(configDir, "vibe-palace")
	if err := os.MkdirAll(vpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := `vault_path = "` + notAVault + `"` + "\ngit_enabled = false\n"
	if err := os.WriteFile(filepath.Join(vpDir, "config.toml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	markProjectDir(t, dir)

	var code int
	out := captureStdout(t, func() {
		cmd := cmdInit(cli.BuildInfo{Version: "test"})
		code = cmd.Run([]string{dir, "--name", "vaultfail"})
	})

	if code == cli.ExitOK {
		t.Errorf("exit code = ExitOK, want non-zero when a vault-side step failed\n%s", out)
	}
	if !strings.Contains(out, "[FAIL]") {
		t.Errorf("expected a [FAIL] row in the table, got:\n%s", out)
	}
	// The marker itself must still have been written -- this is a vault-side
	// failure, not a cwd-project one, which is the whole point of the case.
	if _, err := os.Stat(filepath.Join(dir, project.ConfigFileName)); err != nil {
		t.Errorf("project marker should still exist: %v", err)
	}
}

// TestInitIntoANestedVaultDoesNotFail is review C2: a vault that is a
// directory inside another repository's work tree. The scaffold's paths probe
// dirty against the ENCLOSING repository, but vp never stages into it — so
// init must not try, must not report a failed commit, and must exit 0, saying
// why nothing was committed.
func TestInitIntoANestedVaultDoesNotFail(t *testing.T) {
	// Routing init at the nested vault via `--vault-path` on an existing host now
	// goes through the gitignored .vibe-palace/local.toml override (U5), not the
	// tracked marker (U4/R3) — so the nested-vault scaffold path is reachable again
	// and this test is restored unchanged in intent.
	_, _ = initTestEnv(t, false)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q", "-b", "main")
	gitRun(t, repo, "commit", "-q", "--allow-empty", "-m", "enclosing repo")
	head := gitRun(t, repo, "rev-parse", "HEAD")

	// The route that reaches the scaffold step with a nested vault: an
	// EXISTING install, and a --vault-path naming an EXISTING directory inside
	// the enclosing repository. initGlobal then skips the vault step (it never
	// creates or `git init`s an existing path; a NEW nested vault is refused
	// there, before onboarding runs).
	first := t.TempDir()
	markProjectDir(t, first)
	if code := cmdInit(cli.BuildInfo{Version: "test"}).Run(
		[]string{first, "--name", "first", "--vault-path", filepath.Join(t.TempDir(), "v1")}); code != cli.ExitOK {
		t.Fatalf("first install exited %d", code)
	}
	if err := os.MkdirAll(filepath.Join(repo, "vault2"), 0o755); err != nil {
		t.Fatal(err)
	}

	projDir := t.TempDir()
	markProjectDir(t, projDir)
	var code int
	out := captureStdout(t, func() {
		code = cmdInit(cli.BuildInfo{Version: "test"}).Run(
			[]string{projDir, "--name", "nested", "--vault-path", filepath.Join(repo, "vault2")})
	})
	if code != cli.ExitOK {
		t.Fatalf("init into a nested vault exited %d\n%s", code, out)
	}
	if strings.Contains(out, "Project templates commit") {
		t.Errorf("a nested vault produced a commit row:\n%s", out)
	}
	if !strings.Contains(out, "inside another repository") {
		t.Errorf("init does not say why nothing was committed:\n%s", out)
	}
	if gitRun(t, repo, "rev-parse", "HEAD") != head {
		t.Error("init committed into the enclosing repository")
	}
	if st := gitRun(t, repo, "diff", "--cached", "--name-only"); st != "" {
		t.Errorf("init staged into the enclosing repository: %q", st)
	}
}
