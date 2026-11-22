// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package vaultlock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// GC of the .vp-locks sidecar litter (ADR-003 amendment 2026-10-27,
// quiescence-gated). The sidecars are empty, harmless litter that accumulates one
// per distinct path ever written; this removes the provably-unheld ones.
//
// The design is quiescence-gated and deadlock-free on both platforms:
//
//   - Writers take .gc SHARED across their open→flock window (see openLockFile).
//   - GC takes .gc EXCLUSIVE via a BOUNDED NON-BLOCKING POLL (never a blocking or
//     pending exclusive). Each failed try leaves NO pending request — unix
//     LOCK_EX|LOCK_NB, Windows LOCKFILE_FAIL_IMMEDIATELY — so GC never blocks a
//     shared (incl. nested) acquirer. That dissolves the cross-platform deadlock
//     class: GC either holds .gc exclusive (⇒ at that instant zero shared holders
//     ⇒ nobody is mid open→flock) and waits on nothing, or it holds nothing and
//     blocks no one.
//   - On a successful acquire GC sweeps; ON TIMEOUT it ABORTS and unlinks NOTHING
//     ("busy, retry"). A vault that is actively being written is simply not swept.
//
// The split hazard (vaultlock.go doc, "two holders on two inodes") is closed:
// GC unlinks only while holding .gc exclusive, which proves no concurrent opener
// can O_CREATE a fresh inode at a name GC is removing.

const (
	// gcAcquireTimeout bounds the non-blocking poll for the .gc exclusive lock.
	// GC is an occasional operator action; a couple of seconds is plenty to catch
	// a quiescent instant, and aborting past it is correct (busy vault).
	gcAcquireTimeout = 2 * time.Second
	// gcAcquirePoll is the sleep between exclusive-acquire attempts.
	gcAcquirePoll = 20 * time.Millisecond
)

// SweepEntry is one sidecar's verdict from a SweepDeadLocks run.
type SweepEntry struct {
	Name    string // sidecar file name under <vaultRoot>/.vp-locks
	Verdict string // "removed" | "would-remove" | "kept-held" | "kept-error"
	Reason  string
}

// SweepReport is the outcome of a SweepDeadLocks run.
//
// Quiescent is false ONLY when the .gc exclusive lock could not be taken within
// the bounded poll (the vault was active); in that case nothing was removed and
// Entries is empty. DryRun echoes the caller's request.
type SweepReport struct {
	Quiescent bool
	DryRun    bool
	Entries   []SweepEntry
	// Examined counts the sidecars looked at (young, held and probed alike).
	Examined int
	// NextCursor is the last name examined when the pass stopped before covering
	// the whole directory, "" when the whole circle was covered.
	NextCursor string
	// Partial is true when the pass ended early: MaxPerPass, the soft Timeout, or
	// a later batch could not take .gc.
	Partial bool
}

// Removed returns the names of sidecars this run actually unlinked (empty on a
// dry run or a busy/non-quiescent run).
func (r SweepReport) Removed() []string {
	var out []string
	for _, e := range r.Entries {
		if e.Verdict == "removed" {
			out = append(out, e.Name)
		}
	}
	return out
}

// flockTryExclusiveFile opens an EXISTING lock file and tries an exclusive flock.
//
// 🔴 It opens O_RDWR WITHOUT O_CREATE: using O_CREATE (as TryAcquireFile does)
// would recreate a name GC just unlinked and flock a fresh inode — a
// self-inflicted split. It takes NO .gc coordination: the only caller is the GC
// sweep, which already holds .gc EXCLUSIVE (taking .gc shared here would
// self-deadlock against that hold).
//
// It returns ok=true with a closeFn the caller MUST call (and, for a removal,
// BEFORE os.Remove), ok=false when another holder has the lock, or an error. A
// vanished file surfaces as an error satisfying errors.Is(err, fs.ErrNotExist).
func flockTryExclusiveFile(path string) (ok bool, closeFn func() error, err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0) // NO O_CREATE — see doc above
	if err != nil {
		return false, nil, fmt.Errorf("vaultlock: open sidecar %s: %w", filepath.Base(path), err)
	}
	got, ferr := flockTryExclusive(f)
	if ferr != nil {
		f.Close()
		return false, nil, fmt.Errorf("vaultlock: try sidecar lock %s: %w", filepath.Base(path), ferr)
	}
	if !got {
		f.Close()
		return false, nil, nil
	}
	return true, func() error {
		_ = funlock(f)
		return f.Close()
	}, nil
}

