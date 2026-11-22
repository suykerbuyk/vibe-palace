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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Every test here uses temp vault roots only: the package is RunHermetic, and the
// ambient-vault tripwire (TestAmbientGuard_*) covers the entry points.

const (
	oldAge   = 48 * time.Hour
	minAge20 = 20 * time.Hour
)

// nameN is the n-th synthetic sidecar name: valid hashed shape, lexical order == n.
func nameN(n int) string { return fmt.Sprintf("%064x.lock", n) }

func lockDirOf(root string) string { return filepath.Join(root, ".vp-locks") }

// mkSidecar creates <root>/.vp-locks/<name> with mtime now-age.
func mkSidecar(t *testing.T, root, name string, age time.Duration) string {
	t.Helper()
	if err := os.MkdirAll(lockDirOf(root), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	p := filepath.Join(lockDirOf(root), name)
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatalf("seed %s: %v", name, err)
	}
	ts := time.Now().Add(-age)
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatalf("chtimes %s: %v", name, err)
	}
	return p
}

// holdSidecar takes a genuine exclusive flock on an existing sidecar until cleanup.
func holdSidecar(t *testing.T, path string) {
	t.Helper()
	ok, closeFn, err := flockTryExclusiveFile(path)
	if err != nil || !ok {
		t.Fatalf("hold %s: ok=%v err=%v", filepath.Base(path), ok, err)
	}
	t.Cleanup(func() { _ = closeFn() })
}

func backdate(t *testing.T, path string, age time.Duration) {
	t.Helper()
	ts := time.Now().Add(-age)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatalf("backdate: %v", err)
	}
}

type traceLog struct {
	mu sync.Mutex
	ev []string
}

func (l *traceLog) add(ev, name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ev = append(l.ev, strings.TrimSpace(ev+" "+name))
}

func (l *traceLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ev...)
}

// assertProbeAndUnlinkInsideHolds checks the safety shape of a single pass's trace:
// every probe/unlink lies between a hold-start and its hold-end, and every unlink
// is preceded by a probe of the same name in the same hold.
func assertProbeAndUnlinkInsideHolds(t *testing.T, ev []string) {
	t.Helper()
	inHold := false
	probed := map[string]bool{}
	for _, e := range ev {
		kind, name, _ := strings.Cut(e, " ")
		switch kind {
		case "hold-start":
			if inHold {
				t.Fatalf("nested hold-start in %v", ev)
			}
			inHold = true
			probed = map[string]bool{}
		case "hold-end":
			if !inHold {
				t.Fatalf("hold-end without hold-start in %v", ev)
			}
			inHold = false
		case "probe":
			if !inHold {
				t.Fatalf("probe %s outside an exclusive hold: %v", name, ev)
			}
			probed[name] = true
		case "unlink":
			if !inHold {
				t.Fatalf("unlink %s outside an exclusive hold: %v", name, ev)
			}
			if !probed[name] {
				t.Fatalf("unlink %s with no preceding probe in the same hold: %v", name, ev)
			}
		}
	}
	if inHold {
		t.Fatalf("hold never ended: %v", ev)
	}
}

// liveTrace returns a trace function that records into log AND, at every probe,
// unlink and cursor commit/skip, checks the REAL lock state: .gc must actually be held exclusive at that
// instant (a fresh shared try on it must fail). The recorded events alone only
// show where the code claims its hold starts and ends.
func liveTrace(t *testing.T, root string, log *traceLog) func(ev, name string) {
	return func(ev, name string) {
		log.add(ev, name)
		if (ev == "probe" || ev == "unlink" || strings.HasPrefix(ev, "cursor-")) && gcSharedAvailable(t, root) {
			t.Errorf("%s %s ran while .gc was NOT held exclusive", ev, name)
		}
	}
}

func removedSet(rep SweepReport) map[string]bool {
	m := map[string]bool{}
	for _, n := range rep.Removed() {
		m[n] = true
	}
	return m
}

// TestAutoSweepHeldSidecarSurvives is the done-definition proof: an OLD sidecar
// whose lock a live writer holds is never removed by an auto-style pass, its inode
// is never replaced, and it is removed once the holder lets go.
func TestAutoSweepHeldSidecarSurvives(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "live.md")
	release, err := Acquire(root, target)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	held := lockFilePath(root, canonicalKey(target))
	backdate(t, held, oldAge)
	before, _ := os.Stat(held)

	rep, err := sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout, BatchSize: 1})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(rep.Removed()) != 0 {
		t.Fatalf("removed %v while the sidecar was held", rep.Removed())
	}
	kept := false
	for _, e := range rep.Entries {
		if e.Name == filepath.Base(held) && e.Verdict == "kept-held" {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("no kept-held verdict for the held sidecar: %+v", rep.Entries)
	}
	after, err := os.Stat(held)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("held sidecar inode changed or vanished: err=%v", err)
	}

	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	rep, err = sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout})
	if err != nil || !removedSet(rep)[filepath.Base(held)] {
		t.Fatalf("released sidecar not removed: err=%v rep=%+v", err, rep.Entries)
	}
}

