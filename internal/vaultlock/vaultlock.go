// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package vaultlock provides per-path exclusive advisory locks so callers can
// serialize a full read→modify→write of a vault file across processes.
//
// Lock files live under <vaultRoot>/.vp-locks/ and are named by the sha256 of
// the canonical absolute target path. The flock is held on this sidecar file,
// not on the target itself, because vibe-palace's whole-file writers (see
// internal/atomicfile) rename a temp over the target — that swaps the inode out
// from under any lock held on the target, silently breaking mutual exclusion. A
// stable sidecar keeps the lock anchored to a fixed inode for the life of the
// read-modify-write.
//
// The advisory lock is released automatically by the OS on process exit, so a
// lingering .lock marker file left behind by a crash is harmless: the next
// Acquire reopens it and locks cleanly.
//
// The canonical key is the path with its deepest EXISTING ancestor resolved
// through EvalSymlinks and the missing remainder rejoined, so a path supplied by
// vaultfs (rooted in the EvalSymlinks-resolved vault) and the same file supplied
// by storage (a lexical filepath.Join of a possibly symlinked root) hash to the
// same lock key and contend on the same lock file — including for a file whose
// directories do not exist yet, and before and after they are created.
//
// vaultlock is a near-leaf package: it imports only the standard library and
// internal/surface (which itself imports only the standard library, so no cycle
// is possible), except on the windows build, whose flock_windows.go pulls in
// golang.org/x/sys/windows for the LockFileEx/UnlockFileEx byte-range lock.
// surface is here for ONE reason: the under-test vault tripwire. Every function
// below that creates or removes something on disk refuses an ambient-vault path
// as its FIRST statement, before any lock is taken (see lockDirPath).
package vaultlock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// ErrLockWaitTimeout is returned by AcquireWithTimeout and
// AcquireFileWithTimeout when the lock is not
// obtained before the deadline elapses.
var ErrLockWaitTimeout = errors.New("vaultlock: timed out waiting for lock")

// Acquire takes an exclusive advisory lock guarding targetAbsPath. vaultRoot is
// the absolute vault root; targetAbsPath is the absolute path of the file the
// caller is about to read-modify-write. It returns a release function that
// unlocks and closes the lock handle; release is idempotent and safe to defer.
func Acquire(vaultRoot, targetAbsPath string) (release func() error, err error) {
	return acquireByKey(vaultRoot, canonicalKey(targetAbsPath))
}

// acquireByKey is Acquire for a key already computed by canonicalKey.
func acquireByKey(vaultRoot, key string) (release func() error, err error) {
	f, gcRelease, err := openLockFile(vaultRoot, key)
	if err != nil {
		return nil, err
	}
	if err := flockExclusive(f); err != nil {
		_ = gcRelease()
		f.Close()
		return nil, fmt.Errorf("vaultlock: acquire lock: %w", err)
	}
	// The per-path lock is held: a GC sweep can no longer see this sidecar as
	// unheld, so the .gc coordination hold has done its job and is released. The
	// per-path lock stays held for the caller's whole read-modify-write.
	_ = gcRelease()
	return releaser(f), nil
}

