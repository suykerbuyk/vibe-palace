// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// `vp vault register <path> --adopt-id` (task vault-register-adopt-id, R3b).

// adoptHost is a hermetic host whose default vault lost its id: the id is in the
// vault's history and cached in the host registry.
type adoptHost struct {
	*vlHost
	root, id string
}

func newAdoptHost(t *testing.T) *adoptHost {
	t.Helper()
	h := newVLHost(t)
	root := h.vault("personal", "personal", true, "alpha")
	id := vaultIDOf(t, root)
	h.git(root, "config", "user.name", "t")
	h.git(root, "config", "user.email", "t@example.invalid")
	snapWrite(t, filepath.Join(root, ".vibe-palace", "vault.toml"), "format = 2\nname = \"personal\"\n")
	h.git(root, "add", "-A")
	h.git(root, "commit", "-q", "-m", "an older writer drops the id")
	bare := filepath.Join(h.home, "remotes", "origin.git")
	h.git(h.home, "init", "-q", "--bare", "-b", "main", bare)
	h.git(root, "remote", "add", "origin", bare)
	h.git(root, "push", "-q", "origin", "main")
	h.config("vault_path = \"" + root + "\"\n\n[vaults.personal]\npath = \"" + root + "\"\nid = \"" + id + "\"\ndefault = true\n")
	return &adoptHost{vlHost: h, root: root, id: id}
}

func dispatchReal(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	info := cli.BuildInfo{Version: "test"}
	reg := cli.NewRegistry(info)
	reg.SetPreRun(preRun)
	registerAll(reg, info)
	stderr = captureStderr(t, func() {
		stdout = captureStdout(t, func() { code = reg.Dispatch(args) })
	})
	return
}

func TestVaultRegister_AdoptFlagUsage(t *testing.T) {
	h := newAdoptHost(t)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"label", []string{h.root, "--adopt-id", "--label", "x", "--dry-run"}, "cannot be combined with --label"},
		{"relocate", []string{h.root, "--adopt-id", "--relocate", "x", "--dry-run"}, "cannot be combined with --relocate"},
		{"default", []string{h.root, "--adopt-id", "--default", "--dry-run"}, "cannot be combined with --default"},
		{"mirror", []string{h.root, "--adopt-id", "--mirror", "--dry-run"}, "cannot be combined with --mirror"},
		{"no expect", []string{h.root, "--adopt-id"}, "requires --expect"},
		{"dry run and expect", []string{h.root, "--adopt-id", "--dry-run", "--expect", "v1:x"}, "different steps"},
		{"name alone", []string{h.root, "--name", "x"}, "--adopt-id"},
		{"expect alone", []string{h.root, "--expect", "v1:x"}, "--adopt-id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := hashHome(t, h.home)
			code, _, errOut := runRegister(t, tc.args...)
			if code != cli.ExitUser || !strings.Contains(errOut, tc.want) {
				t.Errorf("exit %d, stderr %q; want ExitUser naming %q", code, errOut, tc.want)
			}
			if !mapsEqual(before, hashHome(t, h.home)) {
				t.Error("a usage error changed the host")
			}
		})
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestVaultRegister_CommandGateShape(t *testing.T) {
	info := cli.BuildInfo{Version: "0.0.0"}
	reg := cli.NewRegistry(info)
	registerAll(reg, info)
	c, _ := reg.Lookup("vault register")
	if c.MutatesVault || c.MutatesVaultWhenFlag != "--adopt-id" {
		t.Errorf("vault register: MutatesVault=%v MutatesVaultWhenFlag=%q, want false and --adopt-id", c.MutatesVault, c.MutatesVaultWhenFlag)
	}
	for _, name := range []string{"vault unregister", "vault default"} {
		u, _ := reg.Lookup(name)
		if u.MutatesVault || u.MutatesVaultWhenFlag != "" {
			t.Errorf("%s must carry no vault gate", name)
		}
	}
}