func TestAutoSweepRemovesUnheldOld(t *testing.T) {
	root := t.TempDir()
	p := mkSidecar(t, root, nameN(1), oldAge)
	rep, err := sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout})
	if err != nil || !removedSet(rep)[nameN(1)] {
		t.Fatalf("not removed: err=%v rep=%+v", err, rep)
	}
	if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("file still present: %v", err)
	}
}

func TestAutoSweepKeepsYoung(t *testing.T) {
	root := t.TempDir()
	p := mkSidecar(t, root, nameN(1), time.Hour)
	rep, err := sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("young sidecar removed: %v", err)
	}
	if rep.Examined != 1 || len(rep.Entries) != 0 {
		t.Fatalf("want Examined=1 and no entries, got Examined=%d entries=%+v", rep.Examined, rep.Entries)
	}
}

// gcSharedAvailable reports whether .gc can be taken SHARED right now, i.e. no
// exclusive hold is in force.
func gcSharedAvailable(t *testing.T, root string) bool {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(lockDirOf(root), gcCoordName), os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open .gc: %v", err)
	}
	defer f.Close()
	ok, err := flockTryShared(f)
	if err != nil {
		t.Fatalf("flockTryShared: %v", err)
	}
	if ok {
		_ = funlock(f)
	}
	return ok
}

func TestAutoSweepMaxPerPassAndBatching(t *testing.T) {
	root := t.TempDir()
	for i := 1; i <= 25; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	batches := 0
	rep, err := sweepDeadLocks(root, SweepOptions{
		MinAge: minAge20, AcquireTimeout: shortGCTimeout, BatchSize: 5, MaxPerPass: 12,
		afterBatch: func() {
			batches++
			if !gcSharedAvailable(t, root) {
				t.Error(".gc still held exclusive between batches: writers cannot drain")
			}
			// A brand-new writer gets in while the pass is between batches.
			done := make(chan struct{})
			go func() {
				if r, err := Acquire(root, filepath.Join(root, fmt.Sprintf("w%d.md", batches))); err == nil {
					_ = r()
				}
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("a writer did not complete between batches")
			}
		},
	})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if rep.Examined != 12 || !rep.Partial || !rep.Quiescent {
		t.Fatalf("Examined=%d Partial=%v Quiescent=%v; want 12/true/true", rep.Examined, rep.Partial, rep.Quiescent)
	}
	if rep.NextCursor != nameN(12) {
		t.Fatalf("NextCursor=%q want %q", rep.NextCursor, nameN(12))
	}
	if got := len(rep.Removed()); got != 12 {
		t.Fatalf("removed %d, want 12", got)
	}
	if batches != 2 {
		t.Fatalf("%d batch boundaries, want 2 (5+5+2)", batches)
	}
}

// TestAutoSweepCursorForwardProgress: more than MaxPerPass young and held entries
// sit AHEAD of eligible ones; without a cursor every pass would re-examine the
// same prefix forever. With it the eligible entries are reached.
func TestAutoSweepCursorForwardProgress(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 5; i++ {
		mkSidecar(t, root, nameN(i), time.Minute) // young
	}
	for i := 5; i < 10; i++ {
		holdSidecar(t, mkSidecar(t, root, nameN(i), oldAge)) // genuinely held
	}
	for i := 10; i < 30; i++ {
		mkSidecar(t, root, nameN(i), oldAge) // eligible
	}
	opts := func(cursor string) SweepOptions {
		return SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout, BatchSize: 5, MaxPerPass: 10, Cursor: cursor}
	}

	rep, err := sweepDeadLocks(root, opts(""))
	if err != nil || rep.Examined != 10 || len(rep.Removed()) != 0 || rep.NextCursor != nameN(9) || !rep.Partial {
		t.Fatalf("pass 1: err=%v Examined=%d removed=%v next=%q", err, rep.Examined, rep.Removed(), rep.NextCursor)
	}
	rep, err = sweepDeadLocks(root, opts(rep.NextCursor))
	if err != nil || len(rep.Removed()) != 10 || rep.NextCursor != nameN(19) {
		t.Fatalf("pass 2: err=%v removed=%d next=%q", err, len(rep.Removed()), rep.NextCursor)
	}
	rep, err = sweepDeadLocks(root, opts(rep.NextCursor))
	if err != nil || len(rep.Removed()) != 10 || rep.NextCursor != nameN(29) {
		t.Fatalf("pass 3: err=%v removed=%d next=%q", err, len(rep.Removed()), rep.NextCursor)
	}
	for i := 10; i < 30; i++ {
		if exists(filepath.Join(lockDirOf(root), nameN(i))) {
			t.Fatalf("eligible %s still present after 3 passes", nameN(i))
		}
	}
	for i := 0; i < 10; i++ {
		if !exists(filepath.Join(lockDirOf(root), nameN(i))) {
			t.Fatalf("young/held %s was removed", nameN(i))
		}
	}
	// Pass 4 covers the remaining 10 entries: the whole circle, so no cursor.
	rep, err = sweepDeadLocks(root, opts(rep.NextCursor))
	if err != nil || rep.Partial || rep.NextCursor != "" || rep.Examined != 10 {
		t.Fatalf("pass 4: err=%v partial=%v next=%q examined=%d", err, rep.Partial, rep.NextCursor, rep.Examined)
	}
}