// AcquirePair takes the exclusive locks guarding two paths, in ascending
// canonical-key order, and returns one release for both.
//
// 🔴 THIS IS THE ONE SANCTIONED NESTED ACQUISITION (ADR-003, amendment
// 2026-09-19), and its only caller is storage.MoveTaskToProject, which must
// serialise against every writer of its source AND its destination. Every other
// caller holds at most one vault lock at a time. The deadlock argument rests on
// two facts: no holder of a task-file lock waits on another lock, and this
// function waits only while holding its LOWER key, for its HIGHER key — so every
// wait edge between task-file locks is strictly key-increasing and none can
// close a cycle. The order is owned here: callers pass two paths and cannot
// choose it.
//
// Each key is computed ONCE, and that same value both orders the pair and names
// the sidecar, so the order and the lock identity cannot disagree. Two paths
// with one key take one lock (a self-deadlock is impossible, not merely
// unreachable). If the second acquire fails, the first is released before the
// error returns. The returned release frees the higher key, then the lower; it
// is idempotent and returns the first error.
func AcquirePair(vaultRoot, pathA, pathB string) (release func() error, err error) {
	lo, hi := canonicalKey(pathA), canonicalKey(pathB)
	// The under-test tripwire, judged for the shared lock dir and BOTH sidecar
	// paths before the first leg acquires anything. A refusal here strands
	// nothing. It is not sufficient on its own: the verdict reads live
	// filesystem state, so acquireSecondLeg carries its own release-on-unwind.
	surface.GuardTestPathWrite(lockDirPath(vaultRoot))
	surface.GuardTestPathWrite(lockFilePath(vaultRoot, lo))
	surface.GuardTestPathWrite(lockFilePath(vaultRoot, hi))
	if lo == hi {
		return acquireByKey(vaultRoot, lo)
	}
	if hi < lo {
		lo, hi = hi, lo
	}
	releaseLo, err := acquireByKey(vaultRoot, lo)
	if err != nil {
		return nil, err
	}
	releaseHi, err := acquireSecondLeg(vaultRoot, hi, releaseLo)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	return func() error {
		var rerr error
		once.Do(func() {
			herr := releaseHi()
			lerr := releaseLo()
			if herr != nil {
				rerr = herr
			} else {
				rerr = lerr
			}
		})
		return rerr
	}, nil
}

// acquireSecondLeg takes the higher key while releaseLo is held, and guarantees
// releaseLo is called on EVERY way out that is not success: an error return, a
// panic (the under-test tripwire can refuse here if the filesystem changed
// between the legs, because its verdict reads live state), or runtime.Goexit.
//
// 🔴 A deferred release driven by a success flag, NOT recover-and-re-panic: with
// no recover the original panic value and stack reach the caller untouched, so
// the tripwire's text is not rewrapped and nothing can swallow it. releaseLo is
// idempotent, so a later caller-side release is harmless.
func acquireSecondLeg(vaultRoot, key string, releaseLo func() error) (release func() error, err error) {
	ok := false
	defer func() {
		if !ok {
			_ = releaseLo()
		}
	}()
	runPairLegHook()
	release, err = acquireByKey(vaultRoot, key)
	if err != nil {
		return nil, err
	}
	ok = true
	return release, nil
}

// pairLegHook, when a test sets it, runs between AcquirePair's two legs, so a
// test can change the filesystem at the one moment that matters instead of
// hoping for a race. Production never sets it, and nothing outside the package
// can: the setter lives in the package's tests.
var (
	pairLegHookMu sync.Mutex
	pairLegHook   func()
)

// runPairLegHook runs the hook when one is set; nil-safe.
func runPairLegHook() {
	pairLegHookMu.Lock()
	f := pairLegHook
	pairLegHookMu.Unlock()
	if f != nil {
		f()
	}
}

// TryAcquire is the NON-BLOCKING form of Acquire. It attempts an exclusive
// advisory lock without blocking: if another holder already has the lock it
// returns ok=false (and a nil release), leaving the caller to refuse rather than
// wait. err is non-nil only on a genuine failure (bad root, open failure, a
// syscall error other than "would block").
//
// This is the primitive the KG filename migration uses to demand EXCLUSIVE
// access before it starts a bulk rename/remove/prune: it refuses to run rather
// than block on, or silently race, a concurrent writer.
//
// PLATFORM: this excludes on BOTH platforms. Windows is no longer a no-op stub
// (ADR-003 amendment 2026-08-18): flock_windows.go takes a real LockFileEx
// byte-range lock, and contention surfaces as ERROR_LOCK_VIOLATION, which maps
// to ok=false exactly as unix EWOULDBLOCK does. A caller that refuses on
// ok=false refuses for the same reason everywhere.
func TryAcquire(vaultRoot, targetAbsPath string) (release func() error, ok bool, err error) {
	f, gcRelease, err := openLockFile(vaultRoot, canonicalKey(targetAbsPath))
	if err != nil {
		return nil, false, err
	}
	got, err := flockTryExclusive(f)
	if err != nil {
		_ = gcRelease()
		f.Close()
		return nil, false, fmt.Errorf("vaultlock: try acquire lock: %w", err)
	}
	if !got {
		_ = gcRelease()
		f.Close()
		return nil, false, nil
	}
	_ = gcRelease()
	return releaser(f), true, nil
}

