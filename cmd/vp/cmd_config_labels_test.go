// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/check"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// floorEnv arms the label-floor preflight with a floor, a build at that floor, a quiet
// stale-MCP scan and a healthy registry, and restores every seam afterwards.
func floorEnv(t *testing.T) {
	t.Helper()
	f, b, s, r := labelFloorRelease, check.BuildVersion, labelFloorStaleMCP, labelFloorRegistry
	t.Cleanup(func() { labelFloorRelease, check.BuildVersion, labelFloorStaleMCP, labelFloorRegistry = f, b, s, r })
	labelFloorRelease = "13.2.0"
	check.BuildVersion = "13.2.0"
	labelFloorStaleMCP = func() check.Result { return check.Result{Name: "Stale MCP", Status: check.Pass} }
	labelFloorRegistry = func() (storage.HostRegistry, error) { return storage.HostRegistry{}, nil }
}

func TestLabelFloorPreflightRefusals(t *testing.T) {
	cases := []struct {
		name      string
		confirmed bool
		setup     func()
		want      string
	}{
		{"no attestation", false, func() {}, "REFUSES a label binding"},
		{"the floor is not set yet", true, func() { labelFloorRelease = "" }, "unset or malformed"},
		{"a binary older than the floor", true, func() { check.BuildVersion = "12.2.1" }, "older than the label floor"},
		{"a dev build past an older tag", true, func() { check.BuildVersion = "12.2.1-4-gabc123" }, "nothing proves it carries label resolution"},
		{"an unstamped build", true, func() { check.BuildVersion = "" }, "names no release tag"},
		{"a stale vp mcp", true, func() {
			labelFloorStaleMCP = func() check.Result {
				return check.Result{Status: check.Info, Summary: "1 of 1 vp mcp process(es) are stale", Details: []string{"pid 42: /old/vp is older than installed"}}
			}
		}, "pid 42"},
		{"a registry that does not derive", true, func() {
			labelFloorRegistry = func() (storage.HostRegistry, error) { return storage.HostRegistry{}, errors.New("malformed [vaults]") }
		}, "malformed [vaults]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			floorEnv(t)
			c.setup()
			var w bytes.Buffer
			err := labelFloorPreflight(c.confirmed, &w)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one containing %q", err, c.want)
			}
		})
	}
}

func TestLabelFloorPreflightPasses(t *testing.T) {
	floorEnv(t)
	var w bytes.Buffer
	if err := labelFloorPreflight(true, &w); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.String(), "floor attested") {
		t.Errorf("the attestation is printed: %q", w.String())
	}
	// A scan that cannot run passes with a visible warning (Open question 4).
	labelFloorStaleMCP = func() check.Result { return check.Result{Status: check.Skip, Summary: "no /proc"} }
	w.Reset()
	if err := labelFloorPreflight(true, &w); err != nil || !strings.Contains(w.String(), "warning") || !strings.Contains(w.String(), "no /proc") {
		t.Errorf("a Skip passes with a warning: %v %q", err, w.String())
	}
}

