// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package worktree

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Orphans: reconcile and list used to enumerate git's REGISTRY only, so a path
// under a worktree root that git does not know (the residue of an interrupted
// removal, a hand-deleted registration, a stray file) was invisible to the one
// tool whose job is to report off-convention state, and create/remove then failed
// with misleading errors. This file is the one producer of that report. It only
// REPORTS: nothing here removes, moves or writes anything (ADR-017 decision 6).

const (
	// orphanRole is the Role of an entry that is not a registered worktree.
	orphanRole = "orphan"

	// claimSentinelPrefix is the file-name prefix of a capture claim sentinel
	// (internal/hook/claim.go claimPrefix); claimDirName is its directory
	// (hook.claimDirName). They are repeated here, not imported, because this
	// package must not depend on the hook layer; TestClaimNamesMatchTheHook pins
	// them to the source.
	claimSentinelPrefix = "claimed-"
	claimDirName        = ".vibe-palace"

	// orphanScanCap bounds the scan of one orphan directory. A directory with more
	// entries than this is reported as "not sentinel-only" with the count as a
	// lower bound: a bounded walk must never call a large tree safe to delete.
	orphanScanCap = 64
)

// Orphans returns the unregistered children of both worktree roots, in the same
// form Reconcile reports them (role "orphan", verdict "keep"), sorted by path.
func (m *Manager) Orphans() ([]ReconcileEntry, error) {
	if err := m.ensureRepo(); err != nil {
		return nil, err
	}
	entries, err := m.List(true)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	return orphansOf(Layout{Root: entries[0].Path}, entries)
}

