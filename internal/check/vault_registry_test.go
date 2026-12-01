// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"crypto/sha256"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

type regCheckHost struct {
	t   *testing.T
	dir string
	cfg string
}

func newRegCheckHost(t *testing.T) *regCheckHost {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	// The check reads the cwd's project marker (R4b new-project row): stand outside any checkout.
	t.Chdir(home)
	cfg, err := storage.VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	return &regCheckHost{t: t, dir: filepath.Join(home, "vaults"), cfg: cfg}
}

func (h *regCheckHost) config(body string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.cfg), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.cfg, []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// vault makes a manifest-only vault (no git: the rows under test do not need it).
func (h *regCheckHost) vault(name string, withID bool, projects ...string) string {
	h.t.Helper()
	root := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Join(root, ".vibe-palace"), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".vibe-palace", "vault.toml"), []byte("format = 2\n"), 0o644); err != nil {
		h.t.Fatal(err)
	}
	if withID {
		if _, err := surface.EnsureVaultIdentity(root, name); err != nil {
			h.t.Fatal(err)
		}
	}
	for _, p := range projects {
		if err := os.MkdirAll(filepath.Join(root, "Projects", p), 0o755); err != nil {
			h.t.Fatal(err)
		}
	}
	return root
}

// copyVault makes a second path holding the same manifest, hence the same id.
func (h *regCheckHost) copyVault(src, name string) string {
	h.t.Helper()
	dst := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Join(dst, ".vibe-palace"), 0o755); err != nil {
		h.t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(src, ".vibe-palace", "vault.toml"))
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, ".vibe-palace", "vault.toml"), b, 0o644); err != nil {
		h.t.Fatal(err)
	}
	return dst
}

func rowNamed(rows []Result, name string) (Result, bool) {
	for _, r := range rows {
		if r.Name == name {
			return r, true
		}
	}
	return Result{}, false
}

func TestCheckVaultRegistry_HealthyTwoVaultHostPasses(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true, "alpha")
	b := h.vault("b", true, "gamma")
	h.config("vault_path = \"" + a + "\"\n\n[project_vaults]\ngamma = \"" + b + "\"\n")
	rows := CheckVaultRegistry()
	if len(rows) != 1 || rows[0].Name != "Vault registry" || rows[0].Status != Pass {
		t.Fatalf("want one Pass row, got %+v", rows)
	}
}

func TestCheckVaultRegistry_RowsFireOnlyOnTheirCondition(t *testing.T) {
	h := newRegCheckHost(t)
	d := h.vault("d", true, "p")
	q1 := h.vault("q1", true, "qa")
	q2 := h.copyVault(q1, "q2")
	gone := filepath.Join(h.dir, "gone")
	h.config("vault_path = \"" + d + "\"\n\n[project_vaults]\nqa = \"" + q1 + "\"\nqb = \"" + q2 + "\"\nx = \"" + gone + "\"\n")
	rows := CheckVaultRegistry()

	sum, ok := rowNamed(rows, "Vault registry")
	if !ok || sum.Status != Info {
		t.Fatalf("summary row: %+v", rows)
	}
	dup, ok := rowNamed(rows, "Vault registry: duplicate id")
	if !ok || dup.Status != Info || len(dup.Details) != 1 || !strings.Contains(dup.Details[0], q1) || !strings.Contains(dup.Details[0], q2) {
		t.Fatalf("duplicate id row must name both paths: %+v", dup)
	}
	if r, ok := rowNamed(rows, "Vault registry: unreachable vault"); !ok || !strings.Contains(r.Details[0], gone) {
		t.Errorf("unreachable row: %+v", r)
	}
	for _, absent := range []string{"mirror divergence", "mirror binding target", "label collision", "unusable binding"} {
		if _, ok := rowNamed(rows, "Vault registry: "+absent); ok {
			t.Errorf("row %q must not fire here", absent)
		}
	}
	for _, r := range rows {
		if r.Status == Fail {
			t.Errorf("no registry row is a Fail: %+v", r)
		}
		for _, d := range r.Details {
			if strings.Contains(d, "\n") {
				t.Errorf("details must be one line each (the renderer wraps real newlines): %q", d)
			}
			if strings.Contains(d, "vp vault ") {
				t.Errorf("details must not carry a pasteable command: %q", d)
			}
		}
	}
}

