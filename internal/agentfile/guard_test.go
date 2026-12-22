// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package agentfile

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func put(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// teamRepo is a repo whose team tracks CLAUDE.md, AGENTS.md-less, and
// .github/copilot-instructions.md; AGENTS.md and .cursorrules are host-local.
func teamRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	put(t, root, "CLAUDE.md", "# team claude\n")
	put(t, root, ".github/copilot-instructions.md", "# team copilot\n")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-q", "-m", "team")
	put(t, root, "AGENTS.md", "# mine\n")
	return root
}

// snapshot is every file under root (except .git) with its bytes, so "wrote
// nothing" covers new files and temp droppings as well as edits.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			if d.Type()&os.ModeSymlink != 0 {
				out[rel] = "-> link"
				return nil
			}
			b, _ := os.ReadFile(p)
			out[rel] = string(b)
		}
		return nil
	})
	return out
}

func same(t *testing.T, before, after map[string]string, what string) {
	t.Helper()
	var diffs []string
	for k, v := range after {
		if b, ok := before[k]; !ok {
			diffs = append(diffs, "created "+k)
		} else if b != v {
			diffs = append(diffs, "modified "+k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			diffs = append(diffs, "removed "+k)
		}
	}
	sort.Strings(diffs)
	if len(diffs) > 0 {
		t.Errorf("%s changed the tree: %v", what, diffs)
	}
}

// TestPathOnlyCallersCannotWriteATrackedFile is the no-bypass proof: every way a
// caller can name a tracked file through the public API writes nothing.
func TestPathOnlyCallersCannotWriteATrackedFile(t *testing.T) {
	root := teamRepo(t)
	if err := os.Symlink("CLAUDE.md", filepath.Join(root, "ALIAS.md")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	claude := filepath.Join(root, "CLAUDE.md")
	copilot := filepath.Join(root, ".github", "copilot-instructions.md")
	alias := filepath.Join(root, "ALIAS.md")

	targets := map[string]Target{
		"path only":             {Path: claude},
		"canonical + display":   {Path: claude, DisplayName: "CLAUDE.md"},
		"relative path":         {Path: "CLAUDE.md"},
		"display name only":     {DisplayName: "CLAUDE.md"},
		"symlink alias path":    {Path: alias},
		"copilot instructions":  {Path: copilot, DisplayName: ".github/copilot-instructions.md"},
		"alias names the file":  {Path: "ALIAS.md", Aliases: []string{"CLAUDE.md"}},
		"unclean path":          {Path: filepath.Join(root, ".github", "..", "CLAUDE.md")},
		"copilot relative only": {Path: ".github/copilot-instructions.md"},
	}
	for name, tg := range targets {
		t.Run("Wire/"+name, func(t *testing.T) {
			before := snapshot(t, root)
			res, err := Wire(root, tg)
			if err != nil {
				// "display name only" points Path at a file that does not exist;
				// the guard must have answered before any read.
				t.Fatalf("Wire: %v", err)
			}
			if res.Kind != SkippedTracked {
				t.Errorf("Kind = %v, want SkippedTracked", res.Kind)
			}
			same(t, before, snapshot(t, root), "Wire")
		})
		t.Run("WireAll/"+name, func(t *testing.T) {
			before := snapshot(t, root)
			outs, _, err := WireAll(root, WithTargets(tg))
			if err != nil {
				t.Fatalf("WireAll: %v", err)
			}
			if len(outs) != 1 || outs[0].Err != nil || outs[0].Result.Kind != SkippedTracked {
				t.Fatalf("outcomes = %+v, want one SkippedTracked", outs)
			}
			same(t, before, snapshot(t, root), "WireAll(WithTargets)")
		})
	}
	t.Run("EnsureManaged", func(t *testing.T) {
		for _, p := range []string{claude, "CLAUDE.md", copilot, alias} {
			before := snapshot(t, root)
			res, err := EnsureManaged(root, p, "CLAUDE.md")
			if err != nil || res.Kind != SkippedTracked {
				t.Fatalf("EnsureManaged(%q) = %+v, %v; want SkippedTracked", p, res, err)
			}
			same(t, before, snapshot(t, root), "EnsureManaged "+p)
		}
	})
	t.Run("EnsureExists", func(t *testing.T) {
		before := snapshot(t, root)
		created, tracked, err := EnsureExists(root, "CLAUDE.md")
		if err != nil || created || !tracked {
			t.Fatalf("EnsureExists = created %v tracked %v err %v", created, tracked, err)
		}
		same(t, before, snapshot(t, root), "EnsureExists")
	})
}

func TestHostLocalFilesInATeamRepoAreStillWired(t *testing.T) {
	root := teamRepo(t)
	outs, _, err := WireAll(root)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]ResultKind{}
	for _, o := range outs {
		if o.Err != nil {
			t.Fatalf("%s: %v", o.Target.DisplayName, o.Err)
		}
		got[o.Target.DisplayName] = o.Result.Kind
	}
	if got["AGENTS.md"] != Added {
		t.Errorf("untracked AGENTS.md: %v, want Added", got["AGENTS.md"])
	}
	if got["CLAUDE.md"] != SkippedTracked || got[".github/copilot-instructions.md"] != SkippedTracked {
		t.Errorf("tracked files: %v, want SkippedTracked", got)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "CLAUDE.md")); string(b) != "# team claude\n" {
		t.Errorf("tracked CLAUDE.md modified: %q", b)
	}
}

