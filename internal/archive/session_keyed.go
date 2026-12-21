// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/atomicfile"
	"github.com/suykerbuyk/vibe-palace/internal/vaultfs"
)

// SessionKeyed is an optional Adapter extension, in the style of StartReader:
// an adapter that implements it keeps ONE live archive per (adapter, session)
// across calendar days (ADR-001, amendment 2026-12-16). Create then looks the
// session's newest manifest up under any day prefix, Skips on an equal source
// hash, and replaces the archive in place on a changed source, so a Codex
// daemon restart on a later day no longer writes a second full copy.
//
// Only codex-raw and claude-code implement it. Every other adapter (inline, zed)
// keeps the day-named behaviour of the original ADR-001 text, unchanged.
type SessionKeyed interface {
	SessionKeyedArchive() bool
}

func sessionKeyed(a Adapter) bool {
	sk, ok := a.(SessionKeyed)
	return ok && sk.SessionKeyedArchive()
}

// Names of the disposable files the changed-source arm uses. Both end in ".new",
// which the vault's canonical .gitignore covers (storage.CanonicalGitignorePatterns
// has "*.new"), and neither matches any reader: ListEntries reads only
// *.manifest.json, and the vaulttidy transcript category matches only
// .manifest.json, .manifest.json.sig and .jsonl.zst. An ignored stage is
// therefore INVISIBLE to tidy (not reported, not committed).
const (
	stageSuffix    = ".stage.new"
	bakCopySuffix  = ".bakcopy.new"
	maxRetargets   = 3
	dayStemLen     = len("2006-01-02-")
	manifestSuffix = ".manifest.json"
)

// Test seams, all nil in production. Each is reached while the manifest lock is
// held, at the named point of the changed-source arm.
//
// The after-* hooks return an error so a test can simulate a crash at that exact
// point: Create returns it, and the hooks' stage cleanup runs as on any failure.
var (
	beforeLockHook         func()            // between the unlocked lookup and taking the lock
	afterStageHook         func() error      // the new blob is staged and checked, nothing else touched
	afterBlobPreservedHook func() error      // the live blob has its content-named backup
	afterManifestCopyHook  func() error      // the prior manifest has been copied to its .bak
	afterInstallHook       func() error      // the staged blob is installed, the manifest not yet written
	afterStageStableHook   func()            // between the staged compress and its stability re-hash
	sourcePassHook         func(path string) // each read pass over a source (hashSourceProof)
	preserveOpenHook       func(path string) // each open of the live blob by preserveBlob
)

// sessionManifest is one live manifest found for a session.
type sessionManifest struct {
	manifestPath string
	m            *Manifest
}

// findSessionManifest returns the newest live manifest for (adapter, sessionID)
// under ANY day prefix in dir, or nil. It filters directory names to exactly
// "YYYY-MM-DD-<sessionID>.manifest.json" before reading anything, so it costs a
// name scan plus one small read per match rather than a pass over the project's
// manifests, and a session "abc" never matches "x-abc". Each candidate is
// confirmed by adapter and session id inside the manifest. An unreadable
// manifest is NOT skipped: it FAILS CLOSED (see below). Newest is by captured_at
// (the ResolveEntry rule), ties broken by the later name.
//
// Fail closed, never guess: a missing directory is "no prior" (the first capture
// of the project), but any other ReadDir error is returned, and so is an exact
// session-stem candidate whose manifest cannot be read or whose recorded session
// id disagrees with its name. Treating either as "no prior" would let a later
// SessionEnd write a second day archive beside an archive it could not see. A
// manifest that parses and names a DIFFERENT adapter is another adapter's
// archive and is skipped. The error names the path and the remedy.
func findSessionManifest(dir, adapter, sessionID string) (*sessionManifest, error) {
	dirents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("archive: scan %s for session %q: %w; nothing was written", dir, sessionID, err)
	}
	tail := "-" + sessionID + manifestSuffix
	want := dayStemLen - 1 + len(tail)
	var best *sessionManifest
	for _, de := range dirents {
		name := de.Name()
		if len(name) != want || !strings.HasSuffix(name, tail) || !isDayStem(name[:dayStemLen-1]) {
			continue
		}
		mp := filepath.Join(dir, name)
		m, err := ReadManifest(mp)
		if err != nil {
			return nil, fmt.Errorf("archive: the manifest %s for session %q cannot be read (%v); it cannot be attributed, so nothing was written. "+
				"Repair it with `vp archive repair-manifest`, then retry", mp, sessionID, err)
		}
		if m.Adapter != adapter {
			continue
		}
		if m.SessionID != sessionID {
			return nil, fmt.Errorf("archive: the manifest %s is named for session %q but records session %q; it cannot be attributed, so nothing was written. "+
				"Repair it with `vp archive repair-manifest`, then retry", mp, sessionID, m.SessionID)
		}
		if best == nil || m.CapturedAt > best.m.CapturedAt || (m.CapturedAt == best.m.CapturedAt && mp > best.manifestPath) {
			best = &sessionManifest{manifestPath: mp, m: m}
		}
	}
	return best, nil
}

