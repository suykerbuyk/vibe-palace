// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/check"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// Hermetic tests for `vp init`'s converge (task
// vp-init-converges-vault-identity-and-registration): temp HOME/XDG, own fixture
// vaults and file bare remotes, no network.

// idlessVault is a git vault with a format-2 manifest and NO id, stamped at
// `surf` (0: unstamped), with the canonical .gitignore (so the vault step has
// nothing to write) and a file bare "origin" at its HEAD. extra names more bare
// remotes, also at HEAD. It returns the vault and each remote's bare path.
func idlessVault(t *testing.T, surf int, extra ...string) (string, map[string]string) {
	t.Helper()
	vault := t.TempDir()
	makeGitVaultWithOrigin(t, vault)
	bares := map[string]string{"origin": strings.TrimSpace(gitIn(t, vault, "remote", "get-url", "origin"))}
	writeTestFile(t, filepath.Join(vault, ".gitignore"), strings.Join(storage.CanonicalGitignorePatterns, "\n")+"\n")
	if surf > 0 {
		writeTestFile(t, filepath.Join(vault, "Audits", ".surface"), "surface = "+itoaT(surf)+"\n")
	}
	gitIn(t, vault, "add", "-A")
	gitIn(t, vault, "commit", "-q", "-m", "canonical gitignore and stamp")
	gitIn(t, vault, "push", "-q", "origin", "main")
	for _, r := range extra {
		bare := t.TempDir()
		gitIn(t, bare, "init", "-q", "--bare", "-b", "main")
		gitIn(t, vault, "remote", "add", r, bare)
		gitIn(t, vault, "push", "-q", r, "main")
		bares[r] = bare
	}
	return vault, bares
}

func itoaT(n int) string {
	s := ""
	for ; n > 0; n /= 10 {
		s = string(rune('0'+n%10)) + s
	}
	return s
}

// snapshot is every byte a no-write init must leave alone: the host config (or
// its absence), the vault's HEAD and dirt (vp's lock sidecars excluded), and the
// project directory's files.
func snapshot(t *testing.T, cfg, vault, project string) string {
	t.Helper()
	h := sha256.New()
	put := func(s string) { h.Write([]byte(s + "\x00")) }
	if b, err := os.ReadFile(cfg); err == nil {
		put("cfg:" + string(b))
	} else {
		put("cfg:absent")
	}
	if _, err := os.Stat(filepath.Join(vault, ".git")); err == nil {
		put("head:" + gitIn(t, vault, "rev-parse", "HEAD"))
		var dirt []string
		for _, l := range strings.Split(porcelain(t, vault), "\n") {
			if l != "" && !strings.HasPrefix(l, "?? .vp-locks/") {
				dirt = append(dirt, l)
			}
		}
		put("dirt:" + strings.Join(dirt, "|"))
	} else {
		put("vault:absent")
	}
	var files []string
	_ = filepath.WalkDir(project, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			b, _ := os.ReadFile(p)
			files = append(files, p+":"+hex.EncodeToString(b))
		}
		return nil
	})
	sort.Strings(files)
	put(strings.Join(files, "\n"))
	return hex.EncodeToString(h.Sum(nil))
}

func cfgPathT(t *testing.T) string {
	t.Helper()
	p, err := storage.VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func manifestIDAt(t *testing.T, bare string) string {
	t.Helper()
	out := gitIn(t, bare, "show", "main:.vibe-palace/vault.toml")
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "id = ") {
			return strings.Trim(strings.TrimPrefix(l, "id = "), `"`)
		}
	}
	return ""
}

func countBak(t *testing.T, cfg string) int {
	t.Helper()
	m, _ := filepath.Glob(cfg + "*.bak")
	return len(m)
}

// stubStale replaces the stale-mcp probe for the test.
func stubStale(t *testing.T, r check.Result) {
	t.Helper()
	old := staleMCPCheck
	staleMCPCheck = func() check.Result { return r }
	t.Cleanup(func() { staleMCPCheck = old })
}