func TestConfigBindLabelNeedsTheAttestationAndAPathDoesNot(t *testing.T) {
	floorEnv(t)
	var out, errb bytes.Buffer
	if code := runConfigBind([]string{"qa", "--vault", "quantum"}, &out, &errb); code != cli.ExitUser || !strings.Contains(errb.String(), "REFUSES a label binding") {
		t.Errorf("a label bind without --floor-confirmed: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := runConfigBind([]string{"qa", "--vault", "/some/path", "--floor-confirmed"}, &out, &errb); code != cli.ExitUser || !strings.Contains(errb.String(), "applies only to a label") {
		t.Errorf("--floor-confirmed with a path: %d %q", code, errb.String())
	}
}

func TestConvertAndRevertCommandsEndToEnd(t *testing.T) {
	floorEnv(t)
	e := newRegHookEnv(t)
	co := filepath.Join(e.tmp, "qa")
	writeTestFile(t, filepath.Join(co, ".vibe-palace.toml"), "[project]\nname = \"qa\"\n")
	writeTestFile(t, filepath.Join(co, ".vibe-palace", "local.toml"), "vault_path = \""+e.other+"\"\n")
	writeTestFile(t, e.cfg, e.registry(e.personal)+"[project_vaults]\nqa = \""+e.other+"\"\n")
	cfgPre, _ := os.ReadFile(e.cfg)

	// Without the attestation: refused before anything is read or written.
	var out, errb bytes.Buffer
	if code := runConfigConvertBindings(nil, &out, &errb); code != cli.ExitUser || !strings.Contains(errb.String(), "--floor-confirmed") {
		t.Fatalf("no attestation: %d %q", code, errb.String())
	}
	// A dry run prints the inventory and writes nothing.
	out.Reset()
	errb.Reset()
	if code := runConfigConvertBindings([]string{"--floor-confirmed", "--dry-run", "--checkout", co}, &out, &errb); code != cli.ExitOK {
		t.Fatalf("dry run: %d %q", code, errb.String())
	}
	if !strings.Contains(out.String(), "DRY RUN") || !strings.Contains(out.String(), "binding qa: would convert") || !strings.Contains(out.String(), "checkout "+co+": would convert") {
		t.Errorf("inventory:\n%s", out.String())
	}
	if now, _ := os.ReadFile(e.cfg); !bytes.Equal(now, cfgPre) {
		t.Fatalf("a dry run wrote")
	}
	// The real run.
	out.Reset()
	errb.Reset()
	if code := runConfigConvertBindings([]string{"--floor-confirmed", "--checkout", co}, &out, &errb); code != cli.ExitOK {
		t.Fatalf("convert: %d %q\n%s", code, errb.String(), out.String())
	}
	if now, _ := os.ReadFile(e.cfg); !strings.Contains(string(now), "qa = \"other\"") {
		t.Errorf("the binding is a label:\n%s", now)
	}
	if res, err := storage.ResolveVaultBinding(co); err != nil || res.Path != e.other {
		t.Errorf("the checkout still resolves: %+v, %v", res, err)
	}
	// A refusal prints the inventory too.
	writeTestFile(t, e.cfg, e.registry(e.personal)+"[project_vaults]\nqa = \""+e.other+"\"\nqz = \""+filepath.Join(e.tmp, "nowhere")+"\"\n")
	out.Reset()
	errb.Reset()
	if code := runConfigConvertBindings([]string{"--floor-confirmed"}, &out, &errb); code != cli.ExitUser ||
		!strings.Contains(out.String(), "binding qz: refused") || !strings.Contains(errb.String(), "nothing was written") {
		t.Errorf("refusal: %d\nout=%s\nerr=%s", code, out.String(), errb.String())
	}
	// Revert needs --checkouts-complete, and no floor.
	writeTestFile(t, e.cfg, e.registry(e.personal)+"[project_vaults]\nqa = \"other\"\n")
	out.Reset()
	errb.Reset()
	if code := runConfigRevertLabels([]string{"--checkout", co}, &out, &errb); code != cli.ExitUser || !strings.Contains(errb.String(), "--checkouts-complete") {
		t.Errorf("revert without completeness: %d %q", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := runConfigRevertLabels([]string{"--checkouts-complete", "--checkout", co}, &out, &errb); code != cli.ExitOK {
		t.Fatalf("revert: %d %q\n%s", code, errb.String(), out.String())
	}
	if !strings.Contains(out.String(), "scope:") {
		t.Errorf("the scope of the inventory is stated:\n%s", out.String())
	}
	if now, _ := os.ReadFile(e.cfg); !strings.Contains(string(now), "qa = \""+e.other+"\"") {
		t.Errorf("the binding is a path again:\n%s", now)
	}
}

// labelWriterFixture is a host with a path binding, a checkout with a path selector and
// a second registered vault. run invokes each label writer and checks files.
func labelWriterFixture(t *testing.T) (e *regHookEnv, co, local string) {
	t.Helper()
	e = newRegHookEnv(t)
	co = filepath.Join(e.tmp, "qa")
	local = filepath.Join(co, ".vibe-palace", "local.toml")
	writeTestFile(t, filepath.Join(co, ".vibe-palace.toml"), "[project]\nname = \"qa\"\n")
	writeTestFile(t, local, "vault_path = \""+e.other+"\"\n")
	writeTestFile(t, e.cfg, e.registry(e.personal)+"[project_vaults]\nqa = \""+e.other+"\"\n")
	return e, co, local
}

// labelWritersRefuse runs both label writers and requires each to refuse with want,
// leaving the host config and the checkout's local.toml byte-identical.
func labelWritersRefuse(t *testing.T, confirmed bool, want string) {
	t.Helper()
	e, co, local := labelWriterFixture(t)
	cfgPre, _ := os.ReadFile(e.cfg)
	localPre, _ := os.ReadFile(local)
	conv := []string{"--checkout", co}
	bind := []string{"qz", "--vault", "other", "--new"}
	if confirmed {
		conv, bind = append(conv, "--floor-confirmed"), append(bind, "--floor-confirmed")
	}
	for name, run := range map[string]func(out, errb *bytes.Buffer) int{
		"convert-bindings":     func(out, errb *bytes.Buffer) int { return runConfigConvertBindings(conv, out, errb) },
		"bind --vault <label>": func(out, errb *bytes.Buffer) int { return runConfigBind(bind, out, errb) },
	} {
		var out, errb bytes.Buffer
		if code := run(&out, &errb); code != cli.ExitUser || !strings.Contains(errb.String(), want) {
			t.Errorf("%s: code %d, stderr %q, want a refusal containing %q", name, code, errb.String(), want)
		}
		if now, _ := os.ReadFile(e.cfg); !bytes.Equal(now, cfgPre) {
			t.Errorf("%s changed the host config:\n%s", name, now)
		}
		if now, _ := os.ReadFile(local); !bytes.Equal(now, localPre) {
			t.Errorf("%s changed local.toml:\n%s", name, now)
		}
	}
}

// An unset floor still refuses both writers, attested or not. The constant is set, so
// the unset state is reached through the seam.
func TestLabelWritersRefuseAnUnsetFloor(t *testing.T) {
	floorEnv(t)
	labelFloorRelease = ""
	labelWritersRefuse(t, true, "unset or malformed")
	labelWritersRefuse(t, false, "(unset: a release-engineering defect)")
}

// The floor the binary SHIPS with, not a test's: it refuses without the attestation and
// below 12.2.2, and at 12.2.2 both writers write a label.
func TestLabelWritersAtTheShippedFloor(t *testing.T) {
	shipped := labelFloorRelease // before floorEnv replaces it
	floorEnv(t)
	labelFloorRelease = shipped

	check.BuildVersion = "12.2.2"
	labelWritersRefuse(t, false, "resolves labels (12.2.2) REFUSES a label binding")
	check.BuildVersion = "12.2.1"
	labelWritersRefuse(t, true, "older than the label floor 12.2.2")

	check.BuildVersion = "12.2.2"
	e, co, local := labelWriterFixture(t)
	var out, errb bytes.Buffer
	if code := runConfigConvertBindings([]string{"--floor-confirmed", "--checkout", co}, &out, &errb); code != cli.ExitOK {
		t.Fatalf("convert: %d %q", code, errb.String())
	}
	if code := runConfigBind([]string{"qz", "--vault", "other", "--new", "--floor-confirmed"}, &out, &errb); code != cli.ExitOK {
		t.Fatalf("bind: %d %q", code, errb.String())
	}
	cfg, _ := os.ReadFile(e.cfg)
	for _, want := range []string{"qa = \"other\"", "qz = \"other\""} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("host config lacks %s:\n%s", want, cfg)
		}
	}
	got, _ := os.ReadFile(local)
	for _, want := range []string{"vault_path = \"" + e.other + "\"", "vault = \"other\""} {
		if !strings.Contains(string(got), want) {
			t.Errorf("local.toml lacks %s:\n%s", want, got)
		}
	}
}
