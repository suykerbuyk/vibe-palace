// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package hook

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// seedUnscoredPair writes two notes of the hook's session WITHOUT a friction
// breakdown, so SessionEnd's rescoring really tries them.
func seedUnscoredPair(t *testing.T, vaultRoot string) (first, second storage.SessionRef) {
	t.Helper()
	v := storage.NewVault(vaultRoot)
	meta := storage.SessionMeta{Date: "2026-12-16", ArchiveSessionID: "test-session", Tag: "implementation", Title: "first wrap"}
	first, err := v.WriteSessionRef("test-project", meta, "one\n")
	if err != nil {
		t.Fatal(err)
	}
	meta.Title = "second wrap"
	second, err = v.WriteSessionRef("test-project", meta, "two\n")
	if err != nil {
		t.Fatal(err)
	}
	if first.NotePath >= second.NotePath {
		t.Fatalf("fixture: %s must sort before %s", first.NotePath, second.NotePath)
	}
	return first, second
}

// runWithin runs the hook in a goroutine and fails (after releasing whatever the
// test holds, so nothing stays hung) if it does not return within 10 s.
func runWithin(t *testing.T, release func(), payload Payload, opts RunOptions) (*Result, error) {
	t.Helper()
	type out struct {
		res *Result
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := Run(context.Background(), payload, opts)
		done <- out{res, err}
	}()
	select {
	case o := <-done:
		return o.res, o.err
	case <-time.After(10 * time.Second):
		release()
		<-done
		t.Fatal("the hook blocked: friction rescoring waited on a lock")
		return nil, nil
	}
}

func rescoreWarns(buf *bytes.Buffer) int {
	n := 0
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, "friction rescoring") {
			n++
		}
	}
	return n
}

// A note held by another writer must not stall SessionEnd: the rescore skips it,
// the hook returns, and the other artifacts are still handed off.
func TestRun_SessionEndRescoringSkipsANoteLockedByAnotherWriter(t *testing.T) {
	vaultRoot, cwd, transcriptPath, claimDir := hookSpawnFixture(t)
	first, second := seedUnscoredPair(t, vaultRoot)
	gitVaultAt(t, vaultRoot)
	secondPath := filepath.Join(vaultRoot, filepath.FromSlash(second.NotePath))
	before, err := os.ReadFile(secondPath)
	if err != nil {
		t.Fatal(err)
	}
	release, err := vaultlock.Acquire(vaultRoot, secondPath)
	if err != nil {
		t.Fatal(err)
	}
	var released bool
	rel := func() {
		if !released {
			released = true
			_ = release()
		}
	}
	defer rel()
	warns := captureWarn(t)
	launch, calls := childEmulator(t, vaultRoot)

	res, err := runWithin(t, rel, Payload{
		SessionID: "test-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "SessionEnd",
	}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "t", ClaimDir: claimDir, Launch: launch})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ArchivePath == "" || len(*calls) != 1 {
		t.Fatalf("archive=%q launches=%d", res.ArchivePath, len(*calls))
	}
	owned := ownedArgs((*calls)[0])
	if !slices.Contains(owned, first.NotePath) {
		t.Errorf("--owned = %v, want the scored first note %s", owned, first.NotePath)
	}
	if slices.Contains(owned, second.NotePath) {
		t.Errorf("--owned carries the skipped note %s", second.NotePath)
	}
	if got, _ := os.ReadFile(secondPath); !bytes.Equal(got, before) {
		t.Error("the locked note changed")
	}
	if res.FrictionScored != 1 {
		t.Errorf("FrictionScored = %d, want 1", res.FrictionScored)
	}
	if n := rescoreWarns(warns); n != 1 {
		t.Errorf("rescoring Warns = %d, want exactly 1 (hook owns the Warn)\n%s", n, warns.String())
	}
}