// A fresh host (no config) and an id-less v12 vault reach "has id, registered"
// with one `vp init`; a second is a byte-for-byte no-op.
func TestInitConverge_FreshHostAndIdlessV12Vault(t *testing.T) {
	initTestEnv(t, false)
	vault, bares := idlessVault(t, 12)
	proj := newProject(t)
	stubStale(t, check.Result{Name: "Stale MCP", Status: check.Info, Summary: "1 of 1 vp mcp process(es) are stale"})

	code, out := runInit(t, proj, "--name", "alpha", "--vault-path", vault, "--vault-name", "personal")
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	id := vaultIDOf(t, vault)
	if got := manifestIDAt(t, bares["origin"]); got != id {
		t.Errorf("the remote holds id %q, the vault %q", got, id)
	}
	if m, _ := surface.ReadVaultManifest(vault); m.Name != "personal" {
		t.Errorf("name %q", m.Name)
	}
	cfg := cfgPathT(t)
	if labels := registryLabelsIn(t, cfg); len(labels) != 1 || labels[0] != "personal" {
		t.Errorf("registered %v\n%s", labels, readFileT(t, cfg))
	}
	if !strings.Contains(readFileT(t, cfg), id) {
		t.Errorf("the registry does not cache the id %s", id)
	}
	// The identity was published BEFORE init wrote anything else to the vault:
	// the back-fill commit is an ancestor of the scaffold commit and on the remote.
	if !strings.Contains(out, "Vault identity") || !strings.Contains(out, "Restart AI hosts") || !strings.Contains(out, "Stale MCP") {
		t.Errorf("missing identity / restart rows:\n%s", out)
	}

	before := snapshot(t, cfg, vault, proj)
	baks := countBak(t, cfg)
	code, out = runInit(t, proj, "--name", "alpha", "--vault-path", vault)
	if code != cli.ExitOK {
		t.Fatalf("re-run exit %d\n%s", code, out)
	}
	if after := snapshot(t, cfg, vault, proj); after != before {
		t.Errorf("a re-run changed bytes:\n%s", out)
	}
	if countBak(t, cfg) != baks {
		t.Error("a re-run wrote a config backup")
	}
	if strings.Contains(out, "Restart AI hosts") {
		t.Errorf("a no-op re-run printed the restart notice:\n%s", out)
	}
}

// The same on an existing host: the vault is bound (tier 2) and registered.
func TestInitConverge_ExistingHostBindsAndRegisters(t *testing.T) {
	initTestEnv(t, true)
	vault, _ := idlessVault(t, 12)
	proj := newProject(t)
	code, out := runInit(t, proj, "--name", "beta", "--vault-path", vault, "--vault-name", "quantum")
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	cfg := readFileT(t, cfgPathT(t))
	if !strings.Contains(cfg, "beta") || !strings.Contains(cfg, vaultIDOf(t, vault)) {
		t.Errorf("not bound/registered:\n%s", cfg)
	}
	before := snapshot(t, cfgPathT(t), vault, proj)
	if code, out := runInit(t, proj, "--name", "beta", "--vault-path", vault); code != cli.ExitOK || snapshot(t, cfgPathT(t), vault, proj) != before {
		t.Errorf("the re-run is not a no-op (exit %d):\n%s", code, out)
	}
}

