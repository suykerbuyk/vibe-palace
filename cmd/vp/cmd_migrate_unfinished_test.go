// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// migrateRow is one writing `vp migrate` subcommand: a vault it has work to do
// in, and the argument lists that write and that only preview.
type migrateRow struct {
	files func() map[string]string
	// write and dry take the vault root and a scratch directory outside it.
	write func(root, scratch string) [][]string
	dry   func(root, scratch string) [][]string
	// dryRefuses marks a command whose own storage guard refuses its dry run.
	dryRefuses bool
}

// migrateReadOnly are the `vp migrate` subcommands that write nothing.
var migrateReadOnly = map[string]bool{"migrate kg-census": true}

// planFirst is a row for a command that takes --vault and writes on applyFlag.
func planFirst(applyFlag string, files map[string]string) migrateRow {
	return migrateRow{
		files: func() map[string]string { return files },
		write: func(root, _ string) [][]string { return [][]string{{"--vault", root, applyFlag}} },
		dry:   func(root, _ string) [][]string { return [][]string{{"--vault", root}} },
	}
}

func migrateRows() map[string]migrateRow {
	const (
		tasks = "Projects/proj/tasks/"
		iters = "Projects/proj/iterations.md"
	)
	head := func(status string) string {
		return "# T\n\n**Status:** " + status + "\n**Priority:** medium\n"
	}

	authored := planFirst("--yes", map[string]string{
		".vibe-palace/vault.toml":               fmt.Sprintf("format = %d\n", surface.RequiredDataFormat),
		"Projects/proj/.surface":                fmt.Sprintf("surface = %d\n", surface.MCPSurfaceVersion),
		"palace/proj/drawers/d1.md":             "drawer\n",
		"palace/proj/kg/triples/authored.json":  `{"subject":"a","predicate":"uses","object":"b"}` + "\n",
		"palace/proj/kg/triples/extracted.json": `{"subject":"c","predicate":"uses","object":"d","extracted_at":"2026-01-01","source_session":"s1"}` + "\n",
	})
	authored.write = func(root, scratch string) [][]string {
		return [][]string{{"--vault", root, "--yes", "--attest", filepath.Join(scratch, "attest.txt")}}
	}
	authored.dryRefuses = true

	return map[string]migrateRow{
		"migrate iteration-headings": planFirst("--apply", map[string]string{
			iters: "# proj — Iteration Narratives\n\n---\n## Iteration 9: colon separated\n\nbody\n",
		}),
		"migrate iterations-preamble": planFirst("--apply", map[string]string{
			iters: "# proj — Iteration Narratives\n\n<!-- Each iteration gets a section below, newest first.\n" +
				"     An \"iteration\" is a logical unit of work (feature, fix, refactor)\n" +
				"     that may span multiple sessions. -->\n\n---\n## Iteration 1 — a\n\nbody\n",
		}),
		"migrate task-preamble": planFirst("--apply", map[string]string{
			tasks + "t1.md": head("planning") + "\nstray prose\n\n## Context\n\nbody\n",
		}),
		"migrate task-status": planFirst("--apply", map[string]string{
			tasks + "done/t1.md": head("planning") + "\n## Context\n\nbody\n",
		}),
		"migrate task-header": planFirst("--apply", map[string]string{
			tasks + "t1.md": "# T\nStatus: Planned (reviewed)\n\n## Context\n\nbody\n",
		}),
		"migrate task-header-block": planFirst("--apply", map[string]string{
			tasks + "done/t1.md": "# T\n\n## Context\n\nbody\n",
		}),
		"migrate task-header-shape": planFirst("--apply", map[string]string{
			tasks + "done/t1.md": head("retired") + "\n## Context\n\nbody\n\n**Priority:** high\n",
		}),
		"migrate task-header-spacing": planFirst("--apply", map[string]string{
			tasks + "t1.md": head("planning") + "**Filed:** 2026-05-13\n\n## Context\n\nbody\n",
		}),
		"migrate task-sections": planFirst("--apply", map[string]string{
			tasks + "done/t1.md": head("done") + "\n### Context\n\nbody\n",
		}),
		"migrate task-board-fields": planFirst("--apply", map[string]string{
			tasks + "t1.md": head("pending") + "\n## Context\n\nbody\n",
		}),
		"migrate project-configs": planFirst("--apply", map[string]string{
			"Projects/proj/config.toml": "[search]\nk = 5\n",
			"Projects/proj/.surface":    fmt.Sprintf("surface = %d\n", surface.MCPSurfaceVersion),
		}),
		"migrate authored-only-palace": authored,
		"migrate kg-filenames": {
			files: func() map[string]string {
				return map[string]string{
					"palace/proj/kg/triples/src/main.rs--m--s1.json": `{"subject":"src/main.rs","predicate":"m","object":"s1"}` + "\n",
				}
			},
			write: func(_, _ string) [][]string { return [][]string{{"--yes"}} },
			dry:   func(_, _ string) [][]string { return [][]string{{}} },
		},
		"migrate vibevault": {
			files: func() map[string]string {
				return map[string]string{
					"Projects/proj/sessions/2026-04-01-01.md": "---\nsession_id: \"2026-04-01-01\"\nproject: proj\n" +
						"date: \"2026-04-01\"\ntitle: \"S\"\nsummary: \"s\"\ntag: exploration\n---\n\n## Notes\n\nbody\n",
				}
			},
			// --dry-run wins over --yes, which only accepts slug suggestions.
			write: func(_, _ string) [][]string { return [][]string{{}, {"--yes"}} },
			dry:   func(_, _ string) [][]string { return [][]string{{"--dry-run"}, {"--dry-run", "--yes"}} },
		},
		"migrate mempalace": {
			files: func() map[string]string { return nil },
			write: func(_, scratch string) [][]string {
				return [][]string{{"--export-path", filepath.Join(scratch, "export.json"), "--project", "proj"}}
			},
			dry: func(_, scratch string) [][]string {
				return [][]string{{"--export-path", filepath.Join(scratch, "export.json"), "--project", "proj", "--dry-run"}}
			},
		},
	}
}

