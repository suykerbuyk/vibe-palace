// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package surface

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	"github.com/google/uuid"

	"github.com/suykerbuyk/vibe-palace/internal/slug"
)

// Vault identity (ADR-018 Decision 1): .vibe-palace/vault.toml carries an
// immutable `id` and a shared, advisory `name`. This file holds the helpers and
// the two writers that mint them. It is not a data-format change
// (RequiredDataFormat is unchanged): the format axis is a READ hazard and no
// data encoding moves. The hazard an id adds is an OLDER binary re-encoding the
// manifest and dropping it, which is the surface axis: see StampThenIdentify.

// ErrVaultIDExists is returned when an identity would be minted for a manifest
// that already has an id.
var ErrVaultIDExists = errors.New("vault.toml already carries a vault id")

// auditsStampDir is the directory whose .surface stamp CheckCompatible scans for
// the vault-level writers (Audits is one of the roots it reads,
// version.go checkCompatibleAs). `vp vault init` stamps the same directory.
const auditsStampDir = "Audits"

// NewVaultID returns a fresh vault id: a random UUID v4 in text form. A v4 id
// carries no clock, so it does not publish when the vault was created.
func NewVaultID() string { return uuid.NewString() }

// ValidateVaultID reports whether id is a UUID v4 in canonical text form.
func ValidateVaultID(id string) error {
	u, err := uuid.Parse(id)
	if err != nil || u.String() != id {
		return fmt.Errorf("vault id %q is not a canonical UUID", id)
	}
	if u.Version() != 4 {
		return fmt.Errorf("vault id %q is a UUID v%d, want v4", id, u.Version())
	}
	return nil
}

// ValidateVaultName reports whether name is a valid vault name: the project-slug
// rule (lowercase alphanumeric segments joined by single hyphens, at most 64).
func ValidateVaultName(name string) error {
	if err := slug.Validate(name); err != nil {
		return fmt.Errorf("vault name: %w", err)
	}
	return nil
}

// DefaultVaultName derives a valid vault name from a vault directory: the
// basename lowercased, every run of characters outside [a-z0-9] collapsed to one
// hyphen, trimmed, at most 64 bytes, and "vault" when nothing is left.
func DefaultVaultName(dir string) string {
	base := strings.ToLower(filepath.Base(filepath.Clean(dir)))
	var b strings.Builder
	dash := false
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 64 {
		out = strings.Trim(out[:64], "-")
	}
	if out == "" {
		return "vault"
	}
	return out
}

// EnsureVaultIdentity gives the vault at root an id and a name when it has
// none, in ONE manifest write, and changes nothing otherwise. It is for a vault
// this process just CREATED (the reconciler's create branch, like the born-
// current format stamp); an existing vault is backfilled by StampThenIdentify,
// never by this. An existing id is left alone; an existing name is left alone;
// an empty name defaults from the directory.
func EnsureVaultIdentity(root, name string) (VaultManifest, error) {
	if root == "" {
		return VaultManifest{}, ErrNoVault
	}
	m, err := ReadVaultManifest(root)
	if err != nil {
		return VaultManifest{}, err
	}
	changed := false
	if m.ID == "" {
		m.ID = NewVaultID()
		changed = true
	}
	if m.Name == "" {
		if name == "" {
			name = DefaultVaultName(root)
		}
		if err := ValidateVaultName(name); err != nil {
			return VaultManifest{}, err
		}
		m.Name = name
		changed = true
	}
	if !changed {
		return m, nil
	}
	if err := WriteVaultManifest(root, m); err != nil {
		return VaultManifest{}, err
	}
	return m, nil
}