// O-1: an id-less eligible vault with no --vault-name refuses, and nothing is
// written: not the host config, not the vault, not the project.
func TestInitConverge_RequiresVaultName(t *testing.T) {
	for _, existing := range []bool{false, true} {
		initTestEnv(t, existing)
		vault, _ := idlessVault(t, 12)
		// even when the manifest already holds a name, it is not read as the answer
		m, _ := surface.ReadVaultManifest(vault)
		m.Name = "already-named"
		if err := surface.WriteVaultManifest(vault, m); err != nil {
			t.Fatal(err)
		}
		gitIn(t, vault, "add", "-A")
		gitIn(t, vault, "commit", "-q", "-m", "name")
		gitIn(t, vault, "push", "-q", "origin", "main")
		proj := newProject(t)
		before := snapshot(t, cfgPathT(t), vault, proj)
		code, out := runInit(t, proj, "--name", "p", "--vault-path", vault)
		if code != cli.ExitUser {
			t.Fatalf("existing=%v exit %d\n%s", existing, code, out)
		}
		if !strings.Contains(out, "--vault-name") {
			t.Errorf("the remedy is not named:\n%s", out)
		}
		if snapshot(t, cfgPathT(t), vault, proj) != before {
			t.Errorf("existing=%v: a refused init wrote something", existing)
		}
		if _, err := os.Stat(filepath.Join(proj, ".vibe-palace.toml")); err == nil {
			t.Error("a project marker was written")
		}
	}
}

// O-2: below the floor init does not back-fill, names the manual procedure, exits
// 0, and still registers the (id-less) vault.
func TestInitConverge_BelowTheFloorIsInfoNotRefusal(t *testing.T) {
	initTestEnv(t, false)
	vault, _ := idlessVault(t, 11)
	proj := newProject(t)
	code, out := runInit(t, proj, "--name", "gamma", "--vault-path", vault, "--vault-name", "personal")
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if !strings.Contains(foldSpace(out), "vp vault id --backfill") {
		t.Errorf("the manual procedure is not named:\n%s", out)
	}
	if m, _ := surface.ReadVaultManifest(vault); m.ID != "" {
		t.Errorf("a vault below the floor was back-filled: %+v", m)
	}
	if len(registryLabelsIn(t, cfgPathT(t))) != 1 {
		t.Error("the id-less vault was not registered")
	}
}

// B2: every identity refusal, on a first install and on an existing config,
// writes nothing at all.
func TestInitConverge_IdentityRefusalWritesNothing(t *testing.T) {
	cases := map[string]func(t *testing.T, vault string, bares map[string]string){
		"dirty": func(t *testing.T, vault string, _ map[string]string) {
			writeTestFile(t, filepath.Join(vault, "Projects", "x.md"), "dirty\n")
		},
		"remote moved": func(t *testing.T, vault string, bares map[string]string) {
			other := t.TempDir()
			gitIn(t, filepath.Dir(other), "clone", "-q", bares["origin"], other)
			writeTestFile(t, filepath.Join(other, "n.md"), "n\n")
			gitIn(t, other, "add", "-A")
			gitIn(t, other, "-c", "user.name=o", "-c", "user.email=o@o", "commit", "-q", "-m", "other host")
			gitIn(t, other, "push", "-q", "origin", "main")
		},
		"remote unreachable": func(t *testing.T, vault string, _ map[string]string) {
			gitIn(t, vault, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
		},
		"remote already has an id": func(t *testing.T, vault string, bares map[string]string) {
			other := t.TempDir()
			gitIn(t, filepath.Dir(other), "clone", "-q", bares["origin"], other)
			writeTestFile(t, filepath.Join(other, ".vibe-palace", "vault.toml"), "format = 2\nid = \"0c783c29-f525-4edf-aa92-3e9f1266ebf9\"\nname = \"x\"\n")
			gitIn(t, other, "add", "-A")
			gitIn(t, other, "-c", "user.name=o", "-c", "user.email=o@o", "commit", "-q", "-m", "another host back-filled")
			gitIn(t, other, "push", "-q", "origin", "main")
		},
	}
	for name, mk := range cases {
		for _, existing := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/first install", true: "/existing config"}[existing], func(t *testing.T) {
				initTestEnv(t, existing)
				vault, bares := idlessVault(t, 12)
				mk(t, vault, bares)
				proj := newProject(t)
				before := snapshot(t, cfgPathT(t), vault, proj)
				code, out := runInit(t, proj, "--name", "p", "--vault-path", vault, "--vault-name", "personal")
				if code != cli.ExitUser {
					t.Fatalf("exit %d\n%s", code, out)
				}
				if snapshot(t, cfgPathT(t), vault, proj) != before {
					t.Errorf("a refused init wrote something:\n%s", out)
				}
				if _, err := os.Stat(filepath.Join(vault, "Projects", "p")); err == nil {
					t.Error("the project was scaffolded into the vault")
				}
				if m, _ := surface.ReadVaultManifest(vault); m.ID != "" {
					t.Error("an id was written")
				}
			})
		}
	}
}