func TestAutoSweepCursorSurvivesRemovedEntryAndInvalidCursor(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 6; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	// Cursor names an entry that does not exist: progress continues after it.
	rep, err := sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout, Cursor: nameN(2) + "x"})
	if err != nil || len(rep.Removed()) != 6 {
		t.Fatalf("invalid cursor must read as start: err=%v removed=%d", err, len(rep.Removed()))
	}
	for i := 0; i < 6; i++ {
		mkSidecar(t, root, nameN(i*2), oldAge)
	}
	rep, err = sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout, MaxPerPass: 2, Cursor: nameN(3)})
	if err != nil || rep.Examined != 2 || rep.NextCursor != nameN(6) {
		t.Fatalf("absent-cursor resume: err=%v examined=%d next=%q (names 4,6 follow 3)", err, rep.Examined, rep.NextCursor)
	}
}

func autoOpts(o SweepOptions) AutoOptions {
	o.MinAge, o.AcquireTimeout = minAge20, 200*time.Millisecond
	return AutoOptions{SweepOptions: o, MinInterval: 0}
}

func TestSweepDeadLocksIfDueRoundTripsCursorThroughMarker(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 20; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	marker := sweepMarkerPath(root)
	// A garbage marker body restarts at the beginning without error.
	if err := os.WriteFile(marker, []byte("garbage\x00\xff"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, ran, err := SweepDeadLocksIfDue(root, autoOpts(SweepOptions{MaxPerPass: 8}))
	if err != nil || !ran || len(rep.Removed()) != 8 {
		t.Fatalf("pass 1: ran=%v err=%v removed=%d", ran, err, len(rep.Removed()))
	}
	if got := readMarkerCursor(marker); got != nameN(7) {
		t.Fatalf("marker cursor %q, want %q", got, nameN(7))
	}
	rep, ran, err = SweepDeadLocksIfDue(root, autoOpts(SweepOptions{MaxPerPass: 8}))
	if err != nil || !ran || !removedSet(rep)[nameN(8)] || removedSet(rep)[nameN(0)] {
		t.Fatalf("pass 2 did not resume after the cursor: err=%v removed=%v", err, rep.Removed())
	}
	if got := readMarkerCursor(marker); got != nameN(15) {
		t.Fatalf("marker cursor %q, want %q", got, nameN(15))
	}
	_, _, err = SweepDeadLocksIfDue(root, autoOpts(SweepOptions{MaxPerPass: 8}))
	if err != nil {
		t.Fatal(err)
	}
	if got := readMarkerCursor(marker); got != "" {
		t.Fatalf("complete circle must clear the cursor, got %q", got)
	}
	if n := len(lockFiles(t, root)); n != 0 {
		t.Fatalf("%d sidecars left", n)
	}
}

// TestCursorCompareAndSetNoRegression forces the LATER cursor write first and the
// EARLIER partial pass's write last: the stored cursor must not regress.
func TestCursorCompareAndSetNoRegression(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 30; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	marker := sweepMarkerPath(root)
	log := &traceLog{}

	inBatch, release := make(chan struct{}), make(chan struct{})
	p1 := autoOpts(SweepOptions{MaxPerPass: 10, BatchSize: 5, trace: liveTrace(t, root, log)})
	p1.afterBatch = func() {
		close(inBatch)
		<-release
	}
	type result struct {
		rep SweepReport
		err error
	}
	p1done := make(chan result, 1)
	go func() {
		rep, _, err := SweepDeadLocksIfDue(root, p1)
		p1done <- result{rep, err}
	}()
	<-inBatch // P1 has read cursor "", run batch 1, and released .gc

	rep2, _, err := SweepDeadLocksIfDue(root, autoOpts(SweepOptions{MaxPerPass: 20, BatchSize: 5, trace: liveTrace(t, root, log)}))
	if err != nil || rep2.NextCursor == "" {
		t.Fatalf("P2: err=%v next=%q", err, rep2.NextCursor)
	}
	if got := readMarkerCursor(marker); got != rep2.NextCursor {
		t.Fatalf("after P2 marker cursor %q, want %q", got, rep2.NextCursor)
	}

	close(release)
	r1 := <-p1done
	if r1.err != nil || r1.rep.NextCursor != nameN(9) {
		t.Fatalf("P1: err=%v next=%q (its report is unaffected)", r1.err, r1.rep.NextCursor)
	}
	if got := readMarkerCursor(marker); got != rep2.NextCursor {
		t.Fatalf("marker cursor regressed to %q, want %q", got, rep2.NextCursor)
	}
	ev := log.snapshot()
	commit, skip := -1, -1
	for i, e := range ev {
		if strings.HasPrefix(e, "cursor-commit") && commit < 0 {
			commit = i
		}
		if strings.HasPrefix(e, "cursor-skip") {
			skip = i
		}
	}
	if commit < 0 || skip < 0 || commit > skip {
		t.Fatalf("want P2 cursor-commit before P1 cursor-skip, got %v", ev)
	}

	// The next pass starts after P2's cursor and finishes the directory.
	if _, _, err := SweepDeadLocksIfDue(root, autoOpts(SweepOptions{MaxPerPass: 20})); err != nil {
		t.Fatal(err)
	}
	if n := len(lockFiles(t, root)); n != 0 {
		t.Fatalf("%d sidecars left after the following pass", n)
	}
}

func TestCursorCompareAndSetVariants(t *testing.T) {
	t.Run("lost .gc writes no cursor and back-dates the marker", func(t *testing.T) {
		root := t.TempDir()
		for i := 0; i < 30; i++ {
			mkSidecar(t, root, nameN(i), oldAge)
		}
		marker := sweepMarkerPath(root)
		body := []byte("cursor=" + nameN(2) + "\n")
		if err := os.WriteFile(marker, body, 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(marker, old, old); err != nil {
			t.Fatal(err)
		}
		t0 := time.Now()
		var hold func() error
		o := AutoOptions{
			SweepOptions: SweepOptions{
				MinAge: minAge20, AcquireTimeout: 50 * time.Millisecond, BatchSize: 5, MaxPerPass: 20,
				now: func() time.Time { return t0 },
			},
			MinInterval: time.Hour, BusyRetry: 10 * time.Minute, MoreRetry: 5 * time.Minute,
		}
		o.afterBatch = func() {
			if hold == nil {
				r, err := acquireGCShared(root)
				if err != nil {
					t.Errorf("hold .gc shared: %v", err)
					return
				}
				hold = r
			}
		}
		rep, ran, err := SweepDeadLocksIfDue(root, o)
		if hold != nil {
			_ = hold()
		}
		if err != nil || !ran || !rep.Partial || !rep.Quiescent {
			t.Fatalf("ran=%v err=%v partial=%v quiescent=%v", ran, err, rep.Partial, rep.Quiescent)
		}
		got, _ := os.ReadFile(marker)
		if string(got) != string(body) {
			t.Fatalf("marker body changed on a pass that lost .gc: %q", got)
		}
		fi, _ := os.Stat(marker)
		want := t0.Add(-(time.Hour - 5*time.Minute))
		if d := fi.ModTime().Sub(want); d < -time.Millisecond || d > time.Millisecond {
			t.Fatalf("marker mtime %v, want %v (MoreRetry back-dating)", fi.ModTime(), want)
		}
	})
	t.Run("garbled stored cursor is read as empty and never rewritten invalid", func(t *testing.T) {
		root := t.TempDir()
		for i := 0; i < 12; i++ {
			mkSidecar(t, root, nameN(i), oldAge)
		}
		marker := sweepMarkerPath(root)
		if err := os.WriteFile(marker, []byte("cursor=ZZZ\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SweepDeadLocksIfDue(root, autoOpts(SweepOptions{MaxPerPass: 5})); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(marker)
		if c := parseMarkerCursor(b); c != nameN(4) {
			t.Fatalf("marker body %q: want a valid cursor %s", b, nameN(4))
		}
	})
}

// TestAutoSweepConcurrentCallersAreSafe: a burst of concurrent callers (the Stop
// hook of several panes at once) is safe: no error, no panic, held sidecars
// survive with the same inode, mutual exclusion holds even while the writers'
// own sidecar is being swept, the cursor chain is unbroken.
func TestAutoSweepConcurrentCallersAreSafe(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 300; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	heldPaths := make([]string, 0, 20)
	heldInodes := map[string]os.FileInfo{}
	for i := 1000; i < 1020; i++ {
		p := mkSidecar(t, root, nameN(i), oldAge)
		holdSidecar(t, p)
		fi, _ := os.Stat(p)
		heldPaths, heldInodes[p] = append(heldPaths, p), fi
	}
	// The writers' sidecar is old, so a sweep may legitimately unlink and the next
	// Acquire recreate it: the counter below is the split-inode detector.
	target := filepath.Join(root, "shared.md")
	wp := lockFilePath(root, canonicalKey(target))
	if err := os.MkdirAll(lockDirOf(root), 0o755); err != nil {
		t.Fatal(err)
	}
	mkSidecar(t, root, filepath.Base(wp), oldAge)

	log := &traceLog{}
	var counter, expected int64
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				rel, err := Acquire(root, target)
				if err != nil {
					t.Errorf("writer Acquire: %v", err)
					return
				}
				// Atomic load/store (not an atomic add): the flock orders these
				// but the race detector cannot see it, and a non-atomic
				// read-modify-write is exactly what exposes a lost update.
				v := atomic.LoadInt64(&counter)
				time.Sleep(50 * time.Microsecond)
				atomic.StoreInt64(&counter, v+1)
				atomic.AddInt64(&expected, 1)
				_ = rel()
			}
		}()
	}

	var swg sync.WaitGroup
	errs := make(chan error, 8)
	for c := 0; c < 8; c++ {
		swg.Add(1)
		go func() {
			defer swg.Done()
			for k := 0; k < 5; k++ {
				o := autoOpts(SweepOptions{MaxPerPass: 100, BatchSize: 20, trace: log.add})
				if _, _, err := SweepDeadLocksIfDue(root, o); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	swg.Wait()
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("caller returned an error: %v", err)
	}
	if c := atomic.LoadInt64(&counter); c != atomic.LoadInt64(&expected) {
		t.Fatalf("lost update: counter=%d expected=%d — two holders on two inodes", c, atomic.LoadInt64(&expected))
	}
	for _, p := range heldPaths {
		fi, err := os.Stat(p)
		if err != nil || !os.SameFile(fi, heldInodes[p]) {
			t.Fatalf("held sidecar %s lost or replaced: %v", filepath.Base(p), err)
		}
	}
	// Cursor chain: commits are serialized by .gc, so each commit's start must equal
	// the previous commit's next.
	prev := ""
	for _, e := range log.snapshot() {
		if !strings.HasPrefix(e, "cursor-commit ") {
			continue
		}
		start, next, _ := strings.Cut(strings.TrimPrefix(e, "cursor-commit "), ">")
		if start != prev {
			t.Fatalf("cursor chain broken: commit %q does not continue from %q", e, prev)
		}
		prev = next
	}
	// A sequential cleanup leaves only the held and young sidecars.
	for i := 0; i < 20; i++ {
		rep, _, err := SweepDeadLocksIfDue(root, autoOpts(SweepOptions{MaxPerPass: 100}))
		if err != nil {
			t.Fatal(err)
		}
		if !rep.Partial {
			break
		}
	}
	left := lockFiles(t, root)
	sort.Strings(left)
	for _, n := range left {
		isHeld := false
		for _, p := range heldPaths {
			if filepath.Base(p) == n {
				isHeld = true
			}
		}
		if !isHeld && n != filepath.Base(wp) {
			t.Errorf("unexpected survivor %s (not held, not the writers' young sidecar)", n)
		}
	}
}

// TestSweepInterleavesWithAcquirerAcrossBatchBoundary parks an acquirer between its
// sidecar open and its flock (the exact window .gc exists to protect) across a
// forced batch boundary and shows the sweep cannot remove or recreate the inode.
func TestSweepInterleavesWithAcquirerAcrossBatchBoundary(t *testing.T) {
	setup := func(t *testing.T) (root string, keys map[string]string, order []string) {
		root = t.TempDir()
		keys = map[string]string{} // sidecar name -> canonical key
		for _, n := range []string{"a.md", "b.md", "c.md"} {
			target := filepath.Join(root, n)
			name := seedDeadSidecar(t, root, target)
			backdate(t, filepath.Join(lockDirOf(root), name), oldAge)
			keys[name] = canonicalKey(target)
			order = append(order, name)
		}
		sort.Strings(order)
		return
	}
	park := func(t *testing.T, key string) (parked <-chan os.FileInfo, resume func()) {
		p, r := make(chan os.FileInfo, 1), make(chan struct{})
		testHookAfterSidecarOpen = func(k string, f *os.File) {
			if k != key {
				return
			}
			fi, _ := f.Stat()
			p <- fi
			<-r
		}
		t.Cleanup(func() { testHookAfterSidecarOpen = nil })
		return p, func() { close(r) }
	}

	t.Run("parked after batch 1", func(t *testing.T) {
		root, keys, order := setup(t)
		mid, last := order[1], order[2]
		parked, resume := park(t, keys[mid])
		log := &traceLog{}
		var acquired = make(chan func() error, 1)
		var parkedFI os.FileInfo
		opts := SweepOptions{MinAge: minAge20, AcquireTimeout: 150 * time.Millisecond, BatchSize: 1, trace: liveTrace(t, root, log)}
		first := true
		opts.afterBatch = func() {
			if !first {
				return
			}
			first = false
			go func() {
				rel, err := Acquire(root, targetFor(t, root, keys, mid))
				if err != nil {
					t.Errorf("A.Acquire: %v", err)
					acquired <- nil
					return
				}
				acquired <- rel
			}()
			select {
			case parkedFI = <-parked:
			case <-time.After(2 * time.Second):
				t.Error("acquirer never reached the open→flock seam")
			}
		}
		rep, err := sweepDeadLocks(root, opts)
		if err != nil {
			t.Fatalf("sweep: %v", err)
		}
		if !rep.Partial || !rep.Quiescent {
			t.Fatalf("batch 2 must lose .gc to the parked acquirer: partial=%v quiescent=%v", rep.Partial, rep.Quiescent)
		}
		if !exists(filepath.Join(lockDirOf(root), mid)) || !exists(filepath.Join(lockDirOf(root), last)) {
			t.Fatal("a sidecar was removed during the acquirer's window")
		}
		if exists(filepath.Join(lockDirOf(root), order[0])) {
			t.Fatal("batch 1 should have removed its sidecar")
		}
		if cur, err := os.Stat(filepath.Join(lockDirOf(root), mid)); err != nil || parkedFI == nil || !os.SameFile(parkedFI, cur) {
			t.Fatalf("parked acquirer's inode is not the live sidecar: %v", err)
		}
		assertProbeAndUnlinkInsideHolds(t, log.snapshot())

		resume()
		rel := <-acquired
		if rel == nil {
			t.FailNow()
		}
		rep2, err := sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout})
		if err != nil {
			t.Fatal(err)
		}
		heldOK := false
		for _, e := range rep2.Entries {
			if e.Name == mid && e.Verdict == "kept-held" {
				heldOK = true
			}
		}
		cur, err := os.Stat(filepath.Join(lockDirOf(root), mid))
		if !heldOK || err != nil || !os.SameFile(parkedFI, cur) {
			t.Fatalf("after resume the live holder must be kept-held on the same inode: held=%v err=%v", heldOK, err)
		}
		_ = rel()
		rep3, err := sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout})
		if err != nil || !removedSet(rep3)[mid] {
			t.Fatalf("released sidecar not removed: err=%v %+v", err, rep3.Entries)
		}
	})

	t.Run("parked before the pass", func(t *testing.T) {
		root, keys, order := setup(t)
		parked, resume := park(t, keys[order[1]])
		acquired := make(chan func() error, 1)
		go func() {
			rel, err := Acquire(root, targetFor(t, root, keys, order[1]))
			if err != nil {
				t.Errorf("A.Acquire: %v", err)
			}
			acquired <- rel
		}()
		select {
		case <-parked:
		case <-time.After(2 * time.Second):
			t.Fatal("acquirer never parked")
		}
		rep, err := sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: 100 * time.Millisecond, BatchSize: 1})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Quiescent || len(rep.Removed()) != 0 {
			t.Fatalf("first batch must be non-quiescent and remove nothing: %+v", rep)
		}
		for _, n := range order {
			if !exists(filepath.Join(lockDirOf(root), n)) {
				t.Fatalf("%s removed while an acquirer was between open and flock", n)
			}
		}
		resume()
		if rel := <-acquired; rel != nil {
			_ = rel()
		}
	})
}