// TryAcquireFile is TryAcquire on a lock file the caller names: lockPath
// itself, created if needed, not a hashed sidecar under a vault's .vp-locks/.
// It is for a lock that must exist before there is any vault to hold it (a
// clone, whose vault does not exist yet). The file is left in place on
// release: removing a lock file while another process may have it open would
// let two holders lock two different files.
func TryAcquireFile(lockPath string) (release func() error, ok bool, err error) {
	surface.GuardTestPathWrite(absOrEmpty(lockPath)) // first statement: nothing is held or created yet
	if !filepath.IsAbs(lockPath) {
		return nil, false, fmt.Errorf("vaultlock: lock path must be absolute, got %q", lockPath)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, fmt.Errorf("vaultlock: open lock file: %w", err)
	}
	got, err := flockTryExclusive(f)
	if err != nil {
		f.Close()
		return nil, false, fmt.Errorf("vaultlock: try acquire lock: %w", err)
	}
	if !got {
		f.Close()
		return nil, false, nil
	}
	return releaser(f), true, nil
}

// AcquireWithTimeout is the bounded-wait form of Acquire: it polls for the
// exclusive lock (via the same non-blocking primitive TryAcquire uses) and
// gives up with ErrLockWaitTimeout once timeout has elapsed, instead of
// blocking indefinitely like Acquire. Use it wherever a stuck lock-holder
// (e.g., a hung network download performed while holding the lock) must not
// be allowed to starve every other waiter for however long the holder itself
// takes to time out or hang.
//
// A zero or negative timeout tries exactly once and then returns
// ErrLockWaitTimeout. (AcquireFileWithTimeout differs: there a negative
// timeout waits until its ctx is done.)
func AcquireWithTimeout(vaultRoot, targetAbsPath string, timeout time.Duration) (release func() error, err error) {
	f, gcRelease, err := openLockFile(vaultRoot, canonicalKey(targetAbsPath))
	if err != nil {
		return nil, err
	}
	// The shared loop reads a negative timeout as "never expires"; this
	// function has always meant "try once", so clamp it.
	if timeout < 0 {
		timeout = 0
	}
	// The .gc hold MUST span the WHOLE poll: this opened the sidecar fd and will
	// keep retrying flock on it across 50ms sleeps, so the open→flock window is the
	// entire loop, not just the first attempt. pollExclusive releases gcRelease on
	// whichever way it exits.
	return pollExclusive(context.Background(), f, gcRelease, timeout, targetAbsPath)
}

// AcquireFileWithTimeout is AcquireWithTimeout on a lock file the caller
// names: lockPath itself, as TryAcquireFile opens it, not a hashed sidecar
// under a vault's .vp-locks/. The parent directory must exist; the file is
// created if needed and left in place on release.
//
// It waits until whichever comes first:
//   - the lock is taken;
//   - timeout elapses: ErrLockWaitTimeout. A zero timeout tries exactly once,
//     and a negative one never expires;
//   - ctx is done: ctx's error (errors.Is(err, context.Canceled) or
//     DeadlineExceeded). A ctx that is already done returns without trying.
//
// The ingester and the rebuild pass a negative timeout and bound the wait by
// ctx; searches pass a finite timeout and skip their write when it expires.
func AcquireFileWithTimeout(ctx context.Context, lockPath string, timeout time.Duration) (release func() error, err error) {
	surface.GuardTestPathWrite(absOrEmpty(lockPath)) // first statement: nothing is held or created yet
	if !filepath.IsAbs(lockPath) {
		return nil, fmt.Errorf("vaultlock: lock path must be absolute, got %q", lockPath)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("vaultlock: open lock file: %w", err)
	}
	// Named-path opener: lockPath is NOT a <vaultRoot>/.vp-locks hashed sidecar
	// (it is the clone lock, or palace/.local/locks/), so it is OUT of GC's sweep
	// scope and takes no .gc coordination — gcRelease is nil.
	return pollExclusive(ctx, f, nil, timeout, lockPath)
}

// waitHook, when a test sets it with SetWaitHook, runs each time
// pollExclusive finds the lock held and is about to wait.
var (
	waitHookMu sync.Mutex
	waitHook   func()
)

