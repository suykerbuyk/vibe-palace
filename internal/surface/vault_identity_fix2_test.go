// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package surface

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// B1' (code pass 2): codex's probe. A manifest that is not valid TOML holds a
// multiline string with a FAKE `id = "..."` line above the real top-level id. A
// line scan picks the fake and a write that "keeps" it replaces the real id.
// The ruling: a manifest that is not valid TOML is refused, never scanned, and
// the file is left byte-identical.
func TestWriteVaultManifest_NotTOMLNeverYieldsAFakeID(t *testing.T) {
	root := t.TempDir()
	fake, real := NewVaultID(), NewVaultID()
	text := "note = \"\"\"\nid = \"" + fake + "\"\n\"\"\"\nid = \"" + real + "\"\nname = \"personal\"\nauthored_only = = =\n"
	writeManifestText(t, root, text)

	for name, m := range map[string]VaultManifest{
		"a write that keeps the fake id":        {Format: 2, ID: fake, Name: "personal"},
		"a write that keeps the real id":        {Format: 2, ID: real, Name: "personal"},
		"a write that drops every id":           {Format: 2},
		"a write through WriteNewVaultManifest": {Format: 2, ID: fake, Name: "personal"},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			if name == "a write through WriteNewVaultManifest" {
				err = WriteNewVaultManifest(root, m)
			} else {
				err = WriteVaultManifest(root, m)
			}
			if !errors.Is(err, ErrManifestUninspectable) {
				t.Errorf("err = %v, want ErrManifestUninspectable", err)
			}
			if got := readManifestText(t, root); got != text {
				t.Errorf("the manifest is not byte-identical after the refusal:\n%q", got)
			}
		})
	}
	// The typed-malformed way out is untouched (valid TOML, bad authored_only).
	root2 := t.TempDir()
	writeManifestText(t, root2, "format = 2\nauthored_only = 5\n")
	if err := WriteVaultManifest(root2, VaultManifest{Format: 2}); err != nil {
		t.Errorf("a typed-malformed marker must stay overwritable: %v", err)
	}
}

// swapFor returns a seam that, on the named step, replaces dir (an existing
// directory under root) by a symlink to outside: the swap codex's probe made
// between CheckIdentityTargets and the write.
func swapFor(t *testing.T, root, outside, step, dir string) func(string) {
	t.Helper()
	return func(got string) {
		if got != step {
			return
		}
		full := filepath.Join(root, dir)
		if err := os.RemoveAll(full); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, full); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
}

// B2' (code pass 2): the target check is re-run immediately before EACH write and
// the written paths are verified afterwards, so a directory swapped for a symlink
// between the check and the write ends with nothing outside the vault and an
// error. (No openat or handle pinning: out of the recorded threat model.)
func TestStampThenIdentify_SwapBetweenCheckAndWriteLeavesNothingOutside(t *testing.T) {
	for _, tc := range []struct{ step, dir string }{
		{"stamp", "Audits"},
		{"manifest", ".vibe-palace"},
		{"manifest", "Audits"},
	} {
		t.Run(tc.step+"/"+tc.dir, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			if err := WriteFormat(root, RequiredDataFormat); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "Audits"), 0o755); err != nil {
				t.Fatal(err)
			}
			orig := beforeIdentityWrite
			t.Cleanup(func() { beforeIdentityWrite = orig })
			beforeIdentityWrite = swapFor(t, root, outside, tc.step, tc.dir)

			err := StampThenIdentify(root, MCPSurfaceVersion, NewVaultID(), "personal", "")
			if err == nil {
				t.Fatal("StampThenIdentify reported success after a path was swapped for a symlink")
			}
			entries, _ := os.ReadDir(outside)
			if len(entries) != 0 {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Errorf("files were left OUTSIDE the vault: %v", names)
			}
			// The floor is not raised by a refused run: the in-vault stamp, if one
			// was written before the swap, is rolled back.
			if tc.dir != "Audits" {
				if cerr := checkCompatibleAs(root, MCPSurfaceVersion-1); cerr != nil {
					t.Errorf("a refused backfill left a stamp that gates an older binary: %v", cerr)
				}
			}
		})
	}
}