// targetFor recovers the target path whose canonical key is keys[name].
func targetFor(t *testing.T, root string, keys map[string]string, name string) string {
	t.Helper()
	return keys[name]
}

func TestAutoSweepHoldMaxEndsBatch(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 12; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	var tick int64
	base := time.Now()
	clock := func() time.Time { return base.Add(time.Duration(atomic.AddInt64(&tick, 1)) * 10 * time.Millisecond) }
	boundaries := 0
	rep, err := sweepDeadLocks(root, SweepOptions{
		MinAge: minAge20, AcquireTimeout: shortGCTimeout, BatchSize: 100, HoldMax: 25 * time.Millisecond, now: clock,
		afterBatch: func() {
			boundaries++
			if !gcSharedAvailable(t, root) {
				t.Error(".gc not released at a HoldMax boundary")
			}
		},
	})
	if err != nil || len(rep.Removed()) != 12 || rep.Partial {
		t.Fatalf("err=%v removed=%d partial=%v", err, len(rep.Removed()), rep.Partial)
	}
	if boundaries < 2 {
		t.Fatalf("HoldMax never ended a batch early (boundaries=%d)", boundaries)
	}
}

func TestAutoSweepContentionNotAnError(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 6; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	hold, err := acquireGCShared(root)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := sweepDeadLocks(root, SweepOptions{MinAge: minAge20, AcquireTimeout: 50 * time.Millisecond, BatchSize: 2})
	_ = hold()
	if err != nil || rep.Quiescent || len(rep.Removed()) != 0 {
		t.Fatalf("busy: err=%v quiescent=%v removed=%v", err, rep.Quiescent, rep.Removed())
	}

	var h func() error
	rep, err = sweepDeadLocks(root, SweepOptions{
		MinAge: minAge20, AcquireTimeout: 50 * time.Millisecond, BatchSize: 2,
		afterBatch: func() {
			if h == nil {
				h, _ = acquireGCShared(root)
			}
		},
	})
	if h != nil {
		_ = h()
	}
	if err != nil || !rep.Partial || !rep.Quiescent || len(rep.Removed()) != 2 {
		t.Fatalf("mid-pass loss: err=%v partial=%v quiescent=%v removed=%v", err, rep.Partial, rep.Quiescent, rep.Removed())
	}
}

