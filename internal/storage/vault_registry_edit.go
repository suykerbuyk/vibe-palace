// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// The ONE registry splice (task vault-register-and-explicit-registry-writes, R3
// slice 2; ADR-018 Decisions 3, 4 and 7).
//
// Every code path that writes [vaults.<label>] goes through this file: `vp vault
// register / unregister / default`, `--relocate`, and the implicit registration
// that `vp config bind`, `vp vault clone --bind`, `vp vault migrate-to`, the
// split rebind and `vp init --vault-path` do in the SAME config write as their
// binding. There is no second writer.
//
// Three layers, so each can be tested alone:
//
//   - planRegistryEdit decides: what to add, remove, flip or rewrite, or why to
//     refuse. It reads the host state it is given and vault manifests through an
//     injectable facts function, and writes nothing.
//   - spliceRegistryPlan turns a plan into new config TEXT by editing lines. It
//     never re-encodes the file, so comments, order, mode and every unrelated key
//     are byte-preserved.
//   - hostConfigPostcondition proves, on the decoded documents and before any
//     write, that the new text differs from the old in exactly what the plan said.
//
// Writing the bytes is the caller's: the compare-then-replace write of
// BindProjectVaults (casWriteHostConfig). That write is NOT an atomic
// compare-and-set; see its comment for the inherited lost-update window.

// ErrRegistryNotAVault is wrapped by a registration refused because the path (or,
// on a first registration, the host's default vault) is not a usable vault: it
// holds no manifest, is at another data format, or cannot be read. Unlike a shared
// id, a mirror or an identity mismatch, it is not an ambiguity, so a caller whose
// job is something else (`vp init` creating a vault it did not stamp) can report
// "not registered" instead of failing; a bind still refuses on it.
var ErrRegistryNotAVault = errors.New("not a usable vault")

// RegistryOp is one kind of registry edit.
type RegistryOp string

const (
	// RegOpRegister adds an entry for a vault path (or, implicitly, caches a
	// missing id for an entry that exists).
	RegOpRegister RegistryOp = "register"
	// RegOpUnregister removes an entry.
	RegOpUnregister RegistryOp = "unregister"
	// RegOpDefault makes an existing entry the default and points vault_path at it.
	RegOpDefault RegistryOp = "default"
	// RegOpRelocate moves an entry (and the bindings that name its old path) to a
	// new path holding the same vault id.
	RegOpRelocate RegistryOp = "relocate"
)

// RegistryEdit is one requested edit.
type RegistryEdit struct {
	Op RegistryOp
	// Path is the vault path as the operator wrote it (it may start with ~/). It
	// is what is stored. Register and Relocate only.
	Path string
	// CheckPath is the tree whose manifest is read; empty means Path. A clone's
	// bind dry run names its scratch directory here, as BindVaultsRequest.CheckRoot.
	CheckPath string
	// Label names the entry: the new label for Register (empty derives one), the
	// existing label for Unregister, Default and Relocate.
	Label string
	// Default and Mirror are Register's flags.
	Default, Mirror bool
	// Implicit is set by the flows that register as a side effect of binding. It
	// takes no flags, words its refusals for a bind, and suffixes a colliding
	// derived label instead of asking for --label.
	Implicit bool
}

// vaultFacts is what is learned from one vault path.
type vaultFacts struct {
	Reachable bool
	Why       string // why not reachable
	ID, Name  string
	IDErr     string // the manifest carries an id that is not a v4 UUID
}

type factsFunc func(root string) vaultFacts

// readVaultFacts probes a vault directory: a directory holding a readable
// manifest at the data format this binary requires, with its id and name.
func readVaultFacts(root string) vaultFacts {
	st, err := os.Stat(root)
	switch {
	case err != nil:
		return vaultFacts{Why: fmt.Sprintf("cannot be read (%v)", err)}
	case !st.IsDir():
		return vaultFacts{Why: "is not a directory"}
	}
	if mf, err := os.Stat(surface.VaultManifestPath(root)); err != nil || !mf.Mode().IsRegular() {
		return vaultFacts{Why: "holds no vault manifest (.vibe-palace/vault.toml)"}
	}
	format, err := surface.ReadFormat(root)
	if err != nil {
		return vaultFacts{Why: fmt.Sprintf("is not a readable vault (%v)", err)}
	}
	if format != surface.RequiredDataFormat {
		return vaultFacts{Why: fmt.Sprintf("is at data format %d; this binary requires %d", format, surface.RequiredDataFormat)}
	}
	f := vaultFacts{Reachable: true}
	m, err := surface.ReadVaultManifest(root)
	if err != nil {
		return vaultFacts{Why: fmt.Sprintf("its manifest cannot be read (%v)", err)}
	}
	if m.Name != "" && surface.ValidateVaultName(m.Name) == nil {
		f.Name = m.Name
	}
	if m.ID != "" {
		if verr := surface.ValidateVaultID(m.ID); verr != nil {
			f.IDErr = verr.Error()
		} else {
			f.ID = m.ID
		}
	}
	return f
}

