// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package agentfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// ErrOwnershipUnknown reports that vp identified a git repository but could not
// learn whether a file is tracked by it, so it refused to touch the file
// (fail closed). Callers treat it as an Info-level "not modified", never as a
// reason to abort the wider operation.
var ErrOwnershipUnknown = errors.New("could not tell whether the file is tracked by git")

// ErrOutsideRoot reports a target that does not lie under the project root,
// either as named (an absolute path elsewhere, a `../` escape) or once its
// symlinks are resolved (a symlink inside the project pointing out of it).
// Nothing is read, created or written. This is a deliberate refusal: a project
// root owns the files under it, and writing through a link into somewhere the
// project does not own is exactly the surprise the ownership guard exists to
// prevent. No caller is allowed to opt out of it.
var ErrOutsideRoot = errors.New("target lies outside the project root")

// under reports whether p is base or inside it (lexically).
func under(base, p string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolvedLocation returns p with every symlink resolved. For a path that does
// not exist yet it resolves the deepest existing ancestor and re-appends the
// rest, so a symlinked directory pointing out of the project is still seen.
func resolvedLocation(p string) string {
	var rest []string
	for cur := p; ; {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				real = filepath.Join(real, rest[i])
			}
			return real
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
}

// danglingLink returns the first component between root and p that is a
// symlink EvalSymlinks cannot resolve. vp does not follow dangling link text:
// the destination is unknowable (and may be outside the project), so the target
// is refused. Missing components (not links) are fine.
func danglingLink(root, p string) (string, bool) {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." {
		return "", false
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return "", false // absent from here on; nothing below can be a link
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if _, err := filepath.EvalSymlinks(cur); err != nil {
				return cur, true
			}
		}
	}
	return "", false
}

// createExclusive creates an empty file at path only if nothing is there. O_EXCL
// does not follow a final-component symlink (dangling or not) and fails on it, so
// a link swapped in after the containment check is never written through.
// created is false when the path already exists: as a plain file, or as a
// symlink whose target exists and lies inside root (a safe in-project link,
// kept as is; the caller wires the resolved target). Any other existing link
// (dangling, or leading outside root) is ErrOutsideRoot.
func createExclusive(root, path string) (created bool, err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err == nil {
		return true, f.Close()
	}
	if !os.IsExist(err) {
		return false, err
	}
	if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		if real, rerr := filepath.EvalSymlinks(path); rerr == nil {
			if absRoot, aerr := filepath.Abs(root); aerr == nil && under(resolvedLocation(absRoot), real) {
				return false, nil
			}
		}
		return false, fmt.Errorf("%w: %s is a symlink; vp does not create through a link", ErrOutsideRoot, path)
	}
	return false, nil
}

// resolveTarget is the ONE place a target is resolved against root. It returns
// the target with every path absolute and Clean; callers use that same value for
// the ownership lookup and for every read, create, backup and write, so a
// lookup and a mutation can never address different files (a relative path is
// never left to resolve against the process cwd). A target that does not lie
// under root, as named or after resolving symlinks, is ErrOutsideRoot. An empty
// or missing root is an ErrOwnershipUnknown error, never "not a repository".
func resolveTarget(root string, t Target) (Target, error) {
	if root == "" {
		return Target{}, fmt.Errorf("%w: %s: empty project root", ErrOwnershipUnknown, displayOf(t))
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return Target{}, fmt.Errorf("%w: %s: %v", ErrOwnershipUnknown, displayOf(t), err)
	}
	if info, serr := os.Stat(absRoot); serr != nil || !info.IsDir() {
		return Target{}, fmt.Errorf("%w: %s: project root %s is not a directory", ErrOwnershipUnknown, displayOf(t), absRoot)
	}
	realRoot := resolvedLocation(absRoot)
	abs := func(p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(absRoot, p)
		}
		return filepath.Clean(p)
	}
	contained := func(p string, resolve bool) error {
		if !under(absRoot, p) && !under(realRoot, p) {
			return fmt.Errorf("%w: %s resolves to %s, outside %s", ErrOutsideRoot, displayOf(t), p, absRoot)
		}
		if resolve {
			if link, bad := danglingLink(absRoot, p); bad {
				return fmt.Errorf("%w: %s passes through %s, a symlink that does not resolve (vp does not follow dangling links)",
					ErrOutsideRoot, displayOf(t), link)
			}
			if real := resolvedLocation(p); !under(realRoot, real) {
				return fmt.Errorf("%w: %s is a symlink to %s, outside %s (vp does not write through a link out of the project)",
					ErrOutsideRoot, displayOf(t), real, absRoot)
			}
		}
		return nil
	}
	out := Target{DisplayName: t.DisplayName, Aliases: append([]string(nil), t.Aliases...)}
	path := t.Path
	if path == "" {
		path = t.DisplayName
	}
	if path == "" {
		return Target{}, fmt.Errorf("%w: target names no path", ErrOwnershipUnknown)
	}
	out.Path = abs(path)
	if err := contained(out.Path, true); err != nil {
		return Target{}, err
	}
	for _, n := range append([]string{t.DisplayName}, t.Aliases...) {
		if n == "" {
			continue
		}
		if err := contained(abs(n), false); err != nil {
			return Target{}, err
		}
	}
	return out, nil
}

