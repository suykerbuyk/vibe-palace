// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// The backfill guard (task backfill-refuses-over-a-cached-registry-id): a plain
// `vp vault id --backfill` and `vp init` refuse to mint an id for a vault whose
// path is a registry entry that caches one. Every test builds its own HOME, host
// config and fixture vaults under t.TempDir; nothing touches a configured vault.
//
// "Writes nothing" is stated precisely: the refusal is reached under the vault-root
// lock and after read-only git and manifest probes, and before the marker, the
// stamp, the manifest, any commit or any push. assertVaultUntouched pins that.

// vaultSnapshot is what a refused backfill must leave exactly as it found it.
type vaultSnapshot struct {
	head, manifest, stamp string
	stampExists           bool
	tips                  map[string]string
}

func takeVaultSnapshot(t *testing.T, f *adoptFx) vaultSnapshot {
	t.Helper()
	s := vaultSnapshot{head: f.head(t), tips: map[string]string{}}
	b, err := os.ReadFile(filepath.Join(f.Dir, ".vibe-palace", "vault.toml"))
	if err != nil {
		t.Fatal(err)
	}
	s.manifest = string(b)
	if sb, err := os.ReadFile(filepath.Join(f.Dir, "Audits", ".surface")); err == nil {
		s.stamp, s.stampExists = string(sb), true
	}
	for r, bare := range f.Bares {
		s.tips[r] = gitRun(t, bare, "rev-parse", "main")
	}
	return s
}

// assertVaultUntouched: no lifecycle marker, and the manifest, the surface stamp,
// HEAD and every remote tip equal the snapshot.
func assertVaultUntouched(t *testing.T, f *adoptFx, before vaultSnapshot) {
	t.Helper()
	if markerFound(t, f.Dir) {
		t.Error("a lifecycle marker was written")
	}
	after := takeVaultSnapshot(t, f)
	if after.head != before.head {
		t.Errorf("HEAD moved: %s -> %s", before.head, after.head)
	}
	if after.manifest != before.manifest {
		t.Errorf("vault.toml changed: %q -> %q", before.manifest, after.manifest)
	}
	if after.stampExists != before.stampExists || after.stamp != before.stamp {
		t.Error("Audits/.surface changed")
	}
	if !mapsEqual(before.tips, after.tips) {
		t.Errorf("a remote tip moved: %v -> %v", before.tips, after.tips)
	}
}

func hasAll(s string, subs ...string) bool {
	for _, x := range subs {
		if !strings.Contains(s, x) {
			return false
		}
	}
	return true
}

func TestBackfillGuard_DryRunAndRealRunRefuseOverACachedID(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin", "github")
	before := takeVaultSnapshot(t, f)

	plan, err := PlanVaultIdentity(f.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Refusals) != 1 || !hasAll(plan.Refusals[0], `"personal"`, f.id, "--adopt-id --dry-run", f.Dir) {
		t.Fatalf("plan refusals = %q, want one naming the entry, the cached id and the adopt pointer", plan.Refusals)
	}
	assertVaultUntouched(t, f, before)

	_, err = BackfillVaultIdentity(f.Dir, VaultIdentityRequest{Name: "personal", Expect: plan.Digest})
	if err == nil || !hasAll(err.Error(), "refusing to back-fill", f.id, "--adopt-id --dry-run") {
		t.Fatalf("real run err = %v, want the refusal with the adopt pointer", err)
	}
	assertVaultUntouched(t, f, before)
}

func TestBackfillGuard_InitPreflightRefusesBeforeAnyName(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
	before := takeVaultSnapshot(t, f)
	for _, name := range []string{"", "personal"} {
		p, err := PreflightVaultIdentity(f.Dir, name)
		if err != nil {
			t.Fatal(err)
		}
		if p.State != IdentityRefused || !p.Blocked() {
			t.Fatalf("name %q: state %q blocked %v, want IdentityRefused", name, p.State, p.Blocked())
		}
		if len(p.Refusals) != 1 || !hasAll(p.Refusals[0], f.id, "--adopt-id --dry-run") {
			t.Errorf("name %q: refusals %q", name, p.Refusals)
		}
	}
	out, err := ConvergeVaultIdentity(f.Dir, "personal")
	if err == nil || !hasAll(err.Error(), f.id, "--adopt-id --dry-run") {
		t.Fatalf("converge err = %v (state %v)", err, out)
	}
	assertVaultUntouched(t, f, before)
}

