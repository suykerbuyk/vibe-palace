// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package surface

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// B1 (code review), as ruled in code pass 2: a manifest that is not valid TOML is
// REFUSED, even when it shows an id. The earlier fallback scanned its lines for
// an id and let a write that kept it through; codex showed that choosing an
// "id" out of arbitrary text can pick the wrong one (see fix2). The repair is by
// hand, then retry.
func TestWriteVaultManifest_SyntaxMalformedManifestIsRefusedEvenWithAnID(t *testing.T) {
	root := t.TempDir()
	id := NewVaultID()
	text := "format = = =\nid = \"" + id + "\"\nname = \"personal\"\n"
	writeManifestText(t, root, text)

	for name, m := range map[string]VaultManifest{
		"a fresh manifest that drops the id":   {Format: 2},
		"a write that keeps the visible id":    {Format: 2, ID: id, Name: "personal"},
		"a write that replaces the visible id": {Format: 2, ID: NewVaultID(), Name: "personal"},
	} {
		t.Run(name, func(t *testing.T) {
			err := WriteVaultManifest(root, m)
			if !errors.Is(err, ErrManifestUninspectable) {
				t.Errorf("err = %v, want ErrManifestUninspectable", err)
			}
			if got := readManifestText(t, root); got != text {
				t.Errorf("the malformed manifest changed:\n%q", got)
			}
		})
	}
}

// B1: a manifest that is not TOML and shows no id cannot be proved id-free, so
// it is refused, with a message that says how to repair it.
func TestWriteVaultManifest_UninspectableManifestIsRefused(t *testing.T) {
	root := t.TempDir()
	text := "format = = =\n"
	writeManifestText(t, root, text)
	err := WriteVaultManifest(root, VaultManifest{Format: 2})
	if err == nil || !errors.Is(err, ErrManifestUninspectable) {
		t.Fatalf("err = %v, want ErrManifestUninspectable", err)
	}
	if got := readManifestText(t, root); got != text {
		t.Errorf("the manifest changed: %q", got)
	}
	// A manifest that is merely absent is not uninspectable.
	if err := WriteVaultManifest(t.TempDir(), VaultManifest{Format: 2}); err != nil {
		t.Errorf("an absent manifest: %v", err)
	}
}

// F4 (code review): the central writer protects the name like the id. An
// ordinary write may not drop or change an existing name.
func TestWriteVaultManifest_ProtectsTheName(t *testing.T) {
	root := t.TempDir()
	id := NewVaultID()
	if err := WriteVaultManifest(root, VaultManifest{Format: 2, ID: id, Name: "personal"}); err != nil {
		t.Fatal(err)
	}
	before := readManifestText(t, root)
	for _, bad := range []VaultManifest{
		{Format: 2, ID: id},                  // drops the name
		{Format: 2, ID: id, Name: "quantum"}, // changes it
	} {
		if err := WriteVaultManifest(root, bad); !errors.Is(err, ErrManifestNameImmutable) {
			t.Errorf("write %+v: err = %v, want ErrManifestNameImmutable", bad, err)
		}
	}
	if readManifestText(t, root) != before {
		t.Error("a refused write changed the manifest")
	}
	if err := WriteVaultManifest(root, VaultManifest{Format: 2, ID: id, Name: "personal", AuthoredOnly: "2026-11-29"}); err != nil {
		t.Errorf("rewriting the same name: %v", err)
	}
	// A manifest with no name yet may be given one (the backfill's case).
	root2 := t.TempDir()
	if err := WriteVaultManifest(root2, VaultManifest{Format: 2}); err != nil {
		t.Fatal(err)
	}
	if err := WriteVaultManifest(root2, VaultManifest{Format: 2, Name: "personal"}); err != nil {
		t.Errorf("giving an unnamed manifest a name: %v", err)
	}
}

// B2 (code review), the surface half: a symlinked Audits or .vibe-palace makes
// the identity targets unsafe, and StampThenIdentify writes NOTHING, inside or
// outside the vault.
func TestStampThenIdentify_RefusesASymlinkedTarget(t *testing.T) {
	for _, dir := range []string{"Audits", ".vibe-palace"} {
		t.Run(dir, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			if dir == ".vibe-palace" {
				// The manifest lives behind the symlink.
				if err := os.WriteFile(filepath.Join(outside, "vault.toml"), []byte("format = 2\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(outside, filepath.Join(root, dir)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if err := CheckIdentityTargets(root); err == nil {
				t.Errorf("CheckIdentityTargets admitted a symlinked %s", dir)
			}
			err := StampThenIdentify(root, MCPSurfaceVersion, NewVaultID(), "personal", "")
			if err == nil {
				t.Fatalf("StampThenIdentify wrote through a symlinked %s", dir)
			}
			entries, _ := os.ReadDir(outside)
			for _, e := range entries {
				if e.Name() == ".surface" {
					t.Errorf("a stamp was written OUTSIDE the vault, through the symlinked %s", dir)
				}
			}
			if dir == ".vibe-palace" {
				if b, _ := os.ReadFile(filepath.Join(outside, "vault.toml")); string(b) != "format = 2\n" {
					t.Errorf("the manifest behind the symlink changed: %q", b)
				}
			}
		})
	}
}
