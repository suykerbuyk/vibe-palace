// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/apperr"
	"github.com/suykerbuyk/vibe-palace/internal/embedder"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/vaultstack"
)

// ADR-012 Amendment 2026-11-28, end to end on a two-vault host the test builds
// itself (testutil.RunHermetic redirects XDG_CONFIG_HOME, so nothing here reads
// the host's config):
//
//	vault A  = the host default (global vault_path); holds the UNBOUND project "personal"
//	vault B  = bound to "qproj" in [project_vaults]
//	cwdA     = a checkout of "personal"  -> resolves tier 3 ("global:")
//	cwdB     = a checkout of "qproj"     -> resolves tier 2 ("binding:")

const xvPlanBody = "This is a real plan body written into the vault so the create arm accepts it. " +
	"It is well past the two-hundred-byte floor the create arm enforces for a task plan, so the write proceeds " +
	"and lands in the routed vault, which is exactly what these routing tests prove."

type xvHost struct {
	home, vaultA, vaultB, cwdA, cwdB, cfgPath string
}

// newXvHost builds the fixture. sameSlugInB also seeds project "personal" in B,
// with a DIFFERENT title for the same task slug, so a silent fallback to the
// startup vault is visible as the wrong title.
func newXvHost(t *testing.T, sameSlugInB bool) *xvHost {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	h := &xvHost{home: home}
	h.vaultA = filepath.Join(home, "vault-a")
	h.vaultB = filepath.Join(home, "vault-b")
	manifest := fmt.Sprintf("format = %d\n", surface.RequiredDataFormat)
	snapWrite(t, filepath.Join(h.vaultA, ".vibe-palace", "vault.toml"), manifest)
	snapWrite(t, filepath.Join(h.vaultB, ".vibe-palace", "vault.toml"), manifest)
	var err error
	if h.cfgPath, err = storage.VaultConfigFilePath(); err != nil {
		t.Fatal(err)
	}
	h.writeConfig(t, true)

	h.cwdA = filepath.Join(home, "code", "personal")
	h.cwdB = filepath.Join(home, "code", "qproj")
	snapWrite(t, filepath.Join(h.cwdA, ".vibe-palace.toml"), "[project]\nname = \"personal\"\n")
	snapWrite(t, filepath.Join(h.cwdB, ".vibe-palace.toml"), "[project]\nname = \"qproj\"\n")

	testutil.InitProject(t, h.vaultA, "personal")
	testutil.InitProject(t, h.vaultB, "qproj")
	seed := func(root, project, slug, title string) {
		if err := storage.NewVault(root).CreateTask(project, storage.TaskSpec{
			Slug: slug, Title: title, Priority: "P1", Content: xvPlanBody,
		}); err != nil {
			t.Fatalf("seed %s/%s: %v", project, slug, err)
		}
	}
	seed(h.vaultA, "personal", "p-task", "Title From Vault A")
	seed(h.vaultB, "qproj", "q-task", "Title From Vault B")
	if sameSlugInB {
		testutil.InitProject(t, h.vaultB, "personal")
		seed(h.vaultA, "personal", "same-slug", "SAME SLUG FROM A")
		seed(h.vaultB, "personal", "same-slug", "SAME SLUG FROM B")
	}
	return h
}

// writeConfig writes the host config: a [project_vaults] table binding qproj to
// B, and (withGlobal) vault_path = A. Without vault_path the default cannot
// resolve while bindings exist, which makes the routing snapshot unbuildable.
func (h *xvHost) writeConfig(t *testing.T, withGlobal bool) {
	t.Helper()
	body := "[project_vaults]\nqproj = \"" + h.vaultB + "\"\n"
	if withGlobal {
		body = "vault_path = \"" + h.vaultA + "\"\n\n" + body
	}
	snapWrite(t, h.cfgPath, body)
}

// stackFrom builds the serverStack bootstrap would, minus the real embedder: the
// startup stack is resolved from cwd, and ONE Resolution gives both the root and
// the recorded origin. The returned error is the snapshot-build error (non-nil
// when the snapshot is unbuilt).
func (h *xvHost) stackFrom(t *testing.T, cwd string) (*serverStack, error) {
	t.Helper()
	res, err := storage.ResolveVaultBinding(cwd)
	if err != nil {
		t.Fatalf("resolve %s: %v", cwd, err)
	}
	snap, snapErr := startupRoutingSnapshot(context.Background(), res)
	cfgVal := storage.Config{SearchDefaultLimit: 10, EmbedderModel: "test-model"}
	reg := vaultstack.NewRegistry(routeTestBuildFunc(t, cfgVal, ""), embedder.NewSharedModelCache())
	t.Cleanup(func() { reg.Close() })
	startup, err := reg.StackFor(context.Background(), res.Path)
	if err != nil {
		t.Fatalf("startup stack: %v", err)
	}
	return &serverStack{
		vault: startup.Vault, cfg: cfgVal, eng: startup.Engine, resolver: startup.Resolver,
		snap: snap, reg: reg, startupStack: startup,
	}, snapErr
}

