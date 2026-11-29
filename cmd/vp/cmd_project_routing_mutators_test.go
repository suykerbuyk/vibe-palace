// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// Audit unit 2 (task audit-cli-project-flag-vault-routing): the mutating CLI
// commands that take --project write the vault the project ROUTES to, and
// fail-stop on THAT vault's surface stamp, not the global vault's (finding F4).
//
// Same two-vault host as cmd_xvault_routing_test.go. Every row runs the command's
// REAL Run closure (from the registry, so the mutates() wrapper is the real one)
// with the cwd changed, and no row invents a dry-run mode.
//
// Two tests per row and direction:
//
//	refuses: the ROUTED vault carries a newer stamp -> exit ExitSystem, the refusal
//	         names the routed vault's stamp dir, and NEITHER vault changed.
//	admits:  the cwd's vault (the global vault for A->B) carries a newer stamp and the
//	         routed vault is current -> the command is not refused. Where the row has
//	         a hermetic write fixture the write lands in the routed vault and the
//	         other vault's content digest is unchanged.
//
// Rows without a write fixture (archive link, migrate mempalace and the three
// rooms commands, which reach an LLM or an index) prove the gate half only; that
// is stated in each row.

type mutDir struct {
	name, cwd, project, task, target, other string
}

func mutDirs(h *xvHost) []mutDir {
	return []mutDir{
		{"A->B", h.cwdA, "qproj", "q-task", h.vaultB, h.vaultA},
		{"B->A", h.cwdB, "personal", "p-task", h.vaultA, h.vaultB},
	}
}

type mutRow struct {
	name string
	// args builds the real invocation's arguments, seeding any fixture into the
	// TARGET vault first. full is true when the row has a hermetic write fixture.
	args func(t *testing.T, h *xvHost, d mutDir) []string
	full bool
	// wrote reports the write by looking at the routed vault (full rows only).
	wrote func(t *testing.T, d mutDir) bool
}

func mutCommand(t *testing.T, name string) *cli.Command {
	t.Helper()
	reg, _, _ := testRegistry()
	var found *cli.Command
	reg.Each(func(c *cli.Command) {
		if c.Name == name {
			found = c
		}
	})
	if found == nil {
		t.Fatalf("command %q is not registered", name)
	}
	if !found.RoutesProject || !found.MutatesVault {
		t.Fatalf("command %q must be RoutesProject and MutatesVault (RoutesProject=%v MutatesVault=%v)", name, found.RoutesProject, found.MutatesVault)
	}
	return found
}

