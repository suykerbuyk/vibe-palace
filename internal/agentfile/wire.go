// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package agentfile

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ResultKind classifies what Wire did to the target file.
type ResultKind int

const (
	// Unchanged means the block was already present with the current content hash.
	Unchanged ResultKind = iota
	// Added means no block existed before; one was appended.
	Added
	// Updated means a block existed but had different content; it was replaced in place.
	Updated
	// SkippedTracked means git tracks the file, so it belongs to the team and
	// was not read, created or modified.
	SkippedTracked
)

// Result is what Wire reports back to the caller. PrevSha is the sha from
// the previous opening delimiter when Kind is Updated, so the caller can
// surface "updated (was abc1234)" in status rows if useful.
type Result struct {
	Kind    ResultKind
	PrevSha string
}

// ScanBlock reads path and reports whether a managed block is present and,
// if so, what sha the opening delimiter carries. Returns (sha, true, nil) on
// a present block, ("", false, nil) when no block exists, and ("", false,
// err) only on IO errors other than NotExist.
func ScanBlock(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	existing := blockRegexp.Find(data)
	if existing == nil {
		return "", false, nil
	}
	if m := shaRegexp.FindSubmatch(existing); m != nil {
		return string(m[1]), true, nil
	}
	return "", true, nil
}

// blockRegexp matches the full managed block, including both delimiters.
// Non-greedy `.*?` under (?s) keeps us from swallowing a second block if one
// is somehow present.
var blockRegexp = regexp.MustCompile(`(?s)<!-- vibe-palace:begin[^>]*-->.*?<!-- vibe-palace:end -->`)

// FindBlock returns the byte offsets of the managed block in data, or
// (-1, -1) when no block is present. Used by absorb and drift-detection
// callers that need to strip or inspect content outside the block.
func FindBlock(data []byte) (start, end int) {
	loc := blockRegexp.FindIndex(data)
	if loc == nil {
		return -1, -1
	}
	return loc[0], loc[1]
}

// shaRegexp extracts the content-hash token from an opening delimiter.
var shaRegexp = regexp.MustCompile(`sha=([0-9a-f]+)`)

// Wire reads target.Path, appends or refreshes the vibe-palace managed block
// idempotently, and writes atomically (tmp + fsync + rename) so a crash
// mid-write cannot corrupt the host file. Content outside the delimiters is
// preserved byte-for-byte. CRLF line endings are preserved when the existing
// file uses them.
//
// root is the project root the target belongs to. Before anything is read or
// written, Wire asks git whether the target is tracked: a tracked file is the
// team's, not this host's, and is returned as SkippedTracked with nothing
// touched. A repository that cannot answer returns an error wrapping
// ErrOwnershipUnknown, also with nothing touched. A target outside root (as
// named or through a symlink) is ErrOutsideRoot, nothing touched. Relative
// paths resolve against root, never the process cwd. An empty or unusable root is
// such an error, never "not a repository". The root is an argument, not a
// Target field, so a caller cannot reach the writer without naming one.
func Wire(root string, target Target) (Result, error) {
	rt, tracked, err := guard(root, target)
	if err != nil {
		return Result{}, err
	}
	if tracked {
		return Result{Kind: SkippedTracked}, nil
	}
	// rt, not target: the SAME resolved absolute path the lookup used.
	rt.Path = resolvedLocation(rt.Path) // write the file itself, never replace a link
	return wire(rt)
}

// wire is the unguarded writer. Unexported on purpose: every exported entry
// point (Wire, EnsureManaged, WireAll) consults git first.
func wire(target Target) (Result, error) {
	data, err := os.ReadFile(target.Path)
	if err != nil {
		return Result{}, fmt.Errorf("read %s: %w", target.Path, err)
	}

	useCRLF := bytes.Contains(data, []byte("\r\n"))
	eol := "\n"
	if useCRLF {
		eol = "\r\n"
	}

	newBlock := managedBlock()
	if useCRLF {
		newBlock = strings.ReplaceAll(newBlock, "\n", "\r\n")
	}

	existing := blockRegexp.Find(data)
	if existing != nil {
		var prevSha string
		if m := shaRegexp.FindSubmatch(existing); m != nil {
			prevSha = string(m[1])
		}
		if bytes.Equal(existing, []byte(newBlock)) {
			return Result{Kind: Unchanged, PrevSha: prevSha}, nil
		}
		idx := bytes.Index(data, existing)
		out := make([]byte, 0, len(data)-len(existing)+len(newBlock))
		out = append(out, data[:idx]...)
		out = append(out, []byte(newBlock)...)
		out = append(out, data[idx+len(existing):]...)
		if err := atomicWrite(target.Path, out); err != nil {
			return Result{}, err
		}
		return Result{Kind: Updated, PrevSha: prevSha}, nil
	}

	// No existing block: append. Ensure the host file ends in EOL, add a
	// blank separator line (only if the file had prior content), then the
	// block, then a trailing EOL so the file still ends cleanly.
	out := make([]byte, 0, len(data)+len(newBlock)+2*len(eol))
	out = append(out, data...)
	if len(data) > 0 && !bytes.HasSuffix(out, []byte(eol)) {
		out = append(out, []byte(eol)...)
	}
	if len(data) > 0 {
		out = append(out, []byte(eol)...)
	}
	out = append(out, []byte(newBlock)...)
	out = append(out, []byte(eol)...)

	if err := atomicWrite(target.Path, out); err != nil {
		return Result{}, err
	}
	return Result{Kind: Added}, nil
}

// atomicWrite writes data to a sibling tempfile in the same directory, fsyncs
// it, then renames over path. Same-directory rename is atomic on POSIX. The
// tmp file inherits the target's mode so wiring does not change permissions.
func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".vp-agent-*")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }

	if _, err := f.Write(data); err != nil {
		if cerr := f.Close(); cerr != nil {
			slog.Error("agentfile.atomicWrite: close after write error",
				"op", "agentfile.atomicWrite", "path", path, "tmp", tmp, "err", cerr)
		}
		cleanup()
		return fmt.Errorf("write temp %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		if cerr := f.Close(); cerr != nil {
			slog.Error("agentfile.atomicWrite: close after fsync error",
				"op", "agentfile.atomicWrite", "path", path, "tmp", tmp, "err", cerr)
		}
		cleanup()
		return fmt.Errorf("fsync temp %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp %s: %w", tmp, err)
	}
	if info, err := os.Stat(path); err == nil {
		_ = os.Chmod(tmp, info.Mode())
	}
	if err := os.Rename(tmp, path); err != nil {
		cleanup()
		return fmt.Errorf("rename %s -> %s: %w", tmp, path, err)
	}
	return nil
}
