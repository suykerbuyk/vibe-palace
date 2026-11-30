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
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/vplog"
)

// ADR-018 Decision 8, parity for BOTH host paths. Every registry refusal wraps
// storage.ErrVaultBindingRejected, so the Claude hook (cmd_hook.go) captures
// nothing instead of falling back to the global vault, and Codex SessionEnd
// (internal/codexhook/session_end.go) propagates the error. The F3 matrix refuses
// a vault_path that is not the default entry on EVERY resolution tier; each case
// has a no-[vaults] control that resolves the very same layout.

type regHookEnv struct {
	tmp                      string
	personal, quantum, other string
	pid, qid, oid            string
	cfg                      string
}

func newRegHookEnv(t *testing.T) *regHookEnv {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	configDir := filepath.Join(home, ".config")
	if err := os.MkdirAll(filepath.Join(configDir, "vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", configDir)
	forbidVaultEmbedder(t)
	e := &regHookEnv{tmp: tmp, cfg: filepath.Join(configDir, "vibe-palace", "config.toml")}
	mk := func(name string) (string, string) {
		root := filepath.Join(tmp, name)
		mustVault(t, root)
		m, err := surface.EnsureVaultIdentity(root, name)
		if err != nil {
			t.Fatal(err)
		}
		return root, m.ID
	}
	e.personal, e.pid = mk("personal")
	e.quantum, e.qid = mk("quantum")
	e.other, e.oid = mk("other")
	return e
}

func hookEntry(label, path, id string, flags ...string) string {
	s := "[vaults." + label + "]\npath = \"" + path + "\"\nid = \"" + id + "\"\n"
	for _, f := range flags {
		s += f + " = true\n"
	}
	return s + "\n"
}

// registry is the healthy registry (personal is the default) with vault_path as given.
func (e *regHookEnv) registry(vaultPath string) string {
	return "vault_path = \"" + vaultPath + "\"\n\n" + hookEntry("personal", e.personal, e.pid, "default") +
		hookEntry("quantum", e.quantum, e.qid) + hookEntry("other", e.other, e.oid)
}

// checkout builds the project for one resolution tier and returns its cwd and the
// [project_vaults] block the tier needs.
func (e *regHookEnv) checkout(t *testing.T, tier string) (cwd, bindings string) {
	t.Helper()
	cwd = filepath.Join(e.tmp, "qa-"+tier)
	if err := os.MkdirAll(filepath.Join(cwd, ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(cwd, ".vibe-palace.toml"), "[project]\nname = \"qa\"\n")
	switch tier {
	case "tier1": // the checkout's own gitignored override: resolves without ever reaching tier 3
		writeTestFile(t, filepath.Join(cwd, ".vibe-palace", "local.toml"), "vault_path = \""+e.other+"\"\n")
	case "tier2": // a valid host binding
		bindings = "qa = \"" + e.other + "\"\n"
	}
	return cwd, bindings
}

type regHookCase struct {
	name   string
	tier   string
	config func(e *regHookEnv, bindings string) string
}

func regHookCases() []regHookCase {
	withBindings := func(cfg, b string) string {
		if b == "" {
			return cfg
		}
		return cfg + "[project_vaults]\n" + b
	}
	var cases []regHookCase
	for _, tier := range []string{"tier1", "tier2", "tier3"} {
		tier := tier
		cases = append(cases, regHookCase{"F3 vault_path is not the default entry/" + tier, tier,
			func(e *regHookEnv, b string) string { return withBindings(e.registry(e.quantum), b) }})
	}
	cases = append(cases,
		regHookCase{"swapped default mount/tier3", "tier3", func(e *regHookEnv, b string) string {
			writeSwap(e.personal) // the default now holds another vault's id
			return withBindings(e.registry(e.personal), b)
		}},
		regHookCase{"binding to a mirror/tier2", "tier2", func(e *regHookEnv, b string) string {
			// "other" is the binding target; a mirror entry names the same root.
			return e.registry(e.personal) + hookEntry("other-mirror", e.other, e.oid, "mirror") + "[project_vaults]\n" + b
		}},
		regHookCase{"malformed [vaults]/tier3", "tier3", func(e *regHookEnv, b string) string {
			return "vault_path = \"" + e.personal + "\"\n\n[vaults.x]\npath = \"relative\"\n"
		}},
	)
	return cases
}

func writeSwap(root string) {
	_ = os.WriteFile(filepath.Join(root, ".vibe-palace", "vault.toml"),
		[]byte("format = 2\nid = \"99999999-9999-4999-8999-999999999999\"\nname = \"swapped\"\n"), 0o644)
}

func (e *regHookEnv) vaults() []string { return []string{e.personal, e.quantum, e.other} }

// logged reports whether any of the host's vault logs carries the line.
func (e *regHookEnv) logged(t *testing.T, line string) bool {
	t.Helper()
	for _, v := range e.vaults() {
		if strings.Contains(strings.Join(logLines(t, v), "\n"), line) {
			return true
		}
	}
	return false
}

func (e *regHookEnv) assertNothingCaptured(t *testing.T) {
	t.Helper()
	for _, v := range e.vaults() {
		if ents, err := os.ReadDir(filepath.Join(v, "Projects")); err == nil && len(ents) > 0 {
			t.Fatalf("the hook captured into %s (%d project dir(s)): a refused resolution must capture nothing anywhere", v, len(ents))
		}
	}
}

func TestHookRegistryRefusalsCaptureNothing_Claude(t *testing.T) {
	for _, c := range regHookCases() {
		t.Run(c.name, func(t *testing.T) {
			e := newRegHookEnv(t)
			cwd, bindings := e.checkout(t, c.tier)
			writeTestFile(t, e.cfg, c.config(e, bindings))
			writePayloadStdin(t, map[string]string{"hook_event_name": "Stop", "session_id": "reg-claude", "cwd": cwd})
			code := runHook(cli.BuildInfo{Version: "test"})
			vplog.Close()
			e.assertNothingCaptured(t)
			if code != cli.ExitOK {
				t.Errorf("exit %d, want ExitOK (a hook failure is reported, never blocking)", code)
			}
			if !e.logged(t, "refusing to capture") {
				t.Errorf("the refusal never reached a vp.log")
			}
			if _, err := storage.ResolveVaultBinding(cwd); !strings.Contains(errString(err), "vault binding rejected") {
				t.Errorf("the resolver must refuse with ErrVaultBindingRejected: %v", err)
			}
		})
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// The controls: the same layouts with no [vaults] table resolve, and the hook does
// not refuse. Without them the matrix could pass for an unrelated reason.
func TestHookRegistryControls_NoVaultsTableResolvesEveryTier(t *testing.T) {
	for _, tier := range []string{"tier1", "tier2", "tier3"} {
		t.Run(tier, func(t *testing.T) {
			e := newRegHookEnv(t)
			cwd, bindings := e.checkout(t, tier)
			cfg := "vault_path = \"" + e.quantum + "\"\n"
			if bindings != "" {
				cfg += "\n[project_vaults]\n" + bindings
			}
			writeTestFile(t, e.cfg, cfg)
			want := map[string]string{"tier1": e.other, "tier2": e.other, "tier3": e.quantum}[tier]
			if res, err := storage.ResolveVaultBinding(cwd); err != nil || res.Path != want {
				t.Fatalf("control: %+v, %v", res, err)
			}
			writePayloadStdin(t, map[string]string{"hook_event_name": "Stop", "session_id": "ctl-claude", "cwd": cwd})
			runHook(cli.BuildInfo{Version: "test"})
			vplog.Close()
			if e.logged(t, "refusing to capture") {
				t.Errorf("the control must not be refused")
			}
		})
	}
}

func TestCodexSessionEndRegistryRefusalsCaptureNothing(t *testing.T) {
	for _, c := range regHookCases() {
		t.Run(c.name, func(t *testing.T) {
			e := newRegHookEnv(t)
			cwd, bindings := e.checkout(t, c.tier)
			writeTestFile(t, e.cfg, c.config(e, bindings))
			codexEventStdin(t, "reg-codex", cwd, codexTranscript(t, []byte("{\"codex_record\":\"x\"}\n")))
			var out, errb bytes.Buffer
			code := runCodexSessionEnd(cli.BuildInfo{Version: "test"}, os.Stdin, &out, &errb)
			vplog.Close()
			if code != cli.ExitSystem {
				t.Errorf("a refused resolution exits %d, want ExitSystem; stderr=%s", code, errb.String())
			}
			if strings.Contains(out.String(), "archived:") {
				t.Errorf("a refused resolution emitted a success line: %q", out.String())
			}
			e.assertNothingCaptured(t)
			if !e.logged(t, "codex hook: refusing to capture into the live vault") {
				t.Errorf("the refusal never reached a vp.log (stderr=%s)", errb.String())
			}
		})
	}
}

func TestCodexSessionEndRegistryControls_NoVaultsTableIsNotRefused(t *testing.T) {
	for _, tier := range []string{"tier1", "tier2", "tier3"} {
		t.Run(tier, func(t *testing.T) {
			e := newRegHookEnv(t)
			cwd, bindings := e.checkout(t, tier)
			cfg := "vault_path = \"" + e.quantum + "\"\n"
			if bindings != "" {
				cfg += "\n[project_vaults]\n" + bindings
			}
			writeTestFile(t, e.cfg, cfg)
			codexEventStdin(t, "ctl-codex", cwd, codexTranscript(t, []byte("{\"codex_record\":\"x\"}\n")))
			var out, errb bytes.Buffer
			runCodexSessionEnd(cli.BuildInfo{Version: "test"}, os.Stdin, &out, &errb)
			vplog.Close()
			if e.logged(t, "codex hook: refusing to capture into the live vault") || strings.Contains(errb.String(), "vault binding rejected") {
				t.Errorf("the control must not be refused: %s", errb.String())
			}
		})
	}
}
