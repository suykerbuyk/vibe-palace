// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/departedpath"
	"github.com/suykerbuyk/vibe-palace/internal/slug"
)

// Routing discovery (ADR-018 Decision 6; task route-through-the-registry, R4a).
//
// Discovery is a VERIFIER AND PLACER over the effective registry, never the primary
// resolver: a stored binding stays authoritative (ClassifyProjectVault answers first),
// and discovery only decides what an UNBOUND slug means. It is built ONCE, into the
// startup snapshot, and only when the caller asks (WithDiscovery): the hook/guard
// snapshot (cmd/vp installProjectVaultSnapshot) never enumerates vaults.
//
// It opens no stack, runs no git and reads no config: per vault it does ONE bounded
// inventory pass (a stat and manifest read through probeRegistryIdentity, then
// discoverInventory's two directory listings), and a request reads nothing.

// discoverDeadline bounds each probe and each inventory pass, so a hung mount marks
// its vault unavailable instead of bricking startup. A var so a test can shorten it.
var discoverDeadline = 750 * time.Millisecond

// discoverProbe and discoverInventoryFn are the discovery seams: every filesystem
// read discovery does goes through one of them, so a test can observe or replace it.
// Neither runs git or opens a stack.
var (
	discoverProbe       = probeRegistryIdentity
	discoverInventoryFn = discoverInventory
)

// snapVault is one vault of the effective registry as discovery saw it at startup.
type snapVault struct {
	Label, Root, ID string
	Role            RegistryRole
	// Startup marks the process's own startup root when it is NOT a registry entry
	// (an unregistered tier-1 vault_path). It counts as a HOLDER, and is never a
	// placement target for a new project.
	Startup bool
	// Available is false when the path could not be probed (missing, not a vault, did
	// not answer in time); Why says so.
	Available bool
	// InventoryKnown is false when Projects/ or Audits/departures was unreadable, or
	// the vault is unavailable: Live and Departed are then not to be trusted.
	InventoryKnown bool
	Why            string
	Live           map[string]struct{} // Projects/<slug> directories with no departure record
	Departed       map[string]struct{} // slugs with an Audits/departures/<slug>.json
}

// discovery is the startup inventory of every vault the host knows.
type discovery struct {
	vaults []snapVault
	built  bool
	// registered counts the entries of the EFFECTIVE registry (primaries and mirrors;
	// not the unregistered startup root). The new-project warning counts these.
	registered int
}

func (v snapVault) holds(slug string) bool {
	_, ok := v.Live[slug]
	return ok
}

func (v snapVault) name() string {
	if v.Label != "" {
		return fmt.Sprintf("%q (%s)", v.Label, v.Root)
	}
	return v.Root
}

// discoverInventory reads what a vault holds: Projects/ directories with a valid
// slug and no departure record, and the set of departed slugs. Unlike liveProjectSlugs
// it does NOT turn a listing error into an empty answer: an unreadable Projects/ or
// Audits/departures is an error (the inventory is unknown), while a directory that does
// not exist is a known empty one.
func discoverInventory(root string) (live, departed map[string]struct{}, err error) {
	departed = map[string]struct{}{}
	live = map[string]struct{}{}
	dents, derr := os.ReadDir(filepath.Join(root, filepath.FromSlash(departedpath.RecordDir)))
	switch {
	case derr == nil:
		for _, e := range dents {
			if name, ok := strings.CutSuffix(e.Name(), ".json"); ok && name != "" {
				departed[name] = struct{}{}
			}
		}
	case !errors.Is(derr, fs.ErrNotExist):
		return nil, nil, fmt.Errorf("Audits/departures cannot be listed (%v)", derr)
	}
	pents, perr := os.ReadDir(filepath.Join(root, "Projects"))
	switch {
	case perr == nil:
		for _, e := range pents {
			if !e.IsDir() || slug.Validate(e.Name()) != nil {
				continue
			}
			if _, gone := departed[e.Name()]; gone {
				continue
			}
			live[e.Name()] = struct{}{}
		}
	case !errors.Is(perr, fs.ErrNotExist):
		return nil, nil, fmt.Errorf("Projects/ cannot be listed (%v)", perr)
	}
	return live, departed, nil
}

