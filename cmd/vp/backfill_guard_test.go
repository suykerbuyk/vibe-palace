// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// Task backfill-refuses-over-a-cached-registry-id, the CLI half: a plain
// `vp vault id --backfill` and `vp init` refuse to mint an id for a vault the host
// registry caches an id for, and write nothing (no marker, manifest, stamp, commit
// or push; the refusal is reached under the root lock after read-only probes).

// stableHome drops the root lock's sidecar and the dispatcher's cache.
func stableHome(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if strings.Contains(k, ".vp-locks") || strings.HasPrefix(k, ".cache") {
			continue
		}
		out[k] = v
	}
	return out
}

func remoteTip(t *testing.T, h *adoptHost) string {
	t.Helper()
	return strings.TrimSpace(gitInVault(t, filepath.Join(h.home, "remotes", "origin.git"), "rev-parse", "main"))
}

func TestVaultIDBackfill_RefusesOverACachedRegistryID(t *testing.T) {
	h := newAdoptHost(t)
	homeBefore := hashHome(t, h.home) // every file under the host: vault, marker, stamp, remote, config
	headBefore := strings.TrimSpace(gitInVault(t, h.root, "rev-parse", "HEAD"))
	tipBefore := remoteTip(t, h)
	assertUntouched := func(when string) {
		t.Helper()
		if !mapsEqual(stableHome(homeBefore), stableHome(hashHome(t, h.home))) {
			after := hashHome(t, h.home)
			for k, v := range after {
				// The root lock's sidecar (excluded by the cleanliness proof) and the
				// dispatcher's own cache are not vault state.
				if strings.Contains(k, ".vp-locks") || strings.HasPrefix(k, ".cache") {
					continue
				}
				if homeBefore[k] != v {
					t.Errorf("%s: %s changed or appeared", when, k)
				}
			}
		}
		if got := strings.TrimSpace(gitInVault(t, h.root, "rev-parse", "HEAD")); got != headBefore || remoteTip(t, h) != tipBefore {
			t.Errorf("%s: HEAD or the remote tip moved", when)
		}
	}

	code, out, errOut := dispatchReal(t, "vault", "id", "--backfill", "--name", "personal", "--dry-run", "--vault", h.root)
	if code != cli.ExitUser || !strings.Contains(out+errOut, h.id) || !strings.Contains(out+errOut, "--adopt-id --dry-run") {
		t.Fatalf("dry run: exit %d\n%s\n%s", code, out, errOut)
	}
	assertUntouched("dry run")

	code, out, errOut = dispatchReal(t, "vault", "id", "--backfill", "--name", "personal", "--dry-run", "--json", "--vault", h.root)
	// The registry check on --vault refuses before a plan exists, so there is no
	// JSON document; the refusal is on stderr.
	if code != cli.ExitUser || out != "" || !strings.Contains(errOut, h.id) {
		t.Fatalf("dry run --json: exit %d\n%s\n%s", code, out, errOut)
	}
	assertUntouched("dry run --json")

	code, out, errOut = dispatchReal(t, "vault", "id", "--backfill", "--name", "personal", "--expect", "v1:0000000000000000", "--vault", h.root)
	if code != cli.ExitUser || !strings.Contains(out+errOut, "--adopt-id --dry-run") {
		t.Fatalf("real run: exit %d\n%s\n%s", code, out, errOut)
	}
	assertUntouched("real run")
}

func TestInitConverge_RefusesOverACachedRegistryID(t *testing.T) {
	for _, name := range []string{"personal", ""} {
		t.Run("vault-name "+name, func(t *testing.T) {
			initTestEnv(t, true)
			vault, bares := idlessVault(t, 12)
			// The host registry caches an id for this path; the vault lost its own.
			id := surface.NewVaultID()
			cfg := cfgPathT(t)
			if err := os.WriteFile(cfg, []byte("vault_path = \""+vault+"\"\n\n[vaults.personal]\npath = \""+vault+"\"\nid = \""+id+"\"\ndefault = true\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			proj := newProject(t)
			before := snapshot(t, cfg, vault, proj)
			headBefore := strings.TrimSpace(gitIn(t, vault, "rev-parse", "HEAD"))
			tipBefore := strings.TrimSpace(gitIn(t, bares["origin"], "rev-parse", "main"))

			args := []string{proj, "--name", "p", "--vault-path", vault}
			if name != "" {
				args = append(args, "--vault-name", name)
			}
			code, out := runInit(t, args...)
			if code != cli.ExitUser {
				t.Fatalf("exit %d\n%s", code, out)
			}
			for _, want := range []string{"Vault identity", id, "--adopt-id --dry-run", "nothing was written"} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if snapshot(t, cfg, vault, proj) != before {
				t.Errorf("a refused init wrote something:\n%s", out)
			}
			if _, err := os.Stat(filepath.Join(vault, ".vibe-palace", "lifecycle")); err == nil {
				t.Error("a lifecycle marker directory appeared")
			}
			if m, _ := surface.ReadVaultManifest(vault); m.ID != "" {
				t.Error("an id was written")
			}
			if strings.TrimSpace(gitIn(t, vault, "rev-parse", "HEAD")) != headBefore ||
				strings.TrimSpace(gitIn(t, bares["origin"], "rev-parse", "main")) != tipBefore {
				t.Error("HEAD or the remote tip moved")
			}
		})
	}
}
