// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// R3 slice 1: the explicit [vaults.<label>] registry is READ and DERIVED, never
// written, and no resolution path reads it yet.

const (
	idA = "11111111-1111-4111-8111-111111111111"
	idB = "22222222-2222-4222-8222-222222222222"
)

func vaultID(t *testing.T, root string) string {
	t.Helper()
	m, err := surface.ReadVaultManifest(root)
	if err != nil || m.ID == "" {
		t.Fatalf("vault %s has no id (%v)", root, err)
	}
	return m.ID
}

func regEntry(label, path, id string, flags ...string) string {
	s := "[vaults." + label + "]\npath = \"" + path + "\"\n"
	if id != "" {
		s += "id = \"" + id + "\"\n"
	}
	for _, f := range flags {
		s += f + " = true\n"
	}
	return s + "\n"
}

func TestParseVaultRegistry_ValidAndForwardCompatible(t *testing.T) {
	data := "vault_path = \"/v/a\"\n\n" +
		"[vaults.personal]\npath = \"/v/a\"\nid = \"" + idA + "\"\ndefault = true\nfuture_key = [1, 2]\n\n" +
		"[vaults.quantum-mirror]\npath = \"~/q\"\nid = \"" + idB + "\"\nmirror = true\n"
	got, vp, err := parseVaultRegistry("cfg", []byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if vp != "/v/a" {
		t.Errorf("vault_path = %q", vp)
	}
	if len(got) != 2 || got[0].Label != "personal" || got[1].Label != "quantum-mirror" {
		t.Fatalf("entries not sorted by label: %+v", got)
	}
	if !got[0].Default || got[0].Mirror || got[0].ID != idA || got[0].Path != "/v/a" {
		t.Errorf("personal = %+v", got[0])
	}
	if !got[1].Mirror || got[1].Default || got[1].Path != "~/q" {
		t.Errorf("mirror = %+v (the path must stay as written)", got[1])
	}
}

func TestParseVaultRegistry_AbsentAndEmpty(t *testing.T) {
	for name, data := range map[string]string{"no table": "vault_path = \"/v\"\n", "empty table": "[vaults]\n"} {
		got, _, err := parseVaultRegistry("cfg", []byte(data))
		if err != nil || len(got) != 0 {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// Every structural refusal must wrap ErrVaultBindingRejected: `vp hook` falls back
// to the global vault on any OTHER resolution error (ADR-018 Decision 8).
func TestParseVaultRegistry_RefusalsWrapTheBindingSentinel(t *testing.T) {
	cases := map[string]string{
		"vaults is not a table": "vaults = 3\n",
		"case-only collision":   "[Vaults.x]\npath = \"/v\"\n",
		"label not a slug":      "[vaults.\"Bad Label\"]\npath = \"/v\"\n",
		"entry is not a table":  "[vaults]\nx = 3\n",
		"no path":               "[vaults.x]\nid = \"" + idA + "\"\n",
		"empty path":            "[vaults.x]\npath = \"  \"\n",
		"path not a string":     "[vaults.x]\npath = 3\n",
		"relative path":         "[vaults.x]\npath = \"rel/vault\"\n",
		"id not a string":       "[vaults.x]\npath = \"/v\"\nid = 3\n",
		"id not a uuid":         "[vaults.x]\npath = \"/v\"\nid = \"abc\"\n",
		"id not a v4 uuid":      "[vaults.x]\npath = \"/v\"\nid = \"11111111-1111-1111-8111-111111111111\"\n",
		"default not a boolean": "[vaults.x]\npath = \"/v\"\ndefault = \"yes\"\n",
		"mirror not a boolean":  "[vaults.x]\npath = \"/v\"\nmirror = 1\n",
	}
	for name, data := range cases {
		_, _, err := parseVaultRegistry("cfg", []byte(data))
		if !errors.Is(err, ErrVaultBindingRejected) {
			t.Errorf("%s: want ErrVaultBindingRejected, got %v", name, err)
		}
		if errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: a refusal must never wrap fs.ErrNotExist (callers read that as 'no config')", name)
		}
	}
	// Bytes that are not TOML are the other sentinel, as for [project_vaults].
	if _, _, err := parseVaultRegistry("cfg", []byte("vault_path = [\n")); !errors.Is(err, ErrHostConfigUnreadable) {
		t.Errorf("unparseable: want ErrHostConfigUnreadable, got %v", err)
	}
}

func TestRegistryInvariantViolations(t *testing.T) {
	e := func(label, path, id string, def, mirror bool) RegistryConfigEntry {
		return RegistryConfigEntry{Label: label, Path: path, ID: id, Default: def, Mirror: mirror}
	}
	codes := func(vs []RegistryViolation) []string {
		var out []string
		for _, v := range vs {
			out = append(out, v.Code)
		}
		return out
	}
	cases := []struct {
		name    string
		entries []RegistryConfigEntry
		want    []string
	}{
		{"empty registry is valid", nil, nil},
		{"one default entry", []RegistryConfigEntry{e("a", "/a", idA, true, false)}, nil},
		{"id-less default is valid", []RegistryConfigEntry{e("a", "/a", "", true, false)}, nil},
		{"primary, mirror and another vault", []RegistryConfigEntry{
			e("a", "/a", idA, true, false), e("a-m", "/am", idA, false, true), e("b", "/b", idB, false, false)}, nil},
		{"no default", []RegistryConfigEntry{e("a", "/a", idA, false, false)}, []string{InvariantRegistryInvalid}},
		{"two defaults", []RegistryConfigEntry{e("a", "/a", idA, true, false), e("b", "/b", idB, true, false)}, []string{InvariantRegistryInvalid}},
		{"mirror default", []RegistryConfigEntry{e("a", "/a", idA, false, false), e("m", "/m", idA, true, true)},
			[]string{InvariantRegistryInvalid}},
		{"mirror without an id", []RegistryConfigEntry{e("a", "/a", idA, true, false), e("m", "/m", "", false, true)},
			[]string{InvariantRegistryInvalid}},
		{"mirror whose id no primary caches", []RegistryConfigEntry{e("a", "/a", idA, true, false), e("m", "/m", idB, false, true)},
			[]string{InvariantRegistryInvalid}},
		{"two primaries for one id", []RegistryConfigEntry{e("a", "/a", idA, true, false), e("b", "/b", idA, false, false)},
			[]string{InvariantTwoPrimaries}},
		{"two entries on one root", []RegistryConfigEntry{e("a", "/a", idA, true, false), e("b", "/a/", idB, false, false)},
			[]string{InvariantRegistryInvalid}},
	}
	for _, c := range cases {
		got := codes(registryInvariantViolations(c.entries))
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestReadHostState_OneReadParsesBothTables(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	body := "vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, vaultID(t, a), "default") +
		"[project_vaults]\ngamma = \"" + b + "\"\n"
	h.writeConfig(body)
	st, err := readHostState()
	if err != nil {
		t.Fatal(err)
	}
	if string(st.Bytes) != body || st.CfgPath != h.cfg {
		t.Errorf("state must carry the exact bytes and path it parsed")
	}
	if st.Bindings["gamma"] != b || len(st.Registry) != 1 || st.VaultPathRaw != a {
		t.Errorf("state = %+v", st)
	}
}

func TestReadHostState_AbsentConfigIsEmptyNotCreated(t *testing.T) {
	h := newRegHost(t)
	st, err := readHostState()
	if err != nil || st.Bytes != nil || len(st.Registry) != 0 || len(st.Bindings) != 0 {
		t.Fatalf("%+v, %v", st, err)
	}
	if _, err := os.Lstat(h.cfg); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("reading must not create the config: %v", err)
	}
}

func TestReadHostState_MalformedVaultsIsRejectedNotUnreadable(t *testing.T) {
	h := newRegHost(t)
	h.writeConfig("vault_path = \"/v\"\n[vaults.x]\npath = \"rel\"\n")
	if _, err := readHostState(); !errors.Is(err, ErrVaultBindingRejected) {
		t.Fatalf("want ErrVaultBindingRejected, got %v", err)
	}
}

// A malformed [vaults] table is refused by every resolver (ErrVaultBindingRejected,
// so a hook captures nothing), but not by the config loader, which has never read
// the table: unrelated readers of the config keep working.
func TestMalformedVaultsTableIsRefusedByResolutionButNotByTheConfigLoader(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	h.writeConfig("vault_path = \"" + a + "\"\n\n[vaults.x]\npath = \"rel\"\ndefault = 3\n")
	if _, _, err := ResolveGlobalVaultPath(); !errors.Is(err, ErrVaultBindingRejected) {
		t.Errorf("ResolveGlobalVaultPath: want ErrVaultBindingRejected, got %v", err)
	}
	proj := t.TempDir()
	if err := os.WriteFile(filepath.Join(proj, ".vibe-palace.toml"), []byte("[project]\nname = \"alpha\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveVaultBinding(proj); !errors.Is(err, ErrVaultBindingRejected) {
		t.Errorf("ResolveVaultBinding: want ErrVaultBindingRejected, got %v", err)
	}
	if _, err := NewVault(a).LoadConfig(""); err != nil {
		t.Fatalf("LoadConfig must ignore [vaults]: %v", err)
	}
	if root, err := VaultRoot(h.cfg); err != nil || root != a {
		t.Errorf("the raw reader still answers: %q, %v", root, err)
	}
}

// The mixed-fleet claim, in-repo: an older binary decodes the global config into
// a struct that has no `vaults` field and reads vault_path. This freezes that
// decode shape, so a future change to the real structs cannot make the test
// vacuous, and shows [vaults.*] and schema 1.3 change nothing for it.
func TestOlderReaderIgnoresTheVaultsTable(t *testing.T) {
	type oldConfig struct {
		Meta struct {
			VersionMajor int `toml:"version_major"`
			VersionMinor int `toml:"version_minor"`
		} `toml:"meta"`
		VaultPath     string            `toml:"vault_path"`
		ProjectVaults map[string]string `toml:"project_vaults"`
	}
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	body := "vault_path = \"" + a + "\"\n\n[meta]\nversion_major = 1\nversion_minor = 3\n\n" +
		regEntry("personal", a, vaultID(t, a), "default") + "[project_vaults]\nx = \"" + a + "\"\n"
	h.writeConfig(body)
	var old oldConfig
	if _, err := toml.DecodeFile(h.cfg, &old); err != nil {
		t.Fatal(err)
	}
	if old.VaultPath != a || old.ProjectVaults["x"] != a || old.Meta.VersionMajor != 1 {
		t.Errorf("an old reader lost something: %+v", old)
	}
	// The real readers of this binary agree.
	if root, err := VaultRoot(h.cfg); err != nil || root != a {
		t.Errorf("VaultRoot = %q, %v", root, err)
	}
	if err := checkConfigVersion(h.cfg, tomlMeta{VersionMajor: 1, VersionMinor: 3}); err != nil {
		t.Errorf("minor 3 must be accepted: %v", err)
	}
}