// orphansOf lists every direct child of each worktree root that is not one of
// the registered worktree paths. registered is git's own list (List(true)): EVERY
// porcelain record counts, prunable ones included, because a registered tree whose
// directory is damaged is still a registration, not an orphan. The root is git's
// canonical main-worktree path, the same form the registered paths are in, so a
// symlinked Manager.Root cannot turn a live tree into an orphan.
//
// Enumeration is deliberately NOT capped: every direct child of a root is
// reported (the contract). Only the inspection of an orphan directory's content
// (scanOrphanDir) is bounded.
//
// A root that does not exist is no entries. Any OTHER read error (the root is a
// file, permission denied) is returned: a reporter that silently skips a root it
// cannot read answers "clean" about something it did not look at.
func orphansOf(l Layout, registered []Entry) ([]ReconcileEntry, error) {
	known := make(map[string]bool, len(registered))
	for _, e := range registered {
		known[filepath.Clean(e.Path)] = true
	}
	var out []ReconcileEntry
	for _, root := range l.WtRoots() {
		kids, err := os.ReadDir(root)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("scan worktree root %s: %w", root, err)
		}
		for _, k := range kids {
			p := filepath.Join(root, k.Name())
			if known[p] {
				continue
			}
			out = append(out, orphanEntry(p, k, l.IsLegacyChild(p)))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// orphanEntry classifies one unregistered child. The verdict is always keep.
func orphanEntry(path string, d os.DirEntry, legacy bool) ReconcileEntry {
	e := ReconcileEntry{
		Path:    path,
		Name:    d.Name(),
		Role:    orphanRole,
		Legacy:  legacy,
		Verdict: "keep",
	}
	switch {
	case d.Type()&os.ModeSymlink != 0:
		e.Kind = "symlink"
	case d.IsDir():
		e.Kind = "dir"
	default:
		e.Kind = "file"
	}
	if e.Kind != "dir" {
		e.Reason = fmt.Sprintf("unregistered path: a %s under a worktree root that git does not know; it blocks a same-name create. Inspect it, then delete it yourself (vp never does)", e.Kind)
		return e
	}
	only, n, capped, unreadable := scanOrphanDir(path)
	e.SentinelOnly = only
	switch {
	case unreadable:
		e.Reason = "unregistered path: a directory whose contents could not be inspected (unreadable), so its state is unknown. Inspect it yourself; vp never deletes it"
	case only:
		e.Reason = "unregistered path: a directory holding only capture claim sentinels (host-local state), not a worktree; it blocks a same-name create. Inspect it, then delete it yourself (vp never does)"
	case n == 0:
		e.Reason = "unregistered path: an empty directory, not a worktree; it blocks a same-name create. Delete it yourself (vp never does)"
	default:
		count := fmt.Sprintf("%d", n)
		if capped {
			count = fmt.Sprintf("more than %d", orphanScanCap)
		}
		e.Reason = fmt.Sprintf("unregistered path: a directory (%s entries) that git does not know; not a worktree. Inspect it; vp never deletes it", count)
	}
	return e
}

// scanOrphanDir decides whether dir holds NOTHING but capture claim sentinels:
// exactly one entry, a real (non-symlink) .vibe-palace directory, whose entries
// are all CONFIRMED regular files named claimed-*. It reads at most orphanScanCap
// entries, never follows a symlink, and errs toward false: capped, nested,
// unexpected or unresolvable content is "not sentinel-only". unreadable is the
// explicit unknown state (the directory could not be opened or read), which the
// caller must not describe as empty. It returns the top-level entry count
// (capped) for the reason text.
//
// ONLY this content inspection is bounded. Root enumeration (orphansOf) reports
// EVERY child of a worktree root; that is the contract, not an omission.
func scanOrphanDir(dir string) (sentinelOnly bool, entries int, capped, unreadable bool) {
	top, err := readDirCapped(dir)
	if err != nil {
		return false, 0, false, true
	}
	entries, capped = len(top.names), top.capped
	if capped || entries != 1 || top.names[0] != claimDirName || !top.dirs[0] {
		return false, entries, capped, false
	}
	inner, err := readDirCapped(filepath.Join(dir, claimDirName))
	if err != nil {
		return false, entries, capped, true
	}
	if inner.capped || len(inner.names) == 0 {
		return false, entries, capped, false
	}
	for i, name := range inner.names {
		if !strings.HasPrefix(name, claimSentinelPrefix) || inner.dirs[i] || !inner.regular[i] {
			return false, entries, capped, false
		}
	}
	return true, entries, capped, false
}

type cappedDir struct {
	names   []string
	dirs    []bool // CONFIRMED real directory (not a symlink to one)
	regular []bool // CONFIRMED regular file
	capped  bool
}

// entryInfo resolves an entry whose DirEntry.Type() is the zero mode. A zero type
// is both the normal spelling of a regular file AND what some filesystems return
// when they supply no type at all, so it proves nothing: the type is read with an
// Lstat-style Info call. It is a variable only so a test can prove an
// unresolvable or misreported entry never yields sentinel_only.
var entryInfo = func(d os.DirEntry) (os.FileInfo, error) { return d.Info() }

// classifyEntry returns whether d is a confirmed directory and a confirmed
// regular file. An entry whose type cannot be established is neither.
func classifyEntry(d os.DirEntry) (isDir, isRegular bool) {
	t := d.Type()
	if t != 0 {
		return t.IsDir(), false // symlinks, devices, pipes, sockets: not regular
	}
	fi, err := entryInfo(d)
	if err != nil {
		return false, false
	}
	return fi.Mode().IsDir(), fi.Mode().IsRegular()
}

// readDirCapped reads up to orphanScanCap+1 entries so "more than the cap" is
// knowable without reading a huge directory whole.
func readDirCapped(dir string) (cappedDir, error) {
	f, err := os.Open(dir)
	if err != nil {
		return cappedDir{}, err
	}
	defer f.Close()
	kids, err := f.ReadDir(orphanScanCap + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return cappedDir{}, err
	}
	var c cappedDir
	if len(kids) > orphanScanCap {
		c.capped = true
		kids = kids[:orphanScanCap]
	}
	for _, k := range kids {
		isDir, isReg := classifyEntry(k)
		c.names = append(c.names, k.Name())
		c.dirs = append(c.dirs, isDir)
		c.regular = append(c.regular, isReg)
	}
	return c, nil
}

// unregisteredPathError is the create/remove refusal for a path that exists under
// a worktree root but is not a registered worktree. It says what the path is
// (a directory, file or symlink), points at the reporter, and never deletes.
func unregisteredPathError(path string) error {
	kind := "path"
	if fi, err := os.Lstat(path); err == nil {
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			kind = "symlink"
		case fi.IsDir():
			kind = "directory"
		default:
			kind = "file"
		}
	}
	return fmt.Errorf("%s is an unregistered path (a %s that git does not know), not a vp worktree: "+
		"run `vp worktree reconcile` to see it, then inspect it and delete it yourself", path, kind)
}

// isRegistered reports whether path is one of git's registered worktrees.
func (m *Manager) isRegistered(path string) bool {
	entries, err := m.List(true)
	if err != nil {
		return false
	}
	want := filepath.Clean(path)
	for _, e := range entries {
		if filepath.Clean(e.Path) == want {
			return true
		}
	}
	return false
}
