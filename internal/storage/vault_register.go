// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// ApplyRegistryEdit is the writer behind `vp vault register`, `unregister` and
// `default` (and `register --relocate`). It is BindProjectVaults' skeleton with
// the registry as its subject: ONE read of the global config, the checks against
// those bytes, a line-level splice, a postcondition on the decoded documents, one
// write, a verification, and a byte-guarded restore if the verification fails.
//
// The write is compare-then-replace, NOT an atomic compare-and-set. It re-reads
// the config and compares bytes, and only then replaces the file; a concurrent
// `vp config bind`, `vp config upgrade` or hand edit that lands between that
// compare and the rename is silently overwritten, and no lock is taken (host-local
// writers take none, so a lock here would exclude nothing). This is the race every
// host-config writer in vp already has; closing it takes one lock that every writer
// shares (task host-config-writers-share-one-lock). Do not run two host-config
// writers at once.
//
// It never creates the global config, never writes a vault, never fetches, and
// never opens a stack.

// RegistryEditRequest is one `vp vault register/unregister/default` call.
type RegistryEditRequest struct {
	RegistryEdit
	DryRun bool
	// Checkouts and CheckoutsComplete are Unregister's: each listed checkout's
	// local.toml is read, and a `vault` label naming the entry refuses the removal.
	// CheckoutsComplete is the operator's attestation that the list is every
	// relevant checkout; it changes the scope report only, never what is checked.
	Checkouts         []string
	CheckoutsComplete bool
}

// RegistryPeer is one vault of a mirror registration, read locally so the operator
// can confirm which clone is which.
type RegistryPeer struct {
	Role    string           `json:"role"`
	Label   string           `json:"label,omitempty"`
	Path    string           `json:"path"`
	Head    string           `json:"head,omitempty"`
	Branch  string           `json:"branch,omitempty"`
	Remotes []RegistryRemote `json:"remotes,omitempty"`
}

// RegistryEditReport is everything an edit did or would do.
type RegistryEditReport struct {
	ConfigPath string         `json:"config_path"`
	Change     string         `json:"change"`
	Lines      []string       `json:"lines,omitempty"`
	BackupPath string         `json:"backup_path,omitempty"`
	Label      string         `json:"label,omitempty"`
	Path       string         `json:"path,omitempty"`
	ID         string         `json:"id,omitempty"`
	Default    bool           `json:"default"`
	Mirror     bool           `json:"mirror"`
	Peers      []RegistryPeer `json:"peers,omitempty"`
	Warnings   []string       `json:"warnings,omitempty"`
	Changed    bool           `json:"changed"`
	DryRun     bool           `json:"dry_run"`
	// CheckoutScope and Checkouts are Unregister's: how much of the host's
	// checkout local.toml selectors the command inspected, and what each showed.
	CheckoutScope string   `json:"checkout_scope,omitempty"`
	Checkouts     []string `json:"checkouts,omitempty"`
}

const restartMCPWarning = "a running MCP server resolved its vault at startup and will refuse writes " +
	"(StaleBindingError) until your AI host reloads it"

