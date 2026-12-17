// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/embedder"
	"github.com/suykerbuyk/vibe-palace/internal/ingest"
)

// These tests pin that cmd/vp hands its free-space seam to the disk/inode
// watchdog at every index-run site. TestMain installs a "plenty" reader for the
// whole binary so that no other test reads the host's free space; without these
// tests that default could mask a site that stopped consulting the watchdog.
// Each installs a counting reader that reports space below the reserve, so they
// hold on any host: the counter proves the site read the seam, the refusal
// proves the watchdog acted on it.

// lowInodes is far below ingest.DefaultReserveInodes, with bytes to spare, so
// only the inode floor fires.
func lowInodes() *countingFreeSpace {
	return &countingFreeSpace{free: ingest.FreeSpace{Bytes: 100 << 30, Inodes: 10, HasInodes: true}}
}

// dispatchVPCaptured is dispatchVP with stdout and stderr captured. The
// `vp index rebuild` handler writes to os.Stdout and os.Stderr directly, so
// both are swapped for files for the call, and restored by a defer.
func dispatchVPCaptured(t *testing.T, argv ...string) (code int, out, errOut string) {
	t.Helper()
	// Its own parallel guard: t.Setenv panics under t.Parallel, so the swap of
	// the process-wide os.Stdout/os.Stderr below cannot race another test.
	t.Setenv(freeSpaceSeamEnv, "captured")
	dir := t.TempDir()
	capture := func(name string) *os.File {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	of, ef := capture("stdout"), capture("stderr")
	prevOut, prevErr := os.Stdout, os.Stderr
	// Restored even if dispatchVP panics or calls t.Fatal.
	defer func() {
		os.Stdout, os.Stderr = prevOut, prevErr
		of.Close()
		ef.Close()
	}()
	os.Stdout, os.Stderr = of, ef
	code = dispatchVP(t, argv...)
	o, _ := os.ReadFile(of.Name())
	e, _ := os.ReadFile(ef.Name())
	return code, string(o), string(e)
}

// localTree lists every path under palace/.local, relative to it.
func localTree(t *testing.T, vault string) []string {
	t.Helper()
	root := filepath.Join(vault, "palace", ".local")
	var got []string
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel, _ := filepath.Rel(root, p); rel != "." {
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	sort.Strings(got)
	return got
}

// assertRefusedBeforeAnyWrite: the start refusal comes before the run lock and
// before any archive is opened, so palace/.local holds nothing but the log
// file the command opens first — no locks/ (no index-run.lock or holder), no
// per-project index store — and the ledger has no session.
func assertRefusedBeforeAnyWrite(t *testing.T, vault string) {
	t.Helper()
	if got := localTree(t, vault); len(got) != 1 || got[0] != "vp.log" {
		t.Fatalf("palace/.local after a refused run = %v, want only [vp.log]", got)
	}
	if s, ok := drainLedger(t, vault, "p").Session("S"); ok {
		t.Fatalf("a refused run committed session S: %+v", s)
	}
}

func watchdogFixture(t *testing.T) string {
	t.Helper()
	vault := setupTestVaultEnv(t)
	stubVaultEmbedder(t, embedder.NewMock(384))
	setHostGlobalTranscripts(t, vault, true)
	drainArchiveOf(t, vault, "p", "S", time.Date(2026, 5, 13, 2, 0, 0, 0, time.UTC))
	if got := localTree(t, vault); len(got) != 0 {
		t.Fatalf("PRESENCE: palace/.local before the run = %v, want empty", got)
	}
	return vault
}

// TestIndexRebuildRefusesThroughTheFreeSpaceSeam: `vp index rebuild` (site A1,
// ingest.Rebuild) reads ingestFreeSpace and refuses at the start check.
//
// Mutation (M1): drop FreeSpace from the RebuildOptions literal in
// runIndexRebuild — the seam is never read (calls == 0).
func TestIndexRebuildRefusesThroughTheFreeSpaceSeam(t *testing.T) {
	vault := watchdogFixture(t)
	fake := lowInodes()
	stubIngestFreeSpace(t, fake)

	code, _, errOut := dispatchVPCaptured(t, "index", "rebuild", "p", "--vault-root", vault, "--transcripts", "--no-embed")
	if fake.Calls() == 0 {
		t.Fatalf("vp index rebuild never read the free-space seam (exit %d, stderr %q)", code, errOut)
	}
	if code != cli.ExitUser {
		t.Fatalf("exit %d, want %d (ExitUser); stderr %q", code, cli.ExitUser, errOut)
	}
	if !strings.Contains(errOut, "free-space reserve would be crossed") {
		t.Fatalf("stderr lacks the reserve refusal: %q", errOut)
	}
	assertRefusedBeforeAnyWrite(t, vault)
}

// TestIndexRebuildDryRunRefusesThroughTheFreeSpaceSeam: --dry-run (site A2,
// ingest.DryRun) builds its own watchdog from the same options; it reads the
// seam, prints the seam's figure, and refuses.
//
// Mutation (M1): as above.
func TestIndexRebuildDryRunRefusesThroughTheFreeSpaceSeam(t *testing.T) {
	vault := watchdogFixture(t)
	fake := lowInodes()
	stubIngestFreeSpace(t, fake)

	code, out, errOut := dispatchVPCaptured(t, "index", "rebuild", "p", "--vault-root", vault, "--transcripts", "--no-embed", "--dry-run")
	if fake.Calls() == 0 {
		t.Fatalf("vp index rebuild --dry-run never read the free-space seam (exit %d, stderr %q)", code, errOut)
	}
	if code != cli.ExitUser {
		t.Fatalf("exit %d, want %d (ExitUser); stderr %q", code, cli.ExitUser, errOut)
	}
	if !strings.Contains(errOut, "vp index rebuild --dry-run: ") || !strings.Contains(errOut, "free-space reserve would be crossed") {
		t.Fatalf("stderr lacks the dry-run reserve refusal: %q", errOut)
	}
	if !strings.Contains(out, " 10 inodes") {
		t.Fatalf("the dry run did not report the seam's free figure:\n%s", out)
	}
	assertRefusedBeforeAnyWrite(t, vault)
}

// TestDrainArchivesStopsThroughTheFreeSpaceSeam: `vp drain archives` (site B)
// hands the seam to ingest.ReserveCheckpoint. IngestArchive calls the
// checkpoint before the ledger commit, so the trigger's archive is NOT
// committed; the drain still exits 0 and logs the stop.
//
// Mutation (M2): revert to ReserveCheckpoint(nil, ...) — the seam is never read.
func TestDrainArchivesStopsThroughTheFreeSpaceSeam(t *testing.T) {
	vault := setupTestVaultEnv(t)
	setHostGlobalTranscripts(t, vault, true)
	stubVaultEmbedder(t, embedder.NewMock(384))
	m := drainArchiveOf(t, vault, "p", "S", time.Date(2026, 5, 13, 2, 0, 0, 0, time.UTC))
	fake := lowInodes()
	stubIngestFreeSpace(t, fake)

	var errOut bytes.Buffer
	if code := runDrainArchives(context.Background(), vault, "p", m.SourceSHA256, drainCommit{}, &errOut); code != cli.ExitOK {
		t.Fatalf("exit %d, want ExitOK (the drain always exits 0): %s", code, errOut.String())
	}
	if fake.Calls() == 0 {
		t.Fatal("vp drain archives never read the free-space seam")
	}
	if s, ok := drainLedger(t, vault, "p").Session("S"); ok {
		t.Fatalf("a drain under the reserve committed session S: %+v", s)
	}
	logData, err := os.ReadFile(filepath.Join(vault, "palace", ".local", "vp.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), `"stopped":"checkpoint"`) {
		t.Fatalf("vp.log does not record a checkpoint stop:\n%s", logData)
	}
}

// TestTheProductionFreeSpaceReaderIsThePlatformDefault: the value the package
// initialised ingestFreeSpace to — captured by TestMain before it installs
// plentyFreeSpace — is nil, so production falls back to ingest's platform
// statfs reader.
//
// Mutation (M3): give the var any non-nil initializer.
func TestTheProductionFreeSpaceReaderIsThePlatformDefault(t *testing.T) {
	if productionIngestFreeSpace != nil {
		t.Fatalf("ingestFreeSpace is initialised to %T in production; it must be nil (the platform statfs reader)", productionIngestFreeSpace)
	}
}
