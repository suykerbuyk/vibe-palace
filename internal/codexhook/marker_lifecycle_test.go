// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package codexhook

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// The marker lifecycle: a SessionEnd event is not proof the session ended (the
// Codex daemon sends it on every self-updater restart), so SessionEnd annotates
// the marker with ended_at and never deletes it; a brand-new session's first
// SessionStart removes only ended_at siblings; every mutation that depends on
// another marker's state runs under one per-checkout lock.
//
// Every assertion here is on ids (ReadSessionMarker), marker existence and
// ended_at, never on log lines. The helpers drive the REAL SessionStart handler
// and the REAL ProcessSessionEnd (archive included).

type markerState struct {
	exists bool
	ended  bool
}

func stateOf(t *testing.T, cwd, id string) markerState {
	t.Helper()
	raw, err := os.ReadFile(SessionMarkerPath(cwd, id))
	if os.IsNotExist(err) {
		return markerState{}
	}
	if err != nil {
		t.Fatal(err)
	}
	var d sessionMarker
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return markerState{exists: true, ended: d.EndedAt != nil}
}

func wantState(t *testing.T, cwd, id string, want markerState) {
	t.Helper()
	if got := stateOf(t, cwd, id); got != want {
		t.Fatalf("marker %s = %+v, want %+v", id, got, want)
	}
}

func wantRead(t *testing.T, cwd, want string) {
	t.Helper()
	if id, _ := ReadSessionMarker(cwd); id != want {
		t.Fatalf("ReadSessionMarker = %q, want %q", id, want)
	}
}

// shortBudgets shrinks both lock budgets for one test and restores the REAL
// defaults afterwards (never a hard-coded value).
func shortBudgets(t *testing.T, end, start time.Duration) {
	t.Helper()
	prevEnd, prevStart := markerLockBudget, markerStartLockBudget
	markerLockBudget, markerStartLockBudget = end, start
	t.Cleanup(func() { markerLockBudget, markerStartLockBudget = prevEnd, prevStart })
}

// setSeam installs a test seam and clears it when the test ends.
func setSeam(t *testing.T, seam *func(), f func()) {
	t.Helper()
	*seam = f
	t.Cleanup(func() { *seam = nil })
}

// lifecycle returns a project checkout (cwd), a temp vault, and helpers that
// drive the real handlers.
func lifecycle(t *testing.T) (cwd string, start func(id string), end func(id string)) {
	t.Helper()
	cwd = markedCwd(t, "demo")
	root := t.TempDir()
	testutil.InitProject(t, root, "demo")
	v := storage.NewVault(root)
	pinMarkerNow(t, time.Now())
	start = func(id string) {
		var out bytes.Buffer
		if err := HandleSessionStart(strings.NewReader(startEvent(cwd, id, "m")), &out); err != nil {
			t.Fatal(err)
		}
	}
	end = func(id string) { // through the real SessionEnd, archive included
		src := writeTranscript(t, []byte("{\"codex_record\":\"x\"}\n"))
		var out bytes.Buffer
		if err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: id, TranscriptPath: src, CWD: cwd}, v, "demo", &out, Options{}); err != nil {
			t.Fatal(err)
		}
	}
	return cwd, start, end
}

func goAsync(f func()) (wait func(), done <-chan struct{}) {
	var wg sync.WaitGroup
	ch := make(chan struct{})
	wg.Add(1)
	go func() { defer wg.Done(); f(); close(ch) }()
	return wg.Wait, ch
}

// awaitBlocked starts f on a goroutine and returns once vaultlock reports that
// the goroutine found the marker lock HELD and is about to wait: an explicit
// acknowledgement, with no sleeping. It fails at once if f finished without ever
// waiting (the critical section did not serialize it) and after 5 s of nothing.
func awaitBlocked(t *testing.T, f func()) (wait func()) {
	t.Helper()
	ack := make(chan struct{}, 8)
	restore := vaultlock.SetWaitHook(func() {
		select {
		case ack <- struct{}{}:
		default:
		}
	})
	t.Cleanup(restore)
	w, done := goAsync(f)
	select {
	case <-ack:
	case <-done:
		t.Fatal("the concurrent call completed without waiting on the marker lock: the lock does not serialize")
	case <-time.After(5 * time.Second):
		t.Fatal("the concurrent call neither waited nor finished within 5 s")
	}
	return w
}