func TestCheckVaultRegistry_MirrorBindingTarget(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true, "alpha")
	a2 := h.copyVault(a, "a2")
	h.config("vault_path = \"" + a + "\"\n\n[project_vaults]\nalpha = \"" + a2 + "\"\n")
	r, ok := rowNamed(CheckVaultRegistry(), "Vault registry: mirror binding target")
	if !ok || r.Status != Info {
		t.Fatalf("a binding to a mirror must be reported: %+v", r)
	}
}

func TestCheckVaultRegistry_BindingTargetWithoutProjectDirectory(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true)
	b := h.vault("b", true, "real")
	h.config("vault_path = \"" + a + "\"\n\n[project_vaults]\nreal = \"" + b + "\"\nlost = \"" + b + "\"\n")
	r, ok := rowNamed(CheckVaultRegistry(), "Vault registry: binding target has no project directory")
	if !ok || len(r.Details) != 1 || !strings.Contains(r.Details[0], `"lost"`) {
		t.Fatalf("%+v", r)
	}
}

func TestCheckVaultRegistry_OneVaultAndNoVaultAreInfo(t *testing.T) {
	h := newRegCheckHost(t)
	rows := CheckVaultRegistry()
	if len(rows) != 1 || rows[0].Status != Info {
		t.Fatalf("an absent config is an Info row, got %+v", rows)
	}
	a := h.vault("a", true)
	h.config("vault_path = \"" + a + "\"\n")
	if rows = CheckVaultRegistry(); len(rows) != 1 || rows[0].Status != Info || !strings.Contains(rows[0].Summary, "one vault") {
		t.Fatalf("%+v", rows)
	}
}

func TestCheckVaultRegistry_UnreadableConfigIsSkipNotFail(t *testing.T) {
	h := newRegCheckHost(t)
	h.config("vault_path = [\n")
	rows := CheckVaultRegistry()
	if len(rows) != 1 || rows[0].Status != Skip {
		t.Fatalf("want one Skip row, got %+v", rows)
	}
	h.config("[project_vaults]\nx = 3\n")
	if rows = CheckVaultRegistry(); len(rows) != 1 || rows[0].Status != Skip {
		t.Fatalf("a malformed table is a Skip too (the Config rows own it): %+v", rows)
	}
}

func hashTree(t *testing.T, root string) map[string]string {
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

// The producer writes nothing, anywhere under HOME (host config, vaults, caches).
func TestCheckVaultRegistry_WritesNothing(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true, "alpha")
	a2 := h.copyVault(a, "a2")
	h.config("vault_path = \"" + a + "\"\n\n[project_vaults]\nalpha = \"" + a2 + "\"\n")
	home := filepath.Dir(h.dir)
	before := hashTree(t, home)
	CheckVaultRegistry()
	after := hashTree(t, home)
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
		t.Errorf("the producer wrote: %v", diff)
	}
}

// The producer is selectable by name, in the declared order, and ignores the vault root.
func TestCheckVaultRegistry_IsSelectable(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true)
	b := h.vault("b", true, "x")
	h.config("vault_path = \"" + a + "\"\n\n[project_vaults]\nx = \"" + b + "\"\n")
	rows, err := RunSelected("", "vault-registry")
	if err != nil || len(rows) != 1 || rows[0].Name != "Vault registry" || rows[0].Status != Pass {
		t.Fatalf("RunSelected: %v %+v", err, rows)
	}
	found := false
	for _, n := range ProducerOrder {
		found = found || n == "vault-registry"
	}
	if !found {
		t.Error("vault-registry is missing from ProducerOrder")
	}
}

// Scoped to the registry producer: it imports no stack and no embedder.
func TestCheckVaultRegistry_ImportsNoStackOrEmbedder(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "vault_registry.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range f.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		for _, bad := range []string{"vaultstack", "embedder", "indexstore", "search"} {
			if strings.Contains(p, "/internal/"+bad) {
				t.Errorf("vault_registry.go imports %s", p)
			}
		}
	}
}