func mutRows() []mutRow {
	return []mutRow{
		{
			name: "tasks edit",
			full: true,
			args: func(t *testing.T, h *xvHost, d mutDir) []string {
				t.Setenv("VP_ASSUME_TTY", "1")
				stub := writeStubEditor(t, t.TempDir(), "printf '\\nEDITED-BY-STUB\\n' >> \"$1\"\n")
				t.Setenv("VISUAL", stub)
				return []string{d.task, "--project", d.project}
			},
			wrote: func(t *testing.T, d mutDir) bool {
				_, content, err := storage.NewVault(d.target).GetTask(d.project, d.task)
				return err == nil && strings.Contains(content, "EDITED-BY-STUB")
			},
		},
		{
			name: "archive create",
			full: true,
			args: func(t *testing.T, h *xvHost, d mutDir) []string {
				src := filepath.Join(t.TempDir(), "sess.jsonl")
				snapWrite(t, src, `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}`+"\n")
				return []string{"--session-id", "sess-mut-create", "--source", src, "--project", d.project}
			},
			wrote: func(t *testing.T, d mutDir) bool {
				m, _ := filepath.Glob(filepath.Join(d.target, "Projects", d.project, "transcripts", "*.manifest.json"))
				return len(m) > 0
			},
		},
		{
			name: "archive repair-manifest",
			full: true,
			args: func(t *testing.T, h *xvHost, d mutDir) []string {
				res, err := archive.Create(archive.CreateOptions{
					Adapter: archive.InlineAdapterName, SessionID: "sess-mut-repair",
					SourceContent: []byte(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}` + "\n"),
					VaultRoot:     d.target, ProjectSlug: d.project, Now: time.Now().Add(-2 * time.Hour),
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(res.ManifestPath); err != nil {
					t.Fatal(err)
				}
				old := time.Now().Add(-time.Hour)
				if err := os.Chtimes(res.ArchivePath, old, old); err != nil {
					t.Fatal(err)
				}
				name := strings.TrimSuffix(filepath.Base(res.ArchivePath), ".jsonl.zst")
				return []string{name, "-p", d.project, "--adapter", "claude-code", "--captured-at", "2026-11-01T12:00:00Z"}
			},
			wrote: func(t *testing.T, d mutDir) bool {
				m, _ := filepath.Glob(filepath.Join(d.target, "Projects", d.project, "transcripts", "*.manifest.json"))
				return len(m) > 0
			},
		},
		{
			name: "absorb",
			full: true,
			args: func(t *testing.T, h *xvHost, d mutDir) []string {
				return []string{"--yes", "--no-stage", "--project", d.project, "--project-root", writeAbsorbFixture(t)}
			},
			// absorb writes notes, scratch and vault-project files under Projects/<slug>/.
			wrote: nil,
		},
		{
			name: "archive link", // gate half only: ApplyBackfill needs a stranded manifest pair
			args: func(t *testing.T, h *xvHost, d mutDir) []string {
				return []string{"no-such-session", "--project", d.project}
			},
		},
		{
			name: "migrate mempalace", // gate half only: it imports into a host-local index
			args: func(t *testing.T, h *xvHost, d mutDir) []string {
				p := filepath.Join(t.TempDir(), "export.json")
				snapWrite(t, p, `{"exported_at":"2026-11-01T00:00:00Z","drawers":[],"entities":[],"triples":[]}`)
				return []string{"--export-path", p, "--project", d.project}
			},
		},
		{
			name: "audit rooms", // gate half only: relabelling reaches the classifier
			args: func(t *testing.T, h *xvHost, d mutDir) []string { return []string{"--apply", "--project", d.project} },
		},
		{
			name: "discover rooms", // gate half only: it reaches an LLM
			args: func(t *testing.T, h *xvHost, d mutDir) []string { return []string{"--apply", "--project", d.project} },
		},
		{
			name: "tune rooms", // gate half only: it reaches an LLM
			args: func(t *testing.T, h *xvHost, d mutDir) []string { return []string{"--apply", "--project", d.project} },
		},
	}
}

// halfOnlyAdmits lists the rows whose "admits" half is not run: their command goes on
// to an LLM or an index after the gate, which a hermetic test must not reach.
var halfOnlyAdmits = map[string]bool{
	"audit rooms": true, "discover rooms": true, "tune rooms": true,
}

// TestRoutedMutators_RefuseOnTheRoutedRootsStamp: a newer ROUTED vault fail-stops
// the command before anything is written, in both directions.
func TestRoutedMutators_RefuseOnTheRoutedRootsStamp(t *testing.T) {
	for _, row := range mutRows() {
		for _, dir := range []int{0, 1} {
			t.Run(row.name+" "+mutDirs(&xvHost{})[dir].name, func(t *testing.T) {
				h := newXvHost(t, false)
				d := mutDirs(h)[dir]
				cmd := mutCommand(t, row.name)
				args := row.args(t, h, d)
				stampNewer(t, d.target, d.project)
				beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)
				t.Chdir(d.cwd)
				code, stdout, stderr := runCapture(t, func() int { return cmd.Run(args) })
				if code != cli.ExitSystem {
					t.Fatalf("a newer routed vault must fail-stop with exit %d, got %d\nstdout:%s\nstderr:%s", cli.ExitSystem, code, stdout, stderr)
				}
				if !strings.Contains(stderr, filepath.Join(d.target, "Projects", d.project)) {
					t.Fatalf("the refusal must name the routed vault's stamp dir:\n%s", stderr)
				}
				if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
					t.Fatal("a fail-stopped command changed a vault")
				}
			})
		}
	}
}

// TestRoutedMutators_AdmitUnderANewerCwdVault (F4's false refusal): the vault the
// cwd opens, which is the global vault for A->B, is newer, but the routed vault is
// current. The command is not refused; where there is a fixture the write lands in
// the routed vault and the other vault's content digest is unchanged.
func TestRoutedMutators_AdmitUnderANewerCwdVault(t *testing.T) {
	for _, row := range mutRows() {
		if halfOnlyAdmits[row.name] {
			continue
		}
		for _, dir := range []int{0, 1} {
			t.Run(row.name+" "+mutDirs(&xvHost{})[dir].name, func(t *testing.T) {
				h := newXvHost(t, false)
				d := mutDirs(h)[dir]
				cmd := mutCommand(t, row.name)
				args := row.args(t, h, d)
				stampNewer(t, d.other, map[string]string{h.vaultA: "personal", h.vaultB: "qproj"}[d.other])
				beforeOther, beforeTarget := treeSig(t, d.other), treeSig(t, d.target)
				t.Chdir(d.cwd)
				code, stdout, stderr := runCapture(t, func() int { return cmd.Run(args) })
				if strings.Contains(stderr, "this binary supports MCP surface") {
					t.Fatalf("a current routed vault was refused for a newer other vault:\n%s", stderr)
				}
				if treeSig(t, d.other) != beforeOther {
					t.Fatal("the write reached the OTHER vault")
				}
				if !row.full {
					return
				}
				if code != cli.ExitOK {
					t.Fatalf("exit %d\nstdout:%s\nstderr:%s", code, stdout, stderr)
				}
				if treeSig(t, d.target) == beforeTarget {
					t.Fatal("the routed vault did not change")
				}
				if row.wrote != nil && !row.wrote(t, d) {
					t.Fatal("the expected write is not in the routed vault")
				}
			})
		}
	}
}

// TestRoutedMutators_TasksEditGlobalGate: the pre-run gate no longer judges
// `vp tasks edit` by the global vault.
func TestRoutedMutators_TasksEditGlobalGate(t *testing.T) {
	h := newXvHost(t, false)
	stampNewer(t, h.vaultA, "personal") // A is the global vault_path
	cmd := mutCommand(t, "tasks edit")
	if code := surfaceGate(cmd); code != cli.ExitOK {
		t.Fatalf("surfaceGate must not fail-stop a RoutesProject command on the global vault, got %d", code)
	}
}

// TestRoutedMutators_UnroutableChangesNothing: a project that cannot be routed
// exits non-zero and neither vault changes, for every mutator.
func TestRoutedMutators_UnroutableChangesNothing(t *testing.T) {
	h := newXvHost(t, false)
	snapWrite(t, h.cfgPath, "vault_path = \""+h.vaultA+"\"\n\n[project_vaults]\nqproj = \""+h.vaultB+"\"\n"+
		"brokenproj = \""+filepath.Join(h.home, "no-such-vault")+"\"\n")
	t.Chdir(h.cwdB)
	for _, row := range mutRows() {
		t.Run(row.name, func(t *testing.T) {
			cmd := mutCommand(t, row.name)
			// Seed any fixture into a real project (qproj), then point the command at
			// the broken one; the snapshot is taken AFTER the seeding.
			d := mutDir{name: "x", cwd: h.cwdB, project: "qproj", task: "q-task", target: h.vaultB, other: h.vaultA}
			args := row.args(t, h, d)
			for i, a := range args {
				if a == "qproj" {
					args[i] = "brokenproj"
				}
			}
			beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)
			code, _, stderr := runCapture(t, func() int { return cmd.Run(args) })
			if code == cli.ExitOK {
				t.Fatalf("an unroutable project exited 0:\n%s", stderr)
			}
			if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
				t.Fatal("a refused command changed a vault")
			}
		})
	}
}

// TestRoutedMutators_AbsorbRefusesAnUnknownProject: absorb lazily creates
// Projects/<slug>/ on first write, so the slug it was given is the one thing
// standing between a typo and a phantom project in whichever vault the slug routes
// to. A --project that exists in NEITHER vault and has no marker in the
// --project-root must be refused (RequireKnownProject on the ROUTED vault), with
// no Projects/<slug>/ created in either vault and both content digests unchanged.
func TestRoutedMutators_AbsorbRefusesAnUnknownProject(t *testing.T) {
	const ghost = "ghostproj"
	for _, d := range []struct{ name, cwd string }{{"from vault A's checkout", "A"}, {"from vault B's checkout", "B"}} {
		t.Run(d.name, func(t *testing.T) {
			h := newXvHost(t, false)
			cwd := h.cwdA
			if d.cwd == "B" {
				cwd = h.cwdB
			}
			cmd := mutCommand(t, "absorb")
			args := []string{"--yes", "--no-stage", "--project", ghost, "--project-root", writeAbsorbFixture(t)}
			beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)
			t.Chdir(cwd)
			code, stdout, stderr := runCapture(t, func() int { return cmd.Run(args) })
			if code == cli.ExitOK {
				t.Fatalf("absorb accepted a project that exists in neither vault:\nstdout:%s\nstderr:%s", stdout, stderr)
			}
			// It must be the project guard that refuses, up front, and not a later
			// write-phase failure: without RequireKnownProject absorb prints its plan
			// and fails at the writers (exit ExitSystem), which still creates nothing
			// today but leaves the phantom project to one later guard.
			if code != cli.ExitUser || !strings.Contains(stderr, "refusing to write vault artifacts") || strings.Contains(stdout, "Absorb plan") {
				t.Fatalf("want the up-front project refusal (exit %d, \"refusing to write vault artifacts\", no plan); got exit %d\nstdout:%s\nstderr:%s", cli.ExitUser, code, stdout, stderr)
			}
			for _, root := range []string{h.vaultA, h.vaultB} {
				if _, err := os.Stat(filepath.Join(root, "Projects", ghost)); err == nil {
					t.Fatalf("a phantom Projects/%s/ was created in %s", ghost, root)
				}
			}
			if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
				t.Fatal("a refused absorb changed a vault")
			}
		})
	}
}
