// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package dedupe

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// A13: a git-tracked victim blob that is a SYMLINK to another project's live
// archive. vaultfs.Delete would have unlinked the TARGET.
func TestSymlinkedVictimIsRefusedAndNothingIsUnlinked(t *testing.T) {
	for _, which := range []string{"blob", "manifest"} {
		t.Run(which, func(t *testing.T) {
			e := newEnv(t, "alpha", "beta")
			e.put(arch{project: "alpha", day: "2026-12-10", session: "s1", at: "2026-12-10T10:00:00Z", content: recs(10)})
			e.put(arch{project: "alpha", day: "2026-12-11", session: "s1", at: "2026-12-11T10:00:00Z", content: recs(30)})
			e.put(arch{project: "beta", day: "2026-12-11", session: "live", at: "2026-12-11T10:00:00Z", content: recs(50)})
			ext := ".jsonl.zst"
			if which == "manifest" {
				ext = ".manifest.json"
			}
			victim := e.abs("Projects/alpha/transcripts/2026-12-10-s1" + ext)
			target := e.abs("Projects/beta/transcripts/2026-12-11-live" + ext)
			if err := os.Remove(victim); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, victim); err != nil {
				t.Fatal(err)
			}
			e.commit("a tracked symlink in place of the victim")
			before := e.snapshot()
			for _, apply := range []bool{false, true} {
				r := e.run(e.opts(apply))
				if r.Status != StatusOK && r.Status != StatusRefused {
					t.Fatalf("status %s", r.Status)
				}
				if which == "blob" {
					if s := findSession(t, r, "alpha", "s1"); s.Skip != SkipIndirectPath {
						t.Fatalf("session = %+v, want skip %s", s, SkipIndirectPath)
					}
				} else {
					// A manifest link reads as ANOTHER session's manifest: the name and the
					// recorded id disagree, so the scan reports it as unreadable, which blocks
					// the session before any path check is even needed.
					found := false
					for _, u := range r.Unknowns {
						if strings.Contains(u, "2026-12-10-s1.manifest.json") {
							found = true
						}
					}
					if !found {
						t.Fatalf("the linked manifest must be an UNKNOWN line: %v", r.Unknowns)
					}
				}
				e.mustEqual(before, e.snapshot())
			}
			// Both projects' archive trees byte-identical (target intact).
			if got := readFile(t, target); got == "" {
				t.Fatal("the link target was emptied")
			}
		})
	}
}

