// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R3 slice 1: DeriveHostRegistry reads explicit [vaults.<label>] entries. A host
// with no [vaults] table is covered by the unchanged R2 tests in
// vault_registry_test.go.

func (r HostRegistry) byLabel(t *testing.T, label string) RegistryVault {
	t.Helper()
	for _, v := range r.Vaults {
		if v.Label == label {
			return v
		}
	}
	t.Fatalf("no registry entry labelled %q in %+v", label, r.Vaults)
	return RegistryVault{}
}

func TestExplicit_EntriesFixTheLabelAndAreRegistered(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "alpha")
	b := h.vault("b", "quantum", true, "gamma")
	h.writeConfig("vault_path = \"" + a + "\"\n\n" +
		regEntry("home", a, vaultID(t, a), "default") +
		regEntry("work", b, vaultID(t, b)) +
		"[project_vaults]\ngamma = \"" + b + "\"\n")
	reg := derive(t)
	if len(reg.Vaults) != 2 {
		t.Fatalf("%+v", reg.Vaults)
	}
	home, work := reg.byLabel(t, "home"), reg.byLabel(t, "work")
	if !home.Registered || home.LabelDerived || !home.Default || home.Path != a {
		t.Errorf("home = %+v (the written label wins over the vault name %q)", home, home.Name)
	}
	if !work.Registered || work.Default || work.Role != RolePrimary || len(work.BoundProjects) != 1 {
		t.Errorf("work = %+v (a binding attaches to its entry, it does not add one)", work)
	}
	if reg.Vaults[0].Label != "home" {
		t.Errorf("the default is listed first, got %q", reg.Vaults[0].Label)
	}
	// The one path-valued binding is reported as the deprecated-path advisory
	// (ADR-018 Decision 12) and nothing else.
	for _, f := range reg.Findings {
		if f.Code != FindingPathBindings || f.Severity != "info" {
			t.Errorf("a healthy explicit registry has no findings but the path-binding advisory: %+v", reg.Findings)
		}
	}
}

func TestExplicit_NoVaultsTableIsNotRegistered(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	h.writeConfig("vault_path = \"" + a + "\"\n")
	v := derive(t).Vaults[0]
	if v.Registered || !v.LabelDerived || v.CachedID != "" {
		t.Errorf("a derived entry is not registered: %+v", v)
	}
}

// The task's quantum case: R2 shows two clones of one vault as ambiguous; once the
// registry names the GitHub clone primary and the GitLab clone a mirror, it does not.
func TestExplicit_NamesThePrimaryOfAnAmbiguousPair(t *testing.T) {
	h := newRegHost(t)
	personal := h.vault("personal", "personal", true, "alpha")
	github := h.vault("quantum-github", "quantum", true, "gamma")
	gitlab := h.clone(github, "quantum-gitlab")
	qid := vaultID(t, github)

	h.writeConfig("vault_path = \"" + personal + "\"\n\n[project_vaults]\ngamma = \"" + github + "\"\n")
	if len(derive(t).finding(FindingDuplicateID)) != 0 {
		t.Fatal("precondition: with the clone unlisted nothing is duplicated")
	}
	// Two clones, neither default, nothing explicit: R2's ambiguous finding.
	h.writeConfig("vault_path = \"" + personal + "\"\n\n[project_vaults]\ngamma = \"" + github + "\"\ndelta = \"" + gitlab + "\"\n")
	if len(derive(t).finding(FindingDuplicateID)) != 1 {
		t.Fatalf("precondition: R2 reports the pair as ambiguous: %+v", derive(t).Findings)
	}

	h.writeConfig("vault_path = \"" + personal + "\"\n\n" +
		regEntry("personal", personal, vaultID(t, personal), "default") +
		regEntry("quantum", github, qid) +
		regEntry("quantum-gitlab", gitlab, qid, "mirror"))
	reg := derive(t)
	q, m := reg.byLabel(t, "quantum"), reg.byLabel(t, "quantum-gitlab")
	if q.Role != RolePrimary || m.Role != RoleMirror || m.MirrorOf != github || !m.Mirror {
		t.Errorf("quantum = %+v, mirror = %+v", q, m)
	}
	if n := len(reg.finding(FindingDuplicateID)); n != 0 {
		t.Errorf("a registered pair is not ambiguous: %+v", reg.Findings)
	}
	if m.Divergence == nil {
		t.Errorf("a registered mirror is compared with its primary like any mirror")
	}
	// The mirror is listed directly under its primary.
	for i, v := range reg.Vaults {
		if v.Label == "quantum" && (i+1 >= len(reg.Vaults) || reg.Vaults[i+1].Label != "quantum-gitlab") {
			t.Errorf("the mirror must follow its primary: %+v", reg.Vaults)
		}
	}
}

