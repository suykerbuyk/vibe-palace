// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("no caller")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// nonTestGoFiles maps every non-test .go file under the repo (relative path) to its text.
func nonTestGoFiles(t *testing.T) map[string]string {
	t.Helper()
	return nonTestGoFilesUnder(t, repoRoot(t))
}

// nonTestGoFilesUnder is nonTestGoFiles over an explicit root, so a fixture tree
// can drive it. Directories are pruned by cmd/go's own rule (testutil.GoIgnoredDir),
// not a hand-list: code under a "." or "_" dir or testdata can never be compiled
// into vp, and the hand-list read an operator scratch copy of the whole tree
// (.chair-scratch) and reported its copies of the label floor as second homes.
// An untracked ORDINARY directory is still read. The root itself is never pruned.
func nonTestGoFilesUnder(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && testutil.GoIgnoredDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// ADR-018 Decision 12: the label floor release is spelled in ONE place. The constant
// lives in label_floor.go; the only other file that names it is the preflight that
// reads it. A second spelling would be a second floor.
func TestLabelFloorReleaseHasOneHome(t *testing.T) {
	allowed := map[string]bool{
		"internal/storage/label_floor.go": true, // the declaration
		"cmd/vp/label_floor.go":           true, // the preflight's one reader
	}
	for rel, text := range nonTestGoFiles(t) {
		if strings.Contains(text, "LabelFloorRelease") && !allowed[rel] {
			t.Errorf("%s names LabelFloorRelease; the floor is declared in label_floor.go and read only by the preflight", rel)
		}
	}
}

// ADR-018 Decisions 12 and 13: the label migrations are operator commands. They
// never run from a hook, from the MCP server or from anything that captures a session.
// A hook that converted a binding would change which vault later writes land in, on
// no one's say. The two storage functions are called only from the two commands.
func TestLabelMigrationsAreNeverReachableFromAHookOrMCP(t *testing.T) {
	forbidden := []string{"ConvertBindings(", "RevertLabels(", "labelFloorPreflight("}
	re := func(f string) *regexp.Regexp { return regexp.MustCompile(`\b` + regexp.QuoteMeta(f)) }
	callers := map[string]bool{
		"cmd/vp/cmd_config_convert_bindings.go":   true,
		"cmd/vp/cmd_config_revert_labels.go":      true,
		"cmd/vp/cmd_config_bind.go":               true, // calls the preflight for a label --vault
		"cmd/vp/label_floor.go":                   true, // declares it
		"internal/storage/project_bind_labels.go": true, // declares the two functions
	}
	for rel, text := range nonTestGoFiles(t) {
		for _, f := range forbidden {
			if !re(f).MatchString(text) || callers[rel] {
				continue
			}
			t.Errorf("%s calls %s; only the config commands may (never a hook, never MCP)", rel, strings.TrimSuffix(f, "("))
		}
	}
	// And the hook side explicitly names none of them, so a future caller list edit here
	// cannot quietly widen it.
	for rel, text := range nonTestGoFiles(t) {
		hookSide := strings.HasPrefix(rel, "internal/hook/") || strings.HasPrefix(rel, "internal/codexhook/") ||
			strings.HasPrefix(rel, "internal/mcp/") || strings.HasPrefix(rel, "internal/tools/") ||
			strings.HasPrefix(rel, "cmd/vp/cmd_hook") || strings.HasPrefix(rel, "cmd/vp/cmd_codex_hook")
		if !hookSide {
			continue
		}
		for _, f := range forbidden {
			if re(f).MatchString(text) {
				t.Errorf("%s (hook/MCP side) calls %s", rel, f)
			}
		}
	}
}

// TestNonTestGoFilesSkipsGoIgnoredDirs pins the walk's prune: ignored scratch
// copies of the source (".scratch", "_old", testdata) are not read, an ordinary
// untracked directory is, and _test.go files are never returned.
func TestNonTestGoFilesSkipsGoIgnoredDirs(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		".scratch/cmd/vp/label_floor.go",
		"_old/x.go",
		"internal/newpkg/x.go",
		"internal/newpkg/x_test.go",
		"internal/testdata/y.go",
	} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := nonTestGoFilesUnder(t, root)
	if len(got) != 1 {
		var names []string
		for k := range got {
			names = append(names, k)
		}
		t.Fatalf("want only internal/newpkg/x.go, got %v", names)
	}
	if _, ok := got["internal/newpkg/x.go"]; !ok {
		t.Errorf("the untracked ordinary directory's file was not read: %v", got)
	}
}
