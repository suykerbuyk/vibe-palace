// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/vplog"
)

// R4c (route-through-the-registry): hooks resolve from the cwd alone and NEVER
// enumerate vaults. Discovery (R4a) belongs to the startup routing snapshot; the Claude
// hook (cmd_hook.go) and Codex SessionEnd (internal/codexhook/session_end.go) must not
// reach it. These tests install a spy on the discovery seams that FAILS the test when a
// probe or an inventory pass runs, and drive both hooks for every startup tier on a
// host whose registry holds several vaults.

// failOnDiscovery makes any discovery probe or inventory pass fail the test.
func failOnDiscovery(t *testing.T) {
	t.Helper()
	restore := storage.SpyDiscoveryForTest(
		func(p string) { t.Errorf("a hook enumerated vaults: discovery probed %s", p) },
		func(p string) { t.Errorf("a hook enumerated vaults: discovery listed %s", p) },
	)
	t.Cleanup(restore)
}

// r4cTierCwd builds the "qa" checkout for a startup tier and returns its cwd, the
// [project_vaults] block, and the vault the cwd resolves to (personal is the default).
func (e *regHookEnv) r4cTierCwd(t *testing.T, tier string) (cwd, bindings, want string) {
	t.Helper()
	cwd = filepath.Join(e.tmp, "r4c-"+tier)
	writeTestFile(t, filepath.Join(cwd, ".vibe-palace.toml"), "[project]\nname = \"qa\"\n")
	want = e.personal
	switch tier {
	case "tier1": // the checkout's own vault_path, which a registry requires to be the default entry
		writeTestFile(t, filepath.Join(cwd, ".vibe-palace", "local.toml"), "vault_path = \""+e.personal+"\"\n")
	case "tier2":
		bindings, want = "qa = \""+e.quantum+"\"\n", e.quantum
	}
	return cwd, bindings, want
}

// writeR4cConfig registers personal (default), quantum and other as primaries. With a
// mirrorRoot, it also registers that root as a mirror of "other" (same cached id).
func (e *regHookEnv) writeR4cConfig(t *testing.T, bindings, mirrorRoot string) {
	t.Helper()
	cfg := "vault_path = \"" + e.personal + "\"\n\n" + hookEntry("personal", e.personal, e.pid, "default") +
		hookEntry("quantum", e.quantum, e.qid) + hookEntry("other", e.other, e.oid)
	if mirrorRoot != "" {
		cfg += hookEntry("other-mirror", mirrorRoot, e.oid, "mirror")
	}
	if bindings != "" {
		cfg += "[project_vaults]\n" + bindings
	}
	writeTestFile(t, e.cfg, cfg)
}

// runBothHooks runs the Claude Stop hook and the Codex SessionEnd hook for cwd and
// returns the Codex stdout (its success line names the archive).
func (e *regHookEnv) runBothHooks(t *testing.T, cwd string) string {
	t.Helper()
	// preRun builds the hook/guard snapshot for both commands before the handler runs
	// (main.go); this test calls the handlers directly, so do that step here too, with the
	// previous snapshot restored afterwards.
	t.Cleanup(storage.SetActiveProjectVaultSnapshot(storage.ProjectVaultSnapshot{}))
	installProjectVaultSnapshot(&cli.Command{Name: "hook"})
	installProjectVaultSnapshot(&cli.Command{Name: "codex hook session-end"})
	writePayloadStdin(t, map[string]string{"hook_event_name": "Stop", "session_id": "r4c-claude", "cwd": cwd})
	if code := runHook(cli.BuildInfo{Version: "test"}); code != cli.ExitOK {
		t.Errorf("Claude hook exit %d, want ExitOK", code)
	}
	codexEventStdin(t, "r4c-codex", cwd, codexTranscript(t, []byte("{\"codex_record\":\"x\"}\n")))
	var out, errb bytes.Buffer
	if code := runCodexSessionEnd(cli.BuildInfo{Version: "test"}, os.Stdin, &out, &errb); code != cli.ExitOK {
		t.Errorf("Codex SessionEnd exit %d, want ExitOK; stderr=%s", code, errb.String())
	}
	vplog.Close()
	return out.String()
}