// SweepOptions bounds and shapes a sweep. The zero value is the manual
// `vp vault gc` behaviour: ONE .gc exclusive hold over every sidecar, no age
// filter, the production two-second poll.
type SweepOptions struct {
	DryRun         bool
	AcquireTimeout time.Duration // per-batch bound on the .gc exclusive poll; 0 => gcAcquireTimeout
	MinAge         time.Duration // cost pre-filter on sidecar mtime; 0 => no filter. Never the safety proof.
	BatchSize      int           // sidecars examined per .gc hold; 0 => everything in ONE hold
	MaxPerPass     int           // sidecars examined across the whole pass (young, held and probed all count); 0 => unlimited
	Cursor         string        // resume point: the last name the previous pass examined ("" = start); an invalid value is read as ""
	HoldMax        time.Duration // wall cap on ONE .gc hold; 0 => none
	Timeout        time.Duration // SOFT wall budget for the whole pass (local filesystem; checked between operations, so it can overshoot); 0 => none

	// Unexported test seams. Only package tests assign them; nil in production.
	now          func() time.Time
	afterBatch   func()                   // after .gc is released, before the next batch's acquire
	trace        func(ev, name string)    // hold-start | probe | unlink | hold-end | cursor-commit | cursor-skip
	commitCursor func(start, next string) // set only by SweepDeadLocksIfDue; runs inside the final exclusive hold
}

func (o SweepOptions) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

func (o SweepOptions) emit(ev, name string) {
	if o.trace != nil {
		o.trace(ev, name)
	}
}