// serveHandlerFrom builds the PRODUCTION serve handler (routedStackResolver and
// the mutating gate) over stackFrom(cwd).
func (h *xvHost) serveHandlerFrom(t *testing.T, cwd string) (http.Handler, error) {
	t.Helper()
	stack, snapErr := h.stackFrom(t, cwd)
	return buildMCPServeHandler(stack, mcpServeTestToken, true), snapErr
}

func (h *xvHost) call(t *testing.T, cwd, tool string, args map[string]any) (bool, string) {
	t.Helper()
	handler, _ := h.serveHandlerFrom(t, cwd)
	return callToolText(t, handler, mcpServeTestToken, tool, args)
}

// treeSig is a content signature of everything under root: every entry's
// relative path and type (directory, regular file, symlink with its target, other),
// and for a regular file the SHA-256 of its CONTENTS. A rewrite that keeps a file's
// size, a chmod-free touch that swaps one byte, or an added empty directory all
// change it; a path+size signature missed the first two.
func treeSig(t *testing.T, root string) string {
	t.Helper()
	var lines []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case info.IsDir():
			lines = append(lines, "d "+rel)
		case info.Mode().IsRegular():
			data, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			lines = append(lines, fmt.Sprintf("f %s %x", rel, sha256.Sum256(data)))
		case info.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			lines = append(lines, "l "+rel+" -> "+target)
		default:
			lines = append(lines, "o "+rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// --- the done-definition matrix: A->B and B->A, CLI and MCP, one side unbound ---

func TestXVault_CLI_Matrix(t *testing.T) {
	h := newXvHost(t, false)
	for _, tc := range []struct {
		name, cwd, project, task, wantRoot, wantTitle string
	}{
		{"A->B: personal-vault cwd reads the bound project", h.cwdA, "qproj", "q-task", h.vaultB, "Title From Vault B"},
		{"B->A: bound-vault cwd reads the UNBOUND project", h.cwdB, "personal", "p-task", h.vaultA, "Title From Vault A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := openVaultForProjectAt(tc.cwd, tc.project, true)
			if err != nil {
				t.Fatalf("openVaultForProjectAt: %v", err)
			}
			if v.Root != tc.wantRoot {
				t.Fatalf("routed to %q, want %q", v.Root, tc.wantRoot)
			}
			var out, errOut bytes.Buffer
			if code := runTasksRead(v, tc.project, tc.task, &out, &errOut); code != 0 {
				t.Fatalf("read exit %d: %s", code, errOut.String())
			}
			if !strings.Contains(out.String(), tc.wantTitle) {
				t.Fatalf("body lacks %q:\n%s", tc.wantTitle, out.String())
			}
			// Negative control: a task that does not exist is still "no such task".
			out.Reset()
			errOut.Reset()
			if code := runTasksRead(v, tc.project, "no-such-task", &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "no such task") {
				t.Fatalf("missing task: exit %d, stderr %q", code, errOut.String())
			}
		})
	}
	t.Run("no explicit --project keeps the cwd vault", func(t *testing.T) {
		v, err := openVaultForProjectAt(h.cwdB, "personal", false)
		if err != nil || v.Root != h.vaultB {
			t.Fatalf("got (%v, %v), want the cwd's vault %s", v, err, h.vaultB)
		}
	})
}

func TestXVault_MCP_Matrix(t *testing.T) {
	h := newXvHost(t, false)
	for _, tc := range []struct {
		name, cwd, project, task, wantTitle string
	}{
		{"A->B", h.cwdA, "qproj", "q-task", "Title From Vault B"},
		{"B->A (unbound project from a binding-started session)", h.cwdB, "personal", "p-task", "Title From Vault A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isErr, text := h.call(t, tc.cwd, "vp_get_task", map[string]any{"project": tc.project, "task": tc.task})
			if isErr || !strings.Contains(text, tc.wantTitle) {
				t.Fatalf("isErr=%v, want a task titled %q: %s", isErr, tc.wantTitle, text)
			}
			isErr, text = h.call(t, tc.cwd, "vp_get_task", map[string]any{"project": tc.project, "task": "no-such-task"})
			if !isErr || !strings.Contains(text, "not found") {
				t.Fatalf("missing task: isErr=%v %s", isErr, text)
			}
		})
	}
}

