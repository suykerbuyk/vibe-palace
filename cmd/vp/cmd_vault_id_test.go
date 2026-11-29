// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

func TestFormatVaultIdentity(t *testing.T) {
	for _, tc := range []struct{ id, name, want string }{
		{"", "", "id unknown"},
		{"", "personal", "id unknown, name personal"},
		{"abc", "", "id abc"},
		{"abc", "personal", "id abc, name personal"},
	} {
		if got := formatVaultIdentity(tc.id, tc.name); got != tc.want {
			t.Errorf("formatVaultIdentity(%q, %q) = %q, want %q", tc.id, tc.name, got, tc.want)
		}
	}
}

// idVault is the configured vault: a git repository with the canonical
// .gitignore and a committed format-2 manifest with no identity, and no remote.
func idVault(t *testing.T) string {
	t.Helper()
	dir := pvrGitVault(t, false)
	if err := storage.ReconcileVaultGitignore(dir); err != nil {
		t.Fatal(err)
	}
	if err := surface.WriteFormat(dir, surface.RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "-f", ".gitignore", ".vibe-palace/vault.toml"},
		{"commit", "-q", "-m", "manifest, no id yet"},
	} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func TestVaultID_ShowsTheIdentityOrUnknown(t *testing.T) {
	dir := idVault(t)
	var code int
	out := captureStdout(t, func() { code = cmdVaultID().Run(nil) })
	if code != cli.ExitOK || strings.TrimSpace(out) != "id unknown" {
		t.Fatalf("a vault with no identity: exit %d, out %q; want \"id unknown\"", code, out)
	}
	if got, _ := surface.ReadVaultManifest(dir); got.ID != "" {
		t.Error("showing the identity wrote one")
	}

	id := surface.NewVaultID()
	if err := surface.WriteVaultManifest(dir, surface.VaultManifest{Format: surface.RequiredDataFormat, ID: id, Name: "personal"}); err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() { code = cmdVaultID().Run(nil) })
	if code != cli.ExitOK || strings.TrimSpace(out) != "id "+id+", name personal" {
		t.Errorf("show: exit %d, out %q", code, out)
	}
	out = captureStdout(t, func() { code = cmdVaultID().Run([]string{"--json"}) })
	var got map[string]string
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["id"] != id || got["name"] != "personal" {
		t.Errorf("--json: %q, %v", out, err)
	}
}

func TestVaultID_ModeFlagsAreExclusive(t *testing.T) {
	idVault(t)
	for name, args := range map[string][]string{
		"backfill and regenerate":    {"--backfill", "--name", "personal", "--regenerate"},
		"name without backfill":      {"--name", "personal"},
		"expect without backfill":    {"--expect", "v1:0000000000000000"},
		"dry-run without backfill":   {"--dry-run"},
		"rehearsal without backfill": {"--rehearsal"},
	} {
		t.Run(name, func(t *testing.T) {
			var code int
			errOut := captureStderr(t, func() { code = cmdVaultID().Run(args) })
			if code != cli.ExitUser || errOut == "" {
				t.Errorf("exit %d, stderr %q; want a user error", code, errOut)
			}
		})
	}
}

// The dry run prints the plan and the digest and writes nothing; the real run,
// with that digest, back-fills the vault (no remote: the commit is local).
func TestVaultID_BackfillDryRunThenRun(t *testing.T) {
	dir := idVault(t)
	var code int
	out := captureStdout(t, func() {
		code = cmdVaultID().Run([]string{"--backfill", "--name", "personal", "--rehearsal", "--dry-run"})
	})
	if code != cli.ExitOK || !strings.Contains(out, "Digest:") || !strings.Contains(out, "Audits/.surface") {
		t.Fatalf("dry run: exit %d\n%s", code, out)
	}
	// F5/F7: the printed command is the exact rerun: it names the vault and the rehearsal.
	if !strings.Contains(out, "--vault "+dir) || !strings.Contains(out, "--rehearsal") {
		t.Errorf("the printed command lacks --vault or --rehearsal:\n%s", out)
	}
	digest := ""
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "Digest:") {
			digest = strings.TrimSpace(strings.TrimPrefix(l, "Digest:"))
		}
	}
	if m, _ := surface.ReadVaultManifest(dir); m.ID != "" {
		t.Fatal("the dry run wrote an id")
	}
	if _, err := os.Stat(filepath.Join(dir, "Audits", ".surface")); err == nil {
		t.Fatal("the dry run wrote the stamp")
	}

	out = captureStdout(t, func() {
		code = cmdVaultID().Run([]string{"--backfill", "--name", "personal", "--rehearsal", "--expect", digest})
	})
	if code != cli.ExitOK || !strings.Contains(out, "back-filled") {
		t.Fatalf("backfill: exit %d\n%s", code, out)
	}
	m, _ := surface.ReadVaultManifest(dir)
	if surface.ValidateVaultID(m.ID) != nil || m.Name != "personal" {
		t.Errorf("manifest after the backfill: %+v", m)
	}
	// A second backfill is refused: the id is minted once.
	errOut := captureStderr(t, func() {
		code = cmdVaultID().Run([]string{"--backfill", "--name", "personal", "--rehearsal", "--expect", digest})
	})
	if code != cli.ExitUser || !strings.Contains(errOut, "already carries the vault id") {
		t.Errorf("second backfill: exit %d, stderr %q", code, errOut)
	}
}