// SetWaitHook installs f to run each time a timed acquire (AcquireWithTimeout,
// AcquireFileWithTimeout) finds its lock held and is about to wait, and returns
// a function that restores the previous hook. A TEST SEAM, for tests in other
// packages too: it lets a test act while a waiter is known to be waiting,
// instead of sleeping and hoping. Production never sets it.
func SetWaitHook(f func()) (restore func()) {
	waitHookMu.Lock()
	prev := waitHook
	waitHook = f
	waitHookMu.Unlock()
	return func() {
		waitHookMu.Lock()
		waitHook = prev
		waitHookMu.Unlock()
	}
}

// pollExclusive is the one poll loop behind every timed acquire. It takes the
// lock on f, which it owns: on any failure it closes f. ctx is checked before
// every attempt, so a cancelled caller never takes the lock, and a cancel is
// noticed during the wait, not only at the next attempt. A negative timeout
// never expires; what names the lock in a timeout error.
// pollExclusive takes the exclusive lock on f. gcRelease, when non-nil, is the
// .gc shared-coordination release for a <vaultRoot>/.vp-locks sidecar: it is held
// across the ENTIRE poll (the open→flock window is the whole loop here, not a
// single attempt) and released on whichever way this returns — success, timeout,
// ctx cancellation, or error. A named-path caller (out of GC scope) passes nil.
func pollExclusive(ctx context.Context, f *os.File, gcRelease func() error, timeout time.Duration, what string) (func() error, error) {
	releaseGC := func() {
		if gcRelease != nil {
			_ = gcRelease()
		}
	}
	deadline := time.Now().Add(timeout)
	const pollInterval = 50 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			releaseGC()
			f.Close()
			return nil, err
		}
		ok, err := flockTryExclusive(f)
		if err != nil {
			releaseGC()
			f.Close()
			return nil, fmt.Errorf("vaultlock: try acquire lock: %w", err)
		}
		if ok {
			releaseGC()
			return releaser(f), nil
		}
		if timeout >= 0 && !time.Now().Before(deadline) {
			releaseGC()
			f.Close()
			return nil, fmt.Errorf("%w: %s after %s", ErrLockWaitTimeout, what, timeout)
		}
		waitHookMu.Lock()
		hook := waitHook
		waitHookMu.Unlock()
		if hook != nil {
			hook()
		}
		t := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
}

// gcCoordName is the fixed name of the .vp-locks GC coordination lock file. It
// deliberately has NO .lock suffix so the GC sweep's "*.lock" enumeration never
// treats it as a sweepable sidecar, and so it can never collide with a
// <sha256(key)>.lock sidecar name (ADR-003 amendment 2026-10-27).
const gcCoordName = ".gc"

// gcLockPath is the absolute path of the .vp-locks/.gc coordination lock.
func gcLockPath(vaultRoot string) string {
	return filepath.Join(vaultRoot, ".vp-locks", gcCoordName)
}

// acquireGCShared opens and SHARED-locks the .vp-locks/.gc coordination file,
// blocking until it is available. Every writer takes this across its sidecar's
// open→flock window; a GC sweep takes the same file EXCLUSIVE, so while GC holds
// it no writer can be mid open→flock, and while any writer holds it shared GC's
// non-blocking exclusive poll fails and aborts (ADR-003 amendment 2026-10-27).
//
// 🔴 NEVER convert this shared lock to exclusive on the same fd: flock promotion
// drops-then-reacquires (a visible window), and Windows LockFileEx refuses the
// in-place upgrade with ERROR_LOCK_VIOLATION. Close and reopen, or use a distinct
// fd.
func acquireGCShared(vaultRoot string) (release func() error, err error) {
	// THE SEAT FOR EVERY ACQUIRE/TRY/TIMED/HELD/PAIR ENTRY: the first effect of
	// each is this function's MkdirAll of <root>/.vp-locks, so refusing here, as
	// the first statement, is before anything exists or is held.
	surface.GuardTestPathWrite(lockDirPath(vaultRoot))
	if vaultRoot == "" {
		return nil, fmt.Errorf("vaultlock: vaultRoot must not be empty")
	}
	if !filepath.IsAbs(vaultRoot) {
		return nil, fmt.Errorf("vaultlock: vaultRoot must be absolute, got %q", vaultRoot)
	}
	if err := os.MkdirAll(lockDirPath(vaultRoot), 0o755); err != nil { // the identical expression the seat judged
		return nil, fmt.Errorf("vaultlock: create lock dir: %w", err)
	}
	f, err := os.OpenFile(gcLockPath(vaultRoot), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("vaultlock: open gc coordination lock: %w", err)
	}
	if err := flockShared(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("vaultlock: acquire gc coordination (shared): %w", err)
	}
	return releaser(f), nil
}

