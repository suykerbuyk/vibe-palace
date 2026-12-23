// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

// `vp index rebuild --vault-root X` acts on X and no other vault. Every test
// here has a DEFAULT vault A and a named vault B that differ, because a fixture
// whose default is the target passes whichever vault the command opens.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/detachlaunch"
	"github.com/suykerbuyk/vibe-palace/internal/embedder"
	"github.com/suykerbuyk/vibe-palace/internal/indexstore"
	"github.com/suykerbuyk/vibe-palace/internal/search"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/tools"
)

const (
	vrrID      = "11111111-1111-4111-8111-111111111111"
	vrrOtherID = "22222222-2222-4222-8222-222222222222"
)

// vrrVault makes dir a current-format vault holding projects, each with one
// iteration to index.
func vrrVault(t *testing.T, dir string, projects ...string) string {
	t.Helper()
	if err := surface.WriteFormat(dir, surface.RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		vrrWrite(t, filepath.Join(dir, "Projects", p, "iterations.md"),
			"# Iterations\n\n## Iteration 1 — "+p+"\n\nThe detached rebuild opens the vault it was given.\n")
	}
	return dir
}

func vrrWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// vrrPair is the default vault A (projects "onlya" and "both") and the named
// vault B (projects "onlyb" and "both"), with the cwd outside every checkout.
func vrrPair(t *testing.T) (a, b string) {
	t.Helper()
	a = vrrVault(t, setupTestVaultEnv(t), "onlya", "both")
	b = vrrVault(t, t.TempDir(), "onlyb", "both")
	stubVaultEmbedder(t, embedder.NewMock(384))
	t.Chdir(t.TempDir())
	return a, b
}

