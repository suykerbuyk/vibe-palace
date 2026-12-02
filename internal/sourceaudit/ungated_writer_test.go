// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package sourceaudit

import (
	"go/ast"
	"go/parser"
	"slices"
	"strings"
	"testing"
)

// ungatedFixture builds the shape the rule exists to catch: a command
// constructor whose Run closure reaches a stamped vault write, registered on a
// registry. register is spliced in verbatim so a caller can test the wrapped and
// unwrapped forms against an otherwise identical tree.
func ungatedFixture(register string) map[string]string {
	return map[string]string{
		"surface": `package surface

func StampForPath(vaultRoot, writePath string) error { return nil }
`,
		"atomicfile": `package atomicfile

import "example.com/fixture/surface"

func Write(vaultRoot, absPath string, data []byte) error {
	return surface.StampForPath(vaultRoot, absPath)
}
`,
		"templates": `package templates

import "example.com/fixture/atomicfile"

type Executor struct{}

func NewExecutor() *Executor { return &Executor{} }

// Write is a METHOD. Its receiver type is not recoverable without go/types, so
// this is the hop the local constructor inference has to carry.
func (e *Executor) Write(dst string, data []byte) error {
	return atomicfile.Write("/vault", dst, data)
}
`,
		"commands": `package commands

import "example.com/fixture/templates"

func Apply() error { return applyWithPolicy() }

func applyWithPolicy() error {
	exec := templates.NewExecutor()
	return exec.Write("/vault/Templates/x.md", nil)
}
`,
		"main": `package main

import "example.com/fixture/commands"

type Command struct {
	Name string
	Run  func() int
}

type Registry struct{}

func (r *Registry) Register(c *Command) {}

func mutates(c *Command) *Command { return c }

func cmdUpgrade() *Command {
	return &Command{
		Name: "upgrade",
		Run: func() int {
			if err := commands.Apply(); err != nil {
				return 1
			}
			return 0
		},
	}
}

func cmdList() *Command {
	return &Command{Name: "list", Run: func() int { return 0 }}
}

func registerAll(reg *Registry) {
` + register + `
	reg.Register(cmdList())
}
`,
	}
}

// TestUngatedVaultWriterIsFlagged is the rule's mutation proof, run on every
// `go test`. It was proven red before the fix by removing the real
// mutates(cmdCommandsUpgrade()) wrapper in cmd/vp/commands.go, at which point the
// audit reported main.cmdCommandsUpgrade; restoring the wrapper cleared it.
//
// Every hop below is one the resolver must carry, and the chain is the real one:
// same-package bare call -> package-qualified call -> METHOD call on a receiver
// assigned from a constructor in the same body -> package-qualified call -> sink.
// Break any of them and this goes green while the tree is unprotected, which is
// the exact failure shape this rule was written against.
func TestUngatedVaultWriterIsFlagged(t *testing.T) {
	root := writeMultiPkgFixture(t, ungatedFixture("\treg.Register(cmdUpgrade())"))

	findings, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ids(findings); !slices.Contains(got, "ungated-vault-writer main.cmdUpgrade") {
		t.Fatalf("cmdUpgrade reaches surface.StampForPath and is registered WITHOUT mutates(), "+
			"and the rule did not flag it. A ratchet that cannot see the defect it was written "+
			"for is coverage in name only.\n  findings: %v", got)
	}
}

// TestGatedVaultWriterIsNotFlagged is the other half. 203's asymmetry applies
// here too: a gate that reddens a correctly-wrapped command teaches everyone to
// wave off its findings, and the wave-off is permanent.
func TestGatedVaultWriterIsNotFlagged(t *testing.T) {
	root := writeMultiPkgFixture(t, ungatedFixture("\treg.Register(mutates(cmdUpgrade()))"))

	findings, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ids(findings); slices.Contains(got, "ungated-vault-writer main.cmdUpgrade") {
		t.Fatalf("cmdUpgrade IS wrapped in mutates() and was flagged anyway: %v", got)
	}
}

// TestNonWritingCommandIsNotFlagged pins the precision claim. cmdList reaches
// nothing; if it is flagged, the reachability walk is leaking through the
// registry rather than through the call graph.
func TestNonWritingCommandIsNotFlagged(t *testing.T) {
	root := writeMultiPkgFixture(t, ungatedFixture("\treg.Register(cmdUpgrade())"))

	findings, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ids(findings); slices.Contains(got, "ungated-vault-writer main.cmdList") {
		t.Fatalf("cmdList writes nothing and was flagged: %v", got)
	}
}

