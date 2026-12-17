// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package capture

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/enrichment"
	"github.com/suykerbuyk/vibe-palace/internal/notesummary"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// mockCompleter is a tiny in-test llm.Completer. When err is non-nil,
// Complete returns it; otherwise it returns the canned JSON in resp.
type mockCompleter struct {
	resp string
	err  error
}

func (m mockCompleter) Complete(ctx context.Context, system, user string) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	return m.resp, nil
}

func (m mockCompleter) Name() string { return "mock" }

// enrichTranscript is a minimal valid Claude Code JSONL transcript so
// ExtractPromptInput yields a non-empty PromptInput.
const enrichTranscript = `{"type":"user","message":{"role":"user","content":"please implement the feature"}}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"done"},{"type":"tool_use","name":"Edit","input":{"file_path":"internal/foo.go"}}]}}
`

const cannedEnrichment = `{"summary":"LLM refined summary","decisions":["LLM decision one"],"open_threads":["LLM thread one"],"tag":"refactor"}`

// emptyEnrichment is a well-formed but all-empty enrichment response: blank
// summary, empty arrays, and a tag that fails validation. applyEnrichment must
// treat it as a miss (nothing applied, no provenance, plain body).
const emptyEnrichment = `{"summary":"","decisions":[],"open_threads":[],"tag":"bogus"}`

func TestWriteSessionHappyPath(t *testing.T) {
	vault := testVault(t)

	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: "Implemented feature X",
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	if result.Status != "ok" {
		t.Errorf("status = %q, want %q", result.Status, "ok")
	}
	if result.Project != "test-proj" {
		t.Errorf("project = %q, want %q", result.Project, "test-proj")
	}
	if result.SessionID == "" {
		t.Error("session_id is empty")
	}
	if result.Iteration < 1 {
		t.Errorf("iteration = %d, want >= 1", result.Iteration)
	}
	if result.NotePath == "" {
		t.Error("note_path is empty")
	}
}

