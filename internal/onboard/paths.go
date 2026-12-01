// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package onboard

import (
	"os"
	"path/filepath"
)

// StepPaths is one onboarding step and the paths it MAY write, for `vp init
// --dry-run`. It is a static list, not a preview: it does not say which of the
// paths a real run would actually change. (A read-only preview of each step's
// effects is the follow-on task vp-init-dry-run-previews-onboarding.)
type StepPaths struct {
	Step    string
	Side    Side
	Targets []string
}

// stepPaths is each step's possible write targets, keyed by step name. A test
// proves every step in the table has an entry, so a new step cannot be added
// without saying what it writes.
var stepPaths = map[string]func(req Request, vaultRoot, home string) []string{
	"cwd-project": func(req Request, _, _ string) []string {
		return []string{filepath.Join(req.ProjectDir, ".vibe-palace.toml")}
	},
	"project-scaffold": func(req Request, vaultRoot, _ string) []string {
		if vaultRoot == "" {
			return []string{"<project vault>/Projects/" + req.Slug + "/"}
		}
		return []string{filepath.Join(vaultRoot, "Projects", req.Slug) + string(filepath.Separator)}
	},
	"agent-wiring": func(req Request, _, _ string) []string {
		return []string{filepath.Join(req.ProjectDir, "AGENTS.md"), filepath.Join(req.ProjectDir, "CLAUDE.md")}
	},
	"command-shims": func(req Request, _, _ string) []string {
		return []string{filepath.Join(req.ProjectDir, ".claude", "commands") + string(filepath.Separator),
			filepath.Join(req.ProjectDir, ".grok", "plugins") + string(filepath.Separator)}
	},
	"hook-wiring": func(_ Request, _, home string) []string {
		return []string{filepath.Join(home, ".claude", "settings.json")}
	},
	"project-gitignore": func(req Request, _, _ string) []string {
		return []string{filepath.Join(req.ProjectDir, ".gitignore")}
	},
	"git-post-commit-hook": func(req Request, _, _ string) []string {
		return []string{filepath.Join(req.ProjectDir, ".git", "hooks", "post-commit")}
	},
}

// PlannedPaths lists, in step order, what each onboarding step may write.
// vaultRoot is the resolved project vault ("" when unknown).
func PlannedPaths(req Request, vaultRoot string) []StepPaths {
	home, _ := os.UserHomeDir()
	var out []StepPaths
	for _, st := range Steps() {
		sp := StepPaths{Step: st.Name, Side: st.Side}
		if f, ok := stepPaths[st.Name]; ok {
			sp.Targets = f(req, vaultRoot, home)
		}
		out = append(out, sp)
	}
	return out
}
