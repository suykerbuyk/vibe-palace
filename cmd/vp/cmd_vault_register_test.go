// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// R3 slice 2: `vp vault register / unregister / default` over a hermetic host.

func runRegister(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = runVaultRegister(args, &o, &e)
	return code, o.String(), e.String()
}

func vaultIDOf(t *testing.T, root string) string {
	t.Helper()
	m, err := surface.ReadVaultManifest(root)
	if err != nil || m.ID == "" {
		t.Fatalf("no id at %s: %v", root, err)
	}
	return m.ID
}

func readFileT(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestVaultRegister_CommandsAreHostConfigWritersNotVaultMutators(t *testing.T) {
	info := cli.BuildInfo{Version: "0.0.0"}
	reg := cli.NewRegistry(info)
	registerAll(reg, info)
	for _, name := range []string{"vault register", "vault unregister", "vault default"} {
		c, ok := reg.Lookup(name)
		if !ok {
			t.Fatalf("%s is not registered", name)
		}
		if c.MutatesVault {
			t.Errorf("%s writes the host config, not a vault: it must not be wrapped in mutates()", name)
		}
		for _, f := range c.Flags {
			if f.Name == "--vault" {
				t.Errorf("%s is host-wide and must not take --vault", name)
			}
		}
		for _, banned := range []string{"atomic compare-and-set is", "atomically"} {
			if strings.Contains(c.Description, banned) {
				t.Errorf("%s: the description must not call the write atomic", name)
			}
		}
		if !strings.Contains(c.Description, "not an atomic compare-and-set") {
			t.Errorf("%s: the description must say the write is not an atomic compare-and-set", name)
		}
	}
}

func TestVaultRegister_RegisterListUnregisterDefaultRoundTrip(t *testing.T) {
	h := newVLHost(t)
	personal := h.vault("personal", "personal", true, "alpha")
	quantum := h.vault("quantum", "quantum", true, "gamma")
	h.config("vault_path = \"" + personal + "\"\n\n[meta]\nversion_major = 1\nversion_minor = 2\n")

	code, out, errOut := runRegister(t, quantum, "--label", "work", "--dry-run")
	if code != cli.ExitOK || !strings.Contains(out, "DRY RUN") || !strings.Contains(out, "[vaults.work]") {
		t.Fatalf("dry run: exit %d\n%s%s", code, out, errOut)
	}
	if strings.Contains(readFileT(t, h.cfg), "[vaults") {
		t.Fatal("--dry-run wrote")
	}

	code, out, errOut = runRegister(t, quantum, "--label", "work")
	if code != cli.ExitOK || !strings.Contains(out, "backup:") || !strings.Contains(out, "warning: a running MCP server") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	list := captureStdout(t, func() { cmdVaultList().Run(nil) })
	for _, want := range []string{"personal  " + personal, "work  " + quantum, "registered"} {
		if !strings.Contains(list, want) {
			t.Errorf("list lacks %q:\n%s", want, list)
		}
	}

	// --json is the report.
	var o, e bytes.Buffer
	_ = e
	code = func() int {
		js := captureStdout(t, func() { code, _, _ = runRegister(t, quantum, "--json") })
		o.WriteString(js)
		return code
	}()
	var rep storage.RegistryEditReport
	if err := json.Unmarshal(o.Bytes(), &rep); err != nil || rep.Label != "work" || rep.Changed {
		t.Errorf("registering a registered path again is a no-op report: %v %+v", err, rep)
	}

	// default flips vault_path; unregister removes.
	var dcode int
	captureStdout(t, func() { dcode = cmdVaultDefault().Run([]string{"work"}) })
	if dcode != cli.ExitOK || !strings.Contains(readFileT(t, h.cfg), "vault_path = \""+quantum+"\"") {
		t.Fatalf("default: exit %d\n%s", dcode, readFileT(t, h.cfg))
	}
	var ucode int
	captureStdout(t, func() { ucode = cmdVaultUnregister().Run([]string{"personal"}) }) // unregister the old default
	if ucode != cli.ExitOK {
		t.Errorf("the old default is no longer the default and unregisters: exit %d", ucode)
	}
	if code := cmdVaultUnregister().Run([]string{"work"}); code != cli.ExitUser {
		t.Errorf("unregistering the default is refused with the user exit code, got %d", code)
	}
	if got := readFileT(t, h.cfg); !strings.Contains(got, "[vaults.work]") || strings.Contains(got, "[vaults.personal]") {
		t.Errorf("%s", got)
	}
}

func TestVaultRegister_UsageAndRefusalExitCodes(t *testing.T) {
	h := newVLHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	b2 := filepath.Join(h.home, "vaults", "b2")
	h.git(h.home, "clone", "-q", b, b2)
	h.config("vault_path = \"" + a + "\"\n")
	cases := map[string][]string{
		"no path":                {},
		"two paths":              {a, b},
		"relocate with a label":  {b, "--relocate", "x", "--label", "y"},
		"a clone without mirror": {b2},
		"unknown flag":           {b, "--frobnicate"},
		"a missing vault":        {filepath.Join(h.home, "nope")},
	}
	// Registering b first makes b2 a refusal.
	if code, _, e := runRegister(t, b); code != cli.ExitOK {
		t.Fatalf("%s", e)
	}
	for name, args := range cases {
		pre := readFileT(t, h.cfg)
		code, _, errOut := runRegister(t, args...)
		if code != cli.ExitUser || errOut == "" {
			t.Errorf("%s: exit %d, stderr %q", name, code, errOut)
		}
		if readFileT(t, h.cfg) != pre {
			t.Errorf("%s: a refusal must write nothing", name)
		}
	}
}

// The operator's ruling, as the operator would run it: GitHub is canonical, so the
// GitHub clone of the quantum vault is the primary and the GitLab clone a mirror.
func TestVaultRegister_QuantumGitHubIsCanonicalSequence(t *testing.T) {
	h := newVLHost(t)
	personal := h.vault("personal", "personal", true, "alpha")
	github := h.vault("quantum-github", "quantum", true, "gamma")
	h.git(github, "remote", "add", "origin", "git@github.com:suykerbuyk/quantum-vibe-palace-vault.git")
	gitlab := filepath.Join(h.home, "vaults", "quantum-gitlab")
	h.git(h.home, "clone", "-q", github, gitlab)
	h.git(gitlab, "remote", "set-url", "origin", "git@gitlab.mdh.quantum.com:quantum/vault.git")

	// Today the projects are bound to the GITLAB clone (the awkward case).
	h.config("vault_path = \"" + personal + "\"\n\n[project_vaults]\ngamma = \"" + gitlab + "\"\n")
	// 1. R2 sees the pair as ambiguous only if both are known; with one bound it cannot
	//    be registered as the primary of the GitHub vault while the other is a binding target.
	if code, _, errOut := runRegister(t, github); code != cli.ExitUser || !strings.Contains(errOut, "gamma") {
		t.Fatalf("the clone of a bound vault cannot be named primary while projects are bound to the other: %d %s", code, errOut)
	}
	// 2. The operator re-points the bindings by hand (config.toml.bak is theirs to keep) ...
	h.config("vault_path = \"" + personal + "\"\n\n[project_vaults]\ngamma = \"" + github + "\"\n")
	// 3. ... registers the GitHub clone as the primary, then the GitLab clone --mirror.
	if code, _, errOut := runRegister(t, github, "--label", "quantum"); code != cli.ExitOK {
		t.Fatalf("%d %s", code, errOut)
	}
	code, out, errOut := runRegister(t, gitlab, "--mirror", "--dry-run")
	if code != cli.ExitOK {
		t.Fatalf("%d %s", code, errOut)
	}
	for _, want := range []string{"quantum-mirror", "primary: " + github, "mirror: " + gitlab, "remote origin  git@github.com:", "remote origin  git@gitlab.mdh.quantum.com:"} {
		if !strings.Contains(out, want) {
			t.Errorf("the dry run must show both clones' remotes so the operator confirms which is which; lacks %q:\n%s", want, out)
		}
	}
	if code, _, errOut = runRegister(t, gitlab, "--mirror"); code != cli.ExitOK {
		t.Fatalf("%d %s", code, errOut)
	}
	list := captureStdout(t, func() { cmdVaultList().Run(nil) })
	if !strings.Contains(list, "mirror of "+github) || strings.Contains(list, "ambiguous") {
		t.Errorf("the registered pair is a primary and a mirror:\n%s", list)
	}

	// A new project binds to the primary; the mirror is refused, writing nothing.
	var bo, be bytes.Buffer
	pre := readFileT(t, h.cfg)
	if code := runConfigBind([]string{"fresh", "--vault", gitlab, "--new"}, &bo, &be); code != cli.ExitUser || !strings.Contains(be.String(), "mirror") {
		t.Errorf("binding to the mirror: exit %d %s", code, be.String())
	}
	if readFileT(t, h.cfg) != pre {
		t.Error("a refused bind wrote")
	}
	bo.Reset()
	be.Reset()
	if code := runConfigBind([]string{"fresh", "--vault", github, "--new"}, &bo, &be); code != cli.ExitOK {
		t.Errorf("binding to the primary: exit %d %s", code, be.String())
	}
	if strings.Contains(bo.String(), "registry:") {
		t.Errorf("the primary is already registered; nothing owed:\n%s", bo.String())
	}
}

func TestConfigBind_RegistersTheTargetAndShowsIt(t *testing.T) {
	h := newVLHost(t)
	personal := h.vault("personal", "personal", true)
	target := h.vault("target", "target", true)
	h.config("vault_path = \"" + personal + "\"\n")
	var o, e bytes.Buffer
	if code := runConfigBind([]string{"fresh", "--vault", target, "--new"}, &o, &e); code != cli.ExitOK {
		t.Fatalf("exit %d %s", code, e.String())
	}
	if !strings.Contains(o.String(), "registry:") || !strings.Contains(o.String(), "[vaults.target]") {
		t.Errorf("the registry change must be printed:\n%s", o.String())
	}
	if got := readFileT(t, h.cfg); !strings.Contains(got, "[vaults.target]") || !strings.Contains(got, "[vaults.personal]") {
		t.Errorf("%s", got)
	}
}

// --- vp init --vault-path -------------------------------------------------------

func registryLabelsIn(t *testing.T, cfg string) []string {
	t.Helper()
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "[vaults.") {
			out = append(out, strings.TrimSuffix(strings.TrimPrefix(l, "[vaults."), "]"))
		}
	}
	return out
}

