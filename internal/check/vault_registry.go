// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"context"
	"errors"
	"fmt"

	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// vaultRegistryRow is the summary row's name; the problem rows share its prefix.
const vaultRegistryRow = "Vault registry"

// registryRowNames maps a finding code to the row that reports it. The order is
// the order the rows are emitted in.
var registryRowNames = []struct{ code, name string }{
	{storage.FindingRegistryInvalid, vaultRegistryRow + ": invalid registry"},
	{storage.FindingTwoPrimaries, vaultRegistryRow + ": two primaries for one id"},
	{storage.FindingDefaultDisagrees, vaultRegistryRow + ": vault_path disagrees with the default entry"},
	{storage.FindingIdentityMismatch, vaultRegistryRow + ": identity mismatch"},
	{storage.FindingCachedIDMissing, vaultRegistryRow + ": cached id missing"},
	{storage.FindingDuplicateID, vaultRegistryRow + ": duplicate id"},
	{storage.FindingMirrorBinding, vaultRegistryRow + ": mirror binding target"},
	{storage.FindingMirrorDivergence, vaultRegistryRow + ": mirror divergence"},
	{storage.FindingUnreachable, vaultRegistryRow + ": unreachable vault"},
	{storage.FindingBindingInvalid, vaultRegistryRow + ": unusable binding"},
	{storage.FindingBindingNoProject, vaultRegistryRow + ": binding target has no project directory"},
	{storage.FindingLabelCollision, vaultRegistryRow + ": label collision"},
	{storage.FindingManifest, vaultRegistryRow + ": vault without a usable id"},
	{storage.FindingPathBindings, vaultRegistryRow + ": path-valued bindings"},
	// Routing discovery rows (R4b); see discoveryFindings in internal/storage.
	{storage.FindingSlugInTwoVaults, vaultRegistryRow + ": project live in two vaults"},
	{storage.FindingBindingDataDisagree, vaultRegistryRow + ": binding disagrees with the data"},
	{storage.FindingMirrorOnlySlug, vaultRegistryRow + ": project only in a mirror"},
	{storage.FindingNewProjectPlacement, vaultRegistryRow + ": new project placement"},
}

// CheckVaultRegistry reports problems in this host's derived vault registry
// (ADR-018; R2). It is host-wide, takes no vault root, and is READ-ONLY: it
// calls storage.DeriveHostRegistry, which writes nothing, fetches nothing and
// opens no stack.
//
// vibe-palace's Status has no Warn, so every problem row is Info (the mapping
// surface.go documents). The summary row is Pass when nothing is flagged and
// Info when something is; it is Skip when the host config is absent or
// unreadable, which the Config rows already report.
//
// Details carry prose only, never a pasteable command: writeEntry word-wraps
// Details with real newlines (check-row-renderer-mangles-command-shaped-entries).
func CheckVaultRegistry(opts ...VaultRegistryOption) []Result {
	var o vaultRegistryOptions
	for _, f := range opts {
		f(&o)
	}
	reg, err := storage.DeriveHostRegistry()
	if err != nil {
		kind := "the host config cannot be read"
		if errors.Is(err, storage.ErrVaultBindingRejected) {
			kind = "the host config's [project_vaults] or [vaults] is malformed"
		}
		return []Result{{Name: vaultRegistryRow, Status: Skip,
			Summary: kind + "; see the Config rows", Details: []string{err.Error()}}}
	}

	findings := append([]storage.RegistryFinding(nil), reg.Findings...)
	disc, derr := discoveryRows(o.cwd)
	findings = append(findings, disc...)

	var rows []Result
	if derr != nil {
		rows = append(rows, Result{Name: vaultRegistryRow + ": routing discovery", Status: Skip,
			Summary: "the routing snapshot could not be built; see the rows above", Details: []string{derr.Error()}})
	}
	flagged := 0
	for _, rn := range registryRowNames {
		var details []string
		for _, f := range findings {
			if f.Code == rn.code {
				details = append(details, f.Message)
			}
		}
		if len(details) == 0 {
			continue
		}
		flagged += len(details)
		rows = append(rows, Result{Name: rn.name, Status: Info,
			Summary: fmt.Sprintf("%d finding(s)", len(details)), Details: details})
	}

	summary := Result{Name: vaultRegistryRow}
	switch {
	case flagged > 0:
		summary.Status = Info
		summary.Summary = fmt.Sprintf("%d vault(s) known to this host, %d finding(s) below", len(reg.Vaults), flagged)
	case len(reg.Vaults) == 0:
		summary.Status = Info
		summary.Summary = "no vaults configured on this host"
	case len(reg.Vaults) == 1:
		summary.Status = Info
		summary.Summary = "one vault known to this host"
	default:
		summary.Status = Pass
		summary.Summary = fmt.Sprintf("%d vaults known to this host, none flagged", len(reg.Vaults))
	}
	for _, f := range reg.Findings {
		if f.Code == storage.FindingNoDefault && flagged == 0 {
			summary.Details = append(summary.Details, f.Message)
		}
	}
	return append([]Result{summary}, rows...)
}

// VaultRegistryOption configures CheckVaultRegistry.
type VaultRegistryOption func(*vaultRegistryOptions)

type vaultRegistryOptions struct{ cwd string }

// WithCwd gives the check a working directory: its project (if it is a checkout) is the
// subject of the contextual "new project placement" row, and its resolved vault is where
// discovery starts. Without it the check is host-wide only. The CLI passes its cwd; the
// MCP check has no caller cwd and passes nothing, so it never answers for the server's
// launch directory.
func WithCwd(cwd string) VaultRegistryOption { return func(o *vaultRegistryOptions) { o.cwd = cwd } }

// discoveryRows runs routing discovery for the host (R4b), and, when cwd is given, for
// its project. It is the same build `vp mcp serve` does: no stack, no git in the discovery
// probe, each probe and listing bounded. With a cwd the startup root is that checkout's
// resolved vault, and a refused resolution is reported, not papered over with the
// default; without one it is the host default and the contextual row is omitted.
func discoveryRows(cwd string) ([]storage.RegistryFinding, error) {
	slug, startup := "", ""
	if cwd != "" {
		if m, merr := project.LocateMarker(cwd); merr == nil && m.Path != "" && m.NameErr == nil {
			slug = m.Name
		}
		res, rerr := storage.ResolveVaultBinding(cwd)
		if rerr != nil {
			return nil, rerr
		}
		startup = res.Path
	} else if root, _, gerr := storage.ResolveGlobalVaultPath(); gerr == nil {
		startup = root
	}
	if startup == "" {
		return nil, nil // no vault to start from: nothing to place; the Config rows say why
	}
	return storage.DiscoverHostFindings(context.Background(), startup, slug)
}
