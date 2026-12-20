// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package codexhook

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitenv.SafeGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func putFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gitVault is an initialised vault that is also a committed git repo.
func gitVault(t *testing.T, slug string) string {
	t.Helper()
	root := t.TempDir()
	testutil.InitProject(t, root, slug)
	gitIn(t, root, "init", "-q", "-b", "main")
	gitIn(t, root, "config", "user.email", "test@example.com")
	gitIn(t, root, "config", "user.name", "Test")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "--allow-empty", "-m", "seed")
	return root
}

// The Codex hook runs NO git: after a full SessionEnd the vault HEAD has not
// moved, the owned list rides the launch argv, and the child's commit step
// (storage.CommitOwnedCaptureArtifacts over that list) then commits exactly it
// and the run adds nothing to tidy's Swept.
func TestSessionEndHandsOffAndTheChildCommitsExactlyWhatItWrote(t *testing.T) {
	root := gitVault(t, "demo")
	v := storage.NewVault(root)
	cwd := markedCwd(t, "demo")
	// Foreign dirt tidy would sweep, and a stray file.
	foreignNote := "Projects/demo/sessions/2026-12-16-foreign-01.md"
	putFile(t, root, foreignNote, "foreign\n")
	putFile(t, root, "stray.txt", "x\n")
	before, err := storage.TidyScan(root)
	if err != nil {
		t.Fatal(err)
	}
	head := gitIn(t, root, "rev-parse", "HEAD")

	var out bytes.Buffer
	launcher := &recordingLauncher{out: &out}
	source := writeTranscript(t, []byte("{\"codex_record\":\"x\"}\n"))
	if err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_commit", TranscriptPath: source, CWD: cwd}, v, "demo", &out,
		Options{Launch: launcher.launch}); err != nil {
		t.Fatal(err)
	}
	if gitIn(t, root, "rev-parse", "HEAD") != head {
		t.Fatal("the hook committed in-process; the commit belongs to the detached child")
	}
	owned := ownedFlagValues(launcher.args)
	if len(owned) == 0 {
		t.Fatalf("no --owned in %v", launcher.args)
	}

	res, err := storage.CommitOwnedCaptureArtifacts(root, owned)
	if err != nil || !res.Committed {
		t.Fatalf("child commit: res=%+v err=%v", res, err)
	}
	after, err := storage.TidyScan(root)
	if err != nil {
		t.Fatal(err)
	}
	was := map[string]bool{}
	for _, p := range before.Swept {
		was[p] = true
	}
	for _, p := range after.Swept {
		if !was[p] {
			t.Errorf("the run left %q in Swept", p)
		}
	}
	if !slices.Contains(after.Swept, foreignNote) {
		t.Errorf("foreign dirt %q was swept: %v", foreignNote, after.Swept)
	}
	if !strings.Contains(gitIn(t, root, "status", "--porcelain", "-uall"), "stray.txt") {
		t.Error("stray.txt was committed")
	}
	for _, f := range strings.Split(gitIn(t, root, "show", "--name-only", "--format=", "HEAD"), "\n") {
		if f != "" && !slices.Contains(owned, f) {
			t.Errorf("HEAD carries %q, which this hook did not write", f)
		}
	}
}

// D3-F1: the receipt writer returns a POPULATED ref beside an error when the
// note upsert landed and the link step did not. That note is this run's write,
// so it is owned (and handed to the receipt child) even though the call
// failed.
func TestSessionEndKeepsAPartialReceiptRef(t *testing.T) {
	root := gitVault(t, "demo")
	v := storage.NewVault(root)
	cwd := markedCwd(t, "demo")
	const note = "Projects/demo/sessions/2026-12-17-partial-01.md"
	old := writeReceipt
	writeReceipt = func(_ *storage.Vault, _, _, _ string) (storage.SessionRef, []string, error) {
		return storage.SessionRef{NotePath: note}, nil, errors.New("link step failed after the note landed")
	}
	defer func() { writeReceipt = old }()
	var out bytes.Buffer
	launcher := &recordingLauncher{out: &out}
	source := writeTranscript(t, []byte("{\"codex_record\":\"x\"}\n"))
	err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_partial", TranscriptPath: source, CWD: cwd}, v, "demo", &out,
		Options{Launch: launcher.launch})
	if err == nil {
		t.Fatal("a failed receipt must still return its error")
	}
	// A failed receipt hands the session to the drain child WITH the receipt
	// directive (and --first: the child writes the note before it ingests), not
	// to a --commit-only child that would commit a bare pair and write nothing.
	if launcher.calls != 1 || slices.Contains(launcher.args, "--commit-only") ||
		!slices.Contains(launcher.args, "--first") || !slices.Contains(launcher.args, "--receipt-manifest") {
		t.Fatalf("want one receipt-hand-off launch, got calls=%d args=%v", launcher.calls, launcher.args)
	}
	if owned := ownedFlagValues(launcher.args); !slices.Contains(owned, note) {
		t.Fatalf("--owned = %v, want the partial receipt note %s", owned, note)
	}
}

