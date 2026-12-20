// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package codexhook

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/capture"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// A daemon restart ends every live session of a project at once, so N SessionEnd
// hooks race for the sessions-directory lock. Every one must leave its archive,
// its receipt and the manifest back-link (codex-concurrent-sessionend-loses-receipt:
// a single-attempt try-lock left 1 of N).
func TestConcurrentSessionEndsEachGetReceiptAndLink(t *testing.T) {
	const n = 8
	root := t.TempDir()
	testutil.InitProject(t, root, "demo")
	v := storage.NewVault(root)
	cwd := markedCwd(t, "demo")

	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, n)
	launchers := make([]*recordingLauncher, n)
	began := time.Now()
	for i := 0; i < n; i++ {
		path := writeTranscript(t, []byte(fmt.Sprintf("{\"i\":%d}\n", i)))
		id := fmt.Sprintf("thr_conc_%d", i)
		var out bytes.Buffer
		launchers[i] = &recordingLauncher{out: &out}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = ProcessSessionEnd(nil, SessionEndEvent{SessionID: id, TranscriptPath: path, CWD: cwd}, v, "demo", &out,
				Options{Launch: launchers[i].launch})
		}()
	}
	close(start)
	wg.Wait()
	if elapsed := time.Since(began); elapsed >= 3*time.Second {
		t.Fatalf("%d concurrent hooks took %s, over the 3 s ceiling", n, elapsed)
	}
	failed := 0
	for _, e := range errs {
		if e != nil {
			failed++
		}
	}
	entries, err := archive.ListEntries(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := v.ListSessions("demo", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]storage.SessionMeta{}
	for _, r := range rows {
		if r.SessionKeySource == storage.KeySourceCaller && r.ArchiveSessionIDSource == storage.ArchiveIDSourceCodexSessionEnd {
			byID[r.ArchiveSessionID] = r
		}
	}
	linked := 0
	for _, e := range entries {
		if note := e.Manifest.VaultRelSessionNote; note != "" && byID[e.Manifest.SessionID].NotePath == note {
			linked++
		}
	}
	if len(entries) != n || linked != n || len(byID) != n || failed != 0 {
		t.Fatalf("archives=%d back-linked=%d receipts=%d hook-errors=%d; want %d,%d,%d,0", len(entries), linked, len(byID), failed, n, n, n)
	}
}

// slowReceipt replaces the receipt writer for a test: every attempt sleeps d,
// counts itself, and fails with the sessions-directory lock error until
// succeedAfter attempts have been made (0 = never), then runs the real writer.
func slowReceipt(t *testing.T, d time.Duration, succeedAfter int) *int {
	t.Helper()
	old := writeReceipt
	calls := 0
	var mu sync.Mutex
	writeReceipt = func(v *storage.Vault, project, id, manifest string) (storage.SessionRef, []string, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		time.Sleep(d)
		if succeedAfter > 0 && n > succeedAfter {
			return capture.WriteCodexArchiveReceipt(v, project, id, manifest)
		}
		return storage.SessionRef{}, nil, fmt.Errorf("%w: seam", storage.ErrSessionsDirLocked)
	}
	t.Cleanup(func() { writeReceipt = old })
	return &calls
}

func shrinkBudget(t *testing.T, d time.Duration) {
	t.Helper()
	old := archiveBudget
	archiveBudget = d
	t.Cleanup(func() { archiveBudget = old })
}

