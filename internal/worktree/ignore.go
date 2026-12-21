// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// ignoreLockName is the advisory lock, in the git COMMON dir, that serializes
// every vp writer of info/exclude and holds across a whole create. It uses the
// project's named-file lock idiom (vaultlock.AcquireFileWithTimeout, ADR-003),
// like the Codex marker lock.
const ignoreLockName = "vp-ignore.lock"

// ignoreLockBudget bounds the wait for that lock. A holder keeps it for one
// `git worktree add`, so contention is brief; the budget only stops a stuck
// holder from hanging a create forever. A variable so a test can shorten it.
var ignoreLockBudget = 10 * time.Second

// IgnoreGuard is the result of EnsureVPIgnored. It HOLDS the exclude lock until
// Commit or Rollback, so a failed create can take back exactly the line it added
// without un-ignoring a worktree another vp create made in the meantime.
type IgnoreGuard struct {
	release func() error
	exclude string // absolute path of the shared info/exclude
	added   string // the rule line this call appended ("/.vp/\n"); "" when nothing was added
	sep     string // the newline this call put before it because the file lacked a final one
	existed bool   // info/exclude existed before this call
	done    bool
}

// Added reports whether this call changed the exclude file.
func (g *IgnoreGuard) Added() bool { return g != nil && g.added != "" }

// Commit keeps whatever the guard added and releases the lock. It is idempotent.
func (g *IgnoreGuard) Commit() error {
	if g == nil || g.done {
		return nil
	}
	g.done = true
	return g.release()
}

// Rollback removes exactly the bytes this call appended (nothing else, so a line
// an operator added meanwhile survives) and releases the lock. When this call
// created info/exclude and the file is empty afterwards, the file is removed so
// the pre-call state is restored byte for byte. It is idempotent.
func (g *IgnoreGuard) Rollback() error {
	if g == nil || g.done {
		return nil
	}
	g.done = true
	defer func() { _ = g.release() }()
	if g.added == "" {
		return nil
	}
	data, err := os.ReadFile(g.exclude)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("roll back %s: %w", g.exclude, err)
	}
	i := bytes.LastIndex(data, []byte(g.added))
	if i < 0 {
		return nil // someone else already removed it
	}
	// Remove the rule line. The separator newline we may have put before it is
	// removed only when nothing follows the line: if an operator appended after
	// us, that newline is the boundary between THEIR bytes and the line before
	// it, and taking it would fuse the two ("# mine" + "their-line").
	start, end := i, i+len(g.added)
	if g.sep != "" && end == len(data) && start > 0 && data[start-1] == '\n' {
		start--
	}
	out := append(append([]byte{}, data[:start]...), data[end:]...)
	if len(out) == 0 && !g.existed {
		if err := os.Remove(g.exclude); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("roll back %s: %w", g.exclude, err)
		}
		return nil
	}
	// WriteFile truncates in place, so an existing file keeps its mode.
	if err := os.WriteFile(g.exclude, out, 0o644); err != nil {
		return fmt.Errorf("roll back %s: %w", g.exclude, err)
	}
	return nil
}