// Tracked but absent from the work tree (sparse checkout): no empty file is
// created by any entry point, and the skip is reported.
func TestTrackedAbsentFileIsNeverCreated(t *testing.T) {
	root := teamRepo(t)
	git(t, root, "add", "AGENTS.md")
	git(t, root, "commit", "-q", "-m", "agents")
	git(t, root, "update-index", "--skip-worktree", "AGENTS.md", "CLAUDE.md")
	for _, f := range []string{"AGENTS.md", "CLAUDE.md"} {
		if err := os.Remove(filepath.Join(root, f)); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshot(t, root)

	if _, tracked, err := EnsureExists(root, "AGENTS.md"); err != nil || !tracked {
		t.Fatalf("EnsureExists: tracked=%v err=%v", tracked, err)
	}
	if res, err := EnsureManaged(root, filepath.Join(root, "AGENTS.md"), "AGENTS.md"); err != nil || res.Kind != SkippedTracked {
		t.Fatalf("EnsureManaged = %+v, %v", res, err)
	}
	outs, skips, err := WireAll(root)
	if err != nil {
		t.Fatalf("WireAll err=%v", err)
	}
	for _, o := range outs { // only the PRESENT tracked copilot file may appear, and skipped
		if o.Target.DisplayName != ".github/copilot-instructions.md" || o.Result.Kind != SkippedTracked {
			t.Fatalf("WireAll outcome %+v: an absent tracked file must produce no wiring", o)
		}
	}
	reported := map[string]bool{}
	for _, s := range skips {
		if strings.Contains(s.Reason, "tracked by git but absent") {
			reported[s.DisplayName] = true
		}
	}
	if !reported["AGENTS.md"] || !reported["CLAUDE.md"] {
		t.Errorf("skip rows = %+v, want both tracked-absent files named", skips)
	}
	same(t, before, snapshot(t, root), "the three entry points")
}

func TestTrackedAbsentCopilotReplacesTheCreateDirHint(t *testing.T) {
	root := teamRepo(t)
	git(t, root, "update-index", "--skip-worktree", ".github/copilot-instructions.md")
	if err := os.RemoveAll(filepath.Join(root, ".github")); err != nil {
		t.Fatal(err)
	}
	_, skips, _ := WireAll(root)
	n := 0
	for _, s := range skips {
		if s.DisplayName == ".github/copilot-instructions.md" {
			n++
			if !strings.Contains(s.Reason, "tracked by git but absent") {
				t.Errorf("copilot skip = %q, want the tracked-absent reason", s.Reason)
			}
		}
	}
	if n != 1 {
		t.Errorf("copilot rows = %d, want exactly 1", n)
	}
}

func TestAnIdentifiedRepoThatCannotAnswerRefusesTheWrite(t *testing.T) {
	root := teamRepo(t)
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, root)
	_, err := Wire(root, Target{Path: filepath.Join(root, "AGENTS.md"), DisplayName: "AGENTS.md"})
	if !errors.Is(err, ErrOwnershipUnknown) {
		t.Fatalf("Wire err = %v, want ErrOwnershipUnknown", err)
	}
	if _, err := EnsureManaged(root, "NEW.md", "NEW.md"); !errors.Is(err, ErrOwnershipUnknown) {
		t.Fatalf("EnsureManaged err = %v, want ErrOwnershipUnknown", err)
	}
	if _, _, err := EnsureExists(root, "NEW2.md"); !errors.Is(err, ErrOwnershipUnknown) {
		t.Fatalf("EnsureExists err = %v, want ErrOwnershipUnknown", err)
	}
	outs, _, err := WireAll(root)
	if err != nil {
		t.Fatalf("WireAll: %v", err)
	}
	for _, o := range outs {
		if !errors.Is(o.Err, ErrOwnershipUnknown) {
			t.Errorf("%s: err = %v, want ErrOwnershipUnknown", o.Target.DisplayName, o.Err)
		}
	}
	same(t, before, snapshot(t, root), "a fail-closed writer")
}

