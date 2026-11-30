// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// R3 slice 2: the ONE registry splice, planned, spliced and proved.

// --- the text splice, alone ---------------------------------------------------

func TestSplice_AppendEntryGoesBeforeProjectVaultsAndKeepsItsComment(t *testing.T) {
	base := "vault_path = \"/v/a\"\n\n[search]\ndefault_limit = 10\n\n# bindings for this host\n[project_vaults]\nx = \"/v/b\"\n"
	got, err := appendRegistryEntry(base, RegistryConfigEntry{Label: "a", Path: "/v/a", ID: idA, Default: true})
	if err != nil {
		t.Fatal(err)
	}
	want := "vault_path = \"/v/a\"\n\n[search]\ndefault_limit = 10\n\n" +
		"[vaults.a]\npath = \"/v/a\"\nid = \"" + idA + "\"\ndefault = true\n\n" +
		"# bindings for this host\n[project_vaults]\nx = \"/v/b\"\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// Appending again keeps the order and still parses.
	got, err = appendRegistryEntry(got, RegistryConfigEntry{Label: "b", Path: "/v/b", Mirror: true, ID: idA})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, perr := parseVaultRegistry("x", []byte(got)); perr != nil || strings.Index(got, "[vaults.b]") > strings.Index(got, "[project_vaults]") {
		t.Errorf("second entry must also precede [project_vaults] and parse (%v):\n%s", perr, got)
	}
}

func TestSplice_AppendEntryAtEOFAndRefusals(t *testing.T) {
	got, err := appendRegistryEntry("vault_path = \"/v\"", RegistryConfigEntry{Label: "a", Path: "/v", Default: true})
	if err != nil || got != "vault_path = \"/v\"\n\n[vaults.a]\npath = \"/v\"\ndefault = true\n" {
		t.Errorf("%q, %v", got, err)
	}
	if _, err := appendRegistryEntry(got, RegistryConfigEntry{Label: "a", Path: "/w"}); err == nil {
		t.Error("a label that already has a header must be refused")
	}
	for name, text := range map[string]string{
		"dotted keys":  "vaults.a.path = \"/v\"\n",
		"inline table": "vaults = { a = { path = \"/v\" } }\n",
	} {
		if _, err := appendRegistryEntry(text, RegistryConfigEntry{Label: "b", Path: "/w"}); err == nil || !strings.Contains(err.Error(), "without a [vaults] header") {
			t.Errorf("%s: want the no-header refusal, got %v", name, err)
		}
	}
}

func TestSplice_TopLevelKeyIsNeverSwallowed(t *testing.T) {
	cases := map[string]string{
		"replaced in place":        "# note\nvault_path = \"/old\" # c\nhttp_port = 1\n\n[search]\nx = 1\n",
		"inserted before a table":  "http_port = 1\n\n[search]\nx = 1\n",
		"file that starts a table": "[search]\nx = 1\n",
		"empty file":               "",
		"no trailing newline":      "http_port = 1\n[search]\nx = 1",
	}
	for name, text := range cases {
		got, err := setTopLevelKey(text, "vault_path", `"/new"`)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var top map[string]any
		if _, err := toml.Decode(got, &top); err != nil {
			t.Fatalf("%s: does not parse: %v\n%s", name, err, got)
		}
		if top["vault_path"] != "/new" {
			t.Errorf("%s: vault_path must be top-level, got %#v in\n%s", name, top["vault_path"], got)
		}
		if s, ok := top["search"].(map[string]any); ok {
			if _, swallowed := s["vault_path"]; swallowed {
				t.Errorf("%s: vault_path was swallowed by [search]:\n%s", name, got)
			}
		}
	}
	// The comment on a replaced line is the one thing a replace drops; every other
	// line is kept.
	got, _ := setTopLevelKey(cases["replaced in place"], "vault_path", `"/new"`)
	if !strings.Contains(got, "# note\n") || !strings.Contains(got, "http_port = 1\n\n[search]\nx = 1\n") {
		t.Errorf("unrelated lines must be kept:\n%s", got)
	}
}

