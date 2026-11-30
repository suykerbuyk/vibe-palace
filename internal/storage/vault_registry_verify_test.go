// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R3 slice 3: open-time verification. A registered vault whose vault.toml no longer
// holds the cached id is refused; vault_path must be the default entry on EVERY tier;
// every refusal wraps ErrVaultBindingRejected.

// vfHost is a registry host: personal (the default), quantum and a third vault, all
// registered with their ids, plus checkouts for each resolution tier.
type vfHost struct {
	*regHost
	personal, quantum, other string
	pid, qid, oid            string
}

func newVFHost(t *testing.T) *vfHost {
	t.Helper()
	h := &vfHost{regHost: newRegHost(t)}
	h.personal = h.vault("personal", "personal", true, "alpha")
	h.quantum = h.vault("quantum", "quantum", true, "gamma")
	h.other = h.vault("other", "other", true)
	h.pid, h.qid, h.oid = vaultID(t, h.personal), vaultID(t, h.quantum), vaultID(t, h.other)
	return h
}

// registry is the full registry config, with bindings appended as given.
func (h *vfHost) registry(vaultPath string, bindings string) string {
	s := "vault_path = \"" + vaultPath + "\"\n\n" +
		regEntry("personal", h.personal, h.pid, "default") +
		regEntry("quantum", h.quantum, h.qid) +
		regEntry("other", h.other, h.oid)
	if bindings != "" {
		s += "[project_vaults]\n" + bindings
	}
	return s
}