// registryPlan is a decided edit.
type registryPlan struct {
	// Noop: nothing to write.
	Noop bool
	// Add are new entries, their paths as written, in the order they are written.
	Add []RegistryConfigEntry
	// Remove are labels to delete.
	Remove []string
	// SetDefault is an existing label to mark default; PrevDefault is the label
	// whose default flag is removed (set whenever the default changes).
	SetDefault, PrevDefault string
	// SetPath and SetID rewrite or fill one field of an existing entry.
	SetPath, SetID map[string]string
	// VaultPath is the top-level vault_path to write; nil leaves it as is.
	VaultPath *string
	// Bindings are [project_vaults] values rewritten (Relocate).
	Bindings map[string]string

	// Report fields.
	Label, ID, Path string
	Mirror, Default bool
	Lines           []string // the change, one line each
	Warnings        []string
	Primary         string // the primary's path, for a mirror
}

// known is one path this host knows, merged from the registry, vault_path and the
// bindings.
type known struct {
	Root, Written string
	Label         string // "" for an unregistered path
	Mirror        bool
	Default       bool // the registry default, or the vault_path vault when nothing is registered
	IsVaultPath   bool
	Slugs         []string // projects bound here
	ID            string
	Facts         vaultFacts
}

// knownPaths is the census: every path this host knows, with the id it holds. The
// id is the cached one when an entry has it, else the one the vault holds now. No
// git runs, no stack opens.
func knownPaths(st hostState, facts factsFunc) []*known {
	var out []*known
	find := func(root string) *known {
		for _, k := range out {
			if sameVaultRoot(k.Root, root) {
				return k
			}
		}
		return nil
	}
	for _, e := range st.Registry {
		root, err := bindingTargetPath(e.Path)
		if err != nil {
			continue
		}
		if find(root) != nil {
			continue
		}
		out = append(out, &known{Root: root, Written: e.Path, Label: e.Label, Mirror: e.Mirror, Default: e.Default, ID: e.ID})
	}
	if st.VaultPathRaw != "" {
		if root, err := bindingTargetPath(st.VaultPathRaw); err == nil {
			if k := find(root); k != nil {
				k.IsVaultPath = true
			} else {
				out = append(out, &known{Root: root, Written: st.VaultPathRaw, IsVaultPath: true, Default: len(st.Registry) == 0})
			}
		}
	}
	slugs := make([]string, 0, len(st.Bindings))
	for s := range st.Bindings {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	for _, s := range slugs {
		root, ok := bindingRoot(st, st.Bindings[s])
		if !ok {
			continue
		}
		k := find(root)
		if k == nil {
			k = &known{Root: root, Written: st.Bindings[s]}
			out = append(out, k)
		}
		k.Slugs = append(k.Slugs, s)
	}
	for _, k := range out {
		if k.ID != "" {
			continue
		}
		k.Facts = facts(k.Root)
		k.ID = k.Facts.ID
	}
	return out
}

func labelTaken(st hostState, label string) bool {
	for _, e := range st.Registry {
		if e.Label == label {
			return true
		}
	}
	return false
}

// deriveEntryLabel is the label a vault would get: its name, else "default" for
// the default vault, else its directory name (R2's derivation, so a vault's label
// does not change when it becomes explicit).
func deriveEntryLabel(name, root string, isDefault bool) string {
	switch {
	case name != "" && surface.ValidateVaultName(name) == nil:
		return name
	case isDefault:
		return "default"
	}
	return surface.DefaultVaultName(root)
}

// planRegistryEdit decides one edit against the host state. It returns a refusal
// as an error whose text is the operator's guide to the next step.
func planRegistryEdit(st hostState, e RegistryEdit, facts factsFunc) (registryPlan, error) {
	if vs := registryInvariantViolations(st.Registry); len(vs) > 0 {
		return registryPlan{}, fmt.Errorf("refusing to edit the vault registry: the [%s] table in %s is already invalid (%s); "+
			"fix it by hand first (the previous bytes are in config.toml.bak after any vp write)", vaultsKey, st.CfgPath, vs[0].Message)
	}
	switch e.Op {
	case RegOpRegister:
		return planRegister(st, e, facts)
	case RegOpUnregister:
		return planUnregister(st, e)
	case RegOpDefault:
		return planDefault(st, e, facts)
	case RegOpRelocate:
		return planRelocate(st, e, facts)
	}
	return registryPlan{}, fmt.Errorf("unknown registry operation %q", e.Op)
}

func entryByLabel(st hostState, label string) (RegistryConfigEntry, bool) {
	for _, e := range st.Registry {
		if e.Label == label {
			return e, true
		}
	}
	return RegistryConfigEntry{}, false
}

func defaultEntry(st hostState) (RegistryConfigEntry, bool) {
	for _, e := range st.Registry {
		if e.Default {
			return e, true
		}
	}
	return RegistryConfigEntry{}, false
}

// registerRefusal builds a refusal worded for the flow that asked.
type registerRefusal struct{ implicit bool }

func (r registerRefusal) errf(path, format string, a ...any) error {
	verb := "register"
	if r.implicit {
		verb = "register (as a side effect of this bind)"
	}
	return fmt.Errorf("refusing to %s %s: %s", verb, path, fmt.Sprintf(format, a...))
}

func planRegister(st hostState, e RegistryEdit, facts factsFunc) (registryPlan, error) {
	ref := registerRefusal{implicit: e.Implicit}
	if e.Implicit && (e.Mirror || e.Default || e.Label != "") {
		return registryPlan{}, errors.New("an implicit registration takes no flags")
	}
	root, err := bindingTargetPath(e.Path)
	if err != nil {
		return registryPlan{}, ref.errf(e.Path, "the path %v", err)
	}
	checkRoot := root
	if e.CheckPath != "" {
		if checkRoot, err = bindingTargetPath(e.CheckPath); err != nil {
			return registryPlan{}, ref.errf(e.Path, "the path to check %v", err)
		}
	}
	f := facts(checkRoot)
	if !f.Reachable {
		return registryPlan{}, fmt.Errorf("%w: %w", ErrRegistryNotAVault, ref.errf(e.Path, "it is not a usable vault: %s", f.Why))
	}
	if f.IDErr != "" {
		return registryPlan{}, ref.errf(e.Path, "%s", f.IDErr)
	}
	census := knownPaths(st, facts)
	var self *known
	for _, k := range census {
		if sameVaultRoot(k.Root, root) {
			self = k
		}
	}

	// A path that is already an entry: verify it, fill a missing cache, or nothing.
	if self != nil && self.Label != "" {
		entry, _ := entryByLabel(st, self.Label)
		switch {
		case e.Label != "" && e.Label != entry.Label:
			return registryPlan{}, ref.errf(e.Path, "it is already registered as %q; renaming an entry is not supported", entry.Label)
		case entry.Mirror && e.Implicit:
			return registryPlan{}, ref.errf(e.Path, "it is registered as the mirror %q: a mirror is never a binding target; bind to its primary instead", entry.Label)
		case !e.Implicit && e.Mirror != entry.Mirror:
			return registryPlan{}, ref.errf(e.Path, "it is already registered as %q and changing whether it is a mirror is not supported; unregister it first", entry.Label)
		case !e.Implicit && e.Default && !entry.Default:
			return registryPlan{}, ref.errf(e.Path, "it is already registered as %q; make it the default with `vp vault default %s`", entry.Label, entry.Label)
		case entry.ID != "" && f.ID != entry.ID:
			found := f.ID
			if found == "" {
				found = "none"
			}
			hint := ""
			if f.ID == "" {
				hint = "; the vault holds NO id, so `vp vault register " + shellQuote(e.Path) + " --adopt-id --dry-run` can write the cached id back"
			}
			return registryPlan{}, ref.errf(e.Path, "the entry %q caches vault id %s but this path now holds id %s (a swapped mount, or the "+
				"vault's id was dropped by an old writer)%s; if the vault moved, use --relocate %s; if you accept this as the vault, unregister %s and register it again",
				entry.Label, entry.ID, found, hint, entry.Label, entry.Label)
		}
		p := registryPlan{Label: entry.Label, ID: f.ID, Path: entry.Path, Mirror: entry.Mirror, Default: entry.Default}
		if entry.ID == "" && f.ID != "" {
			p.SetID = map[string]string{entry.Label: f.ID}
			p.Lines = []string{fmt.Sprintf("~ [vaults.%s] id = %q (cached)", entry.Label, f.ID)}
			return p, nil
		}
		p.Noop = true
		p.Lines = []string{fmt.Sprintf("already registered as %s", entry.Label)}
		return p, nil
	}

	// A new path. Which other known paths hold this vault?
	var holders []*known
	if f.ID != "" {
		for _, k := range census {
			if k != self && k.ID == f.ID {
				holders = append(holders, k)
			}
		}
	}
	if len(holders) > 0 {
		h := holders[0]
		what := h.Written
		switch {
		case h.Label != "":
			what = fmt.Sprintf("%s (registered as %q)", h.Written, h.Label)
		case h.IsVaultPath:
			what = fmt.Sprintf("%s (the host's default vault_path)", h.Written)
		case len(h.Slugs) > 0:
			what = fmt.Sprintf("%s (the vault projects %s are bound to)", h.Written, strings.Join(h.Slugs, ", "))
		}
		switch {
		case e.Implicit:
			return registryPlan{}, ref.errf(e.Path, "it holds the same vault (id %s) as %s, so it is a clone of a vault this host already knows. "+
				"A bind cannot choose which clone is the primary: register it yourself (`vp vault register <path> --mirror` if it is a mirror), then bind to the primary", f.ID, what)
		case !e.Mirror && h.Label == "" && !h.IsVaultPath:
			return registryPlan{}, ref.errf(e.Path, "it holds the same vault (id %s) as %s. One path per id is the primary: bind or "+
				"re-point those projects to the vault you are naming primary first (by hand in [project_vaults]; config.toml.bak keeps the previous bytes), "+
				"or register that path as the primary instead", f.ID, what)
		case !e.Mirror:
			return registryPlan{}, ref.errf(e.Path, "it holds the same vault (id %s) as %s; a second path with an existing id is a mirror: pass --mirror to "+
				"register it as one, or --relocate <label> if the vault moved", f.ID, what)
		}
	}

	p := registryPlan{Label: "", ID: f.ID, Mirror: e.Mirror}
	emptyRegistry := len(st.Registry) == 0
	vpRoot := ""
	if st.VaultPathRaw != "" {
		if vpRoot, err = bindingTargetPath(st.VaultPathRaw); err != nil {
			return registryPlan{}, ref.errf(e.Path, "the host's vault_path %v", err)
		}
	}
	isVaultPathVault := vpRoot != "" && sameVaultRoot(vpRoot, root)

	if e.Mirror {
		switch {
		case f.ID == "":
			return registryPlan{}, ref.errf(e.Path, "a mirror needs a vault id, and this vault has none: nothing proves it is a clone of another vault (back-fill its id first)")
		case e.Default:
			return registryPlan{}, ref.errf(e.Path, "a mirror is never the default")
		case isVaultPathVault:
			return registryPlan{}, ref.errf(e.Path, "it is the host's default vault_path; a mirror is never the default")
		case self != nil && len(self.Slugs) > 0:
			return registryPlan{}, ref.errf(e.Path, "projects %s are bound to it, and a mirror is never a binding target; re-point them to the primary first (by hand in [project_vaults])", strings.Join(self.Slugs, ", "))
		}
		var primary *known
		for _, h := range holders {
			if (h.Label != "" && !h.Mirror) || (h.IsVaultPath && h.Label == "") {
				primary = h
			}
		}
		if primary == nil {
			return registryPlan{}, ref.errf(e.Path, "no registered primary holds id %s; register the primary first, then this path with --mirror", f.ID)
		}
		p.Primary = primary.Written
	}

	// The default. Once [vaults] exists it holds exactly one default entry equal to
	// vault_path (D3), so the first registration also writes that entry.
	makeDefault := e.Default
	var materialized *RegistryConfigEntry
	switch {
	case emptyRegistry && isVaultPathVault:
		makeDefault = true
	case emptyRegistry && vpRoot == "":
		if !makeDefault {
			return registryPlan{}, ref.errf(e.Path, "this host has no vault_path, so no vault is the default; pass --default to make this one the default")
		}
	case emptyRegistry && !makeDefault:
		df := facts(vpRoot)
		if !df.Reachable {
			return registryPlan{}, fmt.Errorf("%w: %w", ErrRegistryNotAVault, ref.errf(e.Path, "the host's default vault %s cannot be registered with it (%s), and the registry must name the default; fix the default vault first",
				st.VaultPathRaw, df.Why))
		}
		if df.IDErr != "" {
			return registryPlan{}, ref.errf(e.Path, "the host's default vault %s: %s", st.VaultPathRaw, df.IDErr)
		}
		materialized = &RegistryConfigEntry{Label: deriveEntryLabel(df.Name, vpRoot, true), Path: st.VaultPathRaw, ID: df.ID, Default: true}
	case emptyRegistry && makeDefault && vpRoot != "":
		p.Warnings = append(p.Warnings, fmt.Sprintf("the previous default vault %s is not registered; it stays reachable as vault_path did, "+
			"but is no longer the default", st.VaultPathRaw))
	}

	// The label.
	label := e.Label
	taken := func(l string) bool { return labelTaken(st, l) || (materialized != nil && materialized.Label == l) }
	switch {
	case label != "":
		if err := slug.Validate(label); err != nil {
			return registryPlan{}, ref.errf(e.Path, "label %q: %v", label, err)
		}
		if taken(label) {
			return registryPlan{}, ref.errf(e.Path, "the label %q is already used by another entry", label)
		}
	case e.Mirror:
		base := ""
		for _, h := range holders {
			if h.Label != "" && !h.Mirror {
				base = h.Label // the primary's label, not another mirror's
			}
		}
		if base == "" && materialized == nil && isVaultPathVault {
			base = deriveEntryLabel(f.Name, root, true)
		}
		if base == "" {
			for _, h := range holders {
				if h.IsVaultPath && h.Label == "" {
					if df := facts(h.Root); df.Reachable {
						base = deriveEntryLabel(df.Name, h.Root, true)
					}
				}
			}
		}
		if base == "" {
			base = deriveEntryLabel(f.Name, root, false)
		}
		label = base + "-mirror"
		if taken(label) {
			return registryPlan{}, ref.errf(e.Path, "the label %q is taken; pass --label", label)
		}
	default:
		label = deriveEntryLabel(f.Name, root, makeDefault)
		if taken(label) {
			if !e.Implicit {
				return registryPlan{}, ref.errf(e.Path, "the label %q is already used by another entry; pass --label", label)
			}
			base := label
			for n := 2; taken(label); n++ {
				label = base + "-" + strconv.Itoa(n)
			}
		}
	}
	if err := slug.Validate(label); err != nil {
		return registryPlan{}, ref.errf(e.Path, "label %q: %v", label, err)
	}

	written := e.Path
	if isVaultPathVault {
		written = st.VaultPathRaw // the entry copies vault_path so the two strings are identical
	}
	entry := RegistryConfigEntry{Label: label, Path: written, ID: f.ID, Default: makeDefault, Mirror: e.Mirror}
	if materialized != nil {
		p.Add = append(p.Add, *materialized)
		p.Lines = append(p.Lines, "+ "+entryLine(*materialized)+" (the host's default vault)")
	}
	p.Add = append(p.Add, entry)
	p.Lines = append(p.Lines, "+ "+entryLine(entry))
	p.Label, p.Path, p.Default = label, written, makeDefault
	if makeDefault && !emptyRegistry {
		if d, ok := defaultEntry(st); ok {
			p.PrevDefault = d.Label
			p.Lines = append(p.Lines, fmt.Sprintf("- [vaults.%s] default", d.Label))
		}
		p.Warnings = append(p.Warnings, "the default vault changes: every project with no binding of its own now resolves here")
	}
	if makeDefault && !isVaultPathVault {
		v := e.Path
		p.VaultPath = &v
		p.Lines = append(p.Lines, "~ vault_path = "+strconv.Quote(v))
	}
	if f.ID == "" {
		p.Warnings = append(p.Warnings, "this vault has no id, so its identity cannot be verified; once it has one, run register again on the same path to cache it")
	}
	return p, nil
}

func entryLine(e RegistryConfigEntry) string {
	s := fmt.Sprintf("[vaults.%s] path = %q", e.Label, e.Path)
	if e.ID != "" {
		s += fmt.Sprintf(" id = %q", e.ID)
	}
	if e.Default {
		s += " default"
	}
	if e.Mirror {
		s += " mirror"
	}
	return s
}

// boundTo lists the projects whose [project_vaults] value names root, by path or by
// the label of a registry entry at root.
func boundTo(st hostState, root string) []string {
	return boundToWhere(st, root, true)
}

// boundToByPath is boundTo over path-valued bindings only. A label follows its entry
// (`--relocate` changes the entry's path), so it needs no rewrite.
func boundToByPath(st hostState, root string) []string {
	return boundToWhere(st, root, false)
}

func boundToWhere(st hostState, root string, labels bool) []string {
	var out []string
	for s, v := range st.Bindings {
		if isBindingLabel(v) && !labels {
			continue
		}
		if r, ok := bindingRoot(st, v); ok && sameVaultRoot(r, root) {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func planUnregister(st hostState, e RegistryEdit) (registryPlan, error) {
	refuse := func(format string, a ...any) (registryPlan, error) {
		return registryPlan{}, fmt.Errorf("refusing to unregister %q: %s", e.Label, fmt.Sprintf(format, a...))
	}
	entry, ok := entryByLabel(st, e.Label)
	if !ok {
		return refuse("no [vaults.%s] entry exists", e.Label)
	}
	if entry.Default {
		return refuse("it is the default vault; make another entry the default first (`vp vault default <label>`)")
	}
	if !entry.Mirror && entry.ID != "" {
		var mirrors []string
		for _, o := range st.Registry {
			if o.Mirror && o.ID == entry.ID {
				mirrors = append(mirrors, o.Label)
			}
		}
		if len(mirrors) > 0 {
			return refuse("it is the primary of the registered mirror(s) %s; unregister those first", strings.Join(mirrors, ", "))
		}
	}
	root, err := bindingTargetPath(entry.Path)
	if err != nil {
		return refuse("its path %v", err)
	}
	if s := boundTo(st, root); len(s) > 0 {
		return refuse("projects %s are bound to %s; re-point or remove those bindings first", strings.Join(s, ", "), entry.Path)
	}
	return registryPlan{Remove: []string{entry.Label}, Label: entry.Label, Path: entry.Path, ID: entry.ID, Mirror: entry.Mirror,
		Lines: []string{"- " + entryLine(entry)}}, nil
}

func planDefault(st hostState, e RegistryEdit, facts factsFunc) (registryPlan, error) {
	refuse := func(format string, a ...any) (registryPlan, error) {
		return registryPlan{}, fmt.Errorf("refusing to make %q the default: %s", e.Label, fmt.Sprintf(format, a...))
	}
	entry, ok := entryByLabel(st, e.Label)
	if !ok {
		return refuse("no [vaults.%s] entry exists", e.Label)
	}
	if entry.Mirror {
		return refuse("it is a mirror, and a mirror is never the default")
	}
	if entry.Default {
		return registryPlan{Noop: true, Label: entry.Label, Path: entry.Path, ID: entry.ID, Default: true,
			Lines: []string{"already the default"}}, nil
	}
	root, err := bindingTargetPath(entry.Path)
	if err != nil {
		return refuse("its path %v", err)
	}
	f := facts(root)
	switch {
	case !f.Reachable:
		return refuse("%s is not a usable vault: %s", entry.Path, f.Why)
	case f.IDErr != "":
		return refuse("%s", f.IDErr)
	case entry.ID != "" && f.ID != entry.ID:
		return refuse("the entry caches vault id %s but %s now holds a different vault; it is not the vault this entry named", entry.ID, entry.Path)
	}
	prev, _ := defaultEntry(st)
	v := entry.Path
	p := registryPlan{SetDefault: entry.Label, PrevDefault: prev.Label, VaultPath: &v, Label: entry.Label, Path: entry.Path, ID: entry.ID, Default: true}
	if entry.ID == "" && f.ID != "" {
		p.SetID = map[string]string{entry.Label: f.ID}
		p.ID = f.ID
	}
	p.Lines = []string{
		fmt.Sprintf("- [vaults.%s] default", prev.Label),
		fmt.Sprintf("+ [vaults.%s] default", entry.Label),
		"~ vault_path = " + strconv.Quote(entry.Path),
	}
	oldBound, newBound := 0, len(boundTo(st, root))
	if pr, err := bindingTargetPath(prev.Path); err == nil {
		oldBound = len(boundTo(st, pr))
	}
	p.Warnings = append(p.Warnings,
		"the default vault changes: every project with no binding of its own now resolves to "+entry.Path+", and the stale-binding and bind checks measure against it",
		fmt.Sprintf("%d project(s) are bound to the old default and %d to the new one", oldBound, newBound))
	return p, nil
}

func planRelocate(st hostState, e RegistryEdit, facts factsFunc) (registryPlan, error) {
	refuse := func(format string, a ...any) (registryPlan, error) {
		return registryPlan{}, fmt.Errorf("refusing to relocate %q to %s: %s", e.Label, e.Path, fmt.Sprintf(format, a...))
	}
	entry, ok := entryByLabel(st, e.Label)
	if !ok {
		return refuse("no [vaults.%s] entry exists", e.Label)
	}
	if entry.Mirror {
		return refuse("it is a mirror; relocate the primary, or unregister the mirror and register the new path --mirror")
	}
	if entry.ID == "" {
		return refuse("the entry caches no vault id, so nothing proves the new path holds the same vault")
	}
	newRoot, err := bindingTargetPath(e.Path)
	if err != nil {
		return refuse("the path %v", err)
	}
	oldRoot, err := bindingTargetPath(entry.Path)
	if err != nil {
		return refuse("the entry's path %v", err)
	}
	if sameVaultRoot(oldRoot, newRoot) {
		return refuse("that is already the entry's path")
	}
	for _, o := range st.Registry {
		if r, err := bindingTargetPath(o.Path); err == nil && sameVaultRoot(r, newRoot) {
			return refuse("it is already registered as %q", o.Label)
		}
	}
	f := facts(newRoot)
	switch {
	case !f.Reachable:
		return refuse("it is not a usable vault: %s", f.Why)
	case f.IDErr != "":
		return refuse("%s", f.IDErr)
	case f.ID != entry.ID:
		found := f.ID
		if found == "" {
			found = "none"
		}
		return refuse("it holds id %s, not the entry's %s", found, entry.ID)
	}
	if of := facts(oldRoot); of.Reachable && of.ID == entry.ID {
		return refuse("the old path %s still holds this vault, so it was copied, not moved: register the new path with --mirror, or remove the old clone first", entry.Path)
	}
	p := registryPlan{SetPath: map[string]string{entry.Label: e.Path}, Label: entry.Label, Path: e.Path, ID: entry.ID, Default: entry.Default,
		Lines: []string{fmt.Sprintf("~ [vaults.%s] path = %q (was %q)", entry.Label, e.Path, entry.Path)}}
	if entry.Default {
		v := e.Path
		p.VaultPath = &v
		p.Lines = append(p.Lines, "~ vault_path = "+strconv.Quote(e.Path))
	}
	for _, s := range boundToByPath(st, oldRoot) {
		if p.Bindings == nil {
			p.Bindings = map[string]string{}
		}
		p.Bindings[s] = e.Path
		p.Lines = append(p.Lines, fmt.Sprintf("~ [project_vaults].%s = %q (was %q)", s, e.Path, st.Bindings[s]))
	}
	p.Warnings = append(p.Warnings, "the vault is the one the entry named (same id) at its new path; the old path no longer holds it")
	return p, nil
}

// implicitRegistration is the registration a bind does as a side effect (ADR-018
// Decision 7). target is the vault path as the bind writes it; checkRoot is the
// tree whose manifest is read (the clone's dry run reads its scratch directory;
// empty means target). It refuses on a mirror, an identity mismatch and a shared id.
func implicitRegistration(st hostState, target, checkRoot string) (registryPlan, error) {
	return planRegistryEdit(st, RegistryEdit{Op: RegOpRegister, Path: target, CheckPath: checkRoot, Implicit: true}, readVaultFacts)
}

// PreflightImplicitRegistration reports the refusal a bind to vault would meet
// from the registry (a mirror, an identity mismatch, a shared id, an unreadable
// default on a first registration), without writing anything. `vp vault migrate-to`
// calls it before its irreversible delete, so a bind that would refuse on the
// registry cannot strand a project deleted-but-unbound.
func PreflightImplicitRegistration(vault string) error {
	bindings, cfgPath, data, err := readProjectVaultsBytes()
	if err != nil || data == nil {
		return nil // an unusable or absent config is the bind's own refusal to report
	}
	st, err := hostStateFromBytes(cfgPath, bindings, data)
	if err != nil {
		return err
	}
	_, err = implicitRegistration(st, vault, "")
	return err
}

// --- applying a plan ---------------------------------------------------------

// entries returns the registry as it must read after the plan.
func (p registryPlan) entries(before []RegistryConfigEntry) []RegistryConfigEntry {
	out := make([]RegistryConfigEntry, 0, len(before)+len(p.Add))
	for _, e := range before {
		if slices.Contains(p.Remove, e.Label) {
			continue
		}
		if v, ok := p.SetPath[e.Label]; ok {
			e.Path = v
		}
		if v, ok := p.SetID[e.Label]; ok {
			e.ID = v
		}
		if e.Label == p.PrevDefault {
			e.Default = false
		}
		if e.Label == p.SetDefault {
			e.Default = true
		}
		out = append(out, e)
	}
	out = append(out, p.Add...)
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// vaultPathAfter is the top-level vault_path as written after the plan.
func (p registryPlan) vaultPathAfter(before string) string {
	if p.VaultPath != nil {
		return *p.VaultPath
	}
	return before
}

// spliceRegistryPlan applies a plan to config text by editing lines. It changes
// nothing the plan does not name.
func spliceRegistryPlan(text string, p registryPlan) (string, error) {
	var err error
	for _, s := range sortedStringMapKeys(p.Bindings) {
		if text, err = setSectionKey(text, projectVaultsKey, s, rebindQuote(p.Bindings[s])); err != nil {
			return "", err
		}
	}
	for _, l := range p.Remove {
		if text, err = removeSection(text, vaultsKey+"."+l); err != nil {
			return "", err
		}
	}
	for _, l := range sortedStringMapKeys(p.SetPath) {
		if text, err = setSectionKey(text, vaultsKey+"."+l, "path", rebindQuote(p.SetPath[l])); err != nil {
			return "", err
		}
	}
	for _, l := range sortedStringMapKeys(p.SetID) {
		if text, err = setSectionKey(text, vaultsKey+"."+l, "id", rebindQuote(p.SetID[l])); err != nil {
			return "", err
		}
	}
	if p.PrevDefault != "" {
		if text, err = removeSectionKey(text, vaultsKey+"."+p.PrevDefault, "default"); err != nil {
			return "", err
		}
	}
	if p.SetDefault != "" {
		if text, err = setSectionKey(text, vaultsKey+"."+p.SetDefault, "default", "true"); err != nil {
			return "", err
		}
	}
	for _, e := range p.Add {
		if text, err = appendRegistryEntry(text, e); err != nil {
			return "", err
		}
	}
	if p.VaultPath != nil {
		if text, err = setTopLevelKey(text, "vault_path", rebindQuote(*p.VaultPath)); err != nil {
			return "", err
		}
	}
	return bumpMinor(text), nil
}

func sortedStringMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sectionRange(text, name string) (SectionRange, bool) {
	for _, sr := range FindSectionRanges(text) {
		if sr.Name == name {
			return sr, true
		}
	}
	return SectionRange{}, false
}

// setSectionKey sets key = literal inside the named section: it replaces the
// existing line, or inserts after the section's last key.
func setSectionKey(text, section, key, literal string) (string, error) {
	sr, ok := sectionRange(text, section)
	if !ok {
		return "", fmt.Errorf("the host config has no [%s] section", section)
	}
	lines := strings.Split(text, "\n")
	insertAt := sr.StartLine + 1
	for i := sr.StartLine + 1; i < sr.EndLine && i < len(lines); i++ {
		k, ok := parseKeyAssignment(trimLeftSpace(lines[i]), false)
		if !ok {
			continue
		}
		insertAt = i + 1
		if k == key {
			lines[i] = key + " = " + literal
			return strings.Join(lines, "\n"), nil
		}
	}
	lines = slices.Insert(lines, insertAt, key+" = "+literal)
	return strings.Join(lines, "\n"), nil
}

// removeSectionKey deletes the key's line from the named section; a missing key
// is already what the caller wants.
func removeSectionKey(text, section, key string) (string, error) {
	sr, ok := sectionRange(text, section)
	if !ok {
		return "", fmt.Errorf("the host config has no [%s] section", section)
	}
	lines := strings.Split(text, "\n")
	for i := sr.StartLine + 1; i < sr.EndLine && i < len(lines); i++ {
		if k, ok := parseKeyAssignment(trimLeftSpace(lines[i]), false); ok && k == key {
			lines = slices.Delete(lines, i, i+1)
			break
		}
	}
	return strings.Join(lines, "\n"), nil
}

// removeSection deletes one [section] header and its lines.
func removeSection(text, section string) (string, error) {
	sr, ok := sectionRange(text, section)
	if !ok {
		return "", fmt.Errorf("the host config has no [%s] section", section)
	}
	lines := strings.Split(text, "\n")
	end := min(sr.EndLine, len(lines))
	lines = slices.Delete(lines, sr.StartLine, end)
	return strings.Join(lines, "\n"), nil
}

// appendRegistryEntry adds a [vaults.<label>] block. It goes BEFORE an active
// [project_vaults] section (keeping that table last, as the template documents),
// with that section's own leading comment kept attached to it; otherwise at the
// end of the file. It refuses a label that already has a header, and a [vaults]
// written without headers (dotted keys or an inline table), where a header cannot
// be added.
func appendRegistryEntry(text string, e RegistryConfigEntry) (string, error) {
	name := vaultsKey + "." + e.Label
	if _, dup := sectionRange(text, name); dup {
		return "", fmt.Errorf("the host config already has a [%s] section", name)
	}
	anyHeader := false
	for _, sr := range FindSectionRanges(text) {
		if sr.Name == vaultsKey || strings.HasPrefix(sr.Name, vaultsKey+".") {
			anyHeader = true
		}
	}
	if !anyHeader {
		var top map[string]any
		if _, err := toml.Decode(text, &top); err == nil {
			if _, defined := top[vaultsKey]; defined {
				return "", fmt.Errorf("[%s] is written without a [%s] header (dotted keys or an inline table); "+
					"a header cannot be added to it — edit it by hand", vaultsKey, vaultsKey)
			}
		}
	}
	block := []string{"[" + name + "]", "path = " + rebindQuote(e.Path)}
	if e.ID != "" {
		block = append(block, "id = "+rebindQuote(e.ID))
	}
	if e.Default {
		block = append(block, "default = true")
	}
	if e.Mirror {
		block = append(block, "mirror = true")
	}
	if sr, ok := sectionRange(text, projectVaultsKey); ok {
		lines := strings.Split(text, "\n")
		at := sr.StartLine
		for at > 0 && strings.HasPrefix(strings.TrimSpace(lines[at-1]), "#") {
			at--
		}
		block = append(block, "")
		lines = slices.Insert(lines, at, block...)
		return strings.Join(lines, "\n"), nil
	}
	out := text
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	if out != "" {
		out += "\n"
	}
	return out + strings.Join(block, "\n") + "\n", nil
}

// setTopLevelKey sets a TOP-LEVEL key: it replaces the existing active line, or
// inserts one before the first table header. It never appends at the end of the
// file, where the key would be swallowed by the last table (iteration 210).
func setTopLevelKey(text, key, literal string) (string, error) {
	lines := strings.Split(text, "\n")
	top := len(lines)
	if rs := FindSectionRanges(text); len(rs) > 1 {
		top = rs[1].StartLine
	}
	last := -1
	for i := 0; i < top && i < len(lines); i++ {
		k, ok := parseKeyAssignment(trimLeftSpace(lines[i]), false)
		if !ok {
			continue
		}
		last = i
		if k == key {
			lines[i] = key + " = " + literal
			return strings.Join(lines, "\n"), nil
		}
	}
	line := key + " = " + literal
	if last >= 0 {
		return strings.Join(slices.Insert(lines, last+1, line), "\n"), nil
	}
	if top == 0 || len(lines) == 0 {
		return line + "\n" + text, nil
	}
	return strings.Join(slices.Insert(lines, 0, line, ""), "\n"), nil
}

// bumpMinor raises [meta].version_minor to CurrentVersionMinor when it is lower.
// A config with no [meta] is left alone: adding one is `vp config upgrade`'s job.
func bumpMinor(text string) string {
	var doc map[string]any
	if _, err := toml.Decode(text, &doc); err != nil {
		return text
	}
	meta, _ := doc["meta"].(map[string]any)
	cur, ok := meta["version_minor"].(int64)
	if !ok || cur >= CurrentVersionMinor {
		return text
	}
	out, err := setSectionKey(text, "meta", "version_minor", strconv.Itoa(CurrentVersionMinor))
	if err != nil {
		return text
	}
	return out
}

// --- the postcondition -------------------------------------------------------

// hostWant is what the new config must say, computed from the plan independently
// of the text splice.
type hostWant struct {
	ProjectVaults map[string]string // slug -> value; "" means the key must be absent
	Registry      []RegistryConfigEntry
	VaultPath     string // the expected top-level vault_path
}

// hostConfigPostcondition refuses, before any write, unless next differs from old
// in exactly the registry, the top-level vault_path, [meta].version_minor and the
// [project_vaults] keys named in want, and the new registry parses, is the one
// wanted and satisfies every invariant. It generalizes projectVaultsPostcondition
// (which a bind with no registry edit still uses).
func hostConfigPostcondition(old, next string, want hostWant) error {
	var a, b map[string]any
	if _, err := toml.Decode(old, &a); err != nil {
		return fmt.Errorf("parse the current config: %w", err)
	}
	if _, err := toml.Decode(next, &b); err != nil {
		return fmt.Errorf("the edit would not parse: %w", err)
	}
	if got, _ := b["vault_path"].(string); got != want.VaultPath {
		return fmt.Errorf("the edit would leave the top-level vault_path as %q, not %q (a key written after a [table] header belongs to that table)", got, want.VaultPath)
	}
	for _, m := range []map[string]any{a, b} {
		delete(m, "vault_path")
		delete(m, vaultsKey)
		if meta, ok := m["meta"].(map[string]any); ok {
			delete(meta, "version_minor")
			if len(meta) == 0 {
				delete(m, "meta")
			}
		}
	}
	ta, _ := a[projectVaultsKey].(map[string]any)
	tb, _ := b[projectVaultsKey].(map[string]any)
	for k, v := range want.ProjectVaults {
		got, present := tb[k]
		switch {
		case v == "" && present:
			return fmt.Errorf("the edit would leave [%s].%s", projectVaultsKey, k)
		case v != "" && got != v:
			return fmt.Errorf("the edit would set [%s].%s to %v, not %q", projectVaultsKey, k, got, v)
		}
		delete(ta, k)
		delete(tb, k)
	}
	if len(ta) == 0 {
		delete(a, projectVaultsKey)
	}
	if len(tb) == 0 {
		delete(b, projectVaultsKey)
	}
	if !reflect.DeepEqual(a, b) {
		return errors.New("the edit would change more than the registry, vault_path and the bindings it names")
	}
	got, _, err := parseVaultRegistry("the new config", []byte(next))
	if err != nil {
		return fmt.Errorf("the new registry would not parse: %w", err)
	}
	if !reflect.DeepEqual(emptyIfNil(got), emptyIfNil(want.Registry)) {
		return fmt.Errorf("the new registry would read %+v, not the intended %+v", got, want.Registry)
	}
	if vs := registryInvariantViolations(got); len(vs) > 0 {
		return fmt.Errorf("the new registry would be invalid: %s", vs[0].Message)
	}
	return nil
}

func emptyIfNil(e []RegistryConfigEntry) []RegistryConfigEntry {
	if e == nil {
		return []RegistryConfigEntry{}
	}
	return e
}

// registryEditText splices a plan into old and proves the result. It is the whole
// pure pipeline: plan in, verified new text out.
func registryEditText(old string, st hostState, p registryPlan) (string, hostWant, error) {
	next, err := spliceRegistryPlan(old, p)
	if err != nil {
		return "", hostWant{}, err
	}
	want := hostWant{
		Registry:  p.entries(st.Registry),
		VaultPath: p.vaultPathAfter(st.VaultPathRaw),
	}
	for k := range p.Bindings {
		if want.ProjectVaults == nil {
			want.ProjectVaults = map[string]string{}
		}
		want.ProjectVaults[k] = p.Bindings[k]
	}
	if err := hostConfigPostcondition(old, next, want); err != nil {
		return "", hostWant{}, err
	}
	return next, want, nil
}