// StampThenIdentify is the backfill core for an EXISTING vault (ADR-018
// Decision 2). It writes the surface stamp FIRST and the id second:
//
//  1. the `Audits/.surface` stamp at version, where CheckCompatible scans, so an
//     older binary is refused BEFORE it can run any manifest writer. A failed
//     stamp write returns here and the manifest is not touched;
//  2. only then the manifest, through the read-modify-write, with the id and
//     name set. An existing id is never overwritten (ErrVaultIDExists).
//
// The stamp-only state (stamped, no id yet) is a legitimate crash state: it
// refuses an older checker, and a retry writes the id (WriteStamp is a no-op
// when the stamp is already at version). The publish of both files in one
// commit is the caller's (internal/storage), under the vault-root lock.
func StampThenIdentify(root string, version int, id, name, writerFingerprint string) error {
	if root == "" {
		return ErrNoVault
	}
	if err := ValidateVaultID(id); err != nil {
		return err
	}
	if err := ValidateVaultName(name); err != nil {
		return err
	}
	// Before ANY write: both targets must be real paths inside the vault.
	if err := CheckIdentityTargets(root); err != nil {
		return fmt.Errorf("refusing to write the vault identity: %w", err)
	}
	m, err := ReadVaultManifest(root)
	if err != nil {
		return err
	}
	if m.ID != "" {
		return fmt.Errorf("%w (%q)", ErrVaultIDExists, m.ID)
	}
	// The backfill sets a name where none exists; it never renames one.
	if m.Name != "" && m.Name != name {
		return fmt.Errorf("%w (on disk %q, back-filling %q)", ErrManifestNameImmutable, m.Name, name)
	}

	stampPath := filepath.Join(root, auditsStampDir, stampFilename)
	manPath := vaultManifestPath(root)

	// What this run wrote is recorded BEFORE each write (what exists at the target,
	// with its inode and content), so anything undone afterwards is undone only
	// when it is provably this run's (revertOwnedWrite).
	type step struct {
		rec     targetRecord
		written []byte
	}
	var done []step
	fail := func(cause error) error {
		var notes []string
		for i := len(done) - 1; i >= 0; i-- {
			notes = append(notes, revertOwnedWrite(done[i].rec, done[i].written))
		}
		if len(notes) == 0 {
			return cause
		}
		return fmt.Errorf("%w (cleanup: %s)", cause, strings.Join(notes, "; "))
	}

	// The check is re-run IMMEDIATELY before each write, so a path component
	// swapped for a symlink after the check above is caught at the write. The
	// seam sits between the re-check and the record (the window a race uses).
	if err := recheckIdentityTargets(root, "stamp"); err != nil {
		return err
	}
	stampRec := recordTarget(stampPath)
	if err := refuseNonRegular(stampRec); err != nil {
		return err
	}
	done = append(done, step{stampRec, stampFileBytes(version)})
	if err := WriteStamp(filepath.Join(root, auditsStampDir), version, writerFingerprint); err != nil {
		return fmt.Errorf("write the %s surface stamp, so the id was not written: %w", auditsStampDir, err)
	}
	if err := verifyWrittenInside(root, stampPath); err != nil {
		return fail(fmt.Errorf("the surface stamp, so the id was not written: %w", err))
	}
	m.ID = id
	m.Name = name
	wantManifest, err := ManifestBytes(m)
	if err != nil {
		return fail(err)
	}
	if err := recheckIdentityTargets(root, "manifest"); err != nil {
		return fail(err)
	}
	manRec := recordTarget(manPath)
	if err := refuseNonRegular(manRec); err != nil {
		return fail(err)
	}
	done = append(done, step{manRec, wantManifest})
	// An ordinary write failure keeps the stamp-only state (stamped, no id yet): a
	// legitimate crash state that refuses an older checker, and a retry completes it.
	if err := WriteVaultManifest(root, m); err != nil {
		return err
	}
	// Afterwards: BOTH written paths must still resolve inside the canonical
	// vault root; if not, this run's writes are reverted (and only this run's).
	for _, p := range []string{stampPath, manPath} {
		if err := verifyWrittenInside(root, p); err != nil {
			return fail(fmt.Errorf("the vault identity was refused: %w", err))
		}
	}
	return nil
}

