// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/departure"
	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

func drainGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	cmd.Env = gitenv.SafeGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// drainGitVault turns the test vault into a committed git repo.
func drainGitVault(t *testing.T, root string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
		{"add", "-A"},
		{"commit", "-q", "--allow-empty", "-m", "seed"},
	} {
		drainGit(t, root, args...)
	}
}

func drainPutFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func drainHeadFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, f := range strings.Split(drainGit(t, root, "show", "--name-only", "--format=", "HEAD"), "\n") {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// pairOf returns the vault-relative manifest and blob of the archive made for
// session (the day in the name is the host's local day, so it is globbed, not
// spelled).
func pairOf(t *testing.T, vault, session string) (manifest, blob string) {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(vault, "Projects", "p", "transcripts", "*-"+session+".manifest.json"))
	if err != nil || len(m) != 1 {
		t.Fatalf("manifest for %s: %v (err %v)", session, m, err)
	}
	rel, err := filepath.Rel(vault, m[0])
	if err != nil {
		t.Fatal(err)
	}
	manifest = filepath.ToSlash(rel)
	return manifest, strings.TrimSuffix(manifest, ".manifest.json") + ".jsonl.zst"
}

// The child's flags: --owned repeats and --commit-only is a bool.
func TestDrainArchivesParsesReceiptManifest(t *testing.T) {
	fv, err := cli.ParseFlags(drainArchivesFlags, []string{"--vault-root", "/v", "--project", "p",
		"--owned", "Projects/p/transcripts/m.manifest.json", "--receipt-manifest", "Projects/p/transcripts/m.manifest.json"})
	if err != nil {
		t.Fatal(err)
	}
	if got := fv.Get("--receipt-manifest"); got != "Projects/p/transcripts/m.manifest.json" {
		t.Fatalf("--receipt-manifest = %q", got)
	}
}

func TestDrainArchivesParsesOwnedAndCommitOnly(t *testing.T) {
	fv, err := cli.ParseFlags(drainArchivesFlags, []string{
		"--vault-root", "/v", "--project", "p", "--first", "abc",
		"--owned", "Projects/p/sessions/a.md", "--owned", "Projects/p/sessions/b.md", "--commit-only"})
	if err != nil {
		t.Fatal(err)
	}
	if got := fv.GetAll("--owned"); !slices.Equal(got, []string{"Projects/p/sessions/a.md", "Projects/p/sessions/b.md"}) {
		t.Fatalf("--owned = %v", got)
	}
	if !fv.Bool("--commit-only") {
		t.Fatal("--commit-only not parsed")
	}
}

// The child commits exactly the validated --owned list, locally, and the run
// adds nothing to tidy's Swept; foreign dirt stays dirty.
func TestDrainOwnedCommitsExactlyTheList(t *testing.T) {
	vault := setupTestVaultEnv(t)
	drainArchiveOf(t, vault, "p", "S0", time.Date(2026, 5, 13, 2, 0, 0, 0, time.UTC))
	drainGitVault(t, vault)

	drainArchiveOf(t, vault, "p", "S1", time.Date(2026, 5, 14, 2, 0, 0, 0, time.UTC))
	manifest, blob := pairOf(t, vault, "S1")
	drainPutFile(t, vault, "Projects/p/sessions/2026-05-14-foreign-01.md", "foreign\n")
	drainPutFile(t, vault, "stray.txt", "x\n")
	before, err := storage.TidyScan(vault)
	if err != nil {
		t.Fatal(err)
	}
	head := drainGit(t, vault, "rev-parse", "HEAD")

	var errOut bytes.Buffer
	code := runDrainArchives(context.Background(), vault, "p", "", drainCommit{owned: []string{manifest, blob}, commitOnly: true}, &errOut)
	if code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if drainGit(t, vault, "rev-parse", "HEAD") == head {
		t.Fatal("no commit was made")
	}
	if got := drainHeadFiles(t, vault); !slices.Equal(sorted(got), sorted([]string{manifest, blob})) {
		t.Fatalf("HEAD files = %v, want exactly %v", got, []string{manifest, blob})
	}
	after, err := storage.TidyScan(vault)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range after.Swept {
		if !slices.Contains(before.Swept, p) {
			t.Errorf("the run left %q for tidy", p)
		}
	}
	if !slices.Contains(after.Swept, "Projects/p/sessions/2026-05-14-foreign-01.md") {
		t.Error("foreign dirt was swept")
	}
	if !strings.Contains(drainGit(t, vault, "status", "--porcelain", "-uall"), "stray.txt") {
		t.Error("stray.txt was committed")
	}
}