// EnsureVPIgnored guarantees that <root>/.vp/ is ignored by git before the
// caller creates anything under it. It is THE shared helper: every vp path that
// creates under .vp/ (worktree create; the scratch helper) goes through it, so
// no project needs a tracked .gitignore edit to be safe, and none is made.
//
// root must be the repository's main-worktree path. When .vp/ is already ignored
// (a tracked .gitignore, a whitelist-style ignore, an earlier call) nothing is
// written. Otherwise the repository's SHARED info/exclude (the common git dir, so
// it is the same file from any linked worktree) gets one appended line.
//
// It REFUSES, writing nothing, when .vp/ exists, is not ignored and holds
// content: that content is not vp's to hide.
//
// under names the concrete directories (relative to .vp, e.g. "wt/<name>") the
// caller is about to create; each must be ignored too, in addition to .vp/
// itself, and a child-only rule never counts as ignoring .vp/.
//
// The returned guard holds a lock until Commit or Rollback. The caller commits
// when its create succeeded and rolls back when it did not.
func EnsureVPIgnored(root string, under ...string) (*IgnoreGuard, error) {
	l := Layout{Root: root}
	common, err := gitAbsPath(root, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, fmt.Errorf("locate the git directory of %s: %w", root, err)
	}
	exclude, err := gitAbsPath(root, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return nil, fmt.Errorf("locate info/exclude of %s: %w", root, err)
	}

	release, err := vaultlock.AcquireFileWithTimeout(context.Background(),
		filepath.Join(common, ignoreLockName), ignoreLockBudget)
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", filepath.Join(common, ignoreLockName), err)
	}
	g := &IgnoreGuard{release: release, exclude: exclude}
	fail := func(err error) (*IgnoreGuard, error) {
		_ = g.Rollback()
		return nil, err
	}

	ignored, err := vpIsIgnored(l, under)
	if err != nil {
		return fail(err)
	}
	if ignored {
		return g, nil
	}

	if ents, derr := os.ReadDir(l.VP()); derr == nil && len(ents) > 0 {
		return fail(fmt.Errorf("%s exists, is not ignored by git and holds content (%d entries): "+
			"vp will not hide it. Add %q to .gitignore or .git/info/exclude yourself, or move it away",
			l.VP(), len(ents), vpIgnoreLine))
	}

	existing, rerr := os.ReadFile(exclude)
	switch {
	case rerr == nil:
		g.existed = true
	case os.IsNotExist(rerr):
	default:
		return fail(fmt.Errorf("read %s: %w", exclude, rerr))
	}
	for _, line := range strings.Split(string(existing), "\n") {
		if strings.TrimSpace(line) == vpIgnoreLine {
			return fail(fmt.Errorf("%s already lists %q but git does not ignore %s "+
				"(a later rule or a negation overrides it); fix that rule", exclude, vpIgnoreLine, l.VP()))
		}
	}

	add := vpIgnoreLine + "\n"
	sep := ""
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		sep = "\n"
	}
	if err := os.MkdirAll(filepath.Dir(exclude), 0o755); err != nil {
		return fail(fmt.Errorf("create %s: %w", filepath.Dir(exclude), err))
	}
	// O_APPEND, never a whole-file rewrite: an operator editing the file at the
	// same moment (who does not take our lock) keeps their line, and an existing
	// file keeps its mode.
	f, err := os.OpenFile(exclude, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return fail(fmt.Errorf("open %s: %w", exclude, err))
	}
	_, werr := f.WriteString(sep + add)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		return fail(fmt.Errorf("append to %s: %w", exclude, errors.Join(werr, cerr)))
	}
	g.added, g.sep = add, sep

	// Prove the line took effect; an unverified guard is the silent-guard defect.
	if ok, err := vpIsIgnored(l, under); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("added %q to %s but git still does not ignore %s (overridden by a later rule?)",
				vpIgnoreLine, exclude, l.VP())
		}
		return fail(err)
	}
	return g, nil
}

// vpIsIgnored asks git whether <root>/.vp/ is ignored: the directory itself AND
// every concrete directory in under, all of which must be ignored. It reuses
// storage.GitPathIgnored, the one sanctioned owner of `git check-ignore` (the
// command refuses vp's literal-pathspec mode, and sourceaudit's
// literal-pathspec-opt-out rule allows the opt-out nowhere else).
func vpIsIgnored(l Layout, under []string) (bool, error) {
	for _, probe := range l.ignoreProbes(under...) {
		ignored, err := storage.GitPathIgnored(l.Root, probe)
		if err != nil {
			return false, fmt.Errorf("git check-ignore: %w", err)
		}
		if !ignored {
			return false, nil
		}
	}
	return true, nil
}

// gitAbsPath runs a git rev-parse path query in dir and returns the answer as an
// absolute path (git prints a relative one for the primary checkout).
func gitAbsPath(dir string, args ...string) (string, error) {
	out, err := runGit(dir, args...)
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(out)
	if p == "" {
		return "", fmt.Errorf("git %s printed nothing", args[0])
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return filepath.Clean(p), nil
}
