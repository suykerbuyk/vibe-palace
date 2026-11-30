// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// The explicit host vault registry, as written in the global config (ADR-018
// Decision 3; task vault-register-and-explicit-registry-writes, R3 slice 1).
//
//	vault_path = "~/vibe-palace-vault"   # the default's mirror, unchanged
//
//	[vaults.personal]
//	path    = "~/vibe-palace-vault"
//	id      = "<uuid v4>"                # cached from vault.toml; absent = "id unknown"
//	default = true                       # exactly one entry
//
//	[vaults.quantum-mirror]
//	path   = "~/code/quantum-vault-gitlab"
//	id     = "<uuid v4>"                 # the same id as its primary
//	mirror = true
//
// This file is the READ side only: it parses the table and states its
// invariants. Nothing here writes, and nothing on a resolution path calls it yet
// (R3 slice 3 does). `default` and `mirror` are per-entry keys, never a new
// top-level key: a top-level key written after a table header is swallowed by
// that table, which is the iteration-210 hazard.

// vaultsKey is the global config's registry table.
const vaultsKey = "vaults"

// RegistryConfigEntry is one [vaults.<label>] entry as written.
type RegistryConfigEntry struct {
	Label string
	// Path is exactly as written (it may start with ~/).
	Path string
	// ID is the cached vault id; "" when the entry has none ("id unknown").
	ID      string
	Default bool
	Mirror  bool
}

// hostState is everything one read of the global config yields: the bytes it was
// parsed from (nil when the config is absent), the [project_vaults] bindings,
// the explicit registry and the raw top-level vault_path.
type hostState struct {
	CfgPath      string
	Bytes        []byte
	Bindings     map[string]string
	Registry     []RegistryConfigEntry // sorted by label
	VaultPathRaw string                // the top-level vault_path as written; "" when absent
}

// readHostState reads the global config once and parses [project_vaults] and
// [vaults] from the same bytes.
//
// Errors are readProjectVaultsBytes' (ErrHostConfigUnreadable; a malformed
// [project_vaults] is ErrVaultBindingRejected) plus ErrVaultBindingRejected for a
// malformed [vaults] table. An absent config is an empty state with no error.
//
// It deliberately does not replace readProjectVaultsBytes: the resolver keeps
// reading only [project_vaults] until the resolver is taught the registry, so a
// malformed [vaults] cannot change what any resolution does in this slice.
func readHostState() (hostState, error) {
	bindings, cfgPath, data, err := readProjectVaultsBytes()
	if err != nil {
		return hostState{}, err
	}
	return hostStateFromBytes(cfgPath, bindings, data)
}

// hostStateFromBytes builds the state from bytes a caller already read (and from
// whose [project_vaults] it already parsed bindings), so a writer's checks, its
// splice and its write all work on the same bytes.
func hostStateFromBytes(cfgPath string, bindings map[string]string, data []byte) (hostState, error) {
	st := hostState{CfgPath: cfgPath, Bytes: data, Bindings: bindings}
	if data == nil {
		return st, nil
	}
	reg, vp, err := parseVaultRegistry(cfgPath, data)
	if err != nil {
		return hostState{}, err
	}
	st.Registry, st.VaultPathRaw = reg, vp
	return st, nil
}

// parseVaultRegistry reads the [vaults] table and the top-level vault_path out of
// a global config's bytes.
//
// STRUCTURE is strict, and every refusal wraps ErrVaultBindingRejected so a hook
// treats it as "capture nothing" rather than falling back to the global vault
// (ADR-018 Decision 8): [vaults] must be a table of tables, each label a valid
// slug, `path` a non-empty absolute-after-~ string, `id` (when present) a v4 UUID,
// `default` and `mirror` (when present) booleans. Unknown keys inside an entry
// are ignored, so a later release can add fields. The table is decoded into a map,
// never a struct, and a top-level key that differs from `vaults` only in case is
// refused (BurntSushi matches struct fields case-insensitively).
//
// INVARIANTS (one default, mirrors match a primary, ...) are NOT checked here;
// see registryInvariantViolations. They are separate so the diagnostics can list a
// hand-edited registry and name what is wrong with it, while a resolver can still
// refuse it.
func parseVaultRegistry(cfgPath string, data []byte) ([]RegistryConfigEntry, string, error) {
	top, err := decodeHostTop(cfgPath, data)
	if err != nil {
		return nil, "", err
	}
	return parseVaultRegistryTop(cfgPath, top)
}

// decodeHostTop decodes the global config's bytes once. Bytes that are not TOML are
// ErrHostConfigUnreadable, for every table read out of the result.
func decodeHostTop(cfgPath string, data []byte) (map[string]any, error) {
	var top map[string]any
	if _, err := toml.Decode(string(data), &top); err != nil {
		return nil, fmt.Errorf("%w: %s: the config does not parse: %v", ErrHostConfigUnreadable, cfgPath, err)
	}
	return top, nil
}