func TestSplice_BumpMinorOnlyWhenLowerAndPresent(t *testing.T) {
	if got := bumpMinor("[meta]\nversion_major = 1\nversion_minor = 2\n"); !strings.Contains(got, "version_minor = 3") {
		t.Errorf("a 1.2 config goes to 1.3: %s", got)
	}
	for name, text := range map[string]string{
		"already 3":      "[meta]\nversion_minor = 3\n",
		"newer":          "[meta]\nversion_minor = 9\n",
		"no meta":        "vault_path = \"/v\"\n",
		"meta, no minor": "[meta]\nversion_major = 1\n",
	} {
		if got := bumpMinor(text); got != text {
			t.Errorf("%s: must be left alone, got %q", name, got)
		}
	}
}

func TestSplice_SectionEdits(t *testing.T) {
	text := "[vaults.a]\npath = \"/a\"\ndefault = true\n\n[vaults.b]\npath = \"/b\"\n\n[project_vaults]\nx = \"/b\"\n"
	got, err := removeSection(text, "vaults.b")
	if err != nil || strings.Contains(got, "vaults.b") || !strings.Contains(got, "[project_vaults]") || !strings.Contains(got, "[vaults.a]") {
		t.Errorf("%v\n%s", err, got)
	}
	got, err = removeSectionKey(text, "vaults.a", "default")
	if err != nil || strings.Contains(got, "default = true") {
		t.Errorf("%v\n%s", err, got)
	}
	got, err = setSectionKey(text, "vaults.b", "id", `"`+idB+`"`)
	if err != nil || !strings.Contains(got, "[vaults.b]\npath = \"/b\"\nid = \""+idB+"\"\n") {
		t.Errorf("%v\n%s", err, got)
	}
	if _, err := removeSection(text, "vaults.zzz"); err == nil {
		t.Error("removing a section that is not there must be an error, not a silent no-op")
	}
}

func TestPostcondition_RejectsAnythingBeyondThePlan(t *testing.T) {
	old := "vault_path = \"/v/a\"\nhttp_port = 7423\n\n[meta]\nversion_major = 1\nversion_minor = 2\n\n[project_vaults]\nx = \"/v/b\"\n"
	reg := []RegistryConfigEntry{{Label: "a", Path: "/v/a", Default: true}}
	good := strings.Replace(old, "[project_vaults]", "[vaults.a]\npath = \"/v/a\"\ndefault = true\n\n[project_vaults]", 1)
	good = strings.Replace(good, "version_minor = 2", "version_minor = 3", 1)
	want := hostWant{Registry: reg, VaultPath: "/v/a"}
	if err := hostConfigPostcondition(old, good, want); err != nil {
		t.Fatalf("the intended edit must pass: %v", err)
	}
	cases := map[string]struct {
		next string
		want hostWant
	}{
		"another key changed":           {strings.Replace(good, "7423", "1", 1), want},
		"a binding changed":             {strings.Replace(good, `x = "/v/b"`, `x = "/v/c"`, 1), want},
		"vault_path changed":            {strings.Replace(good, `vault_path = "/v/a"`, `vault_path = "/v/z"`, 1), want},
		"vault_path swallowed":          {strings.Replace(good, "vault_path = \"/v/a\"\n", "", 1) + "vault_path = \"/v/a\"\n", want},
		"registry differs":              {strings.Replace(good, `path = "/v/a"`, `path = "/v/q"`, 1), want},
		"invalid registry":              {strings.Replace(good, "default = true", "", 1), hostWant{Registry: []RegistryConfigEntry{{Label: "a", Path: "/v/a"}}, VaultPath: "/v/a"}},
		"does not parse":                {good + "[", want},
		"a [meta] key other than minor": {strings.Replace(good, "version_major = 1", "version_major = 2", 1), want},
	}
	for name, c := range cases {
		if err := hostConfigPostcondition(old, c.next, c.want); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
	}
}

// --- ApplyRegistryEdit over a hermetic host -------------------------------------

func apply(t *testing.T, e RegistryEdit) (RegistryEditReport, error) {
	t.Helper()
	return ApplyRegistryEdit(RegistryEditRequest{RegistryEdit: e})
}

func mustApply(t *testing.T, e RegistryEdit) RegistryEditReport {
	t.Helper()
	rep, err := apply(t, e)
	if err != nil {
		t.Fatalf("%+v: %v", e, err)
	}
	return rep
}

