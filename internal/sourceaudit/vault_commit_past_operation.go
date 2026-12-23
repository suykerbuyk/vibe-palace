// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package sourceaudit

import (
	"fmt"
	"go/ast"
	"go/token"
)

// committerPrimitives are storage's commit functions below the guard: each is
// handed paths by a caller that must have run the guard before staging them.
var committerPrimitives = map[string]bool{
	"commitPathspec":       true,
	"commitOnlyPathsFor":   true,
	"commitOnlyPaths":      true,
	"stageAndCommitLocked": true,
}

// unfinishedGuards are the two forms of the guard: for a caller that holds the
// vault root lock, and for one that does not.
var unfinishedGuards = map[string]bool{
	"refuseUnfinishedCommit":       true,
	"RefuseWriteToUnfinishedVault": true,
}

// commitsPastOperationExempt are the functions that commit without calling the
// guard: the primitives themselves, vp's heal and untrack commits (they finish
// vp's OWN merge, so the operation is unfinished by design), and the test
// seeder's commit-everything.
var commitsPastOperationExempt = map[string]bool{
	"storage.commitPathspec":           true,
	"storage.commitOnlyPathsFor":       true,
	"storage.commitOnlyPaths":          true,
	"storage.stageAndCommitLocked":     true,
	"storage.healDerivedConflicts":     true,
	"storage.untrackDerivedAfterMerge": true,
	"storage.GitCommitAllAt":           true,
}

// vaultCommitPastOperationFloor is the anti-vacuity floor: fewer guarded
// committers than this means the walk no longer sees them.
const vaultCommitPastOperationFloor = 5

// vaultCommitPastOperation reports a non-test function that commits, through a
// primitive or a raw `git commit`, with no call to the unfinished-operation
// guard earlier in its body. git takes a commit mid-rebase, mid-revert and over
// unmerged entries, and such a commit is lost or carries conflict markers.
//
// Syntactic: "earlier" is source order, not control flow, so a guard inside a
// branch satisfies it. The tests for each committer are what prove the refusal.
func vaultCommitPastOperation(files []file) []Finding {
	var out []Finding
	guarded := 0
	for _, f := range files {
		if f.isTest {
			continue
		}
		pkg := f.ast.Name.Name
		for _, s := range bindingScopes(f) {
			if commitsPastOperationExempt[pkg+"."+s.name] {
				continue
			}
			var guard token.Pos
			var commit *ast.CallExpr
			ast.Inspect(s.body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := ""
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					name = fun.Name
				case *ast.SelectorExpr:
					name = fun.Sel.Name
				}
				if unfinishedGuards[name] && (guard == token.NoPos || call.Pos() < guard) {
					guard = call.Pos()
				}
				if (committerPrimitives[name] || isGitCommitCall(call)) && (commit == nil || call.Pos() < commit.Pos()) {
					commit = call
				}
				return true
			})
			switch {
			case commit == nil:
			case guard != token.NoPos && guard < commit.Pos():
				guarded++
			default:
				out = append(out, Finding{
					Kind:   KindVaultCommitPastOperation,
					Symbol: pkg + "." + s.name,
					Pos:    posOf(f, commit.Pos()),
					Detail: "commits without first calling refuseUnfinishedCommit (the vault root lock is held) " +
						"or RefuseWriteToUnfinishedVault (it is not)",
				})
			}
		}
	}
	if guarded < vaultCommitPastOperationFloor {
		out = append(out, Finding{
			Kind:   KindVaultCommitPastOperation,
			Symbol: "sourceaudit.vaultCommitPastOperation/VACUOUS",
			Pos:    "internal/sourceaudit/vault_commit_past_operation.go",
			Detail: fmt.Sprintf("saw only %d guarded committer(s), expected at least %d — do NOT baseline this, fix the walk",
				guarded, vaultCommitPastOperationFloor),
		})
	}
	return out
}