// An unregistered binding target holding a registered primary's id is a mirror by
// derivation, and it is a mirror that something is bound to.
func TestExplicit_UnregisteredCloneOfAPrimaryIsAMirrorAndABindingFinding(t *testing.T) {
	h := newRegHost(t)
	personal := h.vault("personal", "personal", true)
	github := h.vault("quantum-github", "quantum", true, "gamma")
	gitlab := h.clone(github, "quantum-gitlab")
	h.writeConfig("vault_path = \"" + personal + "\"\n\n" +
		regEntry("personal", personal, vaultID(t, personal), "default") +
		regEntry("quantum", github, vaultID(t, github)) +
		"[project_vaults]\ngamma = \"" + gitlab + "\"\n")
	reg := derive(t)
	v := reg.byPath(t, gitlab)
	if v.Registered || v.Role != RoleMirror || v.MirrorOf != github {
		t.Errorf("gitlab = %+v", v)
	}
	if len(reg.finding(FindingMirrorBinding)) != 1 {
		t.Errorf("want one binding-target-is-mirror finding: %+v", reg.Findings)
	}
}

func TestExplicit_CachedIDFindings(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	idless := h.vault("c", "", false)
	ghost := filepath.Join(h.home, "gone")
	h.writeConfig("vault_path = \"" + a + "\"\n\n" +
		regEntry("personal", a, vaultID(t, a), "default") +
		regEntry("swapped", b, idB) + // caches an id the vault does not hold
		regEntry("dropped", idless, idA) + // the vault holds no id at all
		regEntry("gone", ghost, idA)) // unreachable: nothing to compare
	reg := derive(t)
	mm := reg.finding(FindingIdentityMismatch)
	if len(mm) != 2 {
		t.Fatalf("want a mismatch for swapped and dropped only: %+v", reg.Findings)
	}
	var msgs []string
	for _, f := range mm {
		msgs = append(msgs, f.Message)
	}
	all := strings.Join(msgs, "\n")
	if !strings.Contains(all, idB) || !strings.Contains(all, "holds id none") {
		t.Errorf("messages must name the cached id and say 'none' for a dropped id:\n%s", all)
	}
	if len(reg.finding(FindingUnreachable)) != 1 {
		t.Errorf("the ghost entry is unreachable: %+v", reg.Findings)
	}
	if !reg.byLabel(t, "gone").Registered || reg.byLabel(t, "gone").Reachable {
		t.Errorf("an unreachable entry is still listed")
	}
	// An entry that caches no id, whose vault now has one, is an info finding.
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, "", "default"))
	f := derive(t).finding(FindingCachedIDMissing)
	if len(f) != 1 || f[0].Severity != "info" {
		t.Errorf("want one info cached-id-missing: %+v", derive(t).Findings)
	}
	// An id-less entry whose vault has no id either is silent.
	h.writeConfig("vault_path = \"" + idless + "\"\n\n" + regEntry("c", idless, "", "default"))
	if reg := derive(t); len(reg.finding(FindingCachedIDMissing))+len(reg.finding(FindingIdentityMismatch)) != 0 {
		t.Errorf("id unknown on both sides is not a finding: %+v", reg.Findings)
	}
}

func TestExplicit_VaultPathDisagreeingWithTheDefaultEntryIsReported(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	h.writeConfig("vault_path = \"" + a + "\"\n\n" +
		regEntry("personal", a, vaultID(t, a)) +
		regEntry("quantum", b, vaultID(t, b), "default"))
	reg := derive(t)
	if len(reg.finding(FindingDefaultDisagrees)) != 1 {
		t.Fatalf("%+v", reg.Findings)
	}
	if q := reg.byLabel(t, "quantum"); !q.Default {
		t.Errorf("the registry's default is the entry marked default: %+v", q)
	}
	// vault_path's vault is what tier 3 reaches today, so it is still listed.
	if !reg.byLabel(t, "personal").Registered {
		t.Errorf("%+v", reg.Vaults)
	}
	// And no vault_path at all is the same finding.
	h.writeConfig(regEntry("quantum", b, vaultID(t, b), "default"))
	if len(derive(t).finding(FindingDefaultDisagrees)) != 1 {
		t.Errorf("a registry default with no vault_path must be reported: %+v", derive(t).Findings)
	}
}

