// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

// An explicit --vault is checked against the host registry: a mirror is read by
// `vault status` and `vault id` and refused by everything else that names it.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

func vaultFlagValues(t *testing.T, args ...string) *cli.FlagValues {
	t.Helper()
	fv, err := cli.ParseFlags([]cli.FlagDef{vaultRootFlag}, args)
	if err != nil {
		t.Fatal(err)
	}
	return fv
}

const mirrorMsg = "is registered as the mirror"

// mirrorHost is a default vault a, its mirror m under the same id, and the
// registry naming both. Both are git repositories.
func mirrorHost(t *testing.T) (a, m string) {
	t.Helper()
	a, m = vrrPair(t)
	vrrRegistry(t, a, "\n[vaults.m]\npath = \""+m+"\"\nid = \""+vrrID+"\"\nmirror = true\n")
	vrrIdentify(t, m, vrrID)
	gitInitVault(t, a)
	gitCommitAll(t, a)
	gitInitVault(t, m)
	gitCommitAll(t, m)
	return a, m
}

// writingArgv is every command that takes --vault, in a mode that reaches the
// vault. config bind is in storage, where its own check is.
var writingArgv = [][]string{
	{"vault", "pull"}, {"vault", "push"}, {"vault", "sync"},
	{"vault", "commit", "--paths", "Projects/onlyb/iterations.md", "--message", "m"},
	{"vault", "tidy"}, {"vault", "tidy", "--dry-run"},
	{"vault", "gc"}, {"vault", "gc", "--apply"},
	{"vault", "copy", "p", "--from", "file:///nowhere"},
	{"vault", "rename", "onlyb", "other"},
	{"vault", "project", "delete", "onlyb", "--discard"},
	{"vault", "id", "--backfill", "--name", "x", "--dry-run"}, {"vault", "id", "--regenerate"},
	{"archive", "dedupe", "--all-projects"},
	{"migrate", "authored-only-palace"}, {"migrate", "iteration-headings"}, {"migrate", "iterations-preamble"},
	{"migrate", "project-configs"}, {"migrate", "task-board-fields"}, {"migrate", "task-header"},
	{"migrate", "task-header-block"}, {"migrate", "task-header-shape"}, {"migrate", "task-header-spacing"},
	{"migrate", "task-preamble"}, {"migrate", "task-sections"}, {"migrate", "task-status"},
}

