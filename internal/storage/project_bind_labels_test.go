// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// ADR-018 Decisions 12 and 13: label-valued bindings, the tier-1 `vault` key, and
// the convert / revert migrations. Every test builds its own HOME and
// XDG_CONFIG_HOME (rebindEnv), so none reads the ambient host config.

// labelHost is a host with three registered primaries: personal (the default and
// vault_path), quantum and other.
type labelHost struct {
	home                   string
	global, quantum, other string
	gid, qid, oid          string
	cfg                    string
	bindings               string // the [project_vaults] body
}

func newLabelHost(t *testing.T) *labelHost {
	t.Helper()
	home := rebindEnv(t)
	h := &labelHost{home: home}
	h.global = rebindVault(t, filepath.Join(home, "global-vault"))
	h.quantum = rebindVault(t, filepath.Join(home, "quantum-vault"), "qa", "qb")
	h.other = rebindVault(t, filepath.Join(home, "other-vault"), "qc")
	h.gid, h.qid, h.oid = giveID(t, h.global, "personal"), giveID(t, h.quantum, "quantum"), giveID(t, h.other, "other")
	cfg, err := VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	h.cfg = cfg
	return h
}

func lentry(label, path, id string, flags ...string) string {
	s := "[vaults." + label + "]\npath = \"" + path + "\"\n"
	if id != "" {
		s += "id = \"" + id + "\"\n"
	}
	for _, f := range flags {
		s += f + " = true\n"
	}
	return s + "\n"
}

// write writes the host config: vault_path, the three entries, extra entries, and
// [project_vaults].
func (h *labelHost) write(t *testing.T, bindings string, extraEntries ...string) {
	t.Helper()
	cfg := "vault_path = \"" + h.global + "\"\n\n" +
		lentry("personal", h.global, h.gid, "default") + lentry("quantum", h.quantum, h.qid) + lentry("other", h.other, h.oid)
	for _, e := range extraEntries {
		cfg += e
	}
	if bindings != "" {
		cfg += "[project_vaults]\n" + bindings
	}
	h.bindings = bindings
	rebindWrite(t, h.cfg, cfg)
}

