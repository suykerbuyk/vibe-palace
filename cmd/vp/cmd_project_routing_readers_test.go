// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// Audit unit 1 (task audit-cli-project-flag-vault-routing): the read-only CLI
// commands that take --project open the vault the project ROUTES to, through
// openVaultForProjectGated, on the two-vault host of cmd_xvault_routing_test.go.
//
// Every test here runs the command's REAL Run closure with the working directory
// changed, because the defect was in the closure's open call: a test of the
// runX(vault, ...) function cannot see an un-ported openProjectVault().
//
// The discriminator that needs no per-command data: the surface gate. A newer
// surface stamp in the TARGET vault makes the read-only gate print a warning that
// names that vault's stamp directory. A command that opened the cwd's vault
// instead would warn about the cwd's vault, or not at all.

// runCapture runs fn with os.Stdout and os.Stderr (and the surface gate's sink)
// redirected, and returns what was written to each.
func runCapture(t *testing.T, fn func() int) (code int, stdout, stderr string) {
	t.Helper()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	var gate bytes.Buffer
	restoreGate := surface.SetGateWriter(&gate)

	type res struct{ b []byte }
	outCh, errCh := make(chan res, 1), make(chan res, 1)
	go func() { b, _ := io.ReadAll(outR); outCh <- res{b} }()
	go func() { b, _ := io.ReadAll(errR); errCh <- res{b} }()

	func() {
		defer func() {
			os.Stdout, os.Stderr = oldOut, oldErr
			restoreGate()
			outW.Close()
			errW.Close()
		}()
		code = fn()
	}()
	stdout = string((<-outCh).b)
	stderr = string((<-errCh).b) + gate.String()
	return code, stdout, stderr
}

// stampNewer makes root's project dir carry a surface stamp above this binary's.
func stampNewer(t *testing.T, root, project string) {
	t.Helper()
	if err := surface.WriteStamp(filepath.Join(root, "Projects", project), surface.MCPSurfaceVersion+1, "newer"); err != nil {
		t.Fatalf("stamp %s/%s: %v", root, project, err)
	}
}

type readerCase struct {
	name string
	cmd  func() *cli.Command
	// args are the arguments before --project <slug>.
	args []string
}

func readerCases() []readerCase {
	return []readerCase{
		{"board", cmdBoard, nil},
		{"status", cmdStatus, nil},
		{"sessions", cmdSessions, nil},
		{"effectiveness", cmdEffectiveness, nil},
		{"friction", cmdFriction, nil},
		{"trends", cmdTrends, nil},
		{"inject", cmdInject, nil},
		{"commands list", cmdCommandsList, nil},
		{"skills list", cmdSkillsList, nil},
		{"skills show", cmdSkillsShow, []string{"vp-chair-no-such-skill"}},
		{"archive list", cmdArchiveList, nil},
		{"archive verify", cmdArchiveVerify, []string{"--all"}},
		{"archive extract", cmdArchiveExtract, []string{"no-such-session"}},
	}
}

// TestRoutedReaders_ReachTheRoutedVault: from a cwd in one vault, --project naming
// a project of the other vault reads the OTHER vault, A->B and B->A, and a bare
// invocation keeps the cwd vault.
func TestRoutedReaders_ReachTheRoutedVault(t *testing.T) {
	h := newXvHost(t, false)
	dirs := []struct {
		name, cwd, project, wantRoot, otherRoot string
	}{
		{"A->B", h.cwdA, "qproj", h.vaultB, h.vaultA},
		{"B->A", h.cwdB, "personal", h.vaultA, h.vaultB},
	}
	for _, rc := range readerCases() {
		for _, d := range dirs {
			t.Run(rc.name+" "+d.name, func(t *testing.T) {
				stampNewer(t, d.wantRoot, d.project)
				beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)
				t.Chdir(d.cwd)
				args := append(append([]string{}, rc.args...), "--project", d.project)
				_, _, stderr := runCapture(t, func() int { return rc.cmd().Run(args) })
				if !strings.Contains(stderr, filepath.Join(d.wantRoot, "Projects", d.project)) {
					t.Fatalf("no surface warning naming the routed vault's stamp dir %s; stderr:\n%s", d.wantRoot, stderr)
				}
				if strings.Contains(stderr, d.otherRoot) {
					t.Fatalf("stderr names the cwd's vault %s:\n%s", d.otherRoot, stderr)
				}
				if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
					t.Fatal("a read-only command changed a vault")
				}
			})
		}
		t.Run(rc.name+" without --project keeps the cwd vault", func(t *testing.T) {
			stampNewer(t, h.vaultB, "qproj")
			stampNewer(t, h.vaultA, "personal")
			t.Chdir(h.cwdA)
			_, _, stderr := runCapture(t, func() int { return rc.cmd().Run(append([]string{}, rc.args...)) })
			// cwdA is the personal project in vault A. Whether the command warns
			// (it may stop before opening on a missing argument) it must never
			// name vault B.
			if strings.Contains(stderr, h.vaultB) {
				t.Fatalf("a bare invocation reached the other vault:\n%s", stderr)
			}
		})
	}
}