// R4: a slow attempt must not push the hook past its ceiling, no attempt the
// remaining budget cannot cover is started, and the child is still handed the
// session correctly.
func TestSessionEndHonoursTheCeilingWhenAnAttemptIsSlow(t *testing.T) {
	const budget = 600 * time.Millisecond
	const slack = 250 * time.Millisecond
	cases := []struct {
		name         string
		attemptTime  time.Duration
		wantAttempts int
	}{
		// The budget expires DURING the first attempt: that one is unconditional,
		// and nothing follows it.
		{"budget expires inside the first attempt", 900 * time.Millisecond, 1},
		// 300 ms in, ~295 ms remain, under 2 x 300 ms: not admitted.
		{"the remaining budget cannot cover a second attempt", 300 * time.Millisecond, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testutil.InitProject(t, root, "demo")
			v := storage.NewVault(root)
			cwd := markedCwd(t, "demo")
			shrinkBudget(t, budget)
			calls := slowReceipt(t, tc.attemptTime, 0)
			var out bytes.Buffer
			l := &recordingLauncher{out: &out}
			start := time.Now()
			err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_slow", TranscriptPath: writeTranscript(t, []byte("x")), CWD: cwd}, v, "demo", &out,
				Options{Launch: l.launch})
			elapsed := time.Since(start)
			if err == nil || !errors.Is(err, storage.ErrSessionsDirLocked) {
				t.Fatalf("err = %v, want the receipt failure", err)
			}
			if *calls != tc.wantAttempts {
				t.Errorf("%d receipt attempts, want %d (an attempt the budget cannot cover must not start)", *calls, tc.wantAttempts)
			}
			limit := budget + slack
			if tc.attemptTime > budget {
				limit = tc.attemptTime + slack
			}
			if elapsed > limit {
				t.Errorf("took %s, want within %s", elapsed, limit)
			}
			if l.calls != 1 || slices.Contains(l.args, "--commit-only") || !slices.Contains(l.args, "--first") || !slices.Contains(l.args, "--receipt-manifest") {
				t.Fatalf("hand-off wrong: calls=%d args=%v", l.calls, l.args)
			}
			man := valueAfter(l.args, "--receipt-manifest")
			if !slices.Contains(ownedFlagValues(l.args), man) {
				t.Errorf("--receipt-manifest %q is not among --owned %v", man, ownedFlagValues(l.args))
			}
		})
	}
	t.Run("fast retries are admitted and close the receipt without a hand-off", func(t *testing.T) {
		root := t.TempDir()
		testutil.InitProject(t, root, "demo")
		v := storage.NewVault(root)
		cwd := markedCwd(t, "demo")
		calls := slowReceipt(t, time.Millisecond, 3)
		var out bytes.Buffer
		l := &recordingLauncher{out: &out}
		if err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_fast", TranscriptPath: writeTranscript(t, []byte("x")), CWD: cwd}, v, "demo", &out,
			Options{Launch: l.launch}); err != nil {
			t.Fatal(err)
		}
		if *calls != 4 {
			t.Errorf("%d attempts, want the 4th to succeed", *calls)
		}
		if slices.Contains(l.args, "--receipt-manifest") {
			t.Errorf("a receipt that closed in the hook must not hand off: %v", l.args)
		}
	})
}

// valueAfter returns the argument following flag.
func valueAfter(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

// Code-review BLOCKER 1: when the archive step itself spends the hook's budget,
// the receipt is not attempted, and it must still be handed to the child. This
// branch used to launch a bare --commit-only child, so the receipt was neither
// attempted nor handed off and was lost.
func TestSessionEndHandsTheReceiptOffWhenTheArchiveSpentTheBudget(t *testing.T) {
	root := t.TempDir()
	testutil.InitProject(t, root, "demo")
	v := storage.NewVault(root)
	cwd := markedCwd(t, "demo")
	shrinkBudget(t, 150*time.Millisecond)
	oldAfter := afterArchive
	afterArchive = func() { time.Sleep(250 * time.Millisecond) }
	t.Cleanup(func() { afterArchive = oldAfter })
	attempts := 0
	oldWrite := writeReceipt
	writeReceipt = func(*storage.Vault, string, string, string) (storage.SessionRef, []string, error) {
		attempts++
		return storage.SessionRef{}, nil, errors.New("must not be attempted with the budget spent")
	}
	t.Cleanup(func() { writeReceipt = oldWrite })

	var out bytes.Buffer
	l := &recordingLauncher{out: &out}
	err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_spent", TranscriptPath: writeTranscript(t, []byte("x")), CWD: cwd}, v, "demo", &out,
		Options{Launch: l.launch})
	if err == nil {
		t.Fatal("an unfinished receipt must still return its error")
	}
	if attempts != 0 {
		t.Errorf("%d receipt attempts with the budget already spent, want 0", attempts)
	}
	if l.calls != 1 || slices.Contains(l.args, "--commit-only") || !slices.Contains(l.args, "--first") || !slices.Contains(l.args, "--receipt-manifest") {
		t.Fatalf("hand-off wrong: calls=%d args=%v", l.calls, l.args)
	}
	man := valueAfter(l.args, "--receipt-manifest")
	owned := ownedFlagValues(l.args)
	var blob bool
	for _, o := range owned {
		blob = blob || (len(o) > 10 && o[len(o)-10:] == ".jsonl.zst")
	}
	if !slices.Contains(owned, man) || !blob {
		t.Errorf("--owned = %v, want the manifest %q and the blob", owned, man)
	}
}