func (h *labelHost) state(t *testing.T) hostState {
	t.Helper()
	st, err := readHostState()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// checkout makes a checkout naming slug, with an optional local.toml body.
func (h *labelHost) checkout(t *testing.T, name, slug, local string) string {
	t.Helper()
	co := bindCheckout(t, h.home, name, slug)
	if local != "" {
		rebindWrite(t, filepath.Join(co, ".vibe-palace", "local.toml"), local)
	}
	return co
}

func isRejected(err error) bool { return errors.Is(err, ErrVaultBindingRejected) }

// --- the seam ---------------------------------------------------------------

func TestBindingValueIsALabelIffASlug(t *testing.T) {
	for v, want := range map[string]bool{
		"quantum": true, "my-vault": true, "~/x": false, "/abs/x": false, "rel/x": false, "": false, "~": false,
	} {
		if got := isBindingLabel(v); got != want {
			t.Errorf("isBindingLabel(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestBindingSeamResolvesALabelAndRefusesEveryBadOneWithTheSentinel(t *testing.T) {
	h := newLabelHost(t)
	mirror := copyManifest(t, h.quantum, rebindVault(t, filepath.Join(h.home, "quantum-mirror")))
	noid := rebindVault(t, filepath.Join(h.home, "noid-vault"))
	h.write(t, "", lentry("qmirror", mirror, h.qid, "mirror"), lentry("noid", noid, ""))

	cases := []struct {
		name, value string
		mutate      func()
		want        string // "" = resolves to quantum
	}{
		{"label resolves", "quantum", nil, ""},
		{"unknown label", "nope", nil, "not a registered vault"},
		{"mirror entry", "qmirror", nil, "mirror"},
		{"entry with no cached id", "noid", nil, "caches no vault id"},
		{"the default entry", "personal", nil, "DIFFERENT vault"},
		{"id on disk differs", "quantum", func() { copyManifest(t, h.other, h.quantum) }, "different vault"},
		{"manifest gone", "quantum", func() { _ = os.Remove(filepath.Join(h.quantum, ".vibe-palace", "vault.toml")) }, "holds no vault manifest"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Each case reads the state it needs; mutate runs last so the id cached
			// in st is the registered one and the vault now differs.
			st := h.state(t)
			if c.mutate != nil {
				id := h.qid
				defer func() {
					rebindWrite(t, filepath.Join(h.quantum, ".vibe-palace", "vault.toml"), "format = 2\nid = \""+id+"\"\nname = \"quantum\"\n")
				}()
				c.mutate()
			}
			root, err := boundVaultRootSt(st, "qa", c.value)
			if c.want == "" {
				if err != nil || !sameVaultRoot(root, h.quantum) {
					t.Fatalf("root %q err %v, want %s", root, err, h.quantum)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one containing %q", err, c.want)
			}
			if !isRejected(err) {
				t.Errorf("a label refusal MUST wrap ErrVaultBindingRejected (the hook falls back to the global vault on anything else): %v", err)
			}
		})
	}
	t.Run("a host with no registry refuses every label", func(t *testing.T) {
		rebindWrite(t, h.cfg, "vault_path = \""+h.global+"\"\n\n[project_vaults]\nqa = \"quantum\"\n")
		_, err := boundVaultRootSt(h.state(t), "qa", "quantum")
		if err == nil || !isRejected(err) || !strings.Contains(err.Error(), "no [vaults] registry") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a path is unchanged", func(t *testing.T) {
		h.write(t, "")
		root, err := boundVaultRootSt(h.state(t), "qa", h.quantum)
		if err != nil || !sameVaultRoot(root, h.quantum) {
			t.Fatalf("%q, %v", root, err)
		}
		if _, err := boundVaultRootSt(h.state(t), "qa", "rel/x"); err == nil || !isRejected(err) {
			t.Errorf("a relative path still refuses: %v", err)
		}
	})
}

// --- the resolver -----------------------------------------------------------

func TestResolveATierTwoLabelBindingRoutesLikeThePath(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "qa = \"quantum\"\n")
	co := h.checkout(t, "qa", "qa", "")
	res, err := ResolveVaultBinding(co)
	if err != nil || !sameVaultRoot(res.Path, h.quantum) || !strings.HasPrefix(res.Source, "binding:") || !strings.HasSuffix(res.Source, "#qa") {
		t.Fatalf("%+v, %v", res, err)
	}
	// The same layout by path resolves to the same root: a label changes the spelling, not the vault.
	h.write(t, "qa = \""+h.quantum+"\"\n")
	if res2, err := ResolveVaultBinding(co); err != nil || res2.Path != res.Path {
		t.Fatalf("path form %+v, %v", res2, err)
	}
}

func TestResolveATierOneLabel(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	cases := []struct {
		name, local, marker string
		want                string // "" resolves to other
		sentinel            error
	}{
		{name: "dual-key agrees", local: "vault_path = \"" + h.other + "\"\nvault = \"other\"\n"},
		{name: "label alone", local: "vault = \"other\"\n"},
		{name: "label names the default", local: "vault = \"personal\"\n", want: "personal"}, // tier 1 may name the default; see below
		{name: "dual-key disagrees", local: "vault_path = \"" + h.quantum + "\"\nvault = \"other\"\n", want: "different"},
		{name: "unknown label", local: "vault_path = \"" + h.other + "\"\nvault = \"nope\"\n", want: "not a registered vault"},
		{name: "label swallowed by a table", local: "[x]\nvault = \"other\"\n", want: "defined under table", sentinel: ErrSwallowedVaultPath},
		{name: "a tracked marker carrying vault", local: "vault_path = \"" + h.other + "\"\n", marker: "vault = \"other\"\n", want: "identity marker never names a vault"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			co := filepath.Join(h.home, "code", "t1-"+strings.ReplaceAll(c.name, " ", "-"))
			rebindWrite(t, filepath.Join(co, ".vibe-palace.toml"), c.marker+"[project]\nname = \"qa\"\n")
			rebindWrite(t, filepath.Join(co, ".vibe-palace", "local.toml"), c.local)
			res, err := ResolveVaultBinding(co)
			switch {
			case c.name == "label names the default":
				// a checkout's tier-1 selector may name any registered primary, the default included
				if err != nil || !sameVaultRoot(res.Path, h.global) {
					t.Fatalf("%+v, %v", res, err)
				}
			case c.want == "":
				if err != nil || !sameVaultRoot(res.Path, h.other) || !strings.Contains(res.Source, "cwd-local:") {
					t.Fatalf("%+v, %v", res, err)
				}
			default:
				if err == nil || !isRejected(err) || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("err = %v, want a rejection containing %q", err, c.want)
				}
				if c.sentinel != nil && !errors.Is(err, c.sentinel) {
					t.Errorf("err does not wrap %v: %v", c.sentinel, err)
				}
			}
		})
	}
}

// --- bind --vault <label> (F1) ------------------------------------------------

func TestBindAcceptsALabelAndWritesTheLabel(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	co := h.checkout(t, "nw", "nw", "")
	pre := bindRead(t, h.cfg)
	rep, err := BindProjectVaults(BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "quantum", Mode: BindNew, Checkouts: []string{co}})
	if err != nil {
		t.Fatal(err)
	}
	if !sameVaultRoot(rep.Vault, h.quantum) {
		t.Errorf("rep.Vault = %q, want the RESOLVED root, not the label", rep.Vault)
	}
	got := bindRead(t, h.cfg)
	if !strings.Contains(got, "nw = \"quantum\"") {
		t.Errorf("the label is what is written:\n%s", got)
	}
	if len(rep.Registry) != 0 {
		t.Errorf("a label names an entry that already exists; nothing to register: %v", rep.Registry)
	}
	if bak := bindRead(t, rep.BackupPath); bak != pre {
		t.Errorf(".bak is not the pre-bind config")
	}
	if res, err := ResolveVaultBinding(co); err != nil || !sameVaultRoot(res.Path, h.quantum) {
		t.Errorf("the checkout resolves through the label: %+v, %v", res, err)
	}
	// Only the binding was added: everything before it is the pre-bind config.
	if !strings.HasPrefix(got, pre) || !strings.HasSuffix(got, "[project_vaults]\nnw = \"quantum\"\n") {
		t.Errorf("more than the binding changed:\n%s", got)
	}
}

func TestBindALabelRefusals(t *testing.T) {
	mirrorFor := func(h *labelHost, t *testing.T) string {
		return copyManifest(t, h.quantum, rebindVault(t, filepath.Join(h.home, "qmirror")))
	}
	cases := []struct {
		name  string
		setup func(h *labelHost, t *testing.T) BindVaultsRequest
		want  string
	}{
		{"unknown label", func(h *labelHost, t *testing.T) BindVaultsRequest {
			h.write(t, "")
			return BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "nope", Mode: BindNew}
		}, "not a registered vault"},
		{"a mirror", func(h *labelHost, t *testing.T) BindVaultsRequest {
			h.write(t, "", lentry("qmirror", mirrorFor(h, t), h.qid, "mirror"))
			return BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "qmirror", Mode: BindNew}
		}, "mirror"},
		{"no cached id", func(h *labelHost, t *testing.T) BindVaultsRequest {
			h.write(t, "", lentry("noid", rebindVault(t, filepath.Join(h.home, "noid")), ""))
			return BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "noid", Mode: BindNew}
		}, "caches no vault id"},
		{"id mismatch", func(h *labelHost, t *testing.T) BindVaultsRequest {
			h.write(t, "")
			copyManifest(t, h.other, h.quantum)
			return BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "quantum", Mode: BindNew}
		}, "different vault"},
		{"the default vault", func(h *labelHost, t *testing.T) BindVaultsRequest {
			h.write(t, "")
			return BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "personal", Mode: BindNew}
		}, "DIFFERENT vault"},
		{"a label with CheckRoot", func(h *labelHost, t *testing.T) BindVaultsRequest {
			h.write(t, "")
			return BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "quantum", CheckRoot: h.quantum, Mode: BindNew}
		}, "CheckRoot is for an unregistered scratch path"},
		{"re-pointing to another label", func(h *labelHost, t *testing.T) BindVaultsRequest {
			h.write(t, "nw = \"quantum\"\n")
			return BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "other", Mode: BindNew}
		}, "re-pointing a binding is refused"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newLabelHost(t)
			req := c.setup(h, t)
			before := bindRead(t, h.cfg)
			_, err := BindProjectVaults(req)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one containing %q", err, c.want)
			}
			if got := bindRead(t, h.cfg); got != before {
				t.Errorf("a refused bind changed the config:\n%s", got)
			}
		})
	}
}