// A14: a symlinked transcripts directory skips the project; a path swapped for a
// link between the plan and its delete is refused by the per-delete check.
func TestSymlinkedTranscriptsDirAndSwapAreRefused(t *testing.T) {
	t.Run("symlinked transcripts directory", func(t *testing.T) {
		e := newEnv(t, "alpha", "beta")
		e.put(arch{project: "beta", day: "2026-12-10", session: "b1", at: "2026-12-10T10:00:00Z", content: recs(10)})
		e.put(arch{project: "beta", day: "2026-12-11", session: "b1", at: "2026-12-11T10:00:00Z", content: recs(30)})
		if err := os.MkdirAll(e.abs("Projects/alpha"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(e.abs("Projects/beta/transcripts"), e.abs("Projects/alpha/transcripts")); err != nil {
			t.Fatal(err)
		}
		e.commit("alpha/transcripts is a symlink to beta's")
		o := e.opts(true)
		o.Projects = []string{"alpha"}
		before := e.snapshot()
		r := e.run(o)
		var p *ProjectReport
		for i := range r.Projects {
			if r.Projects[i].Project == "alpha" {
				p = &r.Projects[i]
			}
		}
		if p == nil || p.Skip != SkipIndirectPath {
			t.Fatalf("alpha = %+v", p)
		}
		e.mustEqual(before, e.snapshot())
		if !e.exists("Projects/beta/transcripts/2026-12-10-b1.manifest.json") {
			t.Fatal("beta's archive was touched through the link")
		}
	})
	t.Run("swapped between plan and delete", func(t *testing.T) {
		e := standard(t)
		target := e.abs("Projects/beta/transcripts/2026-12-11-b1.jsonl.zst")
		targetBytes := readFile(t, target)
		o := e.opts(true)
		swapped := ""
		o.Hooks = &Hooks{BeforeDelete: func(rel string) {
			if swapped != "" || !strings.HasSuffix(rel, "2026-12-11-s1.jsonl.zst") {
				return
			}
			swapped = rel
			if err := os.Remove(e.abs(rel)); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(target, e.abs(rel)); err != nil {
				t.Error(err)
			}
		}}
		base := git(t, e.root, "rev-parse", "HEAD")
		r := e.run(o)
		if r.Status != StatusFailed || !strings.Contains(r.Error, "link") {
			t.Fatalf("status %s error %q", r.Status, r.Error)
		}
		if swapped == "" {
			t.Fatal("the seam never fired")
		}
		if readFile(t, target) != targetBytes {
			t.Fatal("the link target changed")
		}
		if git(t, e.root, "rev-parse", "HEAD") != base {
			t.Fatal("nothing may be committed")
		}
		// Every deletion that preceded the swap was restored from HEAD.
		for _, rel := range victimFiles(standardVictims[:1]) {
			if !e.exists(rel) {
				t.Fatalf("%s was not restored", rel)
			}
		}
	})
}

// A19: an indirect note refuses the whole run before anything is written.
func TestIndirectNoteRefusesTheRun(t *testing.T) {
	e := standard(t)
	ref, err := e.v.WriteSessionRef("beta", storage.SessionMeta{Date: "2026-12-10", Title: "t", Tag: "implementation"}, "b\n")
	if err != nil {
		t.Fatal(err)
	}
	link := e.abs("Projects/alpha/sessions/2026-12-10-aaaaaaaa-01.md")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.abs(ref.NotePath), link); err != nil {
		t.Fatal(err)
	}
	e.commit("a symlinked note")
	before := e.snapshot()
	for _, apply := range []bool{false, true} {
		r := e.run(e.opts(apply))
		if r.Status != StatusRefused || !strings.Contains(r.Refusal, "2026-12-10-aaaaaaaa-01.md") {
			t.Fatalf("apply=%v status %s refusal %q", apply, r.Status, r.Refusal)
		}
		e.mustEqual(before, e.snapshot())
	}
}

// A16 / A11 at the engine: a merge in progress refuses, in dry run and apply,
// and notes, archives, index and HEAD are unchanged.
func TestMergeInProgressRefusesWritingNothing(t *testing.T) {
	e := standard(t)
	git(t, e.root, "checkout", "-q", "-b", "side")
	e.write("README.md", "side\n")
	e.commit("side")
	git(t, e.root, "checkout", "-q", "main")
	e.write("README.md", "main\n")
	e.commit("main")
	if _, err := gitErr(e.root, "merge", "side"); err == nil {
		t.Fatal("the fixture merge was meant to conflict")
	}
	before := e.snapshot()
	if before[".git/MERGE_HEAD"] == "" {
		t.Fatal("no MERGE_HEAD")
	}
	for _, apply := range []bool{false, true} {
		r := e.run(e.opts(apply))
		if r.Status != StatusRefused || !strings.Contains(r.Refusal, "a merge is in progress") {
			t.Fatalf("apply=%v: status %s refusal %q", apply, r.Status, r.Refusal)
		}
		e.mustEqual(before, e.snapshot())
	}
}

// A18 (engine level), against a hermetic bare remote.
func TestRemoteGate(t *testing.T) {
	setup := func(t *testing.T) (*env, string) {
		e := standard(t)
		bare := t.TempDir()
		git(t, bare, "init", "-q", "--bare", "-b", "main")
		git(t, e.root, "remote", "add", "origin", bare)
		return e, bare
	}
	t.Run("pushed: recoverable and removed", func(t *testing.T) {
		e, _ := setup(t)
		git(t, e.root, "push", "-q", "origin", "main")
		o := e.opts(true)
		o.AllowLocalHistory = false
		r := e.run(o)
		if r.Status != StatusOK || len(r.Commits) != 2 {
			t.Fatalf("%s %v %s", r.Status, r.Commits, r.Refusal)
		}
		if v := findSession(t, r, "alpha", "s1").Victims[0]; !v.Removed || v.History != "recoverable: origin" {
			t.Fatalf("victim = %+v", v)
		}
	})
	t.Run("unpushed: local-only, skipped without the flag", func(t *testing.T) {
		e, _ := setup(t)
		git(t, e.root, "push", "-q", "origin", "main~1:refs/heads/main") // everything but the transcripts commit
		o := e.opts(true)
		o.AllowLocalHistory = false
		before := e.snapshot()
		r := e.run(o)
		if r.Status != StatusOK || len(r.Commits) != 0 {
			t.Fatalf("%s %v", r.Status, r.Commits)
		}
		if v := findSession(t, r, "alpha", "s1").Victims[0]; v.Skip != SkipLocalHistoryOnly || !strings.HasPrefix(v.History, "LOCAL-ONLY") {
			t.Fatalf("victim = %+v", v)
		}
		e.mustEqual(before, e.snapshot())
		// With the flag: removed, and the commit message says so.
		o.AllowLocalHistory = true
		r = e.run(o)
		if r.Status != StatusOK || len(r.Commits) != 2 {
			t.Fatalf("%s %v", r.Status, r.Commits)
		}
		if msg := git(t, e.root, "log", "-1", "--format=%B", r.Commits[0]); !strings.Contains(msg, "LOCAL-ONLY") {
			t.Fatalf("commit message does not say LOCAL-ONLY:\n%s", msg)
		}
	})
	t.Run("unreachable remote refuses, never fails open", func(t *testing.T) {
		e, bare := setup(t)
		git(t, e.root, "push", "-q", "origin", "main")
		if err := os.RemoveAll(bare); err != nil {
			t.Fatal(err)
		}
		o := e.opts(true)
		o.AllowLocalHistory = true // the override does not apply to an unverified remote
		before := e.snapshot()
		r := e.run(o)
		if len(r.Commits) != 0 || findSession(t, r, "alpha", "s1").Victims[0].Skip != SkipRemoteUnverified {
			t.Fatalf("%s commits=%v victim=%+v", r.Status, r.Commits, findSession(t, r, "alpha", "s1").Victims[0])
		}
		e.mustEqual(before, e.snapshot())
	})
}

// A10: lock discipline, asserted at the two points that matter.
func TestNoLockIsHeldAcrossADeleteOrTheCommit(t *testing.T) {
	e := standard(t)
	survivor := e.abs("Projects/alpha/transcripts/2026-12-12-s1.manifest.json")
	assertFree := func(label, path string) {
		t.Helper()
		rel, ok, err := vaultlock.TryAcquire(e.root, path)
		if err != nil || !ok {
			t.Errorf("%s: the lock on %s is held (ok=%v err=%v)", label, path, ok, err)
			return
		}
		_ = rel()
	}
	o := e.opts(true)
	o.Hooks = &Hooks{
		BeforeDelete: func(rel string) {
			assertFree("before a delete: survivor", survivor)
			assertFree("before a delete: the victim", e.abs(rel))
			assertFree("before a delete: the vault commit lock", e.root)
		},
		AfterRecheck: func(string) {
			assertFree("before CommitRemovals: survivor", survivor)
			assertFree("before CommitRemovals: the vault commit lock", e.root)
		},
		AfterCommit: func(string) {
			assertFree("before the re-prove: survivor", survivor)
		},
	}
	if r := e.run(o); r.Status != StatusOK {
		t.Fatalf("%s %s", r.Status, r.Error)
	}
}

// compaction replaces the survivor in place through the real capture path.
func compact(t *testing.T, e *env, project, session string, content []byte) {
	t.Helper()
	src := filepath.Join(t.TempDir(), "source.jsonl")
	if err := os.WriteFile(src, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Create(archive.CreateOptions{Adapter: archive.CodexRawAdapterName, SessionID: session, SourcePath: src,
		VaultRoot: e.root, ProjectSlug: project, LockPosture: archive.LockBlocking, Now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.Local)}); err != nil {
		t.Fatal(err)
	}
}

// A17: the commit-window seam. A compaction capture lands after the pre-commit
// re-check PASSED and before the commit. The run must end with status
// coverage-lost, the removal commit, every path and the exact recovery command,
// and it must commit NOTHING further.
func TestCoverageLostAfterCommitReportsAndCommitsNothingFurther(t *testing.T) {
	for _, window := range []string{"after-recheck", "after-commit"} {
		t.Run(window, func(t *testing.T) {
			e := standard(t)
			base := git(t, e.root, "rev-parse", "HEAD")
			wantBack := map[string]string{}
			for _, rel := range victimFiles(standardVictims[:2]) {
				wantBack[rel] = readFile(t, e.abs(rel))
			}
			fire := func(string) {
				compact(t, e, "alpha", "s1", []byte("{\"codex_record\":\"a compacted rewrite\"}\n"))
			}
			o := e.opts(true)
			o.Hooks = &Hooks{}
			if window == "after-recheck" {
				o.Hooks.AfterRecheck = func(p string) {
					if p == "alpha" {
						fire(p)
					}
				}
			} else {
				o.Hooks.AfterCommit = func(p string) {
					if p == "alpha" {
						fire(p)
					}
				}
			}
			r := e.run(o)
			if r.Status != StatusCoverageLost || r.CoverageLost == nil {
				t.Fatalf("status = %s (error %q): cleanup finished with a stale proof", r.Status, r.Error)
			}
			cl := r.CoverageLost
			commits := e.commitsSince(base)
			if len(commits) != 1 {
				t.Fatalf("commits since base = %v; the run must stop at the removal commit and commit nothing further (beta must not be attempted)", commits)
			}
			full := git(t, e.root, "rev-parse", commits[0])
			if cl.RemovalCommit != full || cl.Project != "alpha" {
				t.Fatalf("removal commit %s project %s, want %s", cl.RemovalCommit, cl.Project, full)
			}
			if len(cl.Sessions) != 1 || cl.Sessions[0].SessionID != "s1" {
				t.Fatalf("lost sessions = %+v", cl.Sessions)
			}
			wantPaths := victimFiles(standardVictims[:2])
			if got := sortedCopy(cl.Removed); strings.Join(got, ",") != strings.Join(wantPaths, ",") {
				t.Fatalf("paths = %v, want %v", got, wantPaths)
			}
			for _, want := range append([]string{"checkout " + full + "^ --", "commit -m"}, wantPaths...) {
				if !strings.Contains(cl.RecoveryScript, want) {
					t.Fatalf("recovery command lacks %q:\n%s", want, cl.RecoveryScript)
				}
			}
			// beta is reported not attempted and its victims are still on disk.
			if !e.exists("Projects/beta/transcripts/2026-12-10-b1.manifest.json") {
				t.Fatal("a later project must not be attempted after coverage was lost")
			}
			// The recovery command, run as printed, restores the bytes and commits them.
			out, err := exec.Command("sh", "-c", cl.RecoveryScript).CombinedOutput()
			if err != nil {
				t.Fatalf("recovery command: %v\n%s", err, out)
			}
			for rel, b := range wantBack {
				if readFile(t, e.abs(rel)) != b {
					t.Fatalf("%s was not restored byte-identically", rel)
				}
			}
			if st := git(t, e.root, "status", "--porcelain", "--", "Projects/alpha/transcripts/2026-12-10-s1.manifest.json"); st != "" {
				t.Fatalf("restored path is dirty: %s", st)
			}
		})
	}
}

// A benign interleave: a capture that is a proven SUPERSET keeps coverage, and
// the run finishes normally.
func TestSupersetCaptureInTheWindowKeepsCoverage(t *testing.T) {
	e := standard(t)
	o := e.opts(true)
	o.Hooks = &Hooks{AfterRecheck: func(p string) {
		if p == "alpha" {
			compact(t, e, "alpha", "s1", recs(130)) // grows recs(100)
		}
	}}
	r := e.run(o)
	if r.Status != StatusOK || r.CoverageLost != nil {
		t.Fatalf("status %s lost %+v", r.Status, r.CoverageLost)
	}
	if len(r.Commits) != 2 {
		t.Fatalf("commits = %v", r.Commits)
	}
}

const vaultfsPath = "github.com/suykerbuyk/vibe-palace/internal/vaultfs"

// forbiddenCalls are removal-capable primitives keyed by IMPORT PATH, so an alias
// (`fs "os"`) cannot hide one.
var forbiddenCalls = map[string]map[string]bool{
	"os":        {"Remove": true, "RemoveAll": true, "Rename": true, "Truncate": true},
	"syscall":   {"Unlink": true, "Unlinkat": true, "Rmdir": true, "Rename": true},
	"os/exec":   {"Command": true, "CommandContext": true},
	vaultfsPath: {"Delete": true, "Move": true, "RemoveNoLock": true, "RenameNoLock": true, "Write": true, "Edit": true},
}

// censusViolations resolves the file's import table (aliases and dot imports) and
// reports every call of a forbidden primitive outside allowed (qualified
// "importpath.Name" -> the one function that may call it).
func censusViolations(fset *token.FileSet, f *ast.File, allowed map[string]string) []string {
	var out []string
	local := map[string]string{} // local name -> import path
	for _, imp := range f.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		switch name {
		case "_":
			continue
		case ".":
			if forbiddenCalls[path] != nil {
				out = append(out, fmt.Sprintf("%s: dot-imports %s, which hides its removal calls", fset.Position(imp.Pos()), path))
			}
			continue
		}
		local[name] = path
	}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			path, ok := local[id.Name]
			if !ok || !forbiddenCalls[path][sel.Sel.Name] {
				return true
			}
			if allowed[path+"."+sel.Sel.Name] != fn.Name.Name {
				out = append(out, fmt.Sprintf("%s: %s uses %s.%s; the only removal site is removeVictimFile", fset.Position(sel.Pos()), fn.Name.Name, path, sel.Sel.Name))
			}
			return true
		})
	}
	return out
}

