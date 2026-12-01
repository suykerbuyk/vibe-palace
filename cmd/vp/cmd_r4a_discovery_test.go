// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/embedder"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultstack"
)

// R4a (route-through-the-registry): the routing snapshot carries discovery, so an
// UNBOUND slug is placed by the vault that holds it. These tests drive the same
// two-vault host as cmd_xvault_routing_test.go over the CLI (openVaultForProjectAt)
// and MCP (h.call) paths, with NO stored binding for the slug.

// writeRegistryConfig registers A (the default) and B, with an optional bindings table.
func (h *xvHost) writeRegistryConfig(t *testing.T, bindings string) {
	t.Helper()
	body := "vault_path = \"" + h.vaultA + "\"\n\n" +
		"[vaults.vault-a]\npath = \"" + h.vaultA + "\"\ndefault = true\n\n" +
		"[vaults.vault-b]\npath = \"" + h.vaultB + "\"\n"
	if bindings != "" {
		body += "\n[project_vaults]\n" + bindings
	}
	snapWrite(t, h.cfgPath, body)
}

// tier1Cwd is a checkout whose gitignored local.toml names vault as its vault_path.
func (h *xvHost) tier1Cwd(t *testing.T, vault string) string {
	t.Helper()
	dir := filepath.Join(h.home, "code", "tier1-"+filepath.Base(vault))
	snapWrite(t, filepath.Join(dir, ".vibe-palace.toml"), "[project]\nname = \"tier1proj\"\n")
	snapWrite(t, filepath.Join(dir, ".vibe-palace", "local.toml"), "vault_path = \""+vault+"\"\n")
	return dir
}

func TestR4a_Matrix_NoStoredBinding_CLIAndMCP(t *testing.T) {
	h := newXvHost(t, false)
	h.writeRegistryConfig(t, "") // nothing is bound: discovery alone places the slug
	for _, tc := range []struct {
		name, cwd, project, task, wantRoot, wantTitle string
	}{
		{"A->B", h.cwdA, "qproj", "q-task", h.vaultB, "Title From Vault B"},
		{"B->A", h.cwdB, "personal", "p-task", h.vaultA, "Title From Vault A"},
	} {
		t.Run("CLI "+tc.name, func(t *testing.T) {
			v, err := openVaultForProjectAt(tc.cwd, tc.project, true)
			if err != nil || v.Root != tc.wantRoot {
				t.Fatalf("routed to %v (%v), want %s", v, err, tc.wantRoot)
			}
		})
		t.Run("MCP "+tc.name, func(t *testing.T) {
			isErr, text := h.call(t, tc.cwd, "vp_get_task", map[string]any{"project": tc.project, "task": tc.task})
			if isErr || !strings.Contains(text, tc.wantTitle) {
				t.Fatalf("isErr=%v, want a task titled %q: %s", isErr, tc.wantTitle, text)
			}
		})
	}
}

// A slug live in BOTH vaults is reported, never guessed, on both paths, and nothing is
// written; a stored binding then disambiguates.
func TestR4a_SlugInTwoVaultsRefusesAndABindingDisambiguates(t *testing.T) {
	h := newXvHost(t, true) // "personal" is live in A and in B
	h.writeRegistryConfig(t, "")
	beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)

	v, err := openVaultForProjectAt(h.cwdA, "personal", true)
	var re *storage.CrossVaultRouteError
	if v != nil || !errors.As(err, &re) || re.Kind != storage.RouteAmbiguousSlug || !errors.Is(err, storage.ErrVaultBindingRejected) {
		t.Fatalf("CLI: want an ambiguous-slug refusal wrapping ErrVaultBindingRejected, got (%v, %v)", v, err)
	}
	isErr, text := h.call(t, h.cwdA, "vp_get_task", map[string]any{"project": "personal", "task": "same-slug"})
	if !isErr || !strings.Contains(text, "more than one vault") {
		t.Fatalf("MCP: want the ambiguous-slug refusal, got isErr=%v %s", isErr, text)
	}
	if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
		t.Fatal("a refusal changed a vault")
	}

	h.writeRegistryConfig(t, "personal = \""+h.vaultB+"\"\n")
	isErr, text = h.call(t, h.cwdA, "vp_get_task", map[string]any{"project": "personal", "task": "same-slug"})
	if isErr || !strings.Contains(text, "SAME SLUG FROM B") {
		t.Fatalf("a stored binding must win: isErr=%v %s", isErr, text)
	}
}

// ADR-018 Decision 6: a slug nobody holds goes to the DEFAULT vault from every startup
// tier. The tier-1 and global rows change today's behaviour (release-note item).
func TestR4a_NewProjectRoutesToTheDefaultFromEveryStartupTier(t *testing.T) {
	h := newXvHost(t, false)
	h.writeRegistryConfig(t, "qproj = \""+h.vaultB+"\"\n")
	for _, tc := range []struct{ name, cwd string }{
		{"global-started", h.cwdA},
		{"binding-started", h.cwdB},
		{"tier-1-started", h.tier1Cwd(t, h.vaultB)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := openVaultForProjectAt(tc.cwd, "brand-new-project", true)
			if err != nil || v.Root != h.vaultA {
				t.Fatalf("routed to %v (%v), want the default %s", v, err, h.vaultA)
			}
		})
	}
}

