// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// Code-review send-back for vault-manifest-id-and-name: B2, F3, F5, F6, F7.
// (B1 and F4 are in package surface, where the manifest writer lives.)

// symlinkedVault builds an identity vault in which dir ("Audits" or
// ".vibe-palace") is a COMMITTED symlink to a directory outside the vault, and
// returns the vault and that outside directory.
func symlinkedVault(t *testing.T, dir string) (*lcVault, string) {
	t.Helper()
	v := identityVault(t, "origin")
	outside := t.TempDir()
	if dir == ".vibe-palace" {
		// Move the manifest's directory out and put a symlink to it in place.
		data, err := os.ReadFile(filepath.Join(v.Dir, ".vibe-palace", "vault.toml"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "vault.toml"), data, 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, v.Dir, "rm", "-r", "-q", "--cached", ".vibe-palace")
		if err := os.RemoveAll(filepath.Join(v.Dir, ".vibe-palace")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(v.Dir, dir)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	gitRun(t, v.Dir, "add", "-f", dir)
	gitRun(t, v.Dir, "commit", "-q", "-m", "a symlinked "+dir)
	gitRun(t, v.Dir, "push", "-q", "origin", "main")
	return v, outside
}

// B2: a symlinked Audits or .vibe-palace makes the backfill REFUSE before any
// write, and nothing is written inside the vault or outside it.
func TestBackfillVaultIdentity_RefusesASymlinkedTarget(t *testing.T) {
	for _, dir := range []string{"Audits", ".vibe-palace"} {
		t.Run(dir, func(t *testing.T) {
			v, outside := symlinkedVault(t, dir)
			headBefore := v.head(t)
			before := dirListing(t, outside)

			_, err := BackfillVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal"})
			if err == nil {
				t.Fatal("the backfill went through a symlinked " + dir)
			}
			if !strings.Contains(err.Error(), "symbolic link") {
				t.Errorf("err = %v, want it to name the symbolic link", err)
			}
			if got := dirListing(t, outside); got != before {
				t.Errorf("something was written OUTSIDE the vault:\n before %q\n after  %q", before, got)
			}
			if _, serr := os.Stat(filepath.Join(outside, ".surface")); serr == nil {
				t.Error("a stamp was written outside the vault through the symlink")
			}
			if v.head(t) != headBefore || markerFound(t, v.Dir) {
				t.Error("HEAD moved or a marker was left after the refusal")
			}
			if dirty := gitRun(t, v.Dir, "status", "--porcelain"); dirty != "" {
				t.Errorf("the vault is dirty after the refusal:\n%s", dirty)
			}
		})
	}
}

// dirListing is a name+size listing of dir, to prove it did not change.
func dirListing(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		info, _ := e.Info()
		b.WriteString(e.Name() + ":" + strconv.FormatInt(info.Size(), 10) + ";")
	}
	return b.String()
}

// F3: a published Audits/.surface that is already at this surface or higher
// satisfies "stamp and id in one published commit": the stamp already gates an
// older writer. The backfill then commits the manifest alone, and succeeds.
func TestBackfillVaultIdentity_AcceptsAPreStampedCommittedStamp(t *testing.T) {
	v := identityVault(t, "origin")
	if err := surface.WriteStamp(filepath.Join(v.Dir, "Audits"), surface.MCPSurfaceVersion, ""); err != nil {
		t.Fatal(err)
	}
	gitRun(t, v.Dir, "add", "-f", "Audits/.surface")
	gitRun(t, v.Dir, "commit", "-q", "-m", "stamp already published")
	gitRun(t, v.Dir, "push", "-q", "origin", "main")

	res, err := backfill(t, v.Dir, VaultIdentityRequest{Name: "personal"})
	if err != nil {
		t.Fatalf("BackfillVaultIdentity: %v", err)
	}
	if got := commitFiles(t, v.Dir, res.Commit); len(got) != 1 || got[0] != ".vibe-palace/vault.toml" {
		t.Errorf("commit holds %q, want the manifest alone (the stamp is already published)", got)
	}
	if m := manifestOf(t, v.Dir); surface.ValidateVaultID(m.ID) != nil || m.Name != "personal" {
		t.Errorf("manifest: %+v", m)
	}
}

// F3, the other side: a commit that holds only the manifest while the PARENT's
// stamp is below this surface (or absent) fails the postcheck, because nothing
// published would refuse an older writer.
func TestIdentityPostcheck_ManifestAloneNeedsAPublishedStamp(t *testing.T) {
	files := []string{identityStampRel, vaultManifestRel}
	for name, stamp := range map[string]string{
		"parent has no stamp":    "",
		"parent stamp is older":  "surface = " + strconv.Itoa(surface.MCPSurfaceVersion-2) + "\n",
		"parent stamp is v1 bad": "surface = 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			initEnv(t)
			dir := initTestRepo(t)
			writeFile(t, dir, ".vibe-palace/vault.toml", "format = 2\n")
			if stamp != "" {
				writeFile(t, dir, identityStampRel, stamp)
				gitRun(t, dir, "add", "-f", identityStampRel)
			}
			gitRun(t, dir, "add", "-f", ".vibe-palace/vault.toml")
			gitRun(t, dir, "commit", "-q", "-m", "parent")
			writeFile(t, dir, ".vibe-palace/vault.toml", "format = 2\nid = \""+surface.NewVaultID()+"\"\nname = \"personal\"\n")
			gitRun(t, dir, "add", "-f", ".vibe-palace/vault.toml")
			gitRun(t, dir, "commit", "-q", "-m", "manifest only")
			commit := gitRun(t, dir, "rev-parse", "HEAD")
			if err := identityPostcheck(dir, commit, files); err == nil {
				t.Error("a manifest-only commit passed the postcheck although no published stamp gates an older writer")
			}
		})
	}
	t.Run("parent stamp is current", func(t *testing.T) {
		initEnv(t)
		dir := initTestRepo(t)
		writeFile(t, dir, ".vibe-palace/vault.toml", "format = 2\n")
		if err := surface.WriteStamp(filepath.Join(dir, "Audits"), surface.MCPSurfaceVersion, ""); err != nil {
			t.Fatal(err)
		}
		gitRun(t, dir, "add", "-f", ".vibe-palace/vault.toml", identityStampRel)
		gitRun(t, dir, "commit", "-q", "-m", "parent")
		writeFile(t, dir, ".vibe-palace/vault.toml", "format = 2\nid = \""+surface.NewVaultID()+"\"\nname = \"personal\"\n")
		gitRun(t, dir, "add", "-f", ".vibe-palace/vault.toml")
		gitRun(t, dir, "commit", "-q", "-m", "manifest only")
		if err := identityPostcheck(dir, gitRun(t, dir, "rev-parse", "HEAD"), files); err != nil {
			t.Errorf("manifest alone with a published current stamp: %v", err)
		}
	})
}

