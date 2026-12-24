// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

// --vault takes a registered label. The danger on both sides: a rehearsal
// directory that selects the registered vault, or the reverse.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
)

// labelHost registers the default vault as a and a second git vault as b.
func labelHost(t *testing.T) (a, b string) {
	t.Helper()
	a, b = vrrPair(t)
	vrrRegistry(t, a, "\n[vaults.b]\npath = \""+b+"\"\nid = \""+vrrOtherID+"\"\n")
	vrrIdentify(t, b, vrrOtherID)
	gitInitVault(t, b)
	gitCommitAll(t, b)
	return a, b
}

// selected resolves --vault value as a writing command does (readOnly false).
func selected(t *testing.T, value string, readOnly bool) (root, source, msg string) {
	t.Helper()
	root, source, err := resolveVaultRootFlag(vaultFlagValues(t, "--vault", value), readOnly, nil)
	if err != nil {
		msg = err.Error()
	}
	return root, source, msg
}

func TestSelectVault(t *testing.T) {
	_, b := labelHost(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	want := func(value, root, source string) {
		t.Helper()
		if r, s, msg := selected(t, value, false); r != root || s != source || msg != "" {
			t.Errorf("--vault %s = (%q, %q, %q), want (%q, %q)", value, r, s, msg, root, source)
		}
	}
	refused := func(value string, parts ...string) {
		t.Helper()
		r, _, msg := selected(t, value, false)
		for _, p := range parts {
			if r != "" || !strings.Contains(msg, p) {
				t.Errorf("--vault %s = (%q, %q), want a refusal saying %q", value, r, msg, p)
			}
		}
	}
	want("b", b, "flag:--vault#label:b")
	refused("nosuch", "neither a registered label nor a directory", "(registered labels: a, b)")

	// A rehearsal directory whose name is no label is a path, as before.
	if err := os.Mkdir("copy", 0o755); err != nil {
		t.Fatal(err)
	}
	want("copy", filepath.Join(cwd, "copy"), "flag:--vault")

	// A directory with a label's name: neither is picked.
	if err := os.Mkdir("b", 0o755); err != nil {
		t.Fatal(err)
	}
	refused("b", "both a registered label", "--vault "+b+" for", "--vault ./b for")
	want("./b", filepath.Join(cwd, "b"), "flag:--vault")
	want("b/", filepath.Join(cwd, "b"), "flag:--vault")

	// The same tree under that name is not ambiguous; a dangling link is refused.
	if err := os.Remove("b"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, "b"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	want("b", b, "flag:--vault#label:b")
	if err := os.Remove("b"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(cwd, "gone"), "b"); err != nil {
		t.Fatal(err)
	}
	refused("b", "cannot be followed")
}

func TestSelectVaultByLabelChecksTheRegistry(t *testing.T) {
	config := func() string { return filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "vibe-palace", "config.toml") }
	for name, tc := range map[string]struct {
		change func(t *testing.T, a, b string)
		want   string
	}{
		"swapped id": {func(t *testing.T, a, b string) { vrrIdentify(t, b, vrrID) }, "now holds a different vault"},
		"no manifest": {func(t *testing.T, a, b string) {
			if err := os.RemoveAll(filepath.Join(b, ".vibe-palace")); err != nil {
				t.Fatal(err)
			}
		}, "carries no id now"},
		"invalid registry": {func(t *testing.T, a, b string) {
			vrrRegistry(t, a, "\n[vaults.b]\npath = \""+b+"\"\ndefault = true\n")
		}, "the registry is invalid"},
		"unparseable registry": {func(t *testing.T, a, b string) { vrrWrite(t, config(), "[vaults.b]\npath = 1\n") }, "cannot say whether"},
		"no registry":          {func(t *testing.T, a, b string) { vrrWrite(t, config(), "vault_path = \""+a+"\"\n") }, "has no [vaults] registry"},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := labelHost(t)
			tc.change(t, a, b)
			// Reads too: a label says which vault it means.
			if root, _, msg := selected(t, "b", true); root != "" || !strings.Contains(msg, tc.want) {
				t.Errorf("read of label b = (%q, %q), want %q", root, msg, tc.want)
			}
		})
	}
	t.Run("an entry with no cached id is accepted", func(t *testing.T) {
		a, b := labelHost(t)
		vrrRegistry(t, a, "\n[vaults.b]\npath = \""+b+"\"\n")
		if root, _, msg := selected(t, "b", false); root != b {
			t.Errorf("(%q, %q), want %q", root, msg, b)
		}
	})
}