func regCheckEntry(label, path, id string, flags ...string) string {
	s := "[vaults." + label + "]\npath = \"" + path + "\"\n"
	if id != "" {
		s += "id = \"" + id + "\"\n"
	}
	for _, f := range flags {
		s += f + " = true\n"
	}
	return s + "\n"
}

func regCheckID(t *testing.T, root string) string {
	t.Helper()
	m, err := surface.ReadVaultManifest(root)
	if err != nil || m.ID == "" {
		t.Fatalf("no id at %s: %v", root, err)
	}
	return m.ID
}

// R3 slice 1: the explicit-registry findings reach `vp check` as their own rows,
// each firing only on its condition, none a Fail.
func TestCheckVaultRegistry_ExplicitRegistryRows(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true, "alpha")
	b := h.vault("b", true, "beta")
	a2 := h.copyVault(a, "a2")

	// Healthy: a registered primary and its registered mirror raise no row.
	h.config("vault_path = \"" + a + "\"\n\n" + regCheckEntry("p", a, regCheckID(t, a), "default") +
		regCheckEntry("m", a2, regCheckID(t, a), "mirror") + regCheckEntry("b", b, regCheckID(t, b)))
	if rows := CheckVaultRegistry(); len(rows) != 1 || rows[0].Status != Pass {
		t.Fatalf("a healthy explicit registry is one Pass row: %+v", rows)
	}

	// A swapped mount: the cached id is not the vault's.
	h.config("vault_path = \"" + a + "\"\n\n" + regCheckEntry("p", a, regCheckID(t, a), "default") +
		regCheckEntry("b", b, regCheckID(t, a)))
	rows := CheckVaultRegistry()
	r, ok := rowNamed(rows, "Vault registry: identity mismatch")
	if !ok || r.Status != Info || len(r.Details) != 1 || !strings.Contains(r.Details[0], b) {
		t.Fatalf("identity mismatch row: %+v", rows)
	}

	// vault_path and the default entry disagree.
	h.config("vault_path = \"" + a + "\"\n\n" + regCheckEntry("p", a, regCheckID(t, a)) +
		regCheckEntry("b", b, regCheckID(t, b), "default"))
	if _, ok := rowNamed(CheckVaultRegistry(), "Vault registry: vault_path disagrees with the default entry"); !ok {
		t.Errorf("default-disagrees row missing: %+v", CheckVaultRegistry())
	}

	// An invalid registry (no default) and a cached id that is missing.
	h.config("vault_path = \"" + a + "\"\n\n" + regCheckEntry("p", a, ""))
	rows = CheckVaultRegistry()
	if _, ok := rowNamed(rows, "Vault registry: invalid registry"); !ok {
		t.Errorf("invalid registry row missing: %+v", rows)
	}
	if _, ok := rowNamed(rows, "Vault registry: cached id missing"); !ok {
		t.Errorf("cached id missing row missing: %+v", rows)
	}

	// Two primaries for one id.
	h.config("vault_path = \"" + a + "\"\n\n" + regCheckEntry("p", a, regCheckID(t, a), "default") +
		regCheckEntry("q", a2, regCheckID(t, a)))
	if _, ok := rowNamed(CheckVaultRegistry(), "Vault registry: two primaries for one id"); !ok {
		t.Errorf("two primaries row missing: %+v", CheckVaultRegistry())
	}
	for _, r := range CheckVaultRegistry() {
		if r.Status == Fail {
			t.Errorf("no registry row is a Fail: %+v", r)
		}
		for _, d := range r.Details {
			if strings.Contains(d, "\n") || strings.Contains(d, "vp vault ") {
				t.Errorf("details are one prose line, with no pasteable command: %q", d)
			}
		}
	}
}

func TestCheckVaultRegistry_MalformedVaultsTableIsSkipNotFail(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true)
	h.config("vault_path = \"" + a + "\"\n\n[vaults.x]\npath = 3\n")
	rows := CheckVaultRegistry()
	if len(rows) != 1 || rows[0].Status != Skip || !strings.Contains(rows[0].Summary, "[vaults]") {
		t.Fatalf("%+v", rows)
	}
}
