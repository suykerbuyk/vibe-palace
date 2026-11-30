// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"crypto/sha256"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

type vlHost struct {
	t    *testing.T
	home string
	cfg  string
}

func newVLHost(t *testing.T) *vlHost {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	forbidVaultEmbedder(t)
	cfg, err := storage.VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	return &vlHost{t: t, home: home, cfg: cfg}
}

func (h *vlHost) config(body string) {
	h.t.Helper()
	snapWrite(h.t, h.cfg, body)
}

func (h *vlHost) git(dir string, args ...string) {
	h.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		h.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (h *vlHost) vault(dir, name string, withID bool, projects ...string) string {
	h.t.Helper()
	root := filepath.Join(h.home, "vaults", dir)
	snapWrite(h.t, filepath.Join(root, ".vibe-palace", "vault.toml"), "format = 2\n")
	if withID {
		if _, err := surface.EnsureVaultIdentity(root, name); err != nil {
			h.t.Fatal(err)
		}
	}
	for _, p := range projects {
		snapWrite(h.t, filepath.Join(root, "Projects", p, "commands", "README.md"), "x\n")
	}
	h.git(root, "init", "-q", "-b", "main")
	h.git(root, "add", "-A")
	h.git(root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "seed")
	return root
}

func hashHome(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		info, _ := os.Lstat(p)
		h := sha256.New()
		h.Write([]byte(info.Mode().String()))
		if info.Mode().IsRegular() {
			b, _ := os.ReadFile(p)
			h.Write(b)
		}
		out[rel] = string(h.Sum(nil))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestVaultList_ShowsBothVaultsOfATwoVaultHost(t *testing.T) {
	h := newVLHost(t)
	a := h.vault("a", "personal", true, "alpha")
	b := h.vault("b", "quantum", true, "gamma")
	h.config("vault_path = \"" + a + "\"\n\n[project_vaults]\ngamma = \"" + b + "\"\n")
	var code int
	out := captureStdout(t, func() { code = cmdVaultList().Run(nil) })
	if code != cli.ExitOK {
		t.Fatalf("exit %d, out %s", code, out)
	}
	for _, want := range []string{"personal  " + a, "quantum  " + b, "default", "1 project(s)", "HEAD ", "(main)", "bound: gamma"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "personal") > strings.Index(out, "quantum") {
		t.Errorf("the default is listed first:\n%s", out)
	}
}

// The amended done-definition: the default is primary and its clone a mirror,
// listed under it; a group without the default is ambiguous, with no primary.
func TestVaultList_PrimaryMirrorAndAmbiguous(t *testing.T) {
	h := newVLHost(t)
	a := h.vault("a", "personal", true, "alpha")
	a2 := filepath.Join(h.home, "vaults", "a2")
	h.git(h.home, "clone", "-q", a, a2)
	h.config("vault_path = \"" + a + "\"\n\n[project_vaults]\nalpha = \"" + a2 + "\"\n")
	out := captureStdout(t, func() { cmdVaultList().Run(nil) })
	if !strings.Contains(out, "mirror of "+a) || !strings.Contains(out, "  personal-2  "+a2) {
		t.Errorf("the clone is a mirror, indented under its primary:\n%s", out)
	}

	d := h.vault("d", "other", true, "p")
	q1 := h.vault("q1", "quantum", true, "qa")
	q2 := filepath.Join(h.home, "vaults", "q2")
	h.git(h.home, "clone", "-q", q1, q2)
	h.config("vault_path = \"" + d + "\"\n\n[project_vaults]\nqa = \"" + q1 + "\"\nqb = \"" + q2 + "\"\n")
	out = captureStdout(t, func() { cmdVaultList().Run(nil) })
	if strings.Count(out, "ambiguous: several paths hold this id") != 2 || strings.Contains(out, "mirror of") {
		t.Errorf("an ambiguous group has no primary and no mirror:\n%s", out)
	}
	if !strings.Contains(out, "Findings:") || !strings.Contains(out, q1) || !strings.Contains(out, q2) {
		t.Errorf("the finding names both paths:\n%s", out)
	}
}

func TestVaultList_IDUnknown(t *testing.T) {
	h := newVLHost(t)
	a := h.vault("a", "", false, "alpha")
	h.config("vault_path = \"" + a + "\"\n")
	var code int
	out := captureStdout(t, func() { code = cmdVaultList().Run(nil) })
	if code != cli.ExitOK || !strings.Contains(out, "id unknown") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

func TestVaultList_JSONIsVersionedAndRedacted(t *testing.T) {
	h := newVLHost(t)
	a := h.vault("a", "personal", true, "alpha")
	h.git(a, "remote", "add", "origin", "https://user:s3cr3t@example.invalid/t/v.git?token=tok3n#frag")
	h.config("vault_path = \"" + a + "\"\n")
	var code int
	out := captureStdout(t, func() { code = cmdVaultList().Run([]string{"--json"}) })
	if code != cli.ExitOK {
		t.Fatalf("exit %d", code)
	}
	var rep storage.HostRegistry
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if rep.Version != storage.RegistryVersion || len(rep.Vaults) != 1 || rep.Vaults[0].Remotes[0].URL != "https://***@example.invalid/t/v.git" {
		t.Errorf("report: %+v", rep)
	}
	for _, leak := range []string{"s3cr3t", "tok3n", "frag"} {
		if strings.Contains(out, leak) {
			t.Errorf("--json leaks %q", leak)
		}
	}
	// scp-style user:password@host:path, in --json and in the human output.
	h.git(a, "remote", "set-url", "origin", "deploy:s3cr3t@example.invalid:team/vault.git")
	out = captureStdout(t, func() { cmdVaultList().Run([]string{"--json"}) })
	human := captureStdout(t, func() { cmdVaultList().Run(nil) })
	for name, text := range map[string]string{"--json": out, "human": human} {
		if strings.Contains(text, "s3cr3t") || strings.Contains(text, "deploy:") {
			t.Errorf("%s output leaks the scp-style credential:\n%s", name, text)
		}
		if !strings.Contains(text, "***@example.invalid:team/vault.git") {
			t.Errorf("%s output lacks the redacted scp-style URL:\n%s", name, text)
		}
	}
	if strings.Contains(out, `"findings": null`) || strings.Contains(out, `"vaults": null`) {
		t.Errorf("empty lists must be [], not null:\n%s", out)
	}
}

func TestVaultList_ExitCodes(t *testing.T) {
	h := newVLHost(t)
	var code int
	out := captureStdout(t, func() { code = cmdVaultList().Run(nil) })
	if code != cli.ExitOK || !strings.Contains(out, "no vaults configured") {
		t.Errorf("an absent config lists nothing and succeeds: %d %q", code, out)
	}
	h.config("vault_path = [\n")
	captureStdout(t, func() { code = cmdVaultList().Run(nil) })
	if code != cli.ExitSystem {
		t.Errorf("unreadable config: exit %d, want %d", code, cli.ExitSystem)
	}
	h.config("[project_vaults]\nx = 3\n")
	captureStdout(t, func() { code = cmdVaultList().Run(nil) })
	if code != cli.ExitUser {
		t.Errorf("malformed table: exit %d, want %d", code, cli.ExitUser)
	}
	captureStdout(t, func() { code = cmdVaultList().Run([]string{"--fetch"}) })
	if code != cli.ExitUser {
		t.Errorf("there is no --fetch: exit %d", code)
	}
}

// Read-only and host-wide: unwrapped (no surface fail-stop), no --vault flag,
// and no byte under HOME changes.
func TestVaultList_ReadOnlyAndUnwrapped(t *testing.T) {
	info := cli.BuildInfo{Version: "0.0.0"}
	reg := cli.NewRegistry(info)
	registerAll(reg, info)
	c, ok := reg.Lookup("vault list")
	if !ok {
		t.Fatal("vault list is not registered")
	}
	if c.MutatesVault {
		t.Error("vault list must not be registered as a vault mutator")
	}
	for _, f := range c.Flags {
		if f.Name == "--vault" || f.Name == "--fetch" {
			t.Errorf("vault list must not take %s", f.Name)
		}
	}

	h := newVLHost(t)
	a := h.vault("a", "personal", true, "alpha")
	a2 := filepath.Join(h.home, "vaults", "a2")
	h.git(h.home, "clone", "-q", a, a2)
	h.config("vault_path = \"" + a + "\"\n\n[project_vaults]\nalpha = \"" + a2 + "\"\n")
	before := hashHome(t, h.home)
	captureStdout(t, func() { cmdVaultList().Run(nil) })
	captureStdout(t, func() { cmdVaultList().Run([]string{"--json"}) })
	after := hashHome(t, h.home)
	var diff []string
	for k, v := range after {
		if before[k] != v {
			diff = append(diff, k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			diff = append(diff, "removed "+k)
		}
	}
	sort.Strings(diff)
	if len(diff) != 0 {
		t.Errorf("vault list wrote: %v", diff)
	}
}

// R3 slice 1: `vp vault list` shows explicit registry entries, so it can be tested
// against a hand-written config before any writer exists.
func TestVaultList_ExplicitRegistryEntries(t *testing.T) {
	h := newVLHost(t)
	personal := h.vault("personal", "personal", true, "alpha")
	github := h.vault("quantum-github", "quantum", true, "gamma")
	gitlab := filepath.Join(h.home, "vaults", "quantum-gitlab")
	h.git(h.home, "clone", "-q", github, gitlab)
	id := func(root string) string {
		m, err := surface.ReadVaultManifest(root)
		if err != nil || m.ID == "" {
			t.Fatalf("no id at %s: %v", root, err)
		}
		return m.ID
	}
	h.config("vault_path = \"" + personal + "\"\n\n" +
		"[vaults.home]\npath = \"" + personal + "\"\nid = \"" + id(personal) + "\"\ndefault = true\n\n" +
		"[vaults.quantum]\npath = \"" + github + "\"\nid = \"" + id(github) + "\"\n\n" +
		"[vaults.quantum-gitlab]\npath = \"" + gitlab + "\"\nid = \"" + id(github) + "\"\nmirror = true\n")
	var code int
	out := captureStdout(t, func() { code = cmdVaultList().Run(nil) })
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, want := range []string{"home  " + personal, "registered", "default", "quantum  " + github, "  quantum-gitlab  " + gitlab, "mirror of " + github} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ambiguous") || strings.Contains(out, "Findings:") {
		t.Errorf("a registered pair is neither ambiguous nor a finding:\n%s", out)
	}

	var rep storage.HostRegistry
	js := captureStdout(t, func() { cmdVaultList().Run([]string{"--json"}) })
	if err := json.Unmarshal([]byte(js), &rep); err != nil {
		t.Fatal(err)
	}
	reg := 0
	for _, v := range rep.Vaults {
		if v.Registered {
			reg++
		}
	}
	if reg != 3 {
		t.Errorf("--json must mark all three entries registered: %s", js)
	}

	// A malformed [vaults] table is a refusal with the user exit code.
	h.config("vault_path = \"" + personal + "\"\n[vaults.x]\npath = 3\n")
	if code := cmdVaultList().Run(nil); code != cli.ExitUser {
		t.Errorf("malformed [vaults]: exit %d, want ExitUser", code)
	}
}
