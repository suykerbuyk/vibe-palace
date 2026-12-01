// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R4b: PlaceProject is the one routing decision (RouteSlug wraps it), and the discovery
// findings `vp check` reports.

// RouteSlug and PlaceProject must agree for every kind of answer.
func TestPlaceProject_AgreesWithRouteSlugForEveryKindOfAnswer(t *testing.T) {
	h, mirror := mirrorHost(t)
	addProject(t, h.personal, "chimera")
	addProject(t, h.quantum, "chimera")
	addProject(t, mirror, "only-in-mirror")
	h.writeConfig(h.registryWithMirror(mirror) + "[project_vaults]\nbound-one = \"" + h.quantum + "\"\n")
	snap := discSnap(t, h.personal, false)
	cases := map[string]PlacementVerdict{
		"bound-one":      PlaceBound,
		"gamma":          PlaceHeld,
		"brand-new":      PlaceNew,
		"chimera":        PlaceRefused,
		"only-in-mirror": PlaceRefused,
	}
	for slug, want := range cases {
		p := PlaceProject(slug, h.personal, snap)
		root, err := RouteSlug(slug, h.personal, snap)
		if p.Verdict != want || p.Root != root || fmt.Sprint(p.Err) != fmt.Sprint(err) || (p.Err == nil) != (err == nil) {
			t.Errorf("%s: PlaceProject = %+v, RouteSlug = (%q, %v), want verdict %s", slug, p, root, err, want)
		}
		if p.Version != WhereVersion {
			t.Errorf("%s: version %d", slug, p.Version)
		}
		if want == PlaceRefused && (p.Refusal == "" || p.Reason == "" || p.Root != "") {
			t.Errorf("%s: a refusal carries its kind and reason and no root: %+v", slug, p)
		}
	}
	// The report names every vault and what each holds.
	p := PlaceProject("chimera", h.personal, snap)
	holds := 0
	for _, v := range p.Vaults {
		if v.Holds {
			holds++
		}
	}
	if holds != 2 || len(p.Vaults) < 3 {
		t.Errorf("chimera should show two holders among %d vaults: %+v", len(p.Vaults), p.Vaults)
	}
	if b := PlaceProject("bound-one", h.personal, snap); b.Binding == nil || !sameVaultRoot(b.Binding.Target, h.quantum) || b.Label != "quantum" {
		t.Errorf("a bound project reports its binding target and the vault's label: %+v", b)
	}
	// A departure record is reported.
	writeDeparture(t, h.other, "chimera")
	if dp := PlaceProject("chimera", h.personal, discSnap(t, h.personal, false)); func() bool {
		for _, v := range dp.Vaults {
			if sameVaultRoot(v.Path, h.other) {
				return v.Departed
			}
		}
		return false
	}() == false {
		t.Errorf("a departure record must be shown: %+v", dp.Vaults)
	}
}

func findingsFor(t *testing.T, startup, cwdSlug string) []RegistryFinding {
	t.Helper()
	fs, err := DiscoverHostFindings(context.Background(), startup, cwdSlug)
	if err != nil {
		t.Fatalf("DiscoverHostFindings: %v", err)
	}
	return fs
}

func findingCodes(fs []RegistryFinding, code string) []RegistryFinding {
	var out []RegistryFinding
	for _, f := range fs {
		if f.Code == code {
			out = append(out, f)
		}
	}
	return out
}