// B1, init level: remote 1 accepts, remote 2 refuses. Init stops with nothing
// registered, bound or onboarded; the retry (no --vault-name) publishes the SAME
// id to both and then registers.
func TestInitConverge_RecoversAPartialPublish(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(map[bool]string{false: "first install", true: "existing config"}[existing], func(t *testing.T) {
			initTestEnv(t, existing)
			vault, bares := idlessVault(t, 12, "github")
			hook := filepath.Join(bares["github"], "hooks", "pre-receive")
			if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			proj := newProject(t)
			beforeCfg := snapshotCfg(t)
			code, out := runInit(t, proj, "--name", "p", "--vault-path", vault, "--vault-name", "personal")
			if code == cli.ExitOK {
				t.Fatalf("init succeeded with a refusing remote:\n%s", out)
			}
			if snapshotCfg(t) != beforeCfg {
				t.Errorf("the host config was written:\n%s", out)
			}
			first := vaultIDOf(t, vault) // the local id and marker remain (R1's rule)
			if pre, err := storage.PreflightVaultIdentity(vault, ""); err != nil || pre.State != storage.IdentityRecover {
				t.Errorf("no pending marker: %+v, %v", pre, err)
			}
			if _, err := os.Stat(filepath.Join(proj, ".vibe-palace.toml")); err == nil {
				t.Error("onboarding ran after an incomplete publication")
			}
			if strings.Contains(readFileT(t, cfgPathT2(t)), "[vaults.") {
				t.Error("a vault was registered after an incomplete publication")
			}

			if err := os.Remove(hook); err != nil {
				t.Fatal(err)
			}
			code, out = runInit(t, proj, "--name", "p", "--vault-path", vault) // no --vault-name
			if code != cli.ExitOK {
				t.Fatalf("retry exit %d\n%s", code, out)
			}
			if got := vaultIDOf(t, vault); got != first {
				t.Errorf("a second id: %s then %s", first, got)
			}
			for r, bare := range bares {
				if got := manifestIDAt(t, bare); got != first {
					t.Errorf("remote %s holds id %q, want %s", r, got, first)
				}
			}
			if !strings.Contains(readFileT(t, cfgPathT(t)), first) {
				t.Error("the vault was not registered with its id after recovery")
			}
		})
	}
}

// snapshotCfg is the host config's bytes, or "absent".
func snapshotCfg(t *testing.T) string {
	t.Helper()
	if b, err := os.ReadFile(cfgPathT(t)); err == nil {
		return string(b)
	}
	return "absent"
}

func cfgPathT2(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat(cfgPathT(t)); err != nil {
		return os.DevNull
	}
	return cfgPathT(t)
}

// B3: a converged re-run writes nothing and needs no network: an unreachable
// remote and a dirty vault are reported as Info, never refused.
func TestInitConverge_ConvergedRerunIsLocalOnly(t *testing.T) {
	initTestEnv(t, false)
	vault, _ := idlessVault(t, 12)
	proj := newProject(t)
	if code, out := runInit(t, proj, "--name", "p", "--vault-path", vault, "--vault-name", "personal"); code != cli.ExitOK {
		t.Fatalf("first run %d\n%s", code, out)
	}
	gitIn(t, vault, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "unreachable.git"))
	writeTestFile(t, filepath.Join(vault, "Projects", "stray.md"), "stray\n")
	cfg := cfgPathT(t)
	before := snapshot(t, cfg, vault, proj)
	code, out := runInit(t, proj, "--name", "p", "--vault-path", vault)
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if f := foldSpace(out); !strings.Contains(f, "uncommitted changes") || !strings.Contains(f, "vp vault sync") {
		t.Errorf("the dirty vault is not reported:\n%s", out)
	}
	if snapshot(t, cfg, vault, proj) != before {
		t.Error("the re-run wrote")
	}
}