// openLockFile takes the .gc coordination lock SHARED and opens (creating if
// needed) the sidecar named by key. It returns the open sidecar file AND a
// gcRelease the caller MUST call AFTER its per-path flock succeeds (or on any
// failure path) — the shared .gc hold spans the open→flock window so a GC sweep
// cannot unlink the sidecar between the open and the flock.
//
// It takes the KEY, not the path, because AcquirePair must compute each key
// once: the value that orders the pair has to be the value that names the
// sidecar, or the order and the lock identity could disagree. NO key is exempt —
// the vault root's own key takes .gc shared like every other.
func openLockFile(vaultRoot, key string) (f *os.File, gcRelease func() error, err error) {
	gcRelease, err = acquireGCShared(vaultRoot)
	if err != nil {
		return nil, nil, err
	}
	f, err = openLockFileNoGC(vaultRoot, key)
	if err != nil {
		_ = gcRelease()
		return nil, nil, err
	}
	// Test-only seam: the sidecar is open, .gc is held SHARED, the caller's flock
	// has not been taken yet — the exact open→flock window the GC protocol guards.
	// Nil in production (only package tests assign it): one nil-check, no change to
	// lock order, error paths or return values.
	if h := testHookAfterSidecarOpen; h != nil {
		h(key, f)
	}
	return f, gcRelease, nil
}

// testHookAfterSidecarOpen, when non-nil, runs inside openLockFile after the
// sidecar is opened and before it returns to the flock. It is assigned only from
// _test.go and must neither panic nor take vaultlock locks (it runs with .gc held).
var testHookAfterSidecarOpen func(key string, f *os.File)

// lockDirPath is the lock directory a vaultRoot's sidecars live in, or "" when
// vaultRoot is empty or not absolute (the callers refuse those with an error, and
// surface.GuardTestPathWrite treats "" as nothing to judge: a relative path would
// otherwise be judged against the process cwd).
func lockDirPath(vaultRoot string) string {
	if vaultRoot == "" || !filepath.IsAbs(vaultRoot) {
		return ""
	}
	return filepath.Join(vaultRoot, ".vp-locks")
}

// lockFilePath is the sidecar path for key under vaultRoot ("" as lockDirPath).
// One source for the name, shared by the opener and AcquirePair's guards.
func lockFilePath(vaultRoot, key string) string {
	dir := lockDirPath(vaultRoot)
	if dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".lock")
}

// absOrEmpty returns p when it is absolute and "" otherwise, for the same reason
// as lockDirPath.
func absOrEmpty(p string) string {
	if !filepath.IsAbs(p) {
		return ""
	}
	return p
}

// openLockFileNoGC validates the root and opens (creating if needed) the sidecar
// lock file named by key. It performs NO locking and takes NO .gc coordination —
// it is the raw opener. The GC sweep is the one caller that opens a sidecar
// without .gc: it already holds .gc EXCLUSIVE, so taking .gc shared here would
// self-deadlock against its own exclusive hold.
//
// 🔴 IT CARRIES NO TRIPWIRE SEAT, ON PURPOSE. It runs after acquireGCShared has
// created .vp-locks/.gc and taken its shared flock, and openLockFile does not
// defer that release around a panic, so a panic seat here would strand the .gc
// flock. It is a private post-seat helper: its only non-test caller is
// openLockFile, which reaches it only after the seated acquireGCShared.
// TestFilesystemEffectsAreSeatedFirst re-proves that on every run.
func openLockFileNoGC(vaultRoot, key string) (*os.File, error) {
	if vaultRoot == "" {
		return nil, fmt.Errorf("vaultlock: vaultRoot must not be empty")
	}
	if !filepath.IsAbs(vaultRoot) {
		return nil, fmt.Errorf("vaultlock: vaultRoot must be absolute, got %q", vaultRoot)
	}

	lockDir := filepath.Join(vaultRoot, ".vp-locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		return nil, fmt.Errorf("vaultlock: create lock dir: %w", err)
	}

	sum := sha256.Sum256([]byte(key))
	lockName := hex.EncodeToString(sum[:]) + ".lock"
	lockPath := filepath.Join(lockDir, lockName)

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("vaultlock: open lock file: %w", err)
	}
	return f, nil
}