// TestExternalTestPackageDoesNotSeverTheCallGraph pins the bug that cost this
// rule its own target chain during development.
//
// The directory→package map is built from parsed files. An external test package
// (package commands_test in internal/commands/) would overwrite the directory's
// real package name, so every import of that directory resolved to "commands_test"
// — a package nothing declares — and the walk died at that hop. The rule reported
// four findings and looked healthy while MISSING the defect it was written for.
// That is the silent-false-negative shape sourceaudit's own history warns about
// twice, so it gets a pin rather than a comment.
func TestExternalTestPackageDoesNotSeverTheCallGraph(t *testing.T) {
	src := ungatedFixture("\treg.Register(cmdUpgrade())")
	root := writeMultiPkgFixture(t, src)
	writeExtraFile(t, root, "commands", "commands_ext_test.go", `package commands_test

func helper() {}
`)

	findings, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ids(findings); !slices.Contains(got, "ungated-vault-writer main.cmdUpgrade") {
		t.Fatalf("an external test package in internal/commands severed the call graph: the "+
			"directory→package map must be built from NON-TEST files only.\n  findings: %v", got)
	}
}

// TestNonStampingMutatorIsFlagged pins the class the first version of this rule
// could not see at all.
//
// internal/vaultfs/write.go:210-213 and :268-271 state it outright: Delete uses
// os.Remove and Move uses os.Rename, so neither routes through atomicfile and
// neither triggers surface stamping. Anchored only at the stamp, `vp vault
// delete` and `vp vault move` were structurally invisible — unwrapping their
// mutates() left the gate green. Removing "vaultfs.Delete" from
// vaultMutationSinks must turn this red.
func TestNonStampingMutatorIsFlagged(t *testing.T) {
	root := writeMultiPkgFixture(t, map[string]string{
		"vaultfs": `package vaultfs

import "os"

// Delete removes content rather than writing it, so it never stamps.
func Delete(vaultPath, relPath string) error { return os.Remove(relPath) }
`,
		"main": `package main

import "example.com/fixture/vaultfs"

type Command struct {
	Name string
	Run  func() int
}

type Registry struct{}

func (r *Registry) Register(c *Command) {}

func mutates(c *Command) *Command { return c }

func cmdVaultDelete() *Command {
	return &Command{
		Name: "vault delete",
		Run: func() int {
			if err := vaultfs.Delete("/vault", "x.md"); err != nil {
				return 1
			}
			return 0
		},
	}
}

func registerAll(reg *Registry) {
	reg.Register(cmdVaultDelete())
}
`,
	})

	findings, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ids(findings); !slices.Contains(got, "ungated-vault-writer main.cmdVaultDelete") {
		t.Fatalf("a non-stamping vault mutation (vaultfs.Delete) reached from an unwrapped "+
			"command was not flagged. Deletion and rename mutate the vault WITHOUT stamping "+
			"(vaultfs/write.go:210,268), so anchoring only at surface.StampForPath cannot see "+
			"them by construction.\n  findings: %v", got)
	}
}

// funcLiteralWriterFixture builds a command whose Run closure reaches a vault
// mutation through a package-level func-literal var — the test-seam shape
// internal/wrapstate.gitCmdRunner and internal/worktree.runGit use. Before
// callGraphScopes replaced the FuncDecl-only decl loop, such a literal's body
// had NO entry in callees at all, so a direct sink call inside it was
// invisible no matter how the literal was reached: nothing that called INTO
// it could ever be marked a writer.
func funcLiteralWriterFixture(register string) map[string]string {
	return map[string]string{
		"surface": `package surface

func StampForPath(vaultRoot, writePath string) error { return nil }
`,
		"main": `package main

import "example.com/fixture/surface"

type Command struct {
	Name string
	Run  func() int
}

type Registry struct{}

func (r *Registry) Register(c *Command) {}

func mutates(c *Command) *Command { return c }

var writeViaVar = func() error {
	return surface.StampForPath("/vault", "x.md")
}

func cmdVarWrite() *Command {
	return &Command{
		Name: "var write",
		Run: func() int {
			if err := writeViaVar(); err != nil {
				return 1
			}
			return 0
		},
	}
}

func registerAll(reg *Registry) {
` + register + `
}
`,
	}
}

