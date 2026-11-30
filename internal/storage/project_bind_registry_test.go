// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// R3 slice 2, the operator's D1 ruling: a bind REGISTERS the vault it binds to, in
// the SAME config write, when that is unambiguous, and REFUSES on a mirror, an
// identity mismatch or a shared id, writing nothing.

func giveID(t *testing.T, dir, name string) string {
	t.Helper()
	m, err := surface.EnsureVaultIdentity(dir, name)
	if err != nil {
		t.Fatal(err)
	}
	return m.ID
}

// copyManifest makes dst a vault holding src's manifest, hence src's id.
func copyManifest(t *testing.T, src, dst string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(src, ".vibe-palace", "vault.toml"))
	if err != nil {
		t.Fatal(err)
	}
	rebindWrite(t, filepath.Join(dst, ".vibe-palace", "vault.toml"), string(b))
	return dst
}

func bindNew(slug, vault string) BindRequest {
	return BindRequest{Slug: slug, VaultPath: vault, Mode: BindNew}
}

func entryByLabelT(t *testing.T, reg []RegistryConfigEntry, label string) RegistryConfigEntry {
	t.Helper()
	for _, e := range reg {
		if e.Label == label {
			return e
		}
	}
	t.Fatalf("no entry %q in %+v", label, reg)
	return RegistryConfigEntry{}
}

func TestBindRegistersTheTargetAndTheDefaultInOneWrite(t *testing.T) {
	home := rebindEnv(t)
	global, quantum := splitHost(t, home, "qa")
	gid, qid := giveID(t, global, "personal"), giveID(t, quantum, "quantum")
	cfg, _ := VaultConfigFilePath()
	pre := bindRead(t, cfg)

	rep, err := BindProjectVault(BindRequest{Slug: "qa", VaultPath: quantum, Mode: BindMoved})
	if err != nil {
		t.Fatal(err)
	}
	reg := registryOfConfig(t)
	if len(reg) != 2 {
		t.Fatalf("the target and the host default are registered: %+v", reg)
	}
	if d := entryByLabelT(t, reg, "personal"); !d.Default || d.ID != gid || d.Path != global {
		t.Errorf("default = %+v", d)
	}
	if q := entryByLabelT(t, reg, "quantum"); q.Default || q.ID != qid || q.Path != quantum {
		t.Errorf("target = %+v", q)
	}
	if len(rep.Registry) != 2 || !strings.Contains(rep.Change, "[vaults.quantum]") || !strings.Contains(rep.Change, `qa = "`) {
		t.Errorf("the report names both changes: %+v", rep)
	}
	// ONE write: the single .bak is the pre-image of the binding AND the registry.
	if bak := bindRead(t, rep.BackupPath); bak != pre {
		t.Errorf("config.toml.bak is not the pre-bind config:\n%s", bak)
	}
	if got := bindRead(t, cfg); !strings.Contains(got, "vault_path = \""+global+"\"\n") || !strings.Contains(got, "[project_vaults]") {
		t.Errorf("vault_path stays and [project_vaults] is written:\n%s", got)
	}
}

func TestBindToAnAlreadyRegisteredVaultChangesOnlyTheBinding(t *testing.T) {
	home := rebindEnv(t)
	global, quantum, cfg := splitHostMany(t, home, "qa", "orch")
	giveID(t, global, "personal")
	giveID(t, quantum, "quantum")
	if _, err := BindProjectVault(BindRequest{Slug: "qa", VaultPath: quantum, Mode: BindMoved}); err != nil {
		t.Fatal(err)
	}
	before := registryOfConfig(t)
	rep, err := BindProjectVault(BindRequest{Slug: "orch", VaultPath: quantum, Mode: BindMoved})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Registry) != 0 || len(registryOfConfig(t)) != len(before) {
		t.Errorf("nothing owed to the registry: %+v", rep.Registry)
	}
	if got := bindRead(t, cfg); !strings.Contains(got, `orch = "`) {
		t.Errorf("%s", got)
	}
}