func TestBindALabelForASlugAlreadyBoundByPathToTheSameRootIsAlreadyBound(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "nw = \""+h.quantum+"\"\n")
	before := bindRead(t, h.cfg)
	rep, err := BindProjectVaults(BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "quantum", Mode: BindNew})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Change != "already bound" || bindRead(t, h.cfg) != before {
		t.Errorf("%+v\n%s", rep, bindRead(t, h.cfg))
	}
}

func TestBindALabelDryRunWritesNothing(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	before := bindRead(t, h.cfg)
	rep, err := BindProjectVaults(BindVaultsRequest{Slugs: []string{"nw"}, VaultPath: "quantum", Mode: BindNew, DryRun: true})
	if err != nil || !rep.DryRun || !strings.Contains(rep.Change, "nw = \"quantum\"") {
		t.Fatalf("%+v, %v", rep, err)
	}
	if bindRead(t, h.cfg) != before {
		t.Errorf("a dry run wrote")
	}
}

// --- the other registry readers ---------------------------------------------

func TestUnregisterRefusesWhileALabelBindingNamesTheEntry(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "qa = \"quantum\"\n")
	_, err := ApplyRegistryEdit(RegistryEditRequest{RegistryEdit: RegistryEdit{Op: RegOpUnregister, Label: "quantum"}})
	if err == nil || !strings.Contains(err.Error(), "are bound to") {
		t.Fatalf("err = %v", err)
	}
}

func TestRelocateRewritesPathBindingsAndSkipsLabels(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "qa = \"quantum\"\nqb = \""+h.quantum+"\"\n")
	newPath := filepath.Join(h.home, "moved")
	facts := func(root string) vaultFacts {
		if sameVaultRoot(root, newPath) {
			return vaultFacts{Reachable: true, ID: h.qid}
		}
		return vaultFacts{Why: "gone"}
	}
	p, err := planRelocate(h.state(t), RegistryEdit{Op: RegOpRelocate, Label: "quantum", Path: newPath}, facts)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Bindings["qa"]; ok {
		t.Errorf("a label follows its entry; it must not be rewritten: %v", p.Bindings)
	}
	if p.Bindings["qb"] != newPath {
		t.Errorf("a path binding is rewritten: %v", p.Bindings)
	}
}

func TestThePathBindingAdvisoryIsRaisedOnlyForAHostWithARegistry(t *testing.T) {
	h := newLabelHost(t)
	has := func() bool {
		reg, err := DeriveHostRegistry()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range reg.Findings {
			if f.Code == FindingPathBindings {
				return true
			}
		}
		return false
	}
	h.write(t, "qa = \"quantum\"\n")
	if has() {
		t.Errorf("a label-valued binding is not deprecated")
	}
	h.write(t, "qa = \""+h.quantum+"\"\n")
	if !has() {
		t.Errorf("a path-valued binding on a registry host is the advisory")
	}
	rebindWrite(t, h.cfg, "vault_path = \""+h.global+"\"\n\n[project_vaults]\nqa = \""+h.quantum+"\"\n")
	if has() {
		t.Errorf("a host with no registry has no advisory")
	}
}

func TestDiscoveryAndTheRegistryDerivationSeeALabelBinding(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "qa = \"quantum\"\n")
	reg, err := DeriveHostRegistry()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range reg.Vaults {
		if v.Label == "quantum" {
			if len(v.BoundProjects) != 1 || v.BoundProjects[0] != "qa" {
				t.Errorf("the label binding attaches to its entry: %+v", v)
			}
			return
		}
	}
	t.Fatal("no quantum entry")
}

// --- convert ----------------------------------------------------------------

func TestConvertRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(h *labelHost, t *testing.T) ConvertBindingsRequest
		want  string
		slug  string // the inventory line that carries the refusal ("" = whole command)
	}{
		{"no registry", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			rebindWrite(t, h.cfg, "vault_path = \""+h.global+"\"\n\n[project_vaults]\nqa = \""+h.quantum+"\"\n")
			return ConvertBindingsRequest{}
		}, "no [vaults] registry", ""},
		{"an unregistered root", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			h.write(t, "qa = \""+rebindVault(t, filepath.Join(h.home, "stranger"), "qa")+"\"\n")
			return ConvertBindingsRequest{}
		}, "not a registered vault", "qa"},
		{"a mirror root", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			m := copyManifest(t, h.quantum, rebindVault(t, filepath.Join(h.home, "qmirror"), "qa"))
			h.write(t, "qa = \""+m+"\"\n", lentry("qmirror", m, h.qid, "mirror"))
			return ConvertBindingsRequest{}
		}, "mirror", "qa"},
		{"an entry with no id", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			noid := rebindVault(t, filepath.Join(h.home, "noid"), "qa")
			h.write(t, "qa = \""+noid+"\"\n", lentry("noid", noid, ""))
			return ConvertBindingsRequest{}
		}, "caches no vault id", "qa"},
		{"an id mismatch", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			h.write(t, "qa = \""+h.quantum+"\"\n")
			copyManifest(t, h.other, h.quantum)
			return ConvertBindingsRequest{}
		}, "different vault", "qa"},
		{"the default vault", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			h.write(t, "qa = \""+h.global+"\"\n")
			return ConvertBindingsRequest{}
		}, "default vault", "qa"},
		{"one refusal refuses all", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			h.write(t, "qa = \""+h.quantum+"\"\nqz = \""+rebindVault(t, filepath.Join(h.home, "stranger"))+"\"\n")
			return ConvertBindingsRequest{}
		}, "nothing was written", ""},
		{"a checkout with no local.toml", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			h.write(t, "qa = \""+h.quantum+"\"\n")
			return ConvertBindingsRequest{Checkouts: []string{h.checkout(t, "bare", "qa", "")}}
		}, "nothing was written", ""},
		{"a checkout whose local.toml does not parse", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			h.write(t, "qa = \""+h.quantum+"\"\n")
			return ConvertBindingsRequest{Checkouts: []string{h.checkout(t, "bad", "qa", "vault_path = [\n")}}
		}, "nothing was written", ""},
		{"a checkout selector naming an unregistered vault", func(h *labelHost, t *testing.T) ConvertBindingsRequest {
			h.write(t, "qa = \""+h.quantum+"\"\n")
			stranger := rebindVault(t, filepath.Join(h.home, "stranger"))
			return ConvertBindingsRequest{Checkouts: []string{h.checkout(t, "stray", "qa", "vault_path = \""+stranger+"\"\n")}}
		}, "nothing was written", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newLabelHost(t)
			req := c.setup(h, t)
			before := bindRead(t, h.cfg)
			rep, err := ConvertBindings(req)
			if err == nil || !strings.Contains(err.Error()+reportText(rep), c.want) {
				t.Fatalf("err = %v, report %+v, want %q", err, rep, c.want)
			}
			if got := bindRead(t, h.cfg); got != before {
				t.Errorf("a refused convert changed the config:\n%s", got)
			}
			if _, serr := os.Stat(h.cfg + ".bak"); serr == nil {
				t.Errorf("a refused convert made a .bak")
			}
			if c.slug != "" {
				found := false
				for _, b := range rep.Bindings {
					if b.Slug == c.slug && b.State == LabelRefused {
						found = true
					}
				}
				if !found {
					t.Errorf("the inventory must carry the refusal: %+v", rep.Bindings)
				}
			}
		})
	}
}

func reportText(rep LabelMigrationReport) string {
	var b strings.Builder
	for _, l := range rep.Bindings {
		b.WriteString(l.Why + "\n")
	}
	for _, l := range rep.Checkouts {
		b.WriteString(l.Why + "\n")
	}
	return b.String()
}

func TestConvertDryRunIsByteForByteReadOnlyAndAReRunIsANoOp(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "qa = \""+h.quantum+"\"\nqc = \""+h.other+"\"\n")
	co := h.checkout(t, "qa", "qa", "vault_path = \""+h.quantum+"\"\n")
	snap := func() string {
		return bindRead(t, h.cfg) + "|" + bindRead(t, filepath.Join(co, ".vibe-palace", "local.toml"))
	}
	pre := snap()

	rep, err := ConvertBindings(ConvertBindingsRequest{Checkouts: []string{co}, DryRun: true})
	if err != nil || rep.Changed != true || !rep.DryRun {
		t.Fatalf("%+v, %v", rep, err)
	}
	if snap() != pre {
		t.Fatalf("a dry run wrote")
	}
	for _, p := range []string{h.cfg + ".bak", filepath.Join(co, ".vibe-palace", "local.toml.bak")} {
		if _, serr := os.Stat(p); serr == nil {
			t.Errorf("a dry run made %s", p)
		}
	}

	rep, err = ConvertBindings(ConvertBindingsRequest{Checkouts: []string{co}})
	if err != nil || !rep.Changed {
		t.Fatalf("%+v, %v", rep, err)
	}
	st := h.state(t)
	if st.Bindings["qa"] != "quantum" || st.Bindings["qc"] != "other" {
		t.Errorf("bindings = %v", st.Bindings)
	}
	local := bindRead(t, filepath.Join(co, ".vibe-palace", "local.toml"))
	if !strings.Contains(local, "vault_path = ") || !strings.Contains(local, `vault = "quantum"`) {
		t.Errorf("local.toml must be dual-key:\n%s", local)
	}
	if bak := bindRead(t, rep.BackupPath); !strings.Contains(bak, "qa = \""+h.quantum+"\"") {
		t.Errorf(".bak is the pre-convert config:\n%s", bak)
	}
	after := snap()
	bak := bindRead(t, h.cfg+".bak")

	rep, err = ConvertBindings(ConvertBindingsRequest{Checkouts: []string{co}})
	if err != nil || rep.Changed {
		t.Fatalf("a re-run must change nothing: %+v, %v", rep, err)
	}
	if snap() != after || bindRead(t, h.cfg+".bak") != bak {
		t.Errorf("a re-run wrote something")
	}
	for _, b := range rep.Bindings {
		if b.State != LabelAlready {
			t.Errorf("%+v", b)
		}
	}
}

// --- the transaction (F2) ---------------------------------------------------

// txnHost is a host with two bindings and three checkouts, each with a path-only
// local.toml, ready to convert.
type txnHost struct {
	*labelHost
	checkouts []string
	files     []string // every file the transaction may write, config first
	pre       map[string]string
}

func newTxnHost(t *testing.T) *txnHost {
	t.Helper()
	h := newLabelHost(t)
	h.write(t, "qa = \""+h.quantum+"\"\nqc = \""+h.other+"\"\n")
	x := &txnHost{labelHost: h}
	x.checkouts = []string{
		h.checkout(t, "c0", "qa", "vault_path = \""+h.quantum+"\"\n"),
		h.checkout(t, "c1", "qc", "vault_path = \""+h.other+"\"\n# kept\n"),
		h.checkout(t, "c2", "qa", "vault_path = \""+h.quantum+"\"\n"),
	}
	x.files = []string{h.cfg}
	for _, c := range x.checkouts {
		x.files = append(x.files, filepath.Join(c, ".vibe-palace", "local.toml"))
	}
	x.pre = map[string]string{}
	for _, f := range x.files {
		x.pre[f] = bindRead(t, f)
	}
	return x
}