// TestFuncLiteralVarReachingSinkIsFlagged is the mutation proof for the
// callGraphScopes swap: cmdVarWrite's Run closure calls writeViaVar, a
// package-level func-literal var whose body calls surface.StampForPath
// directly. Before the fix, writeViaVar had no entry in callees at all, so
// this chain was invisible regardless of the FuncDecl-only walk's other
// resolvers.
func TestFuncLiteralVarReachingSinkIsFlagged(t *testing.T) {
	root := writeMultiPkgFixture(t, funcLiteralWriterFixture("\treg.Register(cmdVarWrite())"))

	findings, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ids(findings); !slices.Contains(got, "ungated-vault-writer main.cmdVarWrite") {
		t.Fatalf("cmdVarWrite reaches surface.StampForPath through a package-level func-literal "+
			"var and is registered WITHOUT mutates(), and the rule did not flag it. A call built "+
			"inside a var func-literal had no entry in callees at all before this fix.\n  findings: %v", got)
	}
}

// TestFuncLiteralVarWriterIsNotFlaggedWhenGated is the other half — proves the
// extended walk doesn't just flag every command that merely reaches a var
// func-literal, only ones registered without mutates().
func TestFuncLiteralVarWriterIsNotFlaggedWhenGated(t *testing.T) {
	root := writeMultiPkgFixture(t, funcLiteralWriterFixture("\treg.Register(mutates(cmdVarWrite()))"))

	findings, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ids(findings); slices.Contains(got, "ungated-vault-writer main.cmdVarWrite") {
		t.Fatalf("cmdVarWrite IS wrapped in mutates() and was flagged anyway: %v", got)
	}
}

// TestDeclaredParameterReceiverResolves pins the hop that made `vp tasks edit`
// invisible: runTasksEdit(vault *storage.Vault, ...) then vault.OverwriteTaskFile(...).
// The receiver is a PARAMETER, not a same-body constructor result. Passing a
// vault into a helper is the dominant idiom in this tree, so losing this arm
// silently blinds the rule to most of cmd/vp.
func TestDeclaredParameterReceiverResolves(t *testing.T) {
	root := writeMultiPkgFixture(t, map[string]string{
		"surface": `package surface

func StampForPath(vaultRoot, writePath string) error { return nil }
`,
		"storage": `package storage

import "example.com/fixture/surface"

type Vault struct{ Root string }

func (v *Vault) OverwriteTaskFile(slug, body string) error {
	return surface.StampForPath(v.Root, slug)
}
`,
		"main": `package main

import "example.com/fixture/storage"

type Command struct {
	Name string
	Run  func() int
}

type Registry struct{}

func (r *Registry) Register(c *Command) {}

func mutates(c *Command) *Command { return c }

func runTasksEdit(vault *storage.Vault, slug string) int {
	if err := vault.OverwriteTaskFile(slug, "body"); err != nil {
		return 1
	}
	return 0
}

func cmdTasksEdit() *Command {
	return &Command{
		Name: "tasks edit",
		Run: func() int {
			var v *storage.Vault
			return runTasksEdit(v, "slug")
		},
	}
}

func registerAll(reg *Registry) {
	reg.Register(cmdTasksEdit())
}
`,
	})

	findings, err := Run(root)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ids(findings); !slices.Contains(got, "ungated-vault-writer main.cmdTasksEdit") {
		t.Fatalf("a receiver whose package comes from its DECLARED parameter type did not "+
			"resolve, so the walk stopped at the helper. This is the `vp tasks edit` "+
			"shape.\n  findings: %v", got)
	}
}

// conditionalFixture is the shape of `vault register --adopt-id`: a command whose
// plain path writes no vault and whose flagged path writes one through ONE
// handler. regBody is spliced into runReg (the plain path), so a test can add a
// write there; register is the registration line.
func conditionalFixture(register, regBody string) map[string]string {
	return map[string]string{
		"surface": `package surface

func StampForPath(vaultRoot, writePath string) error { return nil }
`,
		"main": `package main

import "example.com/fixture/surface"

type Command struct {
	Name string
	Run  func([]string) int
}

type Registry struct{}

func (r *Registry) Register(c *Command) {}

func mutates(c *Command) *Command                      { return c }
func mutatesWhenFlag(c *Command, flag string) *Command { return c }

func cmdReg() *Command {
	return &Command{Name: "reg", Run: func(a []string) int { return runReg(a) }}
}

func runReg(a []string) int {
	if len(a) > 0 {
		return runAdopt(a)
	}
` + regBody + `
	return 0
}

func runAdopt(a []string) int {
	_ = surface.StampForPath("/v", "/v/x")
	return 0
}

func registerAll(reg *Registry) {
` + register + `
}
`,
	}
}

// withConditionalGate installs a reviewed row for main.cmdReg for one test.
func withConditionalGate(t *testing.T, handler string) {
	t.Helper()
	const key = "main.cmdReg"
	prev, had := conditionalGates[key]
	conditionalGates[key] = conditionalGate{Handler: handler, Reason: "fixture"}
	t.Cleanup(func() {
		if had {
			conditionalGates[key] = prev
		} else {
			delete(conditionalGates, key)
		}
	})
}

