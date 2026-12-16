// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// Fixtures for the redundancy proof are written by hand (blob + manifest), not
// through Create, so each test controls exactly which bytes every archive holds.

type coverEnv struct {
	t     *testing.T
	vault string
	dir   string
}

func newCoverEnv(t *testing.T) *coverEnv {
	t.Helper()
	vault := t.TempDir()
	dir := filepath.Join(vault, "Projects", "demo", "transcripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return &coverEnv{t: t, vault: vault, dir: dir}
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func zst(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// put writes a blob holding content and a manifest claiming (claimSHA, claimBytes)
// (the truth when claim is nil). It returns the manifest path.
func (e *coverEnv) put(day, session, adapter, capturedAt string, content []byte, claim *Claim) string {
	e.t.Helper()
	stem := day + "-" + session
	blob := zst(e.t, content)
	if err := os.WriteFile(filepath.Join(e.dir, stem+".jsonl.zst"), blob, 0o644); err != nil {
		e.t.Fatal(err)
	}
	c := Claim{Bytes: int64(len(content)), SHA: sha(content)}
	if claim != nil {
		c = *claim
	}
	m := &Manifest{SchemaVersion: 1, Adapter: adapter, SessionID: session, SourceSHA256: c.SHA,
		SourceBytes: c.Bytes, CompressedBytes: int64(len(blob)), ProjectSlug: "demo", CapturedAt: capturedAt}
	b, err := MarshalManifest(m)
	if err != nil {
		e.t.Fatal(err)
	}
	mp := filepath.Join(e.dir, stem+".manifest.json")
	if err := os.WriteFile(mp, b, 0o644); err != nil {
		e.t.Fatal(err)
	}
	return mp
}

func (e *coverEnv) prove(session string, extra []Claim, budget *Budget) *SessionProof {
	e.t.Helper()
	scan, err := ScanTranscripts(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, g := range GroupSessions(scan) {
		if g.SessionID == session {
			return ProveSession(context.Background(), g, extra, budget)
		}
	}
	e.t.Fatalf("no group for %s", session)
	return nil
}

func classes(p *SessionProof) []CoverClass {
	var out []CoverClass
	for _, v := range p.Victims {
		out = append(out, v.Class)
	}
	return out
}

func wantClasses(t *testing.T, p *SessionProof, want ...CoverClass) {
	t.Helper()
	if p.Block != BlockNone {
		t.Fatalf("session blocked: %s (%s)", p.Block, p.BlockWhy)
	}
	got := classes(p)
	if len(got) != len(want) {
		t.Fatalf("classes = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("classes = %v, want %v", got, want)
		}
	}
}

func TestCoverC1Duplicate(t *testing.T) {
	e := newCoverEnv(t)
	body := []byte(strings.Repeat("line\n", 100))
	e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", body, nil)
	e.put("2026-12-12", "s1", "codex-raw", "2026-12-12T10:00:00Z", body, nil)
	p := e.prove("s1", nil, nil)
	wantClasses(t, p, CoverDuplicate)
	if got := filepath.Base(p.Group.Survivor().ManifestPath); got != "2026-12-12-s1.manifest.json" {
		t.Fatalf("survivor = %s", got)
	}
}

func TestCoverC2StrictPrefix(t *testing.T) {
	e := newCoverEnv(t)
	full := []byte(strings.Repeat("abcdefghij\n", 500))
	e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", full[:1100], nil)
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", full[:3300], nil)
	e.put("2026-12-12", "s1", "codex-raw", "2026-12-12T10:00:00Z", full, nil)
	wantClasses(t, e.prove("s1", nil, nil), CoverSupersededPrefix, CoverSupersededPrefix)
}

func TestCoverC3Distinct(t *testing.T) {
	cases := map[string][2][]byte{
		"same-length rewrite": {[]byte("aaaaaaaaaa"), []byte("bbbbbbbbbb")},
		"shrunk":              {[]byte("aaaaaaaaaaaa"), []byte("bbbb")},
		"longer-not-prefix":   {[]byte("aaaa"), []byte("bbbbbbbb")},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newCoverEnv(t)
			e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", c[0], nil)
			e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", c[1], nil)
			p := e.prove("s1", nil, nil)
			wantClasses(t, p, CoverDistinct)
			if p.Victims[0].Class.Candidate() {
				t.Fatal("a distinct archive must never be a candidate")
			}
		})
	}
}

func TestCoverC4SurvivorCorrupt(t *testing.T) {
	e := newCoverEnv(t)
	body := []byte(strings.Repeat("x", 400))
	e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", body[:100], nil)
	// The survivor's manifest claims the truth, its blob holds other bytes.
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", []byte(strings.Repeat("y", 400)), &Claim{Bytes: 400, SHA: sha(body)})
	p := e.prove("s1", nil, nil)
	if p.Block != BlockSurvivorUnverified {
		t.Fatalf("block = %q, want survivor-unverified", p.Block)
	}
	for _, v := range p.Victims {
		if v.Class.Candidate() {
			t.Fatal("no victim may be a candidate under an unverified survivor")
		}
	}
}

func TestCoverC5VictimCorrupt(t *testing.T) {
	e := newCoverEnv(t)
	body := []byte(strings.Repeat("x", 400))
	// The victim blob holds other bytes than its manifest claims.
	e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", []byte(strings.Repeat("z", 100)), &Claim{Bytes: 100, SHA: sha(body[:100])})
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", body, nil)
	wantClasses(t, e.prove("s1", nil, nil), CoverVictimCorrupt)
}

func TestCoverC6UnusableClaims(t *testing.T) {
	body := []byte(strings.Repeat("x", 400))
	cases := map[string]*Claim{
		"negative bytes": {Bytes: -5, SHA: sha(body[:100])},
		"malformed sha":  {Bytes: 100, SHA: "nothex"},
	}
	for name, claim := range cases {
		t.Run(name, func(t *testing.T) {
			e := newCoverEnv(t)
			e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", body[:100], claim)
			e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", body, nil)
			wantClasses(t, e.prove("s1", nil, nil), CoverUnusable)
		})
	}
	t.Run("missing blob", func(t *testing.T) {
		e := newCoverEnv(t)
		mp := e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", body[:100], nil)
		e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", body, nil)
		if err := os.Remove(strings.TrimSuffix(mp, ".manifest.json") + ".jsonl.zst"); err != nil {
			t.Fatal(err)
		}
		wantClasses(t, e.prove("s1", nil, nil), CoverUnusable)
	})
	t.Run("signed", func(t *testing.T) {
		e := newCoverEnv(t)
		mp := e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", body[:100], nil)
		e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", body, nil)
		if err := os.WriteFile(SignaturePath(mp), []byte("sig"), 0o644); err != nil {
			t.Fatal(err)
		}
		wantClasses(t, e.prove("s1", nil, nil), CoverSigned)
	})
}

func TestCoverC7OnePassPerBlob(t *testing.T) {
	e := newCoverEnv(t)
	full := []byte(strings.Repeat("0123456789\n", 800))
	e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", full[:1100], nil)
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", full[:2200], nil)
	e.put("2026-12-12", "s1", "codex-raw", "2026-12-12T10:00:00Z", full[:4400], nil)
	e.put("2026-12-13", "s1", "codex-raw", "2026-12-13T10:00:00Z", full, nil)
	opens := map[string]int{}
	proofPassHook = func(p string) { opens[filepath.Base(p)]++ }
	t.Cleanup(func() { proofPassHook = nil })
	wantClasses(t, e.prove("s1", nil, nil), CoverSupersededPrefix, CoverSupersededPrefix, CoverSupersededPrefix)
	if len(opens) != 4 {
		t.Fatalf("passes over %d blobs, want 4: %v", len(opens), opens)
	}
	for name, n := range opens {
		if n != 1 {
			t.Fatalf("%s decompressed %d times, want exactly one pass", name, n)
		}
	}
}

func TestCoverC8BudgetIsUnknownNeverAClaim(t *testing.T) {
	e := newCoverEnv(t)
	full := []byte(strings.Repeat("0123456789\n", 800))
	e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", full[:1100], nil)
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", full, nil)
	p := e.prove("s1", nil, NewBudget(500))
	if p.Block != BlockUnproven {
		t.Fatalf("block = %q, want unproven", p.Block)
	}
	for _, v := range p.Victims {
		if v.Class != "" {
			t.Fatalf("an unproven session must carry no class, got %q", v.Class)
		}
	}
	// And a nil budget proves it.
	wantClasses(t, e.prove("s1", nil, nil), CoverSupersededPrefix)
}

func TestCoverC9SingleArchiveAndSharedDayUntouched(t *testing.T) {
	e := newCoverEnv(t)
	e.put("2026-12-10", "alone", "codex-raw", "2026-12-10T10:00:00Z", []byte("one"), nil)
	e.put("2026-12-10", "a", "codex-raw", "2026-12-10T10:00:00Z", []byte("aaa"), nil)
	e.put("2026-12-10", "b", "codex-raw", "2026-12-10T10:00:00Z", []byte("bbb"), nil)
	scan, err := ScanTranscripts(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range GroupSessions(scan) {
		if len(g.Victims()) != 0 {
			t.Fatalf("session %s has victims %v", g.SessionID, g.Victims())
		}
		if p := ProveSession(context.Background(), g, nil, nil); len(p.Victims) != 0 || p.Block != BlockNone {
			t.Fatalf("session %s: %+v", g.SessionID, p)
		}
	}
}

func TestCoverC10Ordering(t *testing.T) {
	e := newCoverEnv(t)
	body := []byte("same")
	// The LATER day-name carries the EARLIER captured_at: newest is by captured_at.
	e.put("2026-12-12", "s1", "codex-raw", "2026-12-10T10:00:00Z", body, nil)
	e.put("2026-12-10", "s1", "codex-raw", "2026-12-14T10:00:00Z", body, nil)
	p := e.prove("s1", nil, nil)
	if got := filepath.Base(p.Group.Survivor().ManifestPath); got != "2026-12-10-s1.manifest.json" {
		t.Fatalf("survivor = %s, want the newest captured_at, not the newest name", got)
	}
	ent, err := ResolveEntry(e.vault, "demo", "s1")
	if err != nil {
		t.Fatal(err)
	}
	if ent.ManifestPath != p.Group.Survivor().ManifestPath {
		t.Fatalf("ResolveEntry picked %s, proof picked %s", ent.ManifestPath, p.Group.Survivor().ManifestPath)
	}
	// A tie on captured_at breaks by the later path.
	e2 := newCoverEnv(t)
	e2.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", body, nil)
	e2.put("2026-12-11", "s1", "codex-raw", "2026-12-10T10:00:00Z", body, nil)
	if got := filepath.Base(e2.prove("s1", nil, nil).Group.Survivor().ManifestPath); got != "2026-12-11-s1.manifest.json" {
		t.Fatalf("tie survivor = %s", got)
	}
}

func TestCoverC11BakClassifier(t *testing.T) {
	e := newCoverEnv(t)
	full := []byte(strings.Repeat("0123456789\n", 400))
	mp := e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", full, nil)
	base := strings.TrimSuffix(mp, ".manifest.json")

	// truthful blob bak: its bytes hash to its name.
	oldBlob := zst(t, full[:900])
	osum := sha(oldBlob)
	if err := os.WriteFile(base+".jsonl.zst."+osum[:12]+".bak", oldBlob, 0o644); err != nil {
		t.Fatal(err)
	}
	writeBakManifest := func(name string, c Claim) {
		m := &Manifest{SchemaVersion: 1, Adapter: "codex-raw", SessionID: "s1", SourceSHA256: c.SHA, SourceBytes: c.Bytes, ProjectSlug: "demo", CapturedAt: "2026-12-09T00:00:00Z"}
		b, _ := MarshalManifest(m)
		if err := os.WriteFile(mp+"."+name+".bak", b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeBakManifest("heldblobaa", Claim{Bytes: 900, SHA: sha(full[:900])})    // held by the preserved blob
	writeBakManifest("coveredbbbb", Claim{Bytes: 1500, SHA: sha(full[:1500])}) // prefix of the survivor
	writeBakManifest("vanishedccc", Claim{Bytes: 700, SHA: sha([]byte("gone"))})

	scan, err := ScanTranscripts(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	got := ClassifyBaks(context.Background(), e.vault, scan, nil)
	if len(got.Unknowns) != 0 {
		t.Fatalf("unknowns: %v", got.Unknowns)
	}
	byName := map[string]BakClass{}
	for _, r := range got.Reports {
		byName[filepath.Base(r.Path)] = r.Class
	}
	want := map[string]BakClass{
		filepath.Base(base) + ".jsonl.zst." + osum[:12] + ".bak": BakTruthful,
		filepath.Base(mp) + ".heldblobaa.bak":                    BakTruthful,
		filepath.Base(mp) + ".coveredbbbb.bak":                   BakCovered,
		filepath.Base(mp) + ".vanishedccc.bak":                   BakVanished,
	}
	for name, c := range want {
		if byName[name] != c {
			t.Errorf("%s = %q, want %q (all: %v)", name, byName[name], c, byName)
		}
	}
	// The classifier never deletes: every file is still there.
	for name := range want {
		if _, err := os.Stat(filepath.Join(e.dir, name)); err != nil {
			t.Errorf("%s was removed: %v", name, err)
		}
	}
}

func TestCoverC12OrphanBlobIsNeverACandidate(t *testing.T) {
	e := newCoverEnv(t)
	body := []byte("orphan bytes")
	mp := e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", body, nil)
	if err := os.Remove(mp); err != nil {
		t.Fatal(err)
	}
	e.put("2026-12-11", "s2", "codex-raw", "2026-12-11T10:00:00Z", body, nil) // same sha, other session
	scan, err := ScanTranscripts(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range GroupSessions(scan) {
		if g.SessionID == "s1" {
			t.Fatal("an orphan blob (no manifest) must not form a session")
		}
		if len(g.Victims()) != 0 {
			t.Fatal("an equal-sha orphan must not make a victim")
		}
	}
}

func TestScanTranscriptsReportsUnreadableManifests(t *testing.T) {
	e := newCoverEnv(t)
	e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", []byte("a"), nil)
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", []byte("a"), nil)
	bad := filepath.Join(e.dir, "2026-12-12-s1.manifest.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	scan, err := ScanTranscripts(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Entries) != 2 || len(scan.Failures) != 1 {
		t.Fatalf("entries=%d failures=%v", len(scan.Entries), scan.Failures)
	}
	if f := scan.Failures[0]; f.Path != bad || f.SessionID != "s1" {
		t.Fatalf("failure = %+v", f)
	}
	// ListEntries would have skipped it silently: that is the blindness this fixes.
	le, _ := ListEntries(e.vault, "demo")
	if len(le) != 2 {
		t.Fatalf("ListEntries unexpectedly changed: %d", len(le))
	}
	// A name that disagrees with the recorded session id is also a failure.
	e.put("2026-12-13", "s9", "codex-raw", "2026-12-13T10:00:00Z", []byte("a"), nil)
	if err := os.Rename(filepath.Join(e.dir, "2026-12-13-s9.manifest.json"), filepath.Join(e.dir, "2026-12-13-s8.manifest.json")); err != nil {
		t.Fatal(err)
	}
	scan, _ = ScanTranscripts(e.dir)
	if len(scan.Failures) != 2 {
		t.Fatalf("failures = %v", scan.Failures)
	}
}

func TestReproveCoverage(t *testing.T) {
	e := newCoverEnv(t)
	full := []byte(strings.Repeat("0123456789\n", 400))
	mp := e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", full, nil)
	victims := []Claim{{Bytes: 1100, SHA: sha(full[:1100])}, {Bytes: int64(len(full)), SHA: sha(full)}}
	got, err := ReproveCoverage(context.Background(), e.vault, mp, victims)
	if err != nil || !got.Covered {
		t.Fatalf("covered=%v err=%v why=%q", got.Covered, err, got.Why)
	}
	// The survivor is replaced by a compaction (not a superset): coverage is lost.
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-12T10:00:00Z", []byte("a compacted rewrite"), nil)
	got, err = ReproveCoverage(context.Background(), e.vault, mp, victims)
	if err != nil || got.Covered || len(got.Missing) != 2 {
		t.Fatalf("covered=%v missing=%v err=%v", got.Covered, got.Missing, err)
	}
	// A survivor whose blob no longer hashes to its manifest is not covered either.
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-12T10:00:00Z", []byte("other"), &Claim{Bytes: int64(len(full)), SHA: sha(full)})
	got, _ = ReproveCoverage(context.Background(), e.vault, mp, victims)
	if got.Covered || got.Why == "" {
		t.Fatalf("an unverifiable survivor must not be covered: %+v", got)
	}
	// An unreadable survivor fails closed.
	if err := os.Remove(mp); err != nil {
		t.Fatal(err)
	}
	got, _ = ReproveCoverage(context.Background(), e.vault, mp, victims)
	if got.Covered {
		t.Fatal("a missing survivor must not be covered")
	}
}

func TestReadSurvivorStamp(t *testing.T) {
	e := newCoverEnv(t)
	mp := e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", []byte("abc"), nil)
	a, err := ReadSurvivorStamp(e.vault, mp)
	if err != nil {
		t.Fatal(err)
	}
	b, err := StampOf(mp)
	if err != nil || a != b {
		t.Fatalf("stamps differ: %+v %+v %v", a, b, err)
	}
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-12T10:00:00Z", []byte("abcd"), nil)
	c, _ := ReadSurvivorStamp(e.vault, mp)
	if c == a {
		t.Fatal("a replaced survivor must change the stamp")
	}
}

func TestProveSessionCancelled(t *testing.T) {
	e := newCoverEnv(t)
	e.put("2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", []byte("a"), nil)
	e.put("2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", []byte("a"), nil)
	scan, _ := ScanTranscripts(e.dir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := ProveSession(ctx, GroupSessions(scan)[0], nil, nil)
	if p.Block != BlockUnproven || !strings.Contains(p.BlockWhy, context.Canceled.Error()) {
		t.Fatalf("cancelled proof = %q %q", p.Block, p.BlockWhy)
	}
	if !errors.Is(ErrBudgetExhausted, ErrBudgetExhausted) {
		t.Fatal("unreachable")
	}
}