// With nothing archived there is nothing owned: no launch at all.
func TestSessionEndArchiveFailureLaunchesNothing(t *testing.T) {
	root := gitVault(t, "demo")
	v := storage.NewVault(root)
	cwd := markedCwd(t, "demo")
	var out bytes.Buffer
	launcher := &recordingLauncher{out: &out}
	if err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_none", TranscriptPath: root + "/no-such-transcript", CWD: cwd}, v, "demo", &out,
		Options{Launch: launcher.launch}); err == nil {
		t.Fatal("want an error")
	}
	if launcher.calls != 0 {
		t.Fatalf("launched %d children with nothing written", launcher.calls)
	}
}

// C1-B2: a second Codex-session note (an MCP wrap note, here) that the receipt's
// link step re-points at the archive is this hook's write too. It rides --owned
// and the child commit carries it; leaving it out would leave it as tidy dirt.
func TestSessionEndOwnsAndTheChildCommitsANoteTheLinkStepRepointed(t *testing.T) {
	root := t.TempDir()
	testutil.InitProject(t, root, "demo")
	v := storage.NewVault(root)
	wrap, err := v.WriteSessionRef("demo", storage.SessionMeta{Date: "2026-12-16", ArchiveSessionID: "thr_wrap", Host: storage.HostCodex,
		HostSource: storage.HostSourceDerived, Tag: "implementation", Summary: "wrap"}, "wrap note")
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "init", "-q", "-b", "main")
	gitIn(t, root, "config", "user.email", "test@example.com")
	gitIn(t, root, "config", "user.name", "Test")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "-m", "seed with the wrap note")

	cwd := markedCwd(t, "demo")
	var out bytes.Buffer
	launcher := &recordingLauncher{out: &out}
	source := writeTranscript(t, []byte("{\"codex_record\":\"x\"}\n"))
	if err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_wrap", TranscriptPath: source, CWD: cwd}, v, "demo", &out,
		Options{Launch: launcher.launch}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gitIn(t, root, "status", "--porcelain"), wrap.NotePath) {
		t.Fatalf("fixture: the link step did not re-point %s", wrap.NotePath)
	}
	owned := ownedFlagValues(launcher.args)
	if !slices.Contains(owned, wrap.NotePath) {
		t.Fatalf("--owned = %v, want the re-pointed wrap note %s", owned, wrap.NotePath)
	}
	res, err := storage.CommitOwnedCaptureArtifacts(root, owned)
	if err != nil || !res.Committed {
		t.Fatalf("child commit: res=%+v err=%v", res, err)
	}
	if !slices.Contains(strings.Split(gitIn(t, root, "show", "--name-only", "--format=", "HEAD"), "\n"), wrap.NotePath) {
		t.Fatal("the child commit does not carry the re-pointed wrap note")
	}
	if strings.Contains(gitIn(t, root, "status", "--porcelain"), wrap.NotePath) {
		t.Fatal("the re-pointed wrap note is still dirty")
	}
}

// The Codex receipt's link step rewrites a first wrap note, then fails on a
// second it cannot lock. The first note is still this hook's write: it rides
// --owned beside the receipt, and the child commit carries it.
func TestSessionEndOwnsTheNotesALinkStepRewroteBeforeFailing(t *testing.T) {
	root := t.TempDir()
	testutil.InitProject(t, root, "demo")
	v := storage.NewVault(root)
	meta := storage.SessionMeta{Date: "2026-12-16", ArchiveSessionID: "thr_partial", Host: storage.HostCodex,
		HostSource: storage.HostSourceDerived, Tag: "implementation"}
	meta.Title = "first"
	first, err := v.WriteSessionRef("demo", meta, "one")
	if err != nil {
		t.Fatal(err)
	}
	meta.Title = "second"
	second, err := v.WriteSessionRef("demo", meta, "two")
	if err != nil {
		t.Fatal(err)
	}
	if first.NotePath >= second.NotePath {
		t.Fatalf("fixture: %s must sort before %s", first.NotePath, second.NotePath)
	}
	gitIn(t, root, "init", "-q", "-b", "main")
	gitIn(t, root, "config", "user.email", "test@example.com")
	gitIn(t, root, "config", "user.name", "Test")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "-m", "seed")
	release, err := vaultlock.Acquire(root, filepath.Join(root, filepath.FromSlash(second.NotePath)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()

	cwd := markedCwd(t, "demo")
	var out bytes.Buffer
	launcher := &recordingLauncher{out: &out}
	source := writeTranscript(t, []byte("{\"codex_record\":\"x\"}\n"))
	if err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_partial", TranscriptPath: source, CWD: cwd}, v, "demo", &out,
		Options{Launch: launcher.launch}); err == nil {
		t.Fatal("want the receipt's link failure reported")
	}
	if launcher.calls != 1 {
		t.Fatalf("launches = %d, want 1", launcher.calls)
	}
	owned := ownedFlagValues(launcher.args)
	if !slices.Contains(owned, first.NotePath) {
		t.Fatalf("--owned = %v, want the rewritten first note %s", owned, first.NotePath)
	}
	if slices.Contains(owned, second.NotePath) {
		t.Fatalf("--owned carries %s, whose rewrite failed", second.NotePath)
	}
	if res, err := storage.CommitOwnedCaptureArtifacts(root, owned); err != nil || !res.Committed {
		t.Fatalf("child commit: res=%+v err=%v", res, err)
	}
	if !slices.Contains(strings.Split(gitIn(t, root, "show", "--name-only", "--format=", "HEAD"), "\n"), first.NotePath) {
		t.Fatal("the child commit does not carry the first note")
	}
}
