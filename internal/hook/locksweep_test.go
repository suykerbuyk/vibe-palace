// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package hook

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// TestSweepLocksBestEffort_NeverFailsTheHook pins that the invocation path
// swallows every sweep outcome — an error, a busy (Quiescent=false) report, and a
// plain panic — so none can reach Run.
func TestSweepLocksBestEffort_NeverFailsTheHook(t *testing.T) {
	orig := lockSweepImpl
	defer func() { lockSweepImpl = orig }()

	lockSweepImpl = func(string) (vaultlock.SweepReport, bool, error) {
		return vaultlock.SweepReport{}, true, fmt.Errorf("sweep boom")
	}
	sweepLocksBestEffort("/does/not/matter")

	lockSweepImpl = func(string) (vaultlock.SweepReport, bool, error) {
		return vaultlock.SweepReport{Quiescent: false}, true, nil
	}
	sweepLocksBestEffort("/does/not/matter")

	lockSweepImpl = func(string) (vaultlock.SweepReport, bool, error) { panic("sweep kaboom") }
	sweepLocksBestEffort("/does/not/matter") // must recover, not propagate
}

// tripwireValues is the table both seats are tested against: every panic value
// shape that must be re-raised, and the shapes that must be swallowed.
func tripwireValues() (reraise, swallow map[string]any) {
	msg := "vp: refusing a write to the CONFIGURED vault under test"
	reraise = map[string]any{
		"string":        msg,
		"error":         fmt.Errorf("%s", msg),
		"wrapped error": fmt.Errorf("sweep: %w", fmt.Errorf("%s", msg)),
	}
	swallow = map[string]any{
		"plain string": "sweep kaboom",
		"plain error":  fmt.Errorf("sweep kaboom"),
		"int":          42,
	}
	return
}

// TestSweepLocksBestEffort_TripwirePanicNotSwallowed: the under-test tripwire must
// stay loud whatever shape its panic value takes, or the hermetic protection is
// vacuous for this path; every other value is swallowed.
func TestSweepLocksBestEffort_TripwirePanicNotSwallowed(t *testing.T) {
	orig := lockSweepImpl
	defer func() { lockSweepImpl = orig }()
	reraise, swallow := tripwireValues()
	for name, v := range reraise {
		t.Run("reraise/"+name, func(t *testing.T) {
			lockSweepImpl = func(string) (vaultlock.SweepReport, bool, error) { panic(v) }
			defer func() {
				if r := recover(); r == nil {
					t.Fatal("tripwire panic was swallowed")
				}
			}()
			sweepLocksBestEffort("/does/not/matter")
		})
	}
	for name, v := range swallow {
		t.Run("swallow/"+name, func(t *testing.T) {
			lockSweepImpl = func(string) (vaultlock.SweepReport, bool, error) { panic(v) }
			sweepLocksBestEffort("/does/not/matter") // must return normally
		})
	}
}

// TestHookStopHitsOnlyTheMarker: with the real implementation, the first call
// sweeps and writes the marker; a second call inside MinInterval does nothing, so
// the per-turn Stop path costs the marker stat only.
func TestHookStopHitsOnlyTheMarker(t *testing.T) {
	vault := t.TempDir()
	lockDir := filepath.Join(vault, ".vp-locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	seed := func(n int) string {
		p := filepath.Join(lockDir, fmt.Sprintf("%064x.lock", n))
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := seed(1)
	_ = seed(2)

	sweepLocksBestEffort(vault)
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("first call did not sweep the old sidecar: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lockDir, ".gc-swept")); err != nil {
		t.Fatalf("first call left no marker: %v", err)
	}

	again := seed(3)
	sweepLocksBestEffort(vault)
	if _, err := os.Stat(again); err != nil {
		t.Fatalf("second call inside MinInterval swept (%v): the marker is not throttling", err)
	}
}

// TestRun_SweepsLocksOnceWithTheHooksVault: Run seats the sweep with the vault the
// hook is writing to, once per event, and a failing sweep never fails Run.
func TestRun_SweepsLocksOnceWithTheHooksVault(t *testing.T) {
	orig := lockSweepImpl
	defer func() { lockSweepImpl = orig }()
	var got []string
	lockSweepImpl = func(root string) (vaultlock.SweepReport, bool, error) {
		got = append(got, root)
		return vaultlock.SweepReport{}, true, fmt.Errorf("sweep boom")
	}

	vaultRoot := t.TempDir()
	testutil.InitProject(t, vaultRoot, "test-project")
	cwd := t.TempDir()
	writeVibeMarker(t, cwd)
	claimDir := filepath.Join(cwd, ".vibe-palace")
	if err := os.MkdirAll(claimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(transcriptPath, []byte(fakeTranscript), 0o644); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, cwd, "initial commit")

	res, err := Run(context.Background(), Payload{
		SessionID: "lock-sweep-session", TranscriptPath: transcriptPath, CWD: cwd, HookEventName: "Stop",
	}, RunOptions{VaultRoot: vaultRoot, ProjectSlug: "test-project", VPVersion: "test-0.1", ClaimDir: claimDir})
	if err != nil {
		t.Fatalf("Run failed because the lock sweep failed: %v", err)
	}
	if res == nil || res.Event != "Stop" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(got) != 1 || got[0] != vaultRoot {
		t.Fatalf("lock sweep calls = %v, want exactly [%s]", got, vaultRoot)
	}
}
