// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/departedpath"
	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// The read-side host vault registry (ADR-018 Decisions 3, 4, 6, 7; task
// host-vault-registry-read-side, R2, and R3 slice 1).
//
// The registry is DERIVED IN MEMORY from what the host config already has: the
// global vault_path (the default entry), the distinct values of [project_vaults],
// and, since R3, the explicit [vaults.<label>] entries (vault_registry_config.go),
// which fix a label, a cached id, the default and any mirror. A host with no
// [vaults] table derives exactly what R2 derived. Nothing here is persisted, and
// nothing here writes: no config, no vault file, no .git entry. It opens no stack, builds no embedder,
// runs no `git fetch`, and never reads a remote.
//
// It is an INVENTORY, not a resolver. Routing is still ResolveVaultBinding and
// the startup snapshot (project_vault_seam.go); this file shares their readers
// (readProjectVaults, ResolveGlobalVaultPath, bindingTargetPath, sameVaultRoot)
// and differs in one deliberate way: a binding target that is missing is listed
// as UNREACHABLE, where the resolver refuses it.

// RegistryVersion is the version of the HostRegistry JSON report.
const RegistryVersion = 1

// RegistryRole is how an entry relates to the other paths holding its vault id.
type RegistryRole string

const (
	// RolePrimary: the one path for its id (or, in a group that contains the
	// default entry, the default itself).
	RolePrimary RegistryRole = "primary"
	// RoleMirror: another path holding the id of a primary. Reported only; a
	// mirror is never a routing, write, default or binding target (Decision 4).
	RoleMirror RegistryRole = "mirror"
	// RoleAmbiguous: several paths hold one id, none is the default, and no
	// [vaults] table says which is primary. No primary is chosen (ADR-018 Open
	// question 4: an ambiguous legacy duplicate fails closed).
	RoleAmbiguous RegistryRole = "ambiguous"
	// RoleUnidentified: the vault has no usable id ("id unknown"). It is never
	// grouped with another path.
	RoleUnidentified RegistryRole = "unidentified"
)

// Finding codes. A finding is the single source for both `vp vault list` and the
// `vp check` rows.
const (
	FindingNoDefault        = "no-default"
	FindingBindingInvalid   = "binding-target-invalid"
	FindingUnreachable      = "unreachable-vault"
	FindingDuplicateID      = "duplicate-id"
	FindingMirrorBinding    = "binding-target-is-mirror"
	FindingMirrorDivergence = "mirror-divergence"
	FindingBindingNoProject = "binding-target-has-no-project-directory"
	FindingLabelCollision   = "label-collision"
	FindingManifest         = "manifest-unusable"
	// FindingPathBindings: a host with a registry still binds projects by path (ADR-018
	// Decision 12: a path is deprecated, not removed). Informational.
	FindingPathBindings = "path-valued-bindings"
	// Explicit-registry findings (R3 slice 1). They are reported, never
	// resolved: nothing on a resolution path reads [vaults] yet.
	FindingRegistryInvalid  = InvariantRegistryInvalid // a broken registry invariant
	FindingTwoPrimaries     = InvariantTwoPrimaries    // two non-mirror entries cache one id
	FindingIdentityMismatch = "identity-mismatch"      // a cached id differs from, or is missing in, the manifest
	FindingCachedIDMissing  = "cached-id-missing"      // an entry caches no id and its vault now has one
	FindingDefaultDisagrees = "default-disagrees"      // vault_path is not the default entry's path
)

// Divergence relations between a mirror and its primary.
const (
	DivergenceSame         = "same"
	DivergenceMirrorBehind = "mirror-behind"
	DivergenceMirrorAhead  = "mirror-ahead"
	DivergenceDiverged     = "diverged"
	DivergenceUnknown      = "heads-differ"
)

// RegistryRemote is one remote of a vault clone. URL is ALWAYS redacted. Ahead
// and Behind come from the cached tracking ref and are omitted when it does not
// resolve; they are never the remote's own truth.
type RegistryRemote struct {
	Name         string `json:"name"`
	URL          string `json:"url"`
	Ahead        *int   `json:"ahead,omitempty"`
	Behind       *int   `json:"behind,omitempty"`
	CountsCached bool   `json:"counts_cached"`
}