func isDayStem(s string) bool {
	if len(s) != 10 {
		return false
	}
	for i, c := range s {
		switch i {
		case 4, 7:
			if c != '-' {
				return false
			}
		default:
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

// wellFormedSHA reports a 64-character lowercase hex digest.
func wellFormedSHA(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// usablePrior reports whether a parsed prior manifest can take part in the
// superset proof. A negative source_bytes or a malformed source_sha256 cannot,
// and must reach the backup arm instead: treating a negative length as zero
// would call every source a superset.
func usablePrior(m *Manifest) bool {
	return m != nil && m.SourceBytes >= 0 && wellFormedSHA(m.SourceSHA256)
}

// hashSourceProof is HashSource plus, in the SAME single read pass, the SHA-256
// of the first prefixLen bytes (prefixLen < 0 means no prefix is wanted). It
// returns the full digest, the size, and the prefix digest; a source shorter
// than prefixLen yields the digest of the whole source, which cannot equal the
// digest of a longer prior.
func hashSourceProof(ctx context.Context, path string, prefixLen int64) (full string, size int64, prefix string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, "", fmt.Errorf("open source: %w", err)
	}
	defer f.Close()
	if sourcePassHook != nil {
		sourcePassHook(path)
	}
	hf, hp := sha256.New(), sha256.New()
	buf := make([]byte, 128*1024)
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return "", n, "", err
		}
		read, rerr := f.Read(buf)
		if read > 0 {
			if _, werr := hf.Write(buf[:read]); werr != nil {
				return "", n, "", fmt.Errorf("hash source: %w", werr)
			}
			if prefixLen >= 0 && n < prefixLen {
				take := int64(read)
				if n+take > prefixLen {
					take = prefixLen - n
				}
				hp.Write(buf[:take])
			}
			n += int64(read)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", n, "", fmt.Errorf("hash source: %w", rerr)
		}
	}
	if prefixLen >= 0 {
		prefix = hex.EncodeToString(hp.Sum(nil))
	}
	return hex.EncodeToString(hf.Sum(nil)), n, prefix, nil
}

// removeIfPresent deletes a disposable file; a missing file is success.
func removeIfPresent(path string) {
	if err := vaultfs.RemoveNoLock(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
}

// preserveBlob preserves the live blob; see preserveFile. A blob that does not
// exist (an orphan manifest) has nothing to preserve: "" and no error, and the
// caller must say so rather than report a complete pair.
func preserveBlob(ctx context.Context, vaultRoot, blobPath string) (string, error) {
	if preserveOpenHook != nil {
		preserveOpenHook(blobPath)
	}
	return preserveFile(ctx, vaultRoot, blobPath, "blob")
}

// preserveFile copies path to a content-named backup and returns its path. The
// name is derived from the sha256 of the FILE'S OWN BYTES, computed while the copy
// streams into a disposable temp, so the bytes are read once and the name cannot
// disagree with them. The same rule serves the blob and the manifest:
//
//	<path>.<sha256[:12]>.bak   the short name
//	<path>.<sha256>.bak        used only when the short name is held by a file
//	                           whose own bytes do not hash to it
//
// An existing file at a candidate name counts as "already preserved" only if its
// re-hash matches; a mismatching file is never touched. If both names are held
// by mismatching files the copy is refused (an error names both paths) and
// nothing has been overwritten. A missing path returns "" and no error. The
// hashing and the copy honour ctx.
func preserveFile(ctx context.Context, vaultRoot, path, what string) (string, error) {
	in, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("preserve prior %s: %w", what, err)
	}
	defer in.Close()
	tmp := path + bakCopySuffix
	h := sha256.New()
	if err := atomicfile.WriteStream(vaultRoot, tmp, func(w io.Writer) error {
		_, cerr := io.Copy(io.MultiWriter(w, h), contextReader{ctx: ctx, r: in})
		return cerr
	}); err != nil {
		removeIfPresent(tmp)
		return "", fmt.Errorf("preserve prior %s: %w", what, err)
	}
	digest := hex.EncodeToString(h.Sum(nil))
	var held []string
	for _, name := range []string{path + "." + digest[:12] + ".bak", path + "." + digest + ".bak"} {
		if _, serr := os.Lstat(name); serr == nil {
			if got, herr := hashFileContext(ctx, name); herr == nil && got == digest {
				removeIfPresent(tmp)
				return name, nil
			}
			held = append(held, name)
			continue
		}
		if err := vaultfs.RenameNoLock(tmp, name); err != nil {
			removeIfPresent(tmp)
			return "", fmt.Errorf("preserve prior %s: %w", what, err)
		}
		return name, nil
	}
	removeIfPresent(tmp)
	return "", fmt.Errorf("preserve prior %s: both content names %v are held by files whose bytes do not match; nothing was overwritten", what, held)
}

func hashFileContext(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, contextReader{ctx: ctx, r: f}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// manifestBackupPath names the manifest backup. A parseable manifest with a
// well-formed source_sha256 keeps the existing name (<manifest>.<hash12>.bak).
// For a session-keyed adapter, a parseable manifest whose source_sha256 is
// malformed is named by its own bytes through rawFileTag instead, because a
// name built from garbage would not identify anything.
func manifestBackupPath(manifestPath string, prior *Manifest, keyed bool) string {
	if prior == nil || (keyed && !wellFormedSHA(prior.SourceSHA256)) {
		return fmt.Sprintf("%s.%s.bak", manifestPath, rawFileTag(manifestPath, "malformed-sha"))
	}
	return fmt.Sprintf("%s.%s.bak", manifestPath, shortHash(prior.SourceSHA256))
}