func TestWireWithoutAUsableRootIsAnErrorNotANonRepo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "CLAUDE.md")
	put(t, dir, "CLAUDE.md", "x\n")
	if _, err := Wire("", Target{Path: path}); !errors.Is(err, ErrOwnershipUnknown) {
		t.Errorf("empty root: err = %v, want ErrOwnershipUnknown", err)
	}
	if _, err := Wire(filepath.Join(dir, "missing"), Target{Path: path}); !errors.Is(err, ErrOwnershipUnknown) {
		t.Errorf("missing root: err = %v, want ErrOwnershipUnknown", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "x\n" {
		t.Errorf("file modified: %q", b)
	}
}

// A staged deletion makes the file wireable (index-defined ownership, D8).
func TestStagedDeletionMakesTheFileWireable(t *testing.T) {
	root := teamRepo(t)
	git(t, root, "rm", "--cached", "-q", "CLAUDE.md")
	res, err := Wire(root, Target{Path: filepath.Join(root, "CLAUDE.md"), DisplayName: "CLAUDE.md"})
	if err != nil || res.Kind != Added {
		t.Fatalf("Wire = %+v, %v; want Added", res, err)
	}
}

func TestDetectTrackedIsEmptyOutsideARepo(t *testing.T) {
	skips, err := DetectTracked(t.TempDir())
	if err != nil || len(skips) != 0 {
		t.Fatalf("DetectTracked = %+v, %v; want none", skips, err)
	}
}

// The package must offer no exported writer that skips the ownership check: a
// new exported function fails here until a reviewer places it in the allowlist,
// and the three writers must keep taking the root first.
func TestNoExportedWriterBypassesTheGuard(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, e.Name(), nil, 0)
		if perr != nil {
			t.Fatal(perr)
		}
		files = append(files, f)
	}
	allowed := map[string]bool{
		// readers / pure
		"ExpectedSha": true, "Detect": true, "DetectTracked": true, "ScanBlock": true,
		"FindBlock": true, "IsTracked": true, "WithTargets": true,
		// guarded writers; each takes the project root first
		"Wire": true, "EnsureManaged": true, "EnsureExists": true, "WireAll": true, "EnsureLocalClaude": true,
	}
	rootFirst := map[string]bool{"Wire": true, "EnsureManaged": true, "EnsureExists": true, "WireAll": true, "EnsureLocalClaude": true}
	{
		for _, f := range files {
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || !fn.Name.IsExported() {
					continue
				}
				if !allowed[fn.Name.Name] {
					t.Errorf("exported func %s is not in the reviewed allowlist: a writer must consult ProjectOwnership first", fn.Name.Name)
				}
				if rootFirst[fn.Name.Name] {
					first := fn.Type.Params.List[0]
					id, _ := first.Type.(*ast.Ident)
					if id == nil || id.Name != "string" || len(first.Names) == 0 ||
						!strings.Contains(strings.ToLower(first.Names[0].Name), "root") {
						t.Errorf("%s must take the project root as its first parameter", fn.Name.Name)
					}
				}
			}
		}
	}
}