func TestMarkerStartLockBudgetDefaultIsPinned(t *testing.T) {
	// 600 s is Codex's ceiling for a SessionStart hook, not a latency target:
	// the wait delays the user's first turn. Changing this is a decision.
	if defaultMarkerStartLockBudget != 2*time.Second {
		t.Fatalf("defaultMarkerStartLockBudget = %v, want 2s", defaultMarkerStartLockBudget)
	}
	if markerStartLockBudget != defaultMarkerStartLockBudget {
		t.Fatalf("markerStartLockBudget = %v, want the default %v (a test leaked its override)", markerStartLockBudget, defaultMarkerStartLockBudget)
	}
	if markerLockBudget != 500*time.Millisecond {
		t.Fatalf("markerLockBudget = %v, want 500ms (the SessionEnd hook ceiling is 3 s)", markerLockBudget)
	}
}

// T1: the incident. A SessionEnd (here the real handler, archive included) leaves
// the marker in place, so a later capture still derives the id.
func TestMarkerSurvivesSessionEndAndStillResolves(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("X")
	end("X")
	wantState(t, cwd, "X", markerState{exists: true, ended: true})
	wantRead(t, cwd, "X")
}

// T2: a real exit, then a new session within 24 h: the new id's first start
// removes the ended sibling and resolves.
func TestNewSessionSupersedesEndedSibling(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("X")
	end("X")
	start("Y")
	wantState(t, cwd, "X", markerState{})
	wantState(t, cwd, "Y", markerState{exists: true})
	wantRead(t, cwd, "Y")
}

// T3: two concurrent live sessions (no SessionEnd seen): nothing is removed and
// the reader stays ambiguous.
func TestNewSessionNeverRemovesUnendedSibling(t *testing.T) {
	cwd, start, _ := lifecycle(t)
	start("X")
	start("Y")
	wantState(t, cwd, "X", markerState{exists: true})
	wantState(t, cwd, "Y", markerState{exists: true})
	wantRead(t, cwd, "")
}

// T4: a restart of two concurrent sessions, then one re-fires: a re-fire is not a
// first start, so nothing is removed and the reader stays ambiguous.
func TestRefireDoesNotSupersedeAndClearsEnded(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("Y")
	start("Z")
	end("Y")
	end("Z")
	wantRead(t, cwd, "")
	start("Y")
	wantState(t, cwd, "Y", markerState{exists: true})
	wantState(t, cwd, "Z", markerState{exists: true, ended: true})
	wantRead(t, cwd, "")
}

// R1: X is ended; Y's first start has verified X is ended and is about to remove
// it; X re-fires at exactly that moment. Without the lock the re-fire completes
// inside the window and Y then removes the REFRESHED X, so X resolves as Y. With
// the lock the re-fire blocks, then re-creates X: both live, ambiguous, never Y.
func TestRaceReaperVsRefireNeverResolvesXAsY(t *testing.T) {
	cwd, start, end := lifecycle(t)
	shortBudgets(t, markerLockBudget, 3*time.Second)
	start("X")
	end("X")
	var waitG func()
	setSeam(t, &reapAfterCheckHook, func() {
		reapAfterCheckHook = nil
		waitG = awaitBlocked(t, func() { start("X") }) // X re-fires NOW and must block
	})
	start("Y")
	waitG()
	wantState(t, cwd, "Y", markerState{exists: true})
	wantState(t, cwd, "X", markerState{exists: true}) // re-created by the re-fire, un-ended
	wantRead(t, cwd, "")                              // ambiguous, never Y
}

// R2: the annotator has read X's marker; X's re-fire lands in the window. A lost
// update (a stale ended_at written over the fresh marker) would leave a LIVE X
// removable by the next new session.
func TestRaceAnnotateVsRefireDoesNotLoseTheRefire(t *testing.T) {
	cwd, start, _ := lifecycle(t)
	shortBudgets(t, 3*time.Second, markerStartLockBudget)
	start("X")
	var waitG func()
	setSeam(t, &annotateAfterReadHook, func() {
		annotateAfterReadHook = nil
		waitG = awaitBlocked(t, func() { start("X") })
	})
	if err := MarkSessionMarkerEnded(cwd, "X"); err != nil {
		t.Fatal(err)
	}
	waitG()
	wantState(t, cwd, "X", markerState{exists: true}) // the re-fire is the newest fact
	start("Y")
	wantState(t, cwd, "X", markerState{exists: true}) // so a new session must not remove it
	wantRead(t, cwd, "")
}