// The census must catch what it claims to: an aliased or dot-imported removal.
func TestRemovalCensusSelfTest(t *testing.T) {
	cases := map[string]string{
		"aliased os.Remove":      "package x\nimport fs \"os\"\nfunc f(p string) { _ = fs.Remove(p) }\n",
		"aliased RemoveAll":      "package x\nimport o \"os\"\nfunc f(p string) { _ = o.RemoveAll(p) }\n",
		"dot-imported os":        "package x\nimport . \"os\"\nfunc f(p string) { _ = Remove(p) }\n",
		"aliased vaultfs.Delete": "package x\nimport v \"" + vaultfsPath + "\"\nfunc f() { v.Delete(\"r\", \"p\", \"s\") }\n",
		"aliased exec":           "package x\nimport e \"os/exec\"\nfunc f() { _ = e.Command(\"rm\") }\n",
		"aliased syscall":        "package x\nimport sc \"syscall\"\nfunc f(p string) { _ = sc.Unlink(p) }\n",
	}
	for name, src := range cases {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "x.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := censusViolations(fset, f, map[string]string{}); len(got) == 0 {
			t.Errorf("%s: the census did not flag it", name)
		}
	}
	// And the sanctioned site is accepted, aliased or not.
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "x.go", "package x\nimport v \""+vaultfsPath+"\"\nfunc removeVictimFile() { v.Delete(\"r\", \"p\", \"s\") }\n", 0)
	if got := censusViolations(fset, f, map[string]string{vaultfsPath + ".Delete": "removeVictimFile"}); len(got) != 0 {
		t.Errorf("the allowed site was flagged: %v", got)
	}
}

