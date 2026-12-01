// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"encoding/json"
	"fmt"
	"strings"
)

// U5b of the mcp-vault-routing-per-project epic: the single routing authority.
// Both the MCP dispatch resolver (cmd/vp SetStackResolver) and the mutating gate
// (internal/mcp gateIfMutating) consult RouteForRequest, so the classify path is
// not forked. It reuses the U2 inputs exactly: the project/to_project M1
// convention and ClassifyProjectVault; from/to/slugs on the vault-lifecycle
// tools are NOT M1 names and stay invisible here (those tools carry no
// project/to_project, so they route to the startup vault and are protected by
// the per-write-site atomicfile.ForMisboundExempt, not by this classifier).

// CrossVaultRouteKind says why a request does not resolve to one servable vault.
type CrossVaultRouteKind int

const (
	// RouteBrokenOrUnbuilt: a slug is bound to a vault whose binding will not
	// resolve, or the routing snapshot is unbuilt. Fail-closed for a WRITE.
	RouteBrokenOrUnbuilt CrossVaultRouteKind = iota
	// RouteTwoRoots: the request names two slugs bound to DIFFERENT vaults (a
	// cross-vault move). One stack cannot serve it; routing to either side is a
	// wrong-vault write, so it is refused. A real two-vault move handler (read
	// source from one stack, write dest into the other, two commits) is deferred
	// work, not lost — this refusal preserves U2's loud failure.
	RouteTwoRoots
	// RouteAmbiguousSlug: an UNBOUND slug is held by more than one vault (or by a vault
	// whose role is ambiguous), so discovery cannot say where it belongs. Bind it.
	RouteAmbiguousSlug
	// RouteMirrorOnly: an unbound slug is held only by a mirror, and a mirror is never a
	// routing target. Routing it to the default would scaffold a duplicate.
	RouteMirrorOnly
	// RouteVaultUnavailable: a vault of the registry (primary or mirror) has an unknown
	// inventory, so it cannot be ruled out as a holder of an unbound slug.
	RouteVaultUnavailable
	// RouteUnregisteredHolder: an unbound slug is held only by the checkout's own tier-1
	// vault_path vault, which is not a registered vault (E1).
	RouteUnregisteredHolder
)

// CrossVaultRouteError is the typed, fail-closed result of RouteForRequest. It
// names the governing slug(s) and, for RouteTwoRoots, BOTH roots, so the gate
// message and the routing tests can distinguish the two-root case from a broken
// binding.
type CrossVaultRouteError struct {
	Kind CrossVaultRouteKind

	// RouteBrokenOrUnbuilt fields:
	Slug    string
	Verdict ProjectVaultVerdict
	Info    string // the broken reason, or empty for an unbuilt snapshot

	// RouteTwoRoots fields:
	SlugA, RootA string
	SlugB, RootB string

	// RouteAmbiguousSlug, RouteMirrorOnly, RouteVaultUnavailable and RouteUnregisteredHolder carry Slug, the vaults
	// concerned in Holders, and (for RouteVaultUnavailable) the cause in Info.
	Holders []string
}

// Unwrap makes the discovery refusals ErrVaultBindingRejected, for the callers of
// RouteSlug (the CLI --project path and the MCP router). The older kinds keep the
// behaviour they had. Hooks do not call RouteSlug: they resolve from cwd alone.
func (e *CrossVaultRouteError) Unwrap() error {
	switch e.Kind {
	case RouteAmbiguousSlug, RouteMirrorOnly, RouteVaultUnavailable, RouteUnregisteredHolder:
		return ErrVaultBindingRejected
	}
	return nil
}

func (e *CrossVaultRouteError) Error() string {
	switch e.Kind {
	case RouteTwoRoots:
		return fmt.Sprintf("refusing a cross-vault move: project %q is bound to vault %s but %q is bound to vault %s on this host; "+
			"a move cannot span two vaults (one stack cannot serve both ends). Move within one vault, or fix the "+
			"[project_vaults] bindings so both sides share a vault", e.SlugA, e.RootA, e.SlugB, e.RootB)
	case RouteAmbiguousSlug:
		cause := ""
		if e.Info != "" {
			cause = " (" + e.Info + ")"
		}
		return fmt.Sprintf("cannot place project %q: it is not bound on this host and more than one vault could hold it: %s%s. "+
			"Refusing to guess; bind it with `vp config bind` (a stored binding is authoritative)", e.Slug, strings.Join(e.Holders, ", "), cause)
	case RouteMirrorOnly:
		return fmt.Sprintf("cannot place project %q: it is not bound on this host and only a mirror holds it: %s. A mirror is never a "+
			"routing or write target and the default vault would start a duplicate; use the mirror's primary, or bind the project with `vp config bind`",
			e.Slug, strings.Join(e.Holders, ", "))
	case RouteUnregisteredHolder:
		return fmt.Sprintf("cannot place project %q: it is not bound on this host and the only vault holding it is %s, this checkout's own vault_path override, "+
			"which is not a registered vault. Refusing to route through an unregistered vault: register it with `vp vault register <path>`, "+
			"or bind the project with `vp config bind`", e.Slug, strings.Join(e.Holders, ", "))
	case RouteVaultUnavailable:
		return fmt.Sprintf("cannot place project %q: it is not bound on this host, and the vault %s has an unknown inventory (%s), "+
			"so it cannot be ruled out as the holder. Refusing rather than start a duplicate in another vault; bring the vault back "+
			"or bind the project with `vp config bind`", e.Slug, strings.Join(e.Holders, ", "), e.Info)
	default: // RouteBrokenOrUnbuilt
		if e.Verdict == VaultBindingBroken {
			return fmt.Sprintf("cannot route project %q: its [project_vaults] binding will not resolve (%s); "+
				"refusing the request (fail-closed). Fix the binding, then reload the MCP server", e.Slug, e.Info)
		}
		cause := ""
		if e.Info != "" {
			cause = " (" + e.Info + ")"
		}
		return fmt.Sprintf("cannot route project %q: this server could not build its [project_vaults] routing "+
			"snapshot at startup%s; refusing the request (fail-closed) rather than answer from the wrong vault. "+
			"Fix the config, then reload the MCP server", e.Slug, cause)
	}
}

