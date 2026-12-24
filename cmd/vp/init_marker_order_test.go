// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/onboard"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// `vp init` writes the checkout's own identity marker before it resolves a
// vault, so the vault it scaffolds into is the one every later command in that
// checkout resolves. All against the real resolver and real config files.

const ancestorMarkerBody = "[project]\nname = \"parent\"\n"

// nestedProject is a project under a directory that carries another project's
// marker, both under HOME.
func nestedProject(t *testing.T, home string) (proj, ancestorMarker string) {
	t.Helper()
	ancestorMarker = filepath.Join(home, "code", project.ConfigFileName)
	writeTestFile(t, ancestorMarker, ancestorMarkerBody)
	return reportProject(t, home, filepath.Join("sub", "demo")), ancestorMarker
}

// bindInConfig appends a [project_vaults] entry to the host config by hand.
func bindInConfig(t *testing.T, cfg, slug, vault string) {
	t.Helper()
	body, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, cfg, string(body)+"\n[project_vaults]\n"+slug+" = \""+vault+"\"\n")
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// reportedVault is the path in the one pre-scaffold report line.
func reportedVault(t *testing.T, lines []string) string {
	t.Helper()
	if len(lines) != 1 {
		t.Fatalf("pre-scaffold report lines = %q, want exactly one", lines)
	}
	rest, ok := strings.CutPrefix(lines[0], "vp init: project vault = ")
	if !ok {
		t.Fatalf("report line names no vault: %q", lines[0])
	}
	path, _, ok := strings.Cut(rest, "  (source: ")
	if !ok {
		t.Fatalf("report line has no source: %q", lines[0])
	}
	return path
}

func TestInitResolvesThroughTheCheckoutsOwnMarker(t *testing.T) {
	type vaults struct{ def, other, x string }
	cases := []struct {
		name string
		// setup returns the project directory, the flags after --name, and the
		// vault the scaffold belongs in.
		setup func(t *testing.T, home, cfg string, v vaults) (proj string, flags []string, want string)
	}{
		{
			name: "ancestor-marker/no-git-override",
			setup: func(t *testing.T, home, _ string, v vaults) (string, []string, string) {
				proj, _ := nestedProject(t, home)
				return proj, []string{"--vault-path", v.x, "--no-git"}, v.x
			},
		},
		{
			name: "ancestor-bound/plain-init",
			setup: func(t *testing.T, home, cfg string, v vaults) (string, []string, string) {
				proj, _ := nestedProject(t, home)
				bindInConfig(t, cfg, "parent", v.other)
				return proj, nil, v.def
			},
		},
		{
			name: "slug-bound/no-marker-yet",
			setup: func(t *testing.T, home, cfg string, v vaults) (string, []string, string) {
				bindInConfig(t, cfg, "demo", v.other)
				return reportProject(t, home, "demo"), nil, v.other
			},
		},
		{
			name: "ancestor-marker/git-vault-bind",
			setup: func(t *testing.T, home, _ string, v vaults) (string, []string, string) {
				proj, _ := nestedProject(t, home)
				return proj, []string{"--vault-path", v.x}, v.x
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, cfg, def := existingHostEnv(t)
			v := vaults{def: def, other: t.TempDir(), x: filepath.Join(t.TempDir(), "x")}
			makeGitVaultWithOrigin(t, v.other)
			proj, flags, want := tc.setup(t, home, cfg, v)
			ancestor := filepath.Join(home, "code", project.ConfigFileName)
			hadAncestor := pathExists(ancestor)
			lines := recordReport(t, nil)

			code, out := runInit(t, append([]string{proj, "--name", "demo"}, flags...)...)
			if code != cli.ExitOK {
				t.Fatalf("exit = %d\n%s", code, out)
			}

			if got := reportedVault(t, *lines); !samePath(got, want) {
				t.Errorf("reported vault = %s, want %s", got, want)
			}
			for _, vault := range []string{v.def, v.other, v.x} {
				has := pathExists(filepath.Join(vault, "Projects", "demo"))
				if vault == want && !has {
					t.Errorf("%s was not scaffolded\n%s", vault, out)
				}
				if vault != want && has {
					t.Errorf("%s gained Projects/demo; want only %s", vault, want)
				}
			}
			after, _, err := storage.ResolveVaultPath(proj)
			if err != nil {
				t.Fatalf("resolve after init: %v", err)
			}
			if !samePath(after, want) {
				t.Errorf("after init the checkout resolves %s, want %s", after, want)
			}

			own, err := project.LocateMarker(proj)
			if err != nil {
				t.Fatal(err)
			}
			if !samePath(filepath.Dir(own.Path), proj) || own.Name != "demo" {
				t.Errorf("marker = %s (name %q), want the project's own, named demo", own.Path, own.Name)
			}
			if hadAncestor {
				if b, _ := os.ReadFile(ancestor); string(b) != ancestorMarkerBody {
					t.Errorf("ancestor marker changed:\n%s", b)
				}
			}
			// The row still says the marker was created, and on what evidence.
			row := "[pass] Project config: created " + filepath.Join(proj, project.ConfigFileName)
			if f := flat(out); !strings.Contains(f, row) {
				t.Errorf("want %q in:\n%s", row, out)
			}
		})
	}
}