// vaultStates are the git states a migration must not write into. phrase is how
// the guard names each. A rebase stopped at `edit` has a clean tree, so no
// clean-tree check hides a missing gate there.
var vaultStates = []struct{ name, phrase string }{
	{"rebase-edit", "a rebase is unfinished"},
	{"revert", "a revert is unfinished"},
	{"merge", "a merge is unfinished"},
}

// migrateScratch writes the input files that live outside the vault.
func migrateScratch(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mkfile(t, dir, "attest.txt", fmt.Sprintf("writer-hosts: hostA=v%d.%d.0@2026-10-09\nquantum-ng-rows-closed: 2026-10-08\n",
		surface.MCPSurfaceVersion, surface.RequiredDataFormat))
	// Entities and triples only: nothing to embed, so no model is loaded.
	mkfile(t, dir, "export.json", `{"exported_at":"2026-01-01T00:00:00Z","drawers":[],`+
		`"entities":[{"id":"e1","name":"thing","type":"x","created_at":"2026-01-01T00:00:00Z"}],`+
		`"triples":[{"subject":"a","predicate":"uses","object":"b","valid_from":"2026-01-01"}]}`)
	return dir
}

// migrateVault builds a committed vault at root holding files, in state (empty
// for a healthy one).
func unfinishedMigrationVault(t *testing.T, root string, files map[string]string, state string) {
	t.Helper()
	gitRun(t, root, "init", "-q", "-b", "main")
	gitRun(t, root, "config", "user.email", "test@test.com")
	gitRun(t, root, "config", "user.name", "Test")
	mkfile(t, root, ".gitignore", "palace/.local/\n*.bak\n*.new\n.vp-locks/\n.vp-fs-probe-*\n")
	mkfile(t, root, "Projects/proj/resume.md", "# proj\n")
	for rel, content := range files {
		mkfile(t, root, rel, content)
	}
	commit := func(content, msg string) {
		mkfile(t, root, "shared.md", content)
		gitRun(t, root, "add", "-A")
		gitRun(t, root, "commit", "-q", "-m", msg)
	}
	commit("a\n", "a")
	commit("b\n", "b")
	commit("c\n", "c")

	// The stopping command exits non-zero, or zero for an `edit` stop.
	stop := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_SEQUENCE_EDITOR=sed -i.orig 1s/^pick/edit/")
		out, _ := cmd.CombinedOutput()
		t.Logf("git %v: %s", args, out)
	}
	marker := ""
	switch state {
	case "rebase-edit":
		stop("rebase", "-i", "HEAD~1")
		marker = "rebase-merge"
	case "revert":
		stop("revert", "--no-edit", "HEAD~1")
		marker = "REVERT_HEAD"
	case "merge":
		gitRun(t, root, "checkout", "-q", "-b", "side", "HEAD~1")
		commit("x\n", "side")
		gitRun(t, root, "checkout", "-q", "main")
		stop("merge", "side")
		marker = "MERGE_HEAD"
	default:
		return
	}
	if _, err := os.Stat(filepath.Join(root, ".git", marker)); err != nil {
		t.Fatalf("fixture did not stop in state %s: %v", state, err)
	}
}