// The census: every deletion routes through the one guarded helper, and no other
// removal primitive appears in the package's code or the vault-side helpers.
func TestRemovalCensus(t *testing.T) {
	fset := token.NewFileSet()
	check := func(path string, allowed map[string]string) {
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range censusViolations(fset, f, allowed) {
			t.Error(v)
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		check(f, map[string]string{vaultfsPath + ".Delete": "removeVictimFile"})
		checked++
	}
	if checked < 3 {
		t.Fatalf("census saw %d files", checked)
	}
	// The vault-side helpers: no removal, and git is only ever asked read-only
	// questions or to restore.
	support := filepath.Join("..", "..", "storage", "dedupe_support.go")
	check(support, map[string]string{"os/exec.Command": "gitRawZ"})
	src, err := os.ReadFile(support)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`"rm"`, `"clean"`, `"reset"`, `"gc"`, `"prune"`, `"update-ref"`, `"branch"`, `"stash"`} {
		if strings.Contains(string(src), bad) {
			t.Errorf("dedupe_support.go passes %s to git", bad)
		}
	}
	// And exactly one vaultfs.Delete exists in the package.
	count := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		count += strings.Count(string(b), "vaultfs.Delete(")
	}
	if count != 1 {
		t.Errorf("vaultfs.Delete( appears %d times, want exactly 1", count)
	}
	// No nested locking primitive in the new code.
	for _, f := range append(append([]string(nil), files...), support) {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, bad := range []string{"AcquirePair", "AcquireHeld"} {
			if strings.Contains(string(b), bad+"(") {
				t.Errorf("%s calls %s: ADR-003 forbids a new nested lock", f, bad)
			}
		}
	}
}