func TestInitProjectConfigRowNamesTheSignalFromBeforeTheWrite(t *testing.T) {
	home, _, _ := existingHostEnv(t)
	proj := reportProject(t, home, "fresh")
	recordReport(t, nil)

	code, out := runInit(t, proj, "--name", "fresh")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	want := "[pass] Project config: created " + filepath.Join(proj, project.ConfigFileName) + " (fresh, go.mod detected)"
	if !strings.Contains(flat(out), want) {
		t.Errorf("want %q in:\n%s", want, out)
	}
}

func TestInitWritesNoMarkerWithoutAProjectSignal(t *testing.T) {
	home, _, _ := existingHostEnv(t)
	dir := filepath.Join(home, "plain")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	code, out := runInit(t, dir, "--name", "plain")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	if pathExists(filepath.Join(dir, project.ConfigFileName)) {
		t.Errorf("a marker was written into a directory with no project signal\n%s", out)
	}
}

func TestInitDryRunWritesNoMarker(t *testing.T) {
	home, _, _ := existingHostEnv(t)
	proj, _ := nestedProject(t, home)

	code, out := runInit(t, proj, "--name", "demo", "--dry-run")
	if code != cli.ExitOK {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	if pathExists(filepath.Join(proj, project.ConfigFileName)) {
		t.Errorf("--dry-run wrote a marker\n%s", out)
	}
}

func TestEnsureIdentityMarkerLeavesAnExistingMarkerByteIdentical(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, project.ConfigFileName)
	const body = "# kept by hand\n[project]\nname = \"other-name\"\n"
	writeTestFile(t, path, body)

	req := onboard.Request{ProjectDir: dir, Slug: "demo"}
	if err := ensureIdentityMarker(&req); err != nil {
		t.Fatalf("existing marker: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != body {
		t.Errorf("marker changed (err %v):\n%s", err, b)
	}
	if req.SignalBeforeMarker != project.SignalNone {
		t.Errorf("SignalBeforeMarker = %q for a marker the helper did not create", req.SignalBeforeMarker)
	}
}

// A marker that cannot be examined or written stops init before the bind, the
// override and the scaffold.
func TestInitStopsWhenTheMarkerCannotBeWritten(t *testing.T) {
	symlink := func(target string) func(t *testing.T, marker string) {
		return func(t *testing.T, marker string) {
			if err := os.Symlink(target, marker); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}
	}
	obstacles := []struct {
		name     string
		obstruct func(t *testing.T, marker string)
		isLink   bool
	}{
		// A symlink to itself: stat fails with something other than not-exist.
		{"stat-error", symlink(project.ConfigFileName), true},
		// Stat says not-exist, but the entry is there and is not ours to replace.
		{"dangling-symlink", symlink("nowhere"), true},
		// The write's temp path is a directory, so the write itself fails.
		{"write-fails", func(t *testing.T, marker string) {
			if err := os.Mkdir(marker+".tmp", 0o755); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, o := range obstacles {
		// An absent x takes the git-vault bind path; --no-git takes the override.
		for _, route := range []struct {
			name  string
			flags []string
		}{{"bind", nil}, {"override", []string{"--no-git"}}} {
			t.Run(o.name+"/"+route.name, func(t *testing.T) {
				home, cfg, def := existingHostEnv(t)
				proj := reportProject(t, home, "demo")
				marker := filepath.Join(proj, project.ConfigFileName)
				o.obstruct(t, marker)
				x := filepath.Join(t.TempDir(), "x")
				lines := recordReport(t, nil)

				code, out := runInit(t, append([]string{proj, "--name", "demo", "--vault-path", x}, route.flags...)...)
				if code != cli.ExitSystem {
					t.Fatalf("exit = %d, want %d\n%s", code, cli.ExitSystem, out)
				}
				if !strings.Contains(flat(out), "[FAIL] Project config: write identity marker: ") {
					t.Errorf("want a Project config Fail row:\n%s", out)
				}
				if len(*lines) != 0 {
					t.Errorf("a vault was resolved: %q", *lines)
				}
				for _, vault := range []string{def, x} {
					if pathExists(filepath.Join(vault, "Projects", "demo")) {
						t.Errorf("%s was scaffolded", vault)
					}
				}
				if pathExists(filepath.Join(proj, ".vibe-palace", "local.toml")) {
					t.Errorf("the override was written")
				}
				if b, err := os.ReadFile(cfg); err != nil || strings.Contains(string(b), "[project_vaults]") {
					t.Errorf("a binding was written (err %v):\n%s", err, b)
				}
				if o.isLink {
					if fi, err := os.Lstat(marker); err != nil || fi.Mode()&os.ModeSymlink == 0 {
						t.Errorf("the symlink at the marker path was replaced (err %v)", err)
					}
				}
			})
		}
	}
}