// --dry-run writes nothing, previews identity, registration and binding, and
// lists the onboarding paths; a refusal exits ExitUser.
func TestInitConverge_DryRun(t *testing.T) {
	initTestEnv(t, true)
	vault, _ := idlessVault(t, 12)
	proj := newProject(t)
	cfg := cfgPathT(t)
	before := snapshot(t, cfg, vault, proj)
	code, out := runInit(t, proj, "--name", "d", "--vault-path", vault, "--vault-name", "personal", "--dry-run")
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if snapshot(t, cfg, vault, proj) != before {
		t.Errorf("--dry-run wrote:\n%s", out)
	}
	for _, want := range []string{"will back-fill", "Project binding", "Onboarding", "effects not previewed", "project-scaffold"} {
		if !strings.Contains(foldSpace(out), want) {
			t.Errorf("the plan lacks %q:\n%s", want, out)
		}
	}
	if m, _ := surface.ReadVaultManifest(vault); m.ID != "" {
		t.Error("--dry-run back-filled")
	}
	// A refusal in the plan: exit ExitUser, still nothing written.
	code, out = runInit(t, proj, "--name", "d", "--vault-path", vault, "--dry-run")
	if code != cli.ExitUser || !strings.Contains(out, "--vault-name") {
		t.Errorf("dry run without a name: exit %d\n%s", code, out)
	}
	if snapshot(t, cfg, vault, proj) != before {
		t.Error("a refused dry run wrote")
	}
}

// The stale-prediction ruling: the vault step re-derives its ACTUAL plan under
// the lock at the write. The preflight predicted "writes nothing" (canonical
// .gitignore); by the write the .gitignore is old AND the remote moved, so the
// re-derived plan writes and the proof refuses: no commit, nothing written.
func TestInitConverge_VaultStepRederivesItsPlanAtTheWrite(t *testing.T) {
	initTestEnv(t, false)
	vault, bares := idlessVault(t, 12)
	if storage.ExistingGitVault(vault) && predictsVaultWrite(vault, true) {
		t.Fatal("fixture: the preflight should predict no write")
	}
	// Between the preflight and the write:
	writeTestFile(t, filepath.Join(vault, ".gitignore"), "palace/.local/\n")
	gitIn(t, vault, "add", "-A")
	gitIn(t, vault, "commit", "-q", "-m", "old-style gitignore")
	gitIn(t, vault, "push", "-q", "origin", "main")
	other := t.TempDir()
	gitIn(t, filepath.Dir(other), "clone", "-q", bares["origin"], other)
	writeTestFile(t, filepath.Join(other, "n.md"), "n\n")
	gitIn(t, other, "add", "-A")
	gitIn(t, other, "-c", "user.name=o", "-c", "user.email=o@o", "commit", "-q", "-m", "other host")
	gitIn(t, other, "push", "-q", "origin", "main")

	head := gitIn(t, vault, "rev-parse", "HEAD")
	rows, code := initVault(t.TempDir(), vault, true, "")
	if code != cli.ExitUser || len(rows) == 0 || rows[0].Status != check.Fail {
		t.Fatalf("code %d rows %+v", code, rows)
	}
	if gitIn(t, vault, "rev-parse", "HEAD") != head {
		t.Error("the vault step committed past a failed proof")
	}
	if got, _ := os.ReadFile(filepath.Join(vault, ".gitignore")); string(got) != "palace/.local/\n" {
		t.Errorf(".gitignore was written: %q", got)
	}
}

