// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package sourceaudit

import (
	"fmt"
	"go/ast"
	"go/types"
	"sort"
	"strings"
)

// gitProcScopedPackages are the packages whose deadline-bearing git
// subprocesses must run through internal/gitproc. They are the packages that
// ran git under exec.CommandContext when the rule was written; a new package
// that does so is added here.
var gitProcScopedPackages = map[string]bool{
	"storage":   true,
	"project":   true,
	"departure": true,
	"wrapstate": true,
}

// gitProcRunners are the gitproc entry points that run a command in its own
// process group and register it for KillAll.
var gitProcRunners = map[string]bool{"Output": true, "CombinedOutput": true, "Run": true}

// gitProcFunnel reports a deadline-bearing subprocess (exec.CommandContext) in
// a scoped package whose command is not run through gitproc.Output /
// CombinedOutput / Run. Without that, the deadline kills only the git process:
// a child it spawned (ssh, a filter, a credential helper) keeps the output pipe
// and the call, and any lock it holds, outlives the limit; and an interrupted
// vp cannot end the group. See internal/gitproc.
//
// # What it reports
//
// EVERY exec.CommandContext call in a scoped package, whatever its first
// argument: the literal "git" that git_env_funnel keys on is NOT required, so a
// test-seam variable (removedSlugGit, residueGit) is seen. The command is
// accepted when the SAME function passes the variable it was assigned to to a
// gitproc runner, or when that function RETURNS the variable (a builder, such as
// newLifecycleGitCmd), in which case every function that calls the builder must
// pass what it gets back to a gitproc runner. A call chained directly onto a
// method is reported.
//
// # Honest limits
//
//   - Syntactic, standard library only, and name-keyed like its siblings: a
//     variable handed to a helper that is not a gitproc runner, or built in one
//     function and run in another other than the one-hop builder shape above,
//     is reported rather than followed.
//   - exec.Command without a context has no deadline to honour and is not
//     seen here.
//   - Findings are keyed by FUNCTION. gitCmdEnv and gitCmdStdinEnv are
//     baselined as a TEMPORARY entry: they wait for the operator's decision on
//     BatchMode for the gitCmd network calls, which decides whether they join
//     the group kill (see the task's plan revision).
func gitProcFunnel(files []file, tree *typedTree) []Finding {
	type site struct {
		key     string
		f       file
		call    *ast.CallExpr
		varName string
		returns bool
	}
	var sites []site
	byFunc := map[string]*funnelBreach{}
	var order []string
	total := 0
	builders := map[string]bool{} // function name -> true, for a builder

	// Pass 1: find every CommandContext call and classify it.
	for _, f := range files {
		if f.isTest || !gitProcScopedPackages[f.ast.Name.Name] {
			continue
		}
		pkg := f.ast.Name.Name
		for _, s := range bindingScopes(f) {
			key := pkg + "." + s.name
			type bound struct {
				id   *ast.Ident
				call *ast.CallExpr
			}
			var vars []bound
			ast.Inspect(s.body, func(n ast.Node) bool {
				if assign, ok := n.(*ast.AssignStmt); ok && len(assign.Lhs) == 1 && len(assign.Rhs) == 1 {
					if id, ok := assign.Lhs[0].(*ast.Ident); ok {
						if call, ok := assign.Rhs[0].(*ast.CallExpr); ok && isExecCommandContext(call) {
							total++
							vars = append(vars, bound{id, call})
						}
					}
				}
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
						if inner, ok := sel.X.(*ast.CallExpr); ok && isExecCommandContext(inner) {
							total++
							breachAdd(byFunc, &order, key, f, inner,
								"deadline-bearing subprocess chained directly onto a method call, so it cannot run through gitproc — bind it to a variable and pass it to gitproc.Output/CombinedOutput/Run")
						}
					}
				}
				return true
			})
			for _, b := range vars {
				name, call := b.id.Name, b.call
				u := analyseCmdVar(s.body, f, tree, b.id)
				switch {
				case u.escapes:
					breachAdd(byFunc, &order, key, f, call, fmt.Sprintf(
						"deadline-bearing subprocess %q is copied, stored or passed to a function other than gitproc, so the rule cannot follow it — run it through gitproc.Output/CombinedOutput/Run in the function that built it", name))
				case u.bare:
					breachAdd(byFunc, &order, key, f, call, fmt.Sprintf(
						"deadline-bearing subprocess %q is also run bare (cmd.Output/CombinedOutput/Run/Start/Wait), so that path escapes the process-group runner even though another path passes it to gitproc", name))
				case u.wrapped:
					// Built and run through gitproc in the same function.
				case u.returned:
					builders[s.name] = true
					sites = append(sites, site{key: key, f: f, call: call, varName: name, returns: true})
				default:
					breachAdd(byFunc, &order, key, f, call, fmt.Sprintf(
						"deadline-bearing subprocess assigned to %q is never passed to gitproc.Output/CombinedOutput/Run — its deadline kills only the leader, and a child holding the pipe outlives it", name))
				}
			}
		}
	}

	// Pass 2: every caller of a builder must run what it returns through gitproc.
	callersSeen := map[string]int{}
	for _, f := range files {
		if f.isTest || !gitProcScopedPackages[f.ast.Name.Name] {
			continue
		}
		pkg := f.ast.Name.Name
		for _, s := range bindingScopes(f) {
			if builders[s.name] {
				continue
			}
			key := pkg + "." + s.name
			ast.Inspect(s.body, func(n ast.Node) bool {
				assign, ok := n.(*ast.AssignStmt)
				if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
					return true
				}
				call, ok := assign.Rhs[0].(*ast.CallExpr)
				if !ok {
					return true
				}
				id, ok := call.Fun.(*ast.Ident)
				if !ok || !builders[id.Name] {
					return true
				}
				lhs, ok := assign.Lhs[0].(*ast.Ident)
				if !ok {
					return true
				}
				callersSeen[id.Name]++
				if u := analyseCmdVar(s.body, f, tree, lhs); !u.wrapped || u.bare || u.escapes {
					breachAdd(byFunc, &order, key, f, call, fmt.Sprintf(
						"the command built by %s is never passed to gitproc.Output/CombinedOutput/Run, or is also run bare", id.Name))
				}
				return true
			})
		}
	}
	for _, st := range sites {
		name := st.key[strings.Index(st.key, ".")+1:]
		if callersSeen[name] == 0 {
			breachAdd(byFunc, &order, st.key, st.f, st.call,
				"a command-building function with no caller the rule can check — its callers must pass the result to gitproc")
		}
	}

	var out []Finding
	for _, key := range order {
		b := byFunc[key]
		sort.Strings(b.details)
		out = append(out, Finding{
			Kind:   KindGitExecNoProcGroup,
			Symbol: key,
			Pos:    b.pos,
			Detail: strings.Join(b.details, " | "),
		})
	}

	// Anti-vacuity floor: 18 exec.CommandContext sites existed when the rule was
	// written (13 in storage, 2 test seams, 2 in project/detect.go, 1 in
	// wrapstate). Re-derive with:
	//
	//	rg -c 'exec\.CommandContext\(' --glob '!*_test.go' \
	//	  internal/storage internal/project internal/departure internal/wrapstate
	const gitProcFloor = 18
	if total < gitProcFloor {
		out = append(out, Finding{
			Kind:   KindGitExecNoProcGroup,
			Symbol: "sourceaudit.gitProcFunnel/VACUOUS",
			Pos:    "internal/sourceaudit/git_proc_funnel.go",
			Detail: fmt.Sprintf(
				"saw only %d exec.CommandContext call site(s) in the scoped packages, expected at least %d — the walk is not seeing them, so a passing verdict is vacuous. Do NOT baseline this entry — fix the walk.",
				total, gitProcFloor),
		})
	}
	return out
}