// The wiring pin: startupRoutingSnapshot is the one place bootstrap records the
// origin. A binding: resolution and a global: resolution route the SAME unbound
// slug differently; dropping WithStartupSource fails the first case.
func TestXVault_StartupSnapshotRecordsOrigin(t *testing.T) {
	h := newXvHost(t, false)
	for _, tc := range []struct {
		name, cwd, wantSource, wantRoot string
	}{
		{"binding origin", h.cwdB, "binding:", h.vaultA},
		{"global origin", h.cwdA, "global:", h.vaultA}, // startup IS the default
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := storage.ResolveVaultBinding(tc.cwd)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(res.Source, tc.wantSource) {
				t.Fatalf("source %q, want prefix %q", res.Source, tc.wantSource)
			}
			snap, err := startupRoutingSnapshot(context.Background(), res)
			if err != nil {
				t.Fatal(err)
			}
			got, err := storage.RouteSlug("personal", res.Path, snap)
			if err != nil || got != tc.wantRoot {
				t.Fatalf("RouteSlug = (%q, %v), want %q", got, err, tc.wantRoot)
			}
		})
	}
}

// --- writes follow reads (operator ruling 2026-11-28) ---

func TestXVault_UnboundWriteFromBindingSessionLandsInDefault(t *testing.T) {
	h := newXvHost(t, false)
	beforeB := treeSig(t, h.vaultB)
	isErr, text := h.call(t, h.cwdB, "vp_manage_task", map[string]any{
		"project": "personal", "action": "create", "task": "routed-write",
		"title": "Routed Write", "priority": "P1", "content": xvPlanBody,
	})
	if isErr {
		t.Fatalf("an unbound write from a binding-started session must route to the default vault: %s", text)
	}
	if _, err := os.Stat(filepath.Join(h.vaultA, "Projects", "personal", "tasks", "routed-write.md")); err != nil {
		t.Fatalf("write did not land in the default vault A: %v", err)
	}
	if treeSig(t, h.vaultB) != beforeB {
		t.Fatal("the write touched the startup vault B")
	}
}

// --- fail closed (operator ruling 2026-11-28) ---

// A binding-started session on a host whose default vault cannot resolve: the
// snapshot is unbuilt. Reads and writes that name a project refuse with the
// slug and the cause; nothing is served from the startup vault, nothing is
// written; a no-slug tool still works so the config can be repaired.
func TestXVault_UnresolvableDefault_FailsClosed(t *testing.T) {
	h := newXvHost(t, true)
	h.writeConfig(t, false) // bindings, but no vault_path
	handler, snapErr := h.serveHandlerFrom(t, h.cwdB)
	if snapErr == nil {
		t.Fatal("precondition: the routing snapshot must be unbuilt")
	}
	beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)

	// "personal/same-slug" exists in BOTH vaults; serving it would be the silent
	// fallback, and its title says which vault answered.
	isErr, text := callToolText(t, handler, mcpServeTestToken, "vp_get_task", map[string]any{"project": "personal", "task": "same-slug"})
	if !isErr {
		t.Fatalf("a read must error, got: %s", text)
	}
	for _, want := range []string{`"personal"`, "resolve global vault", "fail-closed"} {
		if !strings.Contains(text, want) {
			t.Errorf("read error lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "SAME SLUG FROM") {
		t.Fatalf("a read was served from a vault despite the routing failure: %s", text)
	}

	isErr, text = callToolText(t, handler, mcpServeTestToken, "vp_manage_task", map[string]any{
		"project": "personal", "action": "create", "task": "must-not-exist",
		"title": "X", "priority": "P1", "content": xvPlanBody,
	})
	if !isErr || !strings.Contains(text, "fail-closed") {
		t.Fatalf("a write must be refused: isErr=%v %s", isErr, text)
	}
	if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
		t.Fatal("a refused request changed a vault")
	}

	// FLAG2: a request naming no project does not consult the snapshot.
	if isErr, text = callToolText(t, handler, mcpServeTestToken, "vp_health", map[string]any{}); isErr {
		t.Fatalf("a no-slug tool must keep working under an unbuilt snapshot: %s", text)
	}

	// F9: the resolver's error is wrapped as a CALLER fault (apperr.Caller), which
	// keeps a routing failure out of the operational/health class, and it still
	// unwraps to the typed routing error.
	st, _ := h.stackFrom(t, h.cwdB)
	_, rerr := routedStackResolver(st.reg, st.startupStack, st.snap)(context.Background(), []byte(`{"project":"personal"}`))
	if rerr == nil {
		t.Fatal("the resolver must return the routing error, not a stack")
	}
	if !apperr.IsCaller(rerr) {
		t.Fatalf("the resolver error must be a caller fault (apperr.Caller); got %T: %v", rerr, rerr)
	}
	var re *storage.CrossVaultRouteError
	if !errors.As(rerr, &re) || re.Kind != storage.RouteBrokenOrUnbuilt {
		t.Fatalf("the resolver error must unwrap to a RouteBrokenOrUnbuilt routing error: %v", rerr)
	}

	// F2: the CLI refuses the same way. It returns NO vault (never the cwd's),
	// the error is the routing failure for this project naming the cause, and
	// neither vault changed.
	v, err := openVaultForProjectAt(h.cwdB, "personal", true)
	if v != nil {
		t.Fatalf("a routing failure must not open any vault; opened %s", v.Root)
	}
	if err == nil || !strings.Contains(err.Error(), `route project "personal"`) ||
		!strings.Contains(err.Error(), "resolve global vault") {
		t.Fatalf("CLI --project under an unresolvable default: err = %v", err)
	}
	if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
		t.Fatal("the CLI refusal changed a vault")
	}
}