func TestBackfillGuard_FastPathsProceed(t *testing.T) {
	other := t.TempDir()
	cases := []struct {
		name  string
		write func(f *adoptFx)
	}{
		{"no host config", func(f *adoptFx) { _ = os.Remove(f.cfg) }},
		{"no [vaults] table", func(f *adoptFx) {
			_ = os.WriteFile(f.cfg, []byte("vault_path = \""+f.Dir+"\"\n"), 0o644)
		}},
		{"an entry at another path", func(f *adoptFx) {
			_ = os.WriteFile(f.cfg, []byte("vault_path = \""+other+"\"\n\n"+regEntry("elsewhere", other, surface.NewVaultID(), "default")), 0o644)
		}},
		{"an entry on the path that caches no id", func(f *adoptFx) {
			_ = os.WriteFile(f.cfg, []byte("vault_path = \""+f.Dir+"\"\n\n"+regEntry("personal", f.Dir, "", "default")), 0o644)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
			c.write(f)
			res, err := backfill(t, f.Dir, VaultIdentityRequest{Name: "personal"})
			if err != nil {
				t.Fatalf("backfill: %v", err)
			}
			if res.ID == "" || manifestOf(t, f.Dir).ID != res.ID {
				t.Errorf("no id was minted: %+v", res)
			}
		})
	}
	t.Run("a rehearsal copy at another path", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		cp := filepath.Join(t.TempDir(), "copy")
		if out, err := exec.Command("cp", "-a", f.Dir, cp).CombinedOutput(); err != nil {
			t.Fatalf("cp: %v: %s", err, out)
		}
		gitRun(t, cp, "remote", "remove", "origin")
		if _, err := backfill(t, cp, VaultIdentityRequest{Name: "personal", Rehearsal: true}); err != nil {
			t.Fatalf("the rehearsal copy must still back-fill: %v", err)
		}
	})
}

// Only the function-level claim: the guard itself does no vault or git I/O. With
// no registry, or an unrelated entry, it returns "" for a root that does not
// exist while git cannot even be started (an empty PATH).
func TestBackfillGuard_TheGuardItselfDoesNoVaultOrGitIO(t *testing.T) {
	initEnv(t)
	t.Setenv("PATH", t.TempDir())
	missing := filepath.Join(t.TempDir(), "no-such-vault")
	if got := refuseBackfillOverRegistryID(missing); got != "" {
		t.Errorf("no host config: %q", got)
	}
	cfg, err := VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	unrelated := t.TempDir()
	body := "vault_path = \"" + unrelated + "\"\n\n" + regEntry("elsewhere", unrelated, surface.NewVaultID(), "default")
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := refuseBackfillOverRegistryID(missing); got != "" {
		t.Errorf("unrelated entry: %q", got)
	}
	// The match path too: an entry that MATCHES the root and caches an id still
	// refuses with git unable to start, so a guard that shelled out would fail.
	cached := surface.NewVaultID()
	body = "vault_path = \"" + missing + "\"\n\n" + regEntry("personal", missing, cached, "default")
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := refuseBackfillOverRegistryID(missing); !hasAll(got, `"personal"`, cached, "--adopt-id --dry-run") {
		t.Errorf("matching entry under an empty PATH: %q, want the refusal naming the cached id", got)
	}
}

