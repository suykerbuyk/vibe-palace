// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package hook

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil/gitstate"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

const surfaceRel = "Projects/test-project/.surface"

func putVaultFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOwnedSet_AddNormalisesAndDropsWhatIsOutsideTheVault(t *testing.T) {
	root := t.TempDir()
	o := NewOwnedSet(root, "test-project")
	o.AddAbs(filepath.Join(root, "Projects", "test-project", "transcripts", "a.manifest.json"))
	o.AddRel("Projects/test-project/sessions/n.md")
	o.AddRel("Projects/test-project/sessions/n.md") // duplicate
	o.AddRel("")
	o.AddRel("../escape.md")
	o.AddRel("/abs/path.md")
	o.AddRel("Projects/test-project/sessions/../x.md")
	o.AddAbs(filepath.Join(t.TempDir(), "elsewhere.md"))
	var nilSet *OwnedSet
	nilSet.AddRel("x") // Stop/PreCompact carry a nil set: every method is nil-safe
	nilSet.AddAbs("x")
	nilSet.AddIfExists("x")
	if p := nilSet.Paths(); p != nil {
		t.Fatalf("nil set paths = %v", p)
	}
	want := []string{"Projects/test-project/transcripts/a.manifest.json", "Projects/test-project/sessions/n.md"}
	if got := o.Paths(); !slices.Equal(got, want) {
		t.Fatalf("Paths = %v, want %v", got, want)
	}
}

// D3-F3 and B3: the project's .surface stamp is owned only when THIS run
// changed it, and a read that cannot prove "unchanged" never claims it.
func TestOwnedSet_SurfaceStamp(t *testing.T) {
	cases := []struct {
		name    string
		before  *string // nil: absent
		after   *string // nil: absent
		makeDir bool    // .surface is a directory after the snapshot: the re-read fails
		want    bool
	}{
		{name: "absent then created", before: nil, after: ptr("surface = 1\n"), want: true},
		{name: "existing then changed", before: ptr("surface = 1\n"), after: ptr("surface = 2\n"), want: true},
		{name: "existing and unchanged", before: ptr("surface = 1\n"), after: ptr("surface = 1\n"), want: false},
		{name: "absent and still absent", before: nil, after: nil, want: false},
		{name: "final read fails", before: ptr("surface = 1\n"), makeDir: true, want: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			if c.before != nil {
				putVaultFile(t, root, surfaceRel, *c.before)
			}
			o := NewOwnedSet(root, "test-project")
			switch {
			case c.makeDir:
				p := filepath.Join(root, filepath.FromSlash(surfaceRel))
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(p, 0o755); err != nil {
					t.Fatal(err)
				}
			case c.after != nil:
				putVaultFile(t, root, surfaceRel, *c.after)
			}
			if got := slices.Contains(o.Paths(), surfaceRel); got != c.want {
				t.Fatalf("stamp owned = %v, want %v", got, c.want)
			}
		})
	}
}

func TestOwnedSet_SurfaceSnapshotReadFailureNeverClaimsTheStamp(t *testing.T) {
	root := t.TempDir()
	// A directory where the stamp should be: ReadFile fails with a non-ENOENT
	// error at snapshot time.
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(surfaceRel)), 0o755); err != nil {
		t.Fatal(err)
	}
	o := NewOwnedSet(root, "test-project")
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(surfaceRel))); err != nil {
		t.Fatal(err)
	}
	putVaultFile(t, root, surfaceRel, "surface = 9\n") // now a readable, "changed" file
	if slices.Contains(o.Paths(), surfaceRel) {
		t.Fatal("a failed snapshot cannot prove the stamp changed; it must not be claimed")
	}
}

func ptr(s string) *string { return &s }

// ---- SessionEnd acceptance: hand-off + the child's commit step -------------

