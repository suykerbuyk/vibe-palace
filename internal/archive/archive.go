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
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/suykerbuyk/vibe-palace/internal/atomicfile"
	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultfs"
)

// CreateOptions drives a single archive operation. All fields except
// SessionID and Adapter are optional; the adapter fills in what it
// can from its own environment.
type CreateOptions struct {
	// Context cancels source hashing and compression. Hook callers use it to
	// honor the host's hard lifecycle deadline; empty selects Background.
	Context context.Context

	// Adapter identifies the source format. It must name a registered
	// adapter; RegisteredAdapterNames() is the live set — claude-code,
	// zed, and inline today. Required.
	Adapter string

	// SessionID uniquely identifies the session within the adapter's
	// namespace. Used as both the input lookup key and the output
	// filename component.
	SessionID string

	// SourcePath is the absolute path to the raw transcript (e.g.,
	// the Claude Code JSONL). If empty, the Claude Code adapter
	// resolves it via SourceCWD + SessionID.
	SourcePath string

	// SourceCWD is the working directory used to resolve SourcePath
	// when the adapter supports per-project path encoding (Claude
	// Code). Defaults to the current process cwd.
	SourceCWD string

	// SourceContent is the transcript bytes supplied directly by the
	// caller, for adapters that synthesize their source from content
	// rather than resolving a file (the "inline" adapter). Ignored by
	// adapters that resolve an on-disk source.
	SourceContent []byte

	// VaultRoot is the absolute path to the vault root. Archive
	// output is written under
	// {VaultRoot}/Projects/{ProjectSlug}/transcripts/.
	VaultRoot string

	// ProjectSlug identifies the destination project directory.
	ProjectSlug string

	// VaultRelSessionNote, if set, is recorded in the manifest so
	// downstream tools can navigate from archive -> session note.
	VaultRelSessionNote string

	// VPVersion is the vp binary version string; recorded in the
	// manifest for schema forensics.
	VPVersion string

	// Now is the capture-time instant. Injectable for tests; defaults
	// to time.Now() when zero. Calendar day for the archive stem is derived
	// via storage.Vault.CalendarDay; CapturedAt is the instant in UTC RFC3339.
	Now time.Time

	// Sign, when Enabled, triggers a detached signature over the
	// manifest after it is written. Failures here are returned to
	// the caller — an unsigned archive is usable but misses the
	// anchoring guarantee, so silently skipping would be surprising.
	Sign SignOptions

	// MaxArchiveBytes caps the compressed *.jsonl.zst blob. When a session
	// would compress to more than this, Create refuses with
	// ErrArchiveTooLarge and writes nothing to the vault (no blob, no
	// manifest, no .bak). A zero or negative value selects
	// DefaultMaxArchiveBytes. This mirrors the Sign idiom: an unset field
	// takes the package default, so every existing caller is protected with
	// no caller change.
	MaxArchiveBytes int64

	// LockPosture selects how Create serializes on the MANIFEST PATH against a
	// concurrent writer of the same manifest (ADR-003; see lock.go).
	//
	// The ZERO VALUE is LockBlocking, and that is deliberate: every caller that
	// predates this locking is fail-stop and can afford to wait, so leaving the
	// field unset preserves their semantics exactly.
	//
	// 🔴 LockBlocking is a bare LOCK_EX with NO TIMEOUT. Set LockNonBlocking
	// when — and only when — the caller has no timeout and no cancellation of
	// its own, so that contention cannot hang it forever. Today that is
	// internal/hook: cmdHook is registered UNWRAPPED and cmd_hook.go passes
	// context.Background(), so a blocked acquire would wedge SessionEnd with no
	// error and no log. A future caller that copies the blocking default onto
	// such a path reintroduces exactly that hang.
	LockPosture LockPosture
}

// CreateResult reports what an archive operation produced or found.
type CreateResult struct {
	// ManifestPath is the absolute path to the written (or pre-existing) manifest.
	ManifestPath string

	// ArchivePath is the absolute path to the compressed transcript.
	ArchivePath string

	// Manifest is the manifest content that is now authoritative on disk.
	Manifest *Manifest

	// Skipped is true when an existing manifest matched the current
	// source hash and no work was performed.
	Skipped bool

	// NoBlobPreserved is true when a session-keyed replace found a prior
	// manifest but NO live blob (an orphan manifest): only the manifest was
	// backed up, so the backup is not a complete prior pair.
	NoBlobPreserved bool
}

