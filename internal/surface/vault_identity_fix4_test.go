// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package surface

import (
	"os"
	"path/filepath"
	"testing"
)

// Codex pass 4: after a swap, the outside target was a SYMLINK. The write must be
// refused BEFORE the atomic rename replaces it.
func TestStampThenIdentify_RefusesASymlinkedTargetBeforeWriting(t *testing.T) {
	for _, tc := range []struct{ step, dir, file, content string }{
		{"manifest", ".vibe-palace", "vault.toml", "format = 1\nauthored_only = \"2026-01-01\"\n"},
		{"stamp", "Audits", stampFilename, "surface = 1\n"},
	} {
		t.Run(tc.step, func(t *testing.T) {
			root, outside, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
			if err := WriteFormat(root, RequiredDataFormat); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "Audits"), 0o755); err != nil {
				t.Fatal(err)
			}
			real := filepath.Join(elsewhere, "target")
			if err := os.WriteFile(real, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(outside, tc.file)
			if err := os.Symlink(real, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			orig := beforeIdentityWrite
			t.Cleanup(func() { beforeIdentityWrite = orig })
			beforeIdentityWrite = swapFor(t, root, outside, tc.step, tc.dir)

			if err := StampThenIdentify(root, MCPSurfaceVersion, NewVaultID(), "personal", ""); err == nil {
				t.Fatal("StampThenIdentify reported success over a symlinked target")
			}
			if dest, err := os.Readlink(link); err != nil || dest != real {
				t.Errorf("the outside symlink was replaced (dest %q, err %v)", dest, err)
			}
			if got, _ := os.ReadFile(real); string(got) != tc.content {
				t.Errorf("the symlink's target changed: %q", got)
			}
			ents, _ := os.ReadDir(outside)
			if len(ents) != 1 {
				t.Errorf("extra files appeared outside the vault: %v", ents)
			}
		})
	}
}
