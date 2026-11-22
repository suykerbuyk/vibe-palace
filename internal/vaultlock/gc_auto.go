// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package vaultlock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// DefaultSweepMinAge is the age below which an unheld sidecar is left alone by the
// automatic sweep. It is a COST filter only: a sidecar's mtime is its creation
// time and flock never touches it, so age says nothing about heldness. The probe
// under .gc stays the safety proof.
const DefaultSweepMinAge = 20 * time.Hour

// sweepMarkerName is the rate-limit marker, kept beside the sidecars it describes
// (so it has exactly their gitignored, host-local exposure). It does not end in
// ".lock", so the sweep never enumerates it, and it is not ".gc".
const sweepMarkerName = ".gc-swept"

const cursorPrefix = "cursor="

func sweepMarkerPath(vaultRoot string) string {
	dir := lockDirPath(vaultRoot)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, sweepMarkerName)
}

// AutoOptions is a SweepOptions plus the marker-driven rate limit.
type AutoOptions struct {
	SweepOptions
	MinInterval time.Duration // minimum spacing after a complete pass
	BusyRetry   time.Duration // spacing after Quiescent=false
	MoreRetry   time.Duration // spacing after a Partial pass (backlog remains)
}

// SweepDeadLocksIfDue runs a bounded sweep when the marker says one is due.
//
// The common case (marker younger than MinInterval) costs one os.Stat. The due
// check and the claim are two steps with no atomic primitive: a burst of
// concurrent callers can each start a pass. That is accepted: passes serialize on
// .gc batch by batch, a pass that cannot take .gc reports busy/partial and is not
// an error, and the persisted cursor only moves by compare-and-set inside the
// final exclusive hold, so concurrent passes cannot regress it.
//
// ran reports whether a pass was started. It never creates .vp-locks.
func SweepDeadLocksIfDue(vaultRoot string, o AutoOptions) (rep SweepReport, ran bool, err error) {
	surface.GuardTestPathWrite(lockDirPath(vaultRoot)) // first statement: this writes the marker and unlinks sidecars
	if vaultRoot == "" {
		return SweepReport{}, false, fmt.Errorf("vaultlock: vaultRoot must not be empty")
	}
	if !filepath.IsAbs(vaultRoot) {
		return SweepReport{}, false, fmt.Errorf("vaultlock: vaultRoot must be absolute, got %q", vaultRoot)
	}
	if _, serr := os.Stat(lockDirPath(vaultRoot)); serr != nil {
		if errors.Is(serr, fs.ErrNotExist) {
			return SweepReport{}, false, nil // nothing to sweep, nothing to create
		}
		return SweepReport{}, false, fmt.Errorf("vaultlock: stat lock dir: %w", serr)
	}
	marker := sweepMarkerPath(vaultRoot)
	now := o.clock()
	if mi, merr := os.Stat(marker); merr == nil {
		if now.Sub(mi.ModTime()) < o.MinInterval {
			return SweepReport{}, false, nil // not due
		}
	} else if !errors.Is(merr, fs.ErrNotExist) {
		return SweepReport{}, false, fmt.Errorf("vaultlock: stat sweep marker: %w", merr)
	}

	start := readMarkerCursor(marker)
	// Claim: coalesces the common burst; never a guarantee of a single pass.
	if cerr := touchMarker(marker, now); cerr != nil {
		return SweepReport{}, false, cerr
	}

	so := o.SweepOptions
	so.Cursor = start
	so.commitCursor = func(startC, next string) { casMarkerCursor(marker, startC, next, so.trace) }
	rep, err = sweepDeadLocks(vaultRoot, so)
	if err != nil {
		return rep, true, err
	}
	switch {
	case !rep.Quiescent:
		backdateMarker(marker, now, o.MinInterval, o.BusyRetry)
	case rep.Partial:
		backdateMarker(marker, now, o.MinInterval, o.MoreRetry)
	}
	return rep, true, nil
}

// touchMarker creates the marker if absent (never truncating an existing body)
// and sets its mtime to t.
func touchMarker(marker string, t time.Time) error {
	surface.GuardTestPathWrite(marker) // first statement: outside any lock, so a refusal strands nothing
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("vaultlock: open sweep marker: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("vaultlock: close sweep marker: %w", err)
	}
	if err := os.Chtimes(marker, t, t); err != nil {
		return fmt.Errorf("vaultlock: touch sweep marker: %w", err)
	}
	return nil
}

// backdateMarker makes the next pass due after retry rather than interval. Best
// effort: a failure just means the longer interval applies.
func backdateMarker(marker string, now time.Time, interval, retry time.Duration) {
	surface.GuardTestPathWrite(marker) // first statement: outside any lock
	if retry <= 0 || retry >= interval {
		return
	}
	t := now.Add(-(interval - retry))
	_ = os.Chtimes(marker, t, t)
}

// parseMarkerCursor extracts a validated cursor from a marker body ("" if absent,
// torn, garbled or foreign).
func parseMarkerCursor(body []byte) string {
	line := strings.TrimSpace(strings.SplitN(string(body), "\n", 2)[0])
	if !strings.HasPrefix(line, cursorPrefix) {
		return ""
	}
	c := strings.TrimPrefix(line, cursorPrefix)
	if !validSidecarName(c) {
		return ""
	}
	return c
}

func readMarkerCursor(marker string) string {
	b, err := os.ReadFile(marker)
	if err != nil {
		return ""
	}
	return parseMarkerCursor(b)
}

// casMarkerCursor persists next as the marker cursor ONLY if the stored cursor
// still equals start. It runs inside the final .gc exclusive hold, so every cursor
// writer is serialized by .gc itself, and a delayed pass that began before another
// pass advanced the cursor skips instead of rolling it back.
//
// 🔴 IT CARRIES NO TRIPWIRE SEAT, ON PURPOSE (ADR-003, 2026-11-19: no panic-capable
// seat after a lock is held). It is a private post-seat helper whose only caller
// is the closure SweepDeadLocksIfDue hands to sweepDeadLocks, whose first
// statement is seated. Best effort: a write failure leaves the old cursor, which
// only costs a re-examination.
func casMarkerCursor(marker, start, next string, trace func(ev, name string)) {
	stored := readMarkerCursor(marker)
	if stored != start {
		if trace != nil {
			trace("cursor-skip", next)
		}
		return
	}
	if start == next {
		return
	}
	if err := os.WriteFile(marker, []byte(cursorPrefix+next+"\n"), 0o644); err != nil {
		return
	}
	if trace != nil {
		trace("cursor-commit", start+">"+next)
	}
}
