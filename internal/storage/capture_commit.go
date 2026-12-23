// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strings"

	"github.com/BurntSushi/toml"
)

// maxOwnedCaptureArtifacts caps the list CommitOwnedCaptureArtifacts will act
// on. A session exit writes a handful of paths; a longer list is a bug or an
// abuse of the argv it travels in, and the excess is dropped, never committed.
const maxOwnedCaptureArtifacts = 64

// captureCommitAfterScanHook runs between the scoped status scan and the
// commit. Production leaves it nil; a test uses it to pin the documented
// check-to-commit window (ADR-003 amendment).
var captureCommitAfterScanHook func()

// OwnedCommitResult reports what CommitOwnedCaptureArtifacts did.
type OwnedCommitResult struct {
	Committed bool
	CommitSHA string
	// Swept is the paths the commit took.
	Swept []string
	// Rejected is the entries validation dropped, each with its reason.
	Rejected []string
	// Left is the validated paths the classifier or the status declined to
	// commit (Reported, Deferred, deleted or renamed): still dirty, never staged.
	Left []string
	// Skipped is non-empty when nothing was attempted, and says why.
	Skipped string
}

// HostCommitCaptureArtifacts reports whether the HOST config lets a session's
// own capture artifacts be committed at exit (commit_capture_artifacts, default
// true). Like the git setting it is read from the host config and not from a
// vault file, and an unreadable value is an error rather than a guess.
func HostCommitCaptureArtifacts() (bool, error) {
	const key = "commit_capture_artifacts"
	cfgPath, err := VaultConfigFilePath()
	if err != nil {
		return false, fmt.Errorf("cannot read %s (path unresolved): %w: %w", key, ErrGitConfigUnreadable, err)
	}
	unreadable := func(cause error) (bool, error) {
		return false, fmt.Errorf("cannot read %s from %s: %w: %w", key, cfgPath, ErrGitConfigUnreadable, cause)
	}
	if _, err := os.Lstat(cfgPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		return unreadable(err)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return unreadable(err)
	}
	var top map[string]any
	if _, err := toml.Decode(string(data), &top); err != nil {
		return unreadable(err)
	}
	for k := range top {
		if k != key && strings.EqualFold(k, key) {
			return unreadable(fmt.Errorf("key %q is not %s but differs from it only in case", k, key))
		}
	}
	value, ok := top[key]
	if !ok {
		return true, nil
	}
	on, ok := value.(bool)
	if !ok {
		return unreadable(fmt.Errorf("%s = %v is a %T, not a bool", key, value, value))
	}
	return on, nil
}