func TestExplicit_InvariantViolationsAreFindingsNotErrors(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.clone(a, "b")
	h.writeConfig("vault_path = \"" + a + "\"\n\n" +
		regEntry("one", a, vaultID(t, a), "default") +
		regEntry("two", b, vaultID(t, a), "default")) // two defaults AND two primaries
	reg, err := DeriveHostRegistry()
	if err != nil {
		t.Fatalf("a registry that parses is listed, with findings: %v", err)
	}
	if len(reg.finding(FindingRegistryInvalid)) == 0 || len(reg.finding(FindingTwoPrimaries)) != 1 {
		t.Errorf("%+v", reg.Findings)
	}
	for _, v := range reg.Vaults {
		if v.Role != RoleAmbiguous {
			t.Errorf("two registered primaries for one id are ambiguous, not a pick: %+v", v)
		}
	}
	// A mirror with no primary is flagged and still listed.
	h.writeConfig("vault_path = \"" + a + "\"\n\n" +
		regEntry("one", a, vaultID(t, a), "default") +
		regEntry("orphan", b, idB, "mirror"))
	reg = derive(t)
	if len(reg.finding(FindingRegistryInvalid)) != 1 || reg.byLabel(t, "orphan").Role != RoleMirror {
		t.Errorf("%+v", reg)
	}
}

func TestExplicit_MalformedVaultsTableIsRejected(t *testing.T) {
	h := newRegHost(t)
	h.writeConfig("vault_path = \"/v\"\n[vaults.x]\npath = 3\n")
	if _, err := DeriveHostRegistry(); !errors.Is(err, ErrVaultBindingRejected) {
		t.Fatalf("want ErrVaultBindingRejected, got %v", err)
	}
}

func TestExplicit_LabelsStayStableAndExplicitLabelsAreReserved(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nx = \"" + b + "\"\n")
	before := derive(t)
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, vaultID(t, a), "default") +
		regEntry("quantum", b, vaultID(t, b)) + "[project_vaults]\nx = \"" + b + "\"\n")
	after := derive(t)
	for _, p := range []string{a, b} {
		if before.byPath(t, p).Label != after.byPath(t, p).Label {
			t.Errorf("registering %s changed its label %q to %q", p, before.byPath(t, p).Label, after.byPath(t, p).Label)
		}
	}
	// A derived label equal to an explicit one is suffixed and reported.
	c := h.vault("c", "quantum", true) // a DIFFERENT vault that is also named quantum
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, vaultID(t, a), "default") +
		regEntry("quantum", b, vaultID(t, b)) + "[project_vaults]\ny = \"" + c + "\"\n")
	reg := derive(t)
	if reg.byPath(t, b).Label != "quantum" || reg.byPath(t, c).Label != "quantum-2" {
		t.Errorf("the written label must win: b=%q c=%q", reg.byPath(t, b).Label, reg.byPath(t, c).Label)
	}
	if len(reg.finding(FindingLabelCollision)) != 1 {
		t.Errorf("%+v", reg.Findings)
	}
}

func TestExplicit_JSONCarriesTheRegistryFields(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, vaultID(t, a), "default"))
	raw, err := json.Marshal(derive(t))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, want := range []string{`"registered":true`, `"cached_id":"` + vaultID(t, a) + `"`, `"version":1`} {
		if !strings.Contains(s, want) {
			t.Errorf("JSON lacks %s: %s", want, s)
		}
	}
}

// Slice 1 has no writer: deriving over an explicit registry writes nothing.
func TestExplicit_WritesNothing(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "alpha")
	b := h.clone(a, "b")
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("p", a, vaultID(t, a), "default") +
		regEntry("m", b, vaultID(t, a), "mirror"))
	before := hashEveryFile(t, h.home)
	derive(t)
	derive(t)
	if d := diffHashes(before, hashEveryFile(t, h.home)); len(d) != 0 {
		t.Errorf("deriving an explicit registry wrote: %v", d)
	}
	if _, err := os.Stat(h.cfg + ".bak"); err == nil {
		t.Errorf("a .bak appeared next to the config")
	}
}