// R3: a RE-FIRE that times out while a reaper holds the lock after its
// ended-read must write NOTHING. An unlocked rewrite would give a fresh,
// un-ended X that the reaper, holding its stale read, then deletes. Final state:
// Y marked, X unmarked — the accepted correlation residual (a later X capture
// would resolve to Y), owned by
// codex-session-marker-is-not-correlated-to-the-requesting-session; it is NOT
// evidence that identity is correct.
func TestRefireTimeoutDuringReapWritesNothingOutsideTheLock(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("X")
	end("X")
	before, err := os.ReadFile(SessionMarkerPath(cwd, "X"))
	if err != nil {
		t.Fatal(err)
	}
	shortBudgets(t, markerLockBudget, 50*time.Millisecond)
	var refireErr error
	setSeam(t, &reapAfterCheckHook, func() { // Y's reaper has read X as ended and holds the lock
		reapAfterCheckHook = nil
		refireErr = RecordSessionStart(cwd, "X", "m") // X re-fires; must time out
		now, rerr := os.ReadFile(SessionMarkerPath(cwd, "X"))
		if rerr != nil || !bytes.Equal(now, before) {
			t.Errorf("the timed-out re-fire changed X's marker outside the lock (err=%v)", rerr)
		}
	})
	start("Y")
	if !errors.Is(refireErr, errMarkerLockTimeout) {
		t.Fatalf("the re-fire should have timed out, got %v", refireErr)
	}
	wantState(t, cwd, "Y", markerState{exists: true})
	wantState(t, cwd, "X", markerState{})
}

