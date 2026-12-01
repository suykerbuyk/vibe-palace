// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// WhereVersion is the version of the `vp vault where --json` report.
const WhereVersion = 1

// PlacementVerdict is how a project slug was placed.
type PlacementVerdict string

const (
	// PlaceBound: a stored [project_vaults] binding names the vault (authoritative).
	PlaceBound PlacementVerdict = "bound"
	// PlaceHeld: unbound, and exactly one vault holds Projects/<slug>.
	PlaceHeld PlacementVerdict = "held"
	// PlaceNew: unbound and nobody holds it: a new project, placed in the default vault.
	PlaceNew PlacementVerdict = "new"
	// PlaceStartup: unbound, and the snapshot has no discovery (or the host knows one
	// vault): the pre-R4 rule decided.
	PlaceStartup PlacementVerdict = "startup"
	// PlaceRefused: no vault could be named; Reason says why.
	PlaceRefused PlacementVerdict = "refused"
)

// PlacementVault is one vault as discovery saw it, for ONE slug.
type PlacementVault struct {
	Label     string `json:"label,omitempty"`
	Path      string `json:"path"`
	Role      string `json:"role,omitempty"`
	Startup   bool   `json:"startup_root,omitempty"`
	Available bool   `json:"available"`
	// Why is the cause when the vault is unavailable or its inventory unknown.
	Why string `json:"why,omitempty"`
	// Holds: Projects/<slug> exists with no departure record. Departed: a departure
	// record names the slug in this vault.
	Holds    bool `json:"holds"`
	Departed bool `json:"departed,omitempty"`
}

