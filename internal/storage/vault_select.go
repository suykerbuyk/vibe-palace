// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SelectVaultByLabel decides what a --vault value names (ADR-018 Decision 11).
// byLabel false with no error means it is a PATH, for the caller to treat as
// one: it is not a bare slug, or it is not a registered label and a directory of
// that name is here. byLabel true gives the path of the registered vault.
//
// A bare slug that is both a label and a DIFFERENT directory here is refused, so
// that neither a rehearsal directory nor the registered vault is picked by
// surprise. A label is checked for identity whatever the command does; whether
// it may be written (a mirror may not) is the caller's CheckVaultWrite.
func SelectVaultByLabel(value string) (root string, byLabel bool, err error) {
	if !isBindingLabel(value) {
		return "", false, nil
	}
	st, err := registryOnlyState()
	if err != nil {
		return "", false, fmt.Errorf("cannot say whether %q is a registered label (write ./%s for a directory of that name): %w", value, value, err)
	}
	dir, err := filepath.Abs(value)
	if err != nil {
		return "", false, err
	}
	info, serr := os.Stat(dir)
	if _, lerr := os.Lstat(dir); serr != nil && !os.IsNotExist(lerr) {
		return "", false, fmt.Errorf("%s exists but cannot be followed: %w", dir, serr)
	}
	isDir := serr == nil && info.IsDir()
	e, ok := entryByLabel(st, value)
	if !ok {
		if isDir {
			return "", false, nil
		}
		if len(st.Registry) == 0 {
			return "", false, fmt.Errorf("%q is not a directory here, and this host has no [%s] registry to make it a label", value, vaultsKey)
		}
		labels := make([]string, 0, len(st.Registry))
		for _, r := range st.Registry {
			labels = append(labels, r.Label)
		}
		return "", false, fmt.Errorf("%q is neither a registered label nor a directory here (registered labels: %s)", value, strings.Join(labels, ", "))
	}
	if err := checkRegistryInvariant(st); err != nil {
		return "", false, err
	}
	root, err = bindingTargetPath(e.Path)
	if err != nil {
		return "", false, registryRejected(st, "the entry %q: path %v", e.Label, err)
	}
	if isDir && !sameVaultRoot(dir, root) {
		return "", false, fmt.Errorf("%q is both a registered label (the vault at %s) and another directory here (%s). Say which: "+
			"--vault %s for the registered vault, or --vault ./%s for the directory", value, root, dir, shellQuote(root), value)
	}
	if err := verifyEntryID(st, e, root); err != nil {
		return "", false, err
	}
	return root, true, nil
}
