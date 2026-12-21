// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package worktree

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// excludePath is the shared info/exclude of a fixture repo.
func excludePath(root string) string { return filepath.Join(root, ".git", "info", "exclude") }

// readExclude returns the exclude file's bytes, or nil when it does not exist.
func readExclude(t *testing.T, root string) []byte {
	t.Helper()
	b, err := os.ReadFile(excludePath(root))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	return b
}

// countLine counts exact-line occurrences of line in data.
func countLine(data []byte, line string) int {
	n := 0
	for _, l := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(l) == line {
			n++
		}
	}
	return n
}

// seedExclude writes the exclude file with content and mode.
func seedExclude(t *testing.T, root, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(excludePath(root)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(excludePath(root), []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(excludePath(root), mode); err != nil {
		t.Fatal(err)
	}
}

// removeDefaultExclude strips git's template info/exclude so a test controls it.
func removeDefaultExclude(t *testing.T, root string) {
	t.Helper()
	_ = os.Remove(excludePath(root))
}

// TestCreateGuaranteesVPIgnored: a project with NO .vp/ rule anywhere (no tracked
// .gitignore line, nothing in the exclude) stays clean after a create, because
// create adds the line to the shared info/exclude itself; a second create under
// a DIFFERENT name finds it already ignored and adds nothing.
func TestCreateGuaranteesVPIgnored(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	m := New(root)

	if _, err := m.Create("first", ""); err != nil {
		t.Fatalf("Create first: %v", err)
	}
	if st := runGitT(t, root, "status", "--porcelain"); st != "" {
		t.Errorf("project dirty after a create in a repo with no .vp/ rule: %q", st)
	}
	if n := countLine(readExclude(t, root), "/.vp/"); n != 1 {
		t.Fatalf("exclude holds %d /.vp/ lines after one create, want 1:\n%s", n, readExclude(t, root))
	}

	if _, err := m.Create("second", ""); err != nil {
		t.Fatalf("Create second: %v", err)
	}
	if n := countLine(readExclude(t, root), "/.vp/"); n != 1 {
		t.Errorf("exclude holds %d /.vp/ lines after two creates, want 1", n)
	}
	if st := runGitT(t, root, "status", "--porcelain"); st != "" {
		t.Errorf("project dirty after the second create: %q", st)
	}
}

// TestEnsureVPIgnoredWritesNothingWhenAlreadyIgnored: a tracked rule already
// covers .vp/, so the exclude file is not touched at all.
func TestEnsureVPIgnoredWritesNothingWhenAlreadyIgnored(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("/.vp/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitT(t, root, "add", ".gitignore")
	runGitT(t, root, "commit", "-m", "ignore")

	g, err := EnsureVPIgnored(root)
	if err != nil {
		t.Fatal(err)
	}
	if g.Added() {
		t.Error("guard reports it added a line although a tracked rule already ignores .vp/")
	}
	if err := g.Commit(); err != nil {
		t.Fatal(err)
	}
	if b := readExclude(t, root); b != nil {
		t.Errorf("exclude was created although nothing was needed: %q", b)
	}
}

// TestCreateRefusalLeavesExcludeUntouched: every refusal that can be decided up
// front (name taken, branch taken, unknown base) happens before the shared
// exclude is touched.
func TestCreateRefusalLeavesExcludeUntouched(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	m := New(root)

	runGitT(t, root, "branch", "taken")
	// A directory (an orphan) already at the legacy path blocks a same-name create.
	if err := os.MkdirAll(filepath.Join(Layout{Root: root}.LegacyWt(), "orphan"), 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		do   func() error
	}{
		{"branch exists", func() error { _, err := m.Create("taken", ""); return err }},
		{"legacy dir exists", func() error { _, err := m.Create("orphan", ""); return err }},
		{"unknown base", func() error { _, err := m.Create("fresh", "no-such-base"); return err }},
	}
	for _, c := range cases {
		if err := c.do(); err == nil {
			t.Errorf("%s: create succeeded, want a refusal", c.name)
		}
	}
	if b := readExclude(t, root); b != nil {
		t.Errorf("a refused create changed the shared exclude: %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, ".vp")); err == nil {
		t.Error("a refused create left a .vp directory behind")
	}
}

// TestCreateFailureAfterAppendRestoresExclude: `git worktree add` fails AFTER the
// ensure appended the line. The shared exclude must come back byte-identical, with
// its mode, whether or not it ended in a newline, and an absent file stays absent.
func TestCreateFailureAfterAppendRestoresExclude(t *testing.T) {
	cases := []struct {
		name    string
		content string // "" with absent=true means no file
		absent  bool
		mode    os.FileMode
	}{
		{"absent file", "", true, 0},
		{"newline terminated", "# mine\n*.swp\n", false, 0o600},
		{"no trailing newline", "# mine\n*.swp", false, 0o640},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isolateGit(t)
			root := initRepo(t)
			removeDefaultExclude(t, root)
			if !c.absent {
				seedExclude(t, root, c.content, c.mode)
			}

			orig := runGit
			t.Cleanup(func() { runGit = orig })
			runGit = func(dir string, args ...string) (string, error) {
				if len(args) >= 2 && args[0] == "worktree" && args[1] == "add" {
					// The line is already in the exclude here: prove it, then fail.
					if countLine(readExclude(t, root), "/.vp/") != 1 {
						t.Errorf("the ensure had not appended before worktree add ran")
					}
					return "", errors.New("injected: worktree add failed")
				}
				return orig(dir, args...)
			}

			if _, err := New(root).Create("doomed", ""); err == nil {
				t.Fatal("create succeeded although worktree add failed")
			}
			runGit = orig

			got := readExclude(t, root)
			if c.absent {
				if got != nil {
					t.Errorf("exclude should be absent again, found %q", got)
				}
			} else {
				if string(got) != c.content {
					t.Errorf("exclude not restored byte for byte:\n got %q\nwant %q", got, c.content)
				}
				fi, err := os.Stat(excludePath(root))
				if err != nil {
					t.Fatal(err)
				}
				if fi.Mode().Perm() != c.mode {
					t.Errorf("exclude mode = %v, want %v", fi.Mode().Perm(), c.mode)
				}
			}
			if _, err := os.Stat(filepath.Join(root, ".vp")); err == nil {
				t.Error("failed create left a .vp directory behind")
			}
		})
	}
}

// TestEnsureRollbackKeepsLinesAddedMeanwhile: an operator edits the exclude
// between our append and our rollback (they do not take our lock). Rollback
// removes exactly what we added and nothing they wrote.
func TestEnsureRollbackKeepsLinesAddedMeanwhile(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	seedExclude(t, root, "# mine\n", 0o644)

	g, err := EnsureVPIgnored(root)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(excludePath(root), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("later-operator-line\n")
	_ = f.Close()

	if err := g.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got, want := string(readExclude(t, root)), "# mine\nlater-operator-line\n"; got != want {
		t.Errorf("after rollback exclude = %q, want %q", got, want)
	}
}

// TestCreateIgnoresVPEvenWhenOnlyAChildIsIgnored: a project rule that ignores only
// some child of .vp/ (here the very name an implementation might probe) leaves
// .vp/ itself visible in git status. create must not take that as "ignored".
func TestCreateIgnoresVPEvenWhenOnlyAChildIsIgnored(t *testing.T) {
	for _, rule := range []string{"/.vp/.ignore-probe\n", "/.vp/tmp/\n", "/.vp/wt/other/\n"} {
		t.Run(strings.TrimSpace(rule), func(t *testing.T) {
			isolateGit(t)
			root := initRepo(t)
			removeDefaultExclude(t, root)
			if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(rule), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitT(t, root, "add", ".gitignore")
			runGitT(t, root, "commit", "-m", "child-only rule")

			if _, err := New(root).Create("unit", ""); err != nil {
				t.Fatalf("Create: %v", err)
			}
			if st := runGitT(t, root, "status", "--porcelain"); st != "" {
				t.Errorf("create left .vp visible in git status: %q", st)
			}
			if n := countLine(readExclude(t, root), "/.vp/"); n != 1 {
				t.Errorf("exclude holds %d /.vp/ lines, want 1 (the child-only rule must not count)", n)
			}
		})
	}
}

// TestEnsureVPIgnoredDirectoryProbeAloneRejectsChildOnlyRule: with NO concrete
// target given, the verdict rests on the .vp directory probe alone, so a rule
// naming only a synthetic child (the old probe path) must still be rejected and
// the real rule added.
func TestEnsureVPIgnoredDirectoryProbeAloneRejectsChildOnlyRule(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("/.vp/.ignore-probe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitT(t, root, "add", ".gitignore")
	runGitT(t, root, "commit", "-m", "child-only rule")

	g, err := EnsureVPIgnored(root)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Added() {
		t.Error("a child-only rule was taken as proof that .vp/ is ignored")
	}
	_ = g.Commit()
	if err := os.MkdirAll(filepath.Join(root, ".vp", "wt", "u"), 0o755); err != nil {
		t.Fatal(err)
	}
	if st := runGitT(t, root, "status", "--porcelain"); st != "" {
		t.Errorf(".vp visible in git status: %q", st)
	}
}

// TestEnsureRollbackKeepsOperatorLineBoundary: the exclude lacked a final newline,
// the ensure added a separator plus the rule, and an operator appended a line
// after it. Rollback removes the rule but must keep the newline that separates
// the operator's bytes from the line before ("# mine" + "operator-line" must not
// fuse).
func TestEnsureRollbackKeepsOperatorLineBoundary(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	seedExclude(t, root, "# mine", 0o644)

	g, err := EnsureVPIgnored(root)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(excludePath(root), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("operator-line\n")
	_ = f.Close()

	if err := g.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got, want := string(readExclude(t, root)), "# mine\noperator-line\n"; got != want {
		t.Errorf("after rollback exclude = %q, want %q", got, want)
	}
}

// TestEnsureRefusesToHideExistingContent: .vp/ exists, is not ignored and holds
// something vp did not put there. vp names it and writes nothing.
func TestEnsureRefusesToHideExistingContent(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	if err := os.MkdirAll(filepath.Join(root, ".vp", "mine"), 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := New(root).Create("x", "")
	if err == nil {
		t.Fatal("create hid an existing, unignored .vp/ with content")
	}
	if !strings.Contains(err.Error(), filepath.Join(root, ".vp")) {
		t.Errorf("refusal does not name the directory: %v", err)
	}
	if b := readExclude(t, root); b != nil {
		t.Errorf("exclude was written despite the refusal: %q", b)
	}

	// An EMPTY .vp/ is not content: it is adopted.
	if err := os.RemoveAll(filepath.Join(root, ".vp", "mine")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(root).Create("x", ""); err != nil {
		t.Errorf("create refused an empty .vp/: %v", err)
	}
}

// TestConcurrentEnsureWritesExactlyOneLine: many creators race on a repo with no
// rule. The exclude ends with exactly one /.vp/ line, every pre-existing line, and
// its original mode.
func TestConcurrentEnsureWritesExactlyOneLine(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	seed := "# mine\n*.swp\nnotes/\n"
	seedExclude(t, root, seed, 0o640)

	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, err := EnsureVPIgnored(root)
			if err != nil {
				errs <- err
				return
			}
			errs <- g.Commit()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ensure: %v", err)
		}
	}

	got := readExclude(t, root)
	if n := countLine(got, "/.vp/"); n != 1 {
		t.Errorf("%d /.vp/ lines after concurrent ensures, want exactly 1:\n%s", n, got)
	}
	if !strings.HasPrefix(string(got), seed) {
		t.Errorf("pre-existing lines not preserved:\n%s", got)
	}
	fi, err := os.Stat(excludePath(root))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want 0640", fi.Mode().Perm())
	}
}

// TestRollbackNeverUnignoresACreatorThatSucceeds: creator A appends and then
// fails after the append, while creator B runs concurrently and succeeds. The
// lock is held across A's WHOLE transaction, so B cannot observe A's line as
// "already ignored" and then lose it to A's rollback: B waits, then ensures the
// line itself. /.vp/ remains and B's worktree path is ignored.
func TestRollbackNeverUnignoresACreatorThatSucceeds(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	m := New(root)

	a, err := EnsureVPIgnored(root) // creator A: appended, still inside its transaction
	if err != nil {
		t.Fatal(err)
	}
	if !a.Added() {
		t.Fatal("A did not append")
	}

	type result struct {
		res Result
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := m.Create("b-unit", "") // creator B
		done <- result{res, err}
	}()

	// Give B every chance to run ahead of A's rollback. With the lock held across
	// A's transaction B is parked on it; if the lock were dropped early B would
	// finish here, having seen A's line as "already ignored".
	select {
	case r := <-done:
		t.Fatalf("B finished while A's transaction was still open: %+v %v", r.res, r.err)
	case <-time.After(400 * time.Millisecond):
	}

	if err := a.Rollback(); err != nil { // A fails after its append
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("B's create failed: %v", r.err)
	}

	if n := countLine(readExclude(t, root), "/.vp/"); n != 1 {
		t.Errorf("exclude holds %d /.vp/ lines after A rolled back and B succeeded, want 1", n)
	}
	if st := runGitT(t, root, "status", "--porcelain"); st != "" {
		t.Errorf("B's worktree shows in git status (its path is not ignored): %q", st)
	}
	if _, err := os.Stat(filepath.Join(r.res.Path, ".git")); err != nil {
		t.Errorf("B's worktree is not usable: %v", err)
	}
}

// TestLegacyWorktreeIsStillManaged: a worktree created at the legacy <root>/.wt
// (by an older vp, or by hand) is listed, classified on-convention with legacy
// set, removed by name, and its epic task blocks the integration removal.
func TestLegacyWorktreeIsStillManaged(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("/.wt/\n/.vp/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitT(t, root, "add", ".gitignore")
	runGitT(t, root, "commit", "-m", "ignore")
	m := New(root)
	l := Layout{Root: root}

	runGitT(t, root, "worktree", "add", filepath.Join(l.LegacyWt(), "old"), "-b", "old", "main")
	runGitT(t, root, "worktree", "add", filepath.Join(l.LegacyWt(), "ep"), "-b", "ep", "main")
	runGitT(t, root, "worktree", "add", filepath.Join(l.LegacyWt(), "ep__t"), "-b", "ep__t", "main")
	if _, err := m.Create("new", ""); err != nil {
		t.Fatal(err)
	}

	ours, err := m.List(false)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range ours {
		got[e.Branch] = true
	}
	for _, b := range []string{"old", "ep", "ep__t", "new"} {
		if !got[b] {
			t.Errorf("List(false) missing %q: %+v", b, ours)
		}
	}

	rep, err := m.Reconcile(ReconcileOptions{CheckRemote: false})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]ReconcileEntry{}
	for _, e := range rep.Entries {
		byName[e.Name] = e
	}
	if e := byName["old"]; !e.OnConvention || !e.Legacy {
		t.Errorf("legacy tree: on_convention=%v legacy=%v, want true/true: %+v", e.OnConvention, e.Legacy, e)
	}
	if e := byName["new"]; !e.OnConvention || e.Legacy {
		t.Errorf("new tree: on_convention=%v legacy=%v, want true/false: %+v", e.OnConvention, e.Legacy, e)
	}

	// A DIRECTORY-only orphan task tree in the legacy root (no branch, no
	// registration) must block its integration removal on the directory alone.
	if err := os.MkdirAll(filepath.Join(l.LegacyWt(), "zz__orphan"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveEpicIntegration("zz", RemoveOptions{}); err == nil ||
		!strings.Contains(err.Error(), "zz__orphan") {
		t.Errorf("integration removal must refuse on a directory-only legacy task tree, got %v", err)
	}

	// An integration tree is blocked by a task tree in the LEGACY root.
	if err := m.RemoveEpicIntegration("ep", RemoveOptions{}); err == nil ||
		!strings.Contains(err.Error(), "ep__t") {
		t.Errorf("integration removal must refuse on a legacy-root task tree, got %v", err)
	}
	if err := m.Remove("old", RemoveOptions{DeleteBranch: true}); err != nil {
		t.Fatalf("Remove of a legacy worktree by name: %v", err)
	}
	if _, err := os.Stat(filepath.Join(l.LegacyWt(), "old")); err == nil {
		t.Error("legacy worktree directory still present after Remove")
	}
	if err := m.Remove("new", RemoveOptions{DeleteBranch: true}); err != nil {
		t.Fatalf("Remove of a new-root worktree: %v", err)
	}
}

// TestNameUnderBothRootsIsAmbiguous: Remove refuses to pick between two trees of
// the same name, and Create refuses a name that exists under either root.
func TestNameUnderBothRootsIsAmbiguous(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	seedExclude(t, root, "/.vp/\n/.wt/\n", 0o644)
	m := New(root)
	l := Layout{Root: root}

	if err := os.MkdirAll(filepath.Join(l.Wt(), "dup"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(l.LegacyWt(), "dup"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := m.Remove("dup", RemoveOptions{})
	if err == nil || !strings.Contains(err.Error(), "both") {
		t.Errorf("Remove of a name under both roots = %v, want an ambiguity refusal", err)
	}
	if _, err := m.Create("dup", ""); err == nil {
		t.Error("Create succeeded over an existing directory")
	}
	if _, err := m.Create("only-legacy", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(l.LegacyWt(), "only-legacy2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create("only-legacy2", ""); err == nil {
		t.Error("Create succeeded although the name exists under the legacy root")
	}
}

// TestSymlinkedRootReadsBothRoots extends TestListThroughSymlinkedRoot: every
// read path derives its roots from git's canonical main-worktree path, never from
// a symlinked Manager.Root, for the new root AND the legacy one.
func TestSymlinkedRootReadsBothRoots(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	l := Layout{Root: root}
	real := New(root)
	if _, err := real.Create("fresh", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("/.wt/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitT(t, root, "add", ".gitignore")
	runGitT(t, root, "commit", "-m", "ignore legacy")
	runGitT(t, root, "worktree", "add", filepath.Join(l.LegacyWt(), "old"), "-b", "old", "main")
	runGitT(t, root, "worktree", "add", filepath.Join(l.LegacyWt(), "ep__t"), "-b", "ep__t", "main")

	link := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlink unsupported here: %v", err)
	}
	m := New(link)

	ours, err := m.List(false)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range ours {
		got[e.Branch] = true
	}
	for _, b := range []string{"fresh", "old", "ep__t"} {
		if !got[b] {
			t.Errorf("List(false) through a symlinked root missing %q: %+v", b, ours)
		}
	}

	rep, err := m.Reconcile(ReconcileOptions{CheckRemote: false})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rep.Entries {
		if e.Role == "vibe-palace" && !e.OnConvention {
			t.Errorf("%s off-convention through a symlinked root: %+v", e.Name, e)
		}
	}
	if rep.Layout == nil || rep.Layout.Wt != l.Wt() {
		t.Errorf("layout block = %+v, want wt %s (canonical)", rep.Layout, l.Wt())
	}

	leftovers, err := m.epicTaskLeftovers("ep")
	if err != nil || len(leftovers) == 0 {
		t.Errorf("epicTaskLeftovers through a symlinked root = %v, %v; want the legacy task tree", leftovers, err)
	}
	if err := m.Remove("old", RemoveOptions{}); err != nil {
		t.Errorf("Remove of a legacy tree through a symlinked root: %v", err)
	}
	if err := m.Remove("fresh", RemoveOptions{}); err != nil {
		t.Errorf("Remove of a new-root tree through a symlinked root: %v", err)
	}
	if res, err := m.Create("via-link", ""); err != nil {
		t.Errorf("Create through a symlinked root: %v", err)
	} else if want := filepath.Join(l.Wt(), "via-link"); res.Path != want {
		t.Errorf("Create through a symlinked root returned %s, want the canonical %s", res.Path, want)
	}
}

// TestReconcileReportsLayout: the report both surfaces share carries the paths a
// brief should use, and says whether .vp/ is ignored.
func TestReconcileReportsLayout(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	m := New(root)
	l := Layout{Root: root}

	rep, err := m.Reconcile(ReconcileOptions{CheckRemote: false})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Layout == nil {
		t.Fatal("report has no layout block")
	}
	if rep.Layout.Wt != l.Wt() || rep.Layout.Tmp != l.Tmp() || rep.Layout.LegacyWt != l.LegacyWt() {
		t.Errorf("layout block = %+v", rep.Layout)
	}
	if rep.Layout.VPIgnored {
		t.Error("vp_ignored true in a repo with no .vp/ rule")
	}
	if _, err := m.Create("x", ""); err != nil {
		t.Fatal(err)
	}
	rep, _ = m.Reconcile(ReconcileOptions{CheckRemote: false})
	if !rep.Layout.VPIgnored {
		t.Error("vp_ignored false after create ensured the ignore")
	}
}

// TestLayoutNamesHaveOneHome: no non-test Go file in the module except layout.go
// spells ".vp" or ".wt" as a string literal (a path.Join argument, a constant, a
// prefix), so a caller asks Layout and the convention cannot drift.
func TestLayoutNamesHaveOneHome(t *testing.T) {
	modRoot := filepath.Join("..", "..")
	fset := token.NewFileSet()
	var bad []string
	err := filepath.WalkDir(modRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != modRoot && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
				name == "testdata" || name == "third_party" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		if filepath.Base(filepath.Dir(path)) == "worktree" && name == "layout.go" {
			return nil
		}
		// The one other spelling: storage cannot import this package. The next
		// test pins that line to vpIgnoreLine.
		if filepath.Base(filepath.Dir(path)) == "storage" && name == "git.go" {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			v, uerr := strconv.Unquote(lit.Value)
			if uerr != nil {
				return true
			}
			if strings.ContainsAny(v, " \t\n") {
				return true // prose (help text, a message), not a path component
			}
			for _, banned := range []string{".vp", ".wt"} {
				if v == banned || strings.HasPrefix(v, banned+"/") || strings.HasSuffix(v, "/"+banned) ||
					strings.Contains(v, "/"+banned+"/") {
					bad = append(bad, fmt.Sprintf("%s: %q", fset.Position(lit.Pos()), v))
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Errorf("string literals naming the work-area directories outside internal/worktree/layout.go "+
			"(use worktree.Layout):\n  %s", strings.Join(bad, "\n  "))
	}
}

// TestCanonicalIgnoreLineMatchesLayout: storage spells the .vp/ ignore line itself
// (it cannot import this package), so the canonical set must contain exactly the
// line the ensure helper writes.
func TestCanonicalIgnoreLineMatchesLayout(t *testing.T) {
	for _, p := range storage.CanonicalProjectGitignorePatterns {
		if p == vpIgnoreLine {
			return
		}
	}
	t.Errorf("storage.CanonicalProjectGitignorePatterns %v lacks %q", storage.CanonicalProjectGitignorePatterns, vpIgnoreLine)
}

// TestGuardNilSafe keeps the nil-guard contract the callers rely on.
func TestGuardNilSafe(t *testing.T) {
	var g *IgnoreGuard
	if g.Added() || g.Commit() != nil || g.Rollback() != nil {
		t.Error("a nil guard must be inert")
	}
}
