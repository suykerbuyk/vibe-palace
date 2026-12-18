// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

const partialArchiveRel = "Projects/proj/transcripts/x.manifest.json"

// seedTwoNotes writes two notes of one archive session. The sessions glob is
// sorted, so the first seeded note is always visited first.
func seedTwoNotes(t *testing.T, v *Vault, sid string) (first, second SessionRef) {
	t.Helper()
	meta := SessionMeta{ArchiveSessionID: sid, Tag: "implementation"}
	meta.Title = "first"
	first = seedBackfillNote(t, v, "proj", meta)
	meta.Title = "second"
	second = seedBackfillNote(t, v, "proj", meta)
	if first.NotePath >= second.NotePath {
		t.Fatalf("fixture: %s must sort before %s", first.NotePath, second.NotePath)
	}
	return first, second
}

func noteBytes(t *testing.T, v *Vault, ref SessionRef) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(v.Root, filepath.FromSlash(ref.NotePath)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func noteArchive(t *testing.T, v *Vault, ref SessionRef) string {
	t.Helper()
	meta, _, err := ParseFrontmatter(noteBytes(t, v, ref))
	if err != nil {
		t.Fatal(err)
	}
	return meta.Archive
}

func updatedPaths(res ArchiveLinkResult) []string {
	var out []string
	for _, u := range res.Updated {
		out = append(out, u.NotePath)
	}
	return out
}

// A later note that cannot be written must not hide the earlier rewrite.
func TestTryLinkArchiveToSessions_PartialWriteErrorKeepsWhatItRewrote(t *testing.T) {
	v := testVault(t)
	first, second := seedTwoNotes(t, v, "partial-write")
	secondBefore := noteBytes(t, v, second)

	release, err := vaultlock.Acquire(v.Root, filepath.Join(v.Root, filepath.FromSlash(second.NotePath)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()

	res, err := v.TryLinkArchiveToSessions("proj", "partial-write", partialArchiveRel)
	if err == nil {
		t.Fatal("want an error for the locked second note")
	}
	if got := updatedPaths(res); len(got) != 1 || got[0] != first.NotePath {
		t.Fatalf("Updated = %v, want exactly [%s]", got, first.NotePath)
	}
	if noteArchive(t, v, first) != partialArchiveRel {
		t.Error("the first note was reported but is not linked on disk")
	}
	if !bytes.Equal(noteBytes(t, v, second), secondBefore) {
		t.Error("the second note changed although its write failed")
	}
}

func TestTryLinkArchiveToSessions_ReadFailureKeepsWhatItRewrote(t *testing.T) {
	v := testVault(t)
	first, second := seedTwoNotes(t, v, "partial-read")
	secondPath := filepath.Join(v.Root, filepath.FromSlash(second.NotePath))
	bad := []byte("---\narchive_session_id: partial-read\n: [unterminated\n---\nbody\n")
	if err := os.WriteFile(secondPath, bad, 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := v.TryLinkArchiveToSessions("proj", "partial-read", partialArchiveRel)
	if err == nil {
		t.Fatal("want an error for the unparseable second note")
	}
	if got := updatedPaths(res); len(got) != 1 || got[0] != first.NotePath {
		t.Fatalf("Updated = %v, want exactly [%s]", got, first.NotePath)
	}
	if got, _ := os.ReadFile(secondPath); !bytes.Equal(got, bad) {
		t.Error("the unparseable note was modified")
	}
}

// normalizingNote rewrites ref's file as raw bytes whose summary is a keep-chomp
// block scalar: it parses to a string with trailing newlines, which the
// write-side guard would repair. It asserts the fixture really does that AND
// that the note's archive differs from target, because a note that already
// carries the target is skipped before any write and would prove nothing.
func normalizingNote(t *testing.T, v *Vault, ref SessionRef, target string) []byte {
	t.Helper()
	path := filepath.Join(v.Root, filepath.FromSlash(ref.NotePath))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const close = "\n---\n"
	i := bytes.Index(data[4:], []byte(close))
	if i < 0 {
		t.Fatalf("fixture: no frontmatter terminator in %q", data)
	}
	i += 4
	raw := append(append(append([]byte{}, data[:i]...), []byte("\nsummary: |+\n  one line\n\n")...), data[i+1:]...)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	meta, _, err := ParseFrontmatter(raw)
	if err != nil {
		t.Fatalf("fixture does not parse: %v", err)
	}
	if _, fields := normalizeSessionMeta(meta); len(fields) == 0 {
		t.Fatal("fixture precondition: normalizeSessionMeta reports nothing, so the guard would not fire")
	}
	if meta.Archive == target {
		t.Fatal("fixture precondition: the note already carries the target archive, so the loop would skip it")
	}
	return raw
}

// L1-B1: a single-field linker must refuse a note whose rewrite would also alter
// prose it does not own — BEFORE the write. The flagged note is the oracle:
// byte-for-byte unchanged and never reported.
func TestTryLinkArchiveToSessions_RefusesANormalizingNoteBeforeWritingIt(t *testing.T) {
	v := testVault(t)
	first, second := seedTwoNotes(t, v, "partial-normalize")
	secondRaw := normalizingNote(t, v, second, partialArchiveRel)
	st0, _ := os.Stat(filepath.Join(v.Root, filepath.FromSlash(second.NotePath)))

	res, err := v.TryLinkArchiveToSessions("proj", "partial-normalize", partialArchiveRel)
	if err == nil || !strings.Contains(err.Error(), "YAML repair") {
		t.Fatalf("err = %v, want the would-normalize refusal", err)
	}
	if got := updatedPaths(res); len(got) != 1 || got[0] != first.NotePath {
		t.Fatalf("Updated = %v, want exactly [%s] (the flagged note must not be reported)", got, first.NotePath)
	}
	if noteArchive(t, v, first) != partialArchiveRel {
		t.Error("the first note was reported but is not linked on disk")
	}
	if !bytes.Equal(noteBytes(t, v, second), secondRaw) {
		t.Fatal("the flagged note's bytes changed: the refusal came after the write")
	}
	if st1, _ := os.Stat(filepath.Join(v.Root, filepath.FromSlash(second.NotePath))); !st1.ModTime().Equal(st0.ModTime()) {
		t.Error("the flagged note's mtime changed")
	}
}

func TestTryLinkArchiveToSessions_NormalizingNoteFirstLeavesEverythingUntouched(t *testing.T) {
	v := testVault(t)
	first, second := seedTwoNotes(t, v, "partial-normalize-first")
	firstRaw := normalizingNote(t, v, first, partialArchiveRel)
	secondBefore := noteBytes(t, v, second)

	res, err := v.TryLinkArchiveToSessions("proj", "partial-normalize-first", partialArchiveRel)
	if err == nil || !strings.Contains(err.Error(), "YAML repair") {
		t.Fatalf("err = %v, want the would-normalize refusal", err)
	}
	if len(res.Updated) != 0 {
		t.Fatalf("Updated = %v, want empty", updatedPaths(res))
	}
	if !bytes.Equal(noteBytes(t, v, first), firstRaw) || !bytes.Equal(noteBytes(t, v, second), secondBefore) {
		t.Fatal("a note changed although the first one refused")
	}
}

// Errors raised before the loop touch nothing, so they still return the zero value.
func TestTryLinkArchiveToSessions_PreLoopErrorsReturnEmpty(t *testing.T) {
	v := testVault(t)
	seedTwoNotes(t, v, "preloop")
	for name, c := range map[string][2]string{"empty id": {"", partialArchiveRel}, "empty archive": {"preloop", ""}} {
		res, err := v.TryLinkArchiveToSessions("proj", c[0], c[1])
		if err == nil || res.Found || len(res.Updated) != 0 {
			t.Errorf("%s: res=%+v err=%v, want the zero result and an error", name, res, err)
		}
	}
	dir, _ := v.SessionDir("proj")
	release, err := vaultlock.Acquire(v.Root, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()
	if res, err := v.TryLinkArchiveToSessions("proj", "preloop", partialArchiveRel); err == nil || len(res.Updated) != 0 {
		t.Errorf("dir lock held: res=%+v err=%v", res, err)
	}
}

// The shared upsert writer OWNS its prose: it still normalizes and writes, and
// reports what it repaired. The link path's refusal must not leak into it.
func TestTryUpsertSessionByKey_StillNormalizesAndWrites(t *testing.T) {
	v := testVault(t)
	meta := SessionMeta{Date: "2026-07-16", SessionKey: "k-normalize", Summary: "\n\nlead and trail\n\n", Tag: "implementation"}
	ref, _, err := v.TryUpsertSessionByKey("proj", "k-normalize", meta, "body\n", nil)
	if err != nil {
		t.Fatalf("TryUpsertSessionByKey: %v", err)
	}
	if len(ref.Normalized) == 0 {
		t.Fatal("Normalized is empty: the shared writer stopped reporting what it repaired")
	}
	got, _, err := ParseFrontmatter(noteBytes(t, v, ref))
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary != "lead and trail" {
		t.Fatalf("summary on disk = %q, want the normalized value", got.Summary)
	}
}