// RegistryDivergence compares a mirror's clone head with its primary's.
type RegistryDivergence struct {
	Relation    string   `json:"relation"`
	CommonSlugs []string `json:"common_slugs,omitempty"`
	PrimaryHead string   `json:"primary_head,omitempty"`
	MirrorHead  string   `json:"mirror_head,omitempty"`
}

// RegistryVault is one vault known to this host.
type RegistryVault struct {
	Label         string `json:"label"`
	LabelDerived  bool   `json:"label_derived"`
	LabelCollided bool   `json:"label_collided,omitempty"`
	Path          string `json:"path"`
	// ID and Name are omitted for a vault that has none ("id unknown").
	ID      string       `json:"id,omitempty"`
	Name    string       `json:"name,omitempty"`
	Default bool         `json:"default"`
	Role    RegistryRole `json:"role"`
	// Registered is true for an explicit [vaults.<label>] entry (its Label is then
	// the written one, not derived). CachedID is that entry's cached id; Mirror is
	// its written `mirror` flag.
	Registered bool   `json:"registered"`
	CachedID   string `json:"cached_id,omitempty"`
	Mirror     bool   `json:"mirror,omitempty"`
	// MirrorOf is the primary's path, set on a mirror.
	MirrorOf        string `json:"mirror_of,omitempty"`
	Reachable       bool   `json:"reachable"`
	ReachableReason string `json:"reachable_reason,omitempty"`
	// Projects counts Projects/<slug> directories that have no departure
	// record. It is a cheap proxy (directory presence), not proof of content.
	// Nil when the vault is unreachable.
	Projects      *int     `json:"projects,omitempty"`
	BoundProjects []string `json:"bound_projects,omitempty"`
	Head          string   `json:"head,omitempty"`
	Branch        string   `json:"branch,omitempty"`
	// GitNote says why Head and Remotes are empty when git was not asked.
	GitNote    string              `json:"git_note,omitempty"`
	Remotes    []RegistryRemote    `json:"remotes,omitempty"`
	Divergence *RegistryDivergence `json:"divergence,omitempty"`

	projects []string // live slugs, sorted; internal
}

// RegistryFinding is one problem (or advisory) the derivation found.
type RegistryFinding struct {
	Code     string   `json:"code"`
	Severity string   `json:"severity"` // "warn" or "info"
	Subject  string   `json:"subject"`
	Message  string   `json:"message"`
	Paths    []string `json:"paths,omitempty"`
}

// HostRegistry is the effective registry of this host, derived in memory.
type HostRegistry struct {
	Version    int               `json:"version"`
	ConfigPath string            `json:"config_path,omitempty"`
	Vaults     []RegistryVault   `json:"vaults"`
	Findings   []RegistryFinding `json:"findings"`
}

// registryProbe is what is learned about one path. It is the seam between the
// pure derivation and the filesystem and git.
type registryProbe struct {
	Reachable bool
	Reason    string
	ID, Name  string
	// ManifestNote is set when the manifest could not give a usable id.
	ManifestNote string
	Projects     []string
	Head, Branch string
	GitNote      string
	Remotes      []RegistryRemote
}

// registryInputs is the host state the derivation starts from.
type registryInputs struct {
	cfgPath     string
	defaultPath string
	bindings    map[string]string // slug -> target as written (a label is replaced by its entry's path)
	// labelBound is the set of slugs whose binding was written as a label.
	labelBound map[string]bool
	// explicit is the parsed [vaults] table, sorted by label; nil when absent.
	explicit []RegistryConfigEntry
	// vaultPathRaw is the top-level vault_path as written; "" when absent.
	vaultPathRaw string
}

// registryRelate classifies mirrorHead against primaryHead using a repository
// that holds both objects. known is false when no repository could answer
// without fetching.
type registryRelate func(primaryPath, mirrorPath, primaryHead, mirrorHead string) (relation string, known bool)

