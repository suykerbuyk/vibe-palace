// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/departure"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// dedupeVault is a git vault (own repository root, committer identity set) with
// the given projects initialised and everything committed.
func dedupeVault(t *testing.T, projects ...string) (*Vault, string) {
	t.Helper()
	root := initTestRepo(t)
	v := bornCurrentVault(t, root)
	testutil.InitProject(t, root, projects...)
	// Host-local sidecars are never committed (the canonical .gitignore covers them).
	writeFile(t, root, ".gitignore", ".vp-locks/\n*.bak\n*.new\n")
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "commit", "-m", "fixture")
	return v, root
}

func commitAll(t *testing.T, root, msg string) {
	t.Helper()
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "commit", "-m", msg)
}

// gitTry runs git and returns its combined output and error without failing.
func gitTry(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestGitTrackedClean(t *testing.T) {
	_, root := dedupeVault(t, "proj")
	writeFile(t, root, "Projects/proj/transcripts/a.txt", "a\n")
	writeFile(t, root, "Projects/proj/transcripts/b.txt", "b\n")
	commitAll(t, root, "add")
	writeFile(t, root, "Projects/proj/transcripts/b.txt", "b changed\n")
	writeFile(t, root, "Projects/proj/transcripts/c.txt", "c\n") // untracked
	writeFile(t, root, "Projects/proj/transcripts/d.txt", "d\n")
	gitRun(t, root, "add", "Projects/proj/transcripts/d.txt") // staged, never committed
	got, err := GitTrackedClean(root, []string{
		"Projects/proj/transcripts/a.txt", "Projects/proj/transcripts/b.txt",
		"Projects/proj/transcripts/c.txt", "Projects/proj/transcripts/d.txt", "Projects/proj/transcripts/gone.txt"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]FileGitState{
		"Projects/proj/transcripts/a.txt":    {Tracked: true, Clean: true},
		"Projects/proj/transcripts/b.txt":    {Tracked: true, Clean: false},
		"Projects/proj/transcripts/c.txt":    {},
		"Projects/proj/transcripts/d.txt":    {Tracked: true, Clean: false},
		"Projects/proj/transcripts/gone.txt": {},
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %+v, want %+v", k, got[k], w)
		}
	}
}

// dedupeSnapshot is the vault's observable state: HEAD, the index listing, and
// every file's bytes outside .git and the lock sidecars.
func dedupeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() && (rel == ".vp-locks" || (rel == ".git" && false)) {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(rel, ".git"+string(filepath.Separator)) && !strings.HasSuffix(rel, "MERGE_HEAD") && !strings.HasSuffix(rel, "index") && !strings.HasSuffix(rel, "HEAD") {
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil // a dangling symlink
		}
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func assertUnchanged(t *testing.T, before, after map[string]string) {
	t.Helper()
	for k, v := range before {
		if a, ok := after[k]; !ok || a != v {
			t.Errorf("%s changed or vanished", k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			t.Errorf("%s appeared", k)
		}
	}
}

func TestPreflightDedupeAccepts(t *testing.T) {
	_, root := dedupeVault(t, "proj")
	writeFile(t, root, "Projects/proj/transcripts/a.txt", "a\n")
	commitAll(t, root, "add")
	if err := PreflightDedupe(root, DedupePreflightInput{Files: []string{"Projects/proj/transcripts/a.txt"}}); err != nil {
		t.Fatalf("a clean vault must pass: %v", err)
	}
}

// A11/A16: every refusal fires BEFORE anything is written, and the vault is
// byte-identical afterwards.
func TestPreflightDedupeRefusesWritingNothing(t *testing.T) {
	setup := func(t *testing.T) (string, DedupePreflightInput) {
		_, root := dedupeVault(t, "proj")
		writeFile(t, root, "Projects/proj/transcripts/a.txt", "a\n")
		commitAll(t, root, "add")
		return root, DedupePreflightInput{Files: []string{"Projects/proj/transcripts/a.txt"}}
	}
	cases := []struct {
		name   string
		want   string
		break_ func(t *testing.T, root string, in *DedupePreflightInput)
	}{
		{"merge in progress", "a merge is in progress", func(t *testing.T, root string, in *DedupePreflightInput) {
			gitRun(t, root, "checkout", "-q", "-b", "side")
			writeFile(t, root, "README.md", "side\n")
			commitAll(t, root, "side")
			gitRun(t, root, "checkout", "-q", "main")
			writeFile(t, root, "README.md", "main\n")
			commitAll(t, root, "main")
			if _, err := gitTry(root, "merge", "side"); err == nil {
				t.Fatal("the fixture merge was meant to conflict")
			}
			if _, err := os.Stat(filepath.Join(root, ".git", "MERGE_HEAD")); err != nil {
				t.Fatalf("no MERGE_HEAD: %v", err)
			}
		}},
		{"cherry-pick in progress", "a cherry-pick", func(t *testing.T, root string, in *DedupePreflightInput) {
			head := gitRun(t, root, "rev-parse", "HEAD")
			writeFile(t, root, ".git/CHERRY_PICK_HEAD", head+"\n")
		}},
		{"revert in progress", "a revert", func(t *testing.T, root string, in *DedupePreflightInput) {
			head := gitRun(t, root, "rev-parse", "HEAD")
			writeFile(t, root, ".git/REVERT_HEAD", head+"\n")
		}},
		{"rebase in progress", "rebase", func(t *testing.T, root string, in *DedupePreflightInput) {
			if err := os.MkdirAll(filepath.Join(root, ".git", "rebase-merge"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"unmerged index", "unmerged", func(t *testing.T, root string, in *DedupePreflightInput) {
			// A conflicted merge whose MERGE_HEAD is removed leaves unmerged
			// paths without an operation marker.
			gitRun(t, root, "checkout", "-q", "-b", "side")
			writeFile(t, root, "README.md", "side\n")
			commitAll(t, root, "side")
			gitRun(t, root, "checkout", "-q", "main")
			writeFile(t, root, "README.md", "main\n")
			commitAll(t, root, "main")
			_, _ = gitTry(root, "merge", "side")
			if err := os.Remove(filepath.Join(root, ".git", "MERGE_HEAD")); err != nil {
				t.Fatal(err)
			}
		}},
		{"pending departure", "departure", func(t *testing.T, root string, in *DedupePreflightInput) {
			writeFile(t, root, departure.Dir+"/old.json", "{}\n")
		}},
		{"touched file modified", "not committed and clean", func(t *testing.T, root string, in *DedupePreflightInput) {
			writeFile(t, root, "Projects/proj/transcripts/a.txt", "edited\n")
		}},
		{"touched file untracked", "not committed and clean", func(t *testing.T, root string, in *DedupePreflightInput) {
			writeFile(t, root, "Projects/proj/transcripts/new.txt", "n\n")
			in.Files = append(in.Files, "Projects/proj/transcripts/new.txt")
		}},
		{"touched note dirty", "not committed and clean", func(t *testing.T, root string, in *DedupePreflightInput) {
			writeFile(t, root, "Projects/proj/sessions/2026-12-10-aaaaaaaa-01.md", "---\n---\n")
			in.Notes = append(in.Notes, "Projects/proj/sessions/2026-12-10-aaaaaaaa-01.md")
		}},
		{"indirect path", "symlink", func(t *testing.T, root string, in *DedupePreflightInput) {
			if err := os.Symlink("a.txt", filepath.Join(root, "Projects/proj/transcripts/link.txt")); err != nil {
				t.Fatal(err)
			}
			in.Files = append(in.Files, "Projects/proj/transcripts/link.txt")
		}},
		{"commit lock held", "commit lock", func(t *testing.T, root string, in *DedupePreflightInput) {
			rel, err := vaultlock.Acquire(root, root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rel() })
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, in := setup(t)
			tc.break_(t, root, &in)
			before := dedupeSnapshot(t, root)
			headBefore := gitRun(t, root, "rev-parse", "HEAD")
			err := PreflightDedupe(root, in)
			if err == nil {
				t.Fatal("preflight passed; want a refusal")
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
			assertUnchanged(t, before, dedupeSnapshot(t, root))
			if got := gitRun(t, root, "rev-parse", "HEAD"); got != headBefore {
				t.Fatalf("HEAD moved: %s -> %s", headBefore, got)
			}
		})
	}
}

func TestPreflightDedupeRefusesGitDisabledAndNested(t *testing.T) {
	t.Run("git disabled", func(t *testing.T) {
		_, root := dedupeVault(t, "proj")
		cfgHome := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cfgHome, "vibe-palace"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := "vault_path = \"" + root + "\"\ngit_enabled = false\n"
		if err := os.WriteFile(filepath.Join(cfgHome, "vibe-palace", "config.toml"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CONFIG_HOME", cfgHome)
		before := dedupeSnapshot(t, root)
		if err := PreflightDedupe(root, DedupePreflightInput{}); err == nil || !strings.Contains(err.Error(), "git") {
			t.Fatalf("err = %v, want a git-disabled refusal", err)
		}
		assertUnchanged(t, before, dedupeSnapshot(t, root))
	})
	t.Run("nested vault", func(t *testing.T) {
		outer := initTestRepo(t)
		vault := filepath.Join(outer, "vault")
		if err := os.MkdirAll(vault, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := PreflightDedupe(vault, DedupePreflightInput{}); err == nil || !strings.Contains(err.Error(), "inside another repository") {
			t.Fatalf("err = %v, want the nested-repository refusal", err)
		}
	})
}

// A18: the remote gate, against hermetic bare remotes, reading the LIVE tip.
func TestCheckRemoteRecoverability(t *testing.T) {
	const rel = "Projects/proj/transcripts/a.txt"
	mk := func(t *testing.T) (root string) {
		_, root = dedupeVault(t, "proj")
		writeFile(t, root, rel, "a\n")
		commitAll(t, root, "add a")
		return root
	}
	addRemote := func(t *testing.T, root, name string) string {
		bare := initBareRemote(t)
		gitRun(t, root, "remote", "add", name, bare)
		return bare
	}
	status := func(t *testing.T, root string) FileRecoverability {
		g, err := CheckRemoteRecoverability(root, []string{rel})
		if err != nil {
			t.Fatal(err)
		}
		return g.Files[rel]
	}

	t.Run("pushed is recoverable", func(t *testing.T) {
		root := mk(t)
		addRemote(t, root, "origin")
		gitRun(t, root, "push", "-q", "origin", "main")
		got := status(t, root)
		if got.Status != HistoryRemoteRecoverable || len(got.Remotes) != 1 || got.Remotes[0] != "origin" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("unpushed is local-only", func(t *testing.T) {
		root := mk(t)
		addRemote(t, root, "origin")
		_, _ = gitTry(root, "push", "-q", "origin", "main~1:refs/heads/main")
		if got := status(t, root); got.Status != HistoryLocalOnly {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("no remote is local-only", func(t *testing.T) {
		root := mk(t)
		got := status(t, root)
		if got.Status != HistoryLocalOnly || !strings.Contains(got.Detail, "no remote") {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("remote with no such branch is local-only", func(t *testing.T) {
		root := mk(t)
		addRemote(t, root, "origin") // never pushed
		if got := status(t, root); got.Status != HistoryLocalOnly {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("unreachable remote is unverified, never recoverable", func(t *testing.T) {
		root := mk(t)
		bare := addRemote(t, root, "origin")
		gitRun(t, root, "push", "-q", "origin", "main")
		if err := os.RemoveAll(bare); err != nil {
			t.Fatal(err)
		}
		if got := status(t, root); got.Status != HistoryUnverified {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a remote tip missing locally is remote-ahead", func(t *testing.T) {
		root := mk(t)
		bare := addRemote(t, root, "origin")
		gitRun(t, root, "push", "-q", "origin", "main")
		// Another clone advances the remote; this clone never fetches.
		other := filepath.Join(t.TempDir(), "other")
		gitRun(t, t.TempDir(), "clone", "-q", bare, other)
		gitRun(t, other, "config", "user.email", "o@example.com")
		gitRun(t, other, "config", "user.name", "O")
		writeFile(t, other, "x.txt", "x\n")
		gitRun(t, other, "add", "-A")
		gitRun(t, other, "commit", "-q", "-m", "ahead")
		gitRun(t, other, "push", "-q", "origin", "main")
		if got := status(t, root); got.Status != HistoryRemoteAhead {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a stale remote-tracking ref is not believed", func(t *testing.T) {
		root := mk(t)
		bare := addRemote(t, root, "origin")
		gitRun(t, root, "push", "-q", "origin", "main") // creates refs/remotes/origin/main at HEAD
		// The remote then LOSES the commit (a force-push to an older state): the
		// cached tracking ref still says it holds it.
		gitRun(t, bare, "update-ref", "refs/heads/main", gitRun(t, root, "rev-parse", "main~1"))
		if cached := gitRun(t, root, "rev-parse", "refs/remotes/origin/main"); cached != gitRun(t, root, "rev-parse", "HEAD") {
			t.Fatalf("fixture: the cached ref should still be at HEAD, is %s", cached)
		}
		if got := status(t, root); got.Status != HistoryLocalOnly {
			t.Fatalf("a stale cached ref was believed: %+v", got)
		}
	})
	t.Run("two remotes, one behind", func(t *testing.T) {
		root := mk(t)
		addRemote(t, root, "origin")
		behind := addRemote(t, root, "github")
		gitRun(t, root, "push", "-q", "origin", "main")
		gitRun(t, root, "push", "-q", "github", "main")
		gitRun(t, behind, "update-ref", "refs/heads/main", gitRun(t, root, "rev-parse", "main~1"))
		got := status(t, root)
		if got.Status != HistoryLocalOnly || len(got.Remotes) != 1 || got.Remotes[0] != "origin" {
			t.Fatalf("got %+v", got)
		}
	})
}

func seedArchiveNote(t *testing.T, v *Vault, project, archive string) SessionRef {
	t.Helper()
	ref, err := v.WriteSessionRef(project, SessionMeta{Date: "2026-12-10", Title: "t", Tag: "implementation"}, "body\n")
	if err != nil {
		t.Fatal(err)
	}
	if archive != "" {
		meta, body, err := v.ReadSession(project, ref.Date, ref.Fingerprint, ref.Iteration)
		if err != nil {
			t.Fatal(err)
		}
		meta.Archive = archive
		if _, err := v.RewriteSession(project, ref.Date, ref.Fingerprint, ref.Iteration, meta, body); err != nil {
			t.Fatal(err)
		}
	}
	return ref
}

// A15: a note in project B naming project A's victim is found in B, and relinked
// there with B's compare-and-set.
func TestScanArchiveReferencesAndRelink(t *testing.T) {
	v, root := dedupeVault(t, "alpha", "beta")
	victim := "Projects/alpha/transcripts/2026-12-10-s1.manifest.json"
	survivor := "Projects/alpha/transcripts/2026-12-12-s1.manifest.json"
	own := seedArchiveNote(t, v, "alpha", victim)
	cross := seedArchiveNote(t, v, "beta", victim)
	_ = seedArchiveNote(t, v, "beta", "Projects/alpha/transcripts/2026-12-12-other.manifest.json")
	commitAll(t, root, "notes")

	refs, err := v.ScanArchiveReferences("beta", []string{victim})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || !refs[0].Exact || refs[0].NoteRel != cross.NotePath {
		t.Fatalf("beta refs = %+v", refs)
	}
	if refs, err = v.ScanArchiveReferences("alpha", []string{victim}); err != nil || len(refs) != 1 || refs[0].NoteRel != own.NotePath {
		t.Fatalf("alpha refs = %+v err=%v", refs, err)
	}

	// Relink in the note's own project.
	changed, err := v.RelinkArchive("beta", cross.NotePath, victim, survivor)
	if err != nil || !changed {
		t.Fatalf("relink = %v, %v", changed, err)
	}
	meta, _, _ := v.ReadSession("beta", cross.Date, cross.Fingerprint, cross.Iteration)
	if meta.Archive != survivor {
		t.Fatalf("archive = %q", meta.Archive)
	}
	// Idempotent.
	if changed, err = v.RelinkArchive("beta", cross.NotePath, victim, survivor); err != nil || changed {
		t.Fatalf("re-run = %v, %v", changed, err)
	}
	// CAS: a note that moved to something else is refused and left alone.
	meta.Archive = "Projects/alpha/transcripts/elsewhere.manifest.json"
	if _, err := v.RewriteSession("beta", cross.Date, cross.Fingerprint, cross.Iteration, meta, "body\n"); err != nil {
		t.Fatal(err)
	}
	if _, err = v.RelinkArchive("beta", cross.NotePath, victim, survivor); !errors.Is(err, ErrArchiveRelinkConflict) {
		t.Fatalf("err = %v, want the CAS refusal", err)
	}
	// A note of another project cannot be relinked through this project.
	if _, err = v.RelinkArchive("alpha", cross.NotePath, victim, survivor); err == nil {
		t.Fatal("a beta note must not be relinked as an alpha note")
	}
}

func TestScanArchiveReferencesMentionIsAmbiguous(t *testing.T) {
	v, root := dedupeVault(t, "alpha")
	victim := "Projects/alpha/transcripts/2026-12-10-s1.manifest.json"
	ref := seedArchiveNote(t, v, "alpha", "")
	// The victim is named in a field that is not archive:.
	abs := filepath.Join(root, ref.NotePath)
	b, _ := os.ReadFile(abs)
	edited := strings.Replace(string(b), "---\n", "---\nsee_also: 2026-12-10-s1.manifest.json\n", 1)
	if err := os.WriteFile(abs, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	refs, err := v.ScanArchiveReferences("alpha", []string{victim})
	if err != nil || len(refs) != 1 || refs[0].Exact {
		t.Fatalf("refs = %+v err=%v; a mention must be reported, not exact", refs, err)
	}
}

// A19: an indirect note (or sessions directory) is refused BEFORE it is read.
func TestScanArchiveReferencesRefusesIndirectNotes(t *testing.T) {
	var opened []string
	noteScanReadHook = func(p string) { opened = append(opened, p) }
	t.Cleanup(func() { noteScanReadHook = nil })

	t.Run("symlinked note", func(t *testing.T) {
		opened = nil
		v, root := dedupeVault(t, "alpha", "beta")
		target := seedArchiveNote(t, v, "beta", "")
		link := filepath.Join(root, "Projects/alpha/sessions/2026-12-10-aaaaaaaa-01.md")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, target.NotePath), link); err != nil {
			t.Fatal(err)
		}
		_, err := v.ScanArchiveReferences("alpha", []string{"Projects/alpha/transcripts/x.manifest.json"})
		if !errors.Is(err, ErrIndirectNote) {
			t.Fatalf("err = %v, want ErrIndirectNote", err)
		}
		for _, p := range opened {
			if p == link {
				t.Fatal("the symlinked note was opened before the direct-path check")
			}
		}
	})
	t.Run("symlinked note to a file outside any project", func(t *testing.T) {
		opened = nil
		v, root := dedupeVault(t, "alpha")
		outside := filepath.Join(t.TempDir(), "outside.md")
		if err := os.WriteFile(outside, []byte("---\narchive: x\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(root, "Projects/alpha/sessions/2026-12-10-aaaaaaaa-01.md")
		_ = os.MkdirAll(filepath.Dir(link), 0o755)
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if _, err := v.ScanArchiveReferences("alpha", []string{"m"}); !errors.Is(err, ErrIndirectNote) {
			t.Fatalf("err = %v", err)
		}
		if len(opened) != 0 {
			t.Fatalf("opened %v", opened)
		}
	})
	t.Run("symlinked sessions directory", func(t *testing.T) {
		opened = nil
		v, root := dedupeVault(t, "alpha", "beta")
		_ = seedArchiveNote(t, v, "beta", "")
		if err := os.Symlink(filepath.Join(root, "Projects/beta/sessions"), filepath.Join(root, "Projects/alpha/sessions")); err != nil {
			t.Fatal(err)
		}
		if _, err := v.ScanArchiveReferences("alpha", []string{"m"}); !errors.Is(err, ErrIndirectNote) {
			t.Fatalf("err = %v", err)
		}
		if len(opened) != 0 {
			t.Fatalf("opened %v", opened)
		}
	})
	t.Run("an unreadable note is an error, not a note with no link", func(t *testing.T) {
		v, root := dedupeVault(t, "alpha")
		ref := seedArchiveNote(t, v, "alpha", "")
		abs := filepath.Join(root, ref.NotePath)
		if err := os.Chmod(abs, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(abs, 0o644) })
		if f, oerr := os.Open(abs); oerr == nil {
			f.Close()
			t.Skip("running with privileges that ignore file modes")
		}
		if _, err := v.ScanArchiveReferences("alpha", []string{"m"}); err == nil {
			t.Fatal("an unreadable note must fail the scan")
		}
	})
}

// CommitRemovalsWithEdits: the caller's expected hashes are the boundary.
func TestCommitRemovalsWithEdits(t *testing.T) {
	setup := func(t *testing.T) string {
		_, root := dedupeVault(t, "proj")
		writeFile(t, root, "Projects/proj/transcripts/2026-12-10-s.jsonl.zst", "victim\n")
		writeFile(t, root, "Projects/proj/sessions/note.md", "old\n")
		writeFile(t, root, "Projects/proj/transcripts/2026-12-11-s.manifest.json", "{}\n")
		writeFile(t, root, "Projects/proj/notes/other.txt", "x\n")
		commitAll(t, root, "base")
		if err := os.Remove(filepath.Join(root, "Projects/proj/transcripts/2026-12-10-s.jsonl.zst")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, root, "Projects/proj/sessions/note.md", "new\n")
		return root
	}
	rm := []string{"Projects/proj/transcripts/2026-12-10-s.jsonl.zst"}
	note := "Projects/proj/sessions/note.md"

	t.Run("commits removals and verified edits together", func(t *testing.T) {
		root := setup(t)
		res, err := CommitRemovalsWithEdits(root, "msg", rm, map[string]string{note: sha256Hex("new\n")})
		if err != nil || res.CommitSHA == "" {
			t.Fatalf("%v %+v", err, res)
		}
		if out, _ := gitTry(root, "status", "--porcelain"); out != "" {
			t.Fatalf("dirty after commit: %s", out)
		}
		if got := gitRun(t, root, "show", "HEAD:"+note); got != "new\n" && got != "new" {
			t.Fatalf("HEAD:%s = %q", note, got)
		}
	})
	t.Run("refuses an edit path outside notes and manifests", func(t *testing.T) {
		root := setup(t)
		writeFile(t, root, "Projects/proj/notes/other.txt", "changed\n")
		before := dedupeSnapshot(t, root)
		head := gitRun(t, root, "rev-parse", "HEAD")
		_, err := CommitRemovalsWithEdits(root, "msg", rm, map[string]string{"Projects/proj/notes/other.txt": sha256Hex("changed\n")})
		if err == nil || !strings.Contains(err.Error(), "not an allowed") {
			t.Fatalf("err = %v", err)
		}
		if gitRun(t, root, "rev-parse", "HEAD") != head {
			t.Fatal("a refused call committed")
		}
		_ = before
	})
	t.Run("refuses an edit whose bytes are not the expected ones, committing nothing", func(t *testing.T) {
		root := setup(t)
		head := gitRun(t, root, "rev-parse", "HEAD")
		_, err := CommitRemovalsWithEdits(root, "msg", rm, map[string]string{note: sha256Hex("something else\n")})
		if err == nil || !strings.Contains(err.Error(), "expected bytes") {
			t.Fatalf("err = %v", err)
		}
		if gitRun(t, root, "rev-parse", "HEAD") != head {
			t.Fatal("a refused call committed")
		}
		if out, _ := gitTry(root, "diff", "--cached", "--name-only"); strings.TrimSpace(out) != "" {
			t.Fatalf("something was staged: %s", out)
		}
	})
	t.Run("refuses an untracked edit and an empty hash", func(t *testing.T) {
		root := setup(t)
		writeFile(t, root, "Projects/proj/sessions/fresh.md", "x\n")
		if _, err := CommitRemovalsWithEdits(root, "msg", rm, map[string]string{"Projects/proj/sessions/fresh.md": sha256Hex("x\n")}); err == nil {
			t.Fatal("an untracked edit was accepted")
		}
		if _, err := CommitRemovalsWithEdits(root, "msg", rm, map[string]string{note: ""}); err == nil {
			t.Fatal("an empty expected hash was accepted")
		}
	})
	t.Run("verifies HEAD holds the expected bytes after the commit", func(t *testing.T) {
		root := setup(t)
		commitEditsAfterCommitHook = func() {
			// Something outside vp lands a different version of the note on top.
			writeFile(t, root, note, "tampered\n")
			gitRun(t, root, "add", note)
			gitRun(t, root, "commit", "-m", "tamper")
		}
		t.Cleanup(func() { commitEditsAfterCommitHook = nil })
		res, err := CommitRemovalsWithEdits(root, "msg", rm, map[string]string{note: sha256Hex("new\n")})
		var wrong *EditsLeftWrongInHEADError
		if !errors.As(err, &wrong) || res == nil || res.CommitSHA == "" || len(wrong.Paths) != 1 || wrong.Paths[0] != note {
			t.Fatalf("err = %v res = %+v", err, res)
		}
		// The SHA reported is the REMOVAL commit (HEAD~1 now), not the later tamper commit.
		removal := gitRun(t, root, "rev-parse", "HEAD~1")
		if !strings.HasPrefix(removal, wrong.SHA) || !strings.HasPrefix(removal, res.CommitSHA) {
			t.Fatalf("reported %s / %s, the removal commit is %s (HEAD is the tamper commit %s)", wrong.SHA, res.CommitSHA, removal, gitRun(t, root, "rev-parse", "HEAD"))
		}
		if subj := gitRun(t, root, "log", "-1", "--format=%s", removal); subj != "msg" {
			t.Fatalf("reported commit is %q", subj)
		}
	})
}
