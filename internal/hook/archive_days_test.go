// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package hook

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// ADR-001 amendment 2026-12-21: a Claude Code session archived by SessionEnd or
// PreCompact on different calendar days keeps ONE live archive, at the first-day
// path, and a grown source replaces it in place.
func TestRun_ClaudeSessionAcrossDaysKeepsOneArchive(t *testing.T) {
	vaultRoot := t.TempDir()
	testutil.InitProject(t, vaultRoot, "test-project")
	cwd := t.TempDir()
	writeVibeMarker(t, cwd)
	claimDir := filepath.Join(cwd, ".vibe-palace")
	if err := os.MkdirAll(claimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, cwd, "initial commit")
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(transcript, []byte(fakeTranscript), 0o644); err != nil {
		t.Fatal(err)
	}
	d1 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	run := func(event string, day time.Time) *Result {
		t.Helper()
		res, err := Run(context.Background(), Payload{SessionID: "claude-days", TranscriptPath: transcript, CWD: cwd, HookEventName: event},
			RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "test", ClaimDir: claimDir,
				Now: func() time.Time { return day }})
		if err != nil {
			t.Fatalf("Run %s: %v", event, err)
		}
		if res.Error != "" {
			t.Fatalf("Run %s archive error: %s", event, res.Error)
		}
		return res
	}
	first := run("PreCompact", d1)
	if err := os.WriteFile(transcript, []byte(fakeTranscript+`{"type":"user","message":{"role":"user","content":"more"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := run("SessionEnd", d1.AddDate(0, 0, 3))
	entries, err := archive.ListEntries(vaultRoot, "test-project")
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %d (%v), want one archive across two days", len(entries), err)
	}
	if second.ArchivePath != first.ArchivePath || !strings.Contains(second.ArchivePath, "2026-12-10-claude-days") {
		t.Fatalf("second archive path %s, want the first-day %s", second.ArchivePath, first.ArchivePath)
	}
	if second.ArchiveSkipped {
		t.Fatal("a grown source must replace the archive, not Skip")
	}
	if want := int64(len(fakeTranscript) + len(`{"type":"user","message":{"role":"user","content":"more"}}`+"\n")); entries[0].Manifest.SourceBytes != want {
		t.Fatalf("source_bytes = %d, want %d (the grown source)", entries[0].Manifest.SourceBytes, want)
	}
}

// Measurement only (no threshold: the Claude hook has no enforced deadline).
// Set VP_MEASURE_CEILING=1 to time a ceiling-sized non-superset capture through
// Run, and a ceiling-sized proven-superset replace.
func TestRun_ClaudeCeilingSizedReplaceTiming(t *testing.T) {
	if os.Getenv("VP_MEASURE_CEILING") == "" {
		t.Skip("set VP_MEASURE_CEILING=1 to measure")
	}
	vaultRoot := t.TempDir()
	testutil.InitProject(t, vaultRoot, "test-project")
	cwd := t.TempDir()
	writeVibeMarker(t, cwd)
	claimDir := filepath.Join(cwd, ".vibe-palace")
	if err := os.MkdirAll(claimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, cwd, "initial commit")
	rnd := func(n int) []byte {
		b := make([]byte, n)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	base := rnd(17 << 20) // incompressible: compressed ~ source, near the 18 MiB ceiling
	if err := os.WriteFile(transcript, base, 0o600); err != nil {
		t.Fatal(err)
	}
	d1 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	run := func(label string, day time.Time) {
		t.Helper()
		start := time.Now()
		res, err := Run(context.Background(), Payload{SessionID: "ceiling", TranscriptPath: transcript, CWD: cwd, HookEventName: "PreCompact"},
			RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "test", ClaimDir: claimDir,
				Now: func() time.Time { return day }})
		t.Logf("MEASURED %s: %s err=%v archiveErr=%q", label, time.Since(start), err, res.Error)
		if err != nil || res.Error != "" {
			t.Fatalf("%s failed", label)
		}
	}
	run("first capture", d1)
	if err := os.WriteFile(transcript, append(append([]byte{}, base...), rnd(256<<10)...), 0o600); err != nil {
		t.Fatal(err)
	}
	run("ceiling-sized proven-superset replace", d1.AddDate(0, 0, 1))
	if err := os.WriteFile(transcript, rnd(17<<20+512*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	run("ceiling-sized non-superset replace", d1.AddDate(0, 0, 2))
}
