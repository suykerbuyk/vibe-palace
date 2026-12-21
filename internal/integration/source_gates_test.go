// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The source gates (make fmt-check, scripts/check-architecture-citations.sh)
// must read the sources cmd/go would compile and nothing else. An operator or
// Chair checkout accumulates git-ignored scratch trees (.chair-scratch, .cache,
// .vp/tmp) holding whole copies of the source; a gate whose verdict depends on
// them cannot run in place. These tests drive the REAL Makefile and the REAL
// script against a throwaway fixture tree and assert on exit status and the
// named files, never on stderr as a whole: running the repo Makefile from a
// fixture cwd prints parse-time `sed: can't read internal/surface/...` lines
// (Makefile:11, :16 use paths relative to the repo), which are noise and not
// a failure.

const (
	unformattedGo = "package p\nfunc  f( ){}\n"
	formattedGo   = "package p\n"
	syntaxErrGo   = "package p\nfunc (\n"
)

// writeFixture writes each rel path under root with its content.
func writeFixture(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// runFixtureMake runs `make -C fixture -f <repo>/Makefile args...` and returns
// the exit code and combined output. The fixture is not a git tree.
func runFixtureMake(t *testing.T, fixture string, args ...string) (int, string) {
	t.Helper()
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not installed")
	}
	if _, err := exec.LookPath("gofmt"); err != nil {
		t.Skip("gofmt not installed")
	}
	argv := append([]string{"-C", fixture, "-f", filepath.Join(moduleRoot(t), "Makefile")}, args...)
	out, err := exec.Command("make", argv...).CombinedOutput()
	return exitCode(t, err), string(out)
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	t.Fatalf("could not run: %v", err)
	return -1
}

// TestFmtCheckGatesOrdinaryUntrackedSourceNotScratch runs the real fmt-check
// target. Drift confined to directories cmd/go ignores (".scratch", "_x") and to
// the vendored third_party tree must not matter. Drift in an ordinary
// directory's file must fail the gate and name that file: an untracked new
// source is exactly the one a formatting gate must not miss.
func TestFmtCheckGatesOrdinaryUntrackedSourceNotScratch(t *testing.T) {
	fixture := t.TempDir()
	writeFixture(t, fixture, map[string]string{
		".scratch/bad.go":    unformattedGo,
		"_x/bad.go":          unformattedGo,
		"third_party/bad.go": unformattedGo,
		// The per-project work area (ADR-017 amendment): a worktree checkout and
		// scratch under .vp/ hold full copies of the source, and a gate must read
		// neither. The dot prefix is what keeps them out.
		".vp/wt/some-unit/pkg/bad.go": unformattedGo,
		".vp/tmp/some-unit/bad.go":    unformattedGo,
		"pkg/new.go":                  formattedGo,
	})

	code, out := runFixtureMake(t, fixture, "fmt-check")
	if code != 0 {
		t.Fatalf("fmt-check failed on drift that only lives in ignored directories (exit %d):\n%s", code, out)
	}

	writeFixture(t, fixture, map[string]string{"pkg/new.go": unformattedGo})
	code, out = runFixtureMake(t, fixture, "fmt-check")
	if code == 0 {
		t.Fatalf("fmt-check passed with an unformatted ordinary untracked pkg/new.go:\n%s", out)
	}
	if !strings.Contains(out, "pkg/new.go") {
		t.Errorf("the failure does not name pkg/new.go:\n%s", out)
	}
	for _, scratch := range []string{".scratch/bad.go", "_x/bad.go", "third_party/bad.go", ".vp/wt/some-unit/pkg/bad.go", ".vp/tmp/some-unit/bad.go"} {
		if strings.Contains(out, scratch) {
			t.Errorf("the gate reported %s, which it must never read:\n%s", scratch, out)
		}
	}
}

