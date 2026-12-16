// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package codexhook

import (
	"bytes"
	"crypto/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

func endOn(t *testing.T, v *storage.Vault, cwd, source string, day time.Time) error {
	t.Helper()
	var out bytes.Buffer
	l := &recordingLauncher{out: &out}
	return ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_days", TranscriptPath: source, CWD: cwd}, v, "demo", &out,
		Options{Launch: l.launch, Now: func() time.Time { return day }})
}

// T13: two SessionEnd events for one session on different calendar days leave ONE
// archive (a daemon restart fires SessionEnd for a still-live session), and a
// grown source replaces it in place.
func TestSessionEndTwoDaysLeaveOneArchive(t *testing.T) {
	root := t.TempDir()
	testutil.InitProject(t, root, "demo")
	v := storage.NewVault(root)
	cwd := markedCwd(t, "demo")
	source := writeTranscript(t, []byte("{\"a\":1}\n"))
	d1 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	d2 := d1.AddDate(0, 0, 3)
	if err := endOn(t, v, cwd, source, d1); err != nil {
		t.Fatal(err)
	}
	if err := endOn(t, v, cwd, source, d2); err != nil {
		t.Fatal(err)
	}
	entries, err := archive.ListEntries(root, "demo")
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %d (%v), want 1 after an unchanged later-day SessionEnd", len(entries), err)
	}
	if err := os.WriteFile(source, []byte("{\"a\":1}\n{\"b\":2}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := endOn(t, v, cwd, source, d2.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	entries, _ = archive.ListEntries(root, "demo")
	if len(entries) != 1 || !strings.Contains(entries[0].ManifestPath, "2026-12-10-thr_days") {
		t.Fatalf("entries = %+v, want the single first-day archive", entries)
	}
}

// T21: a nil Options.Now leaves CreateOptions.Now zero (production keeps time.Now()).
func TestSessionEndNilNowKeepsTheWallClock(t *testing.T) {
	root := t.TempDir()
	testutil.InitProject(t, root, "demo")
	v := storage.NewVault(root)
	cwd := markedCwd(t, "demo")
	source := writeTranscript(t, []byte("{\"a\":1}\n"))
	var out bytes.Buffer
	l := &recordingLauncher{out: &out}
	if err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "thr_wall", TranscriptPath: source, CWD: cwd}, v, "demo", &out, Options{Launch: l.launch}); err != nil {
		t.Fatal(err)
	}
	entries, _ := archive.ListEntries(root, "demo")
	today := v.CalendarDay(time.Now())
	if len(entries) != 1 || !strings.Contains(entries[0].ManifestPath, today+"-thr_wall") {
		t.Fatalf("entries = %+v, want a %s-named archive", entries, today)
	}
}

// Pass-3 item 3: a ceiling-sized NON-superset capture (stage, preserve, install)
// through ProcessSessionEnd, timed against the 2.6 s budget. Opt-in because it
// writes ~36 MiB and its wall-clock is a property of the host:
// VP_MEASURE_CEILING=1 go test ./internal/codexhook -run CeilingNonSuperset -v
func TestSessionEndCeilingNonSupersetWithinBudget(t *testing.T) {
	if os.Getenv("VP_MEASURE_CEILING") == "" {
		t.Skip("set VP_MEASURE_CEILING=1 to measure")
	}
	root := t.TempDir()
	testutil.InitProject(t, root, "demo")
	v := storage.NewVault(root)
	cwd := markedCwd(t, "demo")
	rnd := func(n int) []byte {
		b := make([]byte, n)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	source := writeTranscript(t, rnd(17<<20)) // incompressible: compressed ~ source, near the 18 MiB ceiling
	d1 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)
	if err := endOn(t, v, cwd, source, d1); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, rnd(17<<20+512*1024), 0o600); err != nil { // not a superset
		t.Fatal(err)
	}
	start := time.Now()
	err := endOn(t, v, cwd, source, d1.AddDate(0, 0, 1))
	elapsed := time.Since(start)
	t.Logf("MEASURED ceiling-sized non-superset ProcessSessionEnd: %s (budget %s) err=%v", elapsed, sessionEndArchiveBudget, err)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed >= sessionEndArchiveBudget {
		t.Fatalf("took %s, over the %s budget", elapsed, sessionEndArchiveBudget)
	}
}
