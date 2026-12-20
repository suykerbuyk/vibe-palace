// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// codexArchiveOf archives a Codex transcript for session in project p WITHOUT a
// receipt (the state a hook that lost the lock race leaves) and returns the
// vault-relative manifest and blob.
func codexArchiveOf(t *testing.T, vault, session string) (manifest, blob string) {
	t.Helper()
	testutil.InitProject(t, vault, "p")
	drainPutFile(t, vault, "Projects/p/resume.md", "# p\n")
	src := filepath.Join(t.TempDir(), session+".jsonl")
	if err := os.WriteFile(src, []byte(fmt.Sprintf("{\"session\":%q}\n", session)), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := archive.Create(archive.CreateOptions{
		Adapter: archive.CodexRawAdapterName, SessionID: session, SourcePath: src, SourceCWD: t.TempDir(),
		VaultRoot: vault, ProjectSlug: "p", LockPosture: archive.LockNonBlocking, MaxArchiveBytes: archive.DefaultMaxArchiveBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(vault, res.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest = filepath.ToSlash(rel)
	return manifest, strings.TrimSuffix(manifest, ".manifest.json") + ".jsonl.zst"
}

// receiptNotes returns every receipt note of the project keyed by archive session id.
func receiptNotes(t *testing.T, vault string) map[string][]storage.SessionMeta {
	t.Helper()
	rows, _, err := storage.NewVault(vault).ListSessions("p", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]storage.SessionMeta{}
	for _, r := range rows {
		if r.ArchiveSessionIDSource == storage.ArchiveIDSourceCodexSessionEnd {
			out[r.ArchiveSessionID] = append(out[r.ArchiveSessionID], r)
		}
	}
	return out
}

func manifestNote(t *testing.T, vault, manifestRel string) string {
	t.Helper()
	m, err := archive.ReadManifest(filepath.Join(vault, filepath.FromSlash(manifestRel)))
	if err != nil {
		t.Fatal(err)
	}
	return m.VaultRelSessionNote
}

func holdThenRelease(t *testing.T, vault, path string, d time.Duration) {
	t.Helper()
	release, err := vaultlock.Acquire(vault, path)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(d)
		_ = release()
	}()
}

func sessionsDir(t *testing.T, vault string) string {
	t.Helper()
	dir, err := storage.NewVault(vault).SessionDir("p")
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.NewVault(vault).EnsureVaultDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The child writes the receipt the hook could not, with the sessions lock held
// for a while, then commits note + pair together (T3). The receipt note is not
// in --owned: the child adds what it wrote.
func TestDrainWritesTheReceiptThenCommitsIt(t *testing.T) {
	vault := setupTestVaultEnv(t)
	drainGitVault(t, vault)
	manifest, blob := codexArchiveOf(t, vault, "thr_child")
	holdThenRelease(t, vault, sessionsDir(t, vault), 200*time.Millisecond)

	var errOut bytes.Buffer
	if code := runDrainArchives(context.Background(), vault, "p", "", drainCommit{
		owned: []string{manifest, blob}, commitOnly: true, receiptManifest: manifest}, &errOut); code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	notes := receiptNotes(t, vault)["thr_child"]
	if len(notes) != 1 {
		t.Fatalf("%d receipt notes, want 1", len(notes))
	}
	if notes[0].Archive == "" {
		t.Error("the receipt has no forward archive link")
	}
	if got := manifestNote(t, vault, manifest); got != notes[0].NotePath {
		t.Fatalf("manifest back-link = %q, want %q", got, notes[0].NotePath)
	}
	if got, want := sorted(drainHeadFiles(t, vault)), sorted([]string{manifest, blob, notes[0].NotePath}); !slices.Equal(got, want) {
		t.Fatalf("HEAD files = %v, want note + pair %v", got, want)
	}
	if dirt := drainGit(t, vault, "status", "--porcelain", "-uall", "--", "Projects/p/sessions", "Projects/p/transcripts"); dirt != "" {
		t.Errorf("left dirt: %q", dirt)
	}
}

// F1: --receipt-manifest must be one of the validated --owned paths, under the
// project's transcripts, and a codex-raw manifest. Anything else is refused:
// no receipt is written, and the owned pair is still committed.
func TestDrainRefusesAnUnownedOrForeignReceiptManifest(t *testing.T) {
	cases := []struct {
		name string
		// build returns the owned list and the --receipt-manifest value.
		build func(t *testing.T, vault string) (owned []string, receipt string)
	}{
		{"manifest not among --owned", func(t *testing.T, vault string) ([]string, string) {
			m, b := codexArchiveOf(t, vault, "thr_a")
			m2, _ := codexArchiveOf(t, vault, "thr_b")
			return []string{m, b}, m2
		}},
		{"owned but outside the project's transcripts", func(t *testing.T, vault string) ([]string, string) {
			m, b := codexArchiveOf(t, vault, "thr_a")
			drainPutFile(t, vault, "Projects/p/sessions/x.manifest.json", "{}\n")
			return []string{m, b, "Projects/p/sessions/x.manifest.json"}, "Projects/p/sessions/x.manifest.json"
		}},
		{"owned codex-less (claude-code) manifest", func(t *testing.T, vault string) ([]string, string) {
			man := drainArchiveOf(t, vault, "p", "S1", time.Date(2026, 5, 14, 2, 0, 0, 0, time.UTC))
			_ = man
			m, b := pairOf(t, vault, "S1")
			return []string{m, b}, m
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vault := setupTestVaultEnv(t)
			drainGitVault(t, vault)
			owned, receipt := tc.build(t, vault)
			head := drainGit(t, vault, "rev-parse", "HEAD")
			var errOut bytes.Buffer
			if code := runDrainArchives(context.Background(), vault, "p", "", drainCommit{owned: owned, commitOnly: true, receiptManifest: receipt}, &errOut); code != cli.ExitOK {
				t.Fatalf("exit %d: %s", code, errOut.String())
			}
			if n := len(receiptNotes(t, vault)); n != 0 {
				t.Errorf("%d receipt notes written for a refused manifest", n)
			}
			if drainGit(t, vault, "rev-parse", "HEAD") == head {
				t.Error("the refusal also skipped the owned commit")
			}
		})
	}
}

// B2 (integrated): several receipt children run CONCURRENTLY behind a barrier
// while the sessions-directory lock is held and then released, one of them also
// meeting a manifest lock. Every receipt, every back-link and every owned path
// must close and be committed, with no duplicate note per session.
//
// The children run with commitOnly so the ingest tail (orthogonal to the
// receipt, and slow/noisy for N archives) stays out; the receipt-then-commit
// legs are the real runDrainArchives code.
func TestConcurrentReceiptChildrenAllClose(t *testing.T) {
	const n = 6
	vault := setupTestVaultEnv(t)
	drainGitVault(t, vault)
	type pair struct{ manifest, blob, id string }
	pairs := make([]pair, n)
	for i := range pairs {
		id := fmt.Sprintf("thr_conc_%d", i)
		m, b := codexArchiveOf(t, vault, id)
		pairs[i] = pair{m, b, id}
	}
	holdThenRelease(t, vault, sessionsDir(t, vault), 150*time.Millisecond)
	holdThenRelease(t, vault, filepath.Join(vault, filepath.FromSlash(pairs[0].manifest)), 250*time.Millisecond)

	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make([]int, n)
	outs := make([]bytes.Buffer, n)
	for i := range pairs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i] = runDrainArchives(context.Background(), vault, "p", "", drainCommit{
				owned: []string{pairs[i].manifest, pairs[i].blob}, commitOnly: true, receiptManifest: pairs[i].manifest}, &outs[i])
		}()
	}
	close(start)
	wg.Wait()

	notes := receiptNotes(t, vault)
	for i, p := range pairs {
		if codes[i] != cli.ExitOK {
			t.Errorf("child %d exit %d", i, codes[i])
		}
		got := notes[p.id]
		if len(got) != 1 {
			t.Errorf("%s: %d receipt notes, want 1", p.id, len(got))
			continue
		}
		if back := manifestNote(t, vault, p.manifest); back != got[0].NotePath {
			t.Errorf("%s: manifest back-link %q, want %q", p.id, back, got[0].NotePath)
		}
		if tracked := drainGit(t, vault, "ls-files", "--", p.manifest, p.blob, got[0].NotePath); strings.Count(tracked, "\n") != 2 {
			t.Errorf("%s: pair and note not all committed: %q", p.id, tracked)
		}
	}
	if dirt := drainGit(t, vault, "status", "--porcelain", "-uall", "--", "Projects/p/sessions", "Projects/p/transcripts"); dirt != "" {
		t.Errorf("left dirt after every child: %q", dirt)
	}
}