// DeriveHostRegistry computes this host's effective registry. It reads the host
// config and, per vault, its manifest, Projects/ listing, departure records and
// local git state. It never writes, fetches or opens a stack.
//
// An absent host config is an empty registry with no error. An unreadable
// config is ErrHostConfigUnreadable and a malformed [project_vaults] or [vaults]
// is ErrVaultBindingRejected: a partial inventory of a broken config is never
// returned. A registry that parses but breaks an invariant IS returned, with the
// violation as a finding, so the diagnostic is not locked out by what it reports.
func DeriveHostRegistry() (HostRegistry, error) {
	st, err := readHostState()
	if err != nil {
		return HostRegistry{}, err
	}
	defaultPath := ""
	if p, _, derr := resolveGlobalVaultPathRaw(); derr == nil {
		defaultPath = p
	}
	in := registryInputsFrom(st, defaultPath)
	// git_enabled has ONE reader, RefuseIfGitDisabled (the git-enabled-owner
	// audit). A refusal, or a config that cannot say, means no git is run: the
	// listing still works from the manifest and the Projects/ listing.
	gitOK := GitAvailable() && RefuseIfGitDisabled("", "list the vault registry") == nil
	return deriveRegistry(in, func(path string) registryProbe { return probeRegistryVault(path, gitOK) }, relateRegistryHeads), nil
}

// registryInputsFrom builds the derivation's inputs from one read of the host config
// and the default vault path. It is shared by the diagnostics (DeriveHostRegistry)
// and routing discovery, so both derive the same effective registry.
func registryInputsFrom(st hostState, defaultPath string) registryInputs {
	return registryInputs{cfgPath: st.CfgPath, defaultPath: defaultPath, bindings: pathBindings(st), labelBound: labelBoundSlugs(st), explicit: st.Registry, vaultPathRaw: st.VaultPathRaw}
}

// pathBindings is st.Bindings with every label-valued binding replaced by the path of
// the registry entry it names (ADR-018 Decision 12), so the derivation and discovery
// see one shape. A label that names no entry stays as written and is reported by
// deriveRegistry as an invalid binding.
func pathBindings(st hostState) map[string]string {
	out := make(map[string]string, len(st.Bindings))
	for s, v := range st.Bindings {
		if isBindingLabel(v) {
			if e, ok := entryByLabel(st, v); ok {
				v = e.Path
			}
		}
		out[s] = v
	}
	return out
}

// labelBoundSlugs is the set of slugs whose [project_vaults] value is a label.
func labelBoundSlugs(st hostState) map[string]bool {
	out := map[string]bool{}
	for s, v := range st.Bindings {
		if isBindingLabel(v) {
			out[s] = true
		}
	}
	return out
}