// beforeIdentityWrite is a TEST SEAM: nil in production. StampThenIdentify calls
// it after the immediate pre-write re-check and before the write is recorded and
// made, for the named step ("stamp" or "manifest"): the window a
// swap-between-check-and-write uses.
var beforeIdentityWrite func(step string)

// recheckIdentityTargets re-runs CheckIdentityTargets right before one write.
func recheckIdentityTargets(root, step string) error {
	if err := CheckIdentityTargets(root); err != nil {
		return fmt.Errorf("refusing to write the vault identity (%s): %w", step, err)
	}
	if beforeIdentityWrite != nil {
		beforeIdentityWrite(step)
	}
	return nil
}

// ErrIdentityWroteOutside reports a write that resolved outside the vault.
var ErrIdentityWroteOutside = errors.New("a write resolved outside the vault root")

// verifyWrittenInside checks that the file just written at path resolves inside
// the canonical vault root, and only REPORTS: it removes nothing. Undoing a write
// is revertOwnedWrite's job, which proves ownership first.
func verifyWrittenInside(root, path string) error {
	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve the vault root %s: %w", root, err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("%w: %s is not where it was written: %v", ErrIdentityWroteOutside, path, err)
	}
	if resolved != rootResolved && !strings.HasPrefix(resolved, rootResolved+string(filepath.Separator)) {
		return fmt.Errorf("%w: %s resolved to %s", ErrIdentityWroteOutside, path, resolved)
	}
	return nil
}

// stampFileBytes is the exact content WriteStamp writes for version, so a cleanup
// can tell a stamp THIS run wrote from one that was already there.
func stampFileBytes(version int) []byte {
	var buf bytes.Buffer
	_ = toml.NewEncoder(&buf).Encode(Stamp{Surface: version})
	return buf.Bytes()
}

// targetRecord is what existed at a write target immediately before this run
// wrote it: where the path resolved to, and (for a regular file) its identity and
// content. info is nil when the target was absent.
type targetRecord struct {
	path     string
	resolved string
	info     os.FileInfo
	data     []byte
	// foreign marks a target that was present but not a regular file; this run
	// never owns such a thing.
	foreign bool
}

// resolveTargetPath is where path points right now: its directory resolved
// through any symlinks, joined with its base name (the lexical path when the
// directory cannot be resolved).
func resolveTargetPath(path string) string {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return path
	}
	return filepath.Join(dir, filepath.Base(path))
}

// recordTarget records what exists at path, before a write to it.
func recordTarget(path string) targetRecord {
	rec := targetRecord{path: path, resolved: resolveTargetPath(path)}
	info, err := os.Lstat(path)
	if err != nil {
		return rec
	}
	if !info.Mode().IsRegular() {
		rec.foreign = true
		return rec
	}
	rec.info = info
	rec.data, _ = os.ReadFile(path)
	return rec
}

// refuseNonRegular refuses to write over a target that exists and is not a
// regular file (a symlink, directory, device...): an atomic rename would replace
// it, and a replaced symlink cannot be restored as it was.
func refuseNonRegular(rec targetRecord) error {
	if rec.foreign {
		return fmt.Errorf("refusing to write the vault identity: %s exists and is not a regular file (%w)", rec.path, ErrIdentityWroteOutside)
	}
	return nil
}

