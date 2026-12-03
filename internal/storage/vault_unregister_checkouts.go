// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/project"
)

// unregisterCheckoutScope words how much of the host an unregister inspected. A
// partial scan never implies that an omitted checkout is protected.
func unregisterCheckoutScope(n int, complete bool) string {
	switch {
	case n == 0 && !complete:
		return "zero checkouts inspected; scope incomplete: a checkout's local.toml `vault` label selector was NOT checked"
	case complete:
		return fmt.Sprintf("%d checkout(s) inspected; scope complete by operator attestation (--checkouts-complete)", n)
	default:
		return fmt.Sprintf("%d checkout(s) inspected; only the listed checkouts were checked, an omitted checkout's local.toml `vault` label selector was NOT", n)
	}
}

// localOverrideForCheck is localOverrideFile with an explicit missing-file
// distinction: a checkout whose marker is readable but which has no local.toml has no
// selector (present=false, why=""). Anything else that stops it reading is why.
func localOverrideForCheck(checkout string) (path string, data []byte, present bool, why string) {
	if !filepath.IsAbs(checkout) {
		return "", nil, false, "the checkout is not an absolute path"
	}
	if _, err := os.Stat(checkout); err != nil {
		return "", nil, false, "the checkout cannot be read: " + err.Error()
	}
	path, data, why = localOverrideFile(checkout)
	if why == "" {
		return path, data, true, ""
	}
	if path != "" {
		if _, err := os.ReadFile(path); errors.Is(err, fs.ErrNotExist) {
			return path, nil, false, ""
		}
	}
	return path, nil, false, why
}

// checkUnregisterCheckouts reads each listed checkout's local.toml and refuses while
// one selects label by its top-level `vault` key (exact match: no trimming, no case
// folding; a vault_path-only file never blocks). A listed checkout that cannot be
// read, has no marker, or holds malformed TOML fails closed. It returns one line per
// checkout for the report, and a non-empty refusal text when anything blocks.
func checkUnregisterCheckouts(label string, checkouts []string) (lines []string, refusal string) {
	var problems []string
	for _, co := range checkouts {
		path, data, present, why := localOverrideForCheck(co)
		switch {
		case why != "":
			lines = append(lines, co+": REFUSED, "+why)
			problems = append(problems, fmt.Sprintf("%s: %s", co, why))
			continue
		case !present:
			lines = append(lines, co+": clear, no "+project.LocalOverrideName+" (no selector)")
			continue
		}
		_, vault, err := localOverrideKeys(data)
		switch {
		case err != nil:
			lines = append(lines, path+": REFUSED, malformed TOML")
			problems = append(problems, fmt.Sprintf("%s is not valid TOML (%v), so its selector cannot be read", path, err))
		case vault == label:
			lines = append(lines, path+": BLOCKS, vault = "+fmt.Sprintf("%q", vault))
			problems = append(problems, fmt.Sprintf("%s selects the vault by label (vault = %q); run `vp config revert-labels --checkout %s` over a complete checkout inventory first", path, vault, co))
		case vault == "":
			lines = append(lines, path+": clear, no `vault` label")
		default:
			lines = append(lines, path+": clear, names another label")
		}
	}
	if len(problems) == 0 {
		return lines, ""
	}
	return lines, strings.Join(problems, "; ")
}