func regCfg(t *testing.T, h *regHost) string {
	t.Helper()
	b, err := os.ReadFile(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func registryOf(t *testing.T, h *regHost) []RegistryConfigEntry {
	t.Helper()
	st, err := readHostState()
	if err != nil {
		t.Fatal(err)
	}
	return st.Registry
}

func TestRegister_FirstRegistrationWritesTheDefaultEntryToo(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	pre := "# my config\nvault_path = \"" + a + "\"\n\n[meta]\nversion_major = 1\nversion_minor = 2\n\n[search]\ndefault_limit = 10\n"
	h.writeConfig(pre)

	rep := mustApply(t, RegistryEdit{Op: RegOpRegister, Path: b})
	got := regCfg(t, h)
	reg := registryOf(t, h)
	if len(reg) != 2 {
		t.Fatalf("D3: the first registration writes the host default too: %+v", reg)
	}
	home, q := reg[0], reg[1]
	if home.Label != "personal" || !home.Default || home.Path != a || home.ID != vaultID(t, a) {
		t.Errorf("default entry = %+v", home)
	}
	if q.Label != "quantum" || q.Default || q.Mirror || q.Path != b || q.ID != vaultID(t, b) {
		t.Errorf("new entry = %+v", q)
	}
	if !strings.Contains(got, "vault_path = \""+a+"\"\n") || !strings.Contains(got, "version_minor = 3") {
		t.Errorf("vault_path must be untouched and the schema bumped:\n%s", got)
	}
	if !strings.HasPrefix(got, "# my config\n") || !strings.Contains(got, "[search]\ndefault_limit = 10\n") {
		t.Errorf("unrelated bytes must be kept:\n%s", got)
	}
	// ONE write: the .bak is exactly the pre-image of everything this call changed.
	if bak, _ := os.ReadFile(rep.BackupPath); string(bak) != pre {
		t.Errorf("config.toml.bak is not the pre-image:\n%s", bak)
	}
	if !rep.Changed || len(rep.Lines) != 2 {
		t.Errorf("report = %+v", rep)
	}
	if root, _, err := ResolveGlobalVaultPath(); err != nil || root != a {
		t.Errorf("the default still resolves to vault_path: %q, %v", root, err)
	}
	// And `vp vault list` now shows both as registered.
	d := derive(t)
	if !d.byLabel(t, "personal").Registered || !d.byLabel(t, "quantum").Registered || len(d.Findings) != 0 {
		t.Errorf("%+v", d)
	}
}

func TestRegister_TheVaultPathVaultTakesVaultPathsStringAndIsDefault(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	h.writeConfig("vault_path = \"" + a + "/../a\"\n") // a spelling of the same root
	rep := mustApply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	reg := registryOf(t, h)
	if len(reg) != 1 || !reg[0].Default || reg[0].Path != a+"/../a" {
		t.Fatalf("the entry copies vault_path so the two strings are identical: %+v", reg)
	}
	if !strings.Contains(regCfg(t, h), "vault_path = \""+a+"/../a\"") || rep.Label != "personal" {
		t.Errorf("vault_path must not be rewritten:\n%s", regCfg(t, h))
	}
}

func TestRegister_DefaultFlagRewritesVaultPathAndFlipsTheFlag(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	h.writeConfig("vault_path = \"" + a + "\"\n\n[meta]\nversion_minor = 2\n")
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	rep := mustApply(t, RegistryEdit{Op: RegOpRegister, Path: b, Default: true})
	reg := registryOf(t, h)
	if reg[0].Default || !reg[1].Default {
		t.Errorf("the default must move: %+v", reg)
	}
	if !strings.Contains(regCfg(t, h), "vault_path = \""+b+"\"") {
		t.Errorf("vault_path must follow the default:\n%s", regCfg(t, h))
	}
	if len(rep.Warnings) == 0 || !strings.Contains(strings.Join(rep.Warnings, " "), "default vault changes") {
		t.Errorf("changing the default must warn: %+v", rep.Warnings)
	}
}

func TestRegister_NoVaultPathNeedsDefault(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	h.writeConfig("http_port = 1\n\n[search]\nx = 1\n")
	if _, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: a}); err == nil || !strings.Contains(err.Error(), "--default") {
		t.Fatalf("want a refusal naming --default, got %v", err)
	}
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: a, Default: true})
	got := regCfg(t, h)
	var top map[string]any
	if _, err := toml.Decode(got, &top); err != nil || top["vault_path"] != a {
		t.Errorf("vault_path must be inserted at the top level, not swallowed (%v):\n%s", err, got)
	}
}

