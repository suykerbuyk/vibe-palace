// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package capture

import (
	"context"
	"errors"
	"math/rand"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// receiptRetryFloor is the smallest budget a RETRY is admitted with. One
// receipt attempt measured 47-55 ms on a copy of a 1806-note sessions
// directory (codex-concurrent-sessionend-loses-receipt), so 250 ms is about
// 4.6x the worst observed attempt: a cold page cache is still admitted safely,
// and an attempt slower than 125 ms is covered by the 2x-longest term instead.
const receiptRetryFloor = 250 * time.Millisecond

// receiptJitter is the sleep between attempts: 2-10 ms, taken with no lock held.
func receiptJitter() time.Duration {
	return time.Duration(2+rand.Intn(9)) * time.Millisecond
}

// IsTransientReceiptLock reports whether err is one of the non-blocking lock
// outcomes the receipt sequence can return: the sessions-directory lock, a
// session note's lock, or the archive manifest's lock. Anything else — a
// normalization refusal, a malformed manifest, a departed project, an I/O
// error, a cancelled context — is permanent and never retried.
func IsTransientReceiptLock(err error) bool {
	return errors.Is(err, storage.ErrSessionsDirLocked) ||
		errors.Is(err, storage.ErrSessionNoteLocked) ||
		errors.Is(err, archive.ErrManifestLocked)
}

// ReceiptAttempt is one whole pass of the receipt sequence (upsert by key, link
// the notes, back-link the manifest): WriteCodexArchiveReceipt, or a test seam.
type ReceiptAttempt func() (storage.SessionRef, []string, error)

// RetryReceipt runs attempt, retrying while it fails with a transient lock error
// (IsTransientReceiptLock) inside ctx's deadline, and returns the final outcome.
//
//   - The FIRST attempt is always made: that is today's single-call behaviour
//     and this must not worsen it.
//   - Between attempts it sleeps 2-10 ms in a timer/ctx select with NO lock held
//     (every attempt returns having released what it took). The ctx.Done() arm
//     returns at once with the last transient error; it never falls through into
//     another attempt.
//   - After the sleep a RETRY is admitted only if the remaining budget is at
//     least max(2 x the longest attempt observed in this call, 250 ms). The
//     writer is not preemptible, so an attempt that started with less could
//     outlast the caller's ceiling. No deadline means no admission limit (tests).
//   - Partial results survive: the last populated SessionRef (the note upsert
//     lands even when a later step fails) and the deduplicated union of every
//     re-pointed note path across attempts are returned beside a final error, so
//     a caller that commits what it wrote can still name it.
//
// Retrying the whole sequence is idempotent: the upsert merges by session key,
// already-correct links are left alone, and a matching manifest back-link is a
// no-op.
func RetryReceipt(ctx context.Context, attempt ReceiptAttempt) (storage.SessionRef, []string, error) {
	var ref storage.SessionRef
	var repointed []string
	seen := map[string]bool{}
	var longest time.Duration
	for {
		start := time.Now()
		r, rep, err := attempt()
		if d := time.Since(start); d > longest {
			longest = d
		}
		if r.NotePath != "" || err == nil {
			ref = r
		}
		for _, p := range rep {
			if !seen[p] {
				seen[p] = true
				repointed = append(repointed, p)
			}
		}
		if err == nil || !IsTransientReceiptLock(err) {
			return ref, repointed, err
		}
		timer := time.NewTimer(receiptJitter())
		select {
		case <-ctx.Done():
			timer.Stop()
			return ref, repointed, err
		case <-timer.C:
		}
		if dl, ok := ctx.Deadline(); ok {
			need := 2 * longest
			if need < receiptRetryFloor {
				need = receiptRetryFloor
			}
			if time.Until(dl) < need {
				return ref, repointed, err
			}
		}
	}
}

// WriteCodexArchiveReceiptWithin is WriteCodexArchiveReceipt retried inside
// ctx's deadline (see RetryReceipt). The SessionEnd hook calls it under its
// 2.6 s budget; the detached `vp drain archives --receipt-manifest` child under
// its 30 s bound.
func WriteCodexArchiveReceiptWithin(ctx context.Context, vault *storage.Vault, project, sessionID, manifestPath string) (storage.SessionRef, []string, error) {
	return RetryReceipt(ctx, func() (storage.SessionRef, []string, error) {
		return WriteCodexArchiveReceipt(vault, project, sessionID, manifestPath)
	})
}
