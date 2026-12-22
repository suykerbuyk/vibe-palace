// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoGitAncestor(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	before := NoGitAncestor(deep)
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if NoGitAncestor(deep) {
		t.Fatal("an ancestor holds .git but NoGitAncestor said none")
	}
	// A linked worktree's .git is a file, and counts too.
	if err := os.Remove(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if NoGitAncestor(deep) {
		t.Fatal("a .git file above was not seen")
	}
	_ = before
}

func TestTempRootHonoursTheRequirementAndCleansUp(t *testing.T) {
	var dir string
	t.Run("inner", func(t *testing.T) {
		dir = TempRoot(t, func(d string) bool { return len(d) <= 60 })
		if len(dir) > 60 {
			t.Fatalf("%q exceeds the requirement", dir)
		}
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			t.Fatalf("root missing: %v", err)
		}
		if !strings.HasPrefix(filepath.Base(dir), "vp") {
			t.Errorf("unexpected name %q", dir)
		}
	})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the root outlived its test: %v", err)
	}
}

func TestUsePackageTempDirMovesAGitTmpdirAndRestoresIt(t *testing.T) {
	outer := t.TempDir()
	if err := os.Mkdir(filepath.Join(outer, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(outer, "tmp")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", inside)
	t.Setenv(tempRootMarker, "")
	restore, err := usePackageTempDir()
	if err != nil {
		t.Fatal(err)
	}
	moved := os.TempDir()
	if moved == inside || !NoGitAncestor(moved) {
		t.Fatalf("TMPDIR %q is still inside a git tree", moved)
	}
	restore()
	if got := os.Getenv("TMPDIR"); got != inside {
		t.Errorf("TMPDIR = %q after restore, want %q", got, inside)
	}
	if _, err := os.Stat(moved); !os.IsNotExist(err) {
		t.Errorf("the git-free root outlived the run: %v", err)
	}
}

func TestUsePackageTempDirMakesAChildOfAGitFreeTmpdir(t *testing.T) {
	base := t.TempDir()
	if !NoGitAncestor(base) {
		t.Skip("this run's TMPDIR is itself inside a git tree")
	}
	setTemp(t, base)
	t.Setenv(tempRootMarker, "")
	restore, err := usePackageTempDir()
	if err != nil {
		t.Fatal(err)
	}
	root := os.TempDir()
	if filepath.Dir(root) != base || !strings.HasPrefix(filepath.Base(root), "vpt-") {
		t.Errorf("TMPDIR = %q, want a vpt- child of %q", root, base)
	}
	restore()
	if got := os.Getenv("TMPDIR"); got != base {
		t.Errorf("TMPDIR = %q after restore, want %q", got, base)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("the package root outlived the run: %v", err)
	}
}