func TestRegister_IdempotentCacheFillAndSwapRefusal(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	h.writeConfig("vault_path = \"" + a + "\"\n")
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	pre := regCfg(t, h)
	rep := mustApply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	if rep.Changed || regCfg(t, h) != pre {
		t.Errorf("registering a registered path again writes nothing: %+v", rep)
	}

	// An entry that cached no id gets it filled.
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, "", "default"))
	rep = mustApply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	if !rep.Changed || registryOf(t, h)[0].ID != vaultID(t, a) {
		t.Errorf("the cache must be filled: %+v %+v", rep, registryOf(t, h))
	}

	// A cached id that is not the vault's: a swapped mount. Refused, never overwritten.
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, idB, "default"))
	pre = regCfg(t, h)
	_, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	if err == nil || !strings.Contains(err.Error(), "swapped mount") || !strings.Contains(err.Error(), idB) {
		t.Fatalf("want the swapped-mount refusal naming the cached id, got %v", err)
	}
	if regCfg(t, h) != pre {
		t.Error("a refusal must write nothing")
	}
	// A dropped id is the same refusal, saying "none".
	idless := h.vault("c", "", false)
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, vaultID(t, a), "default") + regEntry("c", idless, idA))
	if _, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: idless}); err == nil || !strings.Contains(err.Error(), "now holds id none") {
		t.Errorf("a dropped id must say none: %v", err)
	}
}

func TestRegister_OtherRefusalsOfAnExistingEntry(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	h.writeConfig("vault_path = \"" + a + "\"\n")
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: b})
	for name, e := range map[string]RegistryEdit{
		"another label":          {Op: RegOpRegister, Path: b, Label: "renamed"},
		"becoming a mirror":      {Op: RegOpRegister, Path: b, Mirror: true},
		"becoming the default":   {Op: RegOpRegister, Path: b, Default: true},
		"a label already in use": {Op: RegOpRegister, Path: h.vault("c", "x", true), Label: "personal"},
		"a bad label":            {Op: RegOpRegister, Path: h.vault("d", "y", true), Label: "Bad Label"},
		"a relative path":        {Op: RegOpRegister, Path: "rel/vault"},
		"a missing path":         {Op: RegOpRegister, Path: filepath.Join(h.home, "nope")},
		"an unknown operation":   {Op: "frobnicate"},
	} {
		pre := regCfg(t, h)
		if _, err := apply(t, e); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
		if regCfg(t, h) != pre {
			t.Errorf("%s: a refusal must write nothing", name)
		}
	}
	if _, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: filepath.Join(h.home, "nope")}); !errors.Is(err, ErrRegistryNotAVault) {
		t.Errorf("a path that is not a vault wraps ErrRegistryNotAVault: %v", err)
	}
}

func TestRegister_SecondPathWithAnExistingIDNeedsMirror(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	b2 := h.clone(b, "b2")
	h.writeConfig("vault_path = \"" + a + "\"\n")
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: b})
	pre := regCfg(t, h)
	_, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: b2})
	if err == nil || !strings.Contains(err.Error(), "--mirror") || !strings.Contains(err.Error(), `registered as "quantum"`) {
		t.Fatalf("want the one-primary-per-id refusal naming --mirror and the primary, got %v", err)
	}
	if regCfg(t, h) != pre {
		t.Error("a refusal must write nothing")
	}
	// The same id as the host DEFAULT vault_path, before anything is registered.
	h2 := newRegHost(t)
	x := h2.vault("x", "personal", true)
	x2 := h2.clone(x, "x2")
	h2.writeConfig("vault_path = \"" + x + "\"\n")
	if _, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: x2}); err == nil || !strings.Contains(err.Error(), "default vault_path") {
		t.Errorf("a clone of the default needs --mirror: %v", err)
	}
}