func (x *txnHost) assertAllPreImage(t *testing.T) {
	t.Helper()
	for _, f := range x.files {
		if got := bindRead(t, f); got != x.pre[f] {
			t.Errorf("%s is not its pre-transaction bytes:\n%s", f, got)
		}
	}
}

// assertBaksArePreImages is the .bak semantics rule (codex delta pass): after a
// rollback every .bak a transaction touched holds the PRE-TRANSACTION contents of its file.
func (x *txnHost) assertBaksArePreImages(t *testing.T, wrote ...string) {
	t.Helper()
	for _, f := range wrote {
		if got := bindRead(t, f+".bak"); got != x.pre[f] {
			t.Errorf("%s.bak is not the pre-transaction contents of %s:\n%s", f, f, got)
		}
	}
}

func resetLabelSeams(t *testing.T) {
	t.Helper()
	h, a, b, c := labelsBeforeHostWrite, labelsAfterHostWrite, labelsBeforeCheckoutWrite, labelsBeforeVerify
	t.Cleanup(func() {
		labelsBeforeHostWrite, labelsAfterHostWrite, labelsBeforeCheckoutWrite, labelsBeforeVerify = h, a, b, c
	})
}

func TestConvertRollsBackEverythingWhenAnyStepFails(t *testing.T) {
	boom := errors.New("injected failure")
	cases := []struct {
		name   string
		inject func(x *txnHost, t *testing.T)
		wrote  []int // indexes into x.files whose .bak the transaction wrote before it failed
	}{
		{"after the host write", func(x *txnHost, t *testing.T) {
			labelsAfterHostWrite = func() error { return boom }
		}, []int{0}},
		{"writing the first checkout", func(x *txnHost, t *testing.T) {
			labelsBeforeCheckoutWrite = func(i int) error {
				if i == 0 {
					return boom
				}
				return nil
			}
		}, []int{0}},
		{"writing a middle checkout", func(x *txnHost, t *testing.T) {
			labelsBeforeCheckoutWrite = func(i int) error {
				if i == 1 {
					return boom
				}
				return nil
			}
		}, []int{0, 1}},
		{"writing the last checkout", func(x *txnHost, t *testing.T) {
			labelsBeforeCheckoutWrite = func(i int) error {
				if i == 2 {
					return boom
				}
				return nil
			}
		}, []int{0, 1, 2}},
		{"post-write verification", func(x *txnHost, t *testing.T) {
			labelsBeforeVerify = func() error { return boom }
		}, []int{0, 1, 2, 3}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			x := newTxnHost(t)
			resetLabelSeams(t)
			c.inject(x, t)
			_, err := ConvertBindings(ConvertBindingsRequest{Checkouts: x.checkouts})
			if err == nil || !errors.Is(err, boom) {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(err.Error(), "restored") {
				t.Errorf("the error names what was rolled back: %v", err)
			}
			x.assertAllPreImage(t)
			var wrote []string
			for _, i := range c.wrote {
				wrote = append(wrote, x.files[i])
			}
			x.assertBaksArePreImages(t, wrote...)
		})
	}
}

func TestConvertTheHostConfigCasRefusalWritesNothing(t *testing.T) {
	x := newTxnHost(t)
	resetLabelSeams(t)
	// Another writer changes the host config between prepare and write: the CAS refuses.
	labelsBeforeHostWrite = func() { rebindWrite(t, x.cfg, x.pre[x.cfg]+"# another writer\n") }
	_, err := ConvertBindings(ConvertBindingsRequest{Checkouts: x.checkouts})
	if err == nil || !strings.Contains(err.Error(), "changed while the write was being prepared") {
		t.Fatalf("err = %v", err)
	}
	for _, f := range x.files[1:] {
		if bindRead(t, f) != x.pre[f] {
			t.Errorf("%s changed", f)
		}
		if _, serr := os.Stat(f + ".bak"); serr == nil {
			t.Errorf("%s.bak exists", f)
		}
	}
}

func TestConvertRollbackLeavesAFileAnotherWriterChanged(t *testing.T) {
	boom := errors.New("injected failure")
	t.Run("a checkout", func(t *testing.T) {
		x := newTxnHost(t)
		resetLabelSeams(t)
		c1 := x.files[2]
		labelsBeforeVerify = func() error {
			rebindWrite(t, c1, bindRead(t, c1)+"# edited by someone else\n")
			return boom
		}
		_, err := ConvertBindings(ConvertBindingsRequest{Checkouts: x.checkouts})
		if err == nil || !strings.Contains(err.Error(), c1+": NOT restored") || !strings.Contains(err.Error(), "another writer") {
			t.Fatalf("err = %v", err)
		}
		if !strings.Contains(bindRead(t, c1), "edited by someone else") {
			t.Errorf("another writer's change must not be overwritten")
		}
		// The others, and the host config, are restored.
		for _, i := range []int{0, 1, 3} {
			if got := bindRead(t, x.files[i]); got != x.pre[x.files[i]] {
				t.Errorf("%s not restored:\n%s", x.files[i], got)
			}
		}
	})
	t.Run("the host config", func(t *testing.T) {
		x := newTxnHost(t)
		resetLabelSeams(t)
		labelsBeforeVerify = func() error {
			rebindWrite(t, x.cfg, bindRead(t, x.cfg)+"# edited by someone else\n")
			return boom
		}
		_, err := ConvertBindings(ConvertBindingsRequest{Checkouts: x.checkouts})
		if err == nil || !strings.Contains(err.Error(), x.cfg+": NOT restored") {
			t.Fatalf("err = %v", err)
		}
		if !strings.Contains(bindRead(t, x.cfg), "edited by someone else") || !strings.Contains(bindRead(t, x.cfg), `qa = "quantum"`) {
			t.Errorf("the host config belongs to the other writer now")
		}
		for _, i := range []int{1, 2, 3} {
			if bindRead(t, x.files[i]) != x.pre[x.files[i]] {
				t.Errorf("%s not restored", x.files[i])
			}
		}
	})
	t.Run("a checkout changed between prepare and write aborts the rest", func(t *testing.T) {
		x := newTxnHost(t)
		resetLabelSeams(t)
		c2 := x.files[3]
		labelsBeforeCheckoutWrite = func(i int) error {
			if i == 1 {
				rebindWrite(t, c2, bindRead(t, c2)+"# edited by someone else\n")
				return nil
			}
			return nil
		}
		// i == 1 is c1; edit c2 early so c2's own pre-write re-read catches it.
		_, err := ConvertBindings(ConvertBindingsRequest{Checkouts: x.checkouts})
		if err == nil || !strings.Contains(err.Error(), "changed while the convert was being prepared") {
			t.Fatalf("err = %v", err)
		}
		if !strings.Contains(bindRead(t, c2), "edited by someone else") {
			t.Errorf("another writer's change must not be overwritten")
		}
		for _, i := range []int{0, 1, 2} {
			if bindRead(t, x.files[i]) != x.pre[x.files[i]] {
				t.Errorf("%s not restored", x.files[i])
			}
		}
	})
}