// The blob is removed before its manifest: a crash between the two leaves a
// manifest without a blob (a state capture and the audit already handle), never an
// orphan blob.
func TestBlobIsRemovedBeforeItsManifest(t *testing.T) {
	e := standard(t)
	var order []string
	o := e.opts(true)
	o.Hooks = &Hooks{BeforeDelete: func(rel string) { order = append(order, rel) }}
	if r := e.run(o); r.Status != StatusOK {
		t.Fatalf("%s %s", r.Status, r.Error)
	}
	if len(order) == 0 || len(order)%2 != 0 {
		t.Fatalf("order = %v", order)
	}
	for i := 0; i < len(order); i += 2 {
		if !strings.HasSuffix(order[i], ".jsonl.zst") || !strings.HasSuffix(order[i+1], ".manifest.json") ||
			strings.TrimSuffix(order[i], ".jsonl.zst") != strings.TrimSuffix(order[i+1], ".manifest.json") {
			t.Fatalf("pair %d out of order: %s then %s", i/2, order[i], order[i+1])
		}
	}
}

// Fix2 (1): the rollback of a survivor's back-link must never roll back a capture
// that rewrote the survivor manifest after our write. The stamp it compares with
// is taken under the same manifest lock as the write; a capture lands in the gap
// right after that write, and a forced pre-commit failure follows.
func TestRollbackNeverRollsBackACaptureAfterTheBackLinkWrite(t *testing.T) {
	e := newEnv(t, "alpha", "beta")
	v := e.put(arch{project: "alpha", day: "2026-12-10", session: "x1", at: "2026-12-10T10:00:00Z", content: recs(30)})
	surv := e.put(arch{project: "alpha", day: "2026-12-11", session: "x1", at: "2026-12-11T10:00:00Z", content: recs(90)})
	note, err := e.v.WriteSessionRef("beta", storage.SessionMeta{Date: "2026-12-10", Title: "n", Tag: "implementation"}, "body\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := archive.LinkSessionNote(e.root, e.abs(v), note.NotePath); err != nil {
		t.Fatal(err)
	}
	e.commit("link")
	base := git(t, e.root, "rev-parse", "HEAD")

	var afterCapture string
	o := e.opts(true)
	o.Hooks = &Hooks{
		AfterBackLink: func(string) {
			// A compaction capture replaces the survivor (growing it: still covers).
			compact(t, e, "alpha", "x1", recs(130))
			afterCapture = readFile(t, e.abs(surv))
		},
		AfterDelete: func(int) error { return errors.New("forced pre-commit failure") },
	}
	r := e.run(o)
	if r.Status != StatusFailed {
		t.Fatalf("status %s (%s)", r.Status, r.Error)
	}
	if afterCapture == "" {
		t.Fatal("the seam never fired")
	}
	if git(t, e.root, "rev-parse", "HEAD") != base {
		t.Fatal("a failed run committed")
	}
	if got := readFile(t, e.abs(surv)); got != afterCapture {
		t.Fatalf("the capture's write to the survivor manifest was rolled back from HEAD:\nwant %s\n got %s", afterCapture, got)
	}
}