func TestSweepDeadLocksIfDueMarker(t *testing.T) {
	t.Run("absent lock dir: nothing created", func(t *testing.T) {
		root := t.TempDir()
		_, ran, err := SweepDeadLocksIfDue(root, autoOpts(SweepOptions{}))
		if err != nil || ran || exists(lockDirOf(root)) {
			t.Fatalf("ran=%v err=%v dirCreated=%v", ran, err, exists(lockDirOf(root)))
		}
	})
	t.Run("due and not due by marker mtime", func(t *testing.T) {
		root := t.TempDir()
		mkSidecar(t, root, nameN(1), oldAge)
		o := autoOpts(SweepOptions{})
		o.MinInterval = time.Hour
		if _, ran, err := SweepDeadLocksIfDue(root, o); err != nil || !ran {
			t.Fatalf("first: ran=%v err=%v", ran, err)
		}
		mkSidecar(t, root, nameN(2), oldAge)
		if _, ran, _ := SweepDeadLocksIfDue(root, o); ran {
			t.Fatal("second pass inside MinInterval must not run")
		}
		if !exists(filepath.Join(lockDirOf(root), nameN(2))) {
			t.Fatal("a not-due call removed something")
		}
		backdate(t, sweepMarkerPath(root), 2*time.Hour)
		if _, ran, _ := SweepDeadLocksIfDue(root, o); !ran {
			t.Fatal("a backdated marker must be due")
		}
		if !exists(sweepMarkerPath(root)) {
			t.Fatal("the sweep removed its own marker")
		}
		if exists(filepath.Join(lockDirOf(root), nameN(2))) {
			t.Fatal("due pass did not sweep")
		}
	})
	t.Run("busy back-dates by BusyRetry", func(t *testing.T) {
		root := t.TempDir()
		mkSidecar(t, root, nameN(1), oldAge)
		hold, _ := acquireGCShared(root)
		defer func() { _ = hold() }()
		t0 := time.Now()
		o := autoOpts(SweepOptions{now: func() time.Time { return t0 }, AcquireTimeout: 30 * time.Millisecond})
		o.MinInterval, o.BusyRetry = time.Hour, 10*time.Minute
		rep, ran, err := SweepDeadLocksIfDue(root, o)
		if err != nil || !ran || rep.Quiescent {
			t.Fatalf("ran=%v err=%v quiescent=%v", ran, err, rep.Quiescent)
		}
		fi, _ := os.Stat(sweepMarkerPath(root))
		want := t0.Add(-50 * time.Minute)
		if d := fi.ModTime().Sub(want); d < -time.Millisecond || d > time.Millisecond {
			t.Fatalf("marker mtime %v want %v", fi.ModTime(), want)
		}
	})
	t.Run("marker name is outside the sweep filter", func(t *testing.T) {
		if filepathExtIsLock(sweepMarkerName) || sweepMarkerName == gcCoordName {
			t.Fatalf("marker name %q would be enumerated or collide with .gc", sweepMarkerName)
		}
	})
}