// checkout makes a project directory naming slug, with an optional tier-1 override.
func (h *vfHost) checkout(t *testing.T, slug, tier1 string) string {
	t.Helper()
	dir := filepath.Join(h.home, "checkouts", slug)
	if err := os.MkdirAll(filepath.Join(dir, ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".vibe-palace.toml"), []byte("[project]\nname = \""+slug+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if tier1 != "" {
		if err := os.WriteFile(filepath.Join(dir, ".vibe-palace", "local.toml"), []byte("vault_path = \""+tier1+"\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// swap overwrites a vault's manifest identity so it holds another id.
func swapID(t *testing.T, root, id string) {
	t.Helper()
	body := "format = 2\nid = \"" + id + "\"\nname = \"swapped\"\n"
	if err := os.WriteFile(filepath.Join(root, ".vibe-palace", "vault.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func dropID(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, ".vibe-palace", "vault.toml"), []byte("format = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func wantRejected(t *testing.T, what string, err error, contains ...string) {
	t.Helper()
	if !errors.Is(err, ErrVaultBindingRejected) {
		t.Fatalf("%s: want ErrVaultBindingRejected (a hook falls back to the global vault on anything else), got %v", what, err)
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: a refusal must never wrap fs.ErrNotExist", what)
	}
	for _, c := range contains {
		if !strings.Contains(err.Error(), c) {
			t.Errorf("%s: the refusal must say %q, got %v", what, c, err)
		}
	}
}

// F3: vault_path must be the default entry whichever tier would have returned.
// Each tier is paired with a control that resolves the same layout on a host with
// NO [vaults], so the test fails if the check is removed or made tier-3 only.
func TestResolve_VaultPathDisagreeingWithTheDefaultEntryRefusesOnEveryTier(t *testing.T) {
	h := newVFHost(t)
	tier1Co := h.checkout(t, "t1", h.other)
	tier2Co := h.checkout(t, "t2", "")
	tier3Co := h.checkout(t, "t3", "")
	bindings := "t2 = \"" + h.quantum + "\"\n"

	// Control: no [vaults] at all. Every tier resolves.
	h.writeConfig("vault_path = \"" + h.personal + "\"\n\n[project_vaults]\n" + bindings)
	for name, c := range map[string]struct{ dir, want string }{
		"tier 1": {tier1Co, h.other}, "tier 2": {tier2Co, h.quantum}, "tier 3": {tier3Co, h.personal}} {
		if res, err := ResolveVaultBinding(c.dir); err != nil || res.Path != c.want {
			t.Fatalf("control %s: %+v, %v", name, res, err)
		}
	}

	// vault_path now names quantum while the default entry is personal.
	h.writeConfig(h.registry(h.quantum, bindings))
	for name, dir := range map[string]string{"tier 1": tier1Co, "tier 2": tier2Co, "tier 3": tier3Co} {
		_, err := ResolveVaultBinding(dir)
		wantRejected(t, name, err, "is not the default entry", "personal")
	}
	_, _, err := ResolveGlobalVaultPath()
	wantRejected(t, "ResolveGlobalVaultPath", err, "is not the default entry")
	if _, err := OpenVaultGlobalVerified(); !errors.Is(err, ErrVaultBindingRejected) {
		t.Errorf("OpenVaultGlobalVerified must refuse: %v", err)
	}

	// vault_path missing while a registry exists is the same refusal.
	h.writeConfig(strings.Replace(h.registry(h.personal, bindings), "vault_path = \""+h.personal+"\"\n", "", 1))
	for name, dir := range map[string]string{"tier 1": tier1Co, "tier 2": tier2Co, "tier 3": tier3Co} {
		_, err := ResolveVaultBinding(dir)
		wantRejected(t, name+" without vault_path", err, "no vault_path")
	}

	// An invalid registry (two defaults) refuses too.
	h.writeConfig(h.registry(h.personal, bindings) + regEntry("again", h.vault("again", "again", true), "", "default"))
	for name, dir := range map[string]string{"tier 1": tier1Co, "tier 2": tier2Co, "tier 3": tier3Co} {
		_, err := ResolveVaultBinding(dir)
		wantRejected(t, name+" invalid registry", err, "registry is invalid")
	}

	// And the healthy registry resolves every tier exactly as the control did.
	h.writeConfig(h.registry(h.personal, bindings))
	for name, c := range map[string]struct{ dir, want string }{
		"tier 1": {tier1Co, h.other}, "tier 2": {tier2Co, h.quantum}, "tier 3": {tier3Co, h.personal}} {
		if res, err := ResolveVaultBinding(c.dir); err != nil || res.Path != c.want {
			t.Errorf("healthy %s: %+v, %v", name, res, err)
		}
	}
}

// A swapped mount: the vault at a registered path now holds a different id.
func TestResolve_SwappedMountIsRefusedAtEveryTier(t *testing.T) {
	h := newVFHost(t)
	tier1Co := h.checkout(t, "t1", h.other)
	tier2Co := h.checkout(t, "t2", "")
	tier3Co := h.checkout(t, "t3", "")
	h.writeConfig(h.registry(h.personal, "t2 = \""+h.quantum+"\"\n"))

	// tier 3 uses the default vault: swap it.
	swapID(t, h.personal, idB)
	_, err := ResolveVaultBinding(tier3Co)
	wantRejected(t, "tier 3", err, "swapped mount", h.pid, idB)
	_, _, err = ResolveGlobalVaultPath()
	wantRejected(t, "ResolveGlobalVaultPath", err, "swapped mount")
	if _, err := OpenVaultGlobalVerified(); !errors.Is(err, ErrVaultBindingRejected) {
		t.Errorf("OpenVaultGlobalVerified must refuse a swapped default: %v", err)
	}
	// The raw opener still opens it: it is for the log attach and the diagnostics.
	if v, err := OpenVaultGlobal(); err != nil || v.Root != h.personal {
		t.Errorf("OpenVaultGlobal (raw) = %v, %v", v, err)
	}
	// A project that resolves elsewhere does not consult the default's identity: the
	// check is per resolved root, so tiers 1 and 2 still work while only the default
	// is swapped.
	if res, err := ResolveVaultBinding(tier2Co); err != nil || res.Path != h.quantum {
		t.Errorf("tier 2 with a swapped DEFAULT: %+v, %v", res, err)
	}
	swapID(t, h.personal, h.pid) // restore

	// tier 2: the bound vault is swapped.
	swapID(t, h.quantum, idB)
	_, err = ResolveVaultBinding(tier2Co)
	wantRejected(t, "tier 2", err, "swapped mount", h.qid)
	swapID(t, h.quantum, h.qid)

	// tier 1: the override points at a registered vault that is swapped.
	swapID(t, h.other, idB)
	_, err = ResolveVaultBinding(tier1Co)
	wantRejected(t, "tier 1", err, "swapped mount", h.oid)
	swapID(t, h.other, h.oid)

	// Restored: all three resolve.
	for _, d := range []string{tier1Co, tier2Co, tier3Co} {
		if _, err := ResolveVaultBinding(d); err != nil {
			t.Errorf("%s after the restore: %v", d, err)
		}
	}
}

// A lost id: the manifest no longer carries the id the registry cached. Refused,
// with the interim repair (restore vault.toml from git) in the message.
func TestResolve_ALostIDIsRefusedWithTheInterimRepair(t *testing.T) {
	h := newVFHost(t)
	co := h.checkout(t, "t3", "")
	h.writeConfig(h.registry(h.personal, ""))
	dropID(t, h.personal)
	_, err := ResolveVaultBinding(co)
	wantRejected(t, "a dropped id", err, "carries no id now", "git checkout", "vault.toml", "vault-register-adopt-id")
	// An unreadable manifest is refused as well.
	if err := os.WriteFile(filepath.Join(h.personal, ".vibe-palace", "vault.toml"), []byte("format = [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = ResolveVaultBinding(co)
	wantRejected(t, "an unreadable manifest", err, "cannot be read")
}

func TestResolve_WhatIsNotCheckedIsNotRefused(t *testing.T) {
	h := newVFHost(t)
	co := h.checkout(t, "t2", "")
	// An entry that caches no id: nothing says what the vault should hold.
	h.writeConfig("vault_path = \"" + h.personal + "\"\n\n" + regEntry("personal", h.personal, "", "default") +
		regEntry("quantum", h.quantum, "") + "[project_vaults]\nt2 = \"" + h.quantum + "\"\n")
	swapID(t, h.quantum, idB)
	if res, err := ResolveVaultBinding(co); err != nil || res.Path != h.quantum {
		t.Errorf("an entry with no cached id is not verified: %+v, %v", res, err)
	}
	// A binding target that is not registered is not verified either.
	h.writeConfig("vault_path = \"" + h.personal + "\"\n\n" + regEntry("personal", h.personal, h.pid, "default") +
		"[project_vaults]\nt2 = \"" + h.quantum + "\"\n")
	if res, err := ResolveVaultBinding(co); err != nil || res.Path != h.quantum {
		t.Errorf("an unregistered binding target is not verified: %+v, %v", res, err)
	}
}

// A mirror is never a routing target, even by a hand-edited binding or override.
func TestResolve_AMirrorTargetIsRefused(t *testing.T) {
	h := newVFHost(t)
	mirror := h.clone(h.quantum, "quantum-mirror")
	co2 := h.checkout(t, "t2", "")
	co1 := h.checkout(t, "t1", mirror)
	cfg := h.registry(h.personal, "") + regEntry("quantum-mirror", mirror, h.qid, "mirror")
	h.writeConfig(strings.Replace(cfg, "[project_vaults]\n", "", 1) + "[project_vaults]\nt2 = \"" + mirror + "\"\n")
	_, err := ResolveVaultBinding(co2)
	wantRejected(t, "tier 2 mirror", err, "mirror", "never a routing")
	_, err = ResolveVaultBinding(co1)
	wantRejected(t, "tier 1 mirror", err, "mirror")
}

// Done-definition: no registry write from a hook, MCP startup or any read path.
func TestResolve_NoReadPathWritesTheConfig(t *testing.T) {
	h := newVFHost(t)
	cos := []string{h.checkout(t, "t1", h.other), h.checkout(t, "t2", ""), h.checkout(t, "t3", "")}
	h.writeConfig(h.registry(h.personal, "t2 = \""+h.quantum+"\"\n"))
	before := hashEveryFile(t, h.home)
	st, _ := os.Stat(h.cfg)
	for i := 0; i < 2; i++ {
		for _, c := range cos {
			if _, err := ResolveVaultBinding(c); err != nil {
				t.Fatal(err)
			}
			if _, _, err := ResolveVaultPath(c); err != nil {
				t.Fatal(err)
			}
		}
		_, _, _ = ResolveGlobalVaultPath()
		_, _ = OpenVaultGlobalVerified()
		_, _ = DeriveHostRegistry()
		_, _ = BuildProjectVaultSnapshot(context.Background())
		_ = CheckVaultBinding(h.personal, cos[2])
	}
	if d := diffHashes(before, hashEveryFile(t, h.home)); len(d) != 0 {
		t.Errorf("a read path wrote: %v", d)
	}
	// A refusing host writes nothing either.
	swapID(t, h.personal, idB)
	before2 := hashEveryFile(t, h.home)
	_, _ = ResolveVaultBinding(cos[2])
	_, _, _ = ResolveGlobalVaultPath()
	_, _ = BuildProjectVaultSnapshot(context.Background())
	if d := diffHashes(before2, hashEveryFile(t, h.home)); len(d) != 0 {
		t.Errorf("a refusing read path wrote: %v", d)
	}
	if st2, _ := os.Stat(h.cfg); !st2.ModTime().Equal(st.ModTime()) {
		t.Error("the config's mtime moved")
	}
	if _, err := os.Stat(h.cfg + ".bak"); err == nil {
		t.Error("a read path left a .bak")
	}
}

// A swapped DEFAULT fails an MCP server's startup snapshot closed (it refuses every
// write until the host is reloaded), rather than routing through the wrong vault.
func TestSnapshotFailsClosedOnASwappedDefault(t *testing.T) {
	h := newVFHost(t)
	h.writeConfig(h.registry(h.personal, "t2 = \""+h.quantum+"\"\n"))
	if _, err := BuildProjectVaultSnapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	swapID(t, h.personal, idB)
	if snap, err := BuildProjectVaultSnapshot(context.Background()); err == nil || !errors.Is(err, ErrVaultBindingRejected) {
		t.Errorf("want an unbuilt snapshot and ErrVaultBindingRejected, got %+v, %v", snap, err)
	}
}

// Every constructor of a registry refusal wraps the sentinel.
func TestRegistryRefusalsAllWrapTheSentinel(t *testing.T) {
	for name, err := range map[string]error{
		"invariant: no default": checkRegistryInvariant(hostState{CfgPath: "cfg", VaultPathRaw: "/v",
			Registry: []RegistryConfigEntry{{Label: "a", Path: "/v"}}}),
		"invariant: no vault_path": checkRegistryInvariant(hostState{CfgPath: "cfg",
			Registry: []RegistryConfigEntry{{Label: "a", Path: "/v", Default: true}}}),
		"invariant: disagree": checkRegistryInvariant(hostState{CfgPath: "cfg", VaultPathRaw: "/w",
			Registry: []RegistryConfigEntry{{Label: "a", Path: "/v", Default: true}}}),
		"mirror target": verifyAgainstRegistry(hostState{CfgPath: "cfg", Registry: []RegistryConfigEntry{
			{Label: "a", Path: "/v", Default: true, ID: idA}, {Label: "m", Path: "/m", Mirror: true, ID: idA}}}, "/m"),
		"unreadable manifest": verifyAgainstRegistry(hostState{CfgPath: "cfg", Registry: []RegistryConfigEntry{
			{Label: "a", Path: "/does/not/exist", Default: true, ID: idA}}}, "/does/not/exist"),
	} {
		if !errors.Is(err, ErrVaultBindingRejected) || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := checkRegistryInvariant(hostState{}); err != nil {
		t.Errorf("no [vaults] is inert: %v", err)
	}
	if err := verifyAgainstRegistry(hostState{}, "/anything"); err != nil {
		t.Errorf("no [vaults] is inert: %v", err)
	}
}

// With no [vaults], neither check reads anything: the cost the hook pays is zero.
func TestChecksAreInertAndReadNothingWithoutAVaultsTable(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	h.writeConfig("vault_path = \"" + a + "\"\n")
	// Remove the vault: a check that touched it would error.
	if err := os.RemoveAll(a); err != nil {
		t.Fatal(err)
	}
	st, err := hostStateOnce()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRegistryInvariant(st); err != nil {
		t.Error(err)
	}
	if err := verifyAgainstRegistry(st, a); err != nil {
		t.Error(err)
	}
}

// BenchmarkResolveWithRegistry is the plan's cost number for open-time verification:
// a registry of five vaults, resolved on each tier, against the same host with no
// registry. The Codex hook has a 3 second ceiling.
func BenchmarkResolveWithRegistry(b *testing.B) {
	home := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	cfgPath, err := VaultConfigFilePath()
	if err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		b.Fatal(err)
	}
	var roots, ids []string
	for i, n := range []string{"v1", "v2", "v3", "v4", "v5"} {
		root := filepath.Join(home, "vaults", n)
		if err := os.MkdirAll(filepath.Join(root, ".vibe-palace"), 0o755); err != nil {
			b.Fatal(err)
		}
		id := []string{idA, idB, "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555"}[i]
		if err := os.WriteFile(filepath.Join(root, ".vibe-palace", "vault.toml"), []byte("format = 2\nid = \""+id+"\"\nname = \""+n+"\"\n"), 0o644); err != nil {
			b.Fatal(err)
		}
		roots, ids = append(roots, root), append(ids, id)
	}
	co := filepath.Join(home, "co")
	if err := os.MkdirAll(co, 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(co, ".vibe-palace.toml"), []byte("[project]\nname = \"p\"\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	plain := "vault_path = \"" + roots[0] + "\"\n\n[project_vaults]\np = \"" + roots[4] + "\"\n"
	reg := "vault_path = \"" + roots[0] + "\"\n\n"
	for i, r := range roots {
		fl := []string{}
		if i == 0 {
			fl = append(fl, "default")
		}
		reg += regEntry("v"+string(rune('1'+i)), r, ids[i], fl...)
	}
	reg += "[project_vaults]\np = \"" + roots[4] + "\"\n"
	for name, cfg := range map[string]string{"no-registry": plain, "five-entry-registry": reg} {
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
			b.Fatal(err)
		}
		b.Run(name+"/tier2-bound", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := ResolveVaultBinding(co); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(name+"/global-only", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, _, err := ResolveGlobalVaultPath(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// The per-project router (`--project <slug>`, and the MCP per-request router) reads
// the startup snapshot, not ResolveVaultBinding: a swapped or mirror binding target
// is a known-but-broken binding there, so routing refuses it.
func TestSnapshotMarksASwappedOrMirrorBindingTargetBroken(t *testing.T) {
	h := newVFHost(t)
	mirror := h.clone(h.quantum, "quantum-mirror")
	h.writeConfig(h.registry(h.personal, "") + regEntry("quantum-mirror", mirror, h.qid, "mirror") +
		"[project_vaults]\nt2 = \"" + h.quantum + "\"\nt3 = \"" + mirror + "\"\n")
	snap, err := BuildProjectVaultSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RouteSlug("t2", h.personal, snap); err != nil {
		t.Errorf("a healthy bound vault routes: %v", err)
	}
	if _, err := RouteSlug("t3", h.personal, snap); err == nil || !strings.Contains(err.Error(), "mirror") {
		t.Errorf("a mirror binding target must not route: %v", err)
	}
	swapID(t, h.quantum, idB)
	snap, err = BuildProjectVaultSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RouteSlug("t2", h.personal, snap); err == nil || !strings.Contains(err.Error(), "swapped mount") {
		t.Errorf("a swapped binding target must not route: %v", err)
	}
}