// validateOwnedCaptureArtifact is the one gate a handed-over path passes. It
// must be vault-relative, forward-slash, already clean, free of `..`, and the
// SAME classifier tidy sweeps by (matchRule) must call it a capture artifact.
func validateOwnedCaptureArtifact(rel string) error {
	switch {
	case rel == "":
		return errors.New("empty path")
	case strings.Contains(rel, `\`):
		return errors.New("backslash in path")
	case strings.ContainsRune(rel, 0):
		return errors.New("NUL in path")
	case path.IsAbs(rel):
		return errors.New("absolute path")
	case path.Clean(rel) != rel:
		return errors.New("path is not clean")
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return errors.New("path escapes the vault")
		}
	}
	if matchRule(rel) == nil {
		return errors.New("not a capture artifact tidy sweeps")
	}
	return nil
}

// CommitOwnedCaptureArtifacts commits the capture artifacts a session exit
// wrote — exactly the paths in owned, and only those the tidy classifier
// (sweepRules/classifyDirty, the single source of what counts) calls
// sweepable — as one LOCAL commit through the shared seated path
// (CommitAndPushPaths: git_enabled gate, vault commit lock, departed-project
// and pending-departure guards, pathspec commit, hostname stamp). It never
// pushes, never runs `git add -A`, and never takes a path outside owned.
//
// It runs in the detached `vp drain archives` child, which has no hook
// deadline, so it takes the blocking commit lock like tidy does.
//
// Validation happens HERE and only here (it needs the unexported classifier):
// entries that are absolute, escape the vault, are not clean, or are not a
// capture artifact are dropped and reported in Rejected; the list is capped.
//
// Nothing is attempted, and no error is returned, when git is disabled, the
// host opted out, or a foreign merge/rebase/sequencer is in progress: the dirt
// is left for the next tidy. An unreadable host setting returns an error.
func CommitOwnedCaptureArtifacts(vaultPath string, owned []string) (*OwnedCommitResult, error) {
	res := &OwnedCommitResult{}
	var valid []string
	seen := map[string]bool{}
	for _, rel := range owned {
		if seen[rel] {
			continue
		}
		seen[rel] = true
		if len(valid) >= maxOwnedCaptureArtifacts {
			res.Rejected = append(res.Rejected, fmt.Sprintf("%q: over the %d-path cap", rel, maxOwnedCaptureArtifacts))
			continue
		}
		if err := validateOwnedCaptureArtifact(rel); err != nil {
			res.Rejected = append(res.Rejected, fmt.Sprintf("%q: %v", rel, err))
			continue
		}
		valid = append(valid, rel)
	}
	for _, r := range res.Rejected {
		slog.Warn("capture commit: dropped an owned path", "reason", r)
	}
	if len(valid) == 0 {
		res.Skipped = "no valid owned paths"
		return res, nil
	}

	if st, err := os.Stat(vaultPath); err != nil || !st.IsDir() {
		res.Skipped = "vault root unavailable"
		return res, fmt.Errorf("capture commit: vault root %s is not an accessible directory: %v", vaultPath, err)
	}
	if err := RefuseIfGitDisabled(vaultPath, "commit capture artifacts"); err != nil {
		if errors.Is(err, ErrGitDisabled) {
			res.Skipped = "git disabled"
			return res, nil
		}
		return res, err
	}
	on, err := HostCommitCaptureArtifacts()
	if err != nil {
		res.Skipped = "commit_capture_artifacts unreadable"
		return res, err
	}
	if !on {
		res.Skipped = "commit_capture_artifacts is off"
		return res, nil
	}
	if err := probeUnfinished(vaultPath, "commit capture artifacts", outcomeNotCommitted); err != nil {
		res.Skipped = err.Error()
		slog.Warn("capture commit: skipped, a git operation is in progress or cannot be ruled out", "err", err)
		return res, nil
	}

	migrated, err := VaultMigrated(vaultPath)
	if err != nil {
		return res, fmt.Errorf("capture commit: %w", err)
	}
	raw, err := scanPorcelainPaths(vaultPath, DefaultTidyScanTimeout, valid)
	if err != nil {
		return res, err
	}
	entries := parsePorcelainZ(raw)
	deleted := map[string]bool{}
	for _, e := range entries {
		if strings.ContainsAny(e.Status, "DRC") {
			deleted[e.Path] = true
		}
	}
	swept, reported, deferred := classifyDirty(vaultPath, entries, migrated)
	allowed := map[string]bool{}
	for _, v := range valid {
		allowed[v] = true
	}
	var take []string
	for _, p := range swept {
		if allowed[p] && !deleted[p] {
			take = append(take, p)
		} else {
			res.Left = append(res.Left, p)
		}
	}
	res.Left = append(res.Left, reported...)
	res.Left = append(res.Left, deferred...)
	if captureCommitAfterScanHook != nil {
		captureCommitAfterScanHook()
	}
	if len(take) == 0 {
		res.Skipped = "nothing to commit"
		return res, nil
	}

	msg := fmt.Sprintf("capture: %d artifact%s", len(take), plural(len(take)))
	pr, err := CommitAndPushPaths(vaultPath, msg, take, false)
	if errors.Is(err, ErrVaultUnfinished) {
		// Started since the probe above: the same skip.
		res.Skipped = err.Error()
		slog.Warn("capture commit: skipped, a git operation is in progress or cannot be ruled out", "err", err)
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.Swept = take
	if pr != nil && pr.CommitSHA != "" {
		res.Committed = true
		res.CommitSHA = pr.CommitSHA
	}
	return res, nil
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
