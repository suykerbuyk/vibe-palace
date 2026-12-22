// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testutil

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setTemp points every variable os.TempDir reads at dir.
func setTemp(t *testing.T, dir string) {
	t.Helper()
	for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(k, dir)
	}
}

// guardRun runs body under the guard as a fresh, un-nested package run whose
// temp base is a new directory, and returns the exit code, what the guard
// printed, and the base.
func guardRun(t *testing.T, body func() int) (int, string, string) {
	t.Helper()
	base := t.TempDir()
	setTemp(t, base)
	t.Setenv(tempRootMarker, "")
	var out bytes.Buffer
	oldOut, oldBackoff := guardOut, removeBackoff
	guardOut, removeBackoff = &out, 0
	defer func() { guardOut, removeBackoff = oldOut, oldBackoff }()
	return runInTempDir(body), out.String(), base
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names
}

func leave(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func TestTempGuardFailsAndNamesALeftover(t *testing.T) {
	code, out, base := guardRun(t, func() int { leave(t, os.TempDir(), "stray.md"); return 0 })
	if code == 0 || !strings.Contains(out, "stray.md") {
		t.Errorf("code=%d out=%q, want a failure naming stray.md", code, out)
	}
	if got := entries(t, base); len(got) != 0 {
		t.Errorf("base not empty: %v", got)
	}
}

func TestTempGuardPassesACleanRun(t *testing.T) {
	var root string
	code, out, base := guardRun(t, func() int { root = os.TempDir(); return 3 })
	if code != 3 || out != "" {
		t.Errorf("code=%d out=%q, want 3 and silence", code, out)
	}
	if got := entries(t, base); len(got) != 0 || root == base {
		t.Errorf("root=%q base=%q left=%v, want a removed child of base", root, base, got)
	}
}

func TestTempGuardFailsWhenTheRootCannotBeRemoved(t *testing.T) {
	var root string
	old := removeAllFn
	defer func() { removeAllFn = old }()
	removeAllFn = func(p string) error {
		if p == root {
			return errors.New("held open")
		}
		return os.RemoveAll(p)
	}
	code, out, _ := guardRun(t, func() int { root = os.TempDir(); return 0 })
	if code == 0 || !strings.Contains(out, root) || !strings.Contains(out, "held open") {
		t.Errorf("code=%d out=%q, want a failure naming %s", code, out, root)
	}
}

func TestTempGuardRemovesProcessTempDirs(t *testing.T) {
	var dir string
	code, out, base := guardRun(t, func() int {
		d, err := ProcessTempDir("proc-")
		if err != nil {
			t.Fatal(err)
		}
		dir = d
		ro := filepath.Join(d, "ro")
		if err := os.Mkdir(ro, 0o755); err != nil {
			t.Fatal(err)
		}
		leave(t, ro, "f")
		if err := os.Chmod(ro, 0o500); err != nil {
			t.Fatal(err)
		}
		return 0
	})
	if code != 0 || out != "" {
		t.Errorf("code=%d out=%q, want a ProcessTempDir not to count as a leak", code, out)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) || len(entries(t, base)) != 0 {
		t.Errorf("the process dir outlived the run: %v", err)
	}
}

func TestTempGuardNestedRunLeavesTheCheckToItsParent(t *testing.T) {
	for _, sub := range []string{".", "sub"} {
		t.Run(sub, func(t *testing.T) {
			marker := t.TempDir()
			tmp := filepath.Join(marker, sub)
			if err := os.MkdirAll(tmp, 0o755); err != nil {
				t.Fatal(err)
			}
			setTemp(t, tmp)
			t.Setenv(tempRootMarker, marker)
			var seen string
			code := runInTempDir(func() int { seen = os.TempDir(); leave(t, seen, "left"); return 0 })
			if code != 0 || seen != tmp {
				t.Errorf("code=%d TMPDIR=%q, want 0 and the inherited %q", code, seen, tmp)
			}
			if _, err := os.Stat(filepath.Join(tmp, "left")); err != nil {
				t.Errorf("a nested run removed what its parent must check: %v", err)
			}
		})
	}
}

func TestTempGuardParentSeesWhatANestedRunLeaks(t *testing.T) {
	code, out, _ := guardRun(t, func() int {
		return runInTempDir(func() int {
			moved, err := os.MkdirTemp("", "moved-")
			if err != nil {
				t.Fatal(err)
			}
			setTemp(t, moved)
			leave(t, os.TempDir(), "nested-leak")
			return 0
		})
	})
	if code == 0 || !strings.Contains(out, "moved-") {
		t.Errorf("code=%d out=%q, want the parent to fail on the nested leak", code, out)
	}
}

func TestTempGuardMarkerWithTMPDIROutsideItGetsItsOwnRoot(t *testing.T) {
	base, marker := t.TempDir(), t.TempDir()
	setTemp(t, base)
	t.Setenv(tempRootMarker, marker)
	var out bytes.Buffer
	old := guardOut
	guardOut = &out
	defer func() { guardOut = old }()
	var seen string
	code := runInTempDir(func() int { seen = os.TempDir(); leave(t, seen, "own-leak"); return 0 })
	if seen == base || !within(base, seen) {
		t.Errorf("TMPDIR = %q, want a root of its own under %q", seen, base)
	}
	if code == 0 || !strings.Contains(out.String(), "own-leak") {
		t.Errorf("code=%d out=%q, want the leak reported", code, out.String())
	}
}

func TestTempGuardKeepsTTempDirInsideTheRootWhenGOTMPDIRIsSet(t *testing.T) {
	outside := t.TempDir()
	t.Setenv("GOTMPDIR", outside)
	code, out, _ := guardRun(t, func() int {
		root := os.TempDir()
		t.Run("inner", func(t *testing.T) {
			if d := t.TempDir(); !within(root, d) {
				t.Errorf("t.TempDir() = %q, outside the package root %q", d, root)
			}
		})
		return 0
	})
	if code != 0 {
		t.Errorf("code=%d out=%q", code, out)
	}
	if got := os.Getenv("GOTMPDIR"); got != outside {
		t.Errorf("GOTMPDIR = %q after the run, want it restored", got)
	}
}

// keptTB drops cleanups, so a TempRoot fixture survives its test.
type keptTB struct{ testing.TB }

func (keptTB) Cleanup(func()) {}

// The record matters for a fixture that fell back outside the package root
// (/dev/shm, /var/tmp), which the listing cannot see.
func TestTempGuardFailsOnASurvivingTempRoot(t *testing.T) {
	var dir string
	code, out, base := guardRun(t, func() int {
		root := os.TempDir()
		dir = TempRoot(keptTB{t}, func(d string) bool { return !within(root, d) })
		return 0
	})
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(dir)) })
	if code == 0 || !strings.Contains(out, "outlived its test: "+filepath.Dir(dir)) {
		t.Errorf("code=%d out=%q, want the surviving fixture %s reported", code, out, dir)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) || len(entries(t, base)) != 0 {
		t.Errorf("the survivor was not removed: %v", err)
	}
}

func TestTempRootRemovesARenamedSibling(t *testing.T) {
	var away string
	t.Run("inner", func(t *testing.T) {
		dir := TempRoot(t, func(string) bool { return true })
		away = dir + ".away"
		if err := os.Rename(dir, away); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := os.Stat(away); !os.IsNotExist(err) {
		t.Errorf("a renamed fixture outlived its test: %v", err)
	}
}