// Fix2 (3): ONE note naming victims in TWO projects is never relinked into two
// commits: its second mention is ambiguous, so the victims are kept (fail-closed).
func TestOneNoteMentioningVictimsInTwoProjectsIsKept(t *testing.T) {
	e := newEnv(t, "alpha", "beta")
	va := e.put(arch{project: "alpha", day: "2026-12-10", session: "a1", at: "2026-12-10T10:00:00Z", content: recs(10)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "a1", at: "2026-12-11T10:00:00Z", content: recs(30)})
	vb := e.put(arch{project: "beta", day: "2026-12-10", session: "b1", at: "2026-12-10T10:00:00Z", content: recs(10)})
	e.put(arch{project: "beta", day: "2026-12-11", session: "b1", at: "2026-12-11T10:00:00Z", content: recs(30)})
	ref, err := e.v.WriteSessionRef("alpha", storage.SessionMeta{Date: "2026-12-10", Title: "both", Tag: "implementation"}, "body\n")
	if err != nil {
		t.Fatal(err)
	}
	meta, body, _ := e.v.ReadSession("alpha", ref.Date, ref.Fingerprint, ref.Iteration)
	meta.Archive = va
	if _, err := e.v.RewriteSession("alpha", ref.Date, ref.Fingerprint, ref.Iteration, meta, body); err != nil {
		t.Fatal(err)
	}
	// The same note ALSO names beta's victim, in a field that is not `archive:`.
	b := readFile(t, e.abs(ref.NotePath))
	e.write(ref.NotePath, strings.Replace(b, "---\n", "---\nsee_also: "+vb+"\n", 1))
	e.commit("one note, two projects")
	r := e.run(e.opts(true))
	if r.Status != StatusOK {
		t.Fatalf("%s %s %s", r.Status, r.Refusal, r.Error)
	}
	// The note is assigned to exactly ONE commit: alpha's (its exact archive: value).
	// Beta's victim, which the same note mentions in another field, is kept.
	if len(r.Commits) != 1 {
		t.Fatalf("commits = %v, want only alpha's", r.Commits)
	}
	if files := git(t, e.root, "show", "--name-only", "--format=", r.Commits[0]); strings.Contains(files, "Projects/beta/") {
		t.Fatalf("the single commit touches beta:\n%s", files)
	}
	if got := findSession(t, r, "beta", "b1").Victims[0]; got.Skip != SkipAmbiguousReference || got.Removed {
		t.Fatalf("beta victim = %+v, want kept as ambiguous", got)
	}
	for _, ext := range []string{".manifest.json", ".jsonl.zst"} {
		if !e.exists(strings.TrimSuffix(vb, ".manifest.json") + ext) {
			t.Fatalf("beta's victim %s was removed", ext)
		}
	}
	if out := git(t, e.root, "status", "--porcelain"); out != "" {
		t.Fatalf("dirty:\n%s", out)
	}
}