// TestFmtCheckFailsOnGofmtError: a gofmt error must fail the gate. The recipe
// used to test only gofmt's stdout, so a syntax error, a missing path or an
// empty file list all exited 0 (gofmt -l reads stdin when given no files).
func TestFmtCheckFailsOnGofmtError(t *testing.T) {
	t.Run("syntax error only", func(t *testing.T) {
		fixture := t.TempDir()
		writeFixture(t, fixture, map[string]string{"pkg/new.go": syntaxErrGo})
		code, out := runFixtureMake(t, fixture, "fmt-check")
		if code == 0 {
			t.Fatalf("fmt-check passed over a syntactically invalid file:\n%s", out)
		}
		if !strings.Contains(out, "pkg/new.go") {
			t.Errorf("the failure does not name pkg/new.go:\n%s", out)
		}
	})
	t.Run("missing path", func(t *testing.T) {
		fixture := t.TempDir()
		writeFixture(t, fixture, map[string]string{"pkg/new.go": formattedGo})
		code, out := runFixtureMake(t, fixture, "fmt-check", "GO_SOURCES=missing.go")
		if code == 0 {
			t.Fatalf("fmt-check passed over a missing path:\n%s", out)
		}
		if !strings.Contains(out, "missing.go") {
			t.Errorf("the failure does not name missing.go:\n%s", out)
		}
	})
	t.Run("empty source list", func(t *testing.T) {
		code, out := runFixtureMake(t, t.TempDir(), "fmt-check")
		if code == 0 {
			t.Fatalf("fmt-check passed with no Go sources at all:\n%s", out)
		}
		if !strings.Contains(out, "no Go sources") {
			t.Errorf("the failure does not say there were no Go sources:\n%s", out)
		}
	})
}

// TestFmtFailsOnGofmtError is the regression cover for `make fmt`, which
// already propagates gofmt's status: a missing path and an empty list must keep
// failing it.
func TestFmtFailsOnGofmtError(t *testing.T) {
	fixture := t.TempDir()
	writeFixture(t, fixture, map[string]string{"pkg/new.go": formattedGo})
	if code, out := runFixtureMake(t, fixture, "fmt", "GO_SOURCES=missing.go"); code == 0 {
		t.Errorf("fmt passed over a missing path:\n%s", out)
	}
	if code, out := runFixtureMake(t, t.TempDir(), "fmt"); code == 0 {
		t.Errorf("fmt passed with no Go sources at all:\n%s", out)
	}
}

// citationFixture builds a repo-shaped tree around a COPY of the real citation
// script: the script resolves its root from its own location, so running the
// repository's copy would never see the fixture.
func citationFixture(t *testing.T, extra map[string]string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(moduleRoot(t), "scripts", "check-architecture-citations.sh"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	files := map[string]string{
		"doc/ARCHITECTURE.md": "See `launch.go:2` and `.goreleaser.yml:1`.\n",
		"pkg/launch.go":       "one\ntwo\n",
		".goreleaser.yml":     "x\ny\n",
	}
	for k, v := range extra {
		files[k] = v
	}
	writeFixture(t, fixture, files)
	script := filepath.Join(fixture, "scripts", "check-architecture-citations.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, src, 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func runCitations(t *testing.T, script string) (int, string) {
	t.Helper()
	for _, tool := range []string{"bash", "awk"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	out, err := exec.Command("bash", script).CombinedOutput()
	return exitCode(t, err), string(out)
}

// TestCitationGateSkipsGoIgnoredDirs: a bare `launch.go:2` cite must resolve
// against the one real file even when ignored scratch directories (".scratch",
// "_old") hold copies, while an ordinary duplicate directory must still make it
// ambiguous. The root dotfile cite `.goreleaser.yml:1` must keep resolving.
func TestCitationGateSkipsGoIgnoredDirs(t *testing.T) {
	script := citationFixture(t, map[string]string{
		".scratch/pkg/launch.go": "one\ntwo\n",
		"_old/launch.go":         "one\ntwo\n",
		// A worktree checkout and scratch under the per-project .vp/ work area.
		".vp/wt/unit/pkg/launch.go": "one\ntwo\n",
		".vp/tmp/unit/launch.go":    "one\ntwo\n",
	})
	if code, out := runCitations(t, script); code != 0 {
		t.Fatalf("scratch copies made the cite fail (exit %d):\n%s", code, out)
	}

	script = citationFixture(t, map[string]string{
		".scratch/pkg/launch.go": "one\ntwo\n",
		"_old/launch.go":         "one\ntwo\n",
		"other/launch.go":        "one\ntwo\n",
	})
	code, out := runCitations(t, script)
	if code != 1 {
		t.Fatalf("an ordinary duplicate must make the cite ambiguous (exit 1), got %d:\n%s", code, out)
	}
	if !strings.Contains(out, "AMBIGUOUS") {
		t.Errorf("no AMBIGUOUS finding:\n%s", out)
	}
}
