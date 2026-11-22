// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// TestAutoOptionsPresets pins the documented numbers of the two seats' presets.
func TestAutoOptionsPresets(t *testing.T) {
	h := autoOptions(AutoProfileHook)
	if h.AcquireTimeout != 100*time.Millisecond || h.BatchSize != 200 || h.HoldMax != 25*time.Millisecond ||
		h.MaxPerPass != 2000 || h.Timeout != 250*time.Millisecond || h.MinAge != 20*time.Hour ||
		h.MinInterval != 6*time.Hour || h.BusyRetry != 30*time.Minute || h.MoreRetry != 10*time.Minute {
		t.Errorf("hook preset drifted: %+v", h)
	}
	td := autoOptions(AutoProfileTidy)
	if td.AcquireTimeout != 500*time.Millisecond || td.BatchSize != 500 || td.HoldMax != 40*time.Millisecond ||
		td.MaxPerPass != 50000 || td.Timeout != 5*time.Second || td.MinAge != 20*time.Hour ||
		td.MinInterval != 6*time.Hour || td.BusyRetry != 30*time.Minute || td.MoreRetry != 10*time.Minute {
		t.Errorf("tidy preset drifted: %+v", td)
	}
	if vaultlock.DefaultSweepMinAge != 20*time.Hour {
		t.Errorf("DefaultSweepMinAge = %v, want 20h", vaultlock.DefaultSweepMinAge)
	}
}

// TestTidyVaultSweepsLocksOnceOnApplyOnly: the apply path invokes the sweep once;
// the dry-run preview never does.
func TestTidyVaultSweepsLocksOnceOnApplyOnly(t *testing.T) {
	orig := tidyLockSweepImpl
	defer func() { tidyLockSweepImpl = orig }()
	var calls []string
	tidyLockSweepImpl = func(p string) { calls = append(calls, p) }

	dir := initTestRepo(t)
	writeFile(t, dir, "Knowledge/foo.md", "note\n")
	if _, err := TidyPreview(dir); err != nil {
		t.Fatalf("TidyPreview: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("dry-run preview swept locks: %v", calls)
	}
	if _, err := TidyVault(dir, false); err != nil {
		t.Fatalf("TidyVault: %v", err)
	}
	if len(calls) != 1 || calls[0] != dir {
		t.Fatalf("apply swept %v, want exactly [%s]", calls, dir)
	}
}

// TestTidyVaultRemovesOldUnheldSidecars exercises the real implementation end to
// end: an old unheld sidecar goes, a young one stays, tidy's result is unchanged.
func TestTidyVaultRemovesOldUnheldSidecars(t *testing.T) {
	dir := initTestRepo(t)
	lockDir := filepath.Join(dir, ".vp-locks")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mk := func(n int, age time.Duration) string {
		p := filepath.Join(lockDir, fmt.Sprintf("%064x.lock", n))
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old, young := mk(1, 48*time.Hour), mk(2, time.Hour)

	res, err := TidyVault(dir, false)
	if err != nil {
		t.Fatalf("TidyVault: %v", err)
	}
	if res.Committed {
		t.Error("a lock sweep must not make tidy commit anything")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old unheld sidecar survived the tidy sweep: %v", err)
	}
	if _, err := os.Stat(young); err != nil {
		t.Errorf("young sidecar was removed: %v", err)
	}
}

func TestVaultAutoGCLocksNoLockDirIsNotRan(t *testing.T) {
	_, ran, err := NewVault(t.TempDir()).AutoGCLocks(AutoProfileHook)
	if err != nil || ran {
		t.Fatalf("ran=%v err=%v; want a quiet no-op", ran, err)
	}
}

// TestSweepLocksAfterTidy_TripwireTable: the tidy seat re-raises the under-test
// tripwire in every panic value shape and swallows everything else.
func TestSweepLocksAfterTidy_TripwireTable(t *testing.T) {
	orig := tidyAutoGCImpl
	defer func() { tidyAutoGCImpl = orig }()
	msg := "vp: refusing a write to the CONFIGURED vault under test"
	reraise := map[string]any{
		"string":        msg,
		"error":         fmt.Errorf("%s", msg),
		"wrapped error": fmt.Errorf("sweep: %w", fmt.Errorf("%s", msg)),
	}
	swallow := map[string]any{
		"plain string": "sweep kaboom",
		"plain error":  fmt.Errorf("sweep kaboom"),
		"int":          42,
	}
	for name, v := range reraise {
		t.Run("reraise/"+name, func(t *testing.T) {
			tidyAutoGCImpl = func(string) (vaultlock.SweepReport, bool, error) { panic(v) }
			defer func() {
				if r := recover(); r == nil {
					t.Fatal("tripwire panic was swallowed by the tidy seat")
				}
			}()
			sweepLocksAfterTidy("/does/not/matter")
		})
	}
	for name, v := range swallow {
		t.Run("swallow/"+name, func(t *testing.T) {
			tidyAutoGCImpl = func(string) (vaultlock.SweepReport, bool, error) { panic(v) }
			sweepLocksAfterTidy("/does/not/matter")
		})
	}
	t.Run("error is swallowed", func(t *testing.T) {
		tidyAutoGCImpl = func(string) (vaultlock.SweepReport, bool, error) {
			return vaultlock.SweepReport{}, true, fmt.Errorf("boom")
		}
		sweepLocksAfterTidy("/does/not/matter")
	})
}