// vrrTree is every file under root with its content hash. vp.log and its
// rotation are LEFT OUT on purpose: the CLI pre-run attaches logging to the
// cwd's or default vault before any command reads its flags, as for every
// command that takes an explicit vault. That is the one thing a run that names B
// may still write in A.
func vrrTree(t *testing.T, root string) map[string][sha256.Size]byte {
	t.Helper()
	out := map[string][sha256.Size]byte{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), "vp.log") {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[rel] = sha256.Sum256(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func vrrSame(t *testing.T, what, root string, before map[string][sha256.Size]byte) {
	t.Helper()
	after := vrrTree(t, root)
	for p, h := range after {
		if old, ok := before[p]; !ok || old != h {
			t.Errorf("%s was written: %s", what, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			t.Errorf("%s lost %s", what, p)
		}
	}
}

// vrrRebuilt runs argv and requires it to rebuild project in b and to leave
// every vault in untouched as it was.
func vrrRebuilt(t *testing.T, argv []string, project, b string, untouched ...string) {
	t.Helper()
	if !slices.Contains(argv, "--vault-root") {
		t.Fatalf("PRESENCE: argv %v names no vault root", argv)
	}
	before := map[string]map[string][sha256.Size]byte{}
	for _, v := range untouched {
		before[v] = vrrTree(t, v)
	}
	bBefore := vrrTree(t, b)
	code, _, errOut := dispatchVPCaptured(t, argv...)
	if code != cli.ExitOK {
		t.Fatalf("vp %v: exit %d\nstderr: %s", argv, code, errOut)
	}
	if want := "vault_path source = flag:--vault-root"; !strings.Contains(errOut, want) {
		t.Errorf("vp %v: stderr lacks %q:\n%s", argv, want, errOut)
	}
	// The summary line lists only the archive pass, so judge by what was
	// written: the named project's index store in b, and no other project's.
	wrote := false
	index := filepath.Join("palace", ".local", "index") + string(filepath.Separator)
	for p, h := range vrrTree(t, b) {
		old, ok := bBefore[p]
		if (ok && old == h) || !strings.HasPrefix(p, index) || strings.HasPrefix(p, index+".") {
			continue
		}
		switch first, _, _ := strings.Cut(strings.TrimPrefix(p, index), string(filepath.Separator)); first {
		case project:
			wrote = true
		case "onlya", "onlyb", "both":
			t.Errorf("vp %v: rebuilt another project too: %s", argv, p)
		}
	}
	if !wrote {
		t.Errorf("vp %v: nothing was written under %s%s in the named vault", argv, index, project)
	}
	for _, v := range untouched {
		vrrSame(t, "the vault that was not named ("+v+")", v, before[v])
	}
}

// A typed command. "both" is the silent case: opening the wrong vault succeeds.
func TestVaultRootRebuildsTheNamedVault(t *testing.T) {
	for _, project := range []string{"onlyb", "both"} {
		t.Run(project, func(t *testing.T) {
			a, b := vrrPair(t)
			vrrRebuilt(t, []string{"index", "rebuild", project, "--vault-root", b}, project, b, a)
		})
	}
}

// A trailing slash and a symlink name the same vault.
func TestVaultRootAcceptsOtherSpellings(t *testing.T) {
	a, b := vrrPair(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(b, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	vrrRebuilt(t, []string{"index", "rebuild", "onlyb", "--vault-root", link + string(filepath.Separator)}, "onlyb", b, a)
}

// The working directory is a checkout whose own vault is a third one.
func TestVaultRootBeatsTheCheckoutItIsRunFrom(t *testing.T) {
	a, b := vrrPair(t)
	c := vrrVault(t, t.TempDir(), "both")
	vrrCheckout(t, "both", c)
	vrrRebuilt(t, []string{"index", "rebuild", "both", "--vault-root", b}, "both", b, a, c)
}

// vrrCheckout moves into a checkout of project whose local.toml names vault.
func vrrCheckout(t *testing.T, project, vault string) {
	t.Helper()
	dir := t.TempDir()
	vrrWrite(t, filepath.Join(dir, ".vibe-palace.toml"), "[project]\nname = \""+project+"\"\n")
	vrrWrite(t, filepath.Join(dir, ".vibe-palace", "local.toml"), "vault_path = \""+vault+"\"\n")
	t.Chdir(dir)
}

// Without the flag the vault still comes from the working directory.
func TestIndexRebuildWithoutVaultRootUsesTheCwdsVault(t *testing.T) {
	a, _ := vrrPair(t)
	c := vrrVault(t, t.TempDir(), "both")
	vrrCheckout(t, "both", c)
	before := vrrTree(t, a)
	code, out, errOut := dispatchVPCaptured(t, "index", "rebuild", "both")
	if code != cli.ExitOK {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	if strings.Contains(errOut, "flag:--vault-root") {
		t.Errorf("a run without the flag claims it: %s", errOut)
	}
	if _, err := os.Stat(filepath.Join(c, "palace", ".local", "index", "both")); err != nil {
		t.Errorf("the cwd's vault was not rebuilt: %v", err)
	}
	vrrSame(t, "the default vault", a, before)
}

// The three places vp itself starts a rebuild, each with the argv it emits.

func TestColdSearchLauncherArgvRebuildsItsOwnVault(t *testing.T) {
	a, b := vrrPair(t)
	var argv []string
	tools.NewRebuildLauncher(storage.NewVault(b), func(_ string, args []string, _ string) (int, error) {
		argv = slices.Clone(args)
		return 1, nil
	})("onlyb")
	vrrRebuilt(t, argv, "onlyb", b, a)
}

func TestDrainSpawnerArgvRebuildsItsOwnVault(t *testing.T) {
	a, b := vrrPair(t)
	var argv []string
	prev := drainRebuildLaunch
	drainRebuildLaunch = func(_ string, args []string, _ string) (int, error) {
		argv = slices.Clone(args)
		return 1, nil
	}
	defer func() { drainRebuildLaunch = prev }()
	spawnRebuildFor(storage.NewVault(b))("onlyb")
	vrrRebuilt(t, argv, "onlyb", b, a)
}

func TestRefreshIndexToolArgvRebuildsItsOwnVault(t *testing.T) {
	a, b := vrrPair(t)
	vault := storage.NewVault(b)
	eng := search.NewEngine(embedder.NewMock(384), vault, storage.Config{SearchDefaultLimit: 10, EmbedderModel: "test-model"})
	t.Cleanup(func() { eng.Close() })
	var argv []string
	tool := tools.RefreshIndexTool(eng, vault, detachlaunch.LaunchFunc(func(_ string, args []string, _ string) (int, error) {
		argv = slices.Clone(args)
		return 1, nil
	}))
	if _, err := tool.Handler(context.Background(), json.RawMessage(`{"project":"onlyb"}`)); err != nil {
		t.Fatal(err)
	}
	vrrRebuilt(t, argv, "onlyb", b, a)
}

// vrrRefused requires argv to be refused with every text in want, leaving every
// vault in untouched as it was.
func vrrRefused(t *testing.T, root string, wantCode int, want []string, untouched ...string) {
	t.Helper()
	before := map[string]map[string][sha256.Size]byte{}
	for _, v := range untouched {
		before[v] = vrrTree(t, v)
	}
	code, out, errOut := dispatchVPCaptured(t, "index", "rebuild", "both", "--vault-root", root)
	if code != wantCode {
		t.Errorf("--vault-root %s: exit %d, want %d\nstdout: %s\nstderr: %s", root, code, wantCode, out, errOut)
	}
	for _, w := range want {
		if !strings.Contains(errOut, w) {
			t.Errorf("--vault-root %s: stderr lacks %q:\n%s", root, w, errOut)
		}
	}
	for _, v := range untouched {
		vrrSame(t, v, v, before[v])
	}
}

func TestVaultRootRefusesWhatIsNotAVault(t *testing.T) {
	a, b := vrrPair(t)
	noManifest := t.TempDir()
	vrrWrite(t, filepath.Join(noManifest, "Projects", "both", "iterations.md"), "## Iteration 1 — x\n\ny\n")
	for _, tc := range []struct{ name, root, want string }{
		{"no vault.toml", noManifest, "is not a vault"},
		{"a directory inside a vault", filepath.Join(b, "Projects", "both"), "is not a vault"},
		{"missing", filepath.Join(b, "nope"), "is not a vault"},
		{"relative", "relative/vault", "must be absolute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vrrRefused(t, tc.root, cli.ExitUser, []string{tc.want}, a, b, noManifest)
		})
	}
	// The data-format gate can be downgraded; the manifest requirement cannot.
	t.Run("no vault.toml, format gate set to warn", func(t *testing.T) {
		t.Setenv("VP_FORMAT_GATE", "warn")
		vrrRefused(t, noManifest, cli.ExitUser, []string{"is not a vault"}, a, noManifest)
	})
}

func TestVaultRootFailsTheFormatGateOfTheNamedVault(t *testing.T) {
	a, b := vrrPair(t)
	vrrWrite(t, filepath.Join(b, ".vibe-palace", "vault.toml"), "format = 1\n")
	vrrRefused(t, b, cli.ExitSystem, []string{"format"}, a, b)
}

// vrrRegistry writes a host registry whose default is a, plus extra entries, and
// gives a the id it caches.
func vrrRegistry(t *testing.T, a, extra string) {
	t.Helper()
	vrrIdentify(t, a, vrrID)
	vrrWrite(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "vibe-palace", "config.toml"),
		"vault_path = \""+a+"\"\n\n[vaults.a]\npath = \""+a+"\"\nid = \""+vrrID+"\"\ndefault = true\n"+extra)
}

func vrrIdentify(t *testing.T, vault, id string) {
	t.Helper()
	vrrWrite(t, filepath.Join(vault, ".vibe-palace", "vault.toml"), "format = 2\nid = \""+id+"\"\nname = \"v\"\n")
}

func TestVaultRootAppliesTheRegistryChecks(t *testing.T) {
	t.Run("registered mirror", func(t *testing.T) {
		a, b := vrrPair(t)
		vrrRegistry(t, a, "\n[vaults.m]\npath = \""+b+"\"\nid = \""+vrrID+"\"\nmirror = true\n")
		vrrIdentify(t, b, vrrID)
		vrrRefused(t, b, cli.ExitUser, []string{"is registered as the mirror", "vault binding rejected"}, a, b)
	})
	t.Run("another id at a registered path", func(t *testing.T) {
		a, b := vrrPair(t)
		vrrRegistry(t, a, "\n[vaults.b]\npath = \""+b+"\"\nid = \""+vrrOtherID+"\"\n")
		vrrIdentify(t, b, "33333333-3333-4333-8333-333333333333")
		vrrRefused(t, b, cli.ExitUser, []string{"now holds a different vault"}, a, b)
	})
	t.Run("invalid registry", func(t *testing.T) {
		a, b := vrrPair(t)
		c := vrrVault(t, t.TempDir())
		vrrRegistry(t, a, "\n[vaults.c]\npath = \""+c+"\"\ndefault = true\n")
		vrrRefused(t, b, cli.ExitUser, []string{"the registry is invalid"}, a, b)
	})
	// A rehearsal copy is no entry's path, so it is accepted even with the
	// original's id.
	t.Run("unregistered copy with the default's id", func(t *testing.T) {
		a, b := vrrPair(t)
		vrrRegistry(t, a, "")
		vrrIdentify(t, b, vrrID)
		vrrRebuilt(t, []string{"index", "rebuild", "onlyb", "--vault-root", b}, "onlyb", b, a)
	})
}

func TestAFailedRebuildIsWarnedInTheNamedVaultsLog(t *testing.T) {
	warned := func(t *testing.T, vault string) bool {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(vault, "palace", ".local", "vp.log"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Contains(string(data), "vp index rebuild: failed")
	}
	t.Run("failure", func(t *testing.T) {
		a, b := vrrPair(t)
		if code, _, _ := dispatchVPCaptured(t, "index", "rebuild", "nosuch", "--vault-root", b); code == cli.ExitOK {
			t.Fatal("PRESENCE: the rebuild of an unknown project succeeded")
		}
		if !warned(t, b) {
			t.Error("the failure left no warning in the named vault's vp.log")
		}
		if warned(t, a) {
			t.Error("the warning went to the default vault's vp.log")
		}
	})
	t.Run("run lock held", func(t *testing.T) {
		_, b := vrrPair(t)
		held, ok, err := indexstore.TryRunLock(storage.NewVault(b), indexstore.KindRebuild, "onlyb")
		if err != nil || !ok {
			t.Fatalf("PRESENCE: could not take the run lock: ok=%v err=%v", ok, err)
		}
		defer held.Release()
		code, _, errOut := dispatchVPCaptured(t, "index", "rebuild", "onlyb", "--vault-root", b)
		if code != cli.ExitUser || !strings.Contains(errOut, "holds the run lock") {
			t.Fatalf("PRESENCE: exit %d, stderr %s", code, errOut)
		}
		if warned(t, b) {
			t.Error("a held run lock is normal and must not warn")
		}
	})
}