func TestInitVaultPathRegistersTheVaultItCreates(t *testing.T) {
	configDir, _ := initTestEnv(t, false)
	cfg := filepath.Join(configDir, "vibe-palace", "config.toml")
	vault := filepath.Join(t.TempDir(), "myvault")
	code, out := runInit(t, newProject(t), "--name", "reg", "--vault-path", vault)
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	labels := registryLabelsIn(t, cfg)
	if len(labels) != 1 || labels[0] != "myvault" {
		t.Fatalf("first install: the vault is registered, and is the default: %v\n%s", labels, readFileT(t, cfg))
	}
	if got := readFileT(t, cfg); !strings.Contains(got, "default = true") || !strings.Contains(got, "id = \""+vaultIDOf(t, vault)+"\"") {
		t.Errorf("the default entry caches the vault's id:\n%s", got)
	}
	if !strings.Contains(out, "Vault registry") {
		t.Errorf("the registration has its own row:\n%s", out)
	}
}

// Plain `vp init` registers the vault it uses too (task
// vp-init-converges-vault-identity-and-registration, ruling O-4): a fresh host's
// default vault is registered, as the default entry.
func TestInitWithoutVaultPathRegistersTheDefaultVault(t *testing.T) {
	configDir, _ := initTestEnv(t, false)
	cfg := filepath.Join(configDir, "vibe-palace", "config.toml")
	code, out := runInit(t, newProject(t), "--name", "plain")
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if got := registryLabelsIn(t, cfg); len(got) != 1 || !strings.Contains(out, "Vault registry") {
		t.Errorf("plain `vp init` registers the default vault (labels %v):\n%s", got, out)
	}
}

