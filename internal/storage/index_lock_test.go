// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests pin capture-commit-git-status-races-index-lock. A `git status`
// (or `git diff HEAD`) that finds tracked files stat-dirty — same content, new
// mtime, which is what a receipt note rewritten with identical bytes looks like
// — takes .git/index.lock to write the refreshed index back. vp runs its scan
// BEFORE the vault commit lock, so a concurrent caller's `git add` died with
// "index.lock: File exists". vp's git environment is now lock-free
// (gitenv.SafeGitEnv sets GIT_OPTIONAL_LOCKS=0), so a read never holds the lock.

// staleStatVault is a vault with n tracked notes, committed.
func staleStatVault(t *testing.T, n int) string {
	t.Helper()
	dir := initTestRepo(t)
	for i := 0; i < n; i++ {
		writeFile(t, dir, fmt.Sprintf("Projects/bulk/sessions/2026-12-01-n%04d-01.md", i), "x\n")
	}
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "seed")
	return dir
}

// makeStatDirty bumps every tracked note's mtime without changing its bytes, so
// the next index-reading git command has a refresh to write back. The bump is
// into the future: it cannot collide with the index's own timestamp.
func makeStatDirty(t *testing.T, dir string, when time.Time) {
	t.Helper()
	err := filepath.Walk(filepath.Join(dir, "Projects", "bulk"), func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return os.Chtimes(p, when, when)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// pollIndexLock runs fn while a goroutine polls for .git/index.lock and returns
// how many polls saw it. A stat-dirty status holds the lock for tens of
// milliseconds against a microsecond poll, so a holder is seen every time.
func pollIndexLock(dir string, fn func()) int {
	lock := filepath.Join(dir, ".git", "index.lock")
	var seen int
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := os.Stat(lock); err == nil {
				seen++
			}
		}
	}()
	fn()
	close(stop)
	<-done
	return seen
}

func TestScanPorcelainPathsTakesNoIndexLock(t *testing.T) {
	dir := staleStatVault(t, 3000)
	makeStatDirty(t, dir, time.Now().Add(5*time.Second))
	var scanErr error
	seen := pollIndexLock(dir, func() {
		_, scanErr = scanPorcelainPaths(dir, 30*time.Second, []string{"Projects/p0/x.md"})
	})
	if scanErr != nil {
		t.Fatal(scanErr)
	}
	if seen > 0 {
		t.Errorf("scanPorcelainPaths held .git/index.lock (seen on %d polls): a concurrent git add would fail", seen)
	}
}

func TestScanPorcelainTakesNoIndexLock(t *testing.T) {
	dir := staleStatVault(t, 3000)
	makeStatDirty(t, dir, time.Now().Add(5*time.Second))
	var scanErr error
	seen := pollIndexLock(dir, func() {
		_, scanErr = scanPorcelain(dir, 30*time.Second)
	})
	if scanErr != nil {
		t.Fatal(scanErr)
	}
	if seen > 0 {
		t.Errorf("scanPorcelain (TidyScan) held .git/index.lock (seen on %d polls)", seen)
	}
}

// TestConcurrentCaptureCommitsDoNotFailOnIndexLock drives the real capture
// commit path from several callers at once against a stat-dirty vault. Probabilistic
// red (the race needs a scan to overlap another caller's add), deterministic green;
// the two scan tests above are the always-red guards. Skipped under -short.
func TestConcurrentCaptureCommitsDoNotFailOnIndexLock(t *testing.T) {
	if testing.Short() {
		t.Skip("concurrent index.lock repro is slow; the scan tests cover -short")
	}
	const callers, rounds, tracked, jitterMS = 4, 40, 3000, 40
	dir := staleStatVault(t, tracked)

	var lockFails, otherErrs, committed int
	var mu sync.Mutex
	var samples []string
	for r := 0; r < rounds; r++ {
		makeStatDirty(t, dir, time.Now().Add(time.Duration(r+5)*time.Second))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for c := 0; c < callers; c++ {
			stem := fmt.Sprintf("2026-12-17-r%dc%d", r, c)
			owned := []string{
				fmt.Sprintf("Projects/p%d/transcripts/%s.manifest.json", c, stem),
				fmt.Sprintf("Projects/p%d/transcripts/%s.jsonl.zst", c, stem),
				fmt.Sprintf("Projects/p%d/sessions/%s-01.md", c, stem),
			}
			for _, p := range owned {
				writeFile(t, dir, p, "x\n")
			}
			delay := time.Duration(rand.Intn(jitterMS)) * time.Millisecond
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				time.Sleep(delay)
				res, err := CommitOwnedCaptureArtifacts(dir, owned)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err != nil && strings.Contains(err.Error(), "index.lock"):
					lockFails++
					samples = append(samples, err.Error())
				case err != nil:
					otherErrs++
					samples = append(samples, err.Error())
				case res != nil && res.Committed:
					committed++
				}
			}()
		}
		close(start)
		wg.Wait()
	}
	if lockFails > 0 || otherErrs > 0 || committed != callers*rounds {
		t.Errorf("committed=%d/%d index.lock-failures=%d other-errors=%d; first: %v",
			committed, callers*rounds, lockFails, otherErrs, samples[:min(len(samples), 2)])
	}
}