func TestConvertARealVerificationFailureRollsBack(t *testing.T) {
	x := newTxnHost(t)
	resetLabelSeams(t)
	// After every write, give the quantum vault another vault's id: the resolver then
	// refuses the converted label (the id on disk no longer matches the cached one).
	labelsBeforeVerify = func() error {
		copyManifest(t, x.other, x.quantum)
		return nil
	}
	t.Cleanup(func() {
		rebindWrite(t, filepath.Join(x.quantum, ".vibe-palace", "vault.toml"), "format = 2\nid = \""+x.qid+"\"\nname = \"quantum\"\n")
	})
	_, err := ConvertBindings(ConvertBindingsRequest{Checkouts: x.checkouts})
	if err == nil || !strings.Contains(err.Error(), "verify") {
		t.Fatalf("err = %v", err)
	}
	x.assertAllPreImage(t)
}

// --- convert then revert (the done-definition's fixture; F5) -----------------

// legacyResolveBinding is the pre-label resolver's reading of one [project_vaults]
// value (6b2a58d boundVaultRoot): an absolute path to a directory holding a vault
// manifest, anything else refused. It is a test-only copy, pinned and not imported,
// so it cannot drift with the resolver it checks.
func legacyResolveBinding(t *testing.T, cfg, slug string) (string, error) {
	t.Helper()
	var top map[string]any
	if _, err := toml.Decode(bindRead(t, cfg), &top); err != nil {
		t.Fatal(err)
	}
	pv, _ := top["project_vaults"].(map[string]any)
	v, _ := pv[slug].(string)
	return legacyVaultRoot(v)
}

func legacyVaultRoot(v string) (string, error) {
	if strings.HasPrefix(v, "~/") {
		home, _ := os.UserHomeDir()
		v = filepath.Join(home, v[2:])
	}
	if !filepath.IsAbs(v) {
		return "", errors.New("legacy resolver: not an absolute path")
	}
	v = filepath.Clean(v)
	if st, err := os.Stat(v); err != nil || !st.IsDir() {
		return "", errors.New("legacy resolver: not a directory")
	}
	if st, err := os.Stat(filepath.Join(v, ".vibe-palace", "vault.toml")); err != nil || !st.Mode().IsRegular() {
		return "", errors.New("legacy resolver: no vault manifest")
	}
	return v, nil
}

// legacyLocalRoot is the pre-label reading of a local.toml: ONLY vault_path, the
// `vault` key does not exist to it.
func legacyLocalRoot(t *testing.T, local string) (string, bool) {
	t.Helper()
	var top struct {
		VaultPath string `toml:"vault_path"`
	}
	if _, err := toml.Decode(bindRead(t, local), &top); err != nil {
		t.Fatal(err)
	}
	if top.VaultPath == "" {
		return "", false
	}
	return filepath.Clean(top.VaultPath), true
}

func TestConvertThenRevertRestoresSameRootResolutionOnALegacyResolver(t *testing.T) {
	h := newLabelHost(t)
	// qa is written with a ~/ spelling the registry entry does not use: same root,
	// different text, which is why revert promises resolution and not bytes.
	h.write(t, "qa = \"~/quantum-vault\"\nqc = \""+h.other+"\"\n")
	co := h.checkout(t, "qa", "qa", "vault_path = \""+h.quantum+"\"\n")
	local := filepath.Join(co, ".vibe-palace", "local.toml")
	pre := bindRead(t, h.cfg)

	before := map[string]string{}
	for _, s := range []string{"qa", "qc"} {
		r, err := legacyResolveBinding(t, h.cfg, s)
		if err != nil {
			t.Fatal(err)
		}
		before[s] = r
	}
	coBefore, err := ResolveVaultBinding(co)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ConvertBindings(ConvertBindingsRequest{Checkouts: []string{co}}); err != nil {
		t.Fatal(err)
	}
	// FAIL-CLOSED on a binary older than the floor: a label is not an absolute path.
	if _, err := legacyResolveBinding(t, h.cfg, "qa"); err == nil {
		t.Fatalf("a legacy resolver must refuse a label binding")
	}
	// ...and a legacy resolver keeps the checkout on the right vault: dual-key.
	if r, ok := legacyLocalRoot(t, local); !ok || !sameVaultRoot(r, h.quantum) {
		t.Fatalf("the dual-key local.toml must still name the vault by path for a legacy reader: %q", r)
	}
	if res, err := ResolveVaultBinding(co); err != nil || res.Path != coBefore.Path {
		t.Fatalf("the converted checkout resolves to the same root: %+v, %v", res, err)
	}

	if _, err := RevertLabels(RevertLabelsRequest{Checkouts: []string{co}}); err == nil || !strings.Contains(err.Error(), "--checkouts-complete") {
		t.Fatalf("revert without the completeness attestation must refuse: %v", err)
	}
	rep, err := RevertLabels(RevertLabelsRequest{Checkouts: []string{co}, CheckoutsComplete: true})
	if err != nil || !rep.Changed {
		t.Fatalf("%+v, %v", rep, err)
	}
	for s, want := range before {
		got, err := legacyResolveBinding(t, h.cfg, s)
		if err != nil || !sameVaultRoot(got, want) {
			t.Errorf("%s: legacy resolver gives %q (%v), want the root it had before conversion, %s", s, got, err, want)
		}
	}
	// The restored value is the registry's CURRENT spelling, not the original text.
	if v := h.state(t).Bindings["qa"]; v != h.quantum {
		t.Errorf("qa = %q, want the registry's path %q", v, h.quantum)
	}
	if bindRead(t, h.cfg) == pre {
		t.Errorf("the ~/ spelling is NOT restored byte-for-byte; the promise is same-root resolution")
	}
	if r, ok := legacyLocalRoot(t, local); !ok || !sameVaultRoot(r, h.quantum) {
		t.Errorf("local.toml keeps its vault_path")
	}
	if strings.Contains(bindRead(t, local), "vault =") {
		t.Errorf("the label key is gone:\n%s", bindRead(t, local))
	}
	if v := h.state(t).VaultPathRaw; v != h.global {
		t.Errorf("vault_path (the default mirror) is untouched: %q", v)
	}
	if res, err := ResolveVaultBinding(co); err != nil || res.Path != coBefore.Path {
		t.Errorf("the reverted checkout resolves to the same root: %+v, %v", res, err)
	}
	// Idempotent.
	if rep, err := RevertLabels(RevertLabelsRequest{Checkouts: []string{co}, CheckoutsComplete: true}); err != nil || rep.Changed {
		t.Errorf("a re-run reverts nothing: %+v, %v", rep, err)
	}
}

func TestRevertRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(h *labelHost, t *testing.T) RevertLabelsRequest
		want  string
	}{
		{"a label naming the default entry", func(h *labelHost, t *testing.T) RevertLabelsRequest {
			h.write(t, "qa = \"personal\"\n")
			return RevertLabelsRequest{CheckoutsComplete: true}
		}, "default vault"},
		{"a label not in the registry", func(h *labelHost, t *testing.T) RevertLabelsRequest {
			h.write(t, "qa = \"nope\"\n")
			return RevertLabelsRequest{CheckoutsComplete: true}
		}, "not in the registry"},
		{"a mirror label", func(h *labelHost, t *testing.T) RevertLabelsRequest {
			m := copyManifest(t, h.quantum, rebindVault(t, filepath.Join(h.home, "qmirror")))
			h.write(t, "qa = \"qmirror\"\n", lentry("qmirror", m, h.qid, "mirror"))
			return RevertLabelsRequest{CheckoutsComplete: true}
		}, "mirror"},
		{"the vault is gone", func(h *labelHost, t *testing.T) RevertLabelsRequest {
			h.write(t, "qa = \"quantum\"\n")
			_ = os.RemoveAll(h.quantum)
			return RevertLabelsRequest{CheckoutsComplete: true}
		}, "nothing was written"},
		{"the id changed", func(h *labelHost, t *testing.T) RevertLabelsRequest {
			h.write(t, "qa = \"quantum\"\n")
			copyManifest(t, h.other, h.quantum)
			return RevertLabelsRequest{CheckoutsComplete: true}
		}, "nothing was written"},
		{"vault_path is not the default", func(h *labelHost, t *testing.T) RevertLabelsRequest {
			h.write(t, "qa = \"quantum\"\n")
			rebindWrite(t, h.cfg, strings.Replace(bindRead(t, h.cfg), "vault_path = \""+h.global+"\"", "vault_path = \""+h.other+"\"", 1))
			return RevertLabelsRequest{CheckoutsComplete: true}
		}, "not the default entry"},
		{"a checkout with a label and no vault_path", func(h *labelHost, t *testing.T) RevertLabelsRequest {
			h.write(t, "")
			co := h.checkout(t, "lonely", "qa", "vault = \"quantum\"\n")
			return RevertLabelsRequest{CheckoutsComplete: true, Checkouts: []string{co}}
		}, "no vault_path"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newLabelHost(t)
			req := c.setup(h, t)
			before := bindRead(t, h.cfg)
			rep, err := RevertLabels(req)
			if err == nil || !strings.Contains(err.Error()+reportText(rep), c.want) {
				t.Fatalf("err = %v, report %+v, want %q", err, rep, c.want)
			}
			if bindRead(t, h.cfg) != before {
				t.Errorf("a refused revert changed the config")
			}
		})
	}
}

func TestRevertRollsBackEverythingWhenAnyStepFails(t *testing.T) {
	boom := errors.New("injected failure")
	x := newTxnHost(t)
	if _, err := ConvertBindings(ConvertBindingsRequest{Checkouts: x.checkouts}); err != nil {
		t.Fatal(err)
	}
	// The converted state is the new pre-image.
	for _, f := range x.files {
		x.pre[f] = bindRead(t, f)
	}
	for _, c := range []struct {
		name   string
		inject func()
		wrote  []int
	}{
		{"the first checkout", func() {
			labelsBeforeCheckoutWrite = func(i int) error {
				if i == 0 {
					return boom
				}
				return nil
			}
		}, []int{0}},
		{"the last checkout", func() {
			labelsBeforeCheckoutWrite = func(i int) error {
				if i == 2 {
					return boom
				}
				return nil
			}
		}, []int{0, 1, 2}},
		{"verification", func() { labelsBeforeVerify = func() error { return boom } }, []int{0, 1, 2, 3}},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetLabelSeams(t)
			c.inject()
			_, err := RevertLabels(RevertLabelsRequest{Checkouts: x.checkouts, CheckoutsComplete: true})
			if err == nil || !errors.Is(err, boom) {
				t.Fatalf("err = %v", err)
			}
			x.assertAllPreImage(t)
			var wrote []string
			for _, i := range c.wrote {
				wrote = append(wrote, x.files[i])
			}
			x.assertBaksArePreImages(t, wrote...)
		})
	}
}