// deriveRegistry is the pure derivation: inputs and a probe in, registry out.
func deriveRegistry(in registryInputs, probe func(path string) registryProbe, relate registryRelate) HostRegistry {
	reg := HostRegistry{Version: RegistryVersion, ConfigPath: in.cfgPath, Vaults: []RegistryVault{}, Findings: []RegistryFinding{}}
	add := func(code, sev, subject string, paths []string, format string, a ...any) {
		reg.Findings = append(reg.Findings, RegistryFinding{Code: code, Severity: sev, Subject: subject,
			Message: fmt.Sprintf(format, a...), Paths: paths})
	}

	var entries []*RegistryVault
	find := func(path string) *RegistryVault {
		for _, e := range entries {
			if sameVaultRoot(e.Path, path) {
				return e
			}
		}
		return nil
	}
	for _, v := range registryInvariantViolations(in.explicit) {
		add(v.Code, "warn", strings.Join(v.Labels, ","), nil, "%s", v.Message)
	}
	// Explicit entries first, with their written label. The default is the
	// explicit default when there is exactly one; with none or several (an
	// invariant violation, reported above) the vault_path vault stays the default,
	// as it is for a host with no [vaults].
	explicitDefaults := 0
	for _, x := range in.explicit {
		if x.Default {
			explicitDefaults++
		}
	}
	defaultPath := in.defaultPath
	for _, x := range in.explicit {
		p, err := bindingTargetPath(x.Path)
		if err != nil {
			continue // parseVaultRegistry refuses this; defensive only
		}
		if e := find(p); e != nil {
			continue // a duplicate root is already reported as an invariant violation
		}
		e := &RegistryVault{Path: p, Label: x.Label, Registered: true, CachedID: x.ID, Mirror: x.Mirror,
			Default: x.Default && !x.Mirror && explicitDefaults == 1}
		entries = append(entries, e)
		if e.Default {
			defaultPath = p
			if in.defaultPath == "" || !sameVaultRoot(in.defaultPath, p) {
				what := "has no global vault_path"
				if in.defaultPath != "" {
					what = "has vault_path " + in.defaultPath
				}
				add(FindingDefaultDisagrees, "warn", "vault_path", []string{p},
					"this host %s, but the default entry %q is %s; they must name the same vault (the registry writer keeps them equal)",
					what, x.Label, p)
			}
		}
	}
	switch {
	case defaultPath != "":
		if e := find(defaultPath); e != nil {
			if explicitDefaults != 1 && !e.Mirror {
				e.Default = true
			}
		} else {
			entries = append(entries, &RegistryVault{Path: defaultPath, Default: true})
		}
	default:
		add(FindingNoDefault, "info", "vault_path", nil,
			"this host has no global vault_path, so there is no default vault (a host that works only from per-checkout overrides has none)")
	}
	// vault_path differing from the explicit default is still a vault the
	// resolver reaches today (tier 3), so it is listed too, not as the default.
	if explicitDefaults == 1 && in.defaultPath != "" && find(in.defaultPath) == nil {
		entries = append(entries, &RegistryVault{Path: in.defaultPath})
	}

	slugs := make([]string, 0, len(in.bindings))
	for s := range in.bindings {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	boundTo := map[string]*RegistryVault{} // slug -> entry
	for _, s := range slugs {
		target, err := bindingTargetPath(in.bindings[s])
		if err != nil {
			add(FindingBindingInvalid, "warn", s, nil, "the [project_vaults] binding for %q (%s) %v", s, in.bindings[s], err)
			continue
		}
		e := find(target)
		if e == nil {
			e = &RegistryVault{Path: target}
			entries = append(entries, e)
		}
		e.BoundProjects = append(e.BoundProjects, s)
		boundTo[s] = e
	}

	if paths := len(in.bindings) - len(in.labelBound); len(in.explicit) > 0 && paths > 0 {
		add(FindingPathBindings, "info", "", nil, "%d of %d [project_vaults] binding(s) are path-valued, which is deprecated now that this host has a "+
			"registry: a label follows its entry through a relocate. The convert-bindings command of vp config lists them (dry run) and converts them behind "+
			"the label floor attestation", paths, len(in.bindings))
	}

	probes := map[*RegistryVault]registryProbe{}
	for _, e := range entries {
		p := probe(e.Path)
		probes[e] = p
		e.Reachable, e.ReachableReason = p.Reachable, p.Reason
		e.ID, e.Name = p.ID, p.Name
		e.Head, e.Branch, e.GitNote, e.Remotes = p.Head, p.Branch, p.GitNote, p.Remotes
		if p.Reachable {
			e.projects = p.Projects
			n := len(p.Projects)
			e.Projects = &n
		} else {
			add(FindingUnreachable, "warn", e.Path, []string{e.Path}, "the vault at %s is unreachable: %s", e.Path, p.Reason)
		}
		if p.ManifestNote != "" {
			add(FindingManifest, "info", e.Path, []string{e.Path}, "the vault at %s has no usable id: %s", e.Path, p.ManifestNote)
		}
		if e.Registered && p.Reachable {
			switch {
			case e.CachedID != "" && e.ID != e.CachedID:
				found := e.ID
				if found == "" {
					found = "none"
				}
				add(FindingIdentityMismatch, "warn", e.Label, []string{e.Path},
					"the entry %q caches vault id %s, but %s now holds id %s (a swapped mount, or an old writer dropped the id)",
					e.Label, e.CachedID, e.Path, found)
			case e.CachedID == "" && e.ID != "":
				add(FindingCachedIDMissing, "info", e.Label, []string{e.Path},
					"the entry %q caches no vault id, and %s now holds id %s; registering the path again would cache it",
					e.Label, e.Path, e.ID)
			}
		}
	}

	assignRoles(entries, add)
	for _, e := range entries {
		if e.Role != RoleMirror {
			continue
		}
		var primary *RegistryVault
		for _, o := range entries {
			if o.Role == RolePrimary && roleID(o) == roleID(e) {
				primary = o
			}
		}
		if primary == nil {
			continue
		}
		e.MirrorOf = primary.Path
		e.Divergence = compareMirror(primary, e, relate)
		if e.Divergence != nil && e.Divergence.Relation != DivergenceSame && len(e.Divergence.CommonSlugs) > 0 {
			add(FindingMirrorDivergence, "warn", e.Path, []string{primary.Path, e.Path},
				"the mirror %s and its primary %s are at different heads (%s) and both hold a Projects directory for: %s",
				e.Path, primary.Path, e.Divergence.Relation, strings.Join(e.Divergence.CommonSlugs, ", "))
		}
	}

	for _, s := range slugs {
		e := boundTo[s]
		if e == nil {
			continue
		}
		if e.Role == RoleMirror {
			add(FindingMirrorBinding, "warn", s, []string{e.Path, e.MirrorOf},
				"the binding for %q targets %s, which is a mirror of %s; a mirror is never a binding target", s, e.Path, e.MirrorOf)
		}
		if e.Reachable && !registryContains(e.projects, s) {
			add(FindingBindingNoProject, "warn", s, []string{e.Path},
				"the binding for %q targets %s, which has no Projects/%s directory (or records the project as departed); "+
					"this checks directory presence only, not the project's content", s, e.Path, s)
		}
	}

	assignLabels(entries, add)
	reg.Vaults = orderRegistry(entries)
	return reg
}

// roleID is the id an entry is grouped by: the id its vault holds now, else, for
// an explicit entry whose vault cannot be read, the id it caches (so an
// unreachable mirror still groups with its primary).
func roleID(e *RegistryVault) string {
	if e.ID != "" {
		return e.ID
	}
	if e.Registered && !e.Reachable {
		return e.CachedID
	}
	return ""
}

// assignRoles groups entries by known id and decides each group's roles.
//
// A group with an explicit (registered, non-mirror) entry takes its primary from
// the registry: that entry is the primary, every other member is a mirror (a
// registered one by its flag, an unregistered one, such as a binding target,
// because the registry already names a primary for its id). Two explicit
// non-mirror entries leave the group ambiguous (a hand-edited registry; reported
// as an invariant violation). A group with no explicit primary is decided as it
// was before R3: the default is the primary, else the group is ambiguous.
func assignRoles(entries []*RegistryVault, add func(code, sev, subject string, paths []string, format string, a ...any)) {
	groups := map[string][]*RegistryVault{}
	var ids []string
	for _, e := range entries {
		id := roleID(e)
		if id == "" {
			e.Role = RoleUnidentified
			continue
		}
		if _, ok := groups[id]; !ok {
			ids = append(ids, id)
		}
		groups[id] = append(groups[id], e)
	}
	sort.Strings(ids)
	for _, id := range ids {
		g := groups[id]
		var explicit []*RegistryVault
		for _, e := range g {
			if e.Registered && !e.Mirror {
				explicit = append(explicit, e)
			}
		}
		switch {
		case len(explicit) == 1:
			for _, e := range g {
				if e == explicit[0] {
					e.Role = RolePrimary
				} else {
					e.Role = RoleMirror
				}
			}
			continue
		case len(explicit) > 1:
			for _, e := range g {
				e.Role = RoleAmbiguous
				if e.Registered && e.Mirror {
					e.Role = RoleMirror
				}
			}
			continue
		}
		if len(g) == 1 {
			if g[0].Registered && g[0].Mirror {
				g[0].Role = RoleMirror // a mirror with no primary; the invariant finding says so
			} else {
				g[0].Role = RolePrimary
			}
			continue
		}
		var def *RegistryVault
		for _, e := range g {
			if e.Default {
				def = e
			}
		}
		if def == nil {
			paths := make([]string, 0, len(g))
			for _, e := range g {
				e.Role = RoleAmbiguous
				if e.Registered && e.Mirror {
					e.Role = RoleMirror
				}
				paths = append(paths, e.Path)
			}
			sort.Strings(paths)
			add(FindingDuplicateID, "warn", id, paths,
				"%d paths hold the vault id %s and none is the default vault: %s. No primary is chosen; it stays ambiguous "+
					"until the operator rules on which clone is canonical", len(g), id, strings.Join(paths, " and "))
			continue
		}
		for _, e := range g {
			if e == def {
				e.Role = RolePrimary
			} else {
				e.Role = RoleMirror
			}
		}
	}
}

// compareMirror compares the clone heads of a primary and a mirror.
func compareMirror(primary, mirror *RegistryVault, relate registryRelate) *RegistryDivergence {
	if primary.Head == "" || mirror.Head == "" {
		return nil
	}
	d := &RegistryDivergence{PrimaryHead: primary.Head, MirrorHead: mirror.Head}
	if primary.Head == mirror.Head {
		d.Relation = DivergenceSame
		return d
	}
	d.Relation = DivergenceUnknown
	if relate != nil {
		if rel, ok := relate(primary.Path, mirror.Path, primary.Head, mirror.Head); ok {
			d.Relation = rel
		}
	}
	for _, s := range mirror.projects {
		if registryContains(primary.projects, s) {
			d.CommonSlugs = append(d.CommonSlugs, s)
		}
	}
	return d
}

// assignLabels gives every entry a host-local label (ADR-018 Decision 7): the
// default's is its name, else "default"; any other's is its name, else the
// directory basename. A second entry deriving the same label is suffixed -2,
// -3 in path order; it is a COLLISION (a finding) only when the entries are
// different vaults, since a mirror carries its primary's name by construction.
func assignLabels(entries []*RegistryVault, add func(code, sev, subject string, paths []string, format string, a ...any)) {
	order := append([]*RegistryVault(nil), entries...)
	sort.SliceStable(order, func(i, j int) bool {
		if order[i].Default != order[j].Default {
			return order[i].Default
		}
		return order[i].Path < order[j].Path
	})
	type seen struct {
		n     int
		ident map[string]bool
		first *RegistryVault
		paths []string
	}
	used := map[string]*seen{}
	var bases []string
	claim := func(base string, e *RegistryVault) *seen {
		s := used[base]
		if s == nil {
			s = &seen{ident: map[string]bool{}}
			used[base] = s
			bases = append(bases, base)
		}
		s.n++
		if e.ID != "" {
			s.ident[e.ID] = true
		} else {
			s.ident["path:"+e.Path] = true
		}
		s.paths = append(s.paths, e.Path)
		return s
	}
	// A registered entry's label is the written one; it claims that label before
	// any derived label is chosen, so a derived label that equals it is suffixed.
	for _, e := range order {
		if e.Registered {
			e.LabelDerived = false
			if s := claim(e.Label, e); s.first == nil {
				s.first = e
			}
		}
	}
	for _, e := range order {
		if e.Registered {
			continue
		}
		base := ""
		switch {
		case e.Name != "" && surface.ValidateVaultName(e.Name) == nil:
			base = e.Name
		case e.Default:
			base = "default"
		default:
			base = surface.DefaultVaultName(e.Path)
		}
		e.LabelDerived = true
		s := claim(base, e)
		if s.n == 1 {
			e.Label = base
			s.first = e
		} else {
			e.Label = base + "-" + strconv.Itoa(s.n)
		}
	}
	for _, base := range bases {
		s := used[base]
		if len(s.ident) < 2 {
			continue
		}
		for _, e := range order {
			if strings.HasPrefix(e.Label, base) && (e.Label == base || strings.HasPrefix(e.Label, base+"-")) && registryContains(s.paths, e.Path) {
				e.LabelCollided = true
			}
		}
		add(FindingLabelCollision, "warn", base, s.paths,
			"%d different vaults derive the label %q (%s); they are suffixed in path order, and a vault name or a registered label would settle it",
			len(s.ident), base, strings.Join(s.paths, ", "))
	}
}

// orderRegistry lists the default first, then the others by label, with each
// mirror directly after its primary.
func orderRegistry(entries []*RegistryVault) []RegistryVault {
	order := append([]*RegistryVault(nil), entries...)
	sort.SliceStable(order, func(i, j int) bool {
		if order[i].Default != order[j].Default {
			return order[i].Default
		}
		return order[i].Label < order[j].Label
	})
	var out []RegistryVault
	for _, e := range order {
		if e.Role == RoleMirror {
			continue
		}
		out = append(out, *e)
		for _, m := range order {
			if m.Role == RoleMirror && m.MirrorOf == e.Path {
				out = append(out, *m)
			}
		}
	}
	for _, e := range order { // a mirror whose primary was not found: never drop it
		if e.Role == RoleMirror && e.MirrorOf == "" {
			out = append(out, *e)
		}
	}
	return out
}

func registryContains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// --- probing -------------------------------------------------------------

// registryNoLazyFetch forbids git to fetch a missing object on its own, for
// EVERY git command the registry runs. It is the lifecycle snapshot's
// mechanism (snapshotNoLazyFetch, lifecycle_git.go), reused, not a second one:
// in a partial or promisor clone an object read can otherwise start a fetch,
// which writes objects (and may write FETCH_HEAD) into the vault.
const registryNoLazyFetch = snapshotNoLazyFetch

// registryGit runs one local git read in dir with lazy fetching forbidden. It is
// the ONLY way this file runs git.
func registryGit(dir string, args ...string) (string, error) {
	return gitCmdEnv(dir, 10*time.Second, []string{registryNoLazyFetch}, args...)
}

// registryGitExit1 reports whether err is git exiting with status 1, the
// "answer is no" exit of merge-base --is-ancestor and config --get-regexp.
func registryGitExit1(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == 1
}

// probeRegistryIdentity is the git-free, listing-free part of probeRegistryVault: one
// stat of the path, one stat and read of its manifest. Routing discovery uses it so
// that its inventory is read exactly once, by discoverInventory (a listing error there
// must stay distinguishable from an empty listing, which liveProjectSlugs is not).
func probeRegistryIdentity(path string) registryProbe {
	var p registryProbe
	st, err := os.Stat(path)
	switch {
	case err != nil:
		p.Reason = fmt.Sprintf("cannot be read (%v)", err)
		return p
	case !st.IsDir():
		p.Reason = "is not a directory"
		return p
	}
	if mf, err := os.Stat(surface.VaultManifestPath(path)); err != nil || !mf.Mode().IsRegular() {
		p.Reason = "holds no vault manifest (.vibe-palace/vault.toml)"
		return p
	}
	p.Reachable = true

	m, merr := surface.ReadVaultManifest(path)
	switch {
	case merr != nil:
		p.ManifestNote = fmt.Sprintf("the manifest cannot be read (%v)", merr)
	case m.ID == "":
	default:
		if verr := surface.ValidateVaultID(m.ID); verr != nil {
			p.ManifestNote = verr.Error()
		} else {
			p.ID = m.ID
		}
	}
	if merr == nil && m.Name != "" && surface.ValidateVaultName(m.Name) == nil {
		p.Name = m.Name
	}
	return p
}

// probeRegistryVault learns what it can about one vault path, locally.
func probeRegistryVault(path string, gitOK bool) registryProbe {
	p := probeRegistryIdentity(path)
	if !p.Reachable {
		return p
	}
	p.Projects = liveProjectSlugs(path)

	if !gitOK {
		p.GitNote = "git is disabled or unavailable on this host"
		return p
	}
	top, err := registryGit(path, "rev-parse", "--show-toplevel")
	if err != nil || !sameVaultRoot(top, path) {
		p.GitNote = "not the top level of its own git repository"
		return p
	}
	if head, err := registryGit(path, "rev-parse", "--verify", "-q", "HEAD^{commit}"); err == nil {
		p.Head = head
	}
	if b, err := registryGit(path, "symbolic-ref", "--short", "-q", "HEAD"); err == nil {
		p.Branch = b
	}
	p.Remotes = registryRemotes(path, p.Head, p.Branch)
	return p
}

// liveProjectSlugs lists Projects/<slug> directories with a valid slug and no
// departure record, sorted. A directory listing and one Lstat per candidate.
func liveProjectSlugs(root string) []string {
	ents, err := os.ReadDir(filepath.Join(root, "Projects"))
	if err != nil {
		return []string{}
	}
	out := []string{}
	for _, e := range ents {
		if !e.IsDir() || slug.Validate(e.Name()) != nil || departedpath.RecordExists(root, e.Name()) {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// registryRemotes reads the vault repo's OWN remotes (--local, one git call) and,
// per remote, the ahead/behind counts against the cached tracking ref.
func registryRemotes(path, head, branch string) []RegistryRemote {
	out, err := registryGit(path, "config", "--local", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		return nil // exit 1 is "no remotes"; any other failure is reported as none
	}
	var rs []RegistryRemote
	for line := range strings.SplitSeq(out, "\n") {
		key, url, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || url == "" {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")
		r := RegistryRemote{Name: name, URL: RedactRemoteURL(strings.TrimSpace(url)), CountsCached: true}
		if head != "" && branch != "" {
			r.Behind, r.Ahead = cachedAheadBehind(path, name, branch)
		}
		rs = append(rs, r)
	}
	return rs
}

// cachedAheadBehind counts commits against the cached tracking ref
// <remote>/<branch>: one local rev-list. Both are nil when the ref does not
// resolve (the remote was never fetched) or the objects are not here.
func cachedAheadBehind(path, remote, branch string) (behind, ahead *int) {
	out, err := registryGit(path, "rev-list", "--left-right", "--count", "refs/remotes/"+remote+"/"+branch+"...HEAD")
	if err != nil {
		return nil, nil
	}
	l, r, ok := strings.Cut(strings.Join(strings.Fields(out), " "), " ")
	if !ok {
		return nil, nil
	}
	b, e1 := strconv.Atoi(l)
	a, e2 := strconv.Atoi(r)
	if e1 != nil || e2 != nil {
		return nil, nil
	}
	return &b, &a
}

// relateRegistryHeads classifies a mirror's head against its primary's using
// whichever clone holds BOTH commits. Two separate clones usually do not share
// objects; then the answer is unknown (known=false), never a fetch.
func relateRegistryHeads(primaryPath, mirrorPath, primaryHead, mirrorHead string) (string, bool) {
	for _, repo := range []string{mirrorPath, primaryPath} {
		if !registryHasCommit(repo, primaryHead) || !registryHasCommit(repo, mirrorHead) {
			continue
		}
		pToM, ok1 := registryIsAncestor(repo, primaryHead, mirrorHead)
		mToP, ok2 := registryIsAncestor(repo, mirrorHead, primaryHead)
		if !ok1 || !ok2 {
			continue
		}
		switch {
		case pToM:
			return DivergenceMirrorAhead, true
		case mToP:
			return DivergenceMirrorBehind, true
		default:
			return DivergenceDiverged, true
		}
	}
	return "", false
}

// registryHasCommit reports whether repo holds the commit, WITHOUT fetching.
func registryHasCommit(repo, sha string) bool {
	_, err := registryGit(repo, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// registryIsAncestor reports whether anc is an ancestor of desc in repo. ok is
// false when git could not answer.
func registryIsAncestor(repo, anc, desc string) (isAnc, ok bool) {
	_, err := registryGit(repo, "merge-base", "--is-ancestor", anc, desc)
	if err == nil {
		return true, true
	}
	if registryGitExit1(err) {
		return false, true
	}
	return false, false
}

// --- redaction -----------------------------------------------------------

// RedactRemoteURL returns a form of a git remote URL that is safe to print: any
// userinfo other than the plain user "git" becomes "***", and a scheme URL's
// query and fragment are dropped. The scp-style form is redacted by redactSCPURL.
//
// It is separate from redactURL on purpose: `vp vault clone` reads
// redactURL(u) != u as "this URL carries credentials", which a query string
// must not trip.
func RedactRemoteURL(u string) string {
	i := strings.Index(u, "://")
	if i < 0 {
		return redactSCPURL(u)
	}
	scheme, rest := u[:i+3], u[i+3:]
	authEnd := len(rest)
	if j := strings.Index(rest, "/"); j >= 0 {
		authEnd = j
	}
	userinfo, hostAndPath := "", rest
	if at := strings.LastIndex(rest[:authEnd], "@"); at >= 0 {
		userinfo, hostAndPath = rest[:at], rest[at+1:]
		if userinfo != "git" {
			userinfo = "***"
		}
		userinfo += "@"
	}
	if k := strings.IndexAny(hostAndPath, "?#"); k >= 0 {
		hostAndPath = hostAndPath[:k]
	}
	return scheme + userinfo + hostAndPath
}

// redactSCPURL redacts the scp-style form [userinfo@]host:path. redactURL reads
// only the plain user@ shape (its "@ before the first colon" test is false for
// user:password@host:path, so it returns that URL, password and all), so this
// looks at the userinfo itself: everything up to the last '@' before the first
// '/', where a userinfo cannot hold a slash. Only the plain user "git" is kept.
func redactSCPURL(u string) string {
	head := u
	if j := strings.Index(u, "/"); j >= 0 {
		head = u[:j]
	}
	at := strings.LastIndex(head, "@")
	if at < 0 || u[:at] == "git" {
		return u
	}
	return "***@" + u[at+1:]
}