// The sessions-directory lock held by another writer also must not stall the
// hook. The claim sentinel is seeded so the hook stops at the claim gate and
// never reaches the capture's blocking UpsertSessionByKey: this isolates the
// rescoring step.
func TestRun_SessionEndRescoringSkipsWhenTheSessionsDirIsLocked(t *testing.T) {
	vaultRoot, cwd, transcriptPath, claimDir := hookSpawnFixture(t)
	first, second := seedUnscoredPair(t, vaultRoot)
	gitVaultAt(t, vaultRoot)
	if err := WriteClaim(claimDir, "test-session", "n1"); err != nil {
		t.Fatal(err)
	}
	dir, err := storage.NewVault(vaultRoot).SessionDir("test-project")
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := os.ReadFile(filepath.Join(vaultRoot, filepath.FromSlash(first.NotePath)))
	b2, _ := os.ReadFile(filepath.Join(vaultRoot, filepath.FromSlash(second.NotePath)))
	release, err := vaultlock.Acquire(vaultRoot, dir)
	if err != nil {
		t.Fatal(err)
	}
	var released bool
	rel := func() {
		if !released {
			released = true
			_ = release()
		}
	}
	defer rel()
	warns := captureWarn(t)
	launch, _ := childEmulator(t, vaultRoot)

	res, err := runWithin(t, rel, Payload{
		SessionID: "test-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "SessionEnd",
	}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "t", ClaimDir: claimDir, Launch: launch})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.ClaimedSkip {
		t.Error("the run did not stop at the claim gate")
	}
	if res.FrictionScored != 0 {
		t.Errorf("FrictionScored = %d, want 0 under a held directory lock", res.FrictionScored)
	}
	a1, _ := os.ReadFile(filepath.Join(vaultRoot, filepath.FromSlash(first.NotePath)))
	a2, _ := os.ReadFile(filepath.Join(vaultRoot, filepath.FromSlash(second.NotePath)))
	if !bytes.Equal(a1, b1) || !bytes.Equal(a2, b2) {
		t.Error("a note changed although the directory lock was held")
	}
	if n := rescoreWarns(warns); n != 1 {
		t.Errorf("rescoring Warns = %d, want exactly 1\n%s", n, warns.String())
	}
}

// S1-F1: a refused note must not hide the notes that WERE scored: they are owned
// and counted, and the refused note stays byte-identical.
func TestRun_SessionEndPartialRescoringOwnsAndCountsWhatItScored(t *testing.T) {
	vaultRoot, cwd, transcriptPath, claimDir := hookSpawnFixture(t)
	first, second := seedUnscoredPair(t, vaultRoot)
	firstPath := filepath.Join(vaultRoot, filepath.FromSlash(first.NotePath))
	data, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(data[4:], []byte("\n---\n")) + 4
	raw := append(append(append([]byte{}, data[:i]...), []byte("\nsummary: |+\n  one line\n\n")...), data[i+1:]...)
	if err := os.WriteFile(firstPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	gitVaultAt(t, vaultRoot)
	warns := captureWarn(t)
	launch, calls := childEmulator(t, vaultRoot)

	res, err := Run(context.Background(), Payload{
		SessionID: "test-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "SessionEnd",
	}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "t", ClaimDir: claimDir, Launch: launch})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.FrictionScored != 1 {
		t.Errorf("FrictionScored = %d, want 1 (the partial work)", res.FrictionScored)
	}
	if len(*calls) != 1 {
		t.Fatalf("launches = %d", len(*calls))
	}
	owned := ownedArgs((*calls)[0])
	if !slices.Contains(owned, second.NotePath) {
		t.Errorf("--owned = %v, want the scored note %s", owned, second.NotePath)
	}
	if slices.Contains(owned, first.NotePath) {
		t.Errorf("--owned carries the refused note %s", first.NotePath)
	}
	if got, _ := os.ReadFile(firstPath); !bytes.Equal(got, raw) {
		t.Error("the normalizing note changed on disk")
	}
	if n := rescoreWarns(warns); n != 1 {
		t.Errorf("rescoring Warns = %d, want exactly 1\n%s", n, warns.String())
	}
}
