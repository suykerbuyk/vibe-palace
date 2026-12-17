// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package hook

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// OwnedSet collects the vault-relative paths ONE hook run wrote, so the
// detached `vp drain archives` child can commit exactly those and nothing else
// (storage.CommitOwnedCaptureArtifacts). It is armed before the run's first
// write and appended to as each writer succeeds, so a later failure never
// loses what an earlier writer already left on disk. It runs no git.
type OwnedSet struct {
	vaultRoot string
	project   string
	paths     []string
	seen      map[string]bool

	surfaceRel string
	// surface snapshot, taken before this run's first write.
	surfaceBefore  []byte
	surfaceExisted bool
	surfaceErr     error // the snapshot could not be read: "could not prove unchanged"
}

// NewOwnedSet arms an owned set for project in vaultRoot and snapshots the
// project's .surface stamp as it is BEFORE this run writes anything.
func NewOwnedSet(vaultRoot, project string) *OwnedSet {
	o := &OwnedSet{
		vaultRoot:  vaultRoot,
		project:    project,
		seen:       map[string]bool{},
		surfaceRel: path.Join("Projects", project, ".surface"),
	}
	data, err := os.ReadFile(filepath.Join(vaultRoot, filepath.FromSlash(o.surfaceRel)))
	switch {
	case err == nil:
		o.surfaceBefore, o.surfaceExisted = data, true
	case errors.Is(err, fs.ErrNotExist):
	default:
		o.surfaceErr = err
	}
	return o
}

// AddRel records a vault-relative path. A path that is not cleanly inside the
// vault is dropped; the committer validates again, this only keeps junk out.
func (o *OwnedSet) AddRel(rel string) {
	if o == nil || rel == "" {
		return
	}
	rel = filepath.ToSlash(rel)
	if path.IsAbs(rel) || path.Clean(rel) != rel || rel == ".." || strings.HasPrefix(rel, "../") {
		slog.Warn("hook: not recording a path outside the vault as owned", "path", rel)
		return
	}
	if !o.seen[rel] {
		o.seen[rel] = true
		o.paths = append(o.paths, rel)
	}
}

// AddAbs records an absolute path under the vault root.
func (o *OwnedSet) AddAbs(abs string) {
	if o == nil || abs == "" {
		return
	}
	rel, err := filepath.Rel(o.vaultRoot, abs)
	if err != nil {
		slog.Warn("hook: not recording a path outside the vault as owned", "path", abs)
		return
	}
	o.AddRel(rel)
}

// AddIfExists records abs only when a file is there (a detached signature that
// signing may not have written).
func (o *OwnedSet) AddIfExists(abs string) {
	if _, err := os.Lstat(abs); err == nil {
		o.AddAbs(abs)
	}
}

// Paths settles the project's .surface stamp and returns the owned list.
//
// The stamp is owned only when THIS run changed it: absent before and present
// now, or present before and different now. A snapshot or final read that
// failed means "could not prove unchanged", so the stamp is NOT added and a
// Warn says so. An unchanged stamp is never added, so stamp dirt another
// writer left stays untouched.
func (o *OwnedSet) Paths() []string {
	if o == nil {
		return nil
	}
	if !o.seen[o.surfaceRel] {
		o.settleSurface()
	}
	return append([]string(nil), o.paths...)
}

func (o *OwnedSet) settleSurface() {
	if o.surfaceErr != nil {
		slog.Warn("hook: .surface snapshot could not be read; not claiming the stamp", "path", o.surfaceRel, "err", o.surfaceErr)
		return
	}
	now, err := os.ReadFile(filepath.Join(o.vaultRoot, filepath.FromSlash(o.surfaceRel)))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return
	case err != nil:
		slog.Warn("hook: .surface could not be re-read; not claiming the stamp", "path", o.surfaceRel, "err", err)
		return
	}
	if !o.surfaceExisted || !bytes.Equal(o.surfaceBefore, now) {
		o.AddRel(o.surfaceRel)
	}
}

// OptedIn reports whether the host lets capture artifacts be committed. An
// unreadable setting is a Warn and counts as no: nothing is handed off.
func OptedIn() bool {
	on, err := storage.HostCommitCaptureArtifacts()
	if err != nil {
		slog.Warn("hook: capture-artifact commit setting unreadable; not handing off a commit", "err", err)
		return false
	}
	return on
}
