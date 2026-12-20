// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package capture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// receiptFixture is a vault with one Codex archive whose receipt has not been
// written: the state a hook that lost the lock race leaves behind.
func receiptFixture(t *testing.T) (v *storage.Vault, sessionID, manifest string) {
	t.Helper()
	root := t.TempDir()
	testutil.InitProject(t, root, "demo")
	v = storage.NewVault(root)
	src := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(src, []byte("{\"i\":1}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionID = "thr_retry"
	created, err := archive.Create(archive.CreateOptions{
		Adapter: archive.CodexRawAdapterName, SessionID: sessionID, SourcePath: src,
		SourceCWD: t.TempDir(), VaultRoot: root, ProjectSlug: "demo",
		LockPosture: archive.LockNonBlocking, MaxArchiveBytes: archive.DefaultMaxArchiveBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	return v, sessionID, created.ManifestPath
}

// assertReceiptClosed: the receipt exists, the note names the archive, and the
// manifest names the note — all three links of the sequence.
func assertReceiptClosed(t *testing.T, v *storage.Vault, sessionID, manifest string, ref storage.SessionRef) {
	t.Helper()
	rows, _, err := v.ListSessions("demo", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var notes []storage.SessionMeta
	for _, r := range rows {
		if r.ArchiveSessionID == sessionID {
			notes = append(notes, r)
		}
	}
	if len(notes) != 1 {
		t.Fatalf("%d receipt notes for the session, want exactly 1", len(notes))
	}
	if notes[0].Archive == "" {
		t.Errorf("the receipt has no forward archive link")
	}
	man, err := archive.ReadManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if man.VaultRelSessionNote == "" || man.VaultRelSessionNote != notes[0].NotePath {
		t.Errorf("manifest back-link = %q, want the receipt note %q", man.VaultRelSessionNote, notes[0].NotePath)
	}
	if ref.NotePath != notes[0].NotePath {
		t.Errorf("returned ref %q != receipt note %q", ref.NotePath, notes[0].NotePath)
	}
}

// B1: every transient lock of the whole sequence is retried until the sequence
// closes — the sessions directory, a session note and the archive manifest.
func TestReceiptRetriesEveryTransientLockAndClosesAllLinks(t *testing.T) {
	cases := []struct {
		name string
		// hold returns the path to hold a lock on; first writes the note when the
		// lock is not on the directory.
		prepare func(t *testing.T, v *storage.Vault, sessionID, manifest string) (lockPath string)
	}{
		{"sessions directory", func(t *testing.T, v *storage.Vault, _, _ string) string {
			dir, err := v.SessionDir("demo")
			if err != nil {
				t.Fatal(err)
			}
			if err := v.EnsureVaultDir(dir); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		{"session note", func(t *testing.T, v *storage.Vault, sessionID, manifest string) string {
			ref, _, err := WriteCodexArchiveReceipt(v, "demo", sessionID, manifest)
			if err != nil {
				t.Fatal(err)
			}
			return filepath.Join(v.Root, filepath.FromSlash(ref.NotePath))
		}},
		{"archive manifest", func(t *testing.T, _ *storage.Vault, _, manifest string) string { return manifest }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, sessionID, manifest := receiptFixture(t)
			lockPath := tc.prepare(t, v, sessionID, manifest)
			release, err := vaultlock.Acquire(v.Root, lockPath)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				time.Sleep(40 * time.Millisecond)
				_ = release()
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			ref, _, err := WriteCodexArchiveReceiptWithin(ctx, v, "demo", sessionID, manifest)
			if err != nil {
				t.Fatalf("a lock released within the budget must not fail the receipt: %v", err)
			}
			if time.Since(start) < 30*time.Millisecond {
				t.Fatalf("returned in %s: the held lock was never met, so nothing was retried", time.Since(start))
			}
			assertReceiptClosed(t, v, sessionID, manifest, ref)
		})
	}
}

// The classifier: the three sentinels are transient (wrapped or not); anything
// else is permanent.
func TestIsTransientReceiptLockClassifier(t *testing.T) {
	for _, e := range []error{storage.ErrSessionsDirLocked, storage.ErrSessionNoteLocked, archive.ErrManifestLocked,
		fmt.Errorf("wrapped: %w", storage.ErrSessionNoteLocked)} {
		if !IsTransientReceiptLock(e) {
			t.Errorf("%v must be transient", e)
		}
	}
	for _, e := range []error{errors.New("normalization refused"), context.DeadlineExceeded, os.ErrPermission, nil} {
		if IsTransientReceiptLock(e) {
			t.Errorf("%v must be permanent", e)
		}
	}
}

// A permanent error is returned after exactly ONE attempt, with no sleep.
func TestReceiptDoesNotRetryAPermanentError(t *testing.T) {
	permanent := errors.New("session note refused: normalization")
	calls := 0
	start := time.Now()
	_, _, err := RetryReceipt(context.Background(), func() (storage.SessionRef, []string, error) {
		calls++
		return storage.SessionRef{}, nil, permanent
	})
	if !errors.Is(err, permanent) {
		t.Fatalf("error = %v, want the permanent one", err)
	}
	if calls != 1 {
		t.Fatalf("%d attempts for a permanent error, want 1", calls)
	}
	if time.Since(start) >= 2*time.Millisecond+time.Millisecond*50 {
		t.Errorf("took %s: a permanent error must not sleep", time.Since(start))
	}
}

// Partial results survive: the populated ref of an earlier attempt and the union
// of every re-pointed note come back beside the final error.
func TestReceiptRetryKeepsPartialResults(t *testing.T) {
	const note = "Projects/demo/sessions/2026-12-20-x-01.md"
	calls := 0
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	ref, repointed, err := RetryReceipt(ctx, func() (storage.SessionRef, []string, error) {
		calls++
		if calls == 1 {
			return storage.SessionRef{NotePath: note}, []string{"a.md"}, fmt.Errorf("link: %w", archive.ErrManifestLocked)
		}
		return storage.SessionRef{}, []string{"a.md", "b.md"}, fmt.Errorf("again: %w", storage.ErrSessionsDirLocked)
	})
	if !IsTransientReceiptLock(err) {
		t.Fatalf("final error = %v, want the last transient lock error", err)
	}
	if calls < 2 {
		t.Fatalf("%d attempts, want a retry", calls)
	}
	if ref.NotePath != note {
		t.Errorf("ref = %q, want the populated ref of the first attempt kept", ref.NotePath)
	}
	if !slices.Equal(repointed, []string{"a.md", "b.md"}) {
		t.Errorf("repointed = %v, want the deduplicated union [a.md b.md]", repointed)
	}
}

// R1: the first attempt is unconditional; a retry is admitted only when the
// budget left covers max(2 x the longest attempt, 250 ms).
func TestReceiptRetryAdmissionControl(t *testing.T) {
	slow := func(calls *int, d time.Duration) ReceiptAttempt {
		return func() (storage.SessionRef, []string, error) {
			*calls++
			time.Sleep(d)
			return storage.SessionRef{}, nil, storage.ErrSessionsDirLocked
		}
	}
	t.Run("budget already gone: the first attempt is still made", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
		defer cancel()
		time.Sleep(time.Millisecond)
		calls := 0
		_, _, _ = RetryReceipt(ctx, slow(&calls, 0))
		if calls != 1 {
			t.Fatalf("%d attempts, want exactly the unconditional first", calls)
		}
	})
	t.Run("an attempt the remaining budget cannot cover is not started", func(t *testing.T) {
		// 200 ms attempt, 500 ms budget: after it and the jitter ~295 ms remain,
		// under 2 x 200 ms, so no second attempt.
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		calls := 0
		start := time.Now()
		_, _, err := RetryReceipt(ctx, slow(&calls, 200*time.Millisecond))
		if calls != 1 || !IsTransientReceiptLock(err) {
			t.Fatalf("attempts = %d err = %v, want 1 and the transient error", calls, err)
		}
		if time.Since(start) > 400*time.Millisecond {
			t.Errorf("took %s, want well inside the 500 ms budget", time.Since(start))
		}
	})
	t.Run("fast retries are admitted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		calls := 0
		_, _, err := RetryReceipt(ctx, func() (storage.SessionRef, []string, error) {
			calls++
			if calls < 4 {
				return storage.SessionRef{}, nil, storage.ErrSessionNoteLocked
			}
			return storage.SessionRef{NotePath: "n.md"}, nil, nil
		})
		if err != nil || calls != 4 {
			t.Fatalf("attempts = %d err = %v, want success on the 4th", calls, err)
		}
	})
}

// R2: a cancelled context returns at once; it never falls into another attempt.
func TestReceiptRetryReturnsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, _, err := RetryReceipt(ctx, func() (storage.SessionRef, []string, error) {
		calls++
		cancel()
		return storage.SessionRef{}, nil, storage.ErrSessionsDirLocked
	})
	if calls != 1 || !IsTransientReceiptLock(err) {
		t.Fatalf("attempts = %d err = %v, want one attempt and the transient error", calls, err)
	}
}
