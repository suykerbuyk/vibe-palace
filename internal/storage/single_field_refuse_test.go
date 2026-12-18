// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// The single-field writers (friction scoring, BackfillArchiveLink, the dedupe
// relink) must refuse a note whose rewrite would also normalize prose they do
// not own BEFORE any write: the refused note is the oracle, byte-for-byte and
// mtime unchanged.

const sfArchiveRel = "Projects/proj/transcripts/sf.manifest.json"

func notePath(v *Vault, ref SessionRef) string {
	return filepath.Join(v.Root, filepath.FromSlash(ref.NotePath))
}

func mtimeOf(t *testing.T, path string) time.Time {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.ModTime()
}

func requireUnchanged(t *testing.T, v *Vault, ref SessionRef, raw []byte, mt time.Time) {
	t.Helper()
	if !bytes.Equal(noteBytes(t, v, ref), raw) {
		t.Errorf("%s changed on disk although its write was refused", ref.NotePath)
	}
	if !mtimeOf(t, notePath(v, ref)).Equal(mt) {
		t.Errorf("%s was rewritten (mtime moved)", ref.NotePath)
	}
}

// seedCallerKeyed writes two same-key caller-keyed notes (first sorts first).
func seedCallerKeyed(t *testing.T, v *Vault, sid string) (first, second SessionRef) {
	t.Helper()
	meta := SessionMeta{SessionKey: sid, SessionKeySource: KeySourceCaller, Tag: "implementation", Title: "first"}
	first = seedBackfillNote(t, v, "proj", meta)
	meta.Title = "second"
	second = seedBackfillNote(t, v, "proj", meta)
	if first.NotePath >= second.NotePath {
		t.Fatalf("fixture: %s must sort before %s", first.NotePath, second.NotePath)
	}
	return first, second
}

// --- BackfillArchiveLink ---

func TestBackfillArchiveLink_RefusesANormalizingNoteBeforeWritingIt(t *testing.T) {
	v := testVault(t)
	const sid = "bf-norm"
	first, second := seedCallerKeyed(t, v, sid)
	raw := normalizingNote(t, v, second, sfArchiveRel)
	mt := mtimeOf(t, notePath(v, second))

	res, err := v.BackfillArchiveLink("proj", sid, sfArchiveRel)
	if err == nil || !strings.Contains(err.Error(), "YAML repair") {
		t.Fatalf("err = %v, want the normalization refusal", err)
	}
	requireUnchanged(t, v, second, raw, mt)
	if got := updatedPaths(res); len(got) != 1 || got[0] != first.NotePath {
		t.Fatalf("Updated = %v, want exactly the earlier rewrite [%s]", got, first.NotePath)
	}
	if noteArchive(t, v, first) != sfArchiveRel {
		t.Error("the first note was reported but not linked on disk")
	}
}