func TestBindFinishesARegistrationOnARerun(t *testing.T) {
	home := rebindEnv(t)
	global, quantum := splitHost(t, home, "qa")
	giveID(t, global, "personal")
	giveID(t, quantum, "quantum")
	cfg, _ := VaultConfigFilePath()
	// A binding made before the registry existed.
	rebindWrite(t, cfg, "vault_path = \""+global+"\"\n\n[project_vaults]\nqa = \""+quantum+"\"\n")
	rep, err := BindProjectVault(BindRequest{Slug: "qa", VaultPath: quantum, Mode: BindMoved})
	if err != nil {
		t.Fatal(err)
	}
	if len(registryOfConfig(t)) != 2 || !strings.Contains(rep.Change, "already bound") {
		t.Errorf("a re-run of an existing binding completes its registration: %+v", rep)
	}
}

func TestBindRefusalsWriteNothing(t *testing.T) {
	home := rebindEnv(t)
	global := rebindVault(t, filepath.Join(home, "global"))
	quantum := rebindVault(t, filepath.Join(home, "quantum"))
	other := rebindVault(t, filepath.Join(home, "other"))
	giveID(t, global, "personal")
	qid := giveID(t, quantum, "quantum")
	clone := copyManifest(t, quantum, rebindVault(t, filepath.Join(home, "quantum-clone")))
	giveID(t, other, "other")
	cfg, _ := VaultConfigFilePath()

	cases := map[string]struct {
		config string
		target string
		want   string
	}{
		"a registered mirror": {
			"vault_path = \"" + global + "\"\n\n" + regEntry("personal", global, vaultID(t, global), "default") +
				regEntry("quantum", quantum, qid) + regEntry("quantum-mirror", clone, qid, "mirror"),
			clone, "mirror"},
		"an identity mismatch": {
			"vault_path = \"" + global + "\"\n\n" + regEntry("personal", global, vaultID(t, global), "default") +
				regEntry("quantum", quantum, idB),
			quantum, "swapped mount"},
		"a shared id with a registered primary": {
			"vault_path = \"" + global + "\"\n\n" + regEntry("personal", global, vaultID(t, global), "default") +
				regEntry("quantum", quantum, qid),
			clone, "clone of a vault this host already knows"},
		"a shared id with another binding target": {
			"vault_path = \"" + global + "\"\n\n[project_vaults]\nearlier = \"" + quantum + "\"\n",
			clone, "clone of a vault this host already knows"},
		"an unreadable default on the first registration": {
			"vault_path = \"" + filepath.Join(home, "gone") + "\"\n",
			other, "must name the default"},
	}
	for name, c := range cases {
		rebindWrite(t, cfg, c.config)
		pre := bindRead(t, cfg)
		bak := cfg + ".bak"
		os.Remove(bak)
		_, err := BindProjectVault(bindNew("fresh", c.target))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a refusal containing %q, got %v", name, c.want, err)
			continue
		}
		if bindRead(t, cfg) != pre {
			t.Errorf("%s: a refusal must write nothing", name)
		}
		if _, err := os.Stat(bak); err == nil {
			t.Errorf("%s: a refusal must leave no .bak", name)
		}
	}
}

func TestBindRegistersAnIDLessTargetWithAWarning(t *testing.T) {
	home := rebindEnv(t)
	global := rebindVault(t, filepath.Join(home, "global"))
	target := rebindVault(t, filepath.Join(home, "target"))
	cfg, _ := VaultConfigFilePath()
	rebindWrite(t, cfg, "vault_path = \""+global+"\"\n")
	rep, err := BindProjectVault(bindNew("fresh", target))
	if err != nil {
		t.Fatal(err)
	}
	reg := registryOfConfig(t)
	if len(reg) != 2 || entryByLabelT(t, reg, "target").ID != "" {
		t.Errorf("an id-less vault registers without an id: %+v", reg)
	}
	if !strings.Contains(strings.Join(rep.Warnings, " "), "no id") {
		t.Errorf("and says so: %+v", rep.Warnings)
	}
}

