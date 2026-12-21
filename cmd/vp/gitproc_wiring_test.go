// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// gitprocCalls returns, for path, how many gitproc.<name>(...) calls there are
// and how many of them are deferred.
func gitprocCalls(t *testing.T, path, name string) (calls, deferred int) {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	match := func(c *ast.CallExpr) bool {
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && id.Name == "gitproc"
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.DeferStmt:
			if match(x.Call) {
				deferred++
			}
		case *ast.CallExpr:
			if match(x) {
				calls++
			}
		}
		return true
	})
	return calls, deferred
}

// The shutdown wiring that ends live git process groups, pinned. The behaviour
// itself (KillAll ends a registered group; the CLI handler kills the group and
// dies by the signal; an ignored signal stays ignored) is proven in
// internal/gitproc; what only this package can break is the call sites.
// Mutation: delete any of these calls and the matching assertion fails.
func TestGitprocShutdownWiring(t *testing.T) {
	if c, _ := gitprocCalls(t, "main.go", "InstallSignalHandlers"); c != 1 {
		t.Errorf("main must install the CLI signal handlers exactly once, found %d", c)
	}
	// vp mcp: the stdio server owns its shutdown, and every return path of
	// serveMCP (a signal, or the host closing stdin) ends in-flight git groups.
	if c, d := gitprocCalls(t, "cmd_mcp.go", "KillAll"); c != 1 || d != 1 {
		t.Errorf("serveMCP must defer gitproc.KillAll() once (calls=%d deferred=%d)", c, d)
	}
	if c, _ := gitprocCalls(t, "cmd_mcp.go", "RemoveSignalHandlers"); c != 1 {
		t.Errorf("vp mcp must remove the CLI handlers before it installs its own, found %d", c)
	}
	// vp mcp serve.
	if c, d := gitprocCalls(t, "cmd_mcp_serve.go", "KillAll"); c != 1 || d != 1 {
		t.Errorf("mcp serve must defer gitproc.KillAll() once (calls=%d deferred=%d)", c, d)
	}
	if c, _ := gitprocCalls(t, "cmd_mcp_serve.go", "RemoveSignalHandlers"); c != 1 {
		t.Errorf("mcp serve must remove the CLI handlers before it installs its own, found %d", c)
	}
}