// boundedProbe runs discoverProbe under discoverDeadline: a path that does not answer
// is reported as unreachable with that cause, and the abandoned goroutine finishes on
// its own (its channel is buffered).
func boundedProbe(path string) registryProbe {
	ch := make(chan registryProbe, 1)
	go func() { ch <- discoverProbe(path) }()
	select {
	case p := <-ch:
		return legacyVaultIsAvailable(path, p)
	case <-time.After(discoverDeadline):
		return registryProbe{Reason: fmt.Sprintf("did not answer within %s", discoverDeadline)}
	}
}

// legacyVaultIsAvailable keeps a vault that predates its manifest usable for routing.
// The registry calls a directory with no .vibe-palace/vault.toml unreachable, but the
// resolver has always opened one (a legacy vault, a hermetic test vault), so refusing to
// place a slug because of it would be a regression. It counts as available only when it
// holds a Projects/ directory: an EMPTY directory is indistinguishable from an
// unmounted mount point, which is exactly the offline vault discovery must not guess
// about. It has no id, so it is an unidentified (still counted) holder.
func legacyVaultIsAvailable(path string, p registryProbe) registryProbe {
	if p.Reachable || !strings.HasPrefix(p.Reason, "holds no vault manifest") {
		return p
	}
	if st, err := os.Stat(filepath.Join(path, "Projects")); err == nil && st.IsDir() {
		p.Reachable, p.Reason = true, ""
	}
	return p
}

type inventoryResult struct {
	live, departed map[string]struct{}
	err            error
}

func boundedInventory(root string) inventoryResult {
	ch := make(chan inventoryResult, 1)
	go func() {
		l, d, err := discoverInventoryFn(root)
		ch <- inventoryResult{l, d, err}
	}()
	select {
	case r := <-ch:
		return r
	case <-time.After(discoverDeadline):
		return inventoryResult{err: fmt.Errorf("the inventory did not answer within %s", discoverDeadline)}
	}
}

// buildDiscovery derives the EFFECTIVE registry (ADR-018 Decision 7: explicit
// [vaults], vault_path as the default entry, every bound path) from the host state
// already read, probes each entry through the git-free seam, adds the startup root
// when it is not an entry, and reads each reachable vault's inventory ONCE, in
// parallel. It fails only when ctx does; an unreachable vault is marked unavailable.
func buildDiscovery(ctx context.Context, hs hostState, defaultRoot, startupRoot string) (discovery, error) {
	if err := ctx.Err(); err != nil {
		return discovery{}, err
	}
	reg := deriveRegistry(registryInputsFrom(hs, defaultRoot), boundedProbe, nil)

	vaults := make([]snapVault, 0, len(reg.Vaults)+1)
	for _, rv := range reg.Vaults {
		vaults = append(vaults, snapVault{Label: rv.Label, Root: rv.Path, ID: rv.ID, Role: rv.Role,
			Available: rv.Reachable, Why: rv.ReachableReason})
	}
	if startupRoot != "" {
		known := false
		for _, v := range vaults {
			if sameVaultRoot(v.Root, startupRoot) {
				known = true
				break
			}
		}
		if !known {
			p := boundedProbe(startupRoot)
			vaults = append(vaults, snapVault{Root: startupRoot, ID: p.ID, Startup: true, Available: p.Reachable, Why: p.Reason})
		}
	}

	var wg sync.WaitGroup
	for i := range vaults {
		if !vaults[i].Available {
			continue
		}
		wg.Add(1)
		go func(v *snapVault) {
			defer wg.Done()
			r := boundedInventory(v.Root)
			if r.err != nil {
				v.Why = r.err.Error()
				return
			}
			v.Live, v.Departed, v.InventoryKnown = r.live, r.departed, true
		}(&vaults[i])
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return discovery{}, err
	}
	return discovery{vaults: vaults, built: true, registered: len(reg.Vaults)}, nil
}