// S1-B1: the whole-call identity refusal must precede every write.
func TestBackfillArchiveLink_IdentityConflictLeavesEveryNoteUntouched(t *testing.T) {
	v := testVault(t)
	const sid = "bf-conflict"
	first, second := seedCallerKeyed(t, v, sid)
	// Second note already claims a DIFFERENT host session.
	meta, body, err := v.ReadSession("proj", second.Date, second.Fingerprint, second.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	meta.ArchiveSessionID = "someone-else"
	if _, err := v.RewriteSession("proj", second.Date, second.Fingerprint, second.Iteration, meta, body); err != nil {
		t.Fatal(err)
	}
	b1, b2 := noteBytes(t, v, first), noteBytes(t, v, second)
	m1, m2 := mtimeOf(t, notePath(v, first)), mtimeOf(t, notePath(v, second))

	res, err := v.BackfillArchiveLink("proj", sid, sfArchiveRel)
	if err == nil || !strings.Contains(err.Error(), "identity conflict") {
		t.Fatalf("err = %v, want the identity conflict", err)
	}
	if res.Found || len(res.Updated) != 0 {
		t.Errorf("res = %+v, want zero", res)
	}
	requireUnchanged(t, v, first, b1, m1)
	requireUnchanged(t, v, second, b2, m2)
}

// S2-B1: a summary written between the preflight and the write pass survives;
// the write pass never reuses a preflight snapshot.
func TestBackfillArchiveLink_ConcurrentSummarySurvivesTheWritePass(t *testing.T) {
	v := testVault(t)
	const sid = "bf-concurrent"
	first, _ := seedCallerKeyed(t, v, sid)
	backfillAfterPreflight = func() {
		meta, body, err := v.ReadSession("proj", first.Date, first.Fingerprint, first.Iteration)
		if err != nil {
			t.Error(err)
			return
		}
		meta.Summary = "written by the summarizer mid-call"
		if _, err := v.RewriteSession("proj", first.Date, first.Fingerprint, first.Iteration, meta, body); err != nil {
			t.Error(err)
		}
	}
	defer func() { backfillAfterPreflight = nil }()

	if _, err := v.BackfillArchiveLink("proj", sid, sfArchiveRel); err != nil {
		t.Fatalf("BackfillArchiveLink: %v", err)
	}
	meta, _, err := v.ReadSession("proj", first.Date, first.Fingerprint, first.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Summary != "written by the summarizer mid-call" {
		t.Errorf("summary = %q: the write pass clobbered a concurrent writer's prose", meta.Summary)
	}
	if meta.Archive != sfArchiveRel || meta.ArchiveSessionID != sid {
		t.Errorf("archive fields not applied: archive=%q id=%q", meta.Archive, meta.ArchiveSessionID)
	}
}

// S2-F1: the preflight sees exactly the candidates the write pass writes. A
// note that fails any filter is never a conflict.
func TestBackfillArchiveLink_PreflightUsesTheSameCandidateFilters(t *testing.T) {
	v := testVault(t)
	const sid = "bf-filters"
	first, second := seedCallerKeyed(t, v, sid)
	dir := filepath.Dir(notePath(v, first))
	conflicting := func(source string) []byte {
		return []byte("---\nsession_key: " + sid + "\nsession_key_source: " + source +
			"\narchive_session_id: other\n---\nbody\n")
	}
	// Same key, minted source: not a candidate.
	if err := os.WriteFile(filepath.Join(dir, "2026-07-17-zzminted-01.md"), conflicting("minted"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Same key and source, unparsable stem: not a candidate.
	if err := os.WriteFile(filepath.Join(dir, "garbage.md"), conflicting(KeySourceCaller), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := v.BackfillArchiveLink("proj", sid, sfArchiveRel)
	if err != nil {
		t.Fatalf("non-candidates must not conflict: %v", err)
	}
	if got := updatedPaths(res); len(got) != 2 || got[0] != first.NotePath || got[1] != second.NotePath {
		t.Fatalf("Updated = %v, want exactly the two real candidates", got)
	}
}

const corruptCallerNote = "---\nsession_key: %s\nsession_key_source: caller\n: [unterminated\n---\nbody\n"

// S3-F1 (preflight branch): a candidate that passes the head filters but fails
// ReadSession is an error BEFORE any write: zero result, nothing touched.
func TestBackfillArchiveLink_PreflightReadErrorWritesNothing(t *testing.T) {
	v := testVault(t)
	const sid = "bf-preflight-read"
	first, second := seedCallerKeyed(t, v, sid)
	bad := []byte(strings.Replace(corruptCallerNote, "%s", sid, 1))
	if err := os.WriteFile(notePath(v, second), bad, 0o644); err != nil {
		t.Fatal(err)
	}
	b1, m1 := noteBytes(t, v, first), mtimeOf(t, notePath(v, first))

	res, err := v.BackfillArchiveLink("proj", sid, sfArchiveRel)
	if err == nil || !strings.Contains(err.Error(), "read session") {
		t.Fatalf("err = %v, want a read error", err)
	}
	if res.Found || len(res.Updated) != 0 {
		t.Errorf("res = %+v, want zero (nothing was written)", res)
	}
	requireUnchanged(t, v, first, b1, m1)
	if got, _ := os.ReadFile(notePath(v, second)); !bytes.Equal(got, bad) {
		t.Error("the unreadable note was modified")
	}
}

// S3-F1 (write-pass branch): a read failure after earlier notes were written
// returns the accumulated result with the error.
func TestBackfillArchiveLink_WritePassReadErrorKeepsWhatItWrote(t *testing.T) {
	v := testVault(t)
	const sid = "bf-write-read"
	first, second := seedCallerKeyed(t, v, sid)
	bad := []byte(strings.Replace(corruptCallerNote, "%s", sid, 1))
	backfillAfterPreflight = func() {
		if err := os.WriteFile(notePath(v, second), bad, 0o644); err != nil {
			t.Error(err)
		}
	}
	defer func() { backfillAfterPreflight = nil }()

	res, err := v.BackfillArchiveLink("proj", sid, sfArchiveRel)
	if err == nil || !strings.Contains(err.Error(), "read session") {
		t.Fatalf("err = %v, want a read error", err)
	}
	if got := updatedPaths(res); len(got) != 1 || got[0] != first.NotePath {
		t.Fatalf("Updated = %v, want the earlier rewrite [%s]", got, first.NotePath)
	}
	if noteArchive(t, v, first) != sfArchiveRel {
		t.Error("the reported note is not linked on disk")
	}
}

// The write pass re-checks the conflict on its fresh read: an identity stamped
// between the passes refuses, and earlier writes are reported.
func TestBackfillArchiveLink_WritePassConflictKeepsWhatItWrote(t *testing.T) {
	v := testVault(t)
	const sid = "bf-write-conflict"
	first, second := seedCallerKeyed(t, v, sid)
	backfillAfterPreflight = func() {
		meta, body, err := v.ReadSession("proj", second.Date, second.Fingerprint, second.Iteration)
		if err != nil {
			t.Error(err)
			return
		}
		meta.ArchiveSessionID = "late-other"
		if _, err := v.RewriteSession("proj", second.Date, second.Fingerprint, second.Iteration, meta, body); err != nil {
			t.Error(err)
		}
	}
	defer func() { backfillAfterPreflight = nil }()

	res, err := v.BackfillArchiveLink("proj", sid, sfArchiveRel)
	if err == nil || !strings.Contains(err.Error(), "identity conflict") {
		t.Fatalf("err = %v, want the identity conflict", err)
	}
	if got := updatedPaths(res); len(got) != 1 || got[0] != first.NotePath {
		t.Fatalf("Updated = %v, want [%s]", got, first.NotePath)
	}
}

// --- RelinkArchive ---

func TestRelinkArchive_RefusesANormalizingNoteBeforeWritingIt(t *testing.T) {
	v := testVault(t)
	const from, to = "Projects/proj/transcripts/from.manifest.json", "Projects/proj/transcripts/to.manifest.json"
	ref := seedBackfillNote(t, v, "proj", SessionMeta{ArchiveSessionID: "rl", Tag: "implementation", Archive: from})
	raw := normalizingNote(t, v, ref, to)
	mt := mtimeOf(t, notePath(v, ref))

	changed, err := v.RelinkArchive("proj", ref.NotePath, from, to)
	if err == nil || !strings.Contains(err.Error(), "YAML repair") {
		t.Fatalf("err = %v, want the normalization refusal", err)
	}
	if changed {
		t.Error("changed = true for a refused note")
	}
	requireUnchanged(t, v, ref, raw, mt)
}

// --- TryScoreUnscoredNotes ---

func scoreBreakdown() *FrictionBreakdown { return &FrictionBreakdown{} }

func TestTryScoreUnscoredNotes_RefusesANormalizingNoteAndScoresTheRest(t *testing.T) {
	v := testVault(t)
	first, second := seedTwoNotes(t, v, "sc-norm")
	raw := normalizingNote(t, v, first, "x") // the first note normalizes; the second is clean
	mt := mtimeOf(t, notePath(v, first))

	updated, err := v.TryScoreUnscoredNotes("proj", "sc-norm", 7, scoreBreakdown())
	if err == nil || !strings.Contains(err.Error(), "YAML repair") {
		t.Fatalf("err = %v, want the joined normalization refusal", err)
	}
	requireUnchanged(t, v, first, raw, mt)
	if len(updated) != 1 || updated[0] != second.NotePath {
		t.Fatalf("updated = %v, want only the later note [%s]", updated, second.NotePath)
	}
	meta, _, rerr := v.ReadSession("proj", second.Date, second.Fingerprint, second.Iteration)
	if rerr != nil || meta.Breakdown == nil || meta.FrictionScore != 7 {
		t.Errorf("the later note was not scored: %+v (%v)", meta, rerr)
	}
}

func TestTryScoreUnscoredNotes_NoteLockRefusalSkipsThatNote(t *testing.T) {
	v := testVault(t)
	first, second := seedTwoNotes(t, v, "sc-lock")
	release, err := vaultlock.Acquire(v.Root, notePath(v, first))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()
	b1, m1 := noteBytes(t, v, first), mtimeOf(t, notePath(v, first))

	done := make(chan struct{})
	var updated []string
	var serr error
	go func() {
		defer close(done)
		updated, serr = v.TryScoreUnscoredNotes("proj", "sc-lock", 3, scoreBreakdown())
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = release() // let the goroutine finish; never leave a hung test
		<-done
		t.Fatal("TryScoreUnscoredNotes blocked on a held note lock")
	}
	if !errors.Is(serr, ErrSessionNoteLocked) {
		t.Fatalf("err = %v, want ErrSessionNoteLocked", serr)
	}
	requireUnchanged(t, v, first, b1, m1)
	if len(updated) != 1 || updated[0] != second.NotePath {
		t.Fatalf("updated = %v, want [%s]", updated, second.NotePath)
	}
}

func TestTryScoreUnscoredNotes_HeldDirLockRefusesPromptlyWritingNothing(t *testing.T) {
	v := testVault(t)
	first, second := seedTwoNotes(t, v, "sc-dir")
	dir, err := v.SessionDir("proj")
	if err != nil {
		t.Fatal(err)
	}
	release, err := vaultlock.Acquire(v.Root, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = release() }()
	b1, b2 := noteBytes(t, v, first), noteBytes(t, v, second)

	done := make(chan struct{})
	var updated []string
	var serr error
	go func() {
		defer close(done)
		updated, serr = v.TryScoreUnscoredNotes("proj", "sc-dir", 3, scoreBreakdown())
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = release()
		<-done
		t.Fatal("TryScoreUnscoredNotes blocked on a held sessions-directory lock")
	}
	if !errors.Is(serr, ErrSessionsDirLocked) {
		t.Fatalf("err = %v, want ErrSessionsDirLocked", serr)
	}
	if len(updated) != 0 {
		t.Errorf("updated = %v, want none", updated)
	}
	if !bytes.Equal(noteBytes(t, v, first), b1) || !bytes.Equal(noteBytes(t, v, second), b2) {
		t.Error("a note changed under a held directory lock")
	}
}

// --- Pins: prose-owning RewriteSession callers keep normalizing ---

func TestRewriteSession_StillWritesNormalizedAndReportsFields(t *testing.T) {
	v := testVault(t)
	ref := seedBackfillNote(t, v, "proj", SessionMeta{ArchiveSessionID: "pin", Tag: "implementation"})
	meta, body, err := v.ReadSession("proj", ref.Date, ref.Fingerprint, ref.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	meta.Summary = "\n\nleading newlines\n"
	norm, err := v.RewriteSession("proj", ref.Date, ref.Fingerprint, ref.Iteration, meta, body)
	if err != nil {
		t.Fatal(err)
	}
	if len(norm) == 0 {
		t.Fatal("RewriteSession reported no normalization for a normalizing summary")
	}
	got, _, err := v.ReadSession("proj", ref.Date, ref.Fingerprint, ref.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(got.Summary, "\n") {
		t.Errorf("summary %q was written un-normalized", got.Summary)
	}
}