func TestVaultFlagMirrorLabelIsReadOnly(t *testing.T) {
	_, m := mirrorHost(t)
	if root, _, msg := selected(t, "m", true); root != m {
		t.Errorf("read: (%q, %q), want the mirror %s", root, msg, m)
	}
	if root, _, msg := selected(t, "m", false); root != "" || !strings.Contains(msg, mirrorMsg) {
		t.Errorf("write: (%q, %q), want the mirror refusal", root, msg)
	}
}

// One row for each place that resolves or compares the flag's source.
func TestVaultFlagLabelPrintsPathAndLabel(t *testing.T) {
	_, b := labelHost(t)
	for _, argv := range [][]string{
		{"vault", "commit", "--paths", "Projects/onlyb/iterations.md", "--message", "m"},
		{"vault", "status"}, {"vault", "id"}, {"vault", "gc"},
		{"migrate", "task-status"}, {"archive", "dedupe", "--all-projects"},
	} {
		argv = append(argv, "--vault", "b")
		_, _, errOut := dispatchVPCaptured(t, argv...)
		if !strings.Contains(errOut, "vault_path = "+b+"\n") || !strings.Contains(errOut, "vault_path source = flag:--vault#label:b\n") {
			t.Errorf("vp %v did not print the path and the label:\n%s", argv, errOut)
		}
		if strings.Contains(errOut, "from the working directory") {
			t.Errorf("vp %v claims the working directory chose it:\n%s", argv, errOut)
		}
	}
}

// A label gets the guards a --vault path gets: its own repository, and the
// surface of the vault it names.
func TestVaultFlagLabelGetsThePathGuards(t *testing.T) {
	a, b := labelHost(t)
	rename := []string{"vault", "rename", "onlyb", "other", "--vault", "b"}
	vrrWrite(t, filepath.Join(b, "Projects", "onlyb", ".surface"), "surface = 9999\n")
	if code, _, errOut := dispatchVPCaptured(t, rename...); code != cli.ExitSystem || !strings.Contains(errOut, "9999") {
		t.Errorf("newer surface: exit %d\n%s", code, errOut)
	}
	// Nested in another repository: only the flag's guard says it this way.
	outer := t.TempDir()
	c := vrrVault(t, filepath.Join(outer, "c"))
	gitInitVault(t, outer)
	vrrRegistry(t, a, "\n[vaults.c]\npath = \""+c+"\"\n")
	for _, argv := range [][]string{rename[:4], {"vault", "status"}, {"vault", "gc"}} {
		argv = append(argv[:len(argv):len(argv)], "--vault", "c")
		if code, _, errOut := dispatchVPCaptured(t, argv...); code == cli.ExitOK || !strings.Contains(errOut, "not the top level of its own") {
			t.Errorf("vp %v: exit %d\n%s", argv, code, errOut)
		}
	}
}

// Both directions of the ambiguity, through a writing command: nothing is
// written in the registered vault or in the directory of that name.
func TestVaultFlagAmbiguousLabelWritesNothing(t *testing.T) {
	_, b := labelHost(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	gitRun(t, cwd, "clone", "-q", b, "b")
	rehearsal := filepath.Join(cwd, "b")
	for _, dir := range []string{b, rehearsal} {
		vrrWrite(t, filepath.Join(dir, "Projects", "onlyb", "iterations.md"), "changed\n")
	}
	beforeB, beforeCopy := vrrTree(t, b), vrrTree(t, rehearsal)
	code, _, errOut := dispatchVPCaptured(t, "vault", "tidy", "--no-push", "--vault", "b")
	if code == cli.ExitOK || !strings.Contains(errOut, "both a registered label") {
		t.Errorf("exit %d\n%s", code, errOut)
	}
	vrrSame(t, "the registered vault", b, beforeB)
	vrrSame(t, "the directory", rehearsal, beforeCopy)
}