func gitVaultAt(t *testing.T, root string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"add", "-A"},
		{"commit", "-q", "--allow-empty", "-m", "seed"},
	} {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = gitenv.SafeGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func gitOut(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	cmd.Env = gitenv.SafeGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// childEmulator is a LaunchFunc that behaves like the detached child's commit
// step: it records the launch and, when the argv carries --owned, calls the
// same storage function the child calls. (The child's flag plumbing is tested
// in cmd/vp.)
func childEmulator(t *testing.T, vaultRoot string) (func(string, []string, string) (int, error), *[][]string) {
	t.Helper()
	calls := &[][]string{}
	return func(_ string, args []string, _ string) (int, error) {
		*calls = append(*calls, append([]string(nil), args...))
		if owned := ownedArgs(args); len(owned) > 0 {
			if _, err := storage.CommitOwnedCaptureArtifacts(vaultRoot, owned); err != nil {
				t.Errorf("child commit: %v", err)
			}
		}
		return 1, nil
	}, calls
}

func TestRun_SessionEndLeavesNothingNewForTidyToSweep(t *testing.T) {
	vaultRoot, cwd, transcriptPath, claimDir := hookSpawnFixture(t)
	gitVaultAt(t, vaultRoot)
	// Foreign dirt: tidy-class capture artifacts of another session, plus a stray.
	foreign := []string{
		"Projects/test-project/sessions/2026-12-16-other-01.md",
		"Projects/test-project/transcripts/2026-12-16-other.manifest.json",
		"Projects/test-project/transcripts/2026-12-16-other.jsonl.zst",
	}
	for _, rel := range foreign {
		putVaultFile(t, vaultRoot, rel, "foreign\n")
	}
	putVaultFile(t, vaultRoot, "stray.txt", "x\n")
	before, err := storage.TidyScan(vaultRoot)
	if err != nil {
		t.Fatal(err)
	}
	launch, calls := childEmulator(t, vaultRoot)

	res, err := Run(context.Background(), Payload{
		SessionID: "test-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "SessionEnd",
	}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "t", ClaimDir: claimDir, Launch: launch})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ArchivePath == "" || len(*calls) != 1 {
		t.Fatalf("archive=%q launches=%d", res.ArchivePath, len(*calls))
	}

	after, err := storage.TidyScan(vaultRoot)
	if err != nil {
		t.Fatal(err)
	}
	was := map[string]bool{}
	for _, p := range before.Swept {
		was[p] = true
	}
	for _, p := range after.Swept {
		if !was[p] {
			t.Errorf("the run left %q for tidy to sweep", p)
		}
	}
	for _, rel := range foreign {
		if !slices.Contains(after.Swept, rel) {
			t.Errorf("foreign dirt %q was swept or lost", rel)
		}
	}
	if !strings.Contains(gitOut(t, vaultRoot, "status", "--porcelain", "-uall"), "stray.txt") {
		t.Error("stray.txt was committed")
	}
	committed := strings.Split(gitOut(t, vaultRoot, "show", "--name-only", "--format=", "HEAD"), "\n")
	var haveManifest, haveBlob bool
	for _, f := range committed {
		haveManifest = haveManifest || strings.HasSuffix(f, ".manifest.json") && !slices.Contains(foreign, f)
		haveBlob = haveBlob || strings.HasSuffix(f, ".jsonl.zst") && !slices.Contains(foreign, f)
		if slices.Contains(foreign, f) || f == "stray.txt" {
			t.Errorf("HEAD carries %q, which this run did not write", f)
		}
	}
	if !haveManifest || !haveBlob {
		t.Errorf("HEAD files = %v, want this run's archive pair", committed)
	}
}

// The hook runs no git and takes no vault lock: with the vault root lock held
// from outside the run still returns, and HEAD has not moved.
func TestRun_SessionEndDoesNotCommitOrTakeTheRootLock(t *testing.T) {
	vaultRoot, cwd, transcriptPath, claimDir := hookSpawnFixture(t)
	gitVaultAt(t, vaultRoot)
	head := gitOut(t, vaultRoot, "rev-parse", "HEAD")
	release, err := vaultlock.Acquire(vaultRoot, vaultRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	launch, calls := newLaunchRecorder()
	done := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), Payload{
			SessionID: "test-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "SessionEnd",
		}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "t", ClaimDir: claimDir, Launch: launch})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the hook blocked on the vault root lock")
	}
	if gitOut(t, vaultRoot, "rev-parse", "HEAD") != head {
		t.Fatal("the hook committed in-process")
	}
	if len(*calls) != 1 || len(ownedArgs((*calls)[0].args)) == 0 {
		t.Fatalf("launches = %+v, want one carrying --owned", *calls)
	}
}