// F4: discovery opens no stack. The stack-registry constructor (newStackRegistry, the one
// production seam) is swapped for a counting one BEFORE the snapshot is built, so ANY
// stack the snapshot build opens through the seam is counted; the count is asserted right
// after the build and after the routing decision. A SEPARATE assertion proves the spy is
// live: serving a request for the routed vault opens exactly one more. The source guard
// below closes the other door: nothing in cmd/vp builds a registry except the seam.
func TestR4a_DiscoveryOpensNoStack(t *testing.T) {
	h := newXvHost(t, false)
	h.writeRegistryConfig(t, "")
	var builds atomic.Int64
	cfgVal := storage.Config{SearchDefaultLimit: 10, EmbedderModel: "test-model"}
	inner := routeTestBuildFunc(t, cfgVal, "")
	old := newStackRegistry
	newStackRegistry = func(models *embedder.SharedModelCache) *vaultstack.Registry {
		return vaultstack.NewRegistry(func(ctx context.Context, root string) (*vaultstack.VaultStack, error) {
			builds.Add(1)
			return inner(ctx, root)
		}, models)
	}
	t.Cleanup(func() { newStackRegistry = old })
	beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)

	res, err := storage.ResolveVaultBinding(h.cwdA)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := startupRoutingSnapshot(context.Background(), res) // the seam is already counting
	if err != nil {
		t.Fatal(err)
	}
	if n := builds.Load(); n != 0 {
		t.Fatalf("building the snapshot opened %d stack(s)", n)
	}
	root, err := storage.RouteSlug("qproj", res.Path, snap)
	if err != nil || root != h.vaultB {
		t.Fatalf("RouteSlug = (%q, %v), want %s via discovery", root, err, h.vaultB)
	}
	if n := builds.Load(); n != 0 {
		t.Fatalf("routing opened %d stack(s)", n)
	}
	if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
		t.Fatal("discovery wrote into a vault (an index or stack footprint)")
	}

	// The expected stack: serving the request opens exactly the routed vault's stack.
	reg := newStackRegistry(embedder.NewSharedModelCache())
	t.Cleanup(func() { reg.Close() })
	startup, err := reg.StackFor(context.Background(), res.Path)
	if err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 1 {
		t.Fatalf("the startup stack should be the first build, got %d", builds.Load())
	}
	st, err := routedStackResolver(reg, startup, snap)(context.Background(), []byte(`{"project":"qproj"}`))
	if err != nil || st.Root != h.vaultB || builds.Load() != 2 {
		t.Fatalf("request routing: root=%v err=%v builds=%d, want the routed vault's stack as the second build", st, err, builds.Load())
	}
}

// The other door: a registry built anywhere but the newStackRegistry seam would be
// invisible to the counting test above. The guard resolves vaultstack by import PATH, so
// an aliased import, a dot import or a differently named local cannot hide a call, and
// it also pins vaultStackBuilder (the BuildFunc that opens a stack): it may be declared
// and handed to NewRegistry inside the seam, and referenced nowhere else, so
// vaultStackBuilder(m)(ctx, root), or a copy of its result, opens no stack past the seam.
func TestR4a_OnlyTheSeamBuildsAStackRegistry(t *testing.T) {
	const stackPkg = "github.com/suykerbuyk/vibe-palace/internal/vaultstack"
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Local names under which this file can reach internal/vaultstack.
		locals, dot := map[string]bool{}, false
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p != stackPkg {
				continue
			}
			switch {
			case imp.Name == nil:
				locals["vaultstack"] = true
			case imp.Name.Name == ".":
				dot = true
			case imp.Name.Name != "_":
				locals[imp.Name.Name] = true
			}
		}
		for _, d := range f.Decls {
			inSeam, isBuilder := false, false
			switch dd := d.(type) {
			case *ast.GenDecl:
				for _, sp := range dd.Specs {
					if vs, ok := sp.(*ast.ValueSpec); ok && len(vs.Names) == 1 && vs.Names[0].Name == "newStackRegistry" {
						inSeam = true
					}
				}
			case *ast.FuncDecl:
				isBuilder = dd.Recv == nil && dd.Name.Name == "vaultStackBuilder"
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					if id, ok := x.X.(*ast.Ident); ok && locals[id.Name] && x.Sel.Name == "NewRegistry" && !inSeam {
						t.Errorf("%s builds a stack registry outside newStackRegistry", fset.Position(x.Pos()))
					}
				case *ast.Ident:
					// A dot import brings NewRegistry in bare; the builder is a package-level func.
					if x.Name == "NewRegistry" && dot && !inSeam {
						t.Errorf("%s builds a stack registry outside newStackRegistry (dot import)", fset.Position(x.Pos()))
					}
					if x.Name == "vaultStackBuilder" && !inSeam && !isBuilder {
						t.Errorf("%s references vaultStackBuilder outside newStackRegistry: it opens a stack past the seam", fset.Position(x.Pos()))
					}
				}
				return true
			})
		}
	}
}

// The wiring pin for discovery: dropping WithDiscovery from startupRoutingSnapshot
// leaves B's project unplaceable (it falls back to the startup rule, A).
func TestR4a_StartupSnapshotAsksForDiscovery(t *testing.T) {
	h := newXvHost(t, false)
	h.writeRegistryConfig(t, "")
	res, err := storage.ResolveVaultBinding(h.cwdA)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := startupRoutingSnapshot(context.Background(), res)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := storage.RouteSlug("qproj", res.Path, snap); err != nil || got != h.vaultB {
		t.Fatalf("an unbound slug held by B routed to (%q, %v); startupRoutingSnapshot must pass WithDiscovery", got, err)
	}
}
