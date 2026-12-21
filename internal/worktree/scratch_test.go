// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// Paths reports the same layout as Reconcile's layout block (exported API only),
// plus the canonical root, and is strictly read-only.
func TestPathsMatchesReconcileLayoutAndIsReadOnly(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	m := New(root)
	beforeExclude := readExclude(t, root)

	p, err := m.Paths()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := m.Reconcile(ReconcileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Layout == nil || !reflect.DeepEqual(p.LayoutReport, *rep.Layout) {
		t.Errorf("Paths %+v != Reconcile layout %+v", p.LayoutReport, rep.Layout)
	}
	if p.Root != m.layout().Root || p.Tmp != filepath.Join(p.Root, ".vp", "tmp") || p.Wt != filepath.Join(p.Root, ".vp", "wt") {
		t.Errorf("paths = %+v", p)
	}
	if exists(filepath.Join(root, ".vp")) {
		t.Error("Paths created .vp")
	}
	if !reflect.DeepEqual(beforeExclude, readExclude(t, root)) {
		t.Error("Paths changed the exclude file")
	}

	// Once .vp is ignored (a scratch unit was made) both reports say so, identically.
	if _, err := m.EnsureScratch("parity"); err != nil {
		t.Fatal(err)
	}
	p2, _ := m.Paths()
	rep2, _ := m.Reconcile(ReconcileOptions{})
	if !p2.VPIgnored || rep2.Layout == nil || !reflect.DeepEqual(p2.LayoutReport, *rep2.Layout) {
		t.Errorf("after scratch: Paths %+v, Reconcile layout %+v", p2.LayoutReport, rep2.Layout)
	}
}

// From a linked worktree the answer is the MAIN checkout's, never the worktree's.
func TestPathsAndScratchFromALinkedWorktreeUseTheMainRoot(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	res, err := New(root).Create("side", "")
	if err != nil {
		t.Fatal(err)
	}
	linked := New(res.Path)
	p, err := linked.Paths()
	if err != nil {
		t.Fatal(err)
	}
	want, _ := New(root).Paths()
	if p != want {
		t.Errorf("from the linked tree %+v, want %+v", p, want)
	}
	s, err := linked.EnsureScratch("from-linked")
	if err != nil {
		t.Fatal(err)
	}
	if s.Path != filepath.Join(want.Root, ".vp", "tmp", "from-linked") || !exists(s.Path) {
		t.Errorf("scratch = %+v", s)
	}
	if exists(filepath.Join(res.Path, ".vp")) {
		t.Error("scratch was created inside the linked worktree")
	}
}

func TestPathsAndScratchRefuseNonRepoAndBareRepo(t *testing.T) {
	isolateGit(t)
	plain := t.TempDir()
	if _, err := New(plain).Paths(); err == nil {
		t.Error("Paths in a non-repo succeeded")
	}
	if _, err := New(plain).EnsureScratch("u"); err == nil {
		t.Error("EnsureScratch in a non-repo succeeded")
	}
	if exists(filepath.Join(plain, ".vp")) {
		t.Error("a non-repo got a .vp")
	}
	bare := filepath.Join(t.TempDir(), "bare.git")
	runGitT(t, t.TempDir(), "init", "--bare", "-b", "main", bare)
	if _, err := New(bare).Paths(); err == nil {
		t.Error("Paths in a bare repo succeeded")
	}
	if _, err := New(bare).EnsureScratch("u"); err == nil {
		t.Error("EnsureScratch in a bare repo succeeded")
	}
	if exists(filepath.Join(bare, ".vp")) {
		t.Error("a bare repo got a .vp")
	}
}

// A project with NO .vp rule: the scratch dir exists, git status stays clean, the
// exclude gets exactly one line, and a repeat is a no-op reporting created=false.
func TestEnsureScratchCreatesIgnoredAndIsIdempotent(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	m := New(root)

	a, err := m.EnsureScratch("unit-1")
	if err != nil {
		t.Fatal(err)
	}
	if !a.Created || a.Unit != "unit-1" || a.Path != filepath.Join(m.layout().Root, ".vp", "tmp", "unit-1") {
		t.Errorf("first = %+v", a)
	}
	if fi, err := os.Stat(a.Path); err != nil || !fi.IsDir() {
		t.Fatalf("unit dir missing: %v", err)
	}
	if err := os.WriteFile(filepath.Join(a.Path, "brief.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st := runGitT(t, root, "status", "--porcelain"); st != "" {
		t.Errorf("scratch shows in git status: %q", st)
	}
	if n := countLine(readExclude(t, root), "/.vp/"); n != 1 {
		t.Errorf("exclude has %d /.vp/ lines, want 1", n)
	}
	b, err := m.EnsureScratch("unit-1")
	if err != nil {
		t.Fatal(err)
	}
	if b.Created || b.Path != a.Path {
		t.Errorf("repeat = %+v, want same path and created=false", b)
	}
	if n := countLine(readExclude(t, root), "/.vp/"); n != 1 {
		t.Errorf("repeat left %d /.vp/ lines", n)
	}
	if !exists(filepath.Join(a.Path, "brief.md")) {
		t.Error("repeat disturbed the unit's content")
	}
	// A second unit shares the one line.
	if _, err := m.EnsureScratch("unit-2"); err != nil {
		t.Fatal(err)
	}
	if n := countLine(readExclude(t, root), "/.vp/"); n != 1 {
		t.Errorf("second unit left %d lines", n)
	}
}

// A bad slug reaches neither the filesystem nor the exclude.
func TestEnsureScratchRejectsBadSlugsBeforeTouchingAnything(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	m := New(root)
	long := ""
	for i := 0; i < 65; i++ {
		long += "a"
	}
	for _, bad := range []string{"", "Foo", "a/b", "..", "../x", "a_b", ".", "a b", long, "-a", "a--b"} {
		if _, err := m.EnsureScratch(bad); err == nil {
			t.Errorf("slug %q was accepted", bad)
		}
	}
	if exists(filepath.Join(root, ".vp")) {
		t.Error("a rejected slug created .vp")
	}
	if readExclude(t, root) != nil {
		t.Errorf("a rejected slug wrote the exclude: %q", readExclude(t, root))
	}
	if exists(filepath.Join(filepath.Dir(root), "x")) {
		t.Error("traversal escaped the project")
	}
}

// A failure after the ignore line was appended leaves the exclude byte-identical
// and removes every directory THIS call created (.vp, .vp/tmp, the unit dir),
// but nothing that existed before.
func TestUnderVPFailureRestoresExcludeAndRemovesWhatItCreated(t *testing.T) {
	isolateGit(t)
	for name, seed := range map[string]*string{"absent": nil, "terminated": ptr("# mine\n"), "unterminated": ptr("# mine")} {
		t.Run(name, func(t *testing.T) {
			root := initRepo(t)
			removeDefaultExclude(t, root)
			if seed != nil {
				seedExclude(t, root, *seed, 0o640)
			}
			before := readExclude(t, root)
			m := New(root)
			l := m.layout()
			boom := errors.New("boom")
			err := m.underVP(l, filepath.Join(tmpSubdir, "u"), func() error {
				if err := os.MkdirAll(filepath.Join(l.Tmp(), "u"), 0o755); err != nil {
					return err
				}
				if n := countLine(readExclude(t, root), "/.vp/"); n != 1 {
					t.Errorf("mid-transaction exclude has %d lines", n)
				}
				return boom
			})
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(before, readExclude(t, root)) {
				t.Errorf("exclude not restored: %q -> %q", before, readExclude(t, root))
			}
			if seed != nil {
				if fi, err := os.Stat(excludePath(root)); err != nil || fi.Mode().Perm() != 0o640 {
					t.Errorf("exclude mode changed: %v %v", fi, err)
				}
			}
			if exists(filepath.Join(root, ".vp")) {
				t.Error(".vp survived a failed transaction that created it")
			}
		})
	}

	// Directories that pre-existed (with content) are never removed.
	root := initRepo(t)
	m := New(root)
	l := m.layout()
	if err := os.MkdirAll(filepath.Join(l.Tmp(), "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	seedExclude(t, root, "/.vp/\n", 0o644)
	_ = m.underVP(l, filepath.Join(tmpSubdir, "u2"), func() error {
		_ = os.Mkdir(filepath.Join(l.Tmp(), "u2"), 0o755)
		return errors.New("fail")
	})
	if !exists(filepath.Join(l.Tmp(), "keep")) || !exists(l.Tmp()) {
		t.Error("a pre-existing directory was removed")
	}
	if exists(filepath.Join(l.Tmp(), "u2")) {
		t.Error("the unit dir this call created survived")
	}
}

func ptr(s string) *string { return &s }

// Creator A appends and fails while a scratch creator B runs: the lock makes B
// wait, A's rollback cannot un-ignore B's path, and B's directory is ignored.
func TestScratchCreatorSharesTheLockWithAFailingCreator(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	m := New(root)

	a, err := EnsureVPIgnored(root)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Added() {
		t.Fatal("A did not append")
	}
	type result struct {
		res ScratchResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := m.EnsureScratch("b-unit")
		done <- result{res, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("B finished while A's transaction was open: %+v %v", r.res, r.err)
	case <-time.After(400 * time.Millisecond):
	}
	if err := a.Rollback(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("B failed: %v", r.err)
	}
	if n := countLine(readExclude(t, root), "/.vp/"); n != 1 {
		t.Errorf("exclude has %d lines after A rolled back and B succeeded", n)
	}
	if st := runGitT(t, root, "status", "--porcelain"); st != "" {
		t.Errorf("B's scratch shows in git status: %q", st)
	}
}

// Symlinked .vp, .vp/tmp or unit dir, and a unit path that is a file, are refused
// before anything is written and the link target is untouched.
func TestEnsureScratchRefusesSymlinksAndFiles(t *testing.T) {
	isolateGit(t)
	type setup func(t *testing.T, root, outside string)
	cases := map[string]setup{
		"vp is a symlink": func(t *testing.T, root, outside string) {
			if err := os.Symlink(outside, filepath.Join(root, ".vp")); err != nil {
				t.Skipf("symlink unsupported: %v", err)
			}
		},
		"tmp is a symlink": func(t *testing.T, root, outside string) {
			if err := os.MkdirAll(filepath.Join(root, ".vp"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, ".vp", "tmp")); err != nil {
				t.Skipf("symlink unsupported: %v", err)
			}
		},
		"unit is a symlink": func(t *testing.T, root, outside string) {
			if err := os.MkdirAll(filepath.Join(root, ".vp", "tmp"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, ".vp", "tmp", "u")); err != nil {
				t.Skipf("symlink unsupported: %v", err)
			}
		},
		"unit is a file": func(t *testing.T, root, outside string) {
			if err := os.MkdirAll(filepath.Join(root, ".vp", "tmp"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".vp", "tmp", "u"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			root := initRepo(t)
			removeDefaultExclude(t, root)
			outside := t.TempDir()
			set(t, root, outside)
			before := readExclude(t, root)
			_, err := New(root).EnsureScratch("u")
			if err == nil {
				t.Fatal("EnsureScratch succeeded")
			}
			// vp's own Lstat check must be what refuses (not git's check-ignore exit).
			if want := map[bool]string{true: "is a symlink", false: "not a directory"}[strings.Contains(name, "symlink")]; !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to contain %q", err, want)
			}
			if !reflect.DeepEqual(before, readExclude(t, root)) {
				t.Error("a refusal changed the exclude")
			}
			if ents, _ := os.ReadDir(outside); len(ents) != 0 {
				t.Errorf("the link target was written to: %v", ents)
			}
		})
	}
}

// An unignored .vp/ that holds content is refused, naming it, with the exclude untouched.
func TestEnsureScratchRefusesToHideExistingContent(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	removeDefaultExclude(t, root)
	if err := os.MkdirAll(filepath.Join(root, ".vp", "mine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".vp", "mine", "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := New(root).EnsureScratch("u")
	if err == nil {
		t.Fatal("EnsureScratch hid existing content")
	}
	if readExclude(t, root) != nil {
		t.Error("the exclude was written")
	}
	if exists(filepath.Join(root, ".vp", "tmp")) {
		t.Error("tmp was created")
	}
}

// Eight concurrent runs: all succeed, one exclude line, existing lines kept, and
// for the same slug exactly one reports created=true.
func TestEnsureScratchConcurrent(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	seedExclude(t, root, "# keep me\n*.tmp\n", 0o640)
	run := func(slugs []string) []ScratchResult {
		var wg sync.WaitGroup
		out := make([]ScratchResult, len(slugs))
		errs := make([]error, len(slugs))
		for i, s := range slugs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out[i], errs[i] = New(root).EnsureScratch(s)
			}()
		}
		wg.Wait()
		for i, e := range errs {
			if e != nil {
				t.Fatalf("run %d: %v", i, e)
			}
		}
		return out
	}
	same := run([]string{"one", "one", "one", "one", "one", "one", "one", "one"})
	created := 0
	for _, r := range same {
		if r.Created {
			created++
		}
	}
	if created != 1 {
		t.Errorf("%d of 8 same-slug runs reported created=true, want exactly 1", created)
	}
	diff := run([]string{"d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8"})
	for _, r := range diff {
		if !r.Created || !exists(r.Path) {
			t.Errorf("different-slug run = %+v", r)
		}
	}
	ex := readExclude(t, root)
	if n := countLine(ex, "/.vp/"); n != 1 || countLine(ex, "# keep me") != 1 || countLine(ex, "*.tmp") != 1 {
		t.Errorf("exclude after concurrency:\n%s", ex)
	}
	if fi, _ := os.Stat(excludePath(root)); fi.Mode().Perm() != 0o640 {
		t.Errorf("exclude mode = %v", fi.Mode().Perm())
	}
}