// --- the omitted selector (F3) ------------------------------------------------

func TestAnOmittedLocalSelectorFailsClosedAndUnregisterDoesNotSeeIt(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "qa = \""+h.quantum+"\"\n")
	listed := h.checkout(t, "listed", "qa", "vault_path = \""+h.quantum+"\"\n")
	omitted := h.checkout(t, "omitted", "qa", "vault_path = \""+h.quantum+"\"\n")
	if _, err := ConvertBindings(ConvertBindingsRequest{Checkouts: []string{listed, omitted}}); err != nil {
		t.Fatal(err)
	}

	// While a label binding names the entry, unregister refuses.
	if _, err := ApplyRegistryEdit(RegistryEditRequest{RegistryEdit: RegistryEdit{Op: RegOpUnregister, Label: "quantum"}}); err == nil {
		t.Fatalf("unregister must refuse while a label binding names the entry")
	}
	// The operator lists only one checkout and attests completeness (wrongly).
	if _, err := RevertLabels(RevertLabelsRequest{Checkouts: []string{listed}, CheckoutsComplete: true}); err != nil {
		t.Fatal(err)
	}
	// The reverted path binding still names the entry, so unregister still refuses; the
	// operator removes the binding (the project moves, or is rebound elsewhere).
	if _, err := ApplyRegistryEdit(RegistryEditRequest{RegistryEdit: RegistryEdit{Op: RegOpUnregister, Label: "quantum"}}); err == nil {
		t.Fatalf("unregister must refuse while a path binding names the entry")
	}
	h.write(t, "")
	// Unregister lists only the checkout that was reverted: its guard passes, and the
	// OMITTED checkout's local.toml is still not seen (the residual ADR-018 records; the
	// scope report says so). Listing the omitted one instead refuses.
	if _, err := ApplyRegistryEdit(RegistryEditRequest{RegistryEdit: RegistryEdit{Op: RegOpUnregister, Label: "quantum"}, DryRun: true,
		Checkouts: []string{omitted}}); err == nil || !strings.Contains(err.Error(), "vp config revert-labels") {
		t.Fatalf("a listed converted checkout must refuse, got %v", err)
	}
	rep, err := ApplyRegistryEdit(RegistryEditRequest{RegistryEdit: RegistryEdit{Op: RegOpUnregister, Label: "quantum"}, Checkouts: []string{listed}})
	if err != nil {
		t.Fatalf("unregister: %v", err)
	}
	if !strings.Contains(rep.CheckoutScope, "only the listed checkouts") {
		t.Errorf("the scope must say it was partial: %q", rep.CheckoutScope)
	}
	// The omitted checkout FAILS CLOSED: its leftover label no longer resolves, with the
	// sentinel, and never falls back to the default vault.
	res, err := ResolveVaultBinding(omitted)
	if err == nil || !isRejected(err) {
		t.Fatalf("the omitted checkout must refuse, got %+v, %v", res, err)
	}
	if res.Path != "" {
		t.Errorf("it must not resolve anywhere: %+v", res)
	}
	// A legacy reader still resolves it by path, to the right vault.
	if r, ok := legacyLocalRoot(t, filepath.Join(omitted, ".vibe-palace", "local.toml")); !ok || !sameVaultRoot(r, h.quantum) {
		t.Errorf("the dual-key file keeps an older binary on the right vault: %q", r)
	}
	// The listed one resolves by path.
	if res, err := ResolveVaultBinding(listed); err != nil || !sameVaultRoot(res.Path, h.quantum) {
		t.Errorf("the reverted checkout resolves: %+v, %v", res, err)
	}
}

// A [project_vaults] label naming the default entry cannot be reverted to a path: the
// binding already resolves to nothing, and a path would make it resolve to the default.
func TestRevertRefusesALabelNamingTheDefaultAndWritesNothing(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "qa = \"personal\"\n")
	co := h.checkout(t, "qa-co", "qa", "")
	before := bindRead(t, h.cfg)
	if res, err := ResolveVaultBinding(co); !isRejected(err) || res.Path != "" {
		t.Fatalf("precondition: ResolveVaultBinding = %q, %v, want ErrVaultBindingRejected and no path", res.Path, err)
	}
	rep, err := RevertLabels(RevertLabelsRequest{CheckoutsComplete: true, Checkouts: []string{co}})
	if err == nil || !strings.Contains(err.Error()+reportText(rep), "default vault") {
		t.Fatalf("err = %v, report %+v, want a refusal naming the default vault", err, rep)
	}
	if got := bindRead(t, h.cfg); got != before {
		t.Errorf("a refused revert changed the host config:\n%s", got)
	}
	if res, err := ResolveVaultBinding(co); !isRejected(err) || res.Path != "" {
		t.Errorf("after the refusal ResolveVaultBinding = %q, %v, want ErrVaultBindingRejected and no path", res.Path, err)
	}
}

// A tier-1 selector may name the default vault (it is not a binding), so converting a
// checkout whose vault_path is the default writes the dual key and resolves the same root.
func TestConvertOfADefaultVaultCheckoutWritesTheDualKey(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	co := h.checkout(t, "dflt", "qa", "vault_path = \""+h.global+"\"\n")
	pre, err := ResolveVaultBinding(co)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ConvertBindings(ConvertBindingsRequest{Checkouts: []string{co}}); err != nil {
		t.Fatalf("convert: %v", err)
	}
	local := bindRead(t, filepath.Join(co, ".vibe-palace", "local.toml"))
	if !strings.Contains(local, "vault_path") || !strings.Contains(local, "vault = \"personal\"") {
		t.Errorf("local.toml is not dual-key:\n%s", local)
	}
	post, err := ResolveVaultBinding(co)
	if err != nil {
		t.Fatalf("post-convert resolve: %v", err)
	}
	if !sameVaultRoot(pre.Path, post.Path) {
		t.Errorf("root changed: %q -> %q", pre.Path, post.Path)
	}
}
