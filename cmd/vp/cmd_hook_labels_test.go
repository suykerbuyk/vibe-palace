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
	"github.com/suykerbuyk/vibe-palace/internal/vplog"
)

// ADR-018 Decision 12, parity for BOTH host paths: a registry LABEL that does not
// resolve, in [project_vaults] or in a checkout's local.toml, refuses and captures
// nothing — never a fallback to the global vault. It reuses the regHookEnv of
// cmd_hook_registry_test.go (personal is the default; quantum and other are
// primaries). Each refused case has a control that resolves.

// labelCheckout builds a checkout for one label scenario and returns its cwd and the
// [project_vaults] block it needs.
func (e *regHookEnv) labelCheckout(t *testing.T, scenario string) (cwd, bindings string) {
	t.Helper()
	cwd = filepath.Join(e.tmp, "qa-"+scenario)
	marker := "[project]\nname = \"qa\"\n"
	local := ""
	switch scenario {
	case "bind-ok":
		bindings = "qa = \"other\"\n"
	case "bind-unknown":
		bindings = "qa = \"nope\"\n"
	case "bind-mirror":
		bindings = "qa = \"other-mirror\"\n"
	case "bind-default":
		bindings = "qa = \"personal\"\n"
	case "bind-id-mismatch":
		bindings = "qa = \"other\"\n"
	case "local-ok":
		local = "vault_path = \"" + e.other + "\"\nvault = \"other\"\n"
	case "local-unknown":
		local = "vault_path = \"" + e.other + "\"\nvault = \"nope\"\n"
	case "local-disagree":
		local = "vault_path = \"" + e.other + "\"\nvault = \"quantum\"\n"
	case "local-swallowed":
		local = "[x]\nvault = \"other\"\n"
	case "tracked-marker-vault":
		marker = "vault = \"other\"\n" + marker
	default:
		t.Fatalf("unknown scenario %q", scenario)
	}
	if err := os.MkdirAll(filepath.Join(cwd, ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(cwd, ".vibe-palace.toml"), marker)
	if local != "" {
		writeTestFile(t, filepath.Join(cwd, ".vibe-palace", "local.toml"), local)
	}
	return cwd, bindings
}

func (e *regHookEnv) labelConfig(scenario, bindings string) string {
	cfg := e.registry(e.personal)
	switch scenario {
	case "bind-mirror":
		cfg += hookEntry("other-mirror", e.other, e.oid, "mirror")
	case "bind-id-mismatch":
		writeSwap(e.other)
	}
	if bindings != "" {
		cfg += "[project_vaults]\n" + bindings
	}
	return cfg
}

var labelRefusals = []string{
	"bind-unknown", "bind-mirror", "bind-default", "bind-id-mismatch",
	"local-unknown", "local-disagree", "local-swallowed", "tracked-marker-vault",
}

func TestHookLabelRefusalsCaptureNothing_Claude(t *testing.T) {
	for _, sc := range labelRefusals {
		t.Run(sc, func(t *testing.T) {
			e := newRegHookEnv(t)
			cwd, bindings := e.labelCheckout(t, sc)
			writeTestFile(t, e.cfg, e.labelConfig(sc, bindings))
			if _, err := storage.ResolveVaultBinding(cwd); err == nil || !strings.Contains(err.Error(), "vault binding rejected") {
				t.Fatalf("the resolver must refuse with ErrVaultBindingRejected: %v", err)
			}
			writePayloadStdin(t, map[string]string{"hook_event_name": "Stop", "session_id": "lbl-claude", "cwd": cwd})
			code := runHook(cli.BuildInfo{Version: "test"})
			vplog.Close()
			e.assertNothingCaptured(t)
			if code != cli.ExitOK {
				t.Errorf("exit %d, want ExitOK", code)
			}
			if !e.logged(t, "refusing to capture") {
				t.Errorf("the refusal never reached a vp.log")
			}
		})
	}
}

func TestCodexSessionEndLabelRefusalsCaptureNothing(t *testing.T) {
	for _, sc := range labelRefusals {
		t.Run(sc, func(t *testing.T) {
			e := newRegHookEnv(t)
			cwd, bindings := e.labelCheckout(t, sc)
			writeTestFile(t, e.cfg, e.labelConfig(sc, bindings))
			codexEventStdin(t, "lbl-codex", cwd, codexTranscript(t, []byte("{\"codex_record\":\"x\"}\n")))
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
		})
	}
}

// The controls: the same layouts with a label that resolves are not refused, and
// resolve to the labelled vault. Without them the matrix could pass for an unrelated
// reason.
func TestHookLabelControlsResolve(t *testing.T) {
	for _, sc := range []string{"bind-ok", "local-ok"} {
		t.Run(sc, func(t *testing.T) {
			e := newRegHookEnv(t)
			cwd, bindings := e.labelCheckout(t, sc)
			writeTestFile(t, e.cfg, e.labelConfig(sc, bindings))
			res, err := storage.ResolveVaultBinding(cwd)
			if err != nil || res.Path != e.other {
				t.Fatalf("control: %+v, %v", res, err)
			}
			writePayloadStdin(t, map[string]string{"hook_event_name": "Stop", "session_id": "lblctl-claude", "cwd": cwd})
			runHook(cli.BuildInfo{Version: "test"})
			vplog.Close()
			if e.logged(t, "refusing to capture") {
				t.Errorf("the control must not be refused")
			}
		})
	}
}
