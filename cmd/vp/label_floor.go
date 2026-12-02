// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/check"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// labelFloorRelease is the floor the preflight compares against: a var, not the
// storage constant itself, so a test can set one (the constant is empty until the
// epic's releases are sequenced, and an empty floor refuses).
var labelFloorRelease = storage.LabelFloorRelease

// labelFloorStaleMCP is the stale-`vp mcp` scan behind a seam, for the same reason.
var labelFloorStaleMCP = check.CheckStaleMCP

// labelFloorRegistry is the registry derivation behind a seam.
var labelFloorRegistry = storage.DeriveHostRegistry

// labelFloorPreflight is the gate in front of every writer that hands a label to a
// binary that might not resolve one (ADR-018 Decision 12): `vp config convert-bindings`
// and `vp config bind --vault <label>`. vp cannot see other hosts, so the floor is an
// OPERATOR ATTESTATION (--floor-confirmed) plus what this host can check:
//
//  1. the attestation flag, else refuse and print the floor and the order;
//  2. this binary is at or past the floor (check.AtOrPastFloor);
//  3. no `vp mcp` process on this host is stale (check.CheckStaleMCP): an Info result
//     refuses and prints the processes, a Skip (no /proc) passes with a warning;
//  4. the registry derives without error.
//
// It is never called from a hook or from MCP. Nothing is stored: each conversion is
// deliberately re-attested, and the evidence is the printed line, the .bak pre-image
// and one slog line.
func labelFloorPreflight(confirmed bool, warn io.Writer) error {
	floor := labelFloorRelease
	if !confirmed {
		return fmt.Errorf("this writes a registry LABEL where a path stood, and a binary older than the first release that resolves labels (%s) "+
			"REFUSES a label binding (a recoverable outage for that host, but an outage). The order: (1) install that release on EVERY host and restart every "+
			"AI harness; (2) attest it with --floor-confirmed (vp cannot see other hosts); (3) convert. Re-run with --floor-confirmed once that is true",
			floorLabel(floor))
	}
	if ok, why := check.AtOrPastFloor(check.BuildVersion, floor); !ok {
		return fmt.Errorf("refusing: %s", why)
	}
	r := labelFloorStaleMCP()
	switch r.Status {
	case check.Pass:
	case check.Skip:
		fmt.Fprintf(warn, "warning: the stale-MCP scan could not run (%s); it cannot see whether an older `vp mcp` is running here, so the attestation carries that\n", r.Summary)
	default:
		return fmt.Errorf("refusing: %s\n  %s\nrestart the AI host(s) named above, then re-run", r.Summary, strings.Join(r.Details, "\n  "))
	}
	if _, err := labelFloorRegistry(); err != nil {
		return fmt.Errorf("refusing: the host registry does not verify: %w", err)
	}
	slog.Info("label floor attested", "floor", floor, "build", check.BuildVersion)
	fmt.Fprintf(warn, "floor attested: every host and harness runs release %s or later, restarted (operator attestation)\n", floorLabel(floor))
	return nil
}

func floorLabel(floor string) string {
	if floor == "" {
		return "(not yet set: the floor release is fixed when the epic's releases are sequenced)"
	}
	return floor
}
