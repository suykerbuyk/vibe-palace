// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/archive/dedupe"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

func dedupeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s: %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

// dedupeFixtureVault is a committed git vault with one session archived twice
// (the older a byte prefix of the newer) in each of two adapters.
func dedupeFixtureVault(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dedupeGit(t, root, "init", "-q", "-b", "main")
	dedupeGit(t, root, "config", "user.email", "t@example.com")
	dedupeGit(t, root, "config", "user.name", "T")
	if err := surface.WriteFormat(root, surface.RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	testutil.InitProject(t, root, "proj")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".vp-locks/\n*.bak\n*.new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recs := func(n int) []byte {
		var b strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "{\"r\":\"%04d\"}\n", i)
		}
		return []byte(b.String())
	}
	put := func(adapter, day, session, at string, n int) {
		content := recs(n)
		var buf bytes.Buffer
		w, _ := zstd.NewWriter(&buf)
		_, _ = w.Write(content)
		_ = w.Close()
		sum := sha256.Sum256(content)
		m := &archive.Manifest{SchemaVersion: 1, Adapter: adapter, SessionID: session, SourceSHA256: hex.EncodeToString(sum[:]),
			SourceBytes: int64(len(content)), CompressedBytes: int64(buf.Len()), ProjectSlug: "proj", CapturedAt: at}
		mb, _ := archive.MarshalManifest(m)
		stem := filepath.Join(root, "Projects", "proj", "transcripts", day+"-"+session)
		if err := os.MkdirAll(filepath.Dir(stem), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stem+".jsonl.zst", buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stem+".manifest.json", mb, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("codex-raw", "2026-12-10", "cx1", "2026-12-10T10:00:00Z", 10)
	put("codex-raw", "2026-12-11", "cx1", "2026-12-11T10:00:00Z", 40)
	put("claude-code", "2026-12-10", "cc1", "2026-12-10T10:00:00Z", 10)
	put("claude-code", "2026-12-11", "cc1", "2026-12-11T10:00:00Z", 40)
	dedupeGit(t, root, "add", "-A")
	dedupeGit(t, root, "commit", "-q", "-m", "fixture")
	return root
}

func runDedupe(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	stdout = captureStdout(t, func() {
		stderr = captureStderr(t, func() { code = cmdArchiveDedupe().Run(args) })
	})
	return code, stdout, stderr
}

func TestArchiveDedupeFlagValidation(t *testing.T) {
	root := dedupeFixtureVault(t)
	for name, args := range map[string][]string{
		"neither project flag":     {"--vault", root},
		"both project flags":       {"--vault", root, "--project", "proj", "--all-projects"},
		"unknown adapter":          {"--vault", root, "--all-projects", "--adapter", "nope"},
		"zed (out of v1 scope)":    {"--vault", root, "--all-projects", "--adapter", "zed"},
		"inline (out of v1 scope)": {"--vault", root, "--all-projects", "--adapter", "inline"},
	} {
		if code, _, stderr := runDedupe(t, args...); code != cli.ExitUser || stderr == "" {
			t.Errorf("%s: exit %d stderr %q", name, code, stderr)
		}
	}
}

func TestArchiveDedupeDryRunThenApply(t *testing.T) {
	root := dedupeFixtureVault(t)
	head := dedupeGit(t, root, "rev-parse", "HEAD")

	code, stdout, stderr := runDedupe(t, "--vault", root, "--all-projects", "--json")
	if code != cli.ExitOK {
		t.Fatalf("exit %d stderr %s stdout %s", code, stderr, stdout)
	}
	var rep dedupe.Report
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, stdout)
	}
	// Default scope covers BOTH adapters.
	if rep.Apply || rep.Totals.ByAdapter["codex-raw"] == nil || rep.Totals.ByAdapter["claude-code"] == nil {
		t.Fatalf("report = %+v", rep.Totals)
	}
	if got := dedupeGit(t, root, "rev-parse", "HEAD"); got != head {
		t.Fatal("a dry run committed")
	}

	// Text form, narrowed to one adapter.
	code, stdout, _ = runDedupe(t, "--vault", root, "--project", "proj", "--adapter", "codex-raw")
	if code != cli.ExitOK || !strings.Contains(stdout, "DRY RUN") || !strings.Contains(stdout, "codex-raw") || strings.Contains(stdout, "claude-code") {
		t.Fatalf("exit %d\n%s", code, stdout)
	}

	// Apply (no remote: LOCAL-ONLY victims need the flag).
	if code, _, stderr = runDedupe(t, "--vault", root, "--all-projects", "--apply"); code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(root, "Projects/proj/transcripts/2026-12-10-cx1.manifest.json")); err != nil {
		t.Fatalf("a LOCAL-ONLY victim was removed without --allow-local-history: %v", err)
	}
	code, stdout, stderr = runDedupe(t, "--vault", root, "--all-projects", "--apply", "--allow-local-history")
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	for _, rel := range []string{"2026-12-10-cx1", "2026-12-10-cc1"} {
		for _, ext := range []string{".manifest.json", ".jsonl.zst"} {
			if _, err := os.Stat(filepath.Join(root, "Projects/proj/transcripts", rel+ext)); err == nil {
				t.Fatalf("%s%s should be removed", rel, ext)
			}
		}
	}
	if !strings.Contains(stdout, "never pushed") {
		t.Fatalf("the report must say the commit was not pushed:\n%s", stdout)
	}
}

// A refusal exits 1 and changes nothing.
func TestArchiveDedupeRefusalExitsUserAndChangesNothing(t *testing.T) {
	root := dedupeFixtureVault(t)
	if err := os.WriteFile(filepath.Join(root, ".git", "CHERRY_PICK_HEAD"), []byte(dedupeGit(t, root, "rev-parse", "HEAD")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ := runDedupe(t, "--vault", root, "--all-projects", "--apply", "--allow-local-history")
	if code != cli.ExitUser || !strings.Contains(stdout, "REFUSED") {
		t.Fatalf("exit %d\n%s", code, stdout)
	}
	if _, err := os.Stat(filepath.Join(root, "Projects/proj/transcripts/2026-12-10-cx1.manifest.json")); err != nil {
		t.Fatal("a refused run removed a file")
	}
}

func TestArchiveDedupeNotInsideAnotherRepoOrNotGit(t *testing.T) {
	plain := t.TempDir()
	if code, _, stderr := runDedupe(t, "--vault", plain, "--all-projects"); code != cli.ExitUser || !strings.Contains(stderr, "not a git repository") {
		t.Fatalf("exit %d stderr %s", code, stderr)
	}
}