// TestRoutedReaders_Search: search stops at requireSearchProject before any model
// loads when the project is absent, and that refusal names the vault it checked.
// "ghost" is bound to vault B but has no project there; "ghost2" is unbound, so a
// session on a binding routes it to the host default (A). A search that opened
// the cwd's vault would name the cwd's vault.
func TestRoutedReaders_Search(t *testing.T) {
	h := newXvHost(t, false)
	snapWrite(t, h.cfgPath, "vault_path = \""+h.vaultA+"\"\n\n[project_vaults]\nqproj = \""+h.vaultB+"\"\nghost = \""+h.vaultB+"\"\n")
	for _, d := range []struct{ name, cwd, project, wantRoot string }{
		{"A->B", h.cwdA, "ghost", h.vaultB},
		{"B->A", h.cwdB, "ghost2", h.vaultA},
	} {
		t.Run(d.name, func(t *testing.T) {
			t.Chdir(d.cwd)
			code, _, stderr := runCapture(t, func() int {
				return cmdSearch().Run([]string{"anything", "--project", d.project})
			})
			if code != cli.ExitUser || !strings.Contains(stderr, "no such project in vault "+d.wantRoot) {
				t.Fatalf("want exit %d naming vault %s; got %d:\n%s", cli.ExitUser, d.wantRoot, code, stderr)
			}
		})
	}
}

