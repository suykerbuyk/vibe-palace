// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"path/filepath"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// Open-time verification of the explicit registry (ADR-018 Decisions 3, 4 and 8;
// task vault-register-and-explicit-registry-writes, R3 slice 3).
//
// Two checks, both fail closed and both wrapping ErrVaultBindingRejected, so `vp
// hook` captures nothing instead of falling back to the global vault (cmd_hook.go)
// and Codex SessionEnd propagates the error:
//
//   - checkRegistryInvariant is the HOST-WIDE rule: the registry is valid (one
//     default, mirrors match a primary, ...) and vault_path is the default entry's
//     path. It runs before ANY resolution tier returns, because tiers 1 and 2
//     return without ever reaching tier 3.
//   - verifyAgainstRegistry is the rule for ONE resolved root: if it is a
//     registered entry, it is not a mirror and the id its vault.toml holds is the
//     id the entry cached (a swapped mount is refused).
//
// A host with no [vaults] table is untouched by both: no file is read.

// hostStateOnce reads the global config once and parses [project_vaults] and
// [vaults] from the same decode, for the resolver, which needs both on every open.
func hostStateOnce() (hostState, error) {
	cfgPath, data, err := readHostConfigBytes()
	if err != nil {
		return hostState{}, err
	}
	st := hostState{CfgPath: cfgPath, Bytes: data}
	if data == nil {
		return st, nil
	}
	top, err := decodeHostTop(cfgPath, data)
	if err != nil {
		return hostState{}, err
	}
	if st.Bindings, err = parseProjectVaultsTop(cfgPath, top); err != nil {
		return hostState{}, err
	}
	if st.Registry, st.VaultPathRaw, err = parseVaultRegistryTop(cfgPath, top); err != nil {
		return hostState{}, err
	}
	return st, nil
}

// registryOnlyState reads just the registry, for the global-only openers, which
// have never parsed [project_vaults] and must not start refusing on it.
func registryOnlyState() (hostState, error) {
	cfgPath, data, err := readHostConfigBytes()
	if err != nil || data == nil {
		return hostState{CfgPath: cfgPath}, err
	}
	reg, vp, err := parseVaultRegistry(cfgPath, data)
	if err != nil {
		return hostState{}, err
	}
	return hostState{CfgPath: cfgPath, Bytes: data, Registry: reg, VaultPathRaw: vp}, nil
}

func registryRejected(st hostState, format string, a ...any) error {
	return fmt.Errorf("%w: [%s] in %s: %s", ErrVaultBindingRejected, vaultsKey, st.CfgPath, fmt.Sprintf(format, a...))
}

// checkRegistryInvariant refuses a registry that is invalid, or whose default
// entry is not the global vault_path (ADR-018 Decision 3: "if both exist and
// disagree, resolution refuses"). It is pure over the already-read state: it reads
// no vault file and runs no git. (A path comparison may resolve a symlink, and only
// when two spellings differ lexically.) With no [vaults] table it returns nil
// without looking at anything.
func checkRegistryInvariant(st hostState) error {
	if len(st.Registry) == 0 {
		return nil
	}
	if vs := registryInvariantViolations(st.Registry); len(vs) > 0 {
		return registryRejected(st, "the registry is invalid: %s. Refusing to resolve any vault through it; fix the table by hand, or delete the "+
			"[%s.*] tables (vault_path stays valid), then confirm with `vp check`", vs[0].Message, vaultsKey)
	}
	def, _ := defaultEntry(st)
	if st.VaultPathRaw == "" {
		return registryRejected(st, "the registry names %q as the default, but the host has no vault_path (it is always written equal to the default). "+
			"Refusing to resolve; `vp vault default %s` rewrites it", def.Label, def.Label)
	}
	vpRoot, err := bindingTargetPath(st.VaultPathRaw)
	if err != nil {
		return registryRejected(st, "vault_path %q %v", st.VaultPathRaw, err)
	}
	defRoot, err := bindingTargetPath(def.Path)
	if err != nil {
		return registryRejected(st, "the default entry %q: path %v", def.Label, err)
	}
	if !sameVaultRoot(vpRoot, defRoot) {
		return registryRejected(st, "vault_path %s is not the default entry %q (%s); they must name the same vault. Refusing to resolve through either: "+
			"`vp vault default %s` rewrites vault_path to the entry, or fix the table by hand", vpRoot, def.Label, defRoot, def.Label)
	}
	return nil
}

// verifyAgainstRegistry checks one resolved vault root against the registry: a
// root that is a registered MIRROR is refused (a mirror is never a routing or write
// target), and a root that is a registered entry whose vault.toml holds a different
// id than the one cached is refused (a swapped mount), as is one whose manifest can
// no longer be read or has lost its id. A root that matches no entry, and an entry
// that cached no id, are not checked: nothing says what they should hold.
//
// The cost is O(entries) path comparisons and, for a matched entry with a cached id,
// ONE small read of .vibe-palace/vault.toml. No git, no stack, no remote.
func verifyAgainstRegistry(st hostState, root string) error {
	if len(st.Registry) == 0 || root == "" {
		return nil
	}
	for _, e := range st.Registry {
		er, err := bindingTargetPath(e.Path)
		if err != nil || !sameVaultRoot(er, root) {
			continue
		}
		if e.Mirror {
			return registryRejected(st, "%s is registered as the mirror %q, and a mirror is never a routing, write, default or binding target. "+
				"A mirror is a second copy of a vault (the same id): vp reads it with `vp vault status` and `vp vault id`, and never writes it. %s",
				root, e.Label, mirrorRemedy(st, e, root))
		}
		return verifyEntryID(st, e, root)
	}
	return nil
}