// F7: a slug live in two primaries is reported REGARDLESS of a binding, and the finding
// names the binding target; with three primaries and the slug in two, exactly those two.
func TestDiscoveryFindings_SlugInTwoVaultsIsReportedRegardlessOfBinding(t *testing.T) {
	h := newVFHost(t)
	addProject(t, h.personal, "chimera", "pair")
	addProject(t, h.quantum, "chimera")
	addProject(t, h.other, "pair")

	h.writeConfig(h.registry(h.personal, "")) // unbound
	fs := findingCodes(findingsFor(t, h.personal, ""), FindingSlugInTwoVaults)
	if len(fs) != 2 {
		t.Fatalf("want rows for chimera and pair, got %+v", fs)
	}
	for _, f := range fs {
		if f.Subject == "chimera" && (!strings.Contains(f.Message, h.personal) || !strings.Contains(f.Message, h.quantum) || strings.Contains(f.Message, h.other) ||
			!strings.Contains(f.Message, "vp config bind")) {
			t.Errorf("chimera finding must name exactly its two vaults and the remedy: %s", f.Message)
		}
		if f.Subject == "pair" && (strings.Contains(f.Message, h.quantum) || !strings.Contains(f.Message, h.other)) {
			t.Errorf("pair finding must name its two vaults (three-primary fixture): %s", f.Message)
		}
	}

	h.writeConfig(h.registry(h.personal, "chimera = \""+h.quantum+"\"\n")) // bound: still reported
	fs = findingCodes(findingsFor(t, h.personal, ""), FindingSlugInTwoVaults)
	var chim *RegistryFinding
	for i := range fs {
		if fs[i].Subject == "chimera" {
			chim = &fs[i]
		}
	}
	if chim == nil || !strings.Contains(chim.Message, "bound to "+h.quantum) {
		t.Fatalf("a bound-and-duplicated project is still reported, naming the binding target: %+v", fs)
	}
}

func TestDiscoveryFindings_BindingTargetThatNoLongerHoldsTheProject(t *testing.T) {
	h := newVFHost(t)
	addProject(t, h.other, "wanderer") // the data is in a third vault, the binding points at quantum
	h.writeConfig(h.registry(h.personal, "wanderer = \""+h.quantum+"\"\n"))
	fs := findingCodes(findingsFor(t, h.personal, ""), FindingBindingDataDisagree)
	if len(fs) != 1 || fs[0].Subject != "wanderer" || !strings.Contains(fs[0].Message, h.quantum) || !strings.Contains(fs[0].Message, h.other) {
		t.Fatalf("binding-versus-data row: %+v", fs)
	}
	// Control: the data where the binding points is not a disagreement.
	addProject(t, h.quantum, "wanderer")
	if fs := findingCodes(findingsFor(t, h.personal, ""), FindingBindingDataDisagree); len(fs) != 0 {
		t.Errorf("no disagreement when the target holds the project: %+v", fs)
	}
}

// B4: the row fires even when staleProjectBinding refuses the binding. The project's data is
// in the DEFAULT vault (committed, so the stale check sees tracked content there) and the
// binding points at quantum, which holds nothing: the entry is broken, and the row still
// names the disagreement and the refusal.
func TestDiscoveryFindings_BindingToTheDefaultTargetThatStaleCheckRefusesStillReports(t *testing.T) {
	h := newVFHost(t)
	addProject(t, h.personal, "wanderer2")
	h.commit(h.personal, "wanderer2 lives in the default")
	h.writeConfig(h.registry(h.personal, "wanderer2 = \""+h.quantum+"\"\n"))
	snap := discSnap(t, h.personal, false)
	if e, ok := snap.entries["wanderer2"]; !ok || !e.broken || e.boundTo == "" {
		t.Fatalf("fixture: the stale check should refuse this binding while keeping its target: %+v", snap.entries["wanderer2"])
	}
	fs := findingCodes(discoveryFindings(snap, h.personal, ""), FindingBindingDataDisagree)
	if len(fs) != 1 || fs[0].Subject != "wanderer2" || !strings.Contains(fs[0].Message, h.quantum) ||
		!strings.Contains(fs[0].Message, h.personal) || !strings.Contains(fs[0].Message, "refused") {
		t.Fatalf("binding-versus-data row for a refused binding: %+v", fs)
	}
}

func TestDiscoveryFindings_SlugOnlyInAMirror(t *testing.T) {
	h, mirror := mirrorHost(t)
	addProject(t, mirror, "only-in-mirror")
	h.writeConfig(h.registryWithMirror(mirror))
	fs := findingCodes(findingsFor(t, h.personal, ""), FindingMirrorOnlySlug)
	if len(fs) != 1 || fs[0].Subject != "only-in-mirror" || !strings.Contains(fs[0].Message, mirror) {
		t.Fatalf("mirror-only row: %+v", fs)
	}
	// A slug in both the primary and its mirror is not a mirror-only finding.
	if fs := findingCodes(findingsFor(t, h.personal, ""), FindingSlugInTwoVaults); len(fs) != 0 {
		t.Errorf("a mirror is never counted as a second holder: %+v", fs)
	}
}

