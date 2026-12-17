// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	ccManifest = "Projects/p/transcripts/2026-12-17-s1.manifest.json"
	ccBlob     = "Projects/p/transcripts/2026-12-17-s1.jsonl.zst"
	ccNote     = "Projects/p/sessions/2026-12-17-s1-01.md"
)

// ccVault is a git vault with project p initialised and committed.
func ccVault(t *testing.T) string {
	t.Helper()
	dir := initTestRepo(t)
	writeFile(t, dir, "Projects/p/resume.md", "p\n")
	writeFile(t, dir, "Projects/p/sessions/2026-12-16-old-01.md", "old\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "seed")
	return dir
}

func ccWriteOwned(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, dir, ccManifest, "{}\n")
	writeFile(t, dir, ccBlob, "zst\n")
	writeFile(t, dir, ccNote, "note\n")
}

func ccHeadFiles(t *testing.T, dir string) []string {
	t.Helper()
	out := gitRun(t, dir, "show", "--name-only", "--format=", "HEAD")
	var files []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if l != "" {
			files = append(files, l)
		}
	}
	return files
}

func TestCommitOwnedCaptureArtifacts_CommitsExactlyTheOwnedList(t *testing.T) {
	dir := ccVault(t)
	ccWriteOwned(t, dir)
	// Foreign dirt that tidy WOULD sweep, and plain unowned dirt.
	writeFile(t, dir, "Projects/p/sessions/2026-12-17-other-01.md", "foreign note\n")
	writeFile(t, dir, "Projects/p/transcripts/2026-12-17-other.manifest.json", "{}\n")
	writeFile(t, dir, "Projects/p/transcripts/2026-12-17-other.jsonl.zst", "z\n")
	writeFile(t, dir, "stray.txt", "x\n")

	before, err := TidyScan(dir)
	if err != nil {
		t.Fatal(err)
	}
	res, err := CommitOwnedCaptureArtifacts(dir, []string{ccManifest, ccBlob, ccNote})
	if err != nil {
		t.Fatalf("CommitOwnedCaptureArtifacts: %v", err)
	}
	if !res.Committed || res.CommitSHA == "" {
		t.Fatalf("not committed: %+v", res)
	}
	got := map[string]bool{}
	for _, f := range ccHeadFiles(t, dir) {
		got[f] = true
	}
	if len(got) != 3 || !got[ccManifest] || !got[ccBlob] || !got[ccNote] {
		t.Fatalf("HEAD files = %v, want exactly the owned three", got)
	}
	after, err := TidyScan(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The run adds nothing to Swept and only ever removes owned paths.
	was := map[string]bool{}
	for _, p := range before.Swept {
		was[p] = true
	}
	for _, p := range after.Swept {
		if !was[p] {
			t.Errorf("the run added %q to Swept", p)
		}
	}
	for _, p := range []string{"Projects/p/sessions/2026-12-17-other-01.md", "Projects/p/transcripts/2026-12-17-other.manifest.json"} {
		found := false
		for _, q := range after.Swept {
			found = found || q == p
		}
		if !found {
			t.Errorf("foreign dirt %q was swept or lost", p)
		}
	}
	if st := gitRun(t, dir, "status", "--porcelain", "-uall"); !strings.Contains(st, "stray.txt") {
		t.Errorf("unowned stray.txt is not dirty any more: %q", st)
	}
}

func TestCommitOwnedCaptureArtifacts_ValidationDropsWhatTidyWouldNotSweep(t *testing.T) {
	dir := ccVault(t)
	ccWriteOwned(t, dir)
	writeFile(t, dir, "stray.txt", "x\n")
	writeFile(t, dir, "Projects/p/resume.md", "edited\n")
	long := make([]string, 0, 80)
	for i := 0; i < 80; i++ {
		long = append(long, "Projects/p/sessions/none-"+strings.Repeat("x", i%5)+".md")
	}
	owned := append([]string{
		"stray.txt", "Projects/p/resume.md", "/etc/passwd", "../x/y.md",
		"Projects/p/sessions/../resume.md", "Projects/p/*", "Projects/p/sessions/[a].md",
		"Projects/p/transcripts/", `Projects\p\sessions\x.md`, "",
		ccNote,
	}, long...)
	res, err := CommitOwnedCaptureArtifacts(dir, owned)
	if err != nil {
		t.Fatalf("CommitOwnedCaptureArtifacts: %v", err)
	}
	if got := ccHeadFiles(t, dir); len(got) != 1 || got[0] != ccNote {
		t.Fatalf("HEAD files = %v, want only the note", got)
	}
	if len(res.Rejected) == 0 {
		t.Fatal("no rejects reported")
	}
	st := gitRun(t, dir, "status", "--porcelain", "-uall")
	for _, want := range []string{"stray.txt", "Projects/p/resume.md", ccManifest, ccBlob} {
		if !strings.Contains(st, want) {
			t.Errorf("%q should still be dirty: %q", want, st)
		}
	}
}

func TestCommitOwnedCaptureArtifacts_LiteralPathspecs(t *testing.T) {
	dir := ccVault(t)
	writeFile(t, dir, "Projects/p/sessions/a.md", "a\n")
	writeFile(t, dir, "Projects/p/sessions/b.md", "b\n")
	// "*" never reaches git as a glob (validation rejects it), and even a
	// bracket-free literal name matches only itself.
	if _, err := CommitOwnedCaptureArtifacts(dir, []string{"Projects/p/sessions/a.md"}); err != nil {
		t.Fatal(err)
	}
	if got := ccHeadFiles(t, dir); len(got) != 1 || got[0] != "Projects/p/sessions/a.md" {
		t.Fatalf("HEAD files = %v", got)
	}
	if !strings.Contains(gitRun(t, dir, "status", "--porcelain", "-uall"), "sessions/b.md") {
		t.Fatal("b.md was swept")
	}
}

func TestCommitOwnedCaptureArtifacts_AlreadyCommittedIsANoOp(t *testing.T) {
	dir := ccVault(t)
	ccWriteOwned(t, dir)
	if _, err := TidyVault(dir, false); err != nil {
		t.Fatal(err)
	}
	head := gitRun(t, dir, "rev-parse", "HEAD")
	res, err := CommitOwnedCaptureArtifacts(dir, []string{ccManifest, ccBlob, ccNote})
	if err != nil {
		t.Fatal(err)
	}
	if res.Committed || gitRun(t, dir, "rev-parse", "HEAD") != head {
		t.Fatalf("an already-committed list made a commit: %+v", res)
	}
}

func TestCommitOwnedCaptureArtifacts_ASweptClassPathOutsideTheListIsNotTaken(t *testing.T) {
	dir := ccVault(t)
	ccWriteOwned(t, dir)
	if _, err := CommitOwnedCaptureArtifacts(dir, []string{ccNote}); err != nil {
		t.Fatal(err)
	}
	if got := ccHeadFiles(t, dir); len(got) != 1 || got[0] != ccNote {
		t.Fatalf("HEAD files = %v, want only the note", got)
	}
}

func TestCommitOwnedCaptureArtifacts_LoneBlobIsDeferredNotCommitted(t *testing.T) {
	dir := ccVault(t)
	writeFile(t, dir, ccBlob, "zst\n") // manifest not on disk
	head := gitRun(t, dir, "rev-parse", "HEAD")
	res, err := CommitOwnedCaptureArtifacts(dir, []string{ccBlob})
	if err != nil {
		t.Fatal(err)
	}
	if res.Committed || gitRun(t, dir, "rev-parse", "HEAD") != head {
		t.Fatalf("a lone blob was committed: %+v", res)
	}
}

func TestCommitOwnedCaptureArtifacts_SkipsWhileAForeignOperationIsInProgress(t *testing.T) {
	dir := ccVault(t)
	ccWriteOwned(t, dir)
	head := gitRun(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, ".git", "MERGE_HEAD"), []byte(head+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	indexBefore, _ := os.ReadFile(filepath.Join(dir, ".git", "index"))
	res, err := CommitOwnedCaptureArtifacts(dir, []string{ccManifest, ccBlob, ccNote})
	if err != nil {
		t.Fatalf("a foreign operation must be a skip, not an error: %v", err)
	}
	if res.Committed || res.Skipped == "" {
		t.Fatalf("result = %+v, want a skip", res)
	}
	indexAfter, _ := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if string(indexBefore) != string(indexAfter) {
		t.Fatal("the index changed")
	}
	// A rebase directory is also foreign (git itself does not guard it).
	_ = os.Remove(filepath.Join(dir, ".git", "MERGE_HEAD"))
	if err := os.MkdirAll(filepath.Join(dir, ".git", "rebase-merge"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err = CommitOwnedCaptureArtifacts(dir, []string{ccManifest, ccBlob, ccNote})
	if err != nil || res.Committed || res.Skipped == "" {
		t.Fatalf("rebase: res=%+v err=%v", res, err)
	}
}

func TestCommitOwnedCaptureArtifacts_GitDisabledAndOptOutSkip(t *testing.T) {
	dir := ccVault(t)
	ccWriteOwned(t, dir)
	cfg, err := VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"git_disabled": "git_enabled = false\n",
		"opted_out":    "commit_capture_artifacts = false\n",
	} {
		if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		head := gitRun(t, dir, "rev-parse", "HEAD")
		res, err := CommitOwnedCaptureArtifacts(dir, []string{ccManifest, ccBlob, ccNote})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Committed || res.Skipped == "" || gitRun(t, dir, "rev-parse", "HEAD") != head {
			t.Fatalf("%s: res=%+v", name, res)
		}
	}
	// An unreadable switch is an error, never a silent commit.
	if err := os.WriteFile(cfg, []byte("commit_capture_artifacts = \"no\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err := CommitOwnedCaptureArtifacts(dir, []string{ccManifest, ccBlob, ccNote}); err == nil || res.Committed {
		t.Fatalf("unreadable switch: res=%+v err=%v", res, err)
	}
}

func TestHostCommitCaptureArtifacts_DefaultsOn(t *testing.T) {
	initTestRepo(t) // isolates HOME/XDG
	on, err := HostCommitCaptureArtifacts()
	if err != nil || !on {
		t.Fatalf("no config: on=%v err=%v", on, err)
	}
}

// D2-F1 pin: the D/R/C filter reads the scoped status before the commit takes
// the root lock, so a tracked owned path deleted after that scan is committed
// as a deletion. It is the same owned path, and nothing foreign rides along.
func TestCommitOwnedCaptureArtifacts_DeleteAfterScanIsCommittedAsOwnedDeletion(t *testing.T) {
	dir := ccVault(t)
	writeFile(t, dir, ccNote, "note\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "note tracked")
	writeFile(t, dir, ccNote, "note edited\n") // dirty: passes the scan
	writeFile(t, dir, "stray.txt", "x\n")
	old := captureCommitAfterScanHook
	captureCommitAfterScanHook = func() {
		if err := os.Remove(filepath.Join(dir, filepath.FromSlash(ccNote))); err != nil {
			t.Error(err)
		}
	}
	defer func() { captureCommitAfterScanHook = old }()
	if _, err := CommitOwnedCaptureArtifacts(dir, []string{ccNote}); err != nil {
		t.Fatal(err)
	}
	if out := gitRun(t, dir, "show", "--name-status", "--format=", "HEAD"); strings.TrimSpace(out) != "D\t"+ccNote {
		t.Fatalf("HEAD = %q, want only the deletion of the owned note", out)
	}
	if !strings.Contains(gitRun(t, dir, "status", "--porcelain", "-uall"), "stray.txt") {
		t.Fatal("foreign dirt was committed")
	}
}

// The D filter at scan time: a deletion made BEFORE the scan is skipped.
func TestCommitOwnedCaptureArtifacts_DeletionAtScanTimeIsSkipped(t *testing.T) {
	dir := ccVault(t)
	if err := os.Remove(filepath.Join(dir, "Projects/p/sessions/2026-12-16-old-01.md")); err != nil {
		t.Fatal(err)
	}
	head := gitRun(t, dir, "rev-parse", "HEAD")
	res, err := CommitOwnedCaptureArtifacts(dir, []string{"Projects/p/sessions/2026-12-16-old-01.md"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Committed || gitRun(t, dir, "rev-parse", "HEAD") != head {
		t.Fatalf("a scan-time deletion was committed: %+v", res)
	}
}

// D2-F2: the project departed between the hook's launch and the child. The
// commit core refuses (before staging); the child path reports and exits 0.
func TestCommitOwnedCaptureArtifacts_DepartedProjectIsRefusedBeforeStaging(t *testing.T) {
	dir := departedFixture(t)
	writeFile(t, dir, "Projects/p/sessions/2026-12-17-s1-01.md", "late note\n")
	writeFile(t, dir, "Projects/p/transcripts/2026-12-17-s1.manifest.json", "{}\n")
	writeFile(t, dir, "Projects/p/transcripts/2026-12-17-s1.jsonl.zst", "z\n")
	idx := filepath.Join(dir, ".git", "index")
	before, _ := os.ReadFile(idx)
	head := gitRun(t, dir, "rev-parse", "HEAD")
	res, err := CommitOwnedCaptureArtifacts(dir, []string{
		"Projects/p/sessions/2026-12-17-s1-01.md",
		"Projects/p/transcripts/2026-12-17-s1.manifest.json",
		"Projects/p/transcripts/2026-12-17-s1.jsonl.zst",
	})
	if err == nil {
		t.Fatalf("a departed project must refuse, res=%+v", res)
	}
	if res != nil && res.Committed {
		t.Fatal("committed into a departed project")
	}
	after, _ := os.ReadFile(idx)
	if string(before) != string(after) || gitRun(t, dir, "rev-parse", "HEAD") != head {
		t.Fatal("the refusal touched the index or HEAD")
	}
}

func TestCommitOwnedCaptureArtifacts_NonexistentRootIsAnErrorNotAPanic(t *testing.T) {
	initTestRepo(t)
	res, err := CommitOwnedCaptureArtifacts(filepath.Join(t.TempDir(), "gone"), []string{ccNote})
	if err == nil || (res != nil && res.Committed) {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}