func TestVaultID_BackfillWithoutAName(t *testing.T) {
	idVault(t)
	var code int
	out := captureStdout(t, func() { code = cmdVaultID().Run([]string{"--backfill", "--rehearsal", "--dry-run"}) })
	if code != cli.ExitUser || !strings.Contains(out, "--name is required") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
}

func TestVaultID_RegenerateRefusesWithARemoteAllowsWithout(t *testing.T) {
	dir := pvrGitVault(t, true) // has an origin remote
	id := surface.NewVaultID()
	if err := surface.WriteVaultManifest(dir, surface.VaultManifest{Format: surface.RequiredDataFormat, ID: id, Name: "copy"}); err != nil {
		t.Fatal(err)
	}
	var code int
	errOut := captureStderr(t, func() { code = cmdVaultID().Run([]string{"--regenerate"}) })
	if code != cli.ExitUser || !strings.Contains(errOut, "with a remote") {
		t.Fatalf("with a remote: exit %d, stderr %q", code, errOut)
	}
	if m, _ := surface.ReadVaultManifest(dir); m.ID != id {
		t.Error("a refused regenerate changed the id")
	}
	if out, err := exec.Command("git", "-C", dir, "remote", "remove", "origin").CombinedOutput(); err != nil {
		t.Fatalf("remove remote: %v\n%s", err, out)
	}
	out := captureStdout(t, func() { code = cmdVaultID().Run([]string{"--regenerate"}) })
	if m, _ := surface.ReadVaultManifest(dir); code != cli.ExitOK || m.ID == id || m.Name != "copy" || !strings.Contains(out, "regenerated") {
		t.Errorf("stripped copy: exit %d, manifest %+v, out %q", code, m, out)
	}
}

// `vp status` and `vp vault status` show the identity, or id unknown.
func TestStatusShowsTheVaultIdentity(t *testing.T) {
	v := testVault(t)
	var buf bytes.Buffer
	if code := runStatus(v, "test-proj", testVaultSource, nil, false, &buf); code != cli.ExitOK {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(buf.String(), "vault = id unknown\n") {
		t.Errorf("a vault with no identity:\n%s", buf.String())
	}

	id := surface.NewVaultID()
	if err := surface.WriteVaultManifest(v.Root, surface.VaultManifest{Format: surface.RequiredDataFormat, ID: id, Name: "personal"}); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if code := runStatus(v, "test-proj", testVaultSource, nil, false, &buf); code != cli.ExitOK {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(buf.String(), "vault = id "+id+", name personal\n") {
		t.Errorf("vault with an identity:\n%s", buf.String())
	}
	buf.Reset()
	runStatus(v, "test-proj", testVaultSource, nil, true, &buf)
	var js struct {
		VaultID   string `json:"vault_id"`
		VaultName string `json:"vault_name"`
	}
	if err := json.Unmarshal(buf.Bytes(), &js); err != nil || js.VaultID != id || js.VaultName != "personal" {
		t.Errorf("--json: %+v, %v", js, err)
	}
}

func TestVaultStatusShowsTheVaultIdentity(t *testing.T) {
	dir := idVault(t)
	out := captureStdout(t, func() { cmdVaultStatus().Run([]string{"--no-fetch"}) })
	if !strings.Contains(out, "Identity: id unknown\n") {
		t.Errorf("vault with no identity:\n%s", out)
	}
	id := surface.NewVaultID()
	if err := surface.WriteVaultManifest(dir, surface.VaultManifest{Format: surface.RequiredDataFormat, ID: id, Name: "personal"}); err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() { cmdVaultStatus().Run([]string{"--no-fetch", "--json"}) })
	var rep storage.StatusReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil || rep.ID != id || rep.Name != "personal" {
		t.Errorf("vault status --json: id %q name %q, %v", rep.ID, rep.Name, err)
	}
}

// F6: a real backfill is refused without --expect, as a user error, and writes
// nothing.
func TestVaultID_RealBackfillRequiresExpect(t *testing.T) {
	dir := idVault(t)
	var code int
	errOut := captureStderr(t, func() { code = cmdVaultID().Run([]string{"--backfill", "--name", "personal", "--rehearsal"}) })
	if code != cli.ExitUser || !strings.Contains(errOut, "--expect") {
		t.Fatalf("exit %d, stderr %q; want a user error naming --expect", code, errOut)
	}
	if m, _ := surface.ReadVaultManifest(dir); m.ID != "" {
		t.Error("a backfill without --expect wrote an id")
	}
}

// F7: a vault with no remote is refused without --rehearsal.
func TestVaultID_NoRemoteNeedsRehearsal(t *testing.T) {
	dir := idVault(t)
	var code int
	out := captureStdout(t, func() { code = cmdVaultID().Run([]string{"--backfill", "--name", "personal", "--dry-run"}) })
	if code != cli.ExitUser || !strings.Contains(out, "must have its remotes") || !strings.Contains(out, "--rehearsal") {
		t.Fatalf("dry run without --rehearsal: exit %d\n%s", code, out)
	}
	if m, _ := surface.ReadVaultManifest(dir); m.ID != "" {
		t.Error("a refused plan wrote an id")
	}
}