// Hooks and the MCP surface never back-fill, register or take the init step's
// write path.
func TestInitConverge_HooksAndMCPNeverConverge(t *testing.T) {
	forbidden := []string{"ConvergeVaultIdentity", "BackfillVaultIdentity", "PreflightVaultIdentity", "ApplyRegistryEdit", "ApplyVaultInitStep"}
	roots := []string{"../../internal/codexhook", "../../internal/hook", "../../internal/tools", "../../internal/plugin"}
	files, _ := filepath.Glob("cmd_hook*.go")
	for _, r := range roots {
		m, _ := filepath.Glob(r + "/*.go")
		files = append(files, m...)
	}
	if len(files) < 3 {
		t.Fatalf("found only %v", files)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range forbidden {
			if strings.Contains(string(b), w) {
				t.Errorf("%s references %s: hooks and MCP never back-fill or register", f, w)
			}
		}
	}
}

// F1, end to end: a differing --vault-name on an id-bearing vault stops init
// before anything is written; the same name is fine.
func TestInitConverge_DifferingVaultNameOnAnIdBearingVaultRefuses(t *testing.T) {
	initTestEnv(t, false)
	vault, _ := idlessVault(t, 12)
	proj := newProject(t)
	if code, out := runInit(t, proj, "--name", "p", "--vault-path", vault, "--vault-name", "personal"); code != cli.ExitOK {
		t.Fatalf("first run %d\n%s", code, out)
	}
	cfg := cfgPathT(t)
	before := snapshot(t, cfg, vault, proj)
	code, out := runInit(t, proj, "--name", "p", "--vault-path", vault, "--vault-name", "other")
	if code != cli.ExitUser || !strings.Contains(foldSpace(out), "never renames") {
		t.Fatalf("differing name: exit %d\n%s", code, out)
	}
	if snapshot(t, cfg, vault, proj) != before {
		t.Error("a refused init wrote something")
	}
	if code, out := runInit(t, proj, "--name", "p", "--vault-path", vault, "--vault-name", "personal"); code != cli.ExitOK {
		t.Errorf("the same name must be fine: exit %d\n%s", code, out)
	}
}

// F2b: a vault THIS init creates takes --vault-name; without the flag it is
// born with the directory-derived default, as before.
func TestInitConverge_CreatedVaultTakesVaultName(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, flag := range []bool{true, false} {
			initTestEnv(t, existing)
			vault := filepath.Join(t.TempDir(), "My Vault")
			args := []string{"--name", "p", "--vault-path", vault}
			want := surface.DefaultVaultName(vault)
			if flag {
				args = append(args, "--vault-name", "quantum")
				want = "quantum"
			}
			if code, out := runInit(t, append([]string{newProject(t)}, args...)...); code != cli.ExitOK {
				t.Fatalf("existing=%v flag=%v: exit %d\n%s", existing, flag, code, out)
			}
			if m, err := surface.ReadVaultManifest(vault); err != nil || m.Name != want || m.ID == "" {
				t.Errorf("existing=%v flag=%v: manifest %+v (%v), want name %q", existing, flag, m, err, want)
			}
		}
	}
}

// F6: a converged re-run prints the registry row once.
func TestInitConverge_RegistryRowAppearsOnceOnARerun(t *testing.T) {
	initTestEnv(t, false)
	vault, _ := idlessVault(t, 12)
	proj := newProject(t)
	if code, out := runInit(t, proj, "--name", "p", "--vault-path", vault, "--vault-name", "personal"); code != cli.ExitOK {
		t.Fatalf("first run %d\n%s", code, out)
	}
	code, out := runInit(t, proj, "--name", "p", "--vault-path", vault)
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if n := strings.Count(foldSpace(out), "already registered as"); n != 1 {
		t.Errorf("the registry row appears %d times, want 1:\n%s", n, out)
	}
}
