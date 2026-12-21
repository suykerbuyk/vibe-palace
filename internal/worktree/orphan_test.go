// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package worktree

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mkSentinelOrphan makes the exact residue the 2026-11 reproductions found: a
// directory holding only .vibe-palace/claimed-<id>, no .git, no branch.
func mkSentinelOrphan(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".vibe-palace", "claimed-5556f09a-97e6"), []byte("2026-11-01-0f0d1eb5-07\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func orphanEntries(rep ReconcileReport) []ReconcileEntry {
	var out []ReconcileEntry
	for _, e := range rep.Entries {
		if e.Role == "orphan" {
			out = append(out, e)
		}
	}
	return out
}

func reconcileOffline(t *testing.T, m *Manager) ReconcileReport {
	t.Helper()
	rep, err := m.Reconcile(ReconcileOptions{CheckRemote: false})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return rep
}

// snapshotTree records every path under dir with its type and, for files, bytes,
// so a test can prove nothing was removed or rewritten.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case d.Type()&os.ModeSymlink != 0:
			tgt, _ := os.Readlink(p)
			snap[rel] = "link:" + tgt
		case d.IsDir():
			snap[rel] = "dir"
		default:
			b, _ := os.ReadFile(p)
			snap[rel] = "file:" + string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// An unregistered directory under EITHER root is reported: role orphan, verdict
// keep, legacy flag per root, sentinel_only for the claim-only residue.
func TestReconcileReportsOrphanUnderEachRoot(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	l := m.layout()
	mkSentinelOrphan(t, filepath.Join(l.Wt(), "gone-new"))
	mkSentinelOrphan(t, filepath.Join(l.LegacyWt(), "gone-old"))

	rep := reconcileOffline(t, m)
	for _, c := range []struct {
		name   string
		legacy bool
		dir    string
	}{{"gone-new", false, l.Wt()}, {"gone-old", true, l.LegacyWt()}} {
		e := findEntry(rep, c.name)
		if e == nil {
			t.Fatalf("orphan %s not reported: %+v", c.name, rep.Entries)
		}
		if e.Role != "orphan" || e.Verdict != "keep" || e.OnConvention || e.Branch != "" {
			t.Errorf("%s = %+v, want role orphan, verdict keep, off-convention, no branch", c.name, e)
		}
		if e.Legacy != c.legacy {
			t.Errorf("%s legacy = %v, want %v", c.name, e.Legacy, c.legacy)
		}
		if e.Kind != "dir" || !e.SentinelOnly {
			t.Errorf("%s kind=%q sentinel_only=%v, want dir/true", c.name, e.Kind, e.SentinelOnly)
		}
		if e.Path != filepath.Join(c.dir, c.name) {
			t.Errorf("%s path = %q", c.name, e.Path)
		}
		if !strings.Contains(e.Reason, "claim sentinels") || !strings.Contains(e.Reason, "unregistered path") {
			t.Errorf("%s reason = %q", c.name, e.Reason)
		}
	}
}

// Registered worktrees are never orphans, even when the Manager is built on a
// symlink to the repo (the registered set is git's canonical form).
func TestOrphanWalkIgnoresRegisteredTreesThroughASymlinkedRoot(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	if _, err := New(root).Create("live", ""); err != nil {
		t.Fatalf("Create: %v", err)
	}
	link := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	m := New(link)
	mkSentinelOrphan(t, filepath.Join(m.layout().Wt(), "dead"))

	rep := reconcileOffline(t, m)
	orph := orphanEntries(rep)
	if len(orph) != 1 || orph[0].Name != "dead" {
		t.Fatalf("orphans = %+v, want exactly [dead]", orph)
	}
	if live := findEntry(rep, "live"); live == nil || live.Role == "orphan" {
		t.Errorf("registered tree misreported: %+v", live)
	}
}

