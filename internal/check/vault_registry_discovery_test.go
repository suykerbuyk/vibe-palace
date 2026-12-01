// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// R4b: the routing-discovery rows of `vp check`'s Vault registry section.

// checkout makes a project checkout (a marker naming slug) and stands in it.
func (h *regCheckHost) checkout(slug string) string {
	h.t.Helper()
	dir := filepath.Join(h.dir, "..", "checkouts", slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".vibe-palace.toml"), []byte("[project]\nname = \""+slug+"\"\n"), 0o644); err != nil {
		h.t.Fatal(err)
	}
	h.t.Chdir(dir)
	return dir
}

// ADR-018 Decision 6 acceptance: an unbound project on a two-vault host is placed in the
// default vault AND `vp check` reports the warning row naming the project and that vault.
func TestCheckVaultRegistry_NewUnboundProjectOnATwoVaultHostIsPlacedInTheDefaultAndWarns(t *testing.T) {
	h := newRegCheckHost(t)
	def := h.vault("default", true, "alpha")
	other := h.vault("other", true, "gamma")
	h.config("vault_path = \"" + def + "\"\n\n" + regCheckEntry("default", def, regCheckID(t, def), "default") + regCheckEntry("other", other, regCheckID(t, other)))
	cwd := h.checkout("fresh") // the new, unbound project

	res, err := storage.ResolveVaultBinding(cwd)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := storage.BuildProjectVaultSnapshot(context.Background(), storage.WithStartupSource(res.Source), storage.WithDiscovery(res.Path))
	if err != nil {
		t.Fatal(err)
	}
	if root, err := storage.RouteSlug("fresh", res.Path, snap); err != nil || root != def {
		t.Fatalf("placement: RouteSlug = (%q, %v), want the default vault %s", root, err, def)
	}

	row, ok := rowNamed(CheckVaultRegistry(WithCwd(cwd)), "Vault registry: new project placement")
	if !ok || row.Status != Info || len(row.Details) != 1 || !strings.Contains(row.Details[0], `"fresh"`) || !strings.Contains(row.Details[0], def) {
		t.Fatalf("the warning row must name the project and the default vault: %+v", row)
	}
}

func TestCheckVaultRegistry_NewProjectWarningNeedsTwoRegisteredVaultsAndAnUnheldProject(t *testing.T) {
	h := newRegCheckHost(t)
	def := h.vault("default", true, "alpha")
	other := h.vault("other", true, "gamma")
	two := "vault_path = \"" + def + "\"\n\n" + regCheckEntry("default", def, regCheckID(t, def), "default") + regCheckEntry("other", other, regCheckID(t, other))

	// a project a vault holds: no row
	h.config(two)
	cwd := h.checkout("gamma")
	if _, ok := rowNamed(CheckVaultRegistry(WithCwd(cwd)), "Vault registry: new project placement"); ok {
		t.Error("a project that a vault holds is not new")
	}
	// one primary and one mirror are two registered vaults: row
	mirror := h.copyVault(def, "default-mirror")
	h.config("vault_path = \"" + def + "\"\n\n" + regCheckEntry("default", def, regCheckID(t, def), "default") + regCheckEntry("default-mirror", mirror, regCheckID(t, def), "mirror"))
	cwd = h.checkout("fresh")
	if _, ok := rowNamed(CheckVaultRegistry(WithCwd(cwd)), "Vault registry: new project placement"); !ok {
		t.Error("one primary plus one mirror is two registered vaults: the row must fire")
	}
	// one vault: no row
	h.config("vault_path = \"" + def + "\"\n")
	if _, ok := rowNamed(CheckVaultRegistry(WithCwd(cwd)), "Vault registry: new project placement"); ok {
		t.Error("a one-vault host has no row")
	}
}