// validSidecarName reports whether name has the shape of a hashed sidecar
// (64 lowercase hex characters plus ".lock"). It sanitises a persisted cursor.
func validSidecarName(name string) bool {
	const ext = ".lock"
	if len(name) != 64+len(ext) || name[64:] != ext {
		return false
	}
	for i := 0; i < 64; i++ {
		c := name[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// SweepDeadLocks removes provably-unheld sidecar litter from <vaultRoot>/.vp-locks.
//
// It acquires the .gc coordination lock EXCLUSIVE via a bounded non-blocking poll;
// on timeout it returns a report with Quiescent=false and removes nothing. On
// success it enumerates the *.lock sidecars (never .gc), flock-tries each, and —
// INSIDE the exclusive hold — removes the unheld ones (or records them when
// dryRun). The fd is always closed BEFORE os.Remove so the removal is not blocked
// on Windows, where a handle open without FILE_SHARE_DELETE would otherwise refuse
// the delete; closing first makes the default share mode moot.
//
// The vault root's own sidecar is swept like any other, and this is safe because
// .gc separates "mid-acquire" from "finished-acquire": a holder still INSIDE
// openLockFile/flockExclusive (the open→flock window) keeps .gc SHARED, so GC
// cannot take .gc exclusive and aborts; a holder that has FINISHED its acquire
// (e.g. a committer mid-git-fetch) holds ONLY its sidecar and NO .gc, so GC
// acquires .gc, finds that sidecar via flockTryExclusiveFile (ok=false → held),
// SKIPS it, and may still sweep OTHER unheld sidecars. GC never waits on a
// network-holding lock. A swept, unheld root sidecar is recreated by the next
// committer cleanly.
func SweepDeadLocks(vaultRoot string, dryRun bool) (SweepReport, error) {
	return sweepDeadLocks(vaultRoot, SweepOptions{DryRun: dryRun})
}

// sweepDeadLocks is the single sweep core. See SweepOptions for the bounds.
//
// Enumeration is read-only and takes no .gc. The candidate names are put in
// circle order after the cursor (names > Cursor ascending, then the rest) and cut
// to MaxPerPass, so successive bounded passes rotate through the directory and an
// entry is examined within ceil(N/MaxPerPass) passes no matter how many young or
// held entries sit ahead of it. Each batch then takes .gc exclusive by the bounded
// non-blocking poll and, INSIDE that hold, ages, probes and unlinks; the hold is
// released between batches.
func sweepDeadLocks(vaultRoot string, o SweepOptions) (SweepReport, error) {
	surface.GuardTestPathWrite(lockDirPath(vaultRoot)) // first statement: this sweep UNLINKS sidecars
	if vaultRoot == "" {
		return SweepReport{}, fmt.Errorf("vaultlock: vaultRoot must not be empty")
	}
	if !filepath.IsAbs(vaultRoot) {
		return SweepReport{}, fmt.Errorf("vaultlock: vaultRoot must be absolute, got %q", vaultRoot)
	}
	lockDir := filepath.Join(vaultRoot, ".vp-locks")
	if _, err := os.Stat(lockDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// No lock dir yet ⇒ nothing to sweep; vacuously quiescent.
			return SweepReport{Quiescent: true, DryRun: o.DryRun}, nil
		}
		return SweepReport{}, fmt.Errorf("vaultlock: stat lock dir: %w", err)
	}
	acquireTimeout := o.AcquireTimeout
	if acquireTimeout <= 0 {
		acquireTimeout = gcAcquireTimeout
	}

	names, err := enumerateSidecars(lockDir)
	if err != nil {
		return SweepReport{}, err
	}
	cursor := o.Cursor
	if !validSidecarName(cursor) {
		cursor = ""
	}
	order := circleOrder(names, cursor)
	truncated := false
	if o.MaxPerPass > 0 && len(order) > o.MaxPerPass {
		order = order[:o.MaxPerPass]
		truncated = true
	}
	batch := o.BatchSize
	if batch <= 0 {
		batch = len(order)
		if batch == 0 {
			batch = 1
		}
	}

	start := o.clock()
	var deadline time.Time
	if o.Timeout > 0 {
		deadline = start.Add(o.Timeout)
	}

	rep := SweepReport{Quiescent: true, DryRun: o.DryRun}
	i := 0
	for batchNo := 0; ; batchNo++ {
		if batchNo > 0 {
			if o.afterBatch != nil {
				o.afterBatch()
			}
			time.Sleep(gcAcquirePoll) // let writers woken by the release take .gc shared
		}
		gcRelease, got, aerr := acquireGCExclusiveBounded(vaultRoot, acquireTimeout)
		if aerr != nil {
			if batchNo == 0 {
				return SweepReport{}, aerr
			}
			// A real filesystem error on a LATER batch: earlier batches already
			// unlinked and released .gc, so report what was done rather than
			// telling the caller nothing was removed. No cursor is persisted.
			rep.Partial = true
			rep.NextCursor = lastName(order, i)
			sortEntries(rep.Entries)
			return rep, aerr
		}
		if !got {
			if batchNo == 0 {
				// The vault is active (a .gc shared holder at every poll). Abort,
				// remove nothing. No-op under any doubt.
				return SweepReport{Quiescent: false, DryRun: o.DryRun}, nil
			}
			// Lost .gc mid-pass: keep what was removed, persist NO cursor.
			rep.Partial = true
			rep.NextCursor = lastName(order, i)
			break
		}

		last := func() (last bool) {
			// The release is deferred so a panic inside the hold (a nil test seam,
			// a future edit) cannot strand .gc exclusive for the life of a process
			// whose seat recovers and carries on. releaser is idempotent, so the
			// explicit release below — the normal, ordered path — and this deferred
			// one do not conflict.
			defer func() { _ = gcRelease() }()
			o.emit("hold-start", "")
			holdStart := o.clock()
			for n := 0; i < len(order) && n < batch; n++ {
				name := order[i]
				i++
				rep.Examined++
				if closeFn, remove := o.probeOne(lockDir, name, &rep); remove {
					// Close the fd BEFORE unlinking (Windows share-mode safety), then remove.
					_ = closeFn()
					o.emit("unlink", name)
					if rmErr := os.Remove(filepath.Join(lockDir, name)); rmErr != nil {
						if !errors.Is(rmErr, fs.ErrNotExist) {
							rep.Entries = append(rep.Entries, SweepEntry{Name: name, Verdict: "kept-error", Reason: rmErr.Error()})
						}
					} else {
						rep.Entries = append(rep.Entries, SweepEntry{Name: name, Verdict: "removed", Reason: "unheld"})
					}
				}
				if o.HoldMax > 0 && o.clock().Sub(holdStart) >= o.HoldMax {
					break // this hold has had its share; the rest waits for the next batch
				}
			}
			done := i >= len(order)
			expired := !deadline.IsZero() && !o.clock().Add(gcAcquirePoll).Before(deadline)
			last = done || expired
			if last {
				if !done || truncated {
					rep.Partial = true
					rep.NextCursor = lastName(order, i)
				}
				if o.commitCursor != nil {
					o.commitCursor(cursor, rep.NextCursor)
				}
			}
			o.emit("hold-end", "")
			_ = gcRelease()
			return last
		}()
		if last {
			break
		}
	}

	sortEntries(rep.Entries)
	return rep, nil
}

func sortEntries(e []SweepEntry) {
	sort.Slice(e, func(a, b int) bool { return e[a].Name < e[b].Name })
}

// probeOne ages and probes one sidecar. It runs INSIDE the .gc exclusive hold.
// It appends at most one entry to rep for every verdict except an actual removal,
// and for that case it returns remove=true with the still-open, exclusively
// flocked closeFn: the caller closes it and unlinks, both inside the same hold.
func (o SweepOptions) probeOne(lockDir, name string, rep *SweepReport) (closeFn func() error, remove bool) {
	path := filepath.Join(lockDir, name)
	if o.MinAge > 0 {
		fi, err := os.Lstat(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, false
			}
			rep.Entries = append(rep.Entries, SweepEntry{Name: name, Verdict: "kept-error", Reason: err.Error()})
			return nil, false
		}
		if o.clock().Sub(fi.ModTime()) < o.MinAge {
			return nil, false // young: skipped, counted in Examined only
		}
	}

	o.emit("probe", name)
	ok, closeFn, tryErr := flockTryExclusiveFile(path)
	if tryErr != nil {
		if errors.Is(tryErr, fs.ErrNotExist) {
			return nil, false // vanished between enumeration and open — nothing to do
		}
		rep.Entries = append(rep.Entries, SweepEntry{Name: name, Verdict: "kept-error", Reason: tryErr.Error()})
		return nil, false
	}
	if !ok {
		rep.Entries = append(rep.Entries, SweepEntry{Name: name, Verdict: "kept-held", Reason: "held by a live writer"})
		return nil, false
	}
	if o.DryRun {
		_ = closeFn()
		rep.Entries = append(rep.Entries, SweepEntry{Name: name, Verdict: "would-remove", Reason: "unheld"})
		return nil, false
	}
	return closeFn, true
}

// enumerateSidecars lists the hashed *.lock sidecar names (never .gc, never a
// directory-shaped entry) without holding .gc: it is read-only and the probe
// under .gc is the only safety proof.
func enumerateSidecars(lockDir string) ([]string, error) {
	d, err := os.Open(lockDir)
	if err != nil {
		return nil, fmt.Errorf("vaultlock: read lock dir: %w", err)
	}
	defer d.Close()
	all, err := d.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("vaultlock: read lock dir: %w", err)
	}
	out := all[:0]
	for _, n := range all {
		if n == gcCoordName || filepath.Ext(n) != ".lock" {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

// circleOrder returns names sorted ascending and rotated to start just after
// cursor: names > cursor first, then the rest.
func circleOrder(names []string, cursor string) []string {
	sort.Strings(names)
	k := sort.Search(len(names), func(i int) bool { return names[i] > cursor })
	out := make([]string, 0, len(names))
	out = append(out, names[k:]...)
	out = append(out, names[:k]...)
	return out
}

// lastName is the last name examined once i names have been consumed ("" if none).
func lastName(order []string, i int) string {
	if i <= 0 || i > len(order) {
		return ""
	}
	return order[i-1]
}

// acquireGCExclusiveBounded takes the .vp-locks/.gc coordination lock EXCLUSIVE
// via a BOUNDED NON-BLOCKING POLL: repeated flockTryExclusive + a small sleep, up
// to timeout. It NEVER issues a blocking/pending exclusive request, so it never
// blocks a shared acquirer (the keystone of the quiescence design). On success it
// returns a release and got=true; on timeout, got=false and nothing held.
func acquireGCExclusiveBounded(vaultRoot string, timeout time.Duration) (release func() error, got bool, err error) {
	surface.GuardTestPathWrite(lockDirPath(vaultRoot))                 // first statement: before .gc is created or locked
	if err := os.MkdirAll(lockDirPath(vaultRoot), 0o755); err != nil { // the identical expression the seat judged
		return nil, false, fmt.Errorf("vaultlock: create lock dir: %w", err)
	}
	f, err := os.OpenFile(gcLockPath(vaultRoot), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, fmt.Errorf("vaultlock: open gc coordination lock: %w", err)
	}
	deadline := time.Now().Add(timeout)
	for {
		ok, ferr := flockTryExclusive(f)
		if ferr != nil {
			f.Close()
			return nil, false, fmt.Errorf("vaultlock: gc coordination (exclusive): %w", ferr)
		}
		if ok {
			return releaser(f), true, nil
		}
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, false, nil
		}
		time.Sleep(gcAcquirePoll)
	}
}