func TestRegister_MirrorAcceptedWithAPrimaryAndRefusedOtherwise(t *testing.T) {
	h := newRegHost(t)
	personal := h.vault("personal", "personal", true)
	github := h.vault("quantum-github", "quantum", true, "gamma")
	gitlab := h.clone(github, "quantum-gitlab")
	idless := h.vault("idless", "", false)
	h.writeConfig("vault_path = \"" + personal + "\"\n\n[project_vaults]\ngamma = \"" + github + "\"\n")

	// No primary registered yet: refused, with the next step.
	if _, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: gitlab, Mirror: true}); err == nil || !strings.Contains(err.Error(), "register the primary first") {
		t.Fatalf("a mirror needs a registered primary: %v", err)
	}
	// A binding target is refused as a primary while it holds another path's id...
	_, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: gitlab})
	if err == nil || !strings.Contains(err.Error(), "gamma") {
		t.Fatalf("the clone of a bound vault is refused as a primary, naming the project: %v", err)
	}
	// ... the GitHub clone, the one projects are bound to, registers as the primary.
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: github, Label: "quantum"})
	for name, e := range map[string]RegistryEdit{
		"no id":                {Op: RegOpRegister, Path: idless, Mirror: true},
		"as the default":       {Op: RegOpRegister, Path: gitlab, Mirror: true, Default: true},
		"the vault_path vault": {Op: RegOpRegister, Path: personal, Mirror: true},
	} {
		if _, err := apply(t, e); err == nil {
			t.Errorf("mirror %s: want a refusal", name)
		}
	}
	rep := mustApply(t, RegistryEdit{Op: RegOpRegister, Path: gitlab, Mirror: true})
	if rep.Label != "quantum-mirror" || !rep.Mirror || rep.Default {
		t.Errorf("report = %+v", rep)
	}
	reg := registryOf(t, h)
	var m RegistryConfigEntry
	for _, e := range reg {
		if e.Label == "quantum-mirror" {
			m = e
		}
	}
	if !m.Mirror || m.ID != vaultID(t, github) || m.Default {
		t.Errorf("mirror entry = %+v", m)
	}
	if len(rep.Peers) != 2 || rep.Peers[0].Role != "primary" || rep.Peers[1].Role != "mirror" || rep.Peers[0].Head == "" {
		t.Errorf("the report must show both clones' heads: %+v", rep.Peers)
	}
	// R2's ambiguous pair is now a primary and a mirror.
	d := derive(t)
	if d.byLabel(t, "quantum-mirror").Role != RoleMirror || len(d.finding(FindingDuplicateID)) != 0 {
		t.Errorf("%+v", d.Findings)
	}
	// A mirror is never a binding target: with the mirror registered, a project bound
	// to it would be reported, and registering it while bound is refused.
	h.writeConfig(regCfg(t, h) + "delta = \"" + gitlab + "\"\n")
	if _, err := apply(t, RegistryEdit{Op: RegOpUnregister, Label: "quantum-mirror"}); err == nil || !strings.Contains(err.Error(), "delta") {
		t.Errorf("unregister must name the project bound to it: %v", err)
	}
}

func TestRegister_MirrorOfAnUnboundCloneAndAnIDLessVault(t *testing.T) {
	h := newRegHost(t)
	personal := h.vault("personal", "personal", true)
	q := h.vault("q", "quantum", true)
	q2 := h.clone(q, "q2")
	idless := h.vault("idless", "", false)
	h.writeConfig("vault_path = \"" + personal + "\"\n")
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: q})
	rep := mustApply(t, RegistryEdit{Op: RegOpRegister, Path: idless})
	if registryOf(t, h)[0].ID == "" && !strings.Contains(strings.Join(rep.Warnings, " "), "no id") {
		t.Errorf("an id-less vault registers with a warning: %+v", rep)
	}
	rep = mustApply(t, RegistryEdit{Op: RegOpRegister, Path: q2, Mirror: true, Label: "q-two"})
	if rep.Label != "q-two" {
		t.Errorf("%+v", rep)
	}
	// A label already taken for a mirror's derived name asks for --label.
	q3 := h.clone(q, "q3")
	if _, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: q3, Mirror: true}); err != nil {
		t.Errorf("quantum-mirror is free: %v", err)
	}
	q4 := h.clone(q, "q4")
	if _, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: q4, Mirror: true}); err == nil || !strings.Contains(err.Error(), "--label") {
		t.Errorf("a taken derived mirror label asks for --label: %v", err)
	}
}

func TestRegister_UnreachableDefaultRefusesAFirstRegistration(t *testing.T) {
	h := newRegHost(t)
	b := h.vault("b", "quantum", true)
	h.writeConfig("vault_path = \"" + filepath.Join(h.home, "gone") + "\"\n")
	_, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: b})
	if err == nil || !strings.Contains(err.Error(), "must name the default") || !errors.Is(err, ErrRegistryNotAVault) {
		t.Fatalf("OQ11: a default that cannot be probed refuses the first registration: %v", err)
	}
}