// Create produces a <session>.jsonl.zst + <session>.manifest.json pair
// under the project's transcripts directory. Behavior follows ADR-001:
//
//   - Hashes the pre-compression JSONL bytes; that hash is the
//     evidentiary anchor embedded in the manifest.
//   - Idempotent on (session_id, adapter, source_sha256): if a manifest
//     at the target path already records the same source_sha256, the
//     function returns Skipped=true without rewriting anything.
//   - If the source hash has changed, the existing manifest is
//     preserved as <name>.manifest.json.<prev-hash>.bak before the
//     new pair is written. No prior ledger entry is destroyed.
func Create(opts CreateOptions) (*CreateResult, error) {
	if opts.SessionID == "" {
		return nil, fmt.Errorf("session id is required")
	}
	if opts.Adapter == "" {
		opts.Adapter = ClaudeCodeAdapterName
	}
	if opts.VaultRoot == "" {
		return nil, fmt.Errorf("vault root is required")
	}
	if opts.ProjectSlug == "" {
		return nil, fmt.Errorf("project slug is required")
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	if err := opts.Context.Err(); err != nil {
		return nil, err
	}

	a, err := LookupAdapter(opts.Adapter)
	if err != nil {
		return nil, err
	}
	sourcePath, cleanupSource, err := a.ResolveSource(opts)
	if err != nil {
		return nil, err
	}
	defer cleanupSource()

	transcriptsDir := filepath.Join(opts.VaultRoot, "Projects", opts.ProjectSlug, "transcripts")

	// A session-keyed adapter (codex-raw, claude-code) keeps one live archive per session
	// across calendar days (ADR-001, amendment 2026-12-16): find the session's
	// newest manifest under ANY day prefix BEFORE hashing, so the one read pass
	// below can also compute the superset proof against it. The lookup here is
	// unlocked and only a hint; it is repeated under the lock.
	keyed := sessionKeyed(a)
	var cand *sessionManifest
	prefixLen := int64(-1)
	if keyed {
		var ferr error
		cand, ferr = findSessionManifest(transcriptsDir, opts.Adapter, opts.SessionID)
		if ferr != nil {
			return nil, ferr
		}
		if cand != nil && usablePrior(cand.m) {
			prefixLen = cand.m.SourceBytes
		}
	}

	// Hash + size the source up-front so idempotency decisions work
	// whether or not a prior archive exists. The same pass yields the digest of
	// its first prefixLen bytes when a usable prior archive exists.
	srcSum, srcBytes, srcPrefix, err := hashSourceProof(opts.Context, sourcePath, prefixLen)
	if err != nil {
		return nil, err
	}
	// The directory is made here, before atomicfile's gated writes, through the
	// vault's own seated directory chokepoint: EnsureVaultDir applies the
	// uninitialised-project gate first (a refused archive must not leave an empty
	// Projects/<slug>/transcripts/) and, under test, the ambient-vault tripwire
	// before that, so a test aimed at the operator's configured vault creates
	// nothing in it.
	if err := storage.NewVault(opts.VaultRoot).EnsureVaultDir(transcriptsDir); err != nil {
		// A REFUSAL (uninitialised project, departed project) is returned exactly
		// as projectdir words it, unwrapped, as it was before this went through
		// EnsureVaultDir: callers and tests match its text and sentinel. Only a
		// genuine mkdir failure (an *fs.PathError from os.MkdirAll) carries the
		// "create transcripts dir:" prefix, as before.
		var pe *fs.PathError
		if errors.As(err, &pe) {
			return nil, fmt.Errorf("create transcripts dir: %w", err)
		}
		return nil, err
	}

	day := storage.NewVault(opts.VaultRoot).CalendarDay(opts.Now)
	base := fmt.Sprintf("%s-%s", day, opts.SessionID)
	todayArchive := filepath.Join(transcriptsDir, base+".jsonl.zst")
	todayManifest := filepath.Join(transcriptsDir, base+manifestSuffix)
	archivePath, manifestPath := todayArchive, todayManifest

	// SERIALIZE THE READ-THEN-ACT WINDOW (ADR-003). Everything from the
	// ReadManifest below through WriteManifest is one read-modify-write of
	// manifestPath, and two writers racing it with a changed source did real
	// damage: both computed the SAME .bak name from the same prior hash, so the
	// second silently replaced the first's preservation — and a racer that read
	// AFTER the first's rename found no manifest at all, took no .bak arm, and
	// overwrote the record preserving nothing.
	//
	// The lock is keyed on the manifest path and taken HERE, not inside
	// WriteManifest: that primitive is shared with LinkSessionNote and with
	// vaultaudit's sequential-never-nested backfill sequence, and a
	// non-reentrant, timeout-free LOCK_EX inside it would convert a documented
	// ordering into a live lock-order constraint.
	//
	// Deliberately AFTER the MkdirAll above: directory creation is not part of
	// the window, and locking it would only widen the hold.
	//
	// Held through Sign as well as WriteManifest, so a detached signature is
	// never computed over a manifest another writer is mid-replacing.
	//
	// A session-keyed adapter does not know its target until it has looked the
	// session up, and the lock is keyed on that path. So: look up, lock the
	// target, look up AGAIN under the lock, and if the answer moved (another
	// writer created the session or changed which manifest is newest meanwhile)
	// release and retarget, at most maxRetargets times. One lock is held at a time
	// (ADR-003: sequential, never nested). This narrows the race; it does not
	// close it. Residuals, all around the same cross-midnight / replace window:
	// two writers creating a BRAND-NEW session either side of local midnight,
	// which neither lookup can see (the exposure the day-named layout always had;
	// the duplicate-cleanup unit is its remedy); and a signed prior, whose rename
	// arm moves the live manifest to its .bak BEFORE the replacement is written,
	// so for that interval no live manifest exists at the target and a concurrent
	// lookup sees none (follow-on signed-archive-replace-keeps-live-manifest-visible).
	var release func() error
	for attempt := 0; ; attempt++ {
		archivePath, manifestPath = todayArchive, todayManifest
		if keyed && cand != nil {
			manifestPath = cand.manifestPath
			archivePath = strings.TrimSuffix(manifestPath, manifestSuffix) + ".jsonl.zst"
		}
		if attempt == 0 && beforeLockHook != nil {
			beforeLockHook()
		}
		var lerr error
		release, lerr = lockManifest(opts.VaultRoot, manifestPath, opts.LockPosture)
		if lerr != nil {
			return nil, lerr
		}
		if !keyed {
			break
		}
		again, ferr := findSessionManifest(transcriptsDir, opts.Adapter, opts.SessionID)
		if ferr != nil {
			if rerr := release(); rerr != nil {
				return nil, fmt.Errorf("%w (and releasing the lock failed: %v)", ferr, rerr)
			}
			return nil, ferr
		}
		want := todayManifest
		if again != nil {
			want = again.manifestPath
		}
		if want == manifestPath {
			cand = again
			break
		}
		if rerr := release(); rerr != nil {
			return nil, rerr
		}
		if attempt+1 >= maxRetargets {
			return nil, fmt.Errorf("archive: session %q kept changing its archive path under concurrent writers; retry the capture", opts.SessionID)
		}
		cand = again
	}
	defer release()

	// A stage or backup temp left by a crashed run is disposable. Remove a stale
	// one for THIS target now, under the lock and before any early Skip, so a
	// session that never changes again does not keep it. It is gitignored
	// (*.new) and invisible to tidy either way.
	if keyed {
		removeIfPresent(archivePath + stageSuffix)
		removeIfPresent(archivePath + bakCopySuffix)
		removeIfPresent(manifestPath + bakCopySuffix)
	}

	// Idempotency check: same (session_id, adapter, source hash)?
	//
	// When the source has CHANGED, the prior manifest must be preserved as a
	// .bak before it is overwritten — but that preservation is DEFERRED until
	// after compressFile succeeds (see the reorder note below). Capture the
	// prior manifest here; act on it only once the new blob is durably in place.
	var priorManifest *Manifest
	if existing, err := ReadManifest(manifestPath); err == nil {
		if existing.Adapter == opts.Adapter &&
			existing.SessionID == opts.SessionID &&
			existing.SourceSHA256 == srcSum {
			return &CreateResult{
				ManifestPath: manifestPath,
				ArchivePath:  archivePath,
				Manifest:     existing,
				Skipped:      true,
			}, nil
		}
		// The filename carries no adapter, so a same-day capture by another
		// adapter of the same session id lands on this very path. Replacing or
		// backing up another adapter's archive as if it were this adapter's own
		// prior would silently retire it: refuse before anything is written.
		if existing.Adapter != opts.Adapter {
			return nil, fmt.Errorf("archive: %s is an archive of adapter %q for session %q, not %q; refusing to replace another adapter's archive, nothing was written",
				manifestPath, existing.Adapter, opts.SessionID, opts.Adapter)
		}
		priorManifest = existing
	}

	// Which changed-source arm? Only a session-keyed adapter with a prior archive
	// at this target chooses (everyone else keeps the original in-place rename
	// arm below, untouched).
	//
	//   - supersetInPlace: the prior manifest is usable and the new source is a
	//     PROVEN superset of the prior bytes: sha256(new[:prior.source_bytes]) ==
	//     prior.source_sha256. The blob is replaced in place and no .bak is left,
	//     because every prior byte is a prefix of the new blob. Never inferred
	//     from "a rollout is append-only": a compaction rewrites the same file.
	//   - backupArm: everything else (shrunk, rewritten or compacted source, a
	//     negative or malformed prior, an unreadable prior manifest, a signed
	//     prior). The new blob is STAGED and checked first, then the old pair is
	//     preserved, then the staged blob is installed.
	var supersetInPlace, backupArm, copyManifest bool
	if keyed {
		sigNow, sigNowErr := signatureExists(manifestPath)
		if sigNowErr != nil {
			return nil, fmt.Errorf("preserve prior signature: %w", sigNowErr)
		}
		_, manifestStatErr := os.Lstat(manifestPath)
		if priorManifest != nil || sigNow || manifestStatErr == nil {
			if priorManifest != nil && usablePrior(priorManifest) && !sigNow {
				prefix := srcPrefix
				if prefixLen != priorManifest.SourceBytes {
					// The locked lookup named a different prior than the unlocked
					// one; take the proof against the real one (a rare second pass).
					full2, _, prefix2, perr := hashSourceProof(opts.Context, sourcePath, priorManifest.SourceBytes)
					if perr != nil {
						return nil, perr
					}
					if full2 != srcSum {
						return nil, fmt.Errorf("source changed while archive was being created")
					}
					prefix = prefix2
				}
				if srcBytes >= priorManifest.SourceBytes && prefix == priorManifest.SourceSHA256 {
					supersetInPlace = true
				} else {
					backupArm = true
					copyManifest = true
				}
			} else {
				backupArm = true
				// An unsigned manifest that did not parse is copied under its
				// content-derived name; a signed one is moved by the rename arm.
				copyManifest = !sigNow && manifestStatErr == nil
			}
		}
	}

	// Resolve the blob ceiling. Mirrors the CreateOptions.Sign idiom: an unset
	// field takes the package default, so all three callers are protected with
	// no caller change.
	ceiling := opts.MaxArchiveBytes
	if ceiling <= 0 {
		ceiling = DefaultMaxArchiveBytes
	}

	// Compress the source into place FIRST — REORDERED ahead of the prior
	// manifest's .bak step below. Write to a tmp path then rename so a crash
	// can't leave a torn .jsonl.zst next to the manifest.
	//
	// The order matters for crash-consistency under the new size refusal: a
	// refusal (ErrArchiveTooLarge) or any other compress error returns here
	// with NOTHING in the vault touched. atomicfile removes the temp on a fill
	// error so no over-ceiling blob is renamed in, and the prior manifest is
	// still live and still visible to readers — ListEntries matches only the
	// *.manifest.json suffix (verify.go), so a manifest moved to .bak ahead of
	// a refusal would have vanished from them while its blob was stranded.
	//
	// The success-case transient window (blob=NEW, manifest=OLD, before the
	// .bak+WriteManifest below) self-heals on re-run via the hash-mismatch arm
	// above: the OLD manifest's source hash no longer matches, so the re-run
	// re-compresses (idempotent, atomic rename), .bak's the OLD manifest, and
	// writes the NEW one. compressFile stays inside the manifest lock taken
	// above, so concurrency behaviour is unchanged.
	var compressedBytes int64
	var bakBlobPath, copiedManifestBak string
	if backupArm || supersetInPlace {
		// STAGE FIRST, PRESERVE SECOND, INSTALL THIRD (ADR-001 amendment). Nothing
		// in the vault changes until the new output has passed every check that can
		// refuse it, so an over-ceiling or unstable non-superset leaves the tree
		// byte-for-byte as it was.
		compressedBytes, bakBlobPath, copiedManifestBak, err = installWithBackup(opts, sourcePath, srcSum, ceiling,
			archivePath, manifestPath, priorManifest, copyManifest, backupArm)
		if err != nil {
			return nil, err
		}
	} else {
		var cerr error
		compressedBytes, cerr = compressFileContext(opts.Context, opts.VaultRoot, sourcePath, archivePath, ceiling)
		if cerr != nil {
			return nil, cerr
		}
		// Best-effort stability check: compare a second source hash before committing
		// the manifest so a file changed during compression is not certified by the
		// earlier hash. This is not an atomic snapshot or semantic-completeness proof.
		stableSum, _, err := HashSource(opts.Context, sourcePath)
		if err != nil {
			return nil, fmt.Errorf("stability check source: %w", err)
		}
		if stableSum != srcSum {
			return nil, fmt.Errorf("source changed while archive was being created")
		}

	}
	// The new blob is durably in place and the source changed: NOW preserve the
	// prior manifest as a .bak before overwriting it. See ADR-001 (idempotency
	// section).
	//
	// Through the F2 sink: this is a RENAME of an existing vault file, not
	// a content write, so it belongs to the removal/rename family and not
	// to atomicfile. The Option E census originally filed archive.Create
	// under F1 on the strength of the directory creation two dozen lines up;
	// that is now routed through (*Vault).EnsureVaultDir (the earlier "F3 lands
	// in a later phase" ruling was reversed by the operator on 2026-11-20), and
	// this line is F2.
	//
	// SERIALIZED as of the per-manifest lock taken above (ADR-003). This
	// rename used to be unserialized against a concurrent writer of the same
	// manifest — recorded here rather than repaired, because a concurrency
	// change did not belong in a routing phase. It has since been ruled on:
	// Create holds the manifest's vaultlock across the whole
	// ReadManifest -> compare -> rename -> write window, so exactly one
	// writer can reach this arm per source change.
	//
	// The SINK still takes no lock, and that is unchanged and load-bearing
	// (see internal/vaultfs/raw.go). The exclusion lives in this caller.
	//
	// A signature beside the prior manifest covers THAT manifest, so it moves with
	// it to <bak-base>.sig.bak (see sigBackupPath): left at the live name it would sit beside the NEW manifest
	// and cover bytes that no longer exist. This is two raw renames, so a failure
	// of the second undoes the first and reports exactly the on-disk state.
	//
	// THE RULE IS ABOUT THE SIGNATURE, NOT ABOUT WHETHER THE PRIOR MANIFEST PARSED.
	// Whenever Create is about to write the live manifest and a live .sig exists,
	// that .sig is moved aside: a malformed or unreadable prior manifest (which
	// ReadManifest above turns into priorManifest == nil) must not leave its
	// signature beside the replacement. The unreadable manifest, if there is one,
	// is preserved to a .bak too, and a signature with no manifest at all is moved
	// to a name that records it, so nothing is lost and the capture is never
	// dropped. A live .sig is never left beside a manifest it does not sign.
	var bakPath, sigBakPath string
	var manifestBackedUp bool
	sigLive, sigErr := signatureExists(manifestPath)
	if sigErr != nil {
		return nil, fmt.Errorf("preserve prior signature: %w", sigErr)
	}
	// A superset replace leaves no .bak (every prior byte is a prefix of the new
	// blob), and a backup-arm run that already copied the prior manifest to its
	// .bak has nothing left to move. Everything else takes the rename arm exactly
	// as before.
	if (priorManifest != nil || sigLive) && !supersetInPlace && copiedManifestBak == "" {
		// The raw rename stays HERE, in Create, where the source-audit baseline
		// attributes it; renameForBackupHook is nil outside tests.
		renameBackup := func(src, dst string) error {
			if renameForBackupHook != nil {
				return renameForBackupHook(src, dst)
			}
			return vaultfs.RenameNoLock(src, dst)
		}
		manifestPresent := priorManifest != nil
		if !manifestPresent {
			_, lerr := os.Lstat(manifestPath)
			manifestPresent = lerr == nil
		}
		switch {
		case priorManifest != nil:
			bakPath = manifestBackupPath(manifestPath, priorManifest, keyed)
		case manifestPresent: // present but unreadable or malformed
			bakPath = fmt.Sprintf("%s.%s.bak", manifestPath, rawFileTag(manifestPath, fmt.Sprintf("unreadable-%d", opts.Now.Unix())))
		default: // a signature with no manifest at all
			bakPath = fmt.Sprintf("%s.%s.bak", manifestPath, rawFileTag(SignaturePath(manifestPath), fmt.Sprintf("sig-%d", opts.Now.Unix())))
		}
		if manifestPresent {
			if err := renameBackup(manifestPath, bakPath); err != nil {
				return nil, fmt.Errorf("preserve prior manifest: %w", err)
			}
			manifestBackedUp = true
		}
		if err := moveSignatureToBackup(manifestPath, bakPath, renameBackup, &sigBakPath); err != nil {
			if !manifestBackedUp {
				return nil, fmt.Errorf("preserve prior signature: %w; the signature was left in place at %s and no manifest was moved "+
					"(the new archive %s is already on disk and nothing was written or signed); retry the capture",
					err, SignaturePath(manifestPath), archivePath)
			}
			if uerr := renameBackup(bakPath, manifestPath); uerr != nil {
				return nil, fmt.Errorf("preserve prior manifest: %w; AND undoing the manifest rename failed (%w), so: the new archive %s is written; "+
					"the previous manifest is at %s and NO manifest exists at %s; the previous signature is still at %s and covers the preserved "+
					"manifest, not any new one; nothing was written or signed afterwards; move %s back to %s (or remove the signature) and re-run",
					err, uerr, archivePath, bakPath, manifestPath, SignaturePath(manifestPath), bakPath, manifestPath)
			}
			return nil, fmt.Errorf("preserve prior manifest: %w; the previous manifest and signature were left in place at %s "+
				"(the new archive %s is already on disk and nothing was re-signed); retry the capture", err, manifestPath, archivePath)
		}
	}

	// Inspection failures are non-fatal — the source hash still pins
	// the exact bytes. Turn count and model are convenience fields. The
	// Adapter contract (adapter.go) says Create LOGS and does not abort;
	// it previously discarded the error into _, so a silently broken
	// adapter Inspect was indistinguishable from a transcript with no
	// turns and no model.
	turnCount, model, inspectErr := inspectWithin(opts.Context, a, sourcePath)
	if inspectErr != nil {
		slog.Warn("archive: adapter Inspect failed; manifest turn_count and model are unset",
			"adapter", opts.Adapter, "session", opts.SessionID, "err", inspectErr)
	}

	hostname, _ := os.Hostname()

	// A session-keyed replace carries the prior back-link forward when the caller
	// supplies none (a non-empty caller value wins), so a crash between the
	// manifest write and the receipt does not strand the note.
	carriedNote := opts.VaultRelSessionNote
	if keyed && carriedNote == "" && priorManifest != nil {
		carriedNote = priorManifest.VaultRelSessionNote
	}

	m := &Manifest{
		SchemaVersion:       ManifestSchemaVersion,
		Adapter:             opts.Adapter,
		AdapterVersion:      a.Version(),
		SessionID:           opts.SessionID,
		Model:               model,
		TurnCount:           turnCount,
		SourceSHA256:        srcSum,
		SourceBytes:         srcBytes,
		CompressedBytes:     compressedBytes,
		GitHead:             gitHead(opts.SourceCWD),
		ProjectSlug:         opts.ProjectSlug,
		VaultRelSessionNote: carriedNote,
		CapturedAt:          opts.Now.UTC().Format(time.RFC3339),
		CapturedByHostname:  hostname,
		VPVersion:           opts.VPVersion,
	}
	// ONE helper writes the manifest and keeps its signature honest. Create
	// never restores the old pair: the new archive is already in place, so the
	// old manifest no longer describes it. On a signing failure the NEW pair stays,
	// unsigned, and the error says so.
	if err := writeManifestSigned(opts.VaultRoot, manifestPath, m, opts.Sign, failLeaveUnsigned, nil); err != nil {
		// A failure here, write or sign, comes AFTER the prior pair moved aside, so
		// the error must say exactly where everything is.
		if manifestBackedUp || sigBakPath != "" {
			err = fmt.Errorf("%w; %s", err, postBackupState(archivePath, manifestPath, bakPath, sigBakPath, manifestBackedUp))
		} else if backupArm {
			err = fmt.Errorf("%w; the new archive %s is installed; the previous blob is preserved at %q and the previous manifest at %q "+
				"(an empty name means there was nothing to preserve); the live manifest at %s still describes the previous archive until the capture is retried",
				err, archivePath, bakBlobPath, copiedManifestBak, manifestPath)
		}
		return nil, err
	}

	// No stamp call here any more. Both writes above — the .jsonl.zst through
	// atomicfile.WriteStream and the manifest through atomicfile.Write — stamp
	// structurally, and they resolve to the same Projects/<slug> stamp dir that
	// the one hand-written call used to cover. Stamping is now a property of
	// having written, not a line someone remembered to add after.
	//
	// One behaviour this improves rather than preserves: a Sign failure returns
	// above, and used to return BEFORE the stamp, leaving a written manifest
	// unstamped. It is stamped now, because the write stamped it.
	return &CreateResult{
		ManifestPath:    manifestPath,
		ArchivePath:     archivePath,
		Manifest:        m,
		NoBlobPreserved: backupArm && bakBlobPath == "",
	}, nil
}

// inspectWithin runs a.Inspect under ctx.
//
// 🔴 Inspect takes no context and cannot be interrupted (Adapter, adapter.go),
// and it is the ONLY pass in Create that does not honour opts.Context:
// HashSource checks it between reads and compressFileContext wraps its reader in
// contextReader. The bytes it scans are unbounded — MaxArchiveBytes caps the
// COMPRESSED blob, so a highly compressible transcript can be hundreds of MB of
// source inside an 18 MiB ceiling. On the Codex hook that one uncancellable pass
// is what can carry SessionEnd past its 2600ms budget, and codexhook checks
// ctx.Err() after Create and returns BEFORE writing the receipt — so an overrun
// costs the receipt, which is the note<->transcript join.
//
// On the deadline the adapter's result is DISCARDED ENTIRELY and zero values are
// returned: never a partially-counted turn_count, which would be a wrong number
// nothing distinguishes from a right one. The caller logs it, the manifest
// records turn_count 0 and no model, and Create does not abort — the same
// degradation any other Inspect error already produces.
//
// The goroutine is not leaked: ch is buffered, so the send never blocks, and the
// scan is bounded by the source file. It runs to completion and exits whether or
// not anyone is still waiting.
//
// A nil-Done context never selects the ctx arm, so this is a no-op for every
// caller that passes no Context — Create defaults opts.Context to
// context.Background() above, and the Codex SessionEnd hook is the only caller
// in the tree that passes one.
func inspectWithin(ctx context.Context, a Adapter, sourcePath string) (int, string, error) {
	type result struct {
		turns int
		model string
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		turns, model, err := a.Inspect(sourcePath)
		ch <- result{turns, model, err}
	}()
	select {
	case r := <-ch:
		return r.turns, r.model, r.err
	case <-ctx.Done():
		return 0, "", fmt.Errorf("archive: adapter %q Inspect abandoned at the deadline: %w", a.Name(), ctx.Err())
	}
}

// HashSource computes the SHA256 and byte size of a regular source file while
// checking ctx between reads. The digest is over the exact source bytes.
func HashSource(ctx context.Context, path string) (string, int64, error) {
	full, n, _, err := hashSourceProof(ctx, path, -1)
	return full, n, err
}

// DefaultMaxArchiveBytes is the ceiling on a single compressed transcript
// archive (*.jsonl.zst) when a caller does not set CreateOptions.MaxArchiveBytes.
//
// It sits ~2 MiB under the 20 MiB (20,971,520 B) per-blob push limit that the
// quantum vault's GitLab origin enforces, so a long or image-heavy session
// cannot silently produce a blob that wedges the vault git push for every
// project sharing that origin. The ~2 MiB of headroom is ~16x zstd's ~128 KiB
// default-block single-write granularity, so the streaming refusal fires well
// short of the hard limit even counting a final in-flight block.
const DefaultMaxArchiveBytes = 18 * 1024 * 1024

// ErrArchiveTooLarge is returned by Create (and compressFile) when the
// compressed transcript would exceed the resolved ceiling. It is wrapped with
// %w along the compressFile error path, so callers match it with
// errors.Is(err, ErrArchiveTooLarge). On this error nothing is written to the
// vault: no .jsonl.zst is renamed in, no manifest is written, and the prior
// manifest (if any) is left untouched.
var ErrArchiveTooLarge = errors.New("compressed transcript archive exceeds the size ceiling")

// capWriter wraps the destination io.Writer that compressFile hands to the zstd
// encoder and aborts the stream the instant the compressed output WOULD exceed
// limit. It rejects the crossing write BEFORE forwarding it, so the bytes that
// reach the underlying writer never exceed limit; combined with
// atomicfile.WriteStream removing the temp on a fill error, no over-ceiling blob
// is ever renamed into the vault.
type capWriter struct {
	w     io.Writer
	limit int64
	n     int64
}

// Write forwards p to the wrapped writer unless doing so would push the running
// compressed total past limit, in which case it writes nothing and returns
// ErrArchiveTooLarge. The zstd encoder surfaces this error verbatim through
// io.Copy or its final Close (klauspost/compress returns the underlying writer
// error unwrapped), and compressFile wraps it with %w.
func (c *capWriter) Write(p []byte) (int, error) {
	if c.n+int64(len(p)) > c.limit {
		return 0, ErrArchiveTooLarge
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// compressFile zstd-compresses src into dst and returns the compressed size. It
// refuses, without materializing dst, when the compressed output would exceed
// maxBytes (see capWriter and ErrArchiveTooLarge).
//
// maxBytes must be > 0: Create is the single resolution point and maps a <= 0
// ceiling to DefaultMaxArchiveBytes before calling, so compressFile adds no
// second guard (a <= 0 maxBytes here would refuse everything).
//
// The temp-plus-rename it used to hand-roll now belongs to
// atomicfile.WriteStream, which also stamps the surface. The streaming shape is
// the whole reason that primitive exists: a transcript is the largest thing the
// vault holds and must not be buffered whole to be written.
//
// What is deliberately unchanged: the zstd encoder and its defaults, the
// io.Copy, and the absence of an fsync. The temp file's NAME did change — it is
// the primitive's ".vp-atomic-*" in the destination directory rather than
// dst+".tmp" — which is inherent in the primitive owning the rename, and
// nothing reads that name.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func compressFileContext(ctx context.Context, vaultRoot, src, dst string, maxBytes int64) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	in, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("open source: %w", err)
	}
	defer in.Close()

	if err := atomicfile.WriteStream(vaultRoot, dst, func(w io.Writer) error {
		// Wrap ONLY the writer handed to zstd, so the cap counts COMPRESSED
		// bytes (what actually lands in the blob), not the source size.
		cw := &capWriter{w: w, limit: maxBytes}
		enc, err := zstd.NewWriter(cw)
		if err != nil {
			return fmt.Errorf("init zstd: %w", err)
		}
		if _, err := io.Copy(enc, contextReader{ctx: ctx, r: in}); err != nil {
			// Both Close() calls are load-bearing: the default encoder runs
			// one goroutine per GOMAXPROCS, and Close joins them and flushes
			// the final frame. Dropping it here leaks those goroutines on a
			// cap refusal; dropping it below corrupts every happy-path archive.
			enc.Close()
			return fmt.Errorf("compress: %w", err)
		}
		if err := enc.Close(); err != nil {
			// For an input smaller than one zstd block the cap trips HERE, on
			// the flush, not in io.Copy above — both paths wrap with %w so
			// errors.Is(err, ErrArchiveTooLarge) holds either way.
			return fmt.Errorf("close zstd writer: %w", err)
		}
		return nil
	}); err != nil {
		return 0, err
	}

	st, err := os.Stat(dst)
	if err != nil {
		return 0, fmt.Errorf("stat archive: %w", err)
	}
	return st.Size(), nil
}

// gitHead returns the short HEAD SHA at cwd, or empty string on any
// failure (not in a repo, git missing, detached, etc.).
func gitHead(cwd string) string {
	if cwd == "" {
		c, err := os.Getwd()
		if err != nil {
			return ""
		}
		cwd = c
	}
	cmd := exec.Command("git", "-C", cwd, "rev-parse", "HEAD")
	cmd.Env = gitenv.SafeGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// shortHash returns the first 12 hex chars of a full SHA256 string,
// suitable for disambiguating .bak filenames without spraying full
// 64-char hashes across the filesystem.
func shortHash(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// sigBackupPath is where a preserved signature goes: the backup manifest's name
// with ".sig" inserted before its ".bak", so
//
//	<manifest>.<tag>.bak       the preserved manifest
//	<manifest>.<tag>.sig.bak   its signature
//
// pair up obviously AND both end in ".bak", which the vault's canonical
// .gitignore already covers (storage.CanonicalGitignorePatterns has "*.bak" and
// nothing for ".sig"). A name ending in ".bak.sig" would be untracked dirt after
// every successful capture, and dirt blocks `vp vault sync`.
//
// To VERIFY a preserved pair, put them back under live names (<name>.manifest.json
// and <name>.manifest.json.sig): VerifySignature looks for <manifest>.sig.
func sigBackupPath(bakPath string) string {
	return strings.TrimSuffix(bakPath, ".bak") + ".sig.bak"
}

// moveSignatureToBackup moves a signature that sits beside manifestPath to
// sigBackupPath(bakPath) and records the destination in *dst. No signature is a
// no-op.
func moveSignatureToBackup(manifestPath, bakPath string, rename func(src, dst string) error, dst *string) error {
	ok, err := signatureExists(manifestPath)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	target := sigBackupPath(bakPath)
	if err := rename(SignaturePath(manifestPath), target); err != nil {
		return fmt.Errorf("move signature to %s: %w", target, err)
	}
	*dst = target
	return nil
}

// rawFileTag names a backup after the first 12 hex characters of the SHA-256 of
// the file's bytes, or fallback when the file cannot be read.
func rawFileTag(path, fallback string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return fallback
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

// installWithBackup is the changed-source arm for a session-keyed adapter whose
// new source is not a proven superset of the prior archive (see Create), and,
// with preserve false, for the proven-superset replace, which stages and checks
// the same way but keeps no backup. It runs
// under the target manifest's lock and in this order:
//
//  1. STAGE the new compressed blob in a disposable <blob>.stage.new, enforcing
//     the size ceiling while streaming, then the best-effort stability re-hash.
//     Any failure removes the stage and returns with the vault untouched. An
//     over-ceiling refusal never creates the stage at all.
//  2. PRESERVE the live blob under a name derived from the sha256 of its own
//     bytes (preserveBlob), hashed while it streams, so every .bak names bytes
//     that exist.
//  3. PRESERVE the manifest: a COPY of its bytes to a content-named .bak, leaving the
//     live manifest in place so there is never a moment with no live manifest.
//     (A signed or unreadable prior is moved by Create's existing rename arm
//     after the install instead; copyManifest is false for it.)
//  4. INSTALL the staged blob over the live blob with one atomic rename.
//
// Create then writes the new manifest over the live one. The stage is removed on
// every return path until step 4 consumes it.
//
// ORPHAN MANIFEST: when the live blob is already absent there is no blob to
// preserve (bakBlob is ""), and only the manifest is backed up. That is NOT a
// complete prior-pair backup and Create reports it as such
// (CreateResult.NoBlobPreserved); the missing bytes were already gone.
//
// In a crash state the manifest .bak and the blob .bak (each named by the sha256
// of its own file's bytes) may not pair by name.
// No bytes are lost: each overwritten file was copied under a name derived from
// its own content before it was overwritten.
func installWithBackup(opts CreateOptions, sourcePath, srcSum string, ceiling int64,
	archivePath, manifestPath string, prior *Manifest, copyManifest, preserve bool) (compressed int64, bakBlob, bakManifest string, err error) {
	stage := archivePath + stageSuffix
	consumed := false
	defer func() {
		if !consumed {
			removeIfPresent(stage)
		}
	}()

	compressed, err = compressFileContext(opts.Context, opts.VaultRoot, sourcePath, stage, ceiling)
	if err != nil {
		return 0, "", "", err
	}
	if afterStageStableHook != nil {
		afterStageStableHook()
	}
	stableSum, _, err := HashSource(opts.Context, sourcePath)
	if err != nil {
		return 0, "", "", fmt.Errorf("stability check source: %w", err)
	}
	if stableSum != srcSum {
		return 0, "", "", fmt.Errorf("source changed while archive was being created")
	}
	if afterStageHook != nil {
		if herr := afterStageHook(); herr != nil {
			return 0, "", "", herr
		}
	}

	// A proven-superset replace (preserve == false) skips steps 2 and 3: every
	// prior byte is a prefix of the staged blob, so there is nothing to keep. It
	// still stages and stability-checks first, so a refusal leaves the live pair
	// untouched.
	if preserve {
		bakBlob, err = preserveBlob(opts.Context, opts.VaultRoot, archivePath)
		if err != nil {
			return 0, "", "", err
		}
		if afterBlobPreservedHook != nil {
			if herr := afterBlobPreservedHook(); herr != nil {
				return 0, "", "", herr
			}
		}
	}

	if preserve && copyManifest {
		// Named by the sha256 of the manifest file's OWN bytes (the blob rule): a
		// source version seen twice (A, B, A, C) has two different manifests with
		// the same source_sha256, and a name derived from that sha would overwrite
		// the first backup with the second. preserveFile never overwrites.
		bakManifest, err = preserveFile(opts.Context, opts.VaultRoot, manifestPath, "manifest")
		if err != nil {
			return 0, "", "", err
		}
		if afterManifestCopyHook != nil {
			if herr := afterManifestCopyHook(); herr != nil {
				return 0, "", "", herr
			}
		}
	}

	if err := vaultfs.RenameNoLock(stage, archivePath); err != nil {
		return 0, "", "", fmt.Errorf("install staged archive: %w", err)
	}
	consumed = true
	if afterInstallHook != nil {
		if herr := afterInstallHook(); herr != nil {
			return 0, "", "", herr
		}
	}
	return compressed, bakBlob, bakManifest, nil
}