// ApplyRegistryEdit applies one registry edit to the global host config.
func ApplyRegistryEdit(req RegistryEditRequest) (RegistryEditReport, error) {
	rep := RegistryEditReport{DryRun: req.DryRun}
	if req.Op == RegOpUnregister {
		rep.CheckoutScope = unregisterCheckoutScope(len(req.Checkouts), req.CheckoutsComplete)
	}
	refuse := func(format string, a ...any) (RegistryEditReport, error) {
		return rep, fmt.Errorf("refusing to %s: %s", req.Op, fmt.Sprintf(format, a...))
	}
	bindings, cfgPath, old, err := readProjectVaultsBytes()
	if err != nil {
		return refuse("the host config cannot be used: %v", err)
	}
	rep.ConfigPath = cfgPath
	if cfgPath == "" {
		return refuse("the host config directory cannot be resolved")
	}
	if old == nil {
		return refuse("there is no global config at %s; run `vp init` first — a registry write never creates it", cfgPath)
	}
	st, err := hostStateFromBytes(cfgPath, bindings, old)
	if err != nil {
		return refuse("the host config cannot be used: %v", err)
	}
	plan, err := planRegistryEdit(st, req.RegistryEdit, readVaultFacts)
	if err != nil {
		return rep, err
	}
	if req.Op == RegOpUnregister {
		// After a valid plan and before the dry-run return and the write, so a refusal
		// writes nothing. The registry refusals above stay authoritative. No lock is
		// held: the scan is a read, and the write below is compare-then-replace.
		lines, why := checkUnregisterCheckouts(req.Label, req.Checkouts)
		rep.Checkouts = lines
		if why != "" {
			return rep, fmt.Errorf("refusing to unregister %q: %s", req.Label, why)
		}
	}
	fillReport(&rep, plan)
	if plan.Mirror && plan.Primary != "" {
		rep.Peers = mirrorPeers(plan)
	}
	if plan.Noop {
		return rep, nil
	}
	next, want, err := registryEditText(string(old), st, plan)
	if err != nil {
		return refuse("%v", err)
	}
	rep.Changed = true
	if req.DryRun {
		return rep, nil
	}

	bindBeforeWrite()
	if err := casWriteHostConfig(cfgPath, old, []byte(next), &rep.BackupPath); err != nil {
		return refuse("%v", err)
	}
	bindBeforeVerify()
	if err := verifyRegistryWrite(cfgPath, want, plan); err != nil {
		if rerr := restoreHostLocalCAS(cfgPath, []byte(next), old); rerr != nil {
			return rep, fmt.Errorf("%w; RESTORING %s ALSO FAILED: %v — its pre-image is %s", err, cfgPath, rerr, rep.BackupPath)
		}
		return rep, fmt.Errorf("%w; %s was restored to its previous bytes", err, cfgPath)
	}
	rep.Warnings = append(rep.Warnings, restartMCPWarning)
	return rep, nil
}

func fillReport(rep *RegistryEditReport, p registryPlan) {
	rep.Label, rep.Path, rep.ID, rep.Default, rep.Mirror = p.Label, p.Path, p.ID, p.Default, p.Mirror
	rep.Lines = p.Lines
	rep.Change = strings.Join(p.Lines, "\n")
	rep.Warnings = append(rep.Warnings, p.Warnings...)
}

// mirrorPeers reads the primary's and the mirror's remotes and head locally (no
// fetch), so the operator can see which clone is which before the write.
func mirrorPeers(p registryPlan) []RegistryPeer {
	gitOK := GitAvailable() && RefuseIfGitDisabled("", "describe a mirror registration") == nil
	var out []RegistryPeer
	for _, x := range []struct{ role, path string }{{"primary", p.Primary}, {"mirror", p.Path}} {
		root, err := bindingTargetPath(x.path)
		if err != nil {
			continue
		}
		pr := probeRegistryVault(root, gitOK)
		out = append(out, RegistryPeer{Role: x.role, Path: x.path, Head: pr.Head, Branch: pr.Branch, Remotes: pr.Remotes})
	}
	return out
}

// verifyRegistryWrite re-reads the written config and proves it says what the plan
// meant: the registry, vault_path, any rewritten binding, and that the default
// still resolves to the default entry's path.
func verifyRegistryWrite(cfgPath string, want hostWant, p registryPlan) error {
	st, err := readHostState()
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	if !reflect.DeepEqual(emptyIfNil(st.Registry), emptyIfNil(want.Registry)) {
		return fmt.Errorf("verify: %s holds the registry %+v after the write, not %+v", cfgPath, st.Registry, want.Registry)
	}
	if st.VaultPathRaw != want.VaultPath {
		return fmt.Errorf("verify: %s holds vault_path %q after the write, not %q", cfgPath, st.VaultPathRaw, want.VaultPath)
	}
	if vs := registryInvariantViolations(st.Registry); len(vs) > 0 {
		return fmt.Errorf("verify: the written registry is invalid: %s", vs[0].Message)
	}
	for s, v := range p.Bindings {
		if got := st.Bindings[s]; got != v {
			return fmt.Errorf("verify: %s binds %q to %q after the write, not %q", cfgPath, s, got, v)
		}
	}
	if d, ok := defaultEntry(st); ok {
		root, _, rerr := ResolveGlobalVaultPath()
		if rerr != nil {
			return fmt.Errorf("verify: the default vault does not resolve after the write: %w", rerr)
		}
		dr, derr := bindingTargetPath(d.Path)
		if derr != nil || !sameVaultRoot(root, dr) {
			return errors.New("verify: vault_path does not resolve to the default entry after the write")
		}
	}
	return nil
}