// releaser wraps f in the idempotent unlock-and-close release function shared by
// Acquire and TryAcquire.
func releaser(f *os.File) func() error {
	var once sync.Once
	return func() error {
		var rerr error
		once.Do(func() {
			uerr := funlock(f)
			cerr := f.Close()
			if uerr != nil {
				rerr = fmt.Errorf("vaultlock: release lock: %w", uerr)
				return
			}
			if cerr != nil {
				rerr = fmt.Errorf("vaultlock: close lock file: %w", cerr)
			}
		})
		return rerr
	}
}

// canonicalKey reduces targetAbsPath to a stable identity shared by every
// spelling of the same file: EvalSymlinks the path; if that fails, walk up to
// the deepest ancestor that EvalSymlinks can resolve and rejoin the missing
// remainder lexically. The walk continues only past ancestors that do not exist;
// any other error (EACCES, ENOTDIR) stops it at the lexical clean, as before,
// because guessing past an unreadable ancestor could name a different
// directory.
//
// So one file has one key whether or not its directories exist yet. The earlier
// rule resolved only the parent and otherwise fell back to a lexical clean; with
// the vault reached through a symlink and more than the leaf missing, that keyed
// the file by its unresolved spelling until its directory was created and by
// its resolved spelling afterwards — two sidecars for one file, so a holder of
// one did not exclude a holder of the other (task
// retire-racing-a-cross-project-move-duplicates-the-task).
//
// Keys are unchanged for every existing path and for every path whose parent
// exists. Only a path with a missing parent, reached through a symlinked vault
// root, gets a different key from the previous rule — and the previous rule
// already keyed that path inconsistently, so an old process and a new one side
// by side are no worse off than two old ones.
//
// RESIDUAL: a path component that is, or later becomes, a symlink — including
// an existing DANGLING symlink whose target is created later — can still move
// the key, because the walk passes over a component EvalSymlinks reports as
// not existing. vp creates no symlinks inside the vault; this needs a hand-made
// link.
func canonicalKey(targetAbsPath string) string {
	clean := filepath.Clean(targetAbsPath)
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		return real
	}
	tail := filepath.Base(clean)
	for dir := filepath.Dir(clean); ; dir = filepath.Dir(dir) {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(real, tail)
		}
		if !os.IsNotExist(err) || filepath.Dir(dir) == dir {
			return clean
		}
		tail = filepath.Join(filepath.Base(dir), tail)
	}
}

// CommitLockFree reports whether nobody holds the lock file at path, without
// waiting and without leaving it held: it opens the EXISTING file (never
// creating one: a missing file is free), tries an exclusive flock, and if it
// got the lock runs whileHeld (nil is fine; a test seam) and releases it at
// once. It is the index store's probe for "is the writer that left an
// append-in-flight marker still alive": the OS drops a dead process's flock, so
// a free lock means no live holder.
//
// The lock is held for microseconds, so it is a leaf: nothing is acquired while
// it is held. A writer polling for the lock (pollExclusive retries every 50 ms)
// is delayed by at most one poll; a writer that tries exactly once (zero
// timeout) can lose that one attempt.
func CommitLockFree(path string, whileHeld func()) (free bool, err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0) // NO O_CREATE: a probe never makes a lock file
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("vaultlock: open lock file for probe: %w", err)
	}
	got, ferr := flockTryExclusive(f)
	if ferr != nil {
		f.Close()
		return false, fmt.Errorf("vaultlock: probe lock: %w", ferr)
	}
	if !got {
		f.Close()
		return false, nil
	}
	if whileHeld != nil {
		whileHeld()
	}
	_ = funlock(f)
	return true, f.Close()
}
