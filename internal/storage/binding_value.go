// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/slug"
)

// IsBindingLabel reports whether a binding value names a vault by registry label.
func IsBindingLabel(value string) bool { return isBindingLabel(value) }

// isBindingLabel reports whether a binding value names a vault by registry LABEL
// rather than by path (ADR-018 Decision 12). A label is a slug: it has no "/", does
// not start with "~" and is not absolute. Every path value contains "/" or starts
// with "~", and a bare word was refused as "not an absolute path" before labels
// existed, so no value that used to be valid changes meaning.
func isBindingLabel(value string) bool {
	if value == "" || strings.ContainsRune(value, '/') || strings.HasPrefix(value, "~") {
		return false
	}
	return slug.Validate(value) == nil
}

// resolveBindingValueOpt turns a binding value — a [project_vaults] value, a tier-1
// `vault` key or a bind request's target — into the vault root it names and the
// label it was written as ("" for a path), using the registry already read into st.
//
// A path goes through bindingTargetPath exactly as before. A label is looked up in
// [vaults]; every refusal wraps ErrVaultBindingRejected (through registryRejected),
// so `vp hook` and the Codex SessionEnd path capture nothing rather than fall back
// to the global vault:
//   - no such label, or the host has no [vaults] at all;
//   - the entry is a mirror (a mirror is never a binding target);
//   - the entry caches no id (verifyAgainstRegistry skips an entry without one, so a
//     label would otherwise bypass the identity check);
//   - the entry is the default vault (a binding names a DIFFERENT vault).
//
// It touches no file. boundVaultRootSt adds the existence and identity checks.
//
// The default-vault rule is a parameter. A project BINDING must name a different
// vault than the host default (allowDefault false); a checkout's tier-1 `vault` may
// name any registered primary, the default included (allowDefault true), exactly as
// its vault_path could.
func resolveBindingValueOpt(st hostState, name, value string, allowDefault bool) (root, label string, err error) {
	if !isBindingLabel(value) {
		root, err = bindingTargetPath(value)
		if err != nil {
			return "", "", fmt.Errorf("%w: %s binds %q to %s, which %s", ErrVaultBindingRejected, st.CfgPath, name, value, err)
		}
		return root, "", nil
	}
	if len(st.Registry) == 0 {
		return "", "", registryRejected(st, "%q is bound to the label %q, but this host has no [%s] registry. Refusing to resolve a label that names nothing; "+
			"register the vault (`vp vault register <path>`), or write the binding as an absolute path", name, value, vaultsKey)
	}
	entry, ok := entryByLabel(st, value)
	if !ok {
		labels := make([]string, 0, len(st.Registry))
		for _, e := range st.Registry {
			labels = append(labels, e.Label)
		}
		return "", "", registryRejected(st, "%q is bound to the label %q, which is not a registered vault (registered: %s). Refusing to resolve an unknown label",
			name, value, strings.Join(labels, ", "))
	}
	switch {
	case entry.Mirror:
		return "", "", registryRejected(st, "%q is bound to the label %q, a registered mirror, and a mirror is never a routing, write, default or binding target. "+
			"Refusing to resolve it; bind the project to its primary", name, value)
	case entry.ID == "":
		return "", "", registryRejected(st, "%q is bound to the label %q, which caches no vault id, so nothing proves what it names. Refusing to resolve it; "+
			"`vp vault register` the vault again so the entry caches its id", name, value)
	case entry.Default && !allowDefault:
		return "", "", registryRejected(st, "%q is bound to the label %q, the host's default vault; a binding names a DIFFERENT vault. "+
			"Remove the [%s] entry: the default is where an unbound project goes", name, value, projectVaultsKey)
	}
	root, err = bindingTargetPath(entry.Path)
	if err != nil {
		return "", "", registryRejected(st, "the entry %q: path %v", entry.Label, err)
	}
	return root, value, nil
}

// boundVaultRootSt is boundVaultRoot for a binding value that may be a label: it
// resolves the value through the registry in st, then proves the root is an
// existing vault, and for a label also that the vault still holds the id the
// entry cached (verifyAgainstRegistry). A path value behaves exactly as
// boundVaultRoot, which stays the path-only primitive.
func boundVaultRootSt(st hostState, name, value string) (string, error) {
	return boundVaultRootOpt(st, name, value, false)
}

// boundVaultRootOpt is boundVaultRootSt with resolveBindingValueOpt's allowDefault.
func boundVaultRootOpt(st hostState, name, value string, allowDefault bool) (string, error) {
	if !isBindingLabel(value) {
		return boundVaultRoot(st.CfgPath, name, value)
	}
	root, _, err := resolveBindingValueOpt(st, name, value, allowDefault)
	if err != nil {
		return "", err
	}
	root, err = boundVaultRoot(st.CfgPath, name, root)
	if err != nil {
		return "", err
	}
	if err := verifyAgainstRegistry(st, root); err != nil {
		return "", err
	}
	return root, nil
}

// bindingRoot is the pure root of a binding value (a path, or a label looked up in
// the registry regardless of whether the entry is usable as a target) for the
// inventory and the registry writers: "" and false when it cannot be resolved. It
// touches no file and never refuses; a refusing caller uses resolveBindingValueOpt.
func bindingRoot(st hostState, value string) (string, bool) {
	if isBindingLabel(value) {
		e, ok := entryByLabel(st, value)
		if !ok {
			return "", false
		}
		value = e.Path
	}
	root, err := bindingTargetPath(value)
	if err != nil {
		return "", false
	}
	return root, true
}