func filepathExtIsLock(n string) bool { return filepath.Ext(n) == ".lock" }

func TestAmbientGuard_SweepDeadLocksIfDueRefusesAndCreatesNothing(t *testing.T) {
	ctl := t.TempDir()
	mkSidecar(t, ctl, nameN(1), oldAge)
	if msg := refused(func() { _, _, _ = SweepDeadLocksIfDue(ctl, autoOpts(SweepOptions{})) }); msg != "" {
		t.Fatalf("control panicked: %s", msg)
	}
	if !exists(sweepMarkerPath(ctl)) {
		t.Fatal("control did not write the marker: the row cannot discriminate")
	}
	amb := setAmbient(t)
	if err := os.MkdirAll(lockDirOf(amb), 0o755); err != nil {
		t.Fatal(err)
	}
	msg := refused(func() { _, _, _ = SweepDeadLocksIfDue(amb, autoOpts(SweepOptions{})) })
	if !strings.Contains(msg, "CONFIGURED vault") {
		t.Fatalf("no tripwire refusal, got %q", msg)
	}
	if exists(sweepMarkerPath(amb)) {
		t.Error("the marker was written in the ambient vault before the refusal")
	}
}

// TestAutoSweep20kHookPreset is the opt-in measurement of the hook preset against
// 20,000 old sidecars (VP_LOCKGC_MEASURE=1). It logs, never asserts on timing.
func TestAutoSweep20kHookPreset(t *testing.T) {
	if os.Getenv("VP_LOCKGC_MEASURE") == "" {
		t.Skip("set VP_LOCKGC_MEASURE=1 to run the 20k-sidecar hook-preset measurement")
	}
	root := t.TempDir()
	const n = 20000
	for i := 0; i < n; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	var holdStart time.Time
	var maxHold time.Duration
	trace := func(ev, _ string) {
		switch ev {
		case "hold-start":
			holdStart = time.Now()
		case "hold-end":
			if d := time.Since(holdStart); d > maxHold {
				maxHold = d
			}
		}
	}
	o := AutoOptions{
		SweepOptions: SweepOptions{
			// storage.AutoProfileHook
			AcquireTimeout: 100 * time.Millisecond, BatchSize: 200, HoldMax: 25 * time.Millisecond,
			MaxPerPass: 2000, Timeout: 250 * time.Millisecond, MinAge: DefaultSweepMinAge, trace: trace,
		},
		MinInterval: 0,
	}
	passes, total := 0, time.Duration(0)
	var worst time.Duration
	for len(lockFiles(t, root)) > 0 && passes < 100 {
		s := time.Now()
		if _, _, err := SweepDeadLocksIfDue(root, o); err != nil {
			t.Fatal(err)
		}
		d := time.Since(s)
		total += d
		if d > worst {
			worst = d
		}
		passes++
	}
	t.Logf("hook preset, %d old sidecars: %d passes, total %v, slowest pass %v, max single .gc hold %v, left %d",
		n, passes, total, worst, maxHold, len(lockFiles(t, root)))
}