// parseVaultRegistryTop is parseVaultRegistry over an already decoded document.
func parseVaultRegistryTop(cfgPath string, top map[string]any) ([]RegistryConfigEntry, string, error) {
	rejected := func(format string, a ...any) error {
		return fmt.Errorf("%w: [%s] in %s: %s", ErrVaultBindingRejected, vaultsKey, cfgPath, fmt.Sprintf(format, a...))
	}
	for key := range top {
		if key != vaultsKey && strings.EqualFold(key, vaultsKey) {
			return nil, "", rejected("key %q differs from %s only in case", key, vaultsKey)
		}
	}
	vaultPath, _ := top["vault_path"].(string)
	raw, ok := top[vaultsKey]
	if !ok {
		return nil, vaultPath, nil
	}
	table, ok := raw.(map[string]any)
	if !ok {
		return nil, "", rejected("%s = %v is a %T, not a table", vaultsKey, raw, raw)
	}
	out := make([]RegistryConfigEntry, 0, len(table))
	for label, v := range table {
		if err := slug.Validate(label); err != nil {
			return nil, "", rejected("label %q is not a valid label: %v", label, err)
		}
		fields, ok := v.(map[string]any)
		if !ok {
			return nil, "", rejected("%s is a %T, not a table", label, v)
		}
		e := RegistryConfigEntry{Label: label}
		path, ok := fields["path"].(string)
		if !ok || strings.TrimSpace(path) == "" {
			return nil, "", rejected("%s has no path string", label)
		}
		if _, err := bindingTargetPath(path); err != nil {
			return nil, "", rejected("%s: path %q %v", label, path, err)
		}
		e.Path = path
		if iv, present := fields["id"]; present {
			id, ok := iv.(string)
			if !ok {
				return nil, "", rejected("%s: id is a %T, not a string", label, iv)
			}
			if err := surface.ValidateVaultID(id); err != nil {
				return nil, "", rejected("%s: %v", label, err)
			}
			e.ID = id
		}
		for _, k := range []string{"default", "mirror"} {
			bv, present := fields[k]
			if !present {
				continue
			}
			b, ok := bv.(bool)
			if !ok {
				return nil, "", rejected("%s: %s is a %T, not a boolean", label, k, bv)
			}
			if k == "default" {
				e.Default = b
			} else {
				e.Mirror = b
			}
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out, vaultPath, nil
}

// Registry invariant codes.
const (
	// InvariantRegistryInvalid: the registry breaks a rule that makes it
	// unusable (no default, several defaults, a mirror default, a mirror with no
	// matching primary, two entries on one root).
	InvariantRegistryInvalid = "registry-invalid"
	// InvariantTwoPrimaries: two non-mirror entries cache one vault id.
	InvariantTwoPrimaries = "registry-two-primaries"
)

// RegistryViolation is one broken registry invariant.
type RegistryViolation struct {
	Code    string
	Message string
	Labels  []string
}

// registryInvariantViolations checks a parsed registry against ADR-018's rules:
//
//   - exactly one default, and the default is not a mirror;
//   - every mirror caches an id equal to exactly one non-mirror entry's id;
//   - no two non-mirror entries cache one id;
//   - no two entries name one root (compared lexically after ~ expansion, so the
//     check touches no file).
//
// An empty registry has no violations: a host that registers nothing is valid.
func registryInvariantViolations(entries []RegistryConfigEntry) []RegistryViolation {
	if len(entries) == 0 {
		return nil
	}
	var vs []RegistryViolation
	add := func(code string, labels []string, format string, a ...any) {
		vs = append(vs, RegistryViolation{Code: code, Message: fmt.Sprintf(format, a...), Labels: labels})
	}
	var defaults []string
	for _, e := range entries {
		if e.Default {
			defaults = append(defaults, e.Label)
		}
		if e.Default && e.Mirror {
			add(InvariantRegistryInvalid, []string{e.Label}, "the entry %q is both the default and a mirror; a mirror is never the default", e.Label)
		}
	}
	switch {
	case len(defaults) == 0:
		add(InvariantRegistryInvalid, nil, "no [%s] entry is the default; exactly one must be", vaultsKey)
	case len(defaults) > 1:
		add(InvariantRegistryInvalid, defaults, "%d [%s] entries are marked default (%s); exactly one must be", len(defaults), vaultsKey, strings.Join(defaults, ", "))
	}

	primaries := map[string][]string{} // id -> non-mirror labels
	for _, e := range entries {
		if e.ID != "" && !e.Mirror {
			primaries[e.ID] = append(primaries[e.ID], e.Label)
		}
	}
	ids := make([]string, 0, len(primaries))
	for id := range primaries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if ls := primaries[id]; len(ls) > 1 {
			add(InvariantTwoPrimaries, ls, "the entries %s cache the same vault id %s and none is a mirror; one primary per id", strings.Join(ls, ", "), id)
		}
	}
	for _, e := range entries {
		if !e.Mirror {
			continue
		}
		switch {
		case e.ID == "":
			add(InvariantRegistryInvalid, []string{e.Label}, "the mirror %q caches no vault id, so nothing proves which vault it mirrors", e.Label)
		case len(primaries[e.ID]) == 0:
			add(InvariantRegistryInvalid, []string{e.Label}, "the mirror %q caches id %s, which no non-mirror entry caches", e.Label, e.ID)
		}
	}

	seen := map[string]string{} // cleaned root -> first label
	for _, e := range entries {
		p, err := bindingTargetPath(e.Path)
		if err != nil {
			continue // parseVaultRegistry already refused this
		}
		p = filepath.Clean(p)
		if first, dup := seen[p]; dup {
			add(InvariantRegistryInvalid, []string{first, e.Label}, "the entries %q and %q name the same path %s", first, e.Label, p)
			continue
		}
		seen[p] = e.Label
	}
	return vs
}