// 🔴 The init success gate: a [FAIL] Vault row can come with ExitOK (the vault's
// commit failed), and a vault whose init did not finish is not registered. The
// gate is the row, never the exit code.
func TestInitDoesNotRegisterWhenTheVaultRowFails(t *testing.T) {
	configDir, _ := initTestEnv(t, false)
	cfg := filepath.Join(configDir, "vibe-palace", "config.toml")
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[user]\n\tuseConfigOnly = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	vault := filepath.Join(t.TempDir(), "myvault")
	_, out := runInit(t, newProject(t), "--name", "nocommit", "--vault-path", vault)
	if !strings.Contains(out, "[FAIL] Vault:") {
		t.Fatalf("the fixture must produce a [FAIL] Vault row (the commit failed):\n%s", out)
	}
	if len(registryLabelsIn(t, cfg)) != 0 || strings.Contains(out, "Vault registry") {
		t.Errorf("a FAIL Vault row must not be registered:\n%s\n%s", out, readFileT(t, cfg))
	}
	// And the vault is still there, valid, as init leaves it.
	if _, err := os.Stat(filepath.Join(vault, ".vibe-palace", "vault.toml")); err != nil {
		t.Errorf("init's own work stays: %v", err)
	}
}

// A vault init did not stamp (a clone with no manifest) is not an ambiguity: it is
// reported as not registered, and init does not fail.
func TestInitReportsAnUnstampedVaultAsNotRegisteredWithoutFailing(t *testing.T) {
	configDir, _ := initTestEnv(t, false)
	cfg := filepath.Join(configDir, "vibe-palace", "config.toml")
	vault := clonedVault(t)
	code, out := runInit(t, newProject(t), "--name", "unstamped", "--vault-path", vault)
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "not registered") || len(registryLabelsIn(t, cfg)) != 0 {
		t.Errorf("%s\n%s", out, readFileT(t, cfg))
	}
}