// With something to harvest and the vault unfinished, the harvest defers at
// its gate, which takes no lock: the run still returns (ADR-003).
func TestRun_SessionEndDoesNotWaitOnTheRootLockWithMemoryInAnUnfinishedVault(t *testing.T) {
	vaultRoot, cwd, transcriptPath, claimDir := hookSpawnFixture(t)
	gitVaultAt(t, vaultRoot)
	gitstate.Enter(t, vaultRoot, "merge")
	native := filepath.Join(filepath.Dir(transcriptPath), "memory", "a.md")
	if err := os.MkdirAll(filepath.Dir(native), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, []byte("---\nname: a\ndescription: d\nmetadata:\n  type: project\n---\n\nx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	release, err := vaultlock.Acquire(vaultRoot, vaultRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	launch, _ := newLaunchRecorder()
	type out struct {
		res *Result
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := Run(context.Background(), Payload{
			SessionID: "test-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "SessionEnd",
		}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "t", ClaimDir: claimDir, Launch: launch})
		done <- out{res, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.res.MemoryHarvest == nil || got.res.MemoryHarvest.CommitState != "deferred" {
			t.Errorf("harvest = %+v, want deferred", got.res.MemoryHarvest)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the hook blocked on the vault root lock")
	}
	if _, err := os.Stat(native); err != nil {
		t.Errorf("the native file is gone: %v", err)
	}
}

// Q2: PreCompact archives mid-session and never hands off a commit; the plain
// drain launch is unchanged.
func TestRun_PreCompactHandsOffNoOwnedPaths(t *testing.T) {
	vaultRoot, cwd, transcriptPath, claimDir := hookSpawnFixture(t)
	launch, calls := newLaunchRecorder()
	if _, err := Run(context.Background(), Payload{
		SessionID: "test-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "PreCompact",
	}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "t", ClaimDir: claimDir, Launch: launch}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || len(ownedArgs((*calls)[0].args)) != 0 || slices.Contains((*calls)[0].args, "--commit-only") {
		t.Fatalf("PreCompact launches = %+v", *calls)
	}
}

// Q1: the host opt-out drops --owned; the plain drain launch stays.
func TestRun_OptOutDropsTheHandOff(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // never write the shared host-config fixture
	vaultRoot, cwd, transcriptPath, claimDir := hookSpawnFixture(t)
	cfg, err := storage.VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("commit_capture_artifacts = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	launch, calls := newLaunchRecorder()
	if _, err := Run(context.Background(), Payload{
		SessionID: "test-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "SessionEnd",
	}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "t", ClaimDir: claimDir, Launch: launch}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || len(ownedArgs((*calls)[0].args)) != 0 {
		t.Fatalf("launches = %+v, want one plain drain with no --owned", *calls)
	}
	if _, ok := argValue((*calls)[0].args, "--first"); !ok {
		t.Fatalf("the plain drain lost --first: %v", (*calls)[0].args)
	}
}

// A later note that cannot be rewritten must not hide the earlier rewrite from
// the owned set: TryLinkArchiveToSessions returns the partial result with its
// error, the hook warns, still owns and counts what it rewrote, and writes no
// back-link (the canonical note is not known to be complete).
func TestRun_SessionEndPartialLinkStillOwnsTheNotesItRewrote(t *testing.T) {
	vaultRoot, cwd, transcriptPath, claimDir := hookSpawnFixture(t)
	v := storage.NewVault(vaultRoot)
	// A friction breakdown keeps the rescoring step from touching (and, for the
	// locked note, blocking on) these notes: only the link step is under test.
	meta := storage.SessionMeta{Date: "2026-12-16", ArchiveSessionID: "test-session", Tag: "implementation",
		Breakdown: &storage.FrictionBreakdown{}}
	meta.Title = "first wrap"
	first, err := v.WriteSessionRef("test-project", meta, "one\n")
	if err != nil {
		t.Fatal(err)
	}
	meta.Title = "second wrap"
	second, err := v.WriteSessionRef("test-project", meta, "two\n")
	if err != nil {
		t.Fatal(err)
	}
	if first.NotePath >= second.NotePath {
		t.Fatalf("fixture: %s must sort before %s", first.NotePath, second.NotePath)
	}
	gitVaultAt(t, vaultRoot)
	release, err := vaultlock.Acquire(vaultRoot, filepath.Join(vaultRoot, filepath.FromSlash(second.NotePath)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()
	launch, calls := childEmulator(t, vaultRoot)

	res, err := Run(context.Background(), Payload{
		SessionID: "test-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "SessionEnd",
	}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "t", ClaimDir: claimDir, Launch: launch})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.LinkedNotes != 1 {
		t.Errorf("LinkedNotes = %d, want 1 (the one note this run rewrote)", res.LinkedNotes)
	}
	if len(*calls) != 1 {
		t.Fatalf("launches = %d, want 1", len(*calls))
	}
	owned := ownedArgs((*calls)[0])
	if !slices.Contains(owned, first.NotePath) {
		t.Errorf("--owned = %v, want the rewritten first note %s", owned, first.NotePath)
	}
	if slices.Contains(owned, second.NotePath) {
		t.Errorf("--owned carries %s, whose rewrite failed", second.NotePath)
	}
	committed := strings.Split(gitOut(t, vaultRoot, "show", "--name-only", "--format=", "HEAD"), "\n")
	if !slices.Contains(committed, first.NotePath) {
		t.Errorf("HEAD files = %v, want the first note", committed)
	}
	if slices.Contains(committed, second.NotePath) {
		t.Errorf("HEAD carries %s", second.NotePath)
	}
	manifests, _ := filepath.Glob(filepath.Join(vaultRoot, "Projects", "test-project", "transcripts", "*.manifest.json"))
	if len(manifests) != 1 {
		t.Fatalf("manifests = %v", manifests)
	}
	m, err := archive.ReadManifest(manifests[0])
	if err != nil {
		t.Fatal(err)
	}
	if m.VaultRelSessionNote == first.NotePath || m.VaultRelSessionNote == second.NotePath {
		t.Errorf("back-link = %q: written although the link step failed", m.VaultRelSessionNote)
	}
}