// F5: the printed command is the exact rerun, so it carries the selected root.
func TestPlanVaultIdentity_CommandCarriesTheVault(t *testing.T) {
	v := identityVault(t, "origin")
	plan, err := PlanVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if err != nil || len(plan.Refusals) != 0 {
		t.Fatalf("plan: %v, %v", err, plan.Refusals)
	}
	want := "--vault " + shellQuote(v.Dir)
	if !strings.Contains(plan.Command, want) {
		t.Errorf("command %q does not carry %q", plan.Command, want)
	}
}

// F6: a real run is bound to a dry run's digest.
func TestBackfillVaultIdentity_RequiresTheDigest(t *testing.T) {
	v := identityVault(t, "origin")
	headBefore := v.head(t)
	_, err := BackfillVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal"})
	if err == nil || !strings.Contains(err.Error(), "--expect") {
		t.Fatalf("err = %v, want a refusal that names --expect", err)
	}
	if v.head(t) != headBefore || manifestOf(t, v.Dir).ID != "" {
		t.Error("a backfill without --expect still wrote")
	}
}

// F7: a vault with no remote is refused without an explicit --rehearsal, and
// the refusal says a live vault must have its remotes.
func TestBackfillVaultIdentity_NoRemoteWithoutRehearsalRefuses(t *testing.T) {
	v := identityVault(t) // no remote
	headBefore := v.head(t)
	_, err := BackfillVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal"})
	if err == nil || !strings.Contains(err.Error(), "--rehearsal") || !strings.Contains(err.Error(), "must have its remotes") {
		t.Fatalf("err = %v, want a refusal naming --rehearsal and saying a live vault must have its remotes", err)
	}
	if v.head(t) != headBefore || manifestOf(t, v.Dir).ID != "" {
		t.Error("a refused backfill wrote")
	}
}

// F7, the other side: --rehearsal only permits a vault with NO remote; on a vault
// that has one it is refused (it must not become a habit on a live vault), and
// the printed command shows the flag when it is the plan's.
func TestBackfillVaultIdentity_RehearsalIsOnlyForAVaultWithNoRemote(t *testing.T) {
	live := identityVault(t, "origin")
	headBefore := live.head(t)
	if _, err := BackfillVaultIdentity(live.Dir, VaultIdentityRequest{Name: "personal", Rehearsal: true}); err == nil ||
		!strings.Contains(err.Error(), "--rehearsal is only for a vault with no remote") {
		t.Fatalf("--rehearsal on a vault with a remote: err = %v, want a refusal", err)
	}
	if live.head(t) != headBefore || manifestOf(t, live.Dir).ID != "" {
		t.Error("the refused run wrote")
	}

	copyV := identityVault(t) // no remote
	plan, err := PlanVaultIdentity(copyV.Dir, VaultIdentityRequest{Name: "personal", DryRun: true, Rehearsal: true})
	if err != nil || len(plan.Refusals) != 0 {
		t.Fatalf("rehearsal plan: %v, %v", err, plan.Refusals)
	}
	if !strings.Contains(plan.Command, "--rehearsal") || !strings.Contains(plan.Command, "--vault "+shellQuote(copyV.Dir)) {
		t.Errorf("command %q lacks --rehearsal or --vault", plan.Command)
	}
	// The digest binds the flag: a plan made without it is not the rehearsal's.
	other, _ := PlanVaultIdentity(copyV.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if other.Digest == plan.Digest {
		t.Error("the digest does not bind --rehearsal")
	}
}