// ProjectSlugsFromParams extracts the project and to_project slugs — the M1
// convention — from a tool's params. project_path is a filesystem path, not a
// slug, and is out of scope; from/to/slugs are not M1 names and are ignored.
// Unparseable params (schema-validated upstream) yield no slugs.
func ProjectSlugsFromParams(params json.RawMessage) []string {
	var p struct {
		Project   string `json:"project"`
		ToProject string `json:"to_project"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil
	}
	var out []string
	if p.Project != "" {
		out = append(out, p.Project)
	}
	if p.ToProject != "" {
		out = append(out, p.ToProject)
	}
	return out
}

// RouteForRequest names the ONE vault root that should serve this request, given
// its slugs classified against the startup snapshot.
//
//   - (startupRoot, nil): NO slug (whole-vault tool / vp_config_bind), or every
//     slug classifies VaultBoundHere / VaultUnbound.
//   - (R, nil): every defined slug resolves to one vault R (bound, or the host
//     default for an unbound slug from a tier-2-started session; see RouteSlug).
//   - ("", *CrossVaultRouteError): the request does not resolve to one servable
//     vault — a broken/unbuilt binding (RouteBrokenOrUnbuilt) or two distinct
//     roots (RouteTwoRoots). Every caller returns the error, for a read as well
//     as a write: nothing falls back to the startup vault (ADR-012 Amendment
//     2026-11-28).
//
// 🔴 ORDER IS LOAD-BEARING: a request with NO slug returns (startupRoot, nil)
// BEFORE the snapshot is consulted, so whole-vault tools (vp_vault_sync/commit/
// tidy) and vp_config_bind keep working even under an UNBUILT snapshot (the
// FLAG2 lock). Only AFTER a slug is present is the snapshot classified.
func RouteForRequest(params json.RawMessage, startupRoot string, snap ProjectVaultSnapshot) (string, error) {
	slugs := ProjectSlugsFromParams(params)
	if len(slugs) == 0 {
		return startupRoot, nil // FLAG2: no slug cannot be misrouted; never consult the snapshot
	}

	type resolved struct{ slug, root string }
	var defined []resolved
	for _, slug := range slugs {
		root, err := RouteSlug(slug, startupRoot, snap)
		if err != nil {
			return "", err
		}
		defined = append(defined, resolved{slug, root})
	}

	first := defined[0]
	for _, d := range defined[1:] {
		if !sameVaultRoot(d.root, first.root) {
			return "", &CrossVaultRouteError{Kind: RouteTwoRoots, SlugA: first.slug, RootA: first.root, SlugB: d.slug, RootB: d.root}
		}
	}
	return first.root, nil
}

// RouteSlug names the ONE vault root that serves a single project slug: the
// single implementation behind RouteForRequest, shared by the CLI's explicit
// --project routing so no second resolver exists.
//
//   - A slug bound by [project_vaults] routes to its bound root (BoundHere is the
//     startup root).
//   - An UNBOUND slug is placed by placeUnbound. With discovery in the snapshot
//     (WithDiscovery, ADR-018 Decision 6) it goes to the one vault that holds it, the
//     default when nothing holds it (every startup tier), and is refused when it is
//     ambiguous, mirror-only or could be in a vault whose inventory is unknown. Without
//     discovery it is the pre-R4 rule (ADR-012 Amendment 2026-11-28): the host default
//     when the startup vault came from a tier-2 binding, else the startup root.
//   - A broken binding or an unbuilt snapshot is a *CrossVaultRouteError
//     (RouteBrokenOrUnbuilt); the cause of an unbuilt snapshot rides in Info.
func RouteSlug(slug, startupRoot string, snap ProjectVaultSnapshot) (string, error) {
	verdict, info, _ := ClassifyProjectVault(slug, startupRoot, snap)
	switch verdict {
	case VaultBoundHere:
		return startupRoot, nil
	case VaultUnbound:
		return placeUnbound(slug, startupRoot, snap)
	case VaultBoundElsewhere:
		return info, nil // info = the resolved bound root
	default: // VaultBindingBroken, VaultVerdictInvalid (unbuilt snapshot)
		if verdict == VaultVerdictInvalid && snap.buildErr != nil {
			info = snap.buildErr.Error()
		}
		return "", &CrossVaultRouteError{Kind: RouteBrokenOrUnbuilt, Slug: slug, Verdict: verdict, Info: info}
	}
}