func conditionalFindings(t *testing.T, register, regBody string) []string {
	t.Helper()
	findings, err := Run(writeMultiPkgFixture(t, conditionalFixture(register, regBody)))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var out []string
	for _, id := range ids(findings) {
		if strings.Contains(id, "ungated-vault-writer") {
			out = append(out, id)
		}
	}
	return out
}

const condRegister = `	reg.Register(mutatesWhenFlag(cmdReg(), "--adopt-id"))`

// A conditionally gated command whose only vault write sits behind the table's
// handler is clean.
func TestConditionalGate_HandlerOnlyWriteIsClean(t *testing.T) {
	withConditionalGate(t, "main.runAdopt")
	if got := conditionalFindings(t, condRegister, ""); len(got) != 0 {
		t.Fatalf("a mutatesWhenFlag command writing only through its handler was flagged: %v", got)
	}
}

// M1 in miniature: the same command registered with NO wrapper is an ungated
// writer (its call graph reaches the sink through the flagged branch).
func TestConditionalGate_UnwrappedRegistrationIsFlagged(t *testing.T) {
	withConditionalGate(t, "main.runAdopt")
	got := conditionalFindings(t, "\treg.Register(cmdReg())", "")
	if !slices.Contains(got, "ungated-vault-writer main.cmdReg") {
		t.Fatalf("removing the conditional wrapper must be reported; findings: %v", got)
	}
}

// M3 in miniature: a vault write added to the PLAIN path is reported although the
// registration is wrapped, because the wrapper gates only the flagged path.
func TestConditionalGate_AWriteOnTheUnflaggedPathIsFlagged(t *testing.T) {
	withConditionalGate(t, "main.runAdopt")
	got := conditionalFindings(t, condRegister, `	_ = surface.StampForPath("/v", "/v/y")`)
	if !slices.Contains(got, "ungated-vault-writer main.cmdReg") {
		t.Fatalf("a vault write on the unflagged path of a conditionally gated command must be reported; findings: %v", got)
	}
}

// M5 in miniature: a mutatesWhenFlag registration with no reviewed row.
func TestConditionalGate_UnlistedCommandIsFlagged(t *testing.T) {
	got := conditionalFindings(t, condRegister, "")
	if !slices.Contains(got, "ungated-vault-writer main.cmdReg") {
		t.Fatalf("a conditional gate with no table row must be reported; findings: %v", got)
	}
}

// M4 in miniature: a row naming a handler the command no longer reaches is stale,
// and the unflagged-path check would otherwise pass vacuously.
func TestConditionalGate_StaleHandlerRowIsFlagged(t *testing.T) {
	withConditionalGate(t, "main.runGone")
	got := conditionalFindings(t, condRegister, "")
	if !slices.Contains(got, "ungated-vault-writer main.cmdReg") {
		t.Fatalf("a stale conditionalGates row must be reported; findings: %v", got)
	}
}

// The real tree's row names a handler that exists, so the table cannot rot.
func TestConditionalGates_RealRowsNameRealHandlers(t *testing.T) {
	for ctor, gate := range conditionalGates {
		if !strings.HasPrefix(ctor, "main.") || !strings.HasPrefix(gate.Handler, "main.") || gate.Reason == "" {
			t.Errorf("conditionalGates[%q] = %+v: want package-qualified main.* names and a reason", ctor, gate)
		}
	}
}

// gateWrapper is the ONE recogniser both the syntactic rule and the derived-gate
// audit (declaredCLIGate) use for "this registration is gated".
func TestGateWrapper_RecognisesBothWrappersAndNothingElse(t *testing.T) {
	for _, tc := range []struct {
		expr            string
		ok, conditional bool
	}{
		{`mutates(cmdX())`, true, false},
		{`mutatesWhenFlag(cmdX(), "--adopt-id")`, true, true},
		{`mutatesWhenFlag(cmdX(), flagVar)`, false, false}, // the flag must be a literal
		{`mutatesWhenFlag(cmdX())`, false, false},
		{`mutates(cmdX(), "x")`, false, false},
		{`wrap(cmdX())`, false, false},
		{`mutates(notACall)`, false, false},
	} {
		e, err := parser.ParseExpr(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		inner, cond, ok := gateWrapper(e.(*ast.CallExpr))
		if ok != tc.ok || cond != tc.conditional || (ok && inner == nil) {
			t.Errorf("gateWrapper(%s) = (%v, %v, %v), want ok=%v conditional=%v", tc.expr, inner != nil, cond, ok, tc.ok, tc.conditional)
		}
	}
}
