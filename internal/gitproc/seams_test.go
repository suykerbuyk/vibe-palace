// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package gitproc

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// On a platform without process groups gitproc is the plain os/exec call, so
// the three call sites that bounded the wait on a pipe held by a process that
// ignored the kill must still set WaitDelay themselves: gitproc will not do it
// for them there. Before they were migrated each set cmd.WaitDelay = 1s; this
// pins that, and it is not build-tagged, so the windows-lock job runs it.
// Mutation (delete one assignment): that site's subtest fails.
func TestSeamSitesKeepTheirWaitDelay(t *testing.T) {
	for _, s := range []struct{ file, fn string }{
		{"../departure/residue.go", "residueGitRun"},
		{"../project/removed_slug.go", "removedSlugGitOut"},
		{"../storage/departure_guard.go", "departureGit"},
	} {
		t.Run(s.fn, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), s.file, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Name.Name != s.fn {
					continue
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if as, ok := n.(*ast.AssignStmt); ok && len(as.Lhs) == 1 {
						if sel, ok := as.Lhs[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "WaitDelay" {
							found = true
						}
					}
					return true
				})
			}
			if !found {
				t.Fatalf("%s no longer sets cmd.WaitDelay: on a platform without process groups its pipe wait is then unbounded", s.fn)
			}
		})
	}
}