// F2, the RouteSlug half: a BROKEN binding builds a snapshot but routes to a
// typed refusal. The CLI returns it and opens nothing; reopening the cwd's vault
// here is the bug openVaultForProject exists to close.
func TestXVault_CLI_BrokenBindingOpensNothing(t *testing.T) {
	h := newXvHost(t, false)
	snapWrite(t, h.cfgPath, "vault_path = \""+h.vaultA+"\"\n\n[project_vaults]\nqproj = \""+h.vaultB+"\"\n"+
		"brokenproj = \""+filepath.Join(h.home, "no-such-vault")+"\"\n")
	beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)

	v, err := openVaultForProjectAt(h.cwdB, "brokenproj", true)
	if v != nil {
		t.Fatalf("a broken binding must not open any vault; opened %s", v.Root)
	}
	var re *storage.CrossVaultRouteError
	if !errors.As(err, &re) || re.Kind != storage.RouteBrokenOrUnbuilt || re.Slug != "brokenproj" {
		t.Fatalf("want a RouteBrokenOrUnbuilt routing error for brokenproj, got %v", err)
	}
	if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
		t.Fatal("the refusal changed a vault")
	}
}

// F1: bootstrap() builds the real embedder, so no test can call it. This pins its
// call site from source instead: bootstrap resolves the startup vault ONCE, opens
// from that Resolution's .Path, and hands the SAME Resolution to
// startupRoutingSnapshot. It fails if bootstrap builds the snapshot itself
// without the origin (the original defect, silently), resolves the vault a
// second time, or passes anything else.
func TestXVault_BootstrapPassesTheOneResolutionToTheSnapshot(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "bootstrap.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var fn *ast.FuncDecl
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "bootstrap" && fd.Recv == nil {
			fn = fd
		}
	}
	if fn == nil {
		t.Fatal("func bootstrap not found in bootstrap.go")
	}
	var resolveCalls, snapshotArgs, directBuilds, secondOpens int
	var openedFrom, snapshotFrom string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			switch callee := x.Fun.(type) {
			case *ast.SelectorExpr:
				switch callee.Sel.Name {
				case "ResolveVaultBinding":
					resolveCalls++
				case "BuildProjectVaultSnapshot":
					directBuilds++
				case "NewVault":
					if len(x.Args) == 1 {
						if sel, ok := x.Args[0].(*ast.SelectorExpr); ok {
							if id, ok := sel.X.(*ast.Ident); ok && sel.Sel.Name == "Path" {
								openedFrom = id.Name
							}
						}
					}
				}
			case *ast.Ident:
				switch callee.Name {
				case "startupRoutingSnapshot":
					snapshotArgs++
					if len(x.Args) == 2 {
						if id, ok := x.Args[1].(*ast.Ident); ok {
							snapshotFrom = id.Name
						}
					}
				case "OpenProjectVaultAt", "openProjectVault":
					secondOpens++
				}
			}
		}
		return true
	})
	if resolveCalls != 1 || secondOpens != 0 {
		t.Errorf("bootstrap must resolve the startup vault exactly once (ResolveVaultBinding x%d, OpenProjectVault* x%d)", resolveCalls, secondOpens)
	}
	if directBuilds != 0 {
		t.Errorf("bootstrap must not call BuildProjectVaultSnapshot itself (x%d): it would drop the startup origin; use startupRoutingSnapshot", directBuilds)
	}
	if snapshotArgs != 1 {
		t.Errorf("bootstrap must call startupRoutingSnapshot exactly once, got %d", snapshotArgs)
	}
	if openedFrom == "" || openedFrom != snapshotFrom {
		t.Errorf("the vault must open from the SAME Resolution the snapshot records: NewVault(%s.Path) vs startupRoutingSnapshot(ctx, %s)", openedFrom, snapshotFrom)
	}
}