// placeStartupOnlyHolder is the E1 branch (operator ruling, 2026-12-01): the single
// holder of an unbound slug is the unregistered tier-1 startup root. That vault is not
// known to the host registry, so routing there would make a vault_path override a
// routing authority; it REFUSES, naming both remedies. (A slug in that root AND in a
// registered primary is the ordinary ambiguous refusal, and the root is never a
// new-project target.)
func placeStartupOnlyHolder(slug string, v snapVault) (string, error) {
	return "", &CrossVaultRouteError{Kind: RouteUnregisteredHolder, Slug: slug, Holders: []string{v.name()}}
}

// placeHow says which arm of placeUnbound decided, so PlaceProject can report why.
type placeHow int

const (
	howRefused     placeHow = iota // a refusal (the error says which)
	howHeld                        // exactly one vault holds the slug
	howNew                         // nobody holds it: the default vault
	howOneVault                    // a one-vault host: the only vault
	howNoDiscovery                 // the snapshot carries no discovery: the pre-R4 rule
)

// placeUnbound decides where an UNBOUND slug goes (ADR-018 Decision 6). It is only
// called for a slug with no stored binding. Order, first match decides:
//
//  1. no discovery in the snapshot: the pre-R4 rule (the default for a session started
//     by a binding, else the startup root).
//  2. (two or more vaults known) any vault whose inventory is unknown (unavailable, or an unreadable listing),
//     MIRRORS included: refuse, because it cannot be ruled out as a holder.
//  3. a vault whose role is ambiguous lists the slug, or more than one non-mirror
//     vault does: refuse, naming every holder.
//  4. exactly one non-mirror holder: route there, unless it is the unregistered
//     startup root (placeStartupOnlyHolder refuses, E1).
//  5. only a mirror holds it: refuse (the default would scaffold a duplicate).
//  6. nobody holds it (a new project): the DEFAULT vault, whatever tier the session
//     started from; the startup root only when the host has no default at all.
func placeUnbound(slug, startupRoot string, snap ProjectVaultSnapshot) (string, placeHow, error) {
	if !snap.disc.built {
		if snap.startupFromBinding && snap.defaultRoot != "" && !sameVaultRoot(snap.defaultRoot, startupRoot) {
			return snap.defaultRoot, howNoDiscovery, nil
		}
		return startupRoot, howNoDiscovery, nil
	}
	if len(snap.disc.vaults) <= 1 {
		// One vault is known to this host: there is nothing to tell apart, so whatever its
		// inventory says (even unreadable), the slug can only go there. Discovery's
		// refusals protect against ANOTHER vault being the holder.
		if snap.defaultRoot != "" {
			return snap.defaultRoot, howOneVault, nil
		}
		return startupRoot, howOneVault, nil
	}
	for _, v := range snap.disc.vaults {
		if !v.Available || !v.InventoryKnown {
			return "", howRefused, &CrossVaultRouteError{Kind: RouteVaultUnavailable, Slug: slug, Holders: []string{v.name()}, Info: v.Why}
		}
	}
	var holders []snapVault
	ambiguousRole := false
	mirrorHolds := false
	for _, v := range snap.disc.vaults {
		if !v.holds(slug) {
			continue
		}
		if v.Role == RoleMirror {
			mirrorHolds = true
			continue
		}
		holders = append(holders, v)
		if v.Role == RoleAmbiguous {
			ambiguousRole = true
		}
	}
	switch {
	case ambiguousRole || len(holders) > 1:
		names := make([]string, 0, len(holders))
		for _, h := range holders {
			names = append(names, h.name())
		}
		sort.Strings(names)
		return "", howRefused, &CrossVaultRouteError{Kind: RouteAmbiguousSlug, Slug: slug, Holders: names}
	case len(holders) == 1:
		if holders[0].Startup {
			root, err := placeStartupOnlyHolder(slug, holders[0])
			return root, howRefused, err
		}
		return holders[0].Root, howHeld, nil
	case mirrorHolds:
		var names []string
		for _, v := range snap.disc.vaults {
			if v.Role == RoleMirror && v.holds(slug) {
				names = append(names, v.name())
			}
		}
		return "", howRefused, &CrossVaultRouteError{Kind: RouteMirrorOnly, Slug: slug, Holders: names}
	}
	if snap.defaultRoot != "" {
		return snap.defaultRoot, howNew, nil
	}
	return startupRoot, howNew, nil
}