// vaultSnapshot is every file under root outside .git, the index and the refs.
// locks says whether the vault lock sidecars count.
func vaultSnapshot(t *testing.T, root string, locks bool) map[string]string {
	t.Helper()
	snap := map[string]string{
		"<index>": gitRun(t, root, "ls-files", "-s"),
		"<refs>":  gitRun(t, root, "for-each-ref") + gitRun(t, root, "rev-parse", "HEAD"),
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || (!locks && d.Name() == ".vp-locks") {
				return filepath.SkipDir
			}
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		snap[rel] = fmt.Sprintf("%x", sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func changedPaths(before, after map[string]string) []string {
	all := maps.Clone(before)
	maps.Copy(all, after)
	var out []string
	for k := range all {
		if before[k] != after[k] {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func registeredCommands() *cli.Registry {
	info := cli.BuildInfo{Version: "test"}
	reg := cli.NewRegistry(info)
	registerAll(reg, info)
	return reg
}

// TestEveryMigrateSubcommandHasAnUnfinishedVaultRow fails when a `vp migrate`
// subcommand is registered without saying, in the table below, how it behaves in
// an unfinished vault.
func TestEveryMigrateSubcommandHasAnUnfinishedVaultRow(t *testing.T) {
	rows := migrateRows()
	registered := map[string]bool{}
	registeredCommands().Each(func(c *cli.Command) {
		if !strings.HasPrefix(c.Name, "migrate ") {
			return
		}
		registered[c.Name] = true
		if _, ok := rows[c.Name]; !ok && !migrateReadOnly[c.Name] {
			t.Errorf("%q has no row in migrateRows: a subcommand that writes must call gateMigration "+
				"(or take its root from openMigrationVault) and be listed there; one that writes nothing "+
				"goes in migrateReadOnly", c.Name)
		}
	})
	for _, name := range slices.Concat(slices.Collect(maps.Keys(rows)), slices.Collect(maps.Keys(migrateReadOnly))) {
		if !registered[name] {
			t.Errorf("%q is listed but not registered", name)
		}
	}
}

// TestMigrationsAndUnfinishedVaults runs every writing `vp migrate` subcommand
// in a healthy vault and in each unfinished state.
func TestMigrationsAndUnfinishedVaults(t *testing.T) {
	const warning = "warning: the write run would be refused: refusing to apply this migration: "
	reg := registeredCommands()
	rows := migrateRows()
	for _, name := range slices.Sorted(maps.Keys(rows)) {
		row := rows[name]
		cmd, ok := reg.Lookup(name)
		if !ok {
			t.Errorf("%q is not registered", name)
			continue
		}
		// run builds a fresh vault in state and runs one argument list in it.
		run := func(t *testing.T, state string, argsOf func(root, scratch string) [][]string, i int) (code int, stderr string, changed, changedNoLocks []string) {
			t.Helper()
			root := t.TempDir()
			setupTestVaultEnvAt(t, root)
			t.Chdir(t.TempDir())
			unfinishedMigrationVault(t, root, row.files(), state)
			args := argsOf(root, migrateScratch(t))[i]
			before, beforeNoLocks := vaultSnapshot(t, root, true), vaultSnapshot(t, root, false)
			_, stderr, code = runVaultCmdCapturingBoth(t, cmd, args...)
			return code, stderr, changedPaths(before, vaultSnapshot(t, root, true)),
				changedPaths(beforeNoLocks, vaultSnapshot(t, root, false))
		}
		writes, dries := len(row.write("", "")), len(row.dry("", ""))

		for i := range writes {
			flags := strings.Join(flagsOnly(row.write("", "")[i]), " ")
			// The control: without it, "nothing changed" could mean the
			// fixture gave the command nothing to do.
			t.Run(fmt.Sprintf("%s/healthy/write %s", name, flags), func(t *testing.T) {
				code, stderr, _, changed := run(t, "", row.write, i)
				if code != cli.ExitOK || len(changed) == 0 {
					t.Fatalf("exit %d, changed %v: the fixture must give the command something to write\n%s", code, changed, stderr)
				}
			})
			for _, st := range vaultStates {
				t.Run(fmt.Sprintf("%s/%s/write %s", name, st.name, flags), func(t *testing.T) {
					code, stderr, _, changed := run(t, st.name, row.write, i)
					if code != cli.ExitUser {
						t.Errorf("exit = %d, want %d\n%s", code, cli.ExitUser, stderr)
					}
					// The gate's own wording: the storage guards behind
					// project-configs and authored-only word theirs otherwise.
					want := "vp " + name + ": refusing to migrate the vault: " + st.phrase
					if !strings.Contains(stderr, want) {
						t.Errorf("stderr lacks %q:\n%s", want, stderr)
					}
					if len(changed) != 0 {
						t.Errorf("a refused run changed %v", changed)
					}
				})
			}
		}

		for i := range dries {
			flags := strings.Join(flagsOnly(row.dry("", "")[i]), " ")
			t.Run(fmt.Sprintf("%s/healthy/dry %s", name, flags), func(t *testing.T) {
				code, stderr, _, changed := run(t, "", row.dry, i)
				if code != cli.ExitOK || len(changed) != 0 || strings.Contains(stderr, "would be refused") {
					t.Errorf("exit %d, changed %v, stderr:\n%s", code, changed, stderr)
				}
			})
			for _, st := range vaultStates {
				t.Run(fmt.Sprintf("%s/%s/dry %s", name, st.name, flags), func(t *testing.T) {
					code, stderr, changed, changedNoLocks := run(t, st.name, row.dry, i)
					if want := "vp " + name + ": " + warning + st.phrase; !strings.Contains(stderr, want) {
						t.Errorf("stderr lacks %q:\n%s", want, stderr)
					}
					wantCode := cli.ExitOK
					if row.dryRefuses {
						// Its storage guard takes the vault lock to refuse.
						wantCode, changed = cli.ExitUser, changedNoLocks
					}
					if code != wantCode {
						t.Errorf("exit = %d, want %d\n%s", code, wantCode, stderr)
					}
					if len(changed) != 0 {
						t.Errorf("a dry run changed %v", changed)
					}
				})
			}
		}
	}
}

// flagsOnly drops the per-test paths from args, for a stable subtest name.
func flagsOnly(args []string) []string {
	var out []string
	for _, a := range args {
		if strings.HasPrefix(a, "--") {
			out = append(out, a)
		}
	}
	return out
}

// The gate is given the root the run will write, not the configured one: here
// the configured vault is healthy and the written one is not.
func TestMigrationGateUsesTheWrittenVault(t *testing.T) {
	rows := migrateRows()
	reg := registeredCommands()
	for _, tc := range []struct{ name, how string }{
		{"migrate task-header", "--vault"},
		{"migrate mempalace", "[project_vaults]"},
	} {
		t.Run(tc.name+" "+tc.how, func(t *testing.T) {
			healthy, target := t.TempDir(), t.TempDir()
			setupTestVaultEnvAt(t, healthy)
			t.Chdir(t.TempDir())
			unfinishedMigrationVault(t, healthy, nil, "")
			files := map[string]string{".vibe-palace/vault.toml": fmt.Sprintf("format = %d\n", surface.RequiredDataFormat)}
			maps.Copy(files, rows[tc.name].files())
			unfinishedMigrationVault(t, target, files, "rebase-edit")
			if tc.how == "[project_vaults]" {
				mkfile(t, os.Getenv("XDG_CONFIG_HOME"), "vibe-palace/config.toml",
					fmt.Sprintf("vault_path = %q\n[project_vaults]\nproj = %q\n", healthy, target))
			}
			args := rows[tc.name].write(target, migrateScratch(t))[0]
			cmd, _ := reg.Lookup(tc.name)
			before := vaultSnapshot(t, target, false)
			_, stderr, code := runVaultCmdCapturingBoth(t, cmd, args...)
			if code != cli.ExitUser || !strings.Contains(stderr, "a rebase is unfinished in "+target) {
				t.Errorf("exit %d, stderr:\n%s", code, stderr)
			}
			if changed := changedPaths(before, vaultSnapshot(t, target, false)); len(changed) != 0 {
				t.Errorf("a refused run changed %v", changed)
			}
		})
	}
}