// verifyEntryID is the identity half of verifyAgainstRegistry: entry e, whose
// path is root, still holds the id it cached. An entry with no id passes.
func verifyEntryID(st hostState, e RegistryConfigEntry, root string) error {
	if e.ID == "" {
		return nil
	}
	m, merr := surface.ReadVaultManifest(root)
	if merr != nil {
		return registryRejected(st, "the entry %q caches vault id %s, but the manifest at %s cannot be read (%v). Refusing to resolve a vault whose identity cannot be checked",
			e.Label, e.ID, root, merr)
	}
	if m.ID == e.ID {
		return nil
	}
	if m.ID == "" {
		return registryRejected(st, "the entry %q caches vault id %s, but %s/.vibe-palace/vault.toml carries no id now (an older vp may have dropped it). "+
			"Refusing to open it. Repair: `vp vault register %s --adopt-id --dry-run` shows the plan to write the cached id back (one published commit, bound to the "+
			"dry run's digest); it needs the vault clean and level with every remote. Adopt BEFORE moving the vault. If no commit in the vault's history has the id, "+
			"or you accept this vault as the one it was, unregister the entry and register the vault again. (By hand: restore the manifest from the vault's git history, "+
			"git log -- .vibe-palace/vault.toml, then git checkout <commit> -- .vibe-palace/vault.toml, confirm `vp vault id` prints the cached id, and commit and publish it)",
			e.Label, e.ID, root, shellQuote(root))
	}
	return registryRejected(st, "the entry %q caches vault id %s, but %s now holds a different vault (id %s): a swapped mount, or the wrong disk. "+
		"Refusing to open it. If the vault moved, use `vp vault register <new path> --relocate %s`; if you accept this as the vault, unregister %s and register it again",
		e.Label, e.ID, root, m.ID, e.Label, e.Label)
}

// mirrorRemedy names the vault to use instead of the mirror at root, and how to
// bring the mirror level, which vp itself will not do.
func mirrorRemedy(st hostState, mirror RegistryConfigEntry, root string) string {
	unregister := "`vp vault unregister " + mirror.Label + "`"
	for _, p := range st.Registry {
		pr, err := bindingTargetPath(p.Path)
		if err != nil || p.Mirror || p.ID != mirror.ID {
			continue
		}
		return fmt.Sprintf("Use its primary %q at %s, or %s. To bring the mirror level, run git yourself: git -C %s pull --ff-only %s",
			p.Label, pr, unregister, shellQuote(root), shellQuote(pr))
	}
	return "Use its primary, or " + unregister
}

// RegisteredMirror reports whether root is a path the registry marks as a
// mirror. An error means the registry cannot say: the caller must not treat that
// as "not a mirror" and write. It is for read commands; a writer calls
// CheckVaultWrite.
func RegisteredMirror(root string) (bool, error) {
	st, err := registryOnlyState()
	if err != nil {
		return false, err
	}
	if err := checkRegistryInvariant(st); err != nil {
		return false, err
	}
	for _, e := range st.Registry {
		if er, err := bindingTargetPath(e.Path); err == nil && e.Mirror && sameVaultRoot(er, root) {
			return true, nil
		}
	}
	return false, nil
}

// CheckVaultWrite refuses a write to the vault a caller NAMED when the host
// registry says it must not be written: the registry is unreadable or invalid,
// or root is a registered mirror or holds another id than its entry caches. A
// path no entry names, such as a rehearsal copy, passes.
func CheckVaultWrite(root string) error {
	st, err := registryOnlyState()
	if err != nil {
		return err
	}
	if err := checkRegistryInvariant(st); err != nil {
		return err
	}
	return verifyAgainstRegistry(st, root)
}

// OpenVaultAtRoot opens the vault whose top-level directory is root, the one a
// caller NAMED. It never walks up, and it consults neither the working directory,
// a project binding nor the default vault, so it cannot open a different vault.
//
// root must hold its own .vibe-palace/vault.toml with a data format; git is not
// required. The registry checks every other opener applies are applied to it: a
// registered mirror, a registered path now holding another vault id, and an
// invalid registry are refused. A path no entry names, such as a rehearsal copy,
// is not checked. The data-format gate is the caller's.
func OpenVaultAtRoot(root string) (*Vault, error) {
	root = filepath.Clean(root)
	format, err := surface.ReadFormat(root)
	if err != nil {
		return nil, fmt.Errorf("%s is not a vault: %w", root, err)
	}
	if format == 0 {
		return nil, fmt.Errorf("%s is not a vault: it has no .vibe-palace/vault.toml naming a data format (name the vault's own top-level directory)", root)
	}
	if err := CheckVaultWrite(root); err != nil {
		return nil, err
	}
	return NewVault(root), nil
}

// OpenVaultGlobalVerified opens the host's default vault (the global config only)
// after the registry checks: the host-wide invariant and the default entry's id.
// It is the opener for everything that WRITES, captures into, or populates a host
// surface from the default vault. The raw OpenVaultGlobal stays for the hook's
// diagnostic log attach and the diagnostics, where refusing would hide the alarm.
func OpenVaultGlobalVerified() (*Vault, error) {
	root, _, err := ResolveGlobalVaultPath()
	if err != nil {
		return nil, err
	}
	return NewVault(root), nil
}