func TestWriteCodexArchiveReceiptUsesCanonicalLinkerInsteadOfStubPath(t *testing.T) {
	v := testVault(t)
	canonical, err := v.WriteSessionRef("test-proj", storage.SessionMeta{Date: "2026-10-30", ArchiveSessionID: "thr_receipt", Host: storage.HostCodex, HostSource: storage.HostSourceDerived, Tag: "implementation", Summary: "canonical"}, "canonical session")
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "codex.jsonl")
	if err := os.WriteFile(source, []byte("raw transcript\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	created, err := archive.Create(archive.CreateOptions{Adapter: archive.CodexRawAdapterName, SessionID: "thr_receipt", SourcePath: source, VaultRoot: v.Root, ProjectSlug: "test-proj", LockPosture: archive.LockNonBlocking})
	if err != nil {
		t.Fatal(err)
	}
	receipt, _, err := WriteCodexArchiveReceipt(v, "test-proj", "thr_receipt", created.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := archive.ReadManifest(created.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.VaultRelSessionNote != canonical.NotePath {
		t.Fatalf("manifest backlink = %q, want canonical %q (receipt %q)", manifest.VaultRelSessionNote, canonical.NotePath, receipt.NotePath)
	}
}

func TestWriteCodexArchiveReceiptUsesReturnedManifestPath(t *testing.T) {
	v := testVault(t)
	source := filepath.Join(t.TempDir(), "codex.jsonl")
	if err := os.WriteFile(source, []byte("exact source bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	created, err := archive.Create(archive.CreateOptions{Adapter: archive.CodexRawAdapterName, SessionID: "thr_manifest", SourcePath: source, VaultRoot: v.Root, ProjectSlug: "test-proj", LockPosture: archive.LockNonBlocking})
	if err != nil {
		t.Fatal(err)
	}
	ref, _, err := WriteCodexArchiveReceipt(v, "test-proj", "thr_manifest", created.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := v.ReadSession("test-proj", ref.Date, ref.Fingerprint, ref.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	want := archive.VaultRelPath(v.Root, created.ManifestPath)
	if meta.Archive != want {
		t.Fatalf("receipt archive = %q, want returned manifest path %q", meta.Archive, want)
	}
	manifest, err := archive.ReadManifest(created.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	// INVERTED 2026-11-07. This asserted VaultRelSessionNote == "" — "stub
	// receipt became manifest backlink" — which pinned the defect rather than a
	// requirement: the receipt is tagged auto-capture and is the only note at
	// SessionEnd, so the old guard withheld the back-link on EVERY Codex
	// session. The receipt is now the back-link when it is the only note.
	// TestCodexReceiptBackLinksItselfWhenItIsTheOnlyNote is the direct lock on
	// that rule; this is the incidental case for the same path.
	if manifest.VaultRelSessionNote != ref.NotePath {
		t.Fatalf("manifest backlink = %q, want the receipt %q", manifest.VaultRelSessionNote, ref.NotePath)
	}
}

// TestCodexReceiptBackLinksItselfWhenItIsTheOnlyNote is the DIRECT lock on the
// reversed rule: when no canonical note exists, the manifest names the receipt
// rather than staying empty.
//
// 🔴 ITS FIXTURE IS LOAD-BEARING AND BOTH PRECONDITIONS BELOW ARE ASSERTED, NOT
// ASSUMED. Restoring the old guard (`&& !links.CanonicalIsStub`) reddens this
// test only while the canonical note is an auto-capture STUB and is the ONLY
// note of the session. A fixture that also held a real note would link under
// both the old and the new code, and this test would pass against the very
// defect it exists to catch — the inert-guard shape this project keeps hitting.
// The preconditions make that drift a failure instead of a silence.
func TestCodexReceiptBackLinksItselfWhenItIsTheOnlyNote(t *testing.T) {
	v := testVault(t)
	source := filepath.Join(t.TempDir(), "codex.jsonl")
	if err := os.WriteFile(source, []byte("only note is the receipt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	created, err := archive.Create(archive.CreateOptions{Adapter: archive.CodexRawAdapterName, SessionID: "thr_only", SourcePath: source, VaultRoot: v.Root, ProjectSlug: "test-proj", LockPosture: archive.LockNonBlocking})
	if err != nil {
		t.Fatal(err)
	}
	receipt, _, err := WriteCodexArchiveReceipt(v, "test-proj", "thr_only", created.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}

	// PRECONDITION 1 — the fixture VALUE is the one the mutation acts on: the
	// canonical note must be a TagAutoCapture stub, or the old guard would have
	// linked anyway and this test could not discriminate.
	meta, _, err := v.ReadSession("test-proj", receipt.Date, receipt.Fingerprint, receipt.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Tag != storage.TagAutoCapture {
		t.Fatalf("precondition: receipt tag = %q, want %q — the fixture no longer exercises the stub path",
			meta.Tag, storage.TagAutoCapture)
	}

	// PRECONDITION 2 — the fixture CONTAINS exactly the thing under test: one
	// note for this session. A second, non-stub note would make the stub
	// non-canonical and the assertion below would pass for the wrong reason.
	rows, _, err := v.ListSessions("test-proj", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, row := range rows {
		if row.ArchiveSessionID == "thr_only" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("precondition: %d notes carry thr_only, want exactly 1 (the receipt)", n)
	}

	manifest, err := archive.ReadManifest(created.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.VaultRelSessionNote != receipt.NotePath {
		t.Fatalf("manifest back-link = %q, want the receipt %q — a Codex session must not strand its own transcript",
			manifest.VaultRelSessionNote, receipt.NotePath)
	}
}

func TestWriteCodexArchiveReceiptUsesAutoCaptureWithoutEnrichmentOrSummaryQueue(t *testing.T) {
	v := testVault(t)
	source := filepath.Join(t.TempDir(), "codex.jsonl")
	if err := os.WriteFile(source, []byte("receipt only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	created, err := archive.Create(archive.CreateOptions{Adapter: archive.CodexRawAdapterName, SessionID: "thr_receipt_only", SourcePath: source, VaultRoot: v.Root, ProjectSlug: "test-proj", LockPosture: archive.LockNonBlocking})
	if err != nil {
		t.Fatal(err)
	}
	ref, _, err := WriteCodexArchiveReceipt(v, "test-proj", "thr_receipt_only", created.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	meta, body, err := v.ReadSession("test-proj", ref.Date, ref.Fingerprint, ref.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Tag != storage.TagAutoCapture || meta.Host != storage.HostCodex || meta.HostSource != storage.HostSourceCodexHookEvent {
		t.Fatalf("receipt metadata = %+v", meta)
	}
	// The exact text, spelled out here rather than read back from the constants:
	// a SessionEnd event also fires when the Codex daemon restarts under a LIVE
	// session, so the receipt must describe a snapshot and must not call the
	// archive final. Comparing to the constants alone would pass with any text.
	const wantSummary = "Codex transcript snapshot taken at a SessionEnd event; the session may have continued after it. Codex provides no semantic summary in this event."
	const wantBody = "Codex supplied a transcript file at a SessionEnd event, which also fires when the Codex daemon restarts under a live session. The archive preserves that file's exact source bytes as of then; no semantic summary was supplied by Codex."
	if meta.Summary != wantSummary {
		t.Fatalf("receipt summary = %q, want %q", meta.Summary, wantSummary)
	}
	if strings.TrimSpace(body) != wantBody {
		t.Fatalf("receipt body = %q, want %q", body, wantBody)
	}
	for _, old := range []string{"archived from the SessionEnd event", "transcript file at SessionEnd."} {
		if strings.Contains(meta.Summary, old) || strings.Contains(body, old) {
			t.Fatalf("receipt still carries the old finality wording %q: summary=%q body=%q", old, meta.Summary, body)
		}
	}
}

// TestWriteSessionNotePathNamesARealFile is the regression test for the bug this
// suite was structurally unable to see: WriteSession returned note_path: "" on
// EVERY session ever captured, and reported status "ok" while doing it.
//
// It survived because the assertions above check every field except the broken
// one, and because the only test that touched storage.SessionMeta.NotePath
// SEEDED the field itself before asserting it round-tripped -- something no
// production caller ever did. So the field was covered on paper and unassigned
// in fact.
//
// The assertion that has teeth is not "note_path is non-empty" (a hardcoded
// constant would satisfy that). It is that note_path, resolved against the vault
// root, NAMES A FILE THAT EXISTS -- and that it is vault-relative, because the
// vault syncs to hosts where an absolute path from this one is a lie.
func TestWriteSessionNotePathNamesARealFile(t *testing.T) {
	vault := testVault(t)

	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: "Implemented feature X",
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}

	if result.NotePath == "" {
		t.Fatal("note_path is empty -- capture is reporting success for a note it cannot name")
	}
	if filepath.IsAbs(result.NotePath) {
		t.Errorf("note_path = %q, want a VAULT-RELATIVE path: the vault syncs to other hosts, "+
			"where an absolute path from this one names nothing", result.NotePath)
	}
	if strings.Contains(result.NotePath, `\`) {
		t.Errorf("note_path = %q, want slash-separated: it is a vault path, not a host path", result.NotePath)
	}

	// The whole point: it must resolve.
	abs := filepath.Join(vault.Root, filepath.FromSlash(result.NotePath))
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("note_path %q does not resolve to a file under the vault root: %v", result.NotePath, err)
	}

	// And it must be the note we just wrote, not merely some file.
	data, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), result.SessionID) {
		t.Errorf("note at %q does not carry session_id %q", result.NotePath, result.SessionID)
	}
	if !strings.Contains(string(data), "note_path: "+result.NotePath) {
		t.Errorf("note at %q does not carry its own note_path in frontmatter; "+
			"the returned path and the persisted one must be the same string", result.NotePath)
	}
}

func TestWriteSessionTitleDefaulting(t *testing.T) {
	vault := testVault(t)

	// No title: should default to summary (truncated at 80).
	long := "This is a very long summary that exceeds eighty characters and should be truncated by the title defaulting logic in WriteSession"
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: long,
	})
	if err != nil {
		t.Fatal(err)
	}

	meta, _, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.Title) > 80 {
		t.Errorf("title length = %d, want <= 80", len(meta.Title))
	}
}

func TestWriteSessionWithFriction(t *testing.T) {
	vault := testVault(t)

	// Transcript with friction signals: corrections and rework.
	transcript := "wrong wrong wrong undo revert go back start over try again scratch that"
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project:    "test-proj",
		Summary:    "Session with friction",
		Transcript: transcript,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.FrictionScore == 0 {
		t.Error("expected non-zero friction score for transcript with friction signals")
	}
}

// TestWriteSession_AutoCaptureSkipsFriction is the tag-scoped scoring guard:
// keyword-rich transcript must not produce friction on tag:auto-capture, and
// the same transcript must still score under any other tag.
func TestWriteSession_AutoCaptureSkipsFriction(t *testing.T) {
	vault := testVault(t)
	transcript := "wrong wrong wrong undo revert go back start over try again scratch that never mind"

	stub, err := WriteSession(context.Background(), vault, SessionParams{
		Project:    "test-proj",
		Summary:    "Auto-captured session (no summary yet)",
		Tag:        storage.TagAutoCapture,
		Transcript: transcript,
	})
	if err != nil {
		t.Fatal(err)
	}
	if stub.FrictionScore != 0 {
		t.Fatalf("auto-capture FrictionScore = %d, want 0 (unset / never scored)", stub.FrictionScore)
	}
	got, _, err := vault.ReadSession("test-proj", stub.SessionID[:10], ParseFingerprint(stub.SessionID), stub.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	if got.Breakdown != nil {
		t.Fatalf("auto-capture Breakdown = %+v, want nil (never scored)", got.Breakdown)
	}
	if got.FrictionScore != 0 {
		t.Fatalf("auto-capture FrictionScore = %d, want 0", got.FrictionScore)
	}

	real, err := WriteSession(context.Background(), vault, SessionParams{
		Project:    "test-proj",
		Summary:    "Real capture",
		Tag:        "review",
		Transcript: transcript,
	})
	if err != nil {
		t.Fatal(err)
	}
	if real.FrictionScore == 0 {
		t.Fatal("non-auto tag must still score the same keyword-rich transcript")
	}
}

func TestWriteSessionWithArchiveLink(t *testing.T) {
	vault := testVault(t)

	// Seed a real archive.
	srcPath := filepath.Join(t.TempDir(), "src.jsonl")
	jsonl := `{"type":"permission-mode","permissionMode":"bypassPermissions","sessionId":"link-session"}
{"type":"user","message":{"role":"user","content":"hi"}}
{"type":"assistant","message":{"role":"assistant","model":"claude-opus-4-6","content":"hello"}}
`
	if err := os.WriteFile(srcPath, []byte(jsonl), 0o644); err != nil {
		t.Fatal(err)
	}
	archRes, err := archive.Create(archive.CreateOptions{
		Adapter:     archive.ClaudeCodeAdapterName,
		SessionID:   "link-session",
		SourcePath:  srcPath,
		VaultRoot:   vault.Root,
		ProjectSlug: "test-proj",
	})
	if err != nil {
		t.Fatalf("seed archive: %v", err)
	}

	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project:          "test-proj",
		Summary:          "Session linked to archive",
		ArchiveSessionID: "link-session",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Session frontmatter should carry archive: field.
	meta, _, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	wantArchive := archive.VaultRelPath(vault.Root, archRes.ManifestPath)
	if meta.Archive != wantArchive {
		t.Errorf("session.archive = %q, want %q", meta.Archive, wantArchive)
	}

	// Manifest should have the back-link.
	m, err := archive.ReadManifest(archRes.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if m.VaultRelSessionNote == "" {
		t.Error("manifest vault_rel_session_note was not updated")
	}
}

func TestWriteSessionMissingProject(t *testing.T) {
	vault := testVault(t)

	_, err := WriteSession(context.Background(), vault, SessionParams{
		Summary: "No project specified",
	})
	if err == nil {
		t.Fatal("expected error for missing project")
	}
}

func TestWriteSessionMissingSummary(t *testing.T) {
	vault := testVault(t)

	_, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
	})
	if err == nil {
		t.Fatal("expected error for missing summary")
	}
}

func TestWriteSessionAllFields(t *testing.T) {
	vault := testVault(t)

	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project:      "test-proj",
		Summary:      "Full session with all metadata",
		Title:        "Test Session",
		Tag:          "implementation",
		Model:        "claude-opus-4-6",
		Decisions:    []string{"Use brute-force search", "Skip HNSW"},
		FilesChanged: []string{"internal/capture/session.go"},
		OpenThreads:  []string{"Phase 6 next"},
	})
	if err != nil {
		t.Fatal(err)
	}

	meta, body, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "Test Session" {
		t.Errorf("title = %q, want %q", meta.Title, "Test Session")
	}
	if meta.Tag != "implementation" {
		t.Errorf("tag = %q, want %q", meta.Tag, "implementation")
	}
	if meta.Model != "claude-opus-4-6" {
		t.Errorf("model = %q, want %q", meta.Model, "claude-opus-4-6")
	}
	if len(meta.Decisions) != 2 {
		t.Errorf("decisions count = %d, want 2", len(meta.Decisions))
	}
	if len(meta.FilesChanged) != 1 {
		t.Errorf("files_changed count = %d, want 1", len(meta.FilesChanged))
	}
	if len(meta.OpenThreads) != 1 {
		t.Errorf("open_threads count = %d, want 1", len(meta.OpenThreads))
	}
	// Body should contain the summary section.
	if body == "" {
		t.Error("body is empty")
	}
}

func TestWriteSessionEnrichmentSuccess(t *testing.T) {
	vault := testVault(t)

	enr := enrichment.NewEnricher(mockCompleter{resp: cannedEnrichment}, "test-model", 5*time.Second, "")
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project:    "test-proj",
		Summary:    "plain heuristic summary",
		Tag:        "implementation",
		Decisions:  []string{"plain decision"},
		Transcript: enrichTranscript,
		Enricher:   enr,
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}

	meta, body, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatal(err)
	}

	// LLM values, not the plain inputs.
	if meta.Summary != "LLM refined summary" {
		t.Errorf("summary = %q, want LLM-refined value", meta.Summary)
	}
	if len(meta.Decisions) != 1 || meta.Decisions[0] != "LLM decision one" {
		t.Errorf("decisions = %v, want LLM decision", meta.Decisions)
	}
	if len(meta.OpenThreads) != 1 || meta.OpenThreads[0] != "LLM thread one" {
		t.Errorf("open_threads = %v, want LLM thread", meta.OpenThreads)
	}
	if meta.Tag != "refactor" {
		t.Errorf("tag = %q, want refactor", meta.Tag)
	}

	// Provenance frontmatter.
	if meta.EnrichedBy != "test-model" {
		t.Errorf("enriched_by = %q, want test-model", meta.EnrichedBy)
	}
	if meta.EnrichedAt == "" {
		t.Error("enriched_at is empty")
	}
	if _, perr := time.Parse(time.RFC3339, meta.EnrichedAt); perr != nil {
		t.Errorf("enriched_at %q does not parse as RFC3339: %v", meta.EnrichedAt, perr)
	}

	// Body fence + footer.
	if !strings.Contains(body, "<!-- enriched -->") {
		t.Errorf("body missing enriched fence:\n%s", body)
	}
	if !strings.Contains(body, "<!-- /enriched -->") {
		t.Errorf("body missing closing fence:\n%s", body)
	}
	if !strings.Contains(body, "*enriched by test-model*") {
		t.Errorf("body missing enriched footer:\n%s", body)
	}
}

func TestWriteSessionEnrichmentFailureFallsBack(t *testing.T) {
	vault := testVault(t)

	enr := enrichment.NewEnricher(mockCompleter{err: fmt.Errorf("boom")}, "test-model", 5*time.Second, "")
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project:    "test-proj",
		Summary:    "plain heuristic summary",
		Transcript: enrichTranscript,
		Enricher:   enr,
	})
	// Capture must never fail because enrichment failed.
	if err != nil {
		t.Fatalf("WriteSession should not fail on enrichment error: %v", err)
	}

	meta, body, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Summary != "plain heuristic summary" {
		t.Errorf("summary = %q, want plain heuristic summary", meta.Summary)
	}
	if meta.EnrichedBy != "" {
		t.Errorf("enriched_by = %q, want empty on failure", meta.EnrichedBy)
	}
	if strings.Contains(body, "<!-- enriched -->") {
		t.Errorf("body should not be fenced on enrichment failure:\n%s", body)
	}
}

// TestWriteSessionEmptyEnrichmentResultEnqueues covers the empty-result miss:
// a non-nil but all-empty enrichment.Result (blank summary, empty arrays,
// invalid tag) applies nothing, so the note is written PLAIN (no fence, no
// provenance) and the job is enqueued for a later drain when CWD is set.
func TestWriteSessionEmptyEnrichmentResultEnqueues(t *testing.T) {
	vault := testVault(t)
	cwd := t.TempDir()

	enr := enrichment.NewEnricher(mockCompleter{resp: emptyEnrichment}, "test-model", 5*time.Second, "")
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project:    "test-proj",
		Summary:    "plain heuristic summary",
		Transcript: enrichTranscript,
		Enricher:   enr,
		CWD:        cwd,
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}

	meta, body, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatal(err)
	}

	// Plain heuristic summary survives; no LLM values applied.
	if meta.Summary != "plain heuristic summary" {
		t.Errorf("summary = %q, want plain heuristic summary", meta.Summary)
	}
	// No provenance frontmatter on a miss.
	if meta.EnrichedBy != "" {
		t.Errorf("enriched_by = %q, want empty on empty-result miss", meta.EnrichedBy)
	}
	if meta.EnrichedAt != "" {
		t.Errorf("enriched_at = %q, want empty on empty-result miss", meta.EnrichedAt)
	}
	// No enriched fence in the body.
	if strings.Contains(body, "<!-- enriched -->") {
		t.Errorf("body should be plain on empty-result miss:\n%s", body)
	}

	// The job must be enqueued for a later drain.
	dir := filepath.Join(cwd, ".vibe-palace", "enrichment-queue")
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 queued item under %s, found %d: %v", dir, len(matches), matches)
	}
}

// TestWriteSessionEnqueuesSessionSummaryWhenCWDSet proves the new
// summarization enqueue call fires whenever p.CWD != "", independent of
// enrichment: a plain capture (no Enricher at all) still lands a job in the
// summarization queue.
func TestWriteSessionEnqueuesSessionSummaryWhenCWDSet(t *testing.T) {
	vault := testVault(t)
	cwd := t.TempDir()

	// Summary must be long enough that the rendered body clears
	// notesummary.LengthGateBytes — this test is proving the enqueue
	// happens for a note that qualifies, not exercising the length gate
	// itself (see TestWriteSessionNoSessionSummaryEnqueueForShortBody /
	// TestWriteSessionSessionSummaryEnqueueForLongBody for that).
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: strings.Repeat("plain heuristic summary ", 100),
		CWD:     cwd,
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	if result.Failed() {
		t.Fatalf("expected no failures, got %+v", result.Failures)
	}

	dir := filepath.Join(cwd, ".vibe-palace", "summarization-queue")
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 queued session-summary item under %s, found %d: %v", dir, len(matches), matches)
	}

	data, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	var item struct {
		Kind      string `json:"kind"`
		Project   string `json:"project"`
		NotePath  string `json:"note_path"`
		Iteration int    `json:"iteration"`
	}
	if err := json.Unmarshal(data, &item); err != nil {
		t.Fatal(err)
	}
	if item.Kind != "session_note" {
		t.Errorf("kind = %q, want session_note", item.Kind)
	}
	if item.Project != "test-proj" {
		t.Errorf("project = %q, want test-proj", item.Project)
	}
	if item.NotePath != result.NotePath {
		t.Errorf("note_path = %q, want %q", item.NotePath, result.NotePath)
	}
	if item.Iteration != result.Iteration {
		t.Errorf("iteration = %d, want %d", item.Iteration, result.Iteration)
	}
}

// TestWriteSessionNoSessionSummaryEnqueueForAutoCapture pins a real fix: an
// auto-capture (the hook's unattended crash-net snapshot, storage.TagAutoCapture)
// must not enqueue a summarization job even though its CWD is set — mirroring
// the friction-scoring exclusion a few lines above in WriteSession, which
// excludes the exact same tag for the exact same reason ("a crash net, not an
// interaction record"). Without this, every SessionEnd/PreCompact hook event
// in every project would enqueue a job for content this codebase already
// treats as not worth analyzing elsewhere.
func TestWriteSessionNoSessionSummaryEnqueueForAutoCapture(t *testing.T) {
	vault := testVault(t)
	cwd := t.TempDir()

	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: "unattended crash-net snapshot",
		CWD:     cwd,
		Tag:     storage.TagAutoCapture,
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	if result.Failed() {
		t.Fatalf("expected no failures, got %+v", result.Failures)
	}

	dir := filepath.Join(cwd, ".vibe-palace", "summarization-queue")
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(matches) != 0 {
		t.Fatalf("auto-capture must not enqueue a summarization job, found %d: %v", len(matches), matches)
	}
}

// TestWriteSessionNoSessionSummaryEnqueueWithoutCWD is the negative pin: a
// pure MCP-path capture (no CWD) must not create a summarization-queue
// directory at all — there is no host dir to enqueue into. It changes the
// test's own actual process cwd to a known, empty temp dir first: a bare
// "no error, no reported failure" assertion would still pass even if the
// enqueue path silently fell back to os.Getwd() instead of requiring a
// real, caller-supplied CWD — this test proves that fallback did not happen
// by checking the one place its evidence would actually land.
func TestWriteSessionNoSessionSummaryEnqueueWithoutCWD(t *testing.T) {
	vault := testVault(t)

	realCwd := t.TempDir()
	t.Chdir(realCwd)

	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: "plain heuristic summary",
		// CWD deliberately empty.
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	if result.Failed() {
		t.Fatalf("expected no failures, got %+v", result.Failures)
	}

	// Regression check: confirm nothing was created under the process's
	// ACTUAL cwd either. If EnqueueSessionSummary's caller ever silently
	// substituted os.Getwd() for an empty SessionParams.CWD, this is exactly
	// where the resulting .vibe-palace/ directory would appear.
	if _, statErr := os.Stat(filepath.Join(realCwd, ".vibe-palace")); !os.IsNotExist(statErr) {
		t.Errorf("a .vibe-palace dir was created under the process's actual cwd (%s) despite CWD being empty — the enqueue path must never fall back to os.Getwd()", realCwd)
	}
}

// TestWriteSessionNoSessionSummaryEnqueueForShortBody proves the length gate
// (notesummary.LengthGateBytes): a real, non-auto-capture note whose
// rendered body is at or under the gate must NOT enqueue a summarization
// job, even though it otherwise qualifies (has a CWD, is not auto-capture).
// This test FAILS against pre-gate code, which enqueues unconditionally for
// any non-auto-capture note with a CWD.
func TestWriteSessionNoSessionSummaryEnqueueForShortBody(t *testing.T) {
	vault := testVault(t)
	cwd := t.TempDir()

	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: "short",
		CWD:     cwd,
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	if result.Failed() {
		t.Fatalf("expected no failures, got %+v", result.Failures)
	}

	meta, body, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	_ = meta
	if len(body) > notesummary.LengthGateBytes {
		t.Fatalf("test fixture invariant broken: body length %d exceeds gate %d", len(body), notesummary.LengthGateBytes)
	}

	dir := filepath.Join(cwd, ".vibe-palace", "summarization-queue")
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(matches) != 0 {
		t.Fatalf("short-body note must not enqueue a summarization job, found %d: %v", len(matches), matches)
	}
}

// TestWriteSessionSessionSummaryEnqueueForLongBody is the positive pin
// alongside the short-body test above: a note whose rendered body is over
// notesummary.LengthGateBytes DOES still enqueue a summarization job, so the
// new gate does not silently suppress the whole feature.
func TestWriteSessionSessionSummaryEnqueueForLongBody(t *testing.T) {
	vault := testVault(t)
	cwd := t.TempDir()

	longSummary := strings.Repeat("word ", 400) // well over the gate once rendered
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: longSummary,
		CWD:     cwd,
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	if result.Failed() {
		t.Fatalf("expected no failures, got %+v", result.Failures)
	}

	_, body, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if len(body) <= notesummary.LengthGateBytes {
		t.Fatalf("test fixture invariant broken: body length %d does not exceed gate %d", len(body), notesummary.LengthGateBytes)
	}

	dir := filepath.Join(cwd, ".vibe-palace", "summarization-queue")
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(matches) != 1 {
		t.Fatalf("long-body note must enqueue exactly 1 summarization job, found %d: %v", len(matches), matches)
	}
}

// bodyOverheadForSummary writes a session carrying only the given Summary
// and returns len(body) - len(summary) — the fixed rendering overhead
// buildSessionBody adds around the Summary text (headers, newlines, etc.),
// with no Decisions/FilesChanged/OpenThreads to contribute their own
// sections. Used to construct fixture summaries that land the RENDERED body
// at an EXACT byte length, so the boundary tests below pin the gate's
// precise `>` (not `>=`) comparison rather than testing far from it.
func bodyOverheadForSummary(t *testing.T, summary string) int {
	t.Helper()
	vault := testVault(t)
	testutil.InitProject(t, vault.Root, "overhead-probe")
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "overhead-probe",
		Summary: summary,
	})
	if err != nil {
		t.Fatalf("WriteSession (overhead probe): %v", err)
	}
	_, body, err := vault.ReadSession("overhead-probe", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatalf("ReadSession (overhead probe): %v", err)
	}
	return len(body) - len(summary)
}

// TestWriteSessionNoSessionSummaryEnqueueAtExactGateBoundary pins the exact
// boundary the two tests above only bracket from a distance: a note whose
// rendered body is EXACTLY notesummary.LengthGateBytes (not just "short")
// must NOT enqueue — the gate is a strict `>`, so `==` must not qualify. An
// off-by-one (`>=` instead of `>`) would only be caught here, not by a
// far-from-the-boundary fixture.
func TestWriteSessionNoSessionSummaryEnqueueAtExactGateBoundary(t *testing.T) {
	overhead := bodyOverheadForSummary(t, "x")
	summaryLen := notesummary.LengthGateBytes - overhead
	if summaryLen < 0 {
		t.Fatalf("computed summaryLen %d is negative; overhead %d exceeds the gate", summaryLen, overhead)
	}
	summary := strings.Repeat("a", summaryLen)

	vault := testVault(t)
	cwd := t.TempDir()
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: summary,
		CWD:     cwd,
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	if result.Failed() {
		t.Fatalf("expected no failures, got %+v", result.Failures)
	}

	_, body, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if len(body) != notesummary.LengthGateBytes {
		t.Fatalf("test fixture invariant broken: body length %d != gate %d exactly", len(body), notesummary.LengthGateBytes)
	}

	dir := filepath.Join(cwd, ".vibe-palace", "summarization-queue")
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(matches) != 0 {
		t.Fatalf("a body EXACTLY at the gate must not enqueue (gate is a strict >), found %d: %v", len(matches), matches)
	}
}

// TestWriteSessionSessionSummaryEnqueueOneByteOverGateBoundary is the
// positive pin alongside the exact-boundary test above: one byte over the
// gate must enqueue.
func TestWriteSessionSessionSummaryEnqueueOneByteOverGateBoundary(t *testing.T) {
	overhead := bodyOverheadForSummary(t, "x")
	summaryLen := notesummary.LengthGateBytes - overhead + 1
	if summaryLen < 0 {
		t.Fatalf("computed summaryLen %d is negative; overhead %d exceeds the gate", summaryLen, overhead)
	}
	summary := strings.Repeat("a", summaryLen)

	vault := testVault(t)
	cwd := t.TempDir()
	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project: "test-proj",
		Summary: summary,
		CWD:     cwd,
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	if result.Failed() {
		t.Fatalf("expected no failures, got %+v", result.Failures)
	}

	_, body, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if len(body) != notesummary.LengthGateBytes+1 {
		t.Fatalf("test fixture invariant broken: body length %d != gate+1 %d", len(body), notesummary.LengthGateBytes+1)
	}

	dir := filepath.Join(cwd, ".vibe-palace", "summarization-queue")
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(matches) != 1 {
		t.Fatalf("a body one byte OVER the gate must enqueue exactly 1 job, found %d: %v", len(matches), matches)
	}
}

func TestWriteSessionNilEnricherUnchanged(t *testing.T) {
	vault := testVault(t)

	result, err := WriteSession(context.Background(), vault, SessionParams{
		Project:    "test-proj",
		Summary:    "plain heuristic summary",
		Transcript: enrichTranscript,
		// Enricher nil: enrichment disabled.
	})
	if err != nil {
		t.Fatal(err)
	}
	meta, body, err := vault.ReadSession("test-proj", result.SessionID[:10], ParseFingerprint(result.SessionID), result.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	if meta.EnrichedBy != "" || meta.EnrichedAt != "" {
		t.Errorf("nil enricher set provenance: by=%q at=%q", meta.EnrichedBy, meta.EnrichedAt)
	}
	if strings.Contains(body, "<!-- enriched -->") {
		t.Errorf("nil enricher produced fenced body:\n%s", body)
	}
}

func TestBuildSessionBodyFenceIdempotent(t *testing.T) {
	p := SessionParams{
		Summary:     "a summary",
		Decisions:   []string{"d1"},
		OpenThreads: []string{"t1"},
	}

	plain := buildSessionBody(p)

	// Adding EnrichedBy wraps the plain body verbatim in the fence.
	p.EnrichedBy = "test-model"
	fenced := buildSessionBody(p)

	if !strings.Contains(fenced, plain) {
		t.Errorf("fenced body does not contain the plain body verbatim\nplain:\n%s\nfenced:\n%s", plain, fenced)
	}
	want := "<!-- enriched -->\n" + plain + "<!-- /enriched -->\n\n*enriched by test-model*\n"
	if fenced != want {
		t.Errorf("fenced body mismatch\ngot:\n%q\nwant:\n%q", fenced, want)
	}

	// Non-enriched path must be byte-identical to legacy assembly.
	p.EnrichedBy = ""
	if got := buildSessionBody(p); got != plain {
		t.Errorf("non-enriched body changed: got %q want %q", got, plain)
	}
}

func TestParseIteration(t *testing.T) {
	tests := []struct {
		id   string
		want int
	}{
		{"2026-04-15-01", 1},
		{"2026-04-15-03", 3},
		{"2026-04-15-12", 12},
		{"bad", 0},
		{"", 0},
	}
	for _, tt := range tests {
		got := ParseIteration(tt.id)
		if got != tt.want {
			t.Errorf("ParseIteration(%q) = %d, want %d", tt.id, got, tt.want)
		}
	}
}

// C1-B2: the link step re-points OTHER notes of the session at the archive, and
// the receipt writer reports their vault-relative paths so a caller that commits
// what it wrote can name them.
func TestWriteCodexArchiveReceiptReportsTheNotesItRepointed(t *testing.T) {
	v := testVault(t)
	wrap, err := v.WriteSessionRef("test-proj", storage.SessionMeta{Date: "2026-10-30", ArchiveSessionID: "thr_repoint", Host: storage.HostCodex, HostSource: storage.HostSourceDerived, Tag: "implementation", Summary: "wrap"}, "wrap note")
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "codex.jsonl")
	if err := os.WriteFile(source, []byte("raw transcript\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	created, err := archive.Create(archive.CreateOptions{Adapter: archive.CodexRawAdapterName, SessionID: "thr_repoint", SourcePath: source, VaultRoot: v.Root, ProjectSlug: "test-proj", LockPosture: archive.LockNonBlocking})
	if err != nil {
		t.Fatal(err)
	}
	receipt, repointed, err := WriteCodexArchiveReceipt(v, "test-proj", "thr_repoint", created.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(repointed, wrap.NotePath) {
		t.Fatalf("repointed = %v, want it to include the wrap note %s", repointed, wrap.NotePath)
	}
	for _, rel := range repointed {
		if filepath.IsAbs(rel) || !strings.HasPrefix(rel, "Projects/test-proj/sessions/") {
			t.Errorf("repointed %q is not a vault-relative session note path", rel)
		}
	}
	_ = receipt
}