func sorted(s []string) []string { s = slices.Clone(s); slices.Sort(s); return s }

// --commit-only commits and stops: nothing is ingested.
func TestDrainCommitOnlySkipsIngest(t *testing.T) {
	vault := setupTestVaultEnv(t)
	drainGitVault(t, vault)
	m := drainArchiveOf(t, vault, "p", "S1", time.Date(2026, 5, 14, 2, 0, 0, 0, time.UTC))
	manifest, blob := pairOf(t, vault, "S1")
	var errOut bytes.Buffer
	if code := runDrainArchives(context.Background(), vault, "p", m.SourceSHA256, drainCommit{owned: []string{manifest, blob}, commitOnly: true}, &errOut); code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if drainLedger(t, vault, "p").Exists() {
		t.Fatal("--commit-only ingested: a ledger exists")
	}
	if len(drainHeadFiles(t, vault)) != 2 {
		t.Fatalf("HEAD files = %v", drainHeadFiles(t, vault))
	}
}

// The commit runs BEFORE the config load: a project config the drain cannot
// load ends the ingest ("nothing ingested") and must not skip the commit.
func TestDrainCommitRunsEvenWhenTheProjectConfigWillNotLoad(t *testing.T) {
	vault := setupTestVaultEnv(t)
	drainGitVault(t, vault)
	drainArchiveOf(t, vault, "p", "S1", time.Date(2026, 5, 14, 2, 0, 0, 0, time.UTC))
	manifest, blob := pairOf(t, vault, "S1")
	cfg, err := storage.HostProjectConfigPath("p")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("this is = not [valid toml"), 0o644); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	if code := runDrainArchives(context.Background(), vault, "p", "", drainCommit{owned: []string{manifest, blob}}, &errOut); code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if got := drainHeadFiles(t, vault); len(got) != 2 {
		t.Fatalf("the commit was skipped when the config would not load: HEAD files = %v", got)
	}
}

// D2-F2: the project departed between the hook's launch and the child. The
// commit refuses, nothing is staged or committed, and the child still exits 0.
func TestDrainOwnedIsRefusedWhenTheProjectDepartedMeanwhile(t *testing.T) {
	vault := setupTestVaultEnv(t)
	drainArchiveOf(t, vault, "p", "S0", time.Date(2026, 5, 13, 2, 0, 0, 0, time.UTC))
	drainGitVault(t, vault)
	rec, err := (departure.Record{Slug: "p", Kind: departure.Deleted, Date: "2026-12-17"}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	drainPutFile(t, vault, departure.RelPath("p"), string(rec))
	drainGit(t, vault, "rm", "-q", "-r", "Projects/p")
	drainGit(t, vault, "add", "-A")
	drainGit(t, vault, "commit", "-q", "-m", "p departed")
	// The late artifacts of the (now departed) project, written after launch.
	manifest, blob := "Projects/p/transcripts/2026-12-17-late.manifest.json", "Projects/p/transcripts/2026-12-17-late.jsonl.zst"
	drainPutFile(t, vault, manifest, "{}\n")
	drainPutFile(t, vault, blob, "z\n")
	idx := filepath.Join(vault, ".git", "index")
	before, _ := os.ReadFile(idx)
	head := drainGit(t, vault, "rev-parse", "HEAD")

	var errOut bytes.Buffer
	if code := runDrainArchives(context.Background(), vault, "p", "", drainCommit{owned: []string{manifest, blob}, commitOnly: true}, &errOut); code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	after, _ := os.ReadFile(idx)
	if drainGit(t, vault, "rev-parse", "HEAD") != head || !bytes.Equal(before, after) {
		t.Fatal("a departed project's artifacts were staged or committed")
	}
}

// A vault root that no longer exists: one logged failure, exit 0, no panic.
func TestDrainOwnedWithAMissingVaultRootExitsZero(t *testing.T) {
	setupTestVaultEnv(t)
	gone := filepath.Join(t.TempDir(), "gone")
	var errOut bytes.Buffer
	manifest, blob := "Projects/p/transcripts/x.manifest.json", "Projects/p/transcripts/x.jsonl.zst"
	if code := runDrainArchives(context.Background(), gone, "p", "", drainCommit{owned: []string{manifest, blob}, commitOnly: true}, &errOut); code != cli.ExitOK {
		t.Fatalf("exit %d", code)
	}
}
