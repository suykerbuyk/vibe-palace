// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package vaultaudit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

type redEnv struct {
	t     *testing.T
	vault *storage.Vault
}

func newRedEnv(t *testing.T, projects ...string) *redEnv {
	t.Helper()
	root := t.TempDir()
	if err := surface.WriteFormat(root, surface.RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		if err := os.MkdirAll(filepath.Join(root, "Projects", p, "transcripts"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &redEnv{t: t, vault: storage.NewVault(root)}
}

func redRecs(n int) []byte {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "{\"r\":\"%04d\"}\n", i)
	}
	return []byte(b.String())
}

func redSHA(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func (e *redEnv) put(project, day, session, adapter, at string, content []byte, claim *archive.Claim) string {
	e.t.Helper()
	var buf bytes.Buffer
	w, _ := zstd.NewWriter(&buf)
	_, _ = w.Write(content)
	_ = w.Close()
	c := archive.Claim{Bytes: int64(len(content)), SHA: redSHA(content)}
	if claim != nil {
		c = *claim
	}
	m := &archive.Manifest{SchemaVersion: 1, Adapter: adapter, SessionID: session, SourceSHA256: c.SHA, SourceBytes: c.Bytes,
		CompressedBytes: int64(buf.Len()), ProjectSlug: project, CapturedAt: at}
	mb, _ := archive.MarshalManifest(m)
	stem := filepath.Join(e.vault.Root, "Projects", project, "transcripts", day+"-"+session)
	if err := os.WriteFile(stem+".jsonl.zst", buf.Bytes(), 0o644); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(stem+".manifest.json", mb, 0o644); err != nil {
		e.t.Fatal(err)
	}
	return "Projects/" + project + "/transcripts/" + day + "-" + session + ".manifest.json"
}

func (e *redEnv) audit() ([]Finding, []string) {
	e.t.Helper()
	f, u, err := auditArchiveRedundancy(e.vault)
	if err != nil {
		e.t.Fatal(err)
	}
	return f, u
}

// D1: one finding per multi-archive session, keyed by the survivor, with byte totals.
func TestRedundancyOneFindingPerSessionWithTotals(t *testing.T) {
	e := newRedEnv(t, "p")
	e.put("p", "2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
	e.put("p", "2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", redRecs(30), nil)
	surv := e.put("p", "2026-12-12", "s1", "codex-raw", "2026-12-12T10:00:00Z", redRecs(60), nil)
	e.put("p", "2026-12-10", "alone", "codex-raw", "2026-12-10T10:00:00Z", redRecs(5), nil)
	f, u := e.audit()
	if len(u) != 0 {
		t.Fatalf("unknowns: %v", u)
	}
	if len(f) != 1 || f[0].Dimension != DimArchiveRedundancy || f[0].Artifact != surv {
		t.Fatalf("findings = %+v, want one keyed by the survivor %s", f, surv)
	}
	for _, want := range []string{"2 older archive(s) are redundant", "0 duplicate, 2 superseded-prefix", "reclaimable", "vp archive dedupe --project p --adapter codex-raw"} {
		if !strings.Contains(f[0].Detail, want) {
			t.Fatalf("detail %q lacks %q", f[0].Detail, want)
		}
	}
}

// D2: the finding's identity is (Dimension, Artifact): a Detail change does not
// move it, so an accepted baseline is not churned by a re-wording.
func TestRedundancyIdentityIgnoresDetail(t *testing.T) {
	e := newRedEnv(t, "p")
	e.put("p", "2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
	e.put("p", "2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", redRecs(30), nil)
	f1, _ := e.audit()
	// Add a .bak: the Detail changes (it names the .bak count), the identity must not.
	bak := filepath.Join(e.vault.Root, "Projects/p/transcripts/2026-12-11-s1.manifest.json.abcdefabcdef.bak")
	m, _ := archive.ReadManifest(filepath.Join(e.vault.Root, "Projects/p/transcripts/2026-12-11-s1.manifest.json"))
	b, _ := archive.MarshalManifest(m)
	if err := os.WriteFile(bak, b, 0o644); err != nil {
		t.Fatal(err)
	}
	f2, _ := e.audit()
	if len(f1) != 1 || len(f2) != 1 || f1[0].Detail == f2[0].Detail {
		t.Fatalf("fixture: the detail should differ: %q vs %q", f1[0].Detail, f2[0].Detail)
	}
	base := Baseline{Dimensions: map[string]DimensionBaseline{DimArchiveRedundancy: {Reason: "accepted", Accepted: []string{f1[0].Artifact}}}}
	if added, stale := base.Diff(f2); len(added) != 0 || len(stale) != 0 {
		t.Fatalf("a Detail change churned the baseline: added=%v stale=%v", added, stale)
	}
}

// D3: an unreadable transcripts directory is UNKNOWN, never a pass.
func TestRedundancyUnreadableDirectoryIsUnknown(t *testing.T) {
	e := newRedEnv(t, "p")
	dir := filepath.Join(e.vault.Root, "Projects/p/transcripts")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := os.ReadDir(dir); err == nil {
		t.Skip("running with privileges that ignore directory modes")
	}
	f, u := e.audit()
	if len(f) != 0 || len(u) == 0 || !strings.Contains(u[0], "transcripts") {
		t.Fatalf("findings=%v unknowns=%v", f, u)
	}
	res := newDimensionResult(DimArchiveRedundancy, EvidenceArchiveRedundancy, Baseline{}, f, u)
	if res.Status != StatusUnknown {
		t.Fatalf("status = %s, want unknown", res.Status)
	}
}

// D4: a session whose older archive is distinct reports no candidate.
func TestRedundancyDistinctIsNotACandidate(t *testing.T) {
	e := newRedEnv(t, "p")
	e.put("p", "2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", []byte("aaaaaaaa\n"), nil)
	e.put("p", "2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", []byte("bbbbbbbb\n"), nil)
	if f, u := e.audit(); len(f) != 0 || len(u) != 0 {
		t.Fatalf("findings=%v unknowns=%v", f, u)
	}
}

// D5: registered, and the report has a row for it.
func TestRedundancyIsRegistered(t *testing.T) {
	if !slices.Contains(DimensionNames(), DimArchiveRedundancy) {
		t.Fatalf("%s is not in the registry: %v", DimArchiveRedundancy, DimensionNames())
	}
	e := newRedEnv(t, "p")
	rep, err := Run(e.vault)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, d := range rep.Dimensions {
		if d.Name == DimArchiveRedundancy {
			found = true
			if d.Evidence != EvidenceArchiveRedundancy {
				t.Fatalf("evidence = %q", d.Evidence)
			}
		}
	}
	if !found {
		t.Fatal("the report has no archive-redundancy row")
	}
}

// D6: readable candidates plus ONE unreadable exact-name manifest: the dimension is
// UNKNOWN (never clean), the unreadable path is named, and that session has no
// candidate.
func TestRedundancyUnreadableManifestMakesTheDimensionUnknown(t *testing.T) {
	e := newRedEnv(t, "p")
	e.put("p", "2026-12-10", "ok", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
	e.put("p", "2026-12-11", "ok", "codex-raw", "2026-12-11T10:00:00Z", redRecs(30), nil)
	e.put("p", "2026-12-10", "bad", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
	e.put("p", "2026-12-11", "bad", "codex-raw", "2026-12-11T10:00:00Z", redRecs(30), nil)
	badPath := filepath.Join(e.vault.Root, "Projects/p/transcripts/2026-12-12-bad.manifest.json")
	if err := os.WriteFile(badPath, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, u := e.audit()
	if len(f) != 1 || !strings.Contains(f[0].Artifact, "-ok.manifest.json") {
		t.Fatalf("findings = %+v: only the readable session is a finding", f)
	}
	var named bool
	for _, line := range u {
		if strings.Contains(line, "2026-12-12-bad.manifest.json") {
			named = true
		}
	}
	if !named {
		t.Fatalf("the unreadable manifest must be an unknown line: %v", u)
	}
	if res := newDimensionResult(DimArchiveRedundancy, EvidenceArchiveRedundancy, Baseline{Dimensions: map[string]DimensionBaseline{DimArchiveRedundancy: {Reason: "x", Accepted: []string{f[0].Artifact}}}}, f, u); res.Status != StatusUnknown {
		t.Fatalf("status = %s: a dimension that could not read a manifest must never pass", res.Status)
	}
	// And an unreadable BLOB is the same.
	e2 := newRedEnv(t, "p")
	e2.put("p", "2026-12-10", "s", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
	e2.put("p", "2026-12-11", "s", "codex-raw", "2026-12-11T10:00:00Z", redRecs(30), nil)
	blob := filepath.Join(e2.vault.Root, "Projects/p/transcripts/2026-12-11-s.jsonl.zst")
	if err := os.Chmod(blob, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blob, 0o644) })
	if fh, err := os.Open(blob); err == nil {
		fh.Close()
		t.Skip("running with privileges that ignore file modes")
	}
	f2, u2 := e2.audit()
	if len(f2) != 0 || len(u2) == 0 {
		t.Fatalf("an unreadable survivor blob: findings=%v unknowns=%v", f2, u2)
	}
}

// The budget: a session the budget cannot cover is UNKNOWN, never a claim.
func TestRedundancyBudgetExhaustedIsUnknown(t *testing.T) {
	old := redundancyBudget
	redundancyBudget = 100
	t.Cleanup(func() { redundancyBudget = old })
	e := newRedEnv(t, "p")
	e.put("p", "2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", redRecs(50), nil)
	e.put("p", "2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", redRecs(200), nil)
	f, u := e.audit()
	if len(f) != 0 || len(u) == 0 || !strings.Contains(strings.Join(u, "\n"), "unproven") {
		t.Fatalf("findings=%v unknowns=%v", f, u)
	}
}

// A corrupt survivor is a finding, not a silent pass.
func TestRedundancyCorruptSurvivorIsAFinding(t *testing.T) {
	e := newRedEnv(t, "p")
	e.put("p", "2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
	truth := redRecs(40)
	e.put("p", "2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", redRecs(41), &archive.Claim{Bytes: int64(len(truth)), SHA: redSHA(truth)})
	f, u := e.audit()
	if len(u) != 0 || len(f) != 1 || !strings.Contains(f[0].Detail, "does not verify") {
		t.Fatalf("findings=%v unknowns=%v", f, u)
	}
}

// Orphan blobs: one finding each, never a candidate.
func TestRedundancyOrphanBlobIsReported(t *testing.T) {
	e := newRedEnv(t, "p")
	e.put("p", "2026-12-10", "gone", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
	if err := os.Remove(filepath.Join(e.vault.Root, "Projects/p/transcripts/2026-12-10-gone.manifest.json")); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(e.vault.Root, "Projects/p/transcripts/2026-12-10-gone.jsonl.zst")
	past := mustTime(t, "2026-01-01T00:00:00Z")
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	f, _ := e.audit()
	if len(f) != 1 || !strings.Contains(f[0].Detail, "ORPHAN BLOB") || !strings.Contains(f[0].Detail, "vp archive repair-manifest") {
		t.Fatalf("findings = %+v", f)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal("the audit must never remove an orphan blob")
	}
}

// A20: a symlinked .bak is never read: an Unknowns line, the target untouched.
func TestRedundancySymlinkedBakIsNeverRead(t *testing.T) {
	e := newRedEnv(t, "p", "q")
	e.put("p", "2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
	e.put("p", "2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", redRecs(30), nil)
	e.put("q", "2026-12-11", "live", "codex-raw", "2026-12-11T10:00:00Z", redRecs(50), nil)
	target := filepath.Join(e.vault.Root, "Projects/q/transcripts/2026-12-11-live.manifest.json")
	before, _ := os.ReadFile(target)
	link := filepath.Join(e.vault.Root, "Projects/p/transcripts/2026-12-11-s1.manifest.json.abcdefabcdef.bak")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, u := e.audit()
	found := false
	for _, line := range u {
		if strings.Contains(line, "abcdefabcdef.bak") && strings.Contains(line, "not read") {
			found = true
		}
	}
	if !found {
		t.Fatalf("unknowns = %v", u)
	}
	if after, _ := os.ReadFile(target); !bytes.Equal(before, after) {
		t.Fatal("the link target changed")
	}
}

func mustTime(t *testing.T, s string) (tm timeT) {
	t.Helper()
	tm, err := parseRFC3339(s)
	if err != nil {
		t.Fatal(err)
	}
	return tm
}

// An indirect blob or manifest is an UNKNOWN before it is read or counted.
func TestRedundancyIndirectArchiveIsUnknownNotReclaimable(t *testing.T) {
	setup := func(t *testing.T) (*redEnv, string, string) {
		e := newRedEnv(t, "p", "q")
		e.put("p", "2026-12-10", "s1", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
		e.put("p", "2026-12-11", "s1", "codex-raw", "2026-12-11T10:00:00Z", redRecs(30), nil)
		// Another session in project q whose archive bytes equal the p victim's claim.
		e.put("q", "2026-12-10", "twin", "codex-raw", "2026-12-10T10:00:00Z", redRecs(10), nil)
		return e, filepath.Join(e.vault.Root, "Projects/p/transcripts/2026-12-10-s1"), filepath.Join(e.vault.Root, "Projects/q/transcripts/2026-12-10-twin")
	}
	t.Run("a blob symlinked to a same-bytes target is not reclaimable", func(t *testing.T) {
		e, victim, twin := setup(t)
		if err := os.Remove(victim + ".jsonl.zst"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(twin+".jsonl.zst", victim+".jsonl.zst"); err != nil {
			t.Fatal(err)
		}
		f, u := e.audit()
		if len(f) != 0 {
			t.Fatalf("an indirect blob produced a finding (reclaimable bytes through a link): %+v", f)
		}
		if !strings.Contains(strings.Join(u, "\n"), "reached through a link") {
			t.Fatalf("unknowns = %v", u)
		}
	})
	t.Run("a manifest symlinked to a mismatched target", func(t *testing.T) {
		e, victim, twin := setup(t)
		if err := os.Remove(victim + ".manifest.json"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(twin+".manifest.json", victim+".manifest.json"); err != nil {
			t.Fatal(err)
		}
		f, u := e.audit()
		if len(f) != 0 {
			t.Fatalf("findings = %+v", f)
		}
		if !strings.Contains(strings.Join(u, "\n"), "not read") {
			t.Fatalf("unknowns = %v", u)
		}
	})
	t.Run("a manifest symlinked to a same-session valid target is still not read", func(t *testing.T) {
		e, victim, _ := setup(t)
		// Same session id, valid content, but a link: copy the real manifest elsewhere
		// inside the vault and link to it.
		real := victim + ".manifest.json"
		moved := filepath.Join(e.vault.Root, "Projects/q/transcripts/valid-copy.json")
		if err := os.Rename(real, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, real); err != nil {
			t.Fatal(err)
		}
		f, u := e.audit()
		if len(f) != 0 {
			t.Fatalf("findings = %+v: a linked manifest was read and counted", f)
		}
		if !strings.Contains(strings.Join(u, "\n"), "not read") {
			t.Fatalf("unknowns = %v", u)
		}
	})
}