func findSessionAny(r *Report, project string) []SessionReport {
	for _, p := range r.Projects {
		if p.Project == project {
			return p.Sessions
		}
	}
	return nil
}

// Fix3: a wrong edit in HEAD AND lost coverage in the SAME run. Every SHA reported
// is the REMOVAL commit's, so the recovery command, executed as printed, restores
// the victims; with a SHA read after the later commit it would restore from the
// wrong parent.
func TestWrongEditAndCoverageLostReportTheRemovalCommit(t *testing.T) {
	e := newEnv(t, "alpha", "beta")
	vx := e.put(arch{project: "alpha", day: "2026-12-10", session: "x1", at: "2026-12-10T10:00:00Z", content: recs(30)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "x1", at: "2026-12-11T10:00:00Z", content: recs(90)})
	e.put(arch{project: "alpha", day: "2026-12-10", session: "y1", at: "2026-12-10T10:00:00Z", content: recs(10)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "y1", at: "2026-12-11T10:00:00Z", content: recs(40)})
	note, err := e.v.WriteSessionRef("beta", storage.SessionMeta{Date: "2026-12-10", Title: "n", Tag: "implementation"}, "body\n")
	if err != nil {
		t.Fatal(err)
	}
	meta, body, _ := e.v.ReadSession("beta", note.Date, note.Fingerprint, note.Iteration)
	meta.Archive = vx
	if _, err := e.v.RewriteSession("beta", note.Date, note.Fingerprint, note.Iteration, meta, body); err != nil {
		t.Fatal(err)
	}
	e.commit("note naming x1's victim")
	wantBack := map[string]string{}
	for _, ext := range []string{".manifest.json", ".jsonl.zst"} {
		for _, d := range []string{"2026-12-10-x1", "2026-12-10-y1"} {
			rel := "Projects/alpha/transcripts/" + d + ext
			wantBack[rel] = readFile(t, e.abs(rel))
		}
	}

	// A writer outside vp lands a later commit on top of the removal commit, in the
	// window between the commit and the helper's verification.
	restore := storage.SetCommitEditsAfterCommitHookForTest(func() {
		e.write(note.NotePath, readFile(t, e.abs(note.NotePath))+"\ntampered\n")
		git(t, e.root, "add", note.NotePath)
		git(t, e.root, "commit", "-q", "-m", "tamper")
	})
	defer restore()
	o := e.opts(true)
	o.Hooks = &Hooks{AfterRecheck: func(p string) {
		if p == "alpha" {
			compact(t, e, "alpha", "y1", []byte("{\"codex_record\":\"a compacted rewrite\"}\n"))
		}
	}}
	r := e.run(o)
	if r.Status != StatusCoverageLost || r.CoverageLost == nil {
		t.Fatalf("status %s error %q", r.Status, r.Error)
	}
	removal := git(t, e.root, "rev-parse", "HEAD~1")
	if git(t, e.root, "log", "-1", "--format=%s", "HEAD") != "tamper" {
		t.Fatal("the tamper commit is not on top")
	}
	if r.CoverageLost.RemovalCommit != removal || len(r.Commits) != 1 || r.Commits[0] != removal {
		t.Fatalf("reported %s / %v, the removal commit is %s", r.CoverageLost.RemovalCommit, r.Commits, removal)
	}
	out, err := exec.Command("sh", "-c", r.CoverageLost.RecoveryScript).CombinedOutput()
	if err != nil {
		t.Fatalf("recovery command: %v\n%s", err, out)
	}
	// y1's victims (the lost session) are back, byte-identical.
	for rel, b := range wantBack {
		if strings.Contains(rel, "y1") && readFile(t, e.abs(rel)) != b {
			t.Fatalf("%s was not restored", rel)
		}
	}
}