// R4: a BRAND-NEW Y whose start times out must still get its marker. Without it
// the live sibling X is the sole candidate and Y's captures resolve to X. Also: a
// timed-out start never reaps (the ended sibling E stays).
func TestNewStartTimeoutWritesOwnMarkerNeverResolvesToSibling(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("X")
	start("E")
	end("E")
	shortBudgets(t, markerLockBudget, 50*time.Millisecond)
	rel, err := lockMarkers(cwd, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	err = RecordSessionStart(cwd, "Y", "m")
	rel()
	if !errors.Is(err, errMarkerLockTimeout) {
		t.Fatalf("want the lock timeout reported, got %v", err)
	}
	wantState(t, cwd, "Y", markerState{exists: true})
	wantState(t, cwd, "X", markerState{exists: true})
	wantState(t, cwd, "E", markerState{exists: true, ended: true}) // a timed-out start never reaps
	wantRead(t, cwd, "")                                           // never X
}

// R5: a brand-new Y times out while a reaper (W's first start) holds the lock
// after reading a DIFFERENT ended sibling Z. Y's unlocked marker must survive.
func TestNewStartTimeoutDuringReapOfAnotherSiblingSurvives(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("Z")
	end("Z")
	shortBudgets(t, markerLockBudget, 50*time.Millisecond)
	var yErr error
	setSeam(t, &reapAfterCheckHook, func() {
		reapAfterCheckHook = nil
		yErr = RecordSessionStart(cwd, "Y", "m")
	})
	start("W") // first start: removes Z; Y times out meanwhile
	if !errors.Is(yErr, errMarkerLockTimeout) {
		t.Fatalf("Y should have timed out, got %v", yErr)
	}
	wantState(t, cwd, "Z", markerState{})
	wantState(t, cwd, "W", markerState{exists: true})
	wantState(t, cwd, "Y", markerState{exists: true}) // survived the in-flight reap
	wantRead(t, cwd, "")
}

// R6: the Stat-absent re-fire. X was already removed by Y's reap, then X re-fires
// and times out. Stat says "no marker", so X takes the brand-new path: written,
// not reaping. Ambiguous at worst, never Y-for-X.
func TestRefireWhoseMarkerWasAlreadyRemovedWritesAndStaysAmbiguous(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("X")
	end("X")
	start("Y") // removes X
	wantState(t, cwd, "X", markerState{})
	wantRead(t, cwd, "Y")
	shortBudgets(t, markerLockBudget, 50*time.Millisecond)
	rel, err := lockMarkers(cwd, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	err = RecordSessionStart(cwd, "X", "m")
	rel()
	if !errors.Is(err, errMarkerLockTimeout) {
		t.Fatalf("want timeout, got %v", err)
	}
	wantState(t, cwd, "X", markerState{exists: true})
	wantState(t, cwd, "Y", markerState{exists: true})
	wantRead(t, cwd, "")
}

// T6: SessionEnd's annotation under a held lock is skipped (never a deletion);
// a brand-new start under a held lock writes its own marker and reaps nothing.
func TestLockTimeoutSkipsAnnotationAndNeverDeletes(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("X")
	end("X")
	shortBudgets(t, 50*time.Millisecond, 50*time.Millisecond)
	rel, err := lockMarkers(cwd, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if err := WriteSessionMarker(cwd, "U", "m"); err != nil {
		t.Fatal(err)
	}
	if err := MarkSessionMarkerEnded(cwd, "U"); !errors.Is(err, errMarkerLockTimeout) {
		t.Fatalf("want lock timeout, got %v", err)
	}
	wantState(t, cwd, "U", markerState{exists: true}) // annotation skipped
	if err := RecordSessionStart(cwd, "Y", "m"); !errors.Is(err, errMarkerLockTimeout) {
		t.Fatalf("want lock timeout, got %v", err)
	}
	wantState(t, cwd, "Y", markerState{exists: true})              // a brand-new session still writes its marker
	wantState(t, cwd, "X", markerState{exists: true, ended: true}) // and removes nothing
}

// T7: the annotation happens BEFORE slow work, not after it. A Go defer still
// runs after a normal return, so "ended once the call returned" proves nothing
// about a hook killed at its timeout; order is proven from a seam at the top of
// ProcessSessionEnd's work.
func TestAnnotationRunsBeforeSlowWorkAndExactlyOnce(t *testing.T) {
	t.Run("ProcessSessionEnd", func(t *testing.T) {
		cwd, start, _ := lifecycle(t)
		start("X")
		marks, slow := 0, 0
		setSeam(t, &afterEndMarked, func() { marks++ })
		setSeam(t, &atSlowWork, func() { slow++; wantState(t, cwd, "X", markerState{exists: true, ended: true}) })
		root := t.TempDir()
		testutil.InitProject(t, root, "demo")
		content := make([]byte, archive.DefaultMaxArchiveBytes+1) // the archive arm fails
		if _, err := rand.Read(content); err != nil {
			t.Fatal(err)
		}
		if err := ProcessSessionEnd(nil, SessionEndEvent{SessionID: "X", TranscriptPath: writeTranscript(t, content), CWD: cwd},
			storage.NewVault(root), "demo", &bytes.Buffer{}, Options{}); err == nil {
			t.Fatal("an oversize transcript must fail")
		}
		if marks != 1 || slow != 1 {
			t.Fatalf("marks=%d slow=%d, want 1 and 1", marks, slow)
		}
		wantState(t, cwd, "X", markerState{exists: true, ended: true})
	})
	t.Run("HandleSessionEnd reaching ProcessSessionEnd annotates once", func(t *testing.T) {
		cwd, start, _ := lifecycle(t)
		start("X")
		marks, slow := 0, 0
		setSeam(t, &afterEndMarked, func() { marks++ })
		setSeam(t, &atSlowWork, func() { slow++; wantState(t, cwd, "X", markerState{exists: true, ended: true}) })
		root := t.TempDir()
		testutil.InitProject(t, root, "demo")
		if err := os.WriteFile(filepath.Join(cwd, ".vibe-palace.toml"),
			[]byte("vault_path = \""+root+"\"\n[project]\nname = \"demo\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ev := `{"hook_event_name":"SessionEnd","session_id":"X","cwd":"` + cwd + `","transcript_path":"/nonexistent","reason":"other"}`
		_ = HandleSessionEnd(strings.NewReader(ev), &bytes.Buffer{}, Options{}) // fails later; irrelevant
		if slow != 1 {
			t.Fatalf("HandleSessionEnd never reached ProcessSessionEnd's work (slow=%d): the fixture cannot prove exactly-once", slow)
		}
		if marks != 1 {
			t.Fatalf("annotated %d times on the Handle->Process path, want exactly 1", marks)
		}
	})
	t.Run("a pre-process arm annotates once and keeps the marker", func(t *testing.T) {
		bare := t.TempDir()
		if err := WriteSessionMarker(bare, "B", "m"); err != nil {
			t.Fatal(err)
		}
		marks := 0
		setSeam(t, &afterEndMarked, func() { marks++ })
		ev := `{"hook_event_name":"SessionEnd","session_id":"B","cwd":"` + bare + `","transcript_path":"/x","reason":"other"}`
		if err := HandleSessionEnd(strings.NewReader(ev), &bytes.Buffer{}, Options{}); err == nil {
			t.Fatal("a cwd with no project marker must fail")
		}
		if marks != 1 {
			t.Fatalf("marks=%d, want 1", marks)
		}
		wantState(t, bare, "B", markerState{exists: true, ended: true})
	})
}

// T8: a marker is IGNORED after its TTL, not removed: the file stays on disk.
func TestEndedExpiredMarkerStaysIgnoredNotRemoved(t *testing.T) {
	cwd, start, end := lifecycle(t)
	base := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	pinMarkerNow(t, base)
	start("X")
	end("X")
	pinMarkerNow(t, base.Add(25*time.Hour))
	wantRead(t, cwd, "")
	wantState(t, cwd, "X", markerState{exists: true, ended: true})
}

// T8b: the annotation leaves written_at alone, so the TTL is unchanged.
func TestAnnotationKeepsWrittenAtSoTheTTLIsUnchanged(t *testing.T) {
	cwd, start, end := lifecycle(t)
	t0 := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	pinMarkerNow(t, t0)
	start("X")
	pinMarkerNow(t, t0.Add(time.Hour))
	end("X")
	raw, err := os.ReadFile(SessionMarkerPath(cwd, "X"))
	if err != nil {
		t.Fatal(err)
	}
	var d sessionMarker
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	if !d.WrittenAt.Equal(t0) || d.EndedAt == nil || !d.EndedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("written_at=%v ended_at=%v, want %v and %v", d.WrittenAt, d.EndedAt, t0, t0.Add(time.Hour))
	}
}

// T9: the traversal guard covers the new entry points, and a refused id never
// reaches the lock or the filesystem.
func TestMarkAndStartRefuseTraversingIDs(t *testing.T) {
	cwd := markedCwd(t, "demo")
	for _, id := range traversalIDs {
		if err := MarkSessionMarkerEnded(cwd, id); err == nil {
			t.Fatalf("MarkSessionMarkerEnded accepted %q", id)
		}
		if err := RecordSessionStart(cwd, id, "m"); err == nil {
			t.Fatalf("RecordSessionStart accepted %q", id)
		}
	}
	if _, err := os.Stat(markerLockPath(cwd)); err == nil {
		t.Fatal("a refused id still created the lock file")
	}
}

// MarkSessionMarkerEnded never creates a marker and never creates the lock file
// for a session that has none.
func TestMarkSessionMarkerEndedNeverCreates(t *testing.T) {
	cwd := markedCwd(t, "demo")
	if err := MarkSessionMarkerEnded(cwd, "thr_none"); err != nil {
		t.Fatal(err)
	}
	if got := markerFiles(t, cwd); len(got) != 0 {
		t.Fatalf("annotating a missing marker created %v", got)
	}
	if _, err := os.Stat(markerLockPath(cwd)); err == nil {
		t.Fatal("annotating a missing marker created the lock file")
	}
}

// breakLockSidecar makes the marker lock impossible to open while the marker
// directory stays writable: a directory sits where the lock file belongs, so the
// open fails at once (not a timeout), for any user.
func breakLockSidecar(t *testing.T, cwd string) {
	t.Helper()
	if err := os.Remove(markerLockPath(cwd)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(markerLockPath(cwd), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A lock that fails for a reason other than a timeout must not strand a
// brand-new session: Y still writes its own marker (never reaping), so the live
// sibling X is not the sole candidate and the reader returns "", never X.
func TestNewStartLockOpenFailureWritesOwnMarkerNeverResolvesToSibling(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("X")
	start("E")
	end("E")
	breakLockSidecar(t, cwd)
	err := RecordSessionStart(cwd, "Y", "m")
	if err == nil || errors.Is(err, errMarkerLockTimeout) {
		t.Fatalf("want the (non-timeout) lock error reported, got %v", err)
	}
	wantState(t, cwd, "Y", markerState{exists: true})
	wantState(t, cwd, "X", markerState{exists: true})
	wantState(t, cwd, "E", markerState{exists: true, ended: true}) // never reaps
	wantRead(t, cwd, "")                                           // never X
}

// A re-fire (own marker present) under a lock-open failure writes nothing.
func TestRefireLockOpenFailureWritesNothing(t *testing.T) {
	cwd, start, end := lifecycle(t)
	start("X")
	end("X")
	before, err := os.ReadFile(SessionMarkerPath(cwd, "X"))
	if err != nil {
		t.Fatal(err)
	}
	breakLockSidecar(t, cwd)
	if err := RecordSessionStart(cwd, "X", "m"); err == nil {
		t.Fatal("want the lock error reported")
	}
	now, err := os.ReadFile(SessionMarkerPath(cwd, "X"))
	if err != nil || !bytes.Equal(now, before) {
		t.Fatalf("a re-fire under a lock failure changed X's marker (err=%v)", err)
	}
}