func TestBackfillGuard_MirrorEntryHasItsOwnRemedy(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
	primary := t.TempDir()
	write := func(entries ...string) {
		body := "vault_path = \"" + primary + "\"\n\n" + regEntry("primary", primary, surface.NewVaultID(), "default") + strings.Join(entries, "")
		if err := os.WriteFile(f.cfg, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	before := takeVaultSnapshot(t, f)

	write(regEntry("the-mirror", f.Dir, f.id, "mirror"))
	plan, err := PlanVaultIdentity(f.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Refusals) != 1 || !hasAll(plan.Refusals[0], "MIRROR", "Unregister the mirror", "vp vault unregister the-mirror", "primary vault") {
		t.Fatalf("mirror refusal = %q", plan.Refusals)
	}
	if strings.Contains(plan.Refusals[0], "--adopt-id") {
		t.Errorf("the mirror remedy must not point at adopt: %q", plan.Refusals[0])
	}
	_, err = BackfillVaultIdentity(f.Dir, VaultIdentityRequest{Name: "personal", Expect: plan.Digest})
	if err == nil || !strings.Contains(err.Error(), "Unregister the mirror") || strings.Contains(err.Error(), "--adopt-id") {
		t.Errorf("real run err = %v", err)
	}
	p, perr := PreflightVaultIdentity(f.Dir, "")
	if perr != nil || p.State != IdentityRefused || strings.Contains(strings.Join(p.Refusals, " "), "--adopt-id") {
		t.Errorf("preflight: %+v, %v", p, perr)
	}
	assertVaultUntouched(t, f, before)

	// A non-mirror id-caching entry on the same path wins: the adopt text applies.
	write(regEntry("the-mirror", f.Dir, f.id, "mirror"), regEntry("personal", f.Dir, f.id))
	if got := refuseBackfillOverRegistryID(f.Dir); !hasAll(got, `"personal"`, "--adopt-id --dry-run") || strings.Contains(got, "MIRROR") {
		t.Errorf("mirror plus non-mirror: %q", got)
	}
}

func TestBackfillGuard_MatchesBySymlinkAndTilde(t *testing.T) {
	t.Run("a symlinked spelling of the registered path", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		link := filepath.Join(t.TempDir(), "via-link")
		if err := os.Symlink(f.Dir, link); err != nil {
			t.Skip("symlinks unavailable: " + err.Error())
		}
		if got := refuseBackfillOverRegistryID(link); !strings.Contains(got, f.id) {
			t.Errorf("symlinked spelling not matched: %q", got)
		}
	})
	t.Run("a ~/ entry", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		t.Setenv("HOME", filepath.Dir(f.Dir))
		body := "vault_path = \"~/" + filepath.Base(f.Dir) + "\"\n\n" + regEntry("personal", "~/"+filepath.Base(f.Dir), f.id, "default")
		if err := os.WriteFile(f.cfg, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := refuseBackfillOverRegistryID(f.Dir); !strings.Contains(got, f.id) {
			t.Errorf("~/ entry not matched: %q", got)
		}
	})
	t.Run("a relative entry never matches", func(t *testing.T) {
		st := hostState{Registry: []RegistryConfigEntry{{Label: "rel", Path: "relative/vault", ID: surface.NewVaultID()}}}
		if got := registryEntriesAt(st, "/some/where/relative/vault"); len(got) != 0 {
			t.Errorf("matched %v", got)
		}
	})
}

func TestBackfillGuard_PendingBackfillMarkerStillRedoes(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin", "github")
	// No registry yet: an interrupted backfill (the second remote refuses) leaves its marker.
	_ = os.Remove(f.cfg)
	withPush(t, func(vp, r, sha, b string) error {
		if r == "github" {
			return os.ErrDeadlineExceeded
		}
		return realPush(vp, r, sha, b)
	})
	if _, err := backfill(t, f.Dir, VaultIdentityRequest{Name: "personal"}); err == nil {
		t.Fatal("the interrupted backfill reported success")
	}
	minted := manifestOf(t, f.Dir).ID
	// A registry entry caching another id appears; the redo only completes the run.
	f.writeRegistry(surface.NewVaultID())
	withPush(t, realPush)
	res, err := BackfillVaultIdentity(f.Dir, VaultIdentityRequest{Name: "personal", Expect: "v1:0000000000000000"})
	if err != nil || res.Redo != RedoPublished {
		t.Fatalf("redo: %+v, %v", res, err)
	}
	if manifestOf(t, f.Dir).ID != minted {
		t.Error("the redo changed the id")
	}
}

func TestBackfillGuard_AdoptIsNotGuarded(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
	res, err := f.adopt(t, VaultIdentityRequest{})
	if err != nil || res.ID != f.id {
		t.Fatalf("adopt over the same cached id must still work: %+v, %v", res, err)
	}
}

func TestBackfillGuard_UnreadableRegistryFailsClosed(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
	// Valid TOML whose [vaults] is not a table: the registry cannot be parsed.
	if err := os.WriteFile(f.cfg, []byte("vaults = \"not a table\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := takeVaultSnapshot(t, f)
	plan, err := PlanVaultIdentity(f.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Refusals) == 0 || !strings.Contains(strings.Join(plan.Refusals, " "), "cannot be ruled out") {
		t.Fatalf("refusals = %q, want the fail-closed refusal", plan.Refusals)
	}
	assertVaultUntouched(t, f, before)
}

func TestRegistryEntriesAt(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	st := hostState{Registry: []RegistryConfigEntry{
		{Label: "one", Path: a, ID: "x"},
		{Label: "two", Path: a + "/", ID: "y", Mirror: true},
		{Label: "other", Path: b},
		{Label: "rel", Path: "rel/path"},
	}}
	if got := registryEntriesAt(st, a); len(got) != 2 || got[0].Label != "one" || got[1].Label != "two" {
		t.Errorf("at a: %v", got)
	}
	if got := registryEntriesAt(st, b); len(got) != 1 || got[0].Label != "other" {
		t.Errorf("at b: %v", got)
	}
	if got := registryEntriesAt(st, t.TempDir()); len(got) != 0 {
		t.Errorf("at none: %v", got)
	}
	if got := registryEntriesAt(hostState{}, a); len(got) != 0 {
		t.Errorf("empty registry: %v", got)
	}
}

// M1: remove the guard and show what it prevents. With backfillGuard a no-op the
// same fixture as the refusal test mints a NEW id Y over the cached X, publishes
// it, and the open-time check then refuses the vault as a different one. The
// refusal test is RED without the guard; this test is GREEN only because the
// hazard is real.
func TestBackfillGuard_MutationRemovingTheGuardMintsAnId(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
	orig := backfillGuard
	backfillGuard = func(string) string { return "" }
	t.Cleanup(func() { backfillGuard = orig })

	res, err := backfill(t, f.Dir, VaultIdentityRequest{Name: "personal"})
	if err != nil {
		t.Fatalf("with the guard removed the backfill must go through: %v", err)
	}
	if res.ID == "" || res.ID == f.id || manifestOf(t, f.Dir).ID != res.ID {
		t.Fatalf("minted id %q, cached %q", res.ID, f.id)
	}
	if _, _, err := ResolveGlobalVaultPath(); err == nil || !strings.Contains(err.Error(), "different vault") {
		t.Fatalf("the open-time check must refuse the swapped id, got %v", err)
	}
}
