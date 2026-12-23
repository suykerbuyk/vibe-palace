// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package memory

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// original is one native file a harvest drained: where it is, what was read
// from it, and the vault memory rel that now stands for it (empty for the
// MEMORY.md index, which is never copied).
type original struct {
	path string
	dest string
	read []byte
	meta storage.MemoryMeta
	body string
}

// originalsRule says what may be deleted in this vault. keep set: nothing
// drained is deleted, for that reason; quiet: it is a standing setting, not
// worth a log line on every run. confirm: each original needs its content on
// the vault's branch. Neither: no commit is ever expected (no repository).
type originalsRule struct {
	keep    string
	quiet   bool
	confirm bool
}

// originalsRuleFor reads the host setting and the vault's git shape. It runs no
// git process when git_enabled is false or unreadable.
func originalsRuleFor(vaultRoot string) originalsRule {
	if err := storage.RefuseIfGitDisabled(vaultRoot, "confirm harvested memory"); err != nil {
		if !errors.Is(err, storage.ErrGitDisabled) {
			return originalsRule{keep: "git_enabled cannot be read, so no commit can be confirmed"}
		}
		// A stat, not a git call: a repository someone else manages can still
		// discard the copy.
		if _, serr := os.Lstat(filepath.Join(vaultRoot, ".git")); errors.Is(serr, fs.ErrNotExist) {
			return originalsRule{}
		}
		return originalsRule{keep: "git_enabled = false and the vault has a .git entry, so no commit can be confirmed", quiet: true}
	}
	state, err := storage.InspectVaultGit(vaultRoot)
	switch state {
	case storage.VaultNotGit:
		return originalsRule{}
	case storage.VaultGitOK:
		return originalsRule{confirm: true}
	case storage.VaultGitNested:
		return originalsRule{keep: "the vault is inside another repository, which vp never commits"}
	case storage.VaultGitUnavailable:
		return originalsRule{keep: "the vault has a .git entry but git is not available"}
	}
	return originalsRule{keep: fmt.Sprintf("git cannot use the vault repository: %v", err)}
}

// afterConfirmHook runs between an original's confirmation and its last
// compare. Production leaves it a no-op; a test edits the file there.
var afterConfirmHook = func(path string) {}

// removeOriginals deletes the originals the vault is shown to hold, then the
// index if none of them stayed. An original it cannot show is recorded in
// res.KeptHostLocal and left for a later harvest.
func removeOriginals(opts Options, res *Result, drained, index []original) error {
	rule := originalsRuleFor(opts.VaultRoot)
	var reasons []string
	keep := func(o original, why string) {
		res.KeptHostLocal = append(res.KeptHostLocal, filepath.Base(o.path))
		if !slices.Contains(reasons, why) {
			reasons = append(reasons, why)
		}
	}
	// remove compares once more immediately before the unlink: Claude may have
	// rewritten the file since it was read. The instant between the compare and
	// the remove stays open.
	remove := func(o original) error {
		now, err := os.ReadFile(o.path)
		if err != nil && !os.IsNotExist(err) || err == nil && !bytes.Equal(now, o.read) {
			keep(o, filepath.Base(o.path)+" changed or became unreadable during the harvest")
			return nil
		}
		if err := os.Remove(o.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("delete host-local %s: %w", o.path, err)
		}
		res.DeletedHostLocal = append(res.DeletedHostLocal, filepath.Base(o.path))
		return nil
	}

	for _, o := range drained {
		if rule.keep != "" {
			keep(o, rule.keep)
			continue
		}
		if rule.confirm {
			if why := notOnBranch(opts, o); why != "" {
				keep(o, why)
				continue
			}
		}
		afterConfirmHook(o.path)
		if err := remove(o); err != nil {
			return err
		}
	}
	// A surviving file needs its index to be recalled.
	indexStays := len(res.KeptHostLocal) > 0
	for _, o := range index {
		if indexStays {
			res.KeptHostLocal = append(res.KeptHostLocal, filepath.Base(o.path))
			continue
		}
		if err := remove(o); err != nil {
			return err
		}
	}

	res.KeptReason = strings.Join(reasons, "; ")
	if res.KeptReason != "" && !rule.quiet {
		slog.Warn("memory harvest: native files kept", "count", len(res.KeptHostLocal), "why", res.KeptReason)
	}
	return nil
}

// notOnBranch returns why the vault's branch does not hold o's content, or ""
// when it does. The worktree copy proves nothing: it may be uncommitted,
// ignored, or committed on a detached HEAD.
func notOnBranch(opts Options, o original) string {
	rel := path.Join("Projects", opts.Project, "memory", o.dest)
	blob, branch, found, err := storage.ReadBranchBlob(opts.VaultRoot, rel)
	if err != nil {
		return err.Error()
	}
	if !found {
		return fmt.Sprintf("%s is not on %s", rel, branch)
	}
	meta, body, err := storage.ParseMemoryFile(blob)
	if err != nil || !memoryEqual(meta, body, o.meta, o.body) {
		return fmt.Sprintf("%s on %s differs from the native file", rel, branch)
	}
	return ""
}

// conflictCopyHolding returns the rel of an existing "<stem>.harvested-<ts>"
// sibling of rel that already holds meta and body. The caller holds rel's lock.
func conflictCopyHolding(vault *storage.Vault, project, rel string, meta storage.MemoryMeta, body string) (string, bool) {
	abs, err := vault.MemoryFile(project, rel)
	if err != nil {
		return "", false
	}
	entries, err := os.ReadDir(filepath.Dir(abs))
	if err != nil {
		return "", false
	}
	ext := filepath.Ext(rel)
	prefix := strings.TrimSuffix(rel, ext) + ".harvested-"
	for _, e := range entries {
		stamp, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok {
			continue
		}
		if stamp, ok = strings.CutSuffix(stamp, ext); !ok {
			continue
		}
		if _, err := strconv.ParseInt(stamp, 10, 64); err != nil {
			continue
		}
		m, b, err := vault.ReadMemory(project, e.Name())
		if err == nil && memoryEqual(m, b, meta, body) {
			return e.Name(), true
		}
	}
	return "", false
}
