// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Ownership is git's answer to "does the team own these paths?" for a project
// root. Repo is false only when the root is provably not inside a git work tree
// (today's behavior: every path is host-local). Tracked is keyed by the path
// exactly as the caller named it.
type Ownership struct {
	Repo    bool
	Tracked map[string]bool
}

// IsTracked reports whether the named path is tracked. A path never asked about
// is not tracked.
func (o Ownership) IsTracked(path string) bool { return o.Tracked[path] }

// trackedLookupTimeout bounds one ls-files / rev-parse call.
const trackedLookupTimeout = 10 * time.Second

// ProjectOwnership answers, for each of paths, whether git's INDEX tracks it
// (or, for a directory, anything under it). It is the one primitive every
// writer of a project agent file consults before it touches a path, so a team's
// shared CLAUDE.md, AGENTS.md or .claude/ is never rewritten as if it were
// host-local.
//
// # Contract
//
//   - root must be an existing directory; an empty or missing root is an error,
//     never "not a repository".
//   - Repo identification: a `.git` entry (file or directory) found by walking up
//     from root, else `git rev-parse --show-toplevel`. A marker with git failing
//     or missing is an ERROR (the repo is identified, so no write may proceed
//     on a guess). No marker and git reporting "not a git repository" is a
//     confirmed non-repo: Repo=false, nothing tracked. No marker and git absent
//     cannot prove a repo and is also Repo=false.
//   - Ownership is defined by the index (git ls-files --cached): a staged-new
//     path is tracked; a sparse/skip-worktree path is tracked though absent from
//     the worktree; a staged deletion (`git rm --cached`) is NOT tracked.
//   - A path is tracked when the path as named (relative to root) is tracked, or
//     when its symlink target, if that lies inside the work tree, is tracked.
//     A path outside the work tree entirely is not repo-owned by that path.
//   - Every git call runs through SafeGitEnv (literal pathspecs; GIT_DIR,
//     GIT_WORK_TREE and GIT_INDEX_FILE stripped), so path arguments are plain
//     names, never pathspec magic, and an inherited git environment cannot
//     redirect the lookup to another repository's index.
//
// paths are absolute, or relative to root.
func ProjectOwnership(root string, paths ...string) (Ownership, error) {
	if root == "" {
		return Ownership{}, errors.New("project ownership: empty project root")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return Ownership{}, fmt.Errorf("project ownership: resolve %s: %w", root, err)
	}
	if info, serr := os.Stat(absRoot); serr != nil {
		return Ownership{}, fmt.Errorf("project ownership: stat project root: %w", serr)
	} else if !info.IsDir() {
		return Ownership{}, fmt.Errorf("project ownership: %s is not a directory", absRoot)
	}
	marker := hasGitMarker(absRoot)

	out, _, err := gitCmdStdin(absRoot, trackedLookupTimeout, "", "rev-parse", "--show-toplevel")
	if err != nil {
		if !marker && (isNotARepoErr(err) || errors.Is(err, exec.ErrNotFound)) {
			return Ownership{Repo: false, Tracked: map[string]bool{}}, nil
		}
		return Ownership{}, fmt.Errorf("project ownership: %s is in a git repository but git cannot answer: %w", absRoot, err)
	}
	top := strings.TrimSpace(out)
	if top == "" {
		return Ownership{}, fmt.Errorf("project ownership: git returned no work-tree top for %s", absRoot)
	}
	if real, rerr := filepath.EvalSymlinks(top); rerr == nil {
		top = real
	}
	realRoot := absRoot
	if real, rerr := filepath.EvalSymlinks(absRoot); rerr == nil {
		realRoot = real
	}

	own := Ownership{Repo: true, Tracked: map[string]bool{}}
	// Per directory the lookup runs from, the specs it asks about and who named them.
	type ask struct {
		name string
		rel  string
	}
	byDir := map[string][]ask{}
	for _, p := range paths {
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(absRoot, p)
		}
		abs = filepath.Clean(abs)
		own.Tracked[p] = false
		// (1) the path as named. Resolve only the directory part's alias between
		// absRoot and realRoot so a root reached through a symlink still matches.
		if rel, ok := relInside(realRoot, abs); ok {
			byDir[realRoot] = append(byDir[realRoot], ask{p, rel})
		} else if rel, ok := relInside(absRoot, abs); ok {
			byDir[absRoot] = append(byDir[absRoot], ask{p, rel})
		} else if rel, ok := relInside(top, abs); ok {
			byDir[top] = append(byDir[top], ask{p, rel})
		}
		// (2) the symlink target, only when it lies inside the work tree.
		if target, terr := filepath.EvalSymlinks(abs); terr == nil && target != abs {
			if rel, ok := relInside(top, target); ok {
				byDir[top] = append(byDir[top], ask{p, rel})
			}
		}
	}
	for dir, asks := range byDir {
		args := []string{"ls-files", "--cached", "-z", "--"}
		for _, a := range asks {
			args = append(args, a.rel, a.rel+"/")
		}
		listing, _, lerr := gitCmdStdin(dir, trackedLookupTimeout, "", args...)
		if lerr != nil {
			return Ownership{}, fmt.Errorf("project ownership: git ls-files in %s: %w", dir, lerr)
		}
		for name := range strings.SplitSeq(listing, "\x00") {
			if name == "" {
				continue
			}
			for _, a := range asks {
				if name == a.rel || strings.HasPrefix(name, a.rel+"/") {
					own.Tracked[a.name] = true
				}
			}
		}
	}
	return own, nil
}

// hasGitMarker reports a `.git` entry (file or directory) at dir or any ancestor.
func hasGitMarker(dir string) bool {
	for d := dir; ; {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return false
		}
		d = parent
	}
}

// isNotARepoErr reports git's "not a git repository" refusal.
func isNotARepoErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not a git repository")
}

// relInside returns path relative to base, with ok=false when path is base
// itself or lies outside it.
func relInside(base, path string) (string, bool) {
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}
