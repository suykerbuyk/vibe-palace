// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package surface

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// ADR-018 Decisions 1 and 2: the vault identity in vault.toml, and the backfill
// core that stamps the surface BEFORE it writes the id.

func readManifestText(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, vaultManifestDir, vaultManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A manifest with no identity and no extra keys encodes to exactly the bytes vp
// has always written: the byte stability every vault that has no id yet, and
// FormatManifestBytes, depend on.
func TestManifestBytes_UnchangedWithoutIdentity(t *testing.T) {
	got, err := ManifestBytes(VaultManifest{Format: 2})
	if err != nil || string(got) != "format = 2\n" {
		t.Fatalf("ManifestBytes(format 2) = %q, %v; want %q", got, err, "format = 2\n")
	}
	got, err = ManifestBytes(VaultManifest{Format: 2, AuthoredOnly: "2026-10-02"})
	if err != nil || string(got) != "format = 2\nauthored_only = \"2026-10-02\"\n" {
		t.Fatalf("ManifestBytes(with marker) = %q, %v", got, err)
	}
	id := NewVaultID()
	got, err = ManifestBytes(VaultManifest{Format: 2, AuthoredOnly: "2026-10-02", ID: id, Name: "personal"})
	want := "format = 2\nauthored_only = \"2026-10-02\"\nid = \"" + id + "\"\nname = \"personal\"\n"
	if err != nil || string(got) != want {
		t.Fatalf("ManifestBytes(with identity) = %q, %v; want %q", got, err, want)
	}
}

// A key this binary does not model survives a read-modify-write, so the next
// additive field cannot be erased by this binary's successors.
func TestManifest_UnknownKeysRoundTrip(t *testing.T) {
	root := t.TempDir()
	writeManifestText(t, root, "format = 1\nfuture_flag = true\nfuture_text = \"kept\"\n\n[future_table]\nrank = 7\n")

	if err := WriteFormat(root, 2); err != nil { // read-modify-write through the struct
		t.Fatalf("WriteFormat: %v", err)
	}
	m, err := ReadVaultManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	if m.Format != 2 {
		t.Fatalf("format = %d, want 2", m.Format)
	}
	if m.Extra["future_flag"] != true || m.Extra["future_text"] != "kept" {
		t.Errorf("unknown scalar keys lost: %+v", m.Extra)
	}
	tbl, ok := m.Extra["future_table"].(map[string]any)
	if !ok || tbl["rank"] != int64(7) {
		t.Errorf("unknown table lost: %+v", m.Extra)
	}
	// And they stay out of the modelled fields.
	if m.ID != "" || m.Name != "" {
		t.Errorf("identity invented from unknown keys: %+v", m)
	}
}

// An id-bearing manifest survives every manifest writer in this package: the
// format bump (WriteFormat) and the marker read-modify-write that the authored-
// only migration performs. (initBornMigrated is covered in package storage.)
func TestIdentitySurvivesEveryWriter(t *testing.T) {
	root := t.TempDir()
	id := NewVaultID()
	if err := WriteVaultManifest(root, VaultManifest{Format: 1, ID: id, Name: "personal"}); err != nil {
		t.Fatal(err)
	}
	if err := WriteFormat(root, RequiredDataFormat); err != nil {
		t.Fatalf("WriteFormat: %v", err)
	}
	// What authored_only_migration.go does: read, set the marker, write back.
	m, err := ReadVaultManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	m.AuthoredOnly = "2026-11-29"
	if err := WriteVaultManifest(root, m); err != nil {
		t.Fatalf("marker write: %v", err)
	}
	got, err := ReadVaultManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != id || got.Name != "personal" || got.Format != RequiredDataFormat || got.AuthoredOnly != "2026-11-29" {
		t.Errorf("identity or fields lost across the writers: %+v", got)
	}
}

// The id is immutable: a write that would change it is refused, and the file is
// left as it was.
func TestWriteVaultManifest_RefusesToChangeTheID(t *testing.T) {
	root := t.TempDir()
	id := NewVaultID()
	if err := WriteVaultManifest(root, VaultManifest{Format: 2, ID: id, Name: "personal"}); err != nil {
		t.Fatal(err)
	}
	before := readManifestText(t, root)

	for _, bad := range []VaultManifest{
		{Format: 2, ID: NewVaultID(), Name: "personal"},
		{Format: 2, Name: "personal"}, // a fresh struct that drops the id
	} {
		err := WriteVaultManifest(root, bad)
		if !errors.Is(err, ErrManifestIDImmutable) {
			t.Errorf("write %+v: err = %v, want ErrManifestIDImmutable", bad, err)
		}
	}
	if readManifestText(t, root) != before {
		t.Error("a refused write changed the manifest")
	}
	// The same id is fine.
	if err := WriteVaultManifest(root, VaultManifest{Format: 2, ID: id, Name: "personal"}); err != nil {
		t.Errorf("rewriting the same id: %v", err)
	}
}

// Overwriting a manifest whose authored_only is malformed is the supported way
// out of it; the immutability guard must not block that, and must still protect
// an id that sits beside the malformed marker.
func TestWriteVaultManifest_GuardToleratesAMalformedMarker(t *testing.T) {
	root := t.TempDir()
	writeManifestText(t, root, "format = 2\nauthored_only = 5\n")
	if err := WriteVaultManifest(root, VaultManifest{Format: 2}); err != nil {
		t.Fatalf("a malformed marker must be overwritable: %v", err)
	}

	id := NewVaultID()
	writeManifestText(t, root, "format = 2\nauthored_only = 5\nid = \""+id+"\"\n")
	if err := WriteVaultManifest(root, VaultManifest{Format: 2}); !errors.Is(err, ErrManifestIDImmutable) {
		t.Errorf("an id beside a malformed marker was overwritten: err = %v", err)
	}
}

func TestVaultIDAndNameValidation(t *testing.T) {
	v4 := NewVaultID()
	if err := ValidateVaultID(v4); err != nil {
		t.Errorf("a fresh id is invalid: %v", err)
	}
	v1, _ := uuid.NewUUID()
	v7, _ := uuid.NewV7()
	for _, bad := range []string{"", "not-a-uuid", v1.String(), v7.String(), strings.ToUpper(v4), "{" + v4 + "}"} {
		if err := ValidateVaultID(bad); err == nil {
			t.Errorf("ValidateVaultID(%q) accepted", bad)
		}
	}
	for _, ok := range []string{"personal", "quantum", "a", "vault-2"} {
		if err := ValidateVaultName(ok); err != nil {
			t.Errorf("ValidateVaultName(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Personal", "a_b", "a/b", "-a", "a--b", strings.Repeat("a", 65)} {
		if err := ValidateVaultName(bad); err == nil {
			t.Errorf("ValidateVaultName(%q) accepted", bad)
		}
	}
	for dir, want := range map[string]string{
		"/home/u/vibe-palace-vault": "vibe-palace-vault",
		"/home/u/My Vault_2":        "my-vault-2",
		"/home/u/---":               "vault",
		"/home/u/Quantum.Vault":     "quantum-vault",
	} {
		if got := DefaultVaultName(dir); got != want {
			t.Errorf("DefaultVaultName(%q) = %q, want %q", dir, got, want)
		}
		if err := ValidateVaultName(DefaultVaultName(dir)); err != nil {
			t.Errorf("DefaultVaultName(%q) is not a valid name: %v", dir, err)
		}
	}
}

func TestEnsureVaultIdentity_MintsOnceAndKeepsWhatExists(t *testing.T) {
	root := t.TempDir()
	if err := WriteFormat(root, RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	m, err := EnsureVaultIdentity(root, "personal")
	if err != nil {
		t.Fatal(err)
	}
	if ValidateVaultID(m.ID) != nil || m.Name != "personal" || m.Format != RequiredDataFormat {
		t.Fatalf("minted %+v", m)
	}
	again, err := EnsureVaultIdentity(root, "other")
	if err != nil || again.ID != m.ID || again.Name != "personal" {
		t.Errorf("a second call changed the identity: %+v, %v", again, err)
	}
	if _, err := EnsureVaultIdentity(t.TempDir(), "Bad Name"); err == nil {
		t.Error("an invalid name was accepted")
	}
}

// --- StampThenIdentify: the stamp is written BEFORE the id ---

// The id is written only after the stamp: with the manifest write failing, the
// stamp is already there and the manifest has no id. That intermediate state
// refuses an older checker (so no older manifest writer can run), and a retry
// completes it.
func TestStampThenIdentify_StampIsWrittenBeforeTheID(t *testing.T) {
	root := t.TempDir()
	if err := WriteFormat(root, RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	id := NewVaultID()

	orig := manifestWriteFile
	t.Cleanup(func() { manifestWriteFile = orig })
	crash := errors.New("crash before the manifest is written")
	manifestWriteFile = func(string, []byte) error { return crash }

	err := StampThenIdentify(root, MCPSurfaceVersion, id, "personal", "")
	if !errors.Is(err, crash) {
		t.Fatalf("err = %v, want the manifest write failure", err)
	}
	// The stamp is down, the id is not.
	st, serr := ReadStamp(filepath.Join(root, "Audits"))
	if serr != nil || st.Surface != MCPSurfaceVersion {
		t.Fatalf("stamp after the failed manifest write: %+v, %v; want surface %d", st, serr, MCPSurfaceVersion)
	}
	if m, _ := ReadVaultManifest(root); m.ID != "" {
		t.Fatalf("the id was written despite the failure: %+v", m)
	}
	// An older checker is refused in this stamp-only intermediate state.
	if err := checkCompatibleAs(root, MCPSurfaceVersion-1); err == nil {
		t.Error("an 11-surface checker admitted the stamp-only intermediate state")
	}

	// Retry: WriteStamp is a no-op at the same version, and the id is written.
	manifestWriteFile = orig
	if err := StampThenIdentify(root, MCPSurfaceVersion, id, "personal", ""); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if m, _ := ReadVaultManifest(root); m.ID != id || m.Name != "personal" {
		t.Errorf("retry did not write the identity: %+v", m)
	}
}

// After a completed backfill the vault refuses a one-older binary before any
// manifest writer of that binary could run, and admits the current one.
func TestStampThenIdentify_RefusesAnOlderCheckerAfterwards(t *testing.T) {
	root := t.TempDir()
	if err := WriteFormat(root, RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	// Control: before the backfill an older checker is admitted (no stamp).
	if err := checkCompatibleAs(root, MCPSurfaceVersion-1); err != nil {
		t.Fatalf("control: an unstamped vault refused a one-older binary: %v", err)
	}
	if err := StampThenIdentify(root, MCPSurfaceVersion, NewVaultID(), "personal", ""); err != nil {
		t.Fatal(err)
	}
	if err := checkCompatibleAs(root, MCPSurfaceVersion-1); err == nil {
		t.Error("an 11-surface checker admitted the post-backfill vault")
	}
	if err := checkCompatibleAs(root, MCPSurfaceVersion); err != nil {
		t.Errorf("the current binary was refused after the backfill: %v", err)
	}
}

// A failed stamp write returns before the manifest is touched, and raises no
// floor.
func TestStampThenIdentify_FailedStampLeavesTheManifestUntouched(t *testing.T) {
	root := t.TempDir()
	if err := WriteFormat(root, RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	// Audits is a regular file, so the stamp directory cannot be created.
	if err := os.WriteFile(filepath.Join(root, "Audits"), []byte("not a directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := readManifestText(t, root)

	err := StampThenIdentify(root, MCPSurfaceVersion, NewVaultID(), "personal", "")
	if err == nil || !strings.Contains(err.Error(), "id was not written") {
		t.Fatalf("err = %v, want a stamp failure that says the id was not written", err)
	}
	if after := readManifestText(t, root); after != before {
		t.Errorf("the manifest changed after a failed stamp:\n before %q\n after  %q", before, after)
	}
	if err := checkCompatibleAs(root, MCPSurfaceVersion-1); err != nil {
		t.Errorf("a failed stamp raised the floor: %v", err)
	}
}

// An existing id is never overwritten by the backfill, and nothing is stamped.
func TestStampThenIdentify_NeverOverwritesAnID(t *testing.T) {
	root := t.TempDir()
	id := NewVaultID()
	if err := WriteVaultManifest(root, VaultManifest{Format: 2, ID: id, Name: "personal"}); err != nil {
		t.Fatal(err)
	}
	err := StampThenIdentify(root, MCPSurfaceVersion, NewVaultID(), "other", "")
	if !errors.Is(err, ErrVaultIDExists) {
		t.Fatalf("err = %v, want ErrVaultIDExists", err)
	}
	if m, _ := ReadVaultManifest(root); m.ID != id || m.Name != "personal" {
		t.Errorf("identity changed: %+v", m)
	}
	if _, serr := os.Stat(filepath.Join(root, "Audits", stampFilename)); !os.IsNotExist(serr) {
		t.Errorf("a stamp was written for a refused backfill (stat err %v)", serr)
	}
}

func TestRegenerateVaultID(t *testing.T) {
	root := t.TempDir()
	if _, err := RegenerateVaultID(root); err == nil {
		t.Error("regenerating a vault with no id was accepted")
	}
	old := NewVaultID()
	if err := WriteVaultManifest(root, VaultManifest{Format: 2, ID: old, Name: "copy"}); err != nil {
		t.Fatal(err)
	}
	fresh, err := RegenerateVaultID(root)
	if err != nil || fresh == old || ValidateVaultID(fresh) != nil {
		t.Fatalf("RegenerateVaultID = %q, %v (old %q)", fresh, err, old)
	}
	if m, _ := ReadVaultManifest(root); m.ID != fresh || m.Name != "copy" || m.Format != 2 {
		t.Errorf("manifest after regenerate: %+v", m)
	}
}