// Plain register stays a host-config writer: through the REAL dispatcher and the
// real pre-run hook it succeeds on a newer-surface target and changes no vault file.
func TestVaultRegister_PlainRegisterSucceedsOnANewerSurfaceTarget(t *testing.T) {
	h := newVLHost(t)
	def := h.vault("personal", "personal", true, "alpha")
	target := h.vault("quantum", "quantum", true, "gamma")
	if err := surface.WriteStamp(filepath.Join(target, "Audits"), surface.MCPSurfaceVersion+1, ""); err != nil {
		t.Fatal(err)
	}
	h.git(target, "add", "-A")
	h.git(target, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "newer stamp")
	h.config("vault_path = \"" + def + "\"\n\n[meta]\nversion_major = 1\nversion_minor = 2\n")
	vaultBefore := hashHome(t, target)

	code, _, errOut := dispatchReal(t, "vault", "register", target, "--label", "work")
	if code != cli.ExitOK {
		t.Fatalf("plain register on a newer-surface target: exit %d\n%s", code, errOut)
	}
	if !mapsEqual(vaultBefore, hashHome(t, target)) {
		t.Error("plain register changed a file of the target vault")
	}
	if !strings.Contains(readFileT(t, h.cfg), "[vaults.work]") {
		t.Error("the host config has no work entry")
	}
}

// The same target with --adopt-id is fail-stopped by the surface gate before any
// write, through the real dispatcher; a direct runVaultAdoptID call is gated too.
func TestVaultRegister_AdoptIDIsSurfaceGated(t *testing.T) {
	h := newAdoptHost(t)
	if err := surface.WriteStamp(filepath.Join(h.root, "Audits"), surface.MCPSurfaceVersion+1, ""); err != nil {
		t.Fatal(err)
	}
	h.git(h.root, "add", "-A")
	h.git(h.root, "commit", "-q", "-m", "newer stamp")
	before := hashHome(t, h.home)

	code, _, errOut := dispatchReal(t, "vault", "register", h.root, "--adopt-id", "--dry-run")
	if code != cli.ExitSystem || !strings.Contains(errOut, "git pull && make install") {
		t.Errorf("dispatched: exit %d, stderr %q; want ExitSystem with the remediation", code, errOut)
	}
	var o, e bytes.Buffer
	if code := runVaultAdoptID(h.root, "", "", true, false, &o, &e); code != cli.ExitSystem {
		t.Errorf("direct call: exit %d, want ExitSystem (the named-root gate)", code)
	}
	if !mapsEqual(before, hashHome(t, h.home)) {
		t.Error("a gated adopt changed the host")
	}
}

// End to end on a lost-id DEFAULT vault through the real dispatcher: the dry run
// prints the plan and digest, the real run publishes one commit and the verifying
// opener then accepts the vault.
func TestVaultRegister_AdoptIDEndToEndOnALostIDDefaultVault(t *testing.T) {
	h := newAdoptHost(t)
	cfgBefore := readFileT(t, h.cfg)
	headBefore := strings.TrimSpace(gitInVault(t, h.root, "rev-parse", "HEAD"))

	code, out, errOut := dispatchReal(t, "vault", "register", h.root, "--adopt-id", "--dry-run", "--json")
	if code != cli.ExitOK {
		t.Fatalf("dry run: exit %d\n%s\n%s", code, out, errOut)
	}
	var plan storage.VaultIdentityPlan
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatalf("plan json: %v\n%s", err, out)
	}
	if plan.AdoptID != h.id || plan.Digest == "" || len(plan.Refusals) > 0 {
		t.Fatalf("plan: %+v", plan)
	}
	if got := strings.TrimSpace(gitInVault(t, h.root, "rev-parse", "HEAD")); got != headBefore {
		t.Fatal("the dry run moved HEAD")
	}

	code, out, errOut = dispatchReal(t, "vault", "register", h.root, "--adopt-id", "--expect", plan.Digest)
	if code != cli.ExitOK {
		t.Fatalf("real run: exit %d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "adopted: id "+h.id) {
		t.Errorf("output: %s", out)
	}
	if vaultIDOf(t, h.root) != h.id {
		t.Error("the manifest does not hold the cached id")
	}
	if n := strings.TrimSpace(gitInVault(t, h.root, "rev-list", "--count", headBefore+"..HEAD")); n != "1" {
		t.Errorf("%s commits published, want 1", n)
	}
	if readFileT(t, h.cfg) != cfgBefore {
		t.Error("the host config changed")
	}
	if _, _, err := storage.ResolveGlobalVaultPath(); err != nil {
		t.Errorf("the verifying opener still refuses the vault: %v", err)
	}
}