// Done-definition (R4c 1): on a multi-vault host the hooks never probe or list a vault,
// for startup tiers 1, 2 and 3, and the capture still lands in the cwd's resolved vault.
func TestR4c_HooksNeverEnumerateVaults_EveryTier(t *testing.T) {
	for _, tier := range []string{"tier1", "tier2", "tier3"} {
		t.Run(tier, func(t *testing.T) {
			e := newRegHookEnv(t)
			cwd, bindings, want := e.r4cTierCwd(t, tier)
			e.writeR4cConfig(t, bindings, "")
			testutil.InitProject(t, want, "qa")
			failOnDiscovery(t)

			out := e.runBothHooks(t, cwd)
			if !strings.Contains(out, "archived:") || !strings.Contains(out, want) {
				t.Errorf("the capture did not land in the cwd's resolved vault %s: %q", want, out)
			}
			for _, v := range e.vaults() {
				if v == want {
					continue
				}
				if ents, err := os.ReadDir(filepath.Join(v, "Projects")); err == nil && len(ents) > 0 {
					t.Errorf("a hook wrote into %s, not the resolved vault %s", v, want)
				}
			}
		})
	}
}

// Done-definition (R4c 2): a slug held by two primaries, or only by a mirror, captures
// into the cwd's resolved vault exactly as it would without the other holder. Discovery
// would refuse these for a routed request; a hook is never rerouted or refused by it.
func TestR4c_DiscoveryCannotRerouteOrRefuseAHook(t *testing.T) {
	t.Run("slug held by two primaries", func(t *testing.T) {
		for _, tier := range []string{"tier1", "tier2", "tier3"} {
			t.Run(tier, func(t *testing.T) {
				e := newRegHookEnv(t)
				cwd, bindings, want := e.r4cTierCwd(t, tier)
				e.writeR4cConfig(t, bindings, "")
				testutil.InitProject(t, want, "qa")
				for _, v := range []string{e.personal, e.quantum} { // both primaries hold qa
					if v != want {
						testutil.InitProject(t, v, "qa")
					}
				}
				failOnDiscovery(t)
				before := map[string]string{}
				for _, v := range e.vaults() {
					if v != want {
						before[v] = treeSig(t, v)
					}
				}
				out := e.runBothHooks(t, cwd)
				if !strings.Contains(out, "archived:") || !strings.Contains(out, want) {
					t.Errorf("want a capture into %s despite the duplicate holder, got %q", want, out)
				}
				for v, sig := range before {
					if treeSig(t, v) != sig {
						t.Errorf("a hook changed %s, which is not the resolved vault", v)
					}
				}
			})
		}
	})
	t.Run("slug held only by a mirror", func(t *testing.T) {
		e := newRegHookEnv(t)
		cwd, bindings, want := e.r4cTierCwd(t, "tier3")
		mirror := filepath.Join(e.tmp, "mirror")
		mustVault(t, mirror)
		manifest, err := os.ReadFile(filepath.Join(e.other, ".vibe-palace", "vault.toml"))
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(mirror, ".vibe-palace", "vault.toml"), string(manifest)) // same id as "other"
		e.writeR4cConfig(t, bindings, mirror)                                                   // only the mirror holds qa
		testutil.InitProject(t, mirror, "qa")
		// The fixture must really be a mirror: a primary the registry ignored would
		// make this subtest prove nothing.
		reg, err := storage.DeriveHostRegistry()
		if err != nil {
			t.Fatal(err)
		}
		var role storage.RegistryRole
		for _, rv := range reg.Vaults {
			if rv.Path == mirror {
				role = rv.Role
			}
		}
		if role != storage.RoleMirror {
			t.Fatalf("the registry classifies %s as %q, want %q", mirror, role, storage.RoleMirror)
		}
		failOnDiscovery(t)
		mirrorBefore := treeSig(t, mirror)

		e.runBothHooks(t, cwd)
		if treeSig(t, mirror) != mirrorBefore {
			t.Error("a hook wrote into the mirror that holds the slug")
		}
		if _, err := os.Stat(filepath.Join(want, "Projects", "qa")); err == nil {
			t.Errorf("a hook created Projects/qa in the resolved default %s (the hook must not scaffold or reroute)", want)
		}
		if e.logged(t, "refusing to capture") {
			t.Error("a mirror-only holder must not make the hook refuse")
		}
	})
}