func TestRegister_InvalidExistingRegistryIsNotEdited(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true)
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("a", a, "", "default") + regEntry("b", b, "", "default"))
	pre := regCfg(t, h)
	if _, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: h.vault("c", "c", true)}); err == nil || !strings.Contains(err.Error(), "already invalid") {
		t.Fatalf("%v", err)
	}
	if regCfg(t, h) != pre {
		t.Error("nothing is written")
	}
}

func TestUnregisterAndDefault(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true, "gamma")
	b2 := h.clone(b, "b2")
	c := h.vault("c", "other", true)
	h.writeConfig("vault_path = \"" + a + "\"\n\n[meta]\nversion_minor = 2\n")
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: b, Label: "quantum"})
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: b2, Mirror: true, Label: "quantum-m"})
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: c})

	refusals := map[string]RegistryEdit{
		"unregister an unknown label":       {Op: RegOpUnregister, Label: "nope"},
		"unregister the default":            {Op: RegOpUnregister, Label: "personal"},
		"unregister a primary with mirrors": {Op: RegOpUnregister, Label: "quantum"},
		"default an unknown label":          {Op: RegOpDefault, Label: "nope"},
		"default a mirror":                  {Op: RegOpDefault, Label: "quantum-m"},
	}
	for name, e := range refusals {
		pre := regCfg(t, h)
		if _, err := apply(t, e); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
		if regCfg(t, h) != pre {
			t.Errorf("%s: wrote", name)
		}
	}
	mustApply(t, RegistryEdit{Op: RegOpUnregister, Label: "quantum-m"})
	// An entry projects are bound to cannot be unregistered.
	h.writeConfig(regCfg(t, h) + "\n[project_vaults]\ngamma = \"" + b + "\"\n")
	if _, err := apply(t, RegistryEdit{Op: RegOpUnregister, Label: "quantum"}); err == nil || !strings.Contains(err.Error(), "gamma") {
		t.Errorf("want the bound-project refusal: %v", err)
	}
	rep := mustApply(t, RegistryEdit{Op: RegOpUnregister, Label: "other"})
	if len(registryOf(t, h)) != 2 || !rep.Changed {
		t.Errorf("%+v", registryOf(t, h))
	}

	// default: flips the flag and vault_path; already-default is a no-op.
	if rep := mustApply(t, RegistryEdit{Op: RegOpDefault, Label: "personal"}); rep.Changed {
		t.Errorf("already the default: %+v", rep)
	}
	rep = mustApply(t, RegistryEdit{Op: RegOpDefault, Label: "quantum"})
	got := regCfg(t, h)
	if !strings.Contains(got, "vault_path = \""+b+"\"") || !rep.Changed {
		t.Errorf("vault_path must follow:\n%s", got)
	}
	reg := registryOf(t, h)
	if reg[0].Default || !reg[1].Default {
		t.Errorf("%+v", reg)
	}
	if !strings.Contains(strings.Join(rep.Warnings, " "), "bound to the old default") {
		t.Errorf("the warning must count the bound projects: %+v", rep.Warnings)
	}
	// The vault behind an entry now holds another vault: refuse to make it the default.
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, vaultID(t, a), "default") + regEntry("quantum", b, idA))
	if _, err := apply(t, RegistryEdit{Op: RegOpDefault, Label: "quantum"}); err == nil || !strings.Contains(err.Error(), "different vault") {
		t.Errorf("an identity mismatch refuses: %v", err)
	}
}