// isExecCommandContext reports whether call is exec.CommandContext(...), with
// any first-command argument.
func isExecCommandContext(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "exec" && sel.Sel.Name == "CommandContext"
}

// cmdUse is how one command variable is used inside a function.
type cmdUse struct {
	wrapped  bool // passed to gitproc.Output/CombinedOutput/Run
	bare     bool // run directly: cmd.Output/CombinedOutput/Run/Start/Wait
	returned bool // returned to the caller (a builder)
	escapes  bool // used in any other way: copied to another variable, passed to a non-gitproc function, stored
}

// bareRunMethods are the *exec.Cmd methods that execute the command outside
// gitproc.
var bareRunMethods = map[string]bool{"Output": true, "CombinedOutput": true, "Run": true, "Start": true, "Wait": true}

// analyseCmdVar classifies EVERY use of the command variable declared or
// assigned at decl within body. Uses are matched by resolved object identity
// (go/types), so a shadowing variable of the same name is not confused with it;
// where the type-check left an identifier unresolved the match falls back to the
// name, which is the old behaviour. One bare execution makes the variable bare,
// whatever else is done with it: a path that escapes the runner is a path that
// escapes.
func analyseCmdVar(body *ast.BlockStmt, f file, tree *typedTree, decl *ast.Ident) cmdUse {
	objOf := func(id *ast.Ident) types.Object {
		if o := tree.defs.lookup(f, id); o != nil {
			return o
		}
		return tree.uses.lookup(f, id)
	}
	want := objOf(decl)
	same := func(id *ast.Ident) bool {
		if id.Name != decl.Name {
			return false
		}
		got := objOf(id)
		if want == nil || got == nil {
			return want == got
		}
		return got == want
	}
	var u cmdUse
	// allowed collects the identifier occurrences that are a direct method call
	// or field access on the command, a direct gitproc argument, a returned
	// result, or the assigned left-hand side. Every OTHER occurrence of the
	// variable lets the command escape the analysis (`alias := cmd;
	// alias.Output()`, f(cmd), s.cmd = cmd), so it is reported.
	allowed := map[*ast.Ident]bool{decl: true}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				allowed[id] = true
			}
			allowed[x.Sel] = true
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				if id, ok := l.(*ast.Ident); ok {
					allowed[id] = true
				}
			}
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				if recv, ok := sel.X.(*ast.Ident); ok && same(recv) && bareRunMethods[sel.Sel.Name] {
					u.bare = true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "gitproc" && gitProcRunners[sel.Sel.Name] && len(x.Args) == 1 {
					if arg, ok := x.Args[0].(*ast.Ident); ok && same(arg) {
						u.wrapped = true
						allowed[arg] = true
					}
				}
			}
		case *ast.ReturnStmt:
			for _, r := range x.Results {
				if id, ok := r.(*ast.Ident); ok && same(id) {
					u.returned = true
					allowed[id] = true
				}
			}
		}
		return true
	})
	ast.Inspect(body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && !allowed[id] && same(id) {
			u.escapes = true
		}
		return true
	})
	return u
}