// Blocker 1: a relative target resolves against root, never the process cwd. The
// lookup and the write must address the SAME file.
func TestRelativeTargetWritesUnderRootNotCwd(t *testing.T) {
	root := teamRepo(t)
	elsewhere := t.TempDir()
	put(t, elsewhere, "AGENTS.md", "# cwd file, not ours\n")
	t.Chdir(elsewhere)

	for name, call := range map[string]func() error{
		"Wire": func() error {
			_, err := Wire(root, Target{Path: "AGENTS.md", DisplayName: "AGENTS.md"})
			return err
		},
		"WireAll": func() error {
			outs, _, err := WireAll(root, WithTargets(Target{Path: "AGENTS.md"}))
			if err == nil && len(outs) == 1 {
				err = outs[0].Err
			}
			return err
		},
		"EnsureManaged": func() error { _, err := EnsureManaged(root, "AGENTS.md", "AGENTS.md"); return err },
	} {
		put(t, root, "AGENTS.md", "# mine\n") // reset the repo's host-local file
		if err := call(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if b, _ := os.ReadFile(filepath.Join(elsewhere, "AGENTS.md")); string(b) != "# cwd file, not ours\n" {
			t.Errorf("%s wrote the cwd file: %q", name, b)
		}
		if b, _ := os.ReadFile(filepath.Join(root, "AGENTS.md")); !strings.Contains(string(b), "vibe-palace:begin") {
			t.Errorf("%s did not wire the file under root: %q", name, b)
		}
	}
	// EnsureExists creates under root too.
	created, _, err := EnsureExists(root, "NEWFILE.md")
	if err != nil || !created {
		t.Fatalf("EnsureExists: %v %v", created, err)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "NEWFILE.md")); !os.IsNotExist(err) {
		t.Error("EnsureExists created the file in the cwd")
	}
	if _, err := os.Stat(filepath.Join(root, "NEWFILE.md")); err != nil {
		t.Errorf("EnsureExists did not create under root: %v", err)
	}
}

// Blocker 2: a target not under the resolved root is refused, nothing touched.
// Symlinks out are refused too: vp does not write through a link out of the
// project it is initialising (the file belongs to whoever owns that place).
func TestOutsideRootTargetsAreRefused(t *testing.T) {
	root := teamRepo(t)
	outsideDir := t.TempDir()
	put(t, outsideDir, "ext.md", "# external\n")
	if err := os.Symlink(filepath.Join(outsideDir, "ext.md"), filepath.Join(root, "LINKOUT.md")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "dirlink")); err != nil {
		t.Fatal(err)
	}
	cases := map[string]Target{
		"absolute outside": {Path: filepath.Join(outsideDir, "ext.md")},
		"dotdot escape":    {Path: "../" + filepath.Base(outsideDir) + "/ext.md"},
		"symlink out":      {Path: "LINKOUT.md"},
		"via linked dir":   {Path: "dirlink/ext.md"},
		"absent via link":  {Path: "dirlink/new.md"},
		"display escapes":  {Path: "AGENTS.md", DisplayName: "../x.md"},
	}
	for name, tg := range cases {
		before, outBefore := snapshot(t, root), snapshot(t, outsideDir)
		if _, err := Wire(root, tg); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("Wire/%s: err = %v, want ErrOutsideRoot", name, err)
		}
		outs, _, err := WireAll(root, WithTargets(tg))
		if err != nil || len(outs) != 1 || !errors.Is(outs[0].Err, ErrOutsideRoot) {
			t.Errorf("WireAll/%s: %+v %v, want an ErrOutsideRoot outcome", name, outs, err)
		}
		if name != "display escapes" { // a display name is a label for these two
			if _, err := EnsureManaged(root, tg.Path, "x.md"); !errors.Is(err, ErrOutsideRoot) {
				t.Errorf("EnsureManaged/%s: err = %v, want ErrOutsideRoot", name, err)
			}
			if _, _, err := EnsureExists(root, tg.Path); !errors.Is(err, ErrOutsideRoot) {
				t.Errorf("EnsureExists/%s: err = %v, want ErrOutsideRoot", name, err)
			}
		}
		same(t, before, snapshot(t, root), "outside-root "+name+" (root)")
		same(t, outBefore, snapshot(t, outsideDir), "outside-root "+name+" (outside)")
	}
}