func TestVaultFlagMirrorRefusesEveryWritingCommand(t *testing.T) {
	a, m := mirrorHost(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(m, link); err != nil {
		t.Fatal(err)
	}
	for _, base := range writingArgv {
		for _, target := range []string{m, link} {
			before := vrrTree(t, m)
			argv := append(slices.Clone(base), "--vault", target)
			code, _, errOut := dispatchVPCaptured(t, argv...)
			if code == cli.ExitOK || !strings.Contains(errOut, mirrorMsg) || !strings.Contains(errOut, `"a" at `+a) || !strings.Contains(errOut, "pull --ff-only") {
				t.Errorf("vp %v: exit %d, want the mirror refusal naming the primary:\n%s", argv, code, errOut)
			}
			vrrSame(t, "the mirror", m, before)
		}
		blank := append(slices.Clone(base), "--vault= ")
		if code, _, errOut := dispatchVPCaptured(t, blank...); code == cli.ExitOK || !strings.Contains(errOut, "--vault is blank") {
			t.Errorf("vp %v: exit %d, want the blank-flag refusal:\n%s", blank, code, errOut)
		}
	}
}

func TestVaultFlagTableCoversEveryFlaggedCommand(t *testing.T) {
	reg := cli.NewRegistry(cli.BuildInfo{})
	registerAll(reg, cli.BuildInfo{})
	reg.Each(func(c *cli.Command) {
		if !slices.ContainsFunc(c.Flags, func(f cli.FlagDef) bool { return f.Name == "--vault" }) || c.Name == "config bind" || c.Name == "vault status" {
			return
		}
		if !slices.ContainsFunc(writingArgv, func(argv []string) bool { return strings.HasPrefix(strings.Join(argv, " ")+" ", c.Name+" ") }) {
			t.Errorf("vp %s takes --vault and is not in writingArgv", c.Name)
		}
	})
}

func TestVaultFlagMirrorReadsWork(t *testing.T) {
	_, m := mirrorHost(t)
	// A remote whose tracking ref a fetch would move.
	remote := filepath.Join(t.TempDir(), "r.git")
	gitRun(t, m, "clone", "-q", "--bare", m, remote)
	gitRun(t, m, "remote", "add", "origin", remote)
	before := vrrTree(t, m)
	code, _, errOut := dispatchVPCaptured(t, "vault", "status", "--vault", m)
	if code != cli.ExitOK || !strings.Contains(errOut, "registered mirror, so it was not fetched") {
		t.Fatalf("vault status of a mirror: exit %d\n%s", code, errOut)
	}
	if _, ok := vrrTree(t, m)[filepath.Join(".git", "refs", "remotes", "origin", "main")]; ok {
		t.Error("vault status fetched into the mirror")
	}
	if _, ok := before[filepath.Join(".git", "refs", "remotes", "origin", "main")]; ok {
		t.Fatal("PRESENCE: the mirror already had a tracking ref")
	}
	code, out, errOut := dispatchVPCaptured(t, "vault", "id", "--vault", m)
	if code != cli.ExitOK || !strings.Contains(out, vrrID) {
		t.Errorf("vault id of a mirror: exit %d\n%s%s", code, out, errOut)
	}
}

// A [vaults] table that does not parse, or parses and breaks a rule, cannot say
// whether the path is a mirror, so status must not fetch into it. In neither
// table is the path marked as one.
func TestVaultStatusDoesNotFetchWhenTheRegistryCannotClassify(t *testing.T) {
	for name, table := range map[string]string{
		"malformed":    "[vaults.m]\npath = 1\n",
		"two defaults": "[vaults.a]\npath = %q\ndefault = true\n[vaults.m]\npath = %q\ndefault = true\n",
	} {
		t.Run(name, func(t *testing.T) {
			a, m := mirrorHost(t)
			remote := filepath.Join(t.TempDir(), "r.git")
			gitRun(t, m, "clone", "-q", "--bare", m, remote)
			gitRun(t, m, "remote", "add", "origin", remote)
			if strings.Contains(table, "%q") {
				table = fmt.Sprintf(table, a, m)
			}
			vrrWrite(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "vibe-palace", "config.toml"), "vault_path = \""+a+"\"\n\n"+table)
			before := vrrTree(t, filepath.Join(m, ".git"))
			code, _, errOut := dispatchVPCaptured(t, "vault", "status", "--vault", m)
			if code != cli.ExitOK || !strings.Contains(errOut, "cannot say whether this vault is a mirror") {
				t.Errorf("exit %d\n%s", code, errOut)
			}
			vrrSame(t, "the vault's .git", filepath.Join(m, ".git"), before)
		})
	}
}