// TestSweepPanicInsideHoldDoesNotStrandGC: a panic between hold-start and the
// explicit release must not leave .gc exclusive for the life of a process whose
// seat recovers and carries on (both seats do; `vp mcp` is long-lived).
func TestSweepPanicInsideHoldDoesNotStrandGC(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 3; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }() // the seat: recover and continue
		_, _ = sweepDeadLocks(root, SweepOptions{
			MinAge: minAge20, AcquireTimeout: shortGCTimeout,
			trace: func(ev, _ string) {
				if ev == "probe" {
					panic("boom inside the hold")
				}
			},
		})
	}()
	if !panicked {
		t.Fatal("the seam never panicked: the test proves nothing")
	}
	done := make(chan error, 1)
	go func() {
		rel, err := Acquire(root, filepath.Join(root, "after.md"))
		if err == nil {
			_ = rel()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Acquire after the recovered panic: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a panic inside the hold stranded .gc exclusive: a following Acquire blocked")
	}
	if !gcSharedAvailable(t, root) {
		t.Fatal(".gc still held exclusive after the recovered panic")
	}
}

// TestSweepLaterBatchAcquireErrorKeepsReport: a real filesystem error taking .gc
// on a LATER batch must return what earlier batches already removed, flagged
// Partial with a resume cursor, alongside the error.
func TestSweepLaterBatchAcquireErrorKeepsReport(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 6; i++ {
		mkSidecar(t, root, nameN(i), oldAge)
	}
	gc := filepath.Join(lockDirOf(root), gcCoordName)
	rep, err := sweepDeadLocks(root, SweepOptions{
		MinAge: minAge20, AcquireTimeout: shortGCTimeout, BatchSize: 2,
		afterBatch: func() {
			// Replace the coordination FILE with a directory: opening it O_RDWR now
			// fails with a real error (not the busy case).
			_ = os.Remove(gc)
			if err := os.Mkdir(gc, 0o755); err != nil {
				t.Errorf("mkdir .gc: %v", err)
			}
		},
	})
	if err == nil {
		t.Fatal("want the acquire error from batch 2, got nil")
	}
	if !rep.Partial || rep.NextCursor != nameN(1) {
		t.Fatalf("Partial=%v NextCursor=%q; want true and %q (last name of batch 1)", rep.Partial, rep.NextCursor, nameN(1))
	}
	got := removedSet(rep)
	if len(got) != 2 || !got[nameN(0)] || !got[nameN(1)] {
		t.Fatalf("report lost batch 1's removals: removed=%v", rep.Removed())
	}
	// Batch 0 failing is unchanged: an empty report with the error.
	root2 := t.TempDir()
	mkSidecar(t, root2, nameN(1), oldAge)
	if err := os.Mkdir(filepath.Join(lockDirOf(root2), gcCoordName), 0o755); err != nil {
		t.Fatal(err)
	}
	rep2, err2 := sweepDeadLocks(root2, SweepOptions{MinAge: minAge20, AcquireTimeout: shortGCTimeout, BatchSize: 1})
	if err2 == nil || rep2.Partial || len(rep2.Entries) != 0 {
		t.Fatalf("batch-0 error: err=%v partial=%v entries=%v; want an error and an empty report", err2, rep2.Partial, rep2.Entries)
	}
}