// revertOwnedWrite is the ONE helper that undoes a write of this run, and it
// proves ownership before it touches anything (operator ruling on B2'):
//
//   - the path must still resolve where it was recorded, or nothing is touched
//     (the destination changed after the record, so nothing here is known to be ours);
//   - a file ABSENT before and now holding exactly the bytes this run wrote was
//     CREATED by this run: it is removed;
//   - a file PRESENT before, now a different inode holding exactly the bytes this
//     run wrote, was REPLACED by this run: its prior bytes (and permissions) are
//     restored;
//   - anything else is left untouched: the same inode (a no-op write, such as a
//     stamp already current), content this run did not write, or a target that
//     is not a regular file.
//
// It returns a short note saying what it did, for the refusal's message.
func revertOwnedWrite(rec targetRecord, written []byte) string {
	name := filepath.Base(rec.path)
	if rec.foreign {
		return name + ": left untouched (not a regular file)"
	}
	if resolveTargetPath(rec.path) != rec.resolved {
		return name + ": left untouched (the path no longer resolves where it was recorded)"
	}
	cur, err := os.Lstat(rec.path)
	if err != nil {
		return name + ": nothing to undo"
	}
	if !cur.Mode().IsRegular() {
		return name + ": left untouched (not a regular file)"
	}
	curData, err := os.ReadFile(rec.path)
	if err != nil {
		return name + ": left untouched (unreadable)"
	}
	switch {
	case rec.info == nil:
		if !bytes.Equal(curData, written) {
			return name + ": left untouched (not this run's content)"
		}
		if err := os.Remove(rec.path); err != nil {
			return name + ": could not be removed: " + err.Error()
		}
		return name + ": removed (created by this run)"
	case os.SameFile(rec.info, cur):
		return name + ": left untouched (not changed by this run)"
	case !bytes.Equal(curData, written):
		return name + ": left untouched (not this run's content)"
	}
	if err := writeStampFileAtomic(rec.path, rec.data); err != nil {
		return name + ": could not be restored: " + err.Error()
	}
	_ = os.Chmod(rec.path, rec.info.Mode().Perm())
	return name + ": restored to its prior bytes (replaced by this run)"
}

// RegenerateVaultID replaces the vault's id with a fresh one. It is the ONE
// sanctioned id change, for a rehearsal copy made by `cp -r` and stripped of
// its remotes, whose manifest still carries the original's id. It refuses a
// manifest with no id (there is nothing to regenerate; use the backfill). The
// caller (internal/storage) refuses while any remote is configured.
func RegenerateVaultID(root string) (string, error) {
	if root == "" {
		return "", ErrNoVault
	}
	m, err := ReadVaultManifest(root)
	if err != nil {
		return "", err
	}
	if m.ID == "" {
		return "", errors.New("vault.toml carries no vault id to regenerate")
	}
	m.ID = NewVaultID()
	if err := writeVaultManifest(root, m, true, false); err != nil {
		return "", err
	}
	return m.ID, nil
}

// CheckIdentityTargets proves, before anything is written, that the two files the
// identity backfill writes, Audits/.surface and .vibe-palace/vault.toml, are
// plain paths inside the vault: no component of either is a symbolic link, and
// each directory that exists resolves under the vault root. WriteStamp and the
// manifest writer would otherwise follow a symlinked Audits or .vibe-palace and
// write OUTSIDE the vault.
func CheckIdentityTargets(root string) error {
	if root == "" {
		return ErrNoVault
	}
	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve the vault root %s: %w", root, err)
	}
	for _, rel := range []string{vaultManifestDir, filepath.Join(vaultManifestDir, vaultManifestFile),
		auditsStampDir, filepath.Join(auditsStampDir, stampFilename)} {
		full := filepath.Join(root, rel)
		info, lerr := os.Lstat(full)
		if lerr != nil {
			// Absent, or beneath a non-directory (the write itself will then fail
			// and say so): nothing here for the write to follow.
			if os.IsNotExist(lerr) || errors.Is(lerr, syscall.ENOTDIR) {
				continue
			}
			return fmt.Errorf("inspect %s: %w", filepath.ToSlash(rel), lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link: the identity backfill writes only inside the vault and will not follow it",
				filepath.ToSlash(rel))
		}
		resolved, rerr := filepath.EvalSymlinks(full)
		if rerr != nil {
			return fmt.Errorf("resolve %s: %w", filepath.ToSlash(rel), rerr)
		}
		if resolved != rootResolved && !strings.HasPrefix(resolved, rootResolved+string(filepath.Separator)) {
			return fmt.Errorf("%s resolves to %s, outside the vault", filepath.ToSlash(rel), resolved)
		}
	}
	return nil
}