func TestRelocate(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	old := h.vault("old", "quantum", true, "gamma")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\ngamma = \"" + old + "\"\n")
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: old, Label: "quantum"})
	newPath := filepath.Join(h.vaults, "moved")
	pre := regCfg(t, h)

	// The old path still holds the vault: it was copied, not moved.
	if err := os.Rename(old, newPath); err != nil {
		t.Fatal(err)
	}
	cp := filepath.Join(h.vaults, "old")
	if err := os.MkdirAll(filepath.Join(cp, ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	m, _ := os.ReadFile(filepath.Join(newPath, ".vibe-palace", "vault.toml"))
	if err := os.WriteFile(filepath.Join(cp, ".vibe-palace", "vault.toml"), m, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(t, RegistryEdit{Op: RegOpRelocate, Path: newPath, Label: "quantum"}); err == nil || !strings.Contains(err.Error(), "copied, not moved") {
		t.Fatalf("a still-present old path refuses: %v", err)
	}
	if err := os.RemoveAll(cp); err != nil {
		t.Fatal(err)
	}

	for name, e := range map[string]RegistryEdit{
		"unknown label":        {Op: RegOpRelocate, Path: newPath, Label: "nope"},
		"a different vault":    {Op: RegOpRelocate, Path: h.vault("z", "z", true), Label: "quantum"},
		"the same path":        {Op: RegOpRelocate, Path: old, Label: "quantum"},
		"the default's target": {Op: RegOpRelocate, Path: a, Label: "quantum"},
	} {
		if _, err := apply(t, e); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
	}
	rep := mustApply(t, RegistryEdit{Op: RegOpRelocate, Path: newPath, Label: "quantum"})
	got := regCfg(t, h)
	if !strings.Contains(got, "path = \""+newPath+"\"") || !strings.Contains(got, "gamma = \""+newPath+"\"") || strings.Contains(got, old) {
		t.Errorf("the entry and the binding must both move:\n%s", got)
	}
	if bak, _ := os.ReadFile(rep.BackupPath); string(bak) == got || !strings.Contains(string(bak), old) {
		t.Errorf("one write: the .bak holds the pre-image")
	}
	_ = pre

	// Relocating the DEFAULT rewrites vault_path.
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("personal", a, vaultID(t, a), "default"))
	moved := filepath.Join(h.vaults, "a-moved")
	if err := os.Rename(a, moved); err != nil {
		t.Fatal(err)
	}
	mustApply(t, RegistryEdit{Op: RegOpRelocate, Path: moved, Label: "personal"})
	if !strings.Contains(regCfg(t, h), "vault_path = \""+moved+"\"") {
		t.Errorf("vault_path must follow a relocated default:\n%s", regCfg(t, h))
	}
	// An id-less entry cannot be relocated (nothing proves the new path is the vault).
	idless := h.vault("idless", "", false)
	h.writeConfig("vault_path = \"" + moved + "\"\n\n" + regEntry("personal", moved, vaultID(t, moved), "default") + regEntry("i", idless, ""))
	other := h.vault("other-place", "", false)
	if _, err := apply(t, RegistryEdit{Op: RegOpRelocate, Path: other, Label: "i"}); err == nil || !strings.Contains(err.Error(), "caches no vault id") {
		t.Errorf("%v", err)
	}
}

// --- the write itself ----------------------------------------------------------

func TestApplyRegistryEdit_NeverCreatesTheConfigAndDryRunWritesNothing(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	if _, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: a, Default: true}); err == nil || !strings.Contains(err.Error(), "vp init") {
		t.Fatalf("no config: %v", err)
	}
	if _, err := os.Lstat(h.cfg); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a registry write must never create the config: %v", err)
	}
	h.writeConfig("vault_path = \"" + a + "\"\n")
	before := hashEveryFile(t, h.home)
	rep, err := ApplyRegistryEdit(RegistryEditRequest{RegistryEdit: RegistryEdit{Op: RegOpRegister, Path: a}, DryRun: true})
	if err != nil || !rep.DryRun || !rep.Changed || len(rep.Lines) == 0 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if d := diffHashes(before, hashEveryFile(t, h.home)); len(d) != 0 {
		t.Errorf("--dry-run wrote: %v", d)
	}
}

func TestApplyRegistryEdit_KeepsModeAndWritesThroughASymlink(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	real := filepath.Join(h.home, "dotfiles", "config.toml")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("vault_path = \""+a+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(h.cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, h.cfg); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	rep := mustApply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	if st, err := os.Lstat(h.cfg); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink must survive: %v %v", st, err)
	}
	if st, err := os.Stat(real); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the 0600 mode must be kept: %v %v", st, err)
	}
	if b, _ := os.ReadFile(real); !strings.Contains(string(b), "[vaults.personal]") {
		t.Errorf("the link's target must hold the registry:\n%s", b)
	}
	if st, err := os.Stat(rep.BackupPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the .bak holds the same secrets and must be 0600: %v %v", st, err)
	}
}