// PlacementBinding is the stored binding for the slug, when there is one.
type PlacementBinding struct {
	Target string `json:"target,omitempty"`
	Broken bool   `json:"broken,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Placement is the answer routing gives for one slug. RouteSlug returns its Root and
// Err; `vp vault where` prints all of it, so the two can never disagree.
type Placement struct {
	Version int              `json:"version"`
	Slug    string           `json:"slug"`
	Verdict PlacementVerdict `json:"verdict"`
	// Root and Label name the vault the slug routes to; empty for a refusal.
	Root  string `json:"root,omitempty"`
	Label string `json:"label,omitempty"`
	// Reason is why, in a sentence; for a refusal it is the refusal and its remedy.
	Reason  string            `json:"reason"`
	Binding *PlacementBinding `json:"binding,omitempty"`
	// Vaults is every vault discovery knows (empty when the snapshot has no discovery).
	Vaults []PlacementVault `json:"vaults,omitempty"`
	// Refusal is the kind of a refusal ("ambiguous-slug", ...); empty otherwise.
	Refusal string `json:"refusal,omitempty"`
	// Err is the typed routing error RouteSlug returns; nil unless the slug is refused.
	Err error `json:"-"`
}

var refusalNames = map[CrossVaultRouteKind]string{
	RouteBrokenOrUnbuilt: "broken-or-unbuilt", RouteTwoRoots: "two-roots", RouteAmbiguousSlug: "ambiguous-slug",
	RouteMirrorOnly: "mirror-only", RouteVaultUnavailable: "vault-unavailable", RouteUnregisteredHolder: "unregistered-holder",
}

// PlaceProject is THE routing decision for one slug: the stored binding when there is
// one (ClassifyProjectVault), else placeUnbound. RouteSlug is a thin wrapper over it, and
// `vp vault where` reports it, so there is exactly one implementation.
func PlaceProject(slug, startupRoot string, snap ProjectVaultSnapshot) Placement {
	p := Placement{Version: WhereVersion, Slug: slug}
	verdict, info, _ := ClassifyProjectVault(slug, startupRoot, snap)
	switch verdict {
	case VaultBoundHere:
		p.Verdict, p.Root = PlaceBound, startupRoot
		p.Reason = "a stored [project_vaults] binding names this vault (a stored binding is authoritative)"
	case VaultBoundElsewhere:
		p.Verdict, p.Root = PlaceBound, info
		p.Reason = "a stored [project_vaults] binding names this vault (a stored binding is authoritative)"
	case VaultUnbound:
		root, how, err := placeUnbound(slug, startupRoot, snap)
		if err != nil {
			p.fail(err)
			break
		}
		p.Root = root
		switch how {
		case howHeld:
			p.Verdict, p.Reason = PlaceHeld, "not bound on this host; exactly one vault holds Projects/"+slug
		case howNew:
			p.Verdict, p.Reason = PlaceNew, "not bound on this host and no vault holds it: a new project goes to the default vault"
		case howOneVault:
			p.Verdict, p.Reason = PlaceStartup, "not bound on this host; this host knows one vault"
		default:
			p.Verdict, p.Reason = PlaceStartup, "not bound on this host; the snapshot carries no discovery, so the startup rule applies"
		}
	default: // VaultBindingBroken, VaultVerdictInvalid (unbuilt snapshot)
		if verdict == VaultVerdictInvalid && snap.buildErr != nil {
			info = snap.buildErr.Error()
		}
		p.fail(&CrossVaultRouteError{Kind: RouteBrokenOrUnbuilt, Slug: slug, Verdict: verdict, Info: info})
	}
	if e, ok := snap.entries[slug]; ok {
		p.Binding = &PlacementBinding{Target: e.root, Broken: e.broken, Reason: e.reason}
	}
	for _, v := range snap.disc.vaults {
		_, dep := v.Departed[slug]
		pv := PlacementVault{Label: v.Label, Path: v.Root, Role: string(v.Role), Startup: v.Startup,
			Available: v.Available && v.InventoryKnown, Holds: v.holds(slug), Departed: dep}
		if !pv.Available {
			pv.Why = v.Why
		}
		p.Vaults = append(p.Vaults, pv)
		if p.Root != "" && p.Label == "" && sameVaultRoot(v.Root, p.Root) {
			p.Label = v.Label
		}
	}
	return p
}

func (p *Placement) fail(err error) {
	p.Verdict, p.Err, p.Reason = PlaceRefused, err, err.Error()
	if re, ok := err.(*CrossVaultRouteError); ok {
		p.Refusal = refusalNames[re.Kind]
	}
}

// Finding codes of the discovery rows (R4b). They are reported by `vp check`; none of
// them changes where anything routes.
const (
	FindingSlugInTwoVaults     = "slug-in-two-vaults"
	FindingBindingDataDisagree = "binding-data-disagreement"
	FindingMirrorOnlySlug      = "slug-only-in-mirror"
	FindingNewProjectPlacement = "new-project-placement"
)

// DiscoverHostFindings builds the routing snapshot WITH discovery (no stack, no git in
// the probe, bounded; the same build `vp mcp serve` does) and reports what it shows:
// a slug live in more than one vault (regardless of any binding), a binding whose
// target no longer holds the project while another vault does, a slug live only in a
// mirror, and, when cwdSlug is a project with no binding that no vault holds on a host
// with two or more REGISTERED vaults (mirrors included), the vault a new project will be
// placed in. startupRoot is the checkout's resolved vault (the default when it has none).
func DiscoverHostFindings(ctx context.Context, startupRoot, cwdSlug string) ([]RegistryFinding, error) {
	snap, err := BuildProjectVaultSnapshot(ctx, WithDiscovery(startupRoot))
	if err != nil {
		return nil, err
	}
	return discoveryFindings(snap, startupRoot, cwdSlug), nil
}

func discoveryFindings(snap ProjectVaultSnapshot, startupRoot, cwdSlug string) []RegistryFinding {
	var out []RegistryFinding
	add := func(code, subject string, paths []string, format string, a ...any) {
		out = append(out, RegistryFinding{Code: code, Severity: "warn", Subject: subject, Message: fmt.Sprintf(format, a...), Paths: paths})
	}
	if !snap.disc.built {
		return nil
	}
	holders := map[string][]snapVault{} // non-mirror holders, by slug
	mirrors := map[string][]snapVault{}
	for _, v := range snap.disc.vaults {
		for s := range v.Live {
			if v.Role == RoleMirror {
				mirrors[s] = append(mirrors[s], v)
			} else {
				holders[s] = append(holders[s], v)
			}
		}
	}
	names := func(vs []snapVault) ([]string, []string) {
		var n, p []string
		for _, v := range vs {
			n = append(n, v.name())
			p = append(p, v.Root)
		}
		sort.Strings(n)
		sort.Strings(p)
		return n, p
	}
	slugs := make([]string, 0, len(holders))
	for s := range holders {
		slugs = append(slugs, s)
	}
	sort.Strings(slugs)
	for _, s := range slugs {
		hs := holders[s]
		entry, bound := snap.entries[s]
		if len(hs) >= 2 {
			n, p := names(hs)
			switch {
			case bound && !entry.broken:
				add(FindingSlugInTwoVaults, s, p, "project %q is live in %d vaults (%s); it is bound to %s, so routing is unaffected, but the other copy is stray or stale",
					s, len(hs), strings.Join(n, ", "), entry.root)
			case bound:
				add(FindingSlugInTwoVaults, s, p, "project %q is live in %d vaults (%s) and its binding to %s is refused (%s)", s, len(hs), strings.Join(n, ", "), entry.boundTo, entry.reason)
			default:
				add(FindingSlugInTwoVaults, s, p, "project %q is live in %d vaults (%s) and is not bound, so routing refuses it until it is bound with `vp config bind`",
					s, len(hs), strings.Join(n, ", "))
			}
		}
	}
	// A binding whose target is reachable with a known inventory and no live copy, while
	// another vault holds the project.
	bound := make([]string, 0, len(snap.entries))
	for s := range snap.entries {
		bound = append(bound, s)
	}
	sort.Strings(bound)
	for _, s := range bound {
		e := snap.entries[s]
		if e.boundTo == "" || len(holders[s]) == 0 {
			continue // the target never resolved, or no other vault holds the project
		}
		var target *snapVault
		for i := range snap.disc.vaults {
			if sameVaultRoot(snap.disc.vaults[i].Root, e.boundTo) {
				target = &snap.disc.vaults[i]
			}
		}
		if target == nil || !target.Available || !target.InventoryKnown || target.holds(s) {
			continue
		}
		n, p := names(holders[s])
		tail := "the binding wins, so the project's data is where routing does not look"
		if e.broken {
			tail = "the binding is refused (" + e.reason + "), so routing fails closed"
		}
		add(FindingBindingDataDisagree, s, append([]string{e.boundTo}, p...), "the binding for %q targets %s, which holds no live Projects/%s, while %s does; %s",
			s, e.boundTo, s, strings.Join(n, ", "), tail)
	}
	// A slug live only in a mirror: routing refuses it.
	var mslugs []string
	for s := range mirrors {
		if len(holders[s]) == 0 {
			if _, isBound := snap.entries[s]; !isBound {
				mslugs = append(mslugs, s)
			}
		}
	}
	sort.Strings(mslugs)
	for _, s := range mslugs {
		n, p := names(mirrors[s])
		add(FindingMirrorOnlySlug, s, p, "project %q is live only in a mirror (%s), which is never a routing target, so routing refuses it; use the mirror's primary or bind it", s, strings.Join(n, ", "))
	}
	if cwdSlug != "" && snap.disc.registered >= 2 {
		if pl := PlaceProject(cwdSlug, startupRoot, snap); pl.Verdict == PlaceNew {
			add(FindingNewProjectPlacement, cwdSlug, []string{pl.Root}, "project %q is not bound and no vault holds it, so it will be created in the default vault %s; "+
				"this host has %d registered vaults, so if it belongs in another one, bind it first with `vp config bind`", cwdSlug, pl.Root, snap.disc.registered)
		}
	}
	return out
}