func TestVaultFlagRegistryCases(t *testing.T) {
	commit := func(vault string) []string {
		return []string{"vault", "tidy", "--no-push", "--vault", vault}
	}
	t.Run("unregistered copy with the default's id is written", func(t *testing.T) {
		a, b := vrrPair(t)
		vrrRegistry(t, a, "")
		vrrIdentify(t, b, vrrID)
		gitInitVault(t, b)
		gitCommitAll(t, b)
		if code, _, errOut := dispatchVPCaptured(t, commit(b)...); code != cli.ExitOK {
			t.Errorf("exit %d\n%s", code, errOut)
		}
	})
	t.Run("registered path holding another id: reads only", func(t *testing.T) {
		a, b := vrrPair(t)
		vrrRegistry(t, a, "\n[vaults.b]\npath = \""+b+"\"\nid = \""+vrrOtherID+"\"\n")
		vrrIdentify(t, b, "33333333-3333-4333-8333-333333333333")
		gitInitVault(t, b)
		gitCommitAll(t, b)
		if code, _, errOut := dispatchVPCaptured(t, commit(b)...); code == cli.ExitOK || !strings.Contains(errOut, "now holds a different vault") {
			t.Errorf("write: exit %d\n%s", code, errOut)
		}
		for _, argv := range [][]string{{"vault", "status", "--no-fetch", "--vault", b}, {"vault", "id", "--vault", b}} {
			if code, _, errOut := dispatchVPCaptured(t, argv...); code != cli.ExitOK {
				t.Errorf("vp %v: exit %d\n%s", argv, code, errOut)
			}
		}
	})
	t.Run("invalid registry", func(t *testing.T) {
		a, b := vrrPair(t)
		c := vrrVault(t, t.TempDir())
		vrrRegistry(t, a, "\n[vaults.c]\npath = \""+c+"\"\ndefault = true\n")
		gitInitVault(t, b)
		gitCommitAll(t, b)
		if code, _, errOut := dispatchVPCaptured(t, commit(b)...); code == cli.ExitOK || !strings.Contains(errOut, "the registry is invalid") {
			t.Errorf("write: exit %d\n%s", code, errOut)
		}
		if code, _, errOut := dispatchVPCaptured(t, "vault", "id", "--vault", b); code != cli.ExitOK {
			t.Errorf("read: exit %d\n%s", code, errOut)
		}
	})
}

func TestVaultFlagOtherWaysToNameAMirror(t *testing.T) {
	a, m := mirrorHost(t)
	t.Run("migrate-to destination", func(t *testing.T) {
		co := t.TempDir()
		vrrWrite(t, filepath.Join(co, ".vibe-palace.toml"), "[project]\nname = \"onlya\"\n")
		t.Chdir(co)
		before := vrrTree(t, m)
		for _, stage := range [][]string{nil, {"--copy"}, {"--delete"}} {
			code, _, errOut := dispatchVPCaptured(t, append([]string{"vault", "migrate-to", m}, stage...)...)
			if code == cli.ExitOK || !strings.Contains(errOut, mirrorMsg) {
				t.Errorf("migrate-to %s: exit %d\n%s", stage, code, errOut)
			}
		}
		vrrSame(t, "the mirror", m, before)
		if code, _, errOut := dispatchVPCaptured(t, "vault", "migrate-to", ""); code == cli.ExitOK || !strings.Contains(errOut, "exactly one destination") {
			t.Errorf("blank destination: exit %d\n%s", code, errOut)
		}
	})
	t.Run("config bind", func(t *testing.T) {
		for _, mode := range []storage.BindMode{storage.BindMoved, storage.BindNew} {
			_, err := storage.BindProjectVaults(storage.BindVaultsRequest{Slugs: []string{"onlya"}, VaultPath: m, Mode: mode})
			if err == nil || !strings.Contains(err.Error(), mirrorMsg) {
				t.Errorf("mode %s: %v", mode, err)
			}
		}
		var out, errb bytes.Buffer
		if code := runConfigBind([]string{"--renamed", "x", "y", "--vault="}, &out, &errb); code == cli.ExitOK || !strings.Contains(errb.String(), "--vault is blank") {
			t.Errorf("blank --vault: exit %d %s", code, errb.String())
		}
	})
	t.Run("blank --vault-root", func(t *testing.T) {
		before := vrrTree(t, a)
		code, _, errOut := dispatchVPCaptured(t, "index", "rebuild", "onlya", "--vault-root=")
		if code == cli.ExitOK || !strings.Contains(errOut, "--vault-root is blank") {
			t.Errorf("exit %d\n%s", code, errOut)
		}
		vrrSame(t, "the default vault", a, before)
	})
}