// The compare before the replace refuses a change made while the edit was being
// prepared. This proves the GUARD, not atomicity: a change after the compare is the
// inherited lost-update window (casWriteHostConfig).
func TestApplyRegistryEdit_RefusesAChangeMadeBeforeTheCompare(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	h.writeConfig("vault_path = \"" + a + "\"\n")
	orig := bindBeforeWrite
	t.Cleanup(func() { bindBeforeWrite = orig })
	var theirs string
	bindBeforeWrite = func() {
		theirs = regCfg(t, h) + "# another writer\n"
		if err := os.WriteFile(h.cfg, []byte(theirs), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	if err == nil || !strings.Contains(err.Error(), "changed while the write was being prepared") {
		t.Fatalf("%v", err)
	}
	if regCfg(t, h) != theirs {
		t.Error("the other writer's bytes must stay in place")
	}
}

// A verification failure puts the pre-image back, and says so; if another writer
// changed the file after ours, it is left alone.
func TestApplyRegistryEdit_RestoresWhenVerificationFails(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	pre := "vault_path = \"" + a + "\"\n"
	h.writeConfig(pre)
	orig := bindBeforeVerify
	t.Cleanup(func() { bindBeforeVerify = orig })
	// Verification re-reads the config through the XDG path, so pointing that at an
	// empty directory makes the written registry unreadable to it, deterministically.
	realXDG := os.Getenv("XDG_CONFIG_HOME")
	bindBeforeVerify = func() { t.Setenv("XDG_CONFIG_HOME", t.TempDir()) }
	_, err := apply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	t.Setenv("XDG_CONFIG_HOME", realXDG)
	if err == nil || !strings.Contains(err.Error(), "was restored to its previous bytes") {
		t.Fatalf("%v", err)
	}
	if regCfg(t, h) != pre {
		t.Errorf("the pre-image must be back:\n%s", regCfg(t, h))
	}

	h.writeConfig(pre)
	bindBeforeVerify = func() {
		if err := os.WriteFile(h.cfg, []byte(regCfg(t, h)+"# another writer\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	}
	_, err = apply(t, RegistryEdit{Op: RegOpRegister, Path: a})
	t.Setenv("XDG_CONFIG_HOME", realXDG)
	if err == nil || !strings.Contains(err.Error(), "NOT restored") && !strings.Contains(err.Error(), "ALSO FAILED") {
		t.Fatalf("a file another writer changed is not overwritten: %v", err)
	}
	if !strings.Contains(regCfg(t, h), "# another writer") {
		t.Error("the other writer's change must survive")
	}
}

// A hermetic round trip of the Done-definition's mixed-fleet and rollback claims.
func TestRegister_RollbackByDeletingTheTablesKeepsTheHostWorking(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "quantum", true, "gamma")
	pre := "vault_path = \"" + a + "\"\n\n[meta]\nversion_major = 1\nversion_minor = 2\n\n[project_vaults]\ngamma = \"" + b + "\"\n"
	h.writeConfig(pre)
	proj := t.TempDir()
	if err := os.WriteFile(filepath.Join(proj, ".vibe-palace.toml"), []byte("[project]\nname = \"gamma\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeRes, err := ResolveVaultBinding(proj)
	if err != nil {
		t.Fatal(err)
	}
	mustApply(t, RegistryEdit{Op: RegOpRegister, Path: b})
	afterRes, err := ResolveVaultBinding(proj)
	if err != nil || afterRes.Path != beforeRes.Path || afterRes.Source != beforeRes.Source {
		t.Fatalf("registering changes no resolution: %+v vs %+v (%v)", afterRes, beforeRes, err)
	}
	// Delete every [vaults.*] table by hand: what is left resolves exactly as before.
	text := regCfg(t, h)
	for len(registryOf(t, h)) > 0 {
		label := registryOf(t, h)[0].Label
		if text, err = removeSection(text, "vaults."+label); err != nil {
			t.Fatal(err)
		}
		h.writeConfig(text)
	}
	rolled, err := ResolveVaultBinding(proj)
	if err != nil || rolled.Path != beforeRes.Path {
		t.Errorf("after deleting the tables: %+v, %v", rolled, err)
	}
	if root, _, err := ResolveGlobalVaultPath(); err != nil || root != a {
		t.Errorf("vault_path stays valid: %q, %v", root, err)
	}
}