// A symlink that stays inside the project is fine: the file it names is written,
// and the link survives.
func TestInRootSymlinkWritesItsTargetAndKeepsTheLink(t *testing.T) {
	root := teamRepo(t)
	if err := os.Symlink("AGENTS.md", filepath.Join(root, "LOCALALIAS.md")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if _, err := Wire(root, Target{Path: "LOCALALIAS.md"}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(root, "LOCALALIAS.md")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("link replaced by a file: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "AGENTS.md")); !strings.Contains(string(b), "vibe-palace:begin") {
		t.Errorf("target not wired: %q", b)
	}
}

// A dangling symlink is never followed: whatever its text names, inside or
// outside the project, the target is refused and nothing is created through it.
func TestDanglingSymlinksAreRefusedAndNeverCreatedThrough(t *testing.T) {
	root := teamRepo(t)
	outsideDir := t.TempDir()
	ghostOutside := filepath.Join(outsideDir, "ghost.md")
	mk := func(name, dest string) {
		if err := os.Symlink(dest, filepath.Join(root, name)); err != nil {
			t.Skipf("symlink: %v", err)
		}
	}
	mk("DANGLE_OUT.md", ghostOutside)
	mk("DANGLE_IN.md", "no-such-file-yet.md") // inside the project, still absent
	mk("danglingdir", filepath.Join(outsideDir, "nodir"))
	for _, rel := range []string{"DANGLE_OUT.md", "DANGLE_IN.md", "danglingdir/AGENTS.md", "danglingdir/deep/AGENTS.md"} {
		before, outBefore := snapshot(t, root), snapshot(t, outsideDir)
		if _, _, err := EnsureExists(root, rel); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("EnsureExists(%s): err = %v, want ErrOutsideRoot", rel, err)
		}
		if _, err := EnsureManaged(root, rel, "AGENTS.md"); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("EnsureManaged(%s): err = %v, want ErrOutsideRoot", rel, err)
		}
		if _, err := Wire(root, Target{Path: rel}); !errors.Is(err, ErrOutsideRoot) {
			t.Errorf("Wire(%s): err = %v, want ErrOutsideRoot", rel, err)
		}
		same(t, before, snapshot(t, root), "dangling "+rel+" (root)")
		same(t, outBefore, snapshot(t, outsideDir), "dangling "+rel+" (outside)")
	}
	if _, err := os.Lstat(ghostOutside); !os.IsNotExist(err) {
		t.Errorf("a file was created through the dangling link: %v", err)
	}
}

// The create itself must not follow a final-component link, even one swapped in
// after the containment check (simulated by calling the creator directly).
func TestCreateExclusiveDoesNotFollowALink(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(t.TempDir(), "victim.md")
	link := filepath.Join(dir, "AGENTS.md")
	if err := os.Symlink(dest, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if _, err := createExclusive(dir, link); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("err = %v, want ErrOutsideRoot", err)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Errorf("the link was followed and %s created: %v", dest, err)
	}
	// A plain file that already exists is left alone, not an error.
	plain := filepath.Join(dir, "PLAIN.md")
	if err := os.WriteFile(plain, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if created, err := createExclusive(dir, plain); created || err != nil {
		t.Errorf("existing file: created=%v err=%v", created, err)
	}
	if b, _ := os.ReadFile(plain); string(b) != "keep" {
		t.Errorf("existing file changed: %q", b)
	}
}

// codex's repro: a safe existing in-project link (LOCAL.md -> AGENTS.md, target
// present) is an existing file: no create, link kept, target wired.
func TestExistingInRootLinkIsWiredByEnsureExistsAndEnsureManaged(t *testing.T) {
	for _, name := range []string{"EnsureExists", "EnsureManaged"} {
		root := teamRepo(t) // host-local AGENTS.md present
		if err := os.Symlink("AGENTS.md", filepath.Join(root, "LOCAL.md")); err != nil {
			t.Skipf("symlink: %v", err)
		}
		var err error
		switch name {
		case "EnsureExists":
			var created, tracked bool
			created, tracked, err = EnsureExists(root, "LOCAL.md")
			if created || tracked {
				t.Errorf("%s: created=%v tracked=%v, want neither", name, created, tracked)
			}
		default:
			var res Result
			res, err = EnsureManaged(root, "LOCAL.md", "LOCAL.md")
			if err == nil && res.Kind != Added {
				t.Errorf("%s: Kind = %v, want Added", name, res.Kind)
			}
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if fi, lerr := os.Lstat(filepath.Join(root, "LOCAL.md")); lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s: link was replaced: %v", name, lerr)
		}
		b, _ := os.ReadFile(filepath.Join(root, "AGENTS.md"))
		if wired := strings.Contains(string(b), "vibe-palace:begin"); wired != (name == "EnsureManaged") {
			t.Errorf("%s: target wired = %v", name, wired)
		}
	}
	// A swapped-in link that leads outside is still refused by the creator.
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "o.md")
	_ = os.WriteFile(outside, []byte("x"), 0o644)
	if err := os.Symlink(outside, filepath.Join(dir, "S.md")); err != nil {
		t.Skip(err)
	}
	if _, err := createExclusive(dir, filepath.Join(dir, "S.md")); !errors.Is(err, ErrOutsideRoot) {
		t.Errorf("outside link: err = %v, want ErrOutsideRoot", err)
	}
}

func exec_(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return string(out), err
}