// TestRoutedReaders_StatusReportsTheRoutedRoot: status prints the vault it read
// and where that came from; routed, both must describe the routed vault.
func TestRoutedReaders_StatusReportsTheRoutedRoot(t *testing.T) {
	h := newXvHost(t, false)
	t.Chdir(h.cwdA)
	code, stdout, stderr := runCapture(t, func() int {
		return cmdStatus().Run([]string{"--project", "qproj", "--json"})
	})
	if code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"`+h.vaultB+`"`) || !strings.Contains(stdout, "routed by --project qproj") {
		t.Fatalf("status did not report the routed vault %s and its source:\n%s", h.vaultB, stdout)
	}
	// A bare status keeps the cwd vault and its own source.
	_, stdout, _ = runCapture(t, func() int { return cmdStatus().Run([]string{"--json"}) })
	if !strings.Contains(stdout, h.vaultA) || strings.Contains(stdout, "routed by") {
		t.Fatalf("a bare status must report the cwd's vault %s:\n%s", h.vaultA, stdout)
	}
}

// TestRoutedReaders_SkillsShow: an explicit --project reads the routed vault's
// override tier; implicit detection stays on the cwd's vault (and its no-vault
// fallback is unchanged, covered by cmd_skills_test.go).
func TestRoutedReaders_SkillsShow(t *testing.T) {
	h := newXvHost(t, false)
	snapWrite(t, filepath.Join(h.vaultB, "Projects", "qproj", "skills", "xv-skill", "SKILL.md"), "ROUTED OVERRIDE FROM VAULT B\n")
	snapWrite(t, filepath.Join(h.vaultA, "Projects", "personal", "skills", "xv-skill", "SKILL.md"), "OVERRIDE FROM VAULT A\n")

	t.Chdir(h.cwdA)
	_, stdout, stderr := runCapture(t, func() int {
		return cmdSkillsShow().Run([]string{"xv-skill", "--project", "qproj"})
	})
	if !strings.Contains(stdout, "ROUTED OVERRIDE FROM VAULT B") {
		t.Fatalf("explicit --project qproj from vault A's cwd must read vault B's override:\nstdout:%s\nstderr:%s", stdout, stderr)
	}
	// Implicit: the cwd project (personal) in the cwd vault (A).
	_, stdout, stderr = runCapture(t, func() int { return cmdSkillsShow().Run([]string{"xv-skill"}) })
	if !strings.Contains(stdout, "OVERRIDE FROM VAULT A") {
		t.Fatalf("implicit detection must stay on the cwd vault:\nstdout:%s\nstderr:%s", stdout, stderr)
	}
}

// TestRoutedReaders_UnroutableFailsClosed: a project that cannot be routed exits
// non-zero and never answers from the cwd's vault.
func TestRoutedReaders_UnroutableFailsClosed(t *testing.T) {
	h := newXvHost(t, false)
	snapWrite(t, h.cfgPath, "vault_path = \""+h.vaultA+"\"\n\n[project_vaults]\nqproj = \""+h.vaultB+"\"\n"+
		"brokenproj = \""+filepath.Join(h.home, "no-such-vault")+"\"\n")
	beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)
	t.Chdir(h.cwdB)
	for _, rc := range readerCases() {
		t.Run(rc.name, func(t *testing.T) {
			args := append(append([]string{}, rc.args...), "--project", "brokenproj")
			code, stdout, stderr := runCapture(t, func() int { return rc.cmd().Run(args) })
			if code == cli.ExitOK {
				t.Fatalf("an unroutable project exited 0:\n%s%s", stdout, stderr)
			}
			if !strings.Contains(stderr, "brokenproj") {
				t.Fatalf("the refusal must name the project:\n%s", stderr)
			}
		})
	}
	if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
		t.Fatal("a refused read changed a vault")
	}
}

// TestSurfaceGate_RoutesProjectIsExemptFromTheGlobalCheck: the pre-run gate checks
// the GLOBAL vault, which is not the one a RoutesProject command acts on.
func TestSurfaceGate_RoutesProjectIsExemptFromTheGlobalCheck(t *testing.T) {
	h := newXvHost(t, false)
	stampNewer(t, h.vaultA, "personal") // vault A is the global vault_path
	var sink bytes.Buffer
	t.Cleanup(surface.SetGateWriter(&sink))

	if code := surfaceGate(&cli.Command{Name: "x", MutatesVault: true}); code == cli.ExitOK {
		t.Fatal("control: a mutating command with no RoutesProject must still fail-stop on a newer global vault")
	}
	sink.Reset()
	if code := surfaceGate(&cli.Command{Name: "x", RoutesProject: true}); code != cli.ExitOK || sink.Len() != 0 {
		t.Fatalf("a RoutesProject command must not be gated on the global vault: code %d, output %q", code, sink.String())
	}
}

// TestGatedWrapper_FailStopsOnTheRoutedRoot: the wrapper's mutating mode refuses a
// newer ROUTED vault and admits a current one under a newer global vault.
func TestGatedWrapper_FailStopsOnTheRoutedRoot(t *testing.T) {
	h := newXvHost(t, false)
	t.Chdir(h.cwdA)

	stampNewer(t, h.vaultB, "qproj")
	if v, code := openVaultForProjectGated("t", "qproj", true, true); code == cli.ExitOK || v != nil {
		t.Fatal("a newer routed vault must fail-stop the mutating wrapper")
	}
	t.Setenv("VP_SURFACE_GATE", "warn")
	if v, code := openVaultForProjectGated("t", "qproj", true, true); code != cli.ExitOK || v == nil || v.Root != h.vaultB {
		t.Fatalf("VP_SURFACE_GATE=warn must admit it: code %d", code)
	}
	t.Setenv("VP_SURFACE_GATE", "")

	// A newer GLOBAL vault does not refuse a write bound for a current routed one.
	h2 := newXvHost(t, false)
	t.Chdir(h2.cwdB)
	stampNewer(t, h2.vaultA, "personal")
	if v, code := openVaultForProjectGated("t", "qproj", true, true); code != cli.ExitOK || v == nil || v.Root != h2.vaultB {
		t.Fatalf("a current routed vault must be admitted despite a newer global one: code %d", code)
	}
}

// --- classification and static guards ---------------------------------------

// Every command that defines --project is classified here. A new one fails the
// test until it is placed, so it cannot silently keep opening the cwd vault.
var (
	// Routed and marked RoutesProject: each must reach the gated wrapper in its Run.
	// Readers warn on the routed root.
	routeReaders = map[string]bool{
		"board": true, "status": true, "search": true, "sessions": true, "effectiveness": true,
		"friction": true, "trends": true, "inject": true,
		"commands list": true, "skills list": true, "skills show": true,
		"archive list": true, "archive verify": true, "archive extract": true,
	}
	// Routed, marked, and MutatesVault: each fail-stops on the ROUTED root and
	// every wrapper call it reaches passes the literal true.
	routeMutators = map[string]bool{
		"archive create": true, "archive link": true, "archive repair-manifest": true,
		"absorb": true, "audit rooms": true, "discover rooms": true, "tune rooms": true,
		"migrate mempalace": true, "tasks edit": true,
	}
	// Routed by commit 9e85068 through openVaultForProject, not marked: they keep
	// the global warn-only check.
	routeUnmarked = map[string]bool{"tasks": true, "tasks epics": true, "tasks read": true}
	// --project is a filter inside an explicit or already-resolved vault, or names
	// a vault-addressed config slug: deliberately not routed (task rulings 4;
	// ADR-012 Decision 6).
	vaultScoped = map[string]bool{
		"audit task-files": true, "archive backfill": true, "archive dedupe": true, "config sync": true, "config upgrade": true, "drain archives": true,
		"migrate task-preamble": true, "migrate task-status": true, "migrate task-header": true,
		"migrate task-header-block": true, "migrate task-header-shape": true,
		"migrate task-header-spacing": true, "migrate task-sections": true, "migrate task-board-fields": true,
	}
)

func TestProjectFlagCommands_AreClassified(t *testing.T) {
	reg, _, _ := testRegistry()
	seen := map[string]bool{}
	reg.Each(func(cmd *cli.Command) {
		has := false
		for _, f := range cmd.Flags {
			if f.Name == "--project" {
				has = true
			}
		}
		if !has {
			if cmd.RoutesProject {
				t.Errorf("%q is marked RoutesProject but defines no --project", cmd.Name)
			}
			return
		}
		seen[cmd.Name] = true
		switch {
		case routeReaders[cmd.Name]:
			if !cmd.RoutesProject {
				t.Errorf("%q must be RoutesProject (it routes and gates its own root)", cmd.Name)
			}
			if cmd.MutatesVault {
				t.Errorf("%q is classified a read-only routed command but is MutatesVault", cmd.Name)
			}
		case routeMutators[cmd.Name]:
			if !cmd.RoutesProject {
				t.Errorf("%q must be RoutesProject (it routes and fail-stops its own root)", cmd.Name)
			}
			if !cmd.MutatesVault {
				t.Errorf("%q is classified a routed mutator but is not MutatesVault", cmd.Name)
			}
		case routeUnmarked[cmd.Name], vaultScoped[cmd.Name]:
			if cmd.RoutesProject {
				t.Errorf("%q is RoutesProject but is classified as not routed through the gated wrapper", cmd.Name)
			}
		default:
			t.Errorf("%q defines --project and is not classified: route it through openVaultForProjectGated, or add it to vaultScoped with the reason", cmd.Name)
		}
	})
	for _, set := range []map[string]bool{routeReaders, routeMutators, routeUnmarked, vaultScoped} {
		for name := range set {
			if !seen[name] {
				t.Errorf("classified command %q no longer defines --project (or is not registered)", name)
			}
		}
	}
}

// TestRoutesProject_ConstructorsReachTheGatedWrapper: the exemption from the
// global gate is unconditional, so a constructor that sets RoutesProject without
// its Run really using openVaultForProjectGated is a command with no surface gate
// at all. For each constructor that sets RoutesProject: true:
//
//   - only its Run function literal is walked (a call elsewhere in the
//     constructor proves nothing about what Run does), following same-package
//     named calls from it (skills show reaches the wrapper through skillsShowScope);
//   - the wrapper call's result must be USED: an expression statement, or an
//     assignment whose targets are all blank, discards the vault and the exit code;
//   - if the constructor sets MutatesVault: true, or is classified a routed
//     mutator (mutates() wraps at registration, so the literal need not say so), every wrapper call it
//     reaches must pass the identifier true as `mutating`, so a mutator cannot
//     be exempt from the global fail-stop and merely warn on its routed root.
func TestRoutesProject_ConstructorsReachTheGatedWrapper(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	funcs := map[string]*ast.FuncDecl{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Body != nil {
				funcs[fd.Name.Name] = fd
			}
		}
	}

	// mutatingArg is the position of the `mutating` parameter per wrapper.
	mutatingArg := map[string]int{"openVaultForProjectGated": 3, "openVaultForProjectGatedAt": 4}

	type gatedCall struct {
		call *ast.CallExpr
		name string
		used bool
	}
	// gatedCallsIn lists the wrapper calls under node, marking those whose result
	// is discarded.
	gatedCallsIn := func(node ast.Node) []gatedCall {
		discarded := map[*ast.CallExpr]bool{}
		ast.Inspect(node, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ExprStmt:
				if c, ok := x.X.(*ast.CallExpr); ok {
					discarded[c] = true
				}
			case *ast.AssignStmt:
				allBlank := true
				for _, l := range x.Lhs {
					if id, ok := l.(*ast.Ident); !ok || id.Name != "_" {
						allBlank = false
					}
				}
				if allBlank {
					for _, r := range x.Rhs {
						if c, ok := r.(*ast.CallExpr); ok {
							discarded[c] = true
						}
					}
				}
			}
			return true
		})
		var out []gatedCall
		ast.Inspect(node, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok {
					if _, isGated := mutatingArg[id.Name]; isGated {
						out = append(out, gatedCall{call: c, name: id.Name, used: !discarded[c]})
					}
				}
			}
			return true
		})
		return out
	}
	// reachable collects every wrapper call under node and under the same-package
	// functions it calls, transitively.
	reachable := func(node ast.Node) []gatedCall {
		var all []gatedCall
		seen := map[string]bool{}
		var walk func(ast.Node)
		walk = func(n ast.Node) {
			all = append(all, gatedCallsIn(n)...)
			ast.Inspect(n, func(m ast.Node) bool {
				if c, ok := m.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok {
						if fd, ok := funcs[id.Name]; ok && !seen[id.Name] {
							if _, isGated := mutatingArg[id.Name]; !isGated {
								seen[id.Name] = true
								walk(fd.Body)
							}
						}
					}
				}
				return true
			})
		}
		walk(node)
		return all
	}
	isTrue := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == "true"
	}
	// keyTrue reports whether the composite literal has `key: true`.
	keyTrue := func(lit *ast.CompositeLit, key string) bool {
		for _, el := range lit.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok && id.Name == key && isTrue(kv.Value) {
					return true
				}
			}
		}
		return false
	}

	var marked []string
	for name, fd := range funcs {
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !keyTrue(lit, "RoutesProject") {
				return true
			}
			marked = append(marked, name)
			litName := ""
			for _, el := range lit.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Name" {
						if bl, ok := kv.Value.(*ast.BasicLit); ok {
							litName, _ = strconv.Unquote(bl.Value)
						}
					}
				}
			}
			var run *ast.FuncLit
			for _, el := range lit.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Run" {
						run, _ = kv.Value.(*ast.FuncLit)
					}
				}
			}
			if run == nil {
				t.Errorf("%s sets RoutesProject but has no Run function literal to check", name)
				return false
			}
			calls := reachable(run.Body)
			used := 0
			for _, c := range calls {
				if !c.used {
					t.Errorf("%s: Run discards the result of %s (%s): the vault and the gate's exit code are dropped", name, c.name, fset.Position(c.call.Pos()))
					continue
				}
				used++
				if keyTrue(lit, "MutatesVault") || routeMutators[litName] {
					idx := mutatingArg[c.name]
					if len(c.call.Args) <= idx || !isTrue(c.call.Args[idx]) {
						t.Errorf("%s sets MutatesVault but %s (%s) does not pass the identifier true as mutating: it would be exempt from the global fail-stop and only warn on its routed root", name, c.name, fset.Position(c.call.Pos()))
					}
				}
			}
			if used == 0 {
				t.Errorf("%s sets RoutesProject but its Run never uses openVaultForProjectGated: it is exempt from the global gate and ungated", name)
			}
			return false
		})
	}
	sort.Strings(marked)
	if len(marked) != len(routeReaders)+len(routeMutators) {
		t.Errorf("%d constructors set RoutesProject: %v; want %d (the routeReaders and routeMutators sets)", len(marked), marked, len(routeReaders)+len(routeMutators))
	}
}