// An id another known path already holds: init REFUSES to register (a FAIL row),
// leaves what it created, and says how to register by hand.
func TestInitRefusesToRegisterACloneOfAKnownVault(t *testing.T) {
	configDir, _ := initTestEnv(t, true)
	cfg := filepath.Join(configDir, "vibe-palace", "config.toml")
	known := h2known(t, cfg)
	dup := filepath.Join(t.TempDir(), "dup-vault")
	if err := os.MkdirAll(filepath.Join(dup, ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dup, ".vibe-palace", "vault.toml"), []byte(readFileT(t, filepath.Join(known, ".vibe-palace", "vault.toml"))), 0o644); err != nil {
		t.Fatal(err)
	}
	// --no-git keeps this on init's own registration path (no tier-2 bind).
	code, out := runInit(t, newProject(t), "--name", "dup", "--vault-path", dup, "--no-git")
	if code == cli.ExitOK || !strings.Contains(out, "[FAIL] Vault registry:") || !strings.Contains(flat(out), "clone of a vault this host already knows") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if len(registryLabelsIn(t, cfg)) != 0 {
		t.Errorf("a refusal writes nothing:\n%s", readFileT(t, cfg))
	}
	if !strings.Contains(flat(out), "Register it by hand") {
		t.Errorf("the row says what to do:\n%s", out)
	}
}

// h2known gives the host's default vault (from the config) an id and returns it.
func h2known(t *testing.T, cfg string) string {
	t.Helper()
	b := readFileT(t, cfg)
	var def string
	for _, l := range strings.Split(b, "\n") {
		if strings.HasPrefix(l, "vault_path = ") {
			def = strings.Trim(strings.TrimPrefix(l, "vault_path = "), `"`)
		}
	}
	if _, err := surface.EnsureVaultIdentity(def, "known"); err != nil {
		t.Fatal(err)
	}
	return def
}