// The new-project warning counts REGISTERED vaults (mirrors included): a host with one
// primary and one mirror has two.
func TestDiscoveryFindings_NewProjectWarningCountsRegisteredVaultsMirrorsIncluded(t *testing.T) {
	h, mirror := mirrorHost(t)

	// two primaries: warns
	h.writeConfig(h.registry(h.personal, ""))
	fs := findingCodes(findingsFor(t, h.personal, "fresh"), FindingNewProjectPlacement)
	if len(fs) != 1 || fs[0].Subject != "fresh" || !strings.Contains(fs[0].Message, h.personal) || !strings.Contains(fs[0].Message, "3 registered") {
		t.Fatalf("new-project row: %+v", fs)
	}
	// a held project does not warn; a bound one does not warn
	if fs := findingCodes(findingsFor(t, h.personal, "gamma"), FindingNewProjectPlacement); len(fs) != 0 {
		t.Errorf("a project a vault holds is not new: %+v", fs)
	}

	// one primary + one mirror = two registered vaults: warns
	h2 := newRegHost(t)
	p := h2.vault("p", "p", true, "alpha")
	m := h2.clone(p, "p-mirror")
	h2.writeConfig("vault_path = \"" + p + "\"\n\n" + regEntry("p", p, vaultID(t, p), "default") + regEntry("p-mirror", m, vaultID(t, m), "mirror"))
	if fs := findingCodes(findingsFor(t, p, "fresh"), FindingNewProjectPlacement); len(fs) != 1 || !strings.Contains(fs[0].Message, "2 registered") {
		t.Fatalf("one primary and one mirror are two registered vaults: %+v", fs)
	}

	// one vault: no row
	h3 := newRegHost(t)
	only := h3.vault("only", "only", true)
	h3.writeConfig("vault_path = \"" + only + "\"\n")
	if fs := findingCodes(findingsFor(t, only, "fresh"), FindingNewProjectPlacement); len(fs) != 0 {
		t.Errorf("a one-vault host has nowhere else to place it: %+v", fs)
	}
	_ = mirror
}

// The findings come from the discovery build: no git (PATH empty) and no write.
func TestDiscoveryFindings_RunNoGitAndWriteNothing(t *testing.T) {
	h := newVFHost(t)
	addProject(t, h.personal, "chimera")
	addProject(t, h.quantum, "chimera")
	h.writeConfig(h.registry(h.personal, ""))
	before := snapshotAllVaults(t, h.personal, h.quantum, h.other)
	t.Setenv("PATH", t.TempDir())
	if fs := findingsFor(t, h.personal, "fresh"); len(findingCodes(fs, FindingSlugInTwoVaults)) != 1 || len(findingCodes(fs, FindingNewProjectPlacement)) != 1 {
		t.Fatalf("findings without git: %+v", fs)
	}
	assertVaultsUnchanged(t, before)
}

// An unavailable vault does not hide the rows the other vaults support, and building the
// findings never fails startup-style.
func TestDiscoveryFindings_AnUnavailableVaultIsNotAFailure(t *testing.T) {
	h := newVFHost(t)
	addProject(t, h.personal, "chimera")
	addProject(t, h.quantum, "chimera")
	h.writeConfig(h.registry(h.personal, ""))
	if err := removeAll(filepath.Join(h.other, "Projects")); err != nil {
		t.Fatal(err)
	}
	if err := removeAll(h.other); err != nil {
		t.Fatal(err)
	}
	fs := findingsFor(t, h.personal, "fresh")
	if len(findingCodes(fs, FindingSlugInTwoVaults)) != 1 {
		t.Errorf("rows from the available vaults survive: %+v", fs)
	}
	if len(findingCodes(fs, FindingNewProjectPlacement)) != 0 {
		t.Errorf("no placement row while a vault's inventory is unknown (routing refuses): %+v", fs)
	}
}

func removeAll(p string) error { return os.RemoveAll(p) }