// Slug in two vaults: one row per slug, REGARDLESS of a binding, naming the vaults and, when bound, the target.
func TestCheckVaultRegistry_SlugInTwoVaultsRow(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true, "chimera", "pair")
	b := h.vault("b", true, "chimera")
	c := h.vault("c", true, "pair")
	reg := "vault_path = \"" + a + "\"\n\n" + regCheckEntry("a", a, regCheckID(t, a), "default") + regCheckEntry("b", b, regCheckID(t, b)) + regCheckEntry("c", c, regCheckID(t, c))
	h.config(reg)
	row, ok := rowNamed(CheckVaultRegistry(), "Vault registry: project live in two vaults")
	if !ok || len(row.Details) != 2 {
		t.Fatalf("one finding per duplicated slug (chimera in a and b, pair in a and c): %+v", row)
	}
	h.config(reg + "[project_vaults]\nchimera = \"" + b + "\"\n")
	row, ok = rowNamed(CheckVaultRegistry(), "Vault registry: project live in two vaults")
	if !ok || !strings.Contains(strings.Join(row.Details, "\n"), "bound to "+b) {
		t.Fatalf("a bound-and-duplicated project is still reported, naming its binding target: %+v", row)
	}
}

// The discovery rows add no git and no stack: the package already forbids those imports
// (TestCheckVaultRegistry_ImportsNoStackOrEmbedder), the findings come from the discovery
// build, and a host with no git still gets them.
func TestCheckVaultRegistry_DiscoveryRowsNeedNoGit(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true, "chimera")
	b := h.vault("b", true, "chimera")
	h.config("vault_path = \"" + a + "\"\n\n" + regCheckEntry("a", a, regCheckID(t, a), "default") + regCheckEntry("b", b, regCheckID(t, b)))
	t.Setenv("PATH", t.TempDir())
	if _, ok := rowNamed(CheckVaultRegistry(), "Vault registry: project live in two vaults"); !ok {
		t.Fatal("the row must not depend on git")
	}
}

// B2: the new-project row is cwd-contextual and the context is passed explicitly. With no
// WithCwd (the MCP check has no caller cwd) the row is omitted even when the process
// happens to stand in an unbound checkout; the host-wide rows still appear.
func TestCheckVaultRegistry_ContextualRowNeedsAnExplicitCwd(t *testing.T) {
	h := newRegCheckHost(t)
	def := h.vault("default", true, "chimera")
	other := h.vault("other", true, "chimera")
	h.config("vault_path = \"" + def + "\"\n\n" + regCheckEntry("default", def, regCheckID(t, def), "default") + regCheckEntry("other", other, regCheckID(t, other)))
	cwd := h.checkout("fresh") // the process stands in an unbound checkout

	hostWide := CheckVaultRegistry()
	if _, ok := rowNamed(hostWide, "Vault registry: new project placement"); ok {
		t.Fatal("without WithCwd the contextual row must be omitted")
	}
	if _, ok := rowNamed(hostWide, "Vault registry: project live in two vaults"); !ok {
		t.Fatal("the host-wide discovery rows still appear without a cwd")
	}
	if _, ok := rowNamed(CheckVaultRegistry(WithCwd(cwd)), "Vault registry: new project placement"); !ok {
		t.Fatal("with WithCwd the CLI gets the contextual row")
	}
	// The MCP producer takes no cwd.
	rows, err := RunSelected("", "vault-registry")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rowNamed(rows, "Vault registry: new project placement"); ok {
		t.Fatal("the selector (MCP) path must omit the contextual row")
	}
}

// A cwd whose own vault resolution is refused is reported, not answered from the default.
func TestCheckVaultRegistry_RefusedCwdResolutionIsReported(t *testing.T) {
	h := newRegCheckHost(t)
	a := h.vault("a", true)
	b := h.vault("b", true)
	h.config("vault_path = \"" + a + "\"\n\n[project_vaults]\nfresh = \"" + b + "\"\n")
	cwd := h.checkout("fresh")
	if err := os.MkdirAll(filepath.Join(cwd, ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".vibe-palace", "local.toml"), []byte("vault_path = \""+a+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	row, ok := rowNamed(CheckVaultRegistry(WithCwd(cwd)), "Vault registry: routing discovery")
	if !ok || row.Status != Skip || len(row.Details) == 0 || !strings.Contains(row.Details[0], "vault binding rejected") {
		t.Fatalf("a refused resolution is a Skip row carrying the resolver's error: %+v", row)
	}
}