// namesOf returns every absolute path under which the (resolved) target is
// reachable: the path as named and each candidate name joined to root. A
// tracked symlink is tracked by its NAME even when its target lies elsewhere.
func namesOf(root string, t Target) []string {
	var names []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			names = append(names, p)
		}
	}
	add(t.Path)
	add(t.DisplayName)
	for _, a := range t.Aliases {
		add(a)
	}
	return names
}

// guard resolves t against root once and asks git about it. It returns the
// resolved target to use for everything that follows.
func guard(root string, t Target) (Target, bool, error) {
	rt, err := resolveTarget(root, t)
	if err != nil {
		return Target{}, false, err
	}
	absRoot, _ := filepath.Abs(root)
	names := namesOf(absRoot, rt)
	own, err := storage.ProjectOwnership(absRoot, names...)
	if err != nil {
		return Target{}, false, fmt.Errorf("%w: %s: %v", ErrOwnershipUnknown, displayOf(t), err)
	}
	for _, n := range names {
		if own.IsTracked(n) {
			return rt, true, nil
		}
	}
	return rt, false, nil
}

// IsTracked reports whether git's index tracks t (by its path or any of its
// names), after resolving t against root once. A target outside root is an
// ErrOutsideRoot error; a repository that is identified but cannot answer wraps
// ErrOwnershipUnknown; a confirmed non-repository reports false. It is the one
// ownership question every writer in this package asks, and the one the absorb
// and upgrade callers reuse so they cannot disagree with Wire.
func IsTracked(root string, t Target) (bool, error) {
	_, tracked, err := guard(root, t)
	return tracked, err
}

func displayOf(t Target) string {
	if t.DisplayName != "" {
		return t.DisplayName
	}
	return t.Path
}

// EnsureExists creates an empty file at path (relative to root, or absolute)
// when it is absent, so a later Wire can add the managed block. It is the
// guarded replacement for an ad-hoc os.WriteFile: a path git tracks is never
// created or touched, including one tracked but absent from the work tree
// (sparse checkout), where creating an empty file would shadow the team's.
// created reports a file this call made; tracked reports that git owns path.
func EnsureExists(root, path string) (created, tracked bool, err error) {
	var rt Target
	rt, tracked, err = guard(root, Target{Path: path})
	if err != nil || tracked {
		return false, tracked, err
	}
	path = rt.Path
	created, err = createExclusive(root, path)
	return created, false, err
}

// DetectTracked reports the candidate agent files that git tracks but the work
// tree does not have (a sparse checkout, or a file deleted without staging).
// Detect finds only files on disk, so without this a tracked-but-absent
// AGENTS.md or CLAUDE.md would be silently re-created as an empty host-local
// file. Each row is a Skip. Only the known candidate names are asked about.
func DetectTracked(root string) ([]Skip, error) {
	var names []string
	for _, c := range candidates {
		abs := filepath.Join(root, c.rel)
		if _, err := os.Lstat(abs); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			continue
		}
		names = append(names, abs)
	}
	if len(names) == 0 {
		return nil, nil
	}
	own, err := storage.ProjectOwnership(root, names...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOwnershipUnknown, err)
	}
	var skips []Skip
	for _, c := range candidates {
		if own.IsTracked(filepath.Join(root, c.rel)) {
			skips = append(skips, Skip{
				DisplayName: c.rel,
				Reason:      "tracked by git but absent from the worktree (sparse checkout?) — not created",
			})
		}
	}
	return skips, nil
}