func TestBindDryRunShowsBothChangesAndWritesNothing(t *testing.T) {
	home := rebindEnv(t)
	global := rebindVault(t, filepath.Join(home, "global"))
	target := rebindVault(t, filepath.Join(home, "target"))
	giveID(t, global, "personal")
	giveID(t, target, "target")
	cfg, _ := VaultConfigFilePath()
	rebindWrite(t, cfg, "vault_path = \""+global+"\"\n")
	before := rebindSnapshot(t, home)
	rep, err := BindProjectVault(BindRequest{Slug: "fresh", VaultPath: target, Mode: BindNew, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.DryRun || len(rep.Registry) != 2 || !strings.Contains(rep.Change, "[project_vaults]") && !strings.Contains(rep.Change, "fresh =") {
		t.Errorf("%+v", rep)
	}
	for k, v := range rebindSnapshot(t, home) {
		if before[k] != v {
			t.Errorf("--dry-run changed %s", k)
		}
	}
}

// A clone's dry run checks a scratch tree but records the path the vault will live
// at: the id comes from the scratch, the entry's path is the real one.
func TestBindChecksTheScratchTreeButRegistersTheWrittenPath(t *testing.T) {
	home := rebindEnv(t)
	global := rebindVault(t, filepath.Join(home, "global"))
	scratch := rebindVault(t, filepath.Join(home, "scratch"))
	qid := giveID(t, scratch, "quantum")
	cfg, _ := VaultConfigFilePath()
	rebindWrite(t, cfg, "vault_path = \""+global+"\"\n")
	giveID(t, global, "personal")
	rep, err := BindProjectVaults(BindVaultsRequest{Slugs: []string{"fresh"}, VaultPath: filepath.Join(home, "will-live-here"),
		CheckRoot: scratch, Mode: BindNew, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(rep.Registry, "\n")
	if !strings.Contains(joined, qid) || !strings.Contains(joined, "will-live-here") {
		t.Errorf("the entry carries the scratch's id and the written path:\n%s", joined)
	}
}

func TestBindVerificationFailureRestoresBothTables(t *testing.T) {
	home := rebindEnv(t)
	global := rebindVault(t, filepath.Join(home, "global"))
	target := rebindVault(t, filepath.Join(home, "target"))
	giveID(t, global, "personal")
	giveID(t, target, "target")
	cfg, _ := VaultConfigFilePath()
	pre := "vault_path = \"" + global + "\"\n"
	rebindWrite(t, cfg, pre)
	orig := bindBeforeVerify
	t.Cleanup(func() { bindBeforeVerify = orig })
	realXDG := os.Getenv("XDG_CONFIG_HOME")
	bindBeforeVerify = func() { t.Setenv("XDG_CONFIG_HOME", t.TempDir()) }
	_, err := BindProjectVault(bindNew("fresh", target))
	t.Setenv("XDG_CONFIG_HOME", realXDG)
	if err == nil || !strings.Contains(err.Error(), "was restored to its previous bytes") {
		t.Fatalf("%v", err)
	}
	if got := bindRead(t, cfg); got != pre {
		t.Errorf("both the binding and the registry must be rolled back:\n%s", got)
	}
}

func registryOfConfig(t *testing.T) []RegistryConfigEntry {
	t.Helper()
	st, err := readHostState()
	if err != nil {
		t.Fatal(err)
	}
	return st.Registry
}

// `vp vault migrate-to` runs this before its irreversible delete.
func TestPreflightImplicitRegistrationRefusesWhatTheBindWouldRefuse(t *testing.T) {
	home := rebindEnv(t)
	global := rebindVault(t, filepath.Join(home, "global"))
	quantum := rebindVault(t, filepath.Join(home, "quantum"))
	giveID(t, global, "personal")
	giveID(t, quantum, "quantum")
	clone := copyManifest(t, quantum, rebindVault(t, filepath.Join(home, "clone")))
	cfg, _ := VaultConfigFilePath()
	rebindWrite(t, cfg, "vault_path = \""+global+"\"\n\n[project_vaults]\nearlier = \""+quantum+"\"\n")
	if err := PreflightImplicitRegistration(quantum); err != nil {
		t.Errorf("a bind target that is a known binding target registers fine: %v", err)
	}
	if err := PreflightImplicitRegistration(clone); err == nil || !strings.Contains(err.Error(), "clone of a vault this host already knows") {
		t.Errorf("a clone of a known vault refuses before any delete: %v", err)
	}
	pre := bindRead(t, cfg)
	if bindRead(t, cfg) != pre {
		t.Error("a preflight writes nothing")
	}
	if _, err := os.Stat(cfg + ".bak"); err == nil {
		t.Error("a preflight leaves no .bak")
	}
}
