// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import "fmt"

// The backfill guard (task backfill-refuses-over-a-cached-registry-id).
//
// A registered vault whose vault.toml lost its id is repaired by `vp vault
// register <path> --adopt-id`, which writes the CACHED id back. A plain
// `vp vault id --backfill` or `vp init` would instead mint a NEW id, publish it,
// and leave the host refusing the vault as a different one. This guard refuses
// that mint. It is called from the two places a backfill is decided: the plan
// (planVaultIdentityLocked, which the dry run, the real run and init's converge
// all pass through) and init's preflight (which can stop before any plan when no
// name was given). An adopt is never guarded: it is the remedy.

// backfillGuard is the guard both call sites use. It is a variable only so the
// mutation test can remove it and show what it prevents.
var backfillGuard = refuseBackfillOverRegistryID

// refuseBackfillOverRegistryID returns "" when a backfill of root may mint an id,
// else the refusal text. The caller has already shown the vault holds no id. The
// guard ITSELF performs no vault or git I/O and adds at most one host-config read
// (registryOnlyState); it is pure path comparison after that. It is not moved
// ahead of the callers' own read-only probes.
func refuseBackfillOverRegistryID(root string) string {
	st, err := registryOnlyState()
	if err != nil {
		// Fail closed: a registered id cannot be ruled out.
		return fmt.Sprintf("the host config cannot be read (%v), so an id the registry caches for %s cannot be ruled out: fix the host config and retry", err, root)
	}
	if len(st.Registry) == 0 {
		return ""
	}
	var mirror *RegistryConfigEntry
	for _, e := range registryEntriesAt(st, root) {
		if e.ID == "" {
			continue // registered while the vault had no id: nothing cached
		}
		if e.Mirror {
			if mirror == nil {
				e := e
				mirror = &e
			}
			continue
		}
		return fmt.Sprintf("the host registry entry %q (%s) caches vault id %s, but %s/.vibe-palace/vault.toml carries no id. "+
			"A backfill would mint a NEW id and publish it, and this host would then refuse the vault as a different one. "+
			"Re-adopt the cached id instead: `vp vault register %s --adopt-id --dry-run`. "+
			"(If you accept this as a different vault, unregister the entry first, then back-fill.)",
			e.Label, e.Path, e.ID, root, shellQuote(root))
	}
	if mirror != nil {
		return fmt.Sprintf("the host registry entry %q (%s) is registered as a MIRROR caching vault id %s, and %s/.vibe-palace/vault.toml carries no id. "+
			"A mirror is never a write target, and a backfill would mint a NEW id over the cached one. "+
			"Unregister the mirror (`vp vault unregister %s`) or run the command in its primary vault.",
			mirror.Label, mirror.Path, mirror.ID, root, mirror.Label)
	}
	return ""
}
