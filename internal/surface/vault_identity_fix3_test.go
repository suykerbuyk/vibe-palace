// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package surface

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// Operator ruling on B2' (ownership-tracked cleanup), codex's two pass-3 probes.
// After a detected escape the cleanup may remove only a file THIS run created,
// must restore a file this run REPLACED to its exact prior bytes, and must touch
// nothing this run did not change. Each case ends in an error.

func readFileOrEmpty(t *testing.T, path string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

// Probe 1: the swapped Audits points at an outside directory that already holds a
// CURRENT .surface. WriteStamp is then a no-op (nothing is written), so the file
// is not this run's and must survive byte-identical.
func TestStampThenIdentify_EscapeLeavesAPreExistingCurrentStampAlone(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := WriteFormat(root, RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "Audits"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteStamp(outside, MCPSurfaceVersion, ""); err != nil { // a current stamp, already there
		t.Fatal(err)
	}
	before, _ := readFileOrEmpty(t, filepath.Join(outside, stampFilename))
	infoBefore, _ := os.Stat(filepath.Join(outside, stampFilename))

	orig := beforeIdentityWrite
	t.Cleanup(func() { beforeIdentityWrite = orig })
	beforeIdentityWrite = swapFor(t, root, outside, "stamp", "Audits")

	if err := StampThenIdentify(root, MCPSurfaceVersion, NewVaultID(), "personal", ""); err == nil {
		t.Fatal("StampThenIdentify reported success after Audits was swapped for a symlink")
	}
	after, ok := readFileOrEmpty(t, filepath.Join(outside, stampFilename))
	if !ok || after != before {
		t.Errorf("the pre-existing outside .surface was changed or deleted:\n before %q\n after  %q (present %v)", before, after, ok)
	}
	if infoAfter, err := os.Stat(filepath.Join(outside, stampFilename)); err != nil || !os.SameFile(infoBefore, infoAfter) {
		t.Errorf("the pre-existing outside .surface is no longer the same file (%v)", err)
	}
}

// Probe 2: the swapped .vibe-palace points at an outside directory that already
// holds a valid vault.toml. The manifest write REPLACES it, so the cleanup must
// restore it to its exact prior bytes, and the run still ends in an error.
func TestStampThenIdentify_EscapeRestoresAReplacedManifest(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := WriteFormat(root, RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	// Valid, with no id and no name, so the identity guards let the write through
	// and it REPLACES the file (a foreign id or name would stop the write first).
	foreign := "format = 1\nauthored_only = \"2026-01-01\"\n"
	if err := os.WriteFile(filepath.Join(outside, vaultManifestFile), []byte(foreign), 0o640); err != nil {
		t.Fatal(err)
	}

	orig := beforeIdentityWrite
	t.Cleanup(func() { beforeIdentityWrite = orig })
	beforeIdentityWrite = swapFor(t, root, outside, "manifest", ".vibe-palace")

	if err := StampThenIdentify(root, MCPSurfaceVersion, NewVaultID(), "personal", ""); err == nil {
		t.Fatal("StampThenIdentify reported success after .vibe-palace was swapped for a symlink")
	}
	got, ok := readFileOrEmpty(t, filepath.Join(outside, vaultManifestFile))
	if !ok || got != foreign {
		t.Errorf("the pre-existing outside vault.toml was not restored byte-identical:\n want %q\n got  %q (present %v)", foreign, got, ok)
	}
	if info, err := os.Stat(filepath.Join(outside, vaultManifestFile)); err == nil && info.Mode().Perm() != 0o640 {
		t.Errorf("the restored file's mode is %v, want 0640", info.Mode().Perm())
	}
}

// A pre-existing LOWER stamp that this run replaces is restored to its exact
// prior bytes, not deleted.
func TestStampThenIdentify_EscapeRestoresAReplacedLowerStamp(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := WriteFormat(root, RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "Audits"), 0o755); err != nil {
		t.Fatal(err)
	}
	lower := "surface = " + strconv.Itoa(MCPSurfaceVersion-3) + "\n"
	if err := os.WriteFile(filepath.Join(outside, stampFilename), []byte(lower), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := beforeIdentityWrite
	t.Cleanup(func() { beforeIdentityWrite = orig })
	beforeIdentityWrite = swapFor(t, root, outside, "stamp", "Audits")

	if err := StampThenIdentify(root, MCPSurfaceVersion, NewVaultID(), "personal", ""); err == nil {
		t.Fatal("StampThenIdentify reported success after Audits was swapped for a symlink")
	}
	if got, ok := readFileOrEmpty(t, filepath.Join(outside, stampFilename)); !ok || got != lower {
		t.Errorf("the replaced outside stamp was not restored byte-identical: got %q (present %v), want %q", got, ok, lower)
	}
}
