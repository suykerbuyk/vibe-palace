// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// GCLocks removes provably-unheld .vp-locks sidecar litter from this vault, under
// the quiescence-gated coordination of ADR-003's 2026-10-27 amendment (see
// vaultlock.SweepDeadLocks). It is the shared layer BOTH the CLI (`vp vault gc`)
// and any future MCP surface call, so the enforcement is never MCP-only.
//
// It removes NO vault content and runs NO git: it only unlinks empty 0-byte lock
// sidecars whose flock no process holds, and aborts (removing nothing) when the
// vault is actively being written. dryRun reports what would be removed without
// removing anything.
func (v *Vault) GCLocks(dryRun bool) (vaultlock.SweepReport, error) {
	return vaultlock.SweepDeadLocks(v.Root, dryRun)
}

// AutoProfile names a preset of automatic-sweep bounds, so the numbers live in one
// place and the two seats (the Claude hook and the end of tidy) cannot diverge.
type AutoProfile int

const (
	// AutoProfileHook is for the per-turn hook: a SOFT ~250 ms budget on a local
	// filesystem (checked between operations; one slow syscall can overshoot).
	AutoProfileHook AutoProfile = iota
	// AutoProfileTidy is for the end of `vp vault tidy`: larger bounds, drains backlogs.
	AutoProfileTidy
)

func autoOptions(p AutoProfile) vaultlock.AutoOptions {
	o := vaultlock.AutoOptions{
		MinInterval: 6 * time.Hour,
		BusyRetry:   30 * time.Minute,
		MoreRetry:   10 * time.Minute,
	}
	o.MinAge = vaultlock.DefaultSweepMinAge
	switch p {
	case AutoProfileTidy:
		o.AcquireTimeout = 500 * time.Millisecond
		o.BatchSize = 500
		o.HoldMax = 40 * time.Millisecond
		o.MaxPerPass = 50000
		o.Timeout = 5 * time.Second
	default:
		o.AcquireTimeout = 100 * time.Millisecond
		o.BatchSize = 200
		o.HoldMax = 25 * time.Millisecond
		o.MaxPerPass = 2000
		o.Timeout = 250 * time.Millisecond
	}
	return o
}

// AutoGCLocks runs the throttled, bounded sweep for this vault. ran is false when
// the marker says a pass is not due (or there is no .vp-locks yet). Quiescent=false
// and Partial are normal outcomes, not errors.
func (v *Vault) AutoGCLocks(p AutoProfile) (vaultlock.SweepReport, bool, error) {
	return vaultlock.SweepDeadLocksIfDue(v.Root, autoOptions(p))
}