// sentinel_only is true ONLY for a directory whose whole content is
// .vibe-palace/claimed-* regular files; anything else is false, never "safe".
func TestSentinelOnlyIsConservative(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	wt := m.layout().Wt()
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mkSentinelOrphan(t, filepath.Join(wt, "ok"))
	write(filepath.Join(wt, "extra-top", ".vibe-palace", "claimed-a"), "x")
	write(filepath.Join(wt, "extra-top", "notes.txt"), "work")
	write(filepath.Join(wt, "other-file", ".vibe-palace", "claimed-a"), "x")
	write(filepath.Join(wt, "other-file", ".vibe-palace", "local.toml"), "x")
	write(filepath.Join(wt, "nested", ".vibe-palace", "sub", "claimed-a"), "x")
	if err := os.MkdirAll(filepath.Join(wt, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wt, "vp-only"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wt, "vp-only", ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wt, "linked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(wt, "linked", ".vibe-palace")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	rep := reconcileOffline(t, m)
	want := map[string]bool{"ok": true, "extra-top": false, "other-file": false, "nested": false, "empty": false, "vp-only": false, "linked": false}
	for name, so := range want {
		e := findEntry(rep, name)
		if e == nil {
			t.Fatalf("%s not reported", name)
		}
		if e.SentinelOnly != so {
			t.Errorf("%s sentinel_only = %v, want %v (%s)", name, e.SentinelOnly, so, e.Reason)
		}
		if !so && strings.Contains(e.Reason, "only capture claim sentinels") {
			t.Errorf("%s reason claims sentinel-only: %q", name, e.Reason)
		}
	}
}

// The walk is bounded: a directory with more entries than the cap is reported
// with sentinel_only false and the count stated as a lower bound.
func TestOrphanScanIsBounded(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	dir := filepath.Join(m.layout().Wt(), "big", ".vibe-palace")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < orphanScanCap+5; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("claimed-%04d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e := findEntry(reconcileOffline(t, m), "big")
	if e == nil {
		t.Fatal("big not reported")
	}
	if e.SentinelOnly {
		t.Errorf("a directory past the scan cap must not be called sentinel-only: %+v", e)
	}
}

// Reconcile and Orphans never remove or rewrite anything.
func TestReconcileNeverDeletesAnOrphan(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	l := m.layout()
	mkSentinelOrphan(t, filepath.Join(l.Wt(), "a"))
	mkSentinelOrphan(t, filepath.Join(l.LegacyWt(), "b"))
	before := snapshotTree(t, l.VP())
	beforeLegacy := snapshotTree(t, l.LegacyWt())

	reconcileOffline(t, m)
	if _, err := m.Orphans(); err != nil {
		t.Fatal(err)
	}
	if got := snapshotTree(t, l.VP()); !mapsEqual(before, got) {
		t.Errorf(".vp changed: before %v after %v", before, got)
	}
	if got := snapshotTree(t, l.LegacyWt()); !mapsEqual(beforeLegacy, got) {
		t.Errorf(".wt changed: before %v after %v", beforeLegacy, got)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A stray file and a symlink under a root collide with a same-name create too.
func TestOrphanKindsFileAndSymlink(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	wt := m.layout().Wt()
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "stray-file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(wt, "stray-link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	rep := reconcileOffline(t, m)
	for name, kind := range map[string]string{"stray-file": "file", "stray-link": "symlink"} {
		e := findEntry(rep, name)
		if e == nil || e.Kind != kind || e.Verdict != "keep" || e.Role != "orphan" || e.SentinelOnly {
			t.Errorf("%s = %+v, want an orphan of kind %s", name, e, kind)
		}
	}
}

// An absent or empty root is no entries and no error; a root that cannot be
// read is an ERROR, never a silent clean report.
func TestOrphanWalkRootStates(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	l := m.layout()

	if rep := reconcileOffline(t, m); len(orphanEntries(rep)) != 0 {
		t.Errorf("absent roots reported orphans: %+v", rep.Entries)
	}
	if err := os.MkdirAll(l.Wt(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(l.LegacyWt(), 0o755); err != nil {
		t.Fatal(err)
	}
	if rep := reconcileOffline(t, m); len(orphanEntries(rep)) != 0 {
		t.Errorf("empty roots reported orphans: %+v", rep.Entries)
	}

	// A legacy root that is a regular file cannot be listed: that is an error.
	if err := os.Remove(l.LegacyWt()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.LegacyWt(), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Reconcile(ReconcileOptions{}); err == nil {
		t.Error("Reconcile over an unreadable (non-directory) root returned no error")
	}
	if _, err := m.Orphans(); err == nil {
		t.Error("Orphans over an unreadable root returned no error")
	}
}

// Only the two worktree roots are scanned: harness trees and ordinary repo
// directories are never orphans.
func TestOrphanWalkScansOnlyTheWorktreeRoots(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	for _, d := range []string{".claude/worktrees/harness-thing", "src/pkg", ".vp/tmp/unit-1", "docs"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if o := orphanEntries(reconcileOffline(t, m)); len(o) != 0 {
		t.Errorf("directories outside the worktree roots reported: %+v", o)
	}
	// A directory nested one level deeper inside a root is not a root child.
	mkSentinelOrphan(t, filepath.Join(m.layout().Wt(), "outer", "inner"))
	o := orphanEntries(reconcileOffline(t, m))
	if len(o) != 1 || o[0].Name != "outer" {
		t.Errorf("orphans = %+v, want only the root child outer", o)
	}
}

// A registered worktree whose linked gitdir is invalid (git marks it prunable)
// but whose directory still sits under a root is still REGISTERED, so it is not
// an orphan: the registered set is every porcelain entry, prunable included.
func TestPrunableRegisteredTreeIsNotAnOrphan(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	res, err := m.Create("stale", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	moved := filepath.Join(t.TempDir(), "moved") // outside every root
	if err := os.Rename(res.Path, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(res.Path, 0o755); err != nil { // an empty dir stands where the tree was
		t.Fatal(err)
	}
	out := runGitT(t, root, "worktree", "list", "--porcelain")
	if !strings.Contains(out, "prunable") {
		t.Skipf("this git does not report prunable worktrees:\n%s", out)
	}
	rep := reconcileOffline(t, m)
	e := findEntry(rep, "stale")
	if e == nil {
		t.Fatalf("stale not reported at all: %+v", rep.Entries)
	}
	if e.Role == "orphan" {
		t.Errorf("a registered (prunable) tree was reported as an orphan: %+v", e)
	}
	if o := orphanEntries(rep); len(o) != 0 {
		t.Errorf("orphans = %+v, want none", o)
	}
}

// Orphans come after the registered entries, sorted by path.
func TestOrphansAreSortedAfterRegisteredEntries(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	if _, err := m.Create("live", ""); err != nil {
		t.Fatal(err)
	}
	l := m.layout()
	for _, d := range []string{filepath.Join(l.LegacyWt(), "aaa"), filepath.Join(l.Wt(), "zzz"), filepath.Join(l.Wt(), "mmm")} {
		mkSentinelOrphan(t, d)
	}
	rep := reconcileOffline(t, m)
	var tail []string
	seenOrphan := false
	for _, e := range rep.Entries {
		if e.Role == "orphan" {
			seenOrphan = true
			tail = append(tail, e.Path)
		} else if seenOrphan {
			t.Errorf("registered entry %s listed after an orphan", e.Name)
		}
	}
	if len(tail) != 3 || !slices.IsSorted(tail) {
		t.Errorf("orphans = %v, want 3 sorted by path", tail)
	}
}

// Orphans() is the same list Reconcile reports (one producer).
func TestOrphansMatchesReconcile(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	mkSentinelOrphan(t, filepath.Join(m.layout().Wt(), "x"))
	mkSentinelOrphan(t, filepath.Join(m.layout().LegacyWt(), "y"))
	got, err := m.Orphans()
	if err != nil {
		t.Fatal(err)
	}
	want := orphanEntries(reconcileOffline(t, m))
	if len(got) != 2 || !slices.Equal(got, want) {
		t.Errorf("Orphans() = %+v, Reconcile orphans = %+v", got, want)
	}
}

// create and remove name the unregistered path instead of git's misleading
// "not a working tree", and neither deletes it.
func TestCreateAndRemoveNameAnUnregisteredPath(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	l := m.layout()
	orphan := filepath.Join(l.Wt(), "ghost")
	mkSentinelOrphan(t, orphan)
	link := filepath.Join(l.Wt(), "linky")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	stray := filepath.Join(l.Wt(), "stray")
	if err := os.WriteFile(stray, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, l.VP())

	for _, name := range []string{"ghost", "stray", "linky"} {
		_, err := m.Create(name, "")
		if err == nil || !strings.Contains(err.Error(), "unregistered path") || !strings.Contains(err.Error(), "vp worktree reconcile") {
			t.Errorf("Create(%s) error = %v, want it to name an unregistered path and point at reconcile", name, err)
		}
		err = m.Remove(name, RemoveOptions{})
		if err == nil || !strings.Contains(err.Error(), "unregistered path") || !strings.Contains(err.Error(), "vp worktree reconcile") {
			t.Errorf("Remove(%s) error = %v, want it to name an unregistered path and point at reconcile", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "not a working tree") {
			t.Errorf("Remove(%s) leaked git's misleading error: %v", name, err)
		}
	}
	for name, kind := range map[string]string{"ghost": "a directory", "stray": "a file", "linky": "a symlink"} {
		if _, err := m.Create(name, ""); err == nil || !strings.Contains(err.Error(), kind) {
			t.Errorf("Create(%s) error = %v, want it to name %s", name, err, kind)
		}
		if err := m.Remove(name, RemoveOptions{}); err == nil || !strings.Contains(err.Error(), kind) {
			t.Errorf("Remove(%s) error = %v, want it to name %s", name, err, kind)
		}
	}
	if got := snapshotTree(t, l.VP()); !mapsEqual(before, got) {
		t.Errorf("create/remove changed the unregistered paths: %v -> %v", before, got)
	}

	// A registered worktree keeps the plain existing refusal: not "unregistered".
	// (.vp/ now holds the orphans above, so the operator's ignore rule goes in first.)
	ex := filepath.Join(root, ".git", "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(ex), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ex, []byte("/.vp/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create("real", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create("real", ""); err == nil || strings.Contains(err.Error(), "unregistered") {
		t.Errorf("duplicate create of a registered tree = %v, want the plain already-exists refusal", err)
	}
	// A name present nowhere keeps git's own answer.
	if err := m.Remove("nowhere", RemoveOptions{}); err == nil || strings.Contains(err.Error(), "unregistered") {
		t.Errorf("Remove of an absent name = %v, want git's error, not an orphan message", err)
	}
}

// The claim names repeated in orphan.go match the hook's own constants, so the
// reporter cannot drift from the writer it describes.
func TestClaimNamesMatchTheHook(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "hook", "claim.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`const claimPrefix = "` + claimSentinelPrefix + `"`,
		`const claimDirName = "` + claimDirName + `"`,
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("internal/hook/claim.go no longer contains %q", want)
		}
	}
}

// A zero DirEntry type is also what a filesystem that supplies no type returns,
// so it must never be taken as proof of a regular file: it is resolved by Info,
// and an entry that cannot be resolved, or resolves to a directory, never yields
// sentinel_only.
func TestUnknownEntryTypeNeverYieldsSentinelOnly(t *testing.T) {
	isolateGit(t)
	root := initRepo(t)
	m := New(root)
	dir := filepath.Join(m.layout().Wt(), "ghost")
	mkSentinelOrphan(t, dir)

	orig := entryInfo
	t.Cleanup(func() { entryInfo = orig })

	// Control: the real filesystem confirms the regular file.
	if only, _, _, unreadable := scanOrphanDir(dir); !only || unreadable {
		t.Fatalf("control: sentinel-only = %v unreadable = %v, want true/false", only, unreadable)
	}
	// The type cannot be established: not a claim file.
	entryInfo = func(os.DirEntry) (os.FileInfo, error) { return nil, os.ErrPermission }
	if only, _, _, _ := scanOrphanDir(dir); only {
		t.Error("an entry whose type cannot be resolved was accepted as a claim sentinel")
	}
	// The type resolves to a directory where a claim file was expected.
	entryInfo = func(d os.DirEntry) (os.FileInfo, error) { return os.Stat(filepath.Dir(dir)) }
	if only, _, _, _ := scanOrphanDir(dir); only {
		t.Error("an entry resolving to a directory was accepted as a claim sentinel")
	}
}

// A directory that cannot be inspected is reported as exactly that, never as
// empty (which tells the operator to delete it).
func TestUnreadableOrphanDirIsNotCalledEmpty(t *testing.T) {
	ghost := filepath.Join(t.TempDir(), "vanished")
	fake := fakeDirEntry{name: "vanished", mode: os.ModeDir}
	e := orphanEntry(ghost, fake, false)
	if e.SentinelOnly || !strings.Contains(e.Reason, "could not be inspected") {
		t.Errorf("reason = %q, want an explicit could-not-be-inspected state", e.Reason)
	}
	if strings.Contains(e.Reason, "empty") {
		t.Errorf("an unreadable directory was called empty: %q", e.Reason)
	}
	// And a genuinely empty directory still is.
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := orphanEntry(empty, fakeDirEntry{name: "empty", mode: os.ModeDir}, false).Reason; !strings.Contains(r, "empty directory") {
		t.Errorf("empty dir reason = %q", r)
	}
}

type fakeDirEntry struct {
	name string
	mode os.FileMode
}

func (f fakeDirEntry) Name() string               { return f.name }
func (f fakeDirEntry) IsDir() bool                { return f.mode.IsDir() }
func (f fakeDirEntry) Type() os.FileMode          { return f.mode.Type() }
func (f fakeDirEntry) Info() (os.FileInfo, error) { return nil, os.ErrNotExist }
