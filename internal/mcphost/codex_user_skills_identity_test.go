// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcphost

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// F4 (ADR-018): installUserSkills populates ~/.agents/skills from the default
// vault's commands and personas, which is a host write, so it opens the default
// through the VERIFYING reader. When the registry refuses the vault (a swapped
// mount), it writes nothing and says why.

func hashTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			t.Fatal(rerr)
		}
		sum := sha256.Sum256(b)
		rel, _ := filepath.Rel(root, p)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	return out
}

func sameTree(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	var ka []string
	for k := range a {
		ka = append(ka, k)
	}
	sort.Strings(ka)
	for _, k := range ka {
		if a[k] != b[k] {
			return false
		}
	}
	return true
}

func TestInstallUserSkillsRefusesAVaultWhoseIDDoesNotMatchTheRegistry(t *testing.T) {
	home := t.TempDir()
	cfgHome := filepath.Join(home, ".config")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	vault := filepath.Join(home, "vault")
	if err := os.MkdirAll(filepath.Join(vault, ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, ".vibe-palace", "vault.toml"), []byte("format = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := surface.EnsureVaultIdentity(vault, "personal")
	if err != nil {
		t.Fatal(err)
	}
	cfg := "vault_path = \"" + vault + "\"\n\n[vaults.personal]\npath = \"" + vault + "\"\nid = \"" + m.ID + "\"\ndefault = true\n"
	if err := os.MkdirAll(filepath.Join(cfgHome, "vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgHome, "vibe-palace", "config.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(home, ".agents", "skills")
	if err := os.MkdirAll(filepath.Join(skills, "mine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skills, "mine", "SKILL.md"), []byte("the operator's own skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := &CodexHost{homeDir: func() (string, error) { return home, nil }}

	// Control: the id matches, and user skills are installed.
	before := hashTree(t, skills)
	var out bytes.Buffer
	h.installUserSkills(&out)
	installed := hashTree(t, skills)
	if sameTree(before, installed) || len(installed) <= len(before) {
		t.Fatalf("control: a matching id must install skills (%d files before, %d after)\n%s", len(before), len(installed), out.String())
	}

	// A fresh skills dir, then the vault is swapped: nothing is written.
	if err := os.RemoveAll(skills); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(skills, "mine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skills, "mine", "SKILL.md"), []byte("the operator's own skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, ".vibe-palace", "vault.toml"),
		[]byte("format = 2\nid = \"99999999-9999-4999-8999-999999999999\"\nname = \"swapped\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before = hashTree(t, skills)
	out.Reset()
	h.installUserSkills(&out)
	if after := hashTree(t, skills); !sameTree(before, after) {
		t.Errorf("a refused default vault must leave user skills unchanged:\nbefore %v\nafter  %v", before, after)
	}
	if !strings.Contains(out.String(), "was refused") || !strings.Contains(out.String(), "swapped mount") {
		t.Errorf("the operator must be told why:\n%s", out.String())
	}
}
