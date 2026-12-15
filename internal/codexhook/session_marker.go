// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package codexhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// markerDirName is the per-checkout sentinel directory this package shares with
// internal/hook's claim sentinels. Spelled inline there too (hook.go:307); the
// project has no single constant for it.
const markerDirName = ".vibe-palace"

// sessionMarkerPrefix names a Vibe-Palace Codex session marker. The session id
// is the filename SUFFIX, so one file exists per live session and a second one
// is DETECTABLE rather than silently overwriting the first.
const sessionMarkerPrefix = "codex-session-"

// markerTTL bounds how long a marker may be believed.
//
// It exists because a session that never emits SessionEnd — killed, crashed,
// SIGHUP'd — leaves its marker behind, and nothing else will reap it (the
// supersede reap in RecordSessionStart removes only markers that carry
// ended_at, i.e. whose SessionEnd was seen):
// hook.SweepClaims filters on claimPrefix ("claimed-") alone (claim.go:114), so
// a codex-session-* file is invisible to it. Without the TTL one dead session
// would make its checkout permanently ambiguous.
//
// 🔴 The TTL is applied by the READER, which treats an expired marker as ABSENT
// and never unlinks it, so an expired marker is IGNORED, not removed, and stays
// on disk. Physical removal belongs to the hook's supersede reap alone, and only
// for a marker whose SessionEnd was seen. "Absent" means
// excluded from the candidate set entirely, so one live marker beside one
// expired marker is ONE candidate and derivation still succeeds.
const markerTTL = 24 * time.Hour

// markerNow is the clock the marker writer and reader share. A var so tests can
// pin "now" rather than sleep; production leaves it time.Now. Same shape and
// same reason as hook.claimNow (internal/hook/claim.go:83).
var markerNow = time.Now

// sessionMarker is the on-disk document.
//
// WrittenAt is a time.Time, not a preformatted string: encoding/json renders it
// through Time.MarshalJSON, which emits RFC 3339 WITH SUB-SECOND PRECISION, and
// parses it back symmetrically. That is deliberately not the time.RFC3339 layout
// constant, which is second-resolution and would make two markers written inside
// one second indistinguishable. No hand-rolled layout string anywhere.
type sessionMarker struct {
	SessionID string    `json:"session_id"`
	Model     string    `json:"model"`
	WrittenAt time.Time `json:"written_at"`
	// EndedAt: Codex SENT SessionEnd for this id (a daemon restart sends it too,
	// so it is a hint, not proof the session ended). Set by
	// MarkSessionMarkerEnded, cleared by the next SessionStart for the same id.
	// ReadSessionMarker ignores it; only the supersede reap reads it.
	EndedAt *time.Time `json:"ended_at,omitempty"`
}

// markerLockName is the per-checkout advisory lock serializing every marker
// mutation that depends on another marker's state: the first-start decision, the
// marker write, the ended_at annotation and the supersede reap. Its name does not
// begin with sessionMarkerPrefix, so the reader's glob never sees it.
//
// It is the project's named-file lock idiom (vaultlock.AcquireFileWithTimeout,
// ADR-003) on a checkout-local file; the file is left in place on release.
const markerLockName = "codex-markers.lock"

// markerLockBudget bounds the SessionEnd side's wait. The critical sections are
// a few small file operations, so contention is rare; the budget exists so a
// stuck holder can never eat the 3 s SessionEnd hook budget (the archive gets
// 2.6 s after the annotation). A variable only so tests can shorten it.
var markerLockBudget = 500 * time.Millisecond

// defaultMarkerStartLockBudget is the SessionStart side's wait.
//
// Codex's default timeout for a SessionStart command hook is 600 s and
// hooks.json sets none, but 600 s is a CEILING, not a latency target: Codex
// waits for the hook before the first turn, so a lock held until timeout delays
// the user's first turn by the whole budget. The holders keep the lock for
// milliseconds, and a timeout is benign (see RecordSessionStart), so 2 s is
// hundreds of times the expected hold and nothing longer is worth the delay.
// A test pins this value.
const defaultMarkerStartLockBudget = 2 * time.Second

// markerStartLockBudget is a variable only so tests can shorten it.
var markerStartLockBudget = defaultMarkerStartLockBudget

// errMarkerLockTimeout reports that the marker lock was not acquired within its
// budget. It is a contention outcome; callers log it and never fail a hook.
var errMarkerLockTimeout = errors.New("codex session marker lock not acquired within its budget")

// Test seams (nil in production), both reached while the lock is held.
var (
	reapAfterCheckHook    func() // after a sibling was verified ended, before its removal
	annotateAfterReadHook func() // after the annotator read the marker, before it writes
)

func markerLockPath(cwd string) string { return filepath.Join(cwd, markerDirName, markerLockName) }

// lockMarkers takes the per-checkout marker lock with a bounded wait. flock is
// not reentrant: never call it twice on one goroutine.
func lockMarkers(cwd string, budget time.Duration) (release func(), err error) {
	if err := os.MkdirAll(filepath.Join(cwd, markerDirName), 0o755); err != nil {
		return nil, err
	}
	rel, err := vaultlock.AcquireFileWithTimeout(context.Background(), markerLockPath(cwd), budget)
	if errors.Is(err, vaultlock.ErrLockWaitTimeout) {
		return nil, errMarkerLockTimeout
	}
	if err != nil {
		return nil, err
	}
	return func() { _ = rel() }, nil
}

// SessionMarkerPath returns the marker path for one session in one checkout.
//
// 🔴 It CLEANS but does not CONSTRAIN — filepath.Join resolves ".." rather than
// refusing it. It is the single definition of where a marker lives, and it is
// reached in production only THROUGH safeSessionMarkerPath, which refuses an id
// that would leave the marker directory. Nothing that writes or removes may
// call this directly.
func SessionMarkerPath(cwd, sessionID string) string {
	return filepath.Join(cwd, markerDirName, sessionMarkerPrefix+sessionID)
}

// errUnsafeSessionID refuses a session id that would place the marker anywhere
// but directly inside the checkout's marker directory.
var errUnsafeSessionID = errors.New("codex session id is not a single safe path component")

// safeSessionMarkerPath resolves the marker path for sessionID and refuses any
// id that escapes the marker directory.
//
// 🔴 WHY BOTH A CHARACTER RULE AND A CONTAINMENT CHECK. The id arrives on the
// hook event and the code otherwise treats it as trusted, which hands
// RemoveSessionMarker an arbitrary-file delete primitive and WriteSessionMarker
// an arbitrary-file overwrite. Measured against this exact construction:
//
//	"../../../../victim"  -> /home/johns/code/victim                ESCAPES
//	"../../etc/cron.d/x"  -> <cwd>/.vibe-palace/etc/cron.d/x        ESCAPES
//	"a/b"                 -> <cwd>/.vibe-palace/codex-session-a/b   ESCAPES
//	"/etc/passwd"         -> <cwd>/.vibe-palace/codex-session-/etc/passwd
//
// 🔴 filepath.IsLocal ALONE IS NOT SUFFICIENT, and that is not a guess:
// IsLocal("a/b") is TRUE, and the third line above still leaves the marker
// directory. The separator rule is what catches it. IsLocal is kept anyway for
// what it adds — absolute paths, ".." elements, and the platform-reserved names
// it knows about — and the containment assertion is the actual guarantee,
// because it is stated over the RESOLVED path rather than over the characters
// someone thought to enumerate.
//
// The id is a filename SUFFIX, so "." and ".." are in fact harmless here
// (they render as "codex-session-." and "codex-session-.."). They are refused
// regardless: no real Codex session id looks like that, and a rule that admits
// a dot segment invites the next reader to relax it.
func safeSessionMarkerPath(cwd, sessionID string) (string, error) {
	if strings.ContainsRune(sessionID, '/') || strings.ContainsRune(sessionID, os.PathSeparator) ||
		sessionID == "." || sessionID == ".." || !filepath.IsLocal(sessionID) {
		return "", fmt.Errorf("%w: %q", errUnsafeSessionID, sessionID)
	}
	path := SessionMarkerPath(cwd, sessionID)
	if filepath.Dir(path) != filepath.Clean(filepath.Join(cwd, markerDirName)) {
		return "", fmt.Errorf("%w: %q resolves outside the marker directory", errUnsafeSessionID, sessionID)
	}
	return path, nil
}

// WriteSessionMarker records the authoritative session id and model that Codex
// supplied on SessionStart, where the MCP server can later read them.
//
// This is the whole mechanism by which a Codex MCP note learns its host session
// id. The server cannot derive it: vp mcp runs as a child of the SHARED
// app-server daemon, so os.Getppid() names the daemon rather than a session and
// collides across concurrent sessions; the process environment carries no
// session id; and vp's MCP library parses no session id from the initialize
// handshake (mark3labs/mcp-go InitializeParams carries only protocolVersion,
// capabilities and clientInfo, with no _meta passthrough).
//
// The caller supplies cwd from the hook event, never from an agent argument.
//
// An ABSENT id (empty) returns nil — there is nothing to record, and that is a
// normal shape. A MALFORMED id returns an ERROR, because it means something
// upstream is wrong and silence would hide it. That costs nothing here:
// HandleSessionStart logs the error and still emits the bootstrap injection,
// so a refusal can never turn a marker problem into a capture problem.
func WriteSessionMarker(cwd, sessionID, model string) error {
	if strings.TrimSpace(cwd) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	// Resolved and refused BEFORE anything is marshalled or any directory is
	// created: MkdirAll below would otherwise happily build whatever
	// intermediate path a traversing id named.
	path, err := safeSessionMarkerPath(cwd, sessionID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(sessionMarker{SessionID: sessionID, Model: model, WrittenAt: markerNow()})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

// RemoveSessionMarker deletes the marker for ONE session id.
//
// 🔴 It removes exactly the named file and never globs. Its only caller is the
// supersede reap in RecordSessionStart, which has just verified, under the
// marker lock, that this id's marker carries ended_at. Deleting a sibling on any
// other basis (timestamp order, "newest wins", an un-ended marker) would let a
// later session disarm a LIVE earlier one, after which that session's note is
// stamped with the wrong id — a stamp that is sticky (capture.mergeCaptureMeta
// carries it forward) and unrecoverable (storage.BackfillArchiveLink refuses to
// overwrite it). An unjoined note is a gap; a cross-linked note is corruption.
// SessionEnd never calls this: see HandleSessionEnd for why a SessionEnd event is
// not proof that a session ended.
//
// Both no-ops are load-bearing. An empty id must not resolve to the directory
// itself, and a missing file must not be an error: the reap names ids
// it has just read, and a lost race with another remover must not become an
// error.
//
// A MALFORMED id is the third case and is distinct from both: it returns an
// error, matching WriteSessionMarker. The reap logs and discards that error, so
// surfacing it costs no capture and no exit code.
func RemoveSessionMarker(cwd, sessionID string) error {
	if strings.TrimSpace(cwd) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	// Refused before os.Remove sees it. Without this the id — which arrives on
	// the hook event — is an arbitrary-file delete primitive.
	path, err := safeSessionMarkerPath(cwd, sessionID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ReadSessionMarker resolves the one live Codex session id and model recorded
// for checkout dir, or "", "" when it cannot be CONFIRMED.
//
// It NEVER guesses. Every failure — no marker, unreadable, malformed, expired,
// a filename that disagrees with its own body, or MORE THAN ONE live candidate
// — returns empty, meaning "cannot be confirmed". That mirrors
// hostsession.ClaudeSessionID's contract and exists for the same reason: the
// archive linker matches on the stamped id alone, so a wrong stamp mis-links
// another session's transcript while an empty one leaves the note honestly
// unlinked.
//
// 🔴 Two live markers means two concurrent Codex sessions in one checkout, and
// nothing on disk says which one is asking. That is ambiguous and returns empty
// for BOTH. Do not add a tie-break; the one rule that removes a marker is
// documented at HandleSessionEnd (RecordSessionStart's reap, ended_at siblings
// only), and ended_at itself is deliberately ignored here.
//
// Unlike the writer and the remover, this needs no path guard, and that was
// confirmed rather than assumed:
//   - filepath.Glob's "*" does NOT cross a separator — measured: with files at
//     .vibe-palace/codex-session-good and .vibe-palace/etc/cron.d/x, the glob
//     below returns only the former. A marker planted in a subdirectory is
//     unreachable from here.
//   - filepath.Base strips any directory component before the suffix is taken.
//   - the filename/body agreement check then forces the returned id to equal
//     that Base-derived suffix, so the id this function hands back is itself a
//     single path component. Anything that later feeds it to
//     RemoveSessionMarker is therefore safe by construction.
func ReadSessionMarker(dir string) (sessionID, model string) {
	if strings.TrimSpace(dir) == "" {
		return "", ""
	}
	matches, err := filepath.Glob(filepath.Join(dir, markerDirName, sessionMarkerPrefix+"*"))
	if err != nil {
		return "", ""
	}
	now := markerNow()
	var foundID, foundModel string
	found := 0
	for _, path := range matches {
		// The filename suffix and the body must agree about whose marker this
		// is. Without this check a renamed file is a second source of truth.
		suffix := strings.TrimPrefix(filepath.Base(path), sessionMarkerPrefix)
		if suffix == "" {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var doc sessionMarker
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		if doc.SessionID == "" || doc.SessionID != suffix {
			continue
		}
		// 🔴 A FUTURE-dated stamp is LIVE, not expired. Sub yields a negative
		// duration under clock skew, and a negative duration is not > markerTTL.
		// Never replace this with an absolute or Abs() comparison: that reads a
		// skewed-future marker as expired and discards the newest one first.
		if now.Sub(doc.WrittenAt) > markerTTL {
			continue
		}
		found++
		if found > 1 {
			return "", ""
		}
		foundID, foundModel = doc.SessionID, doc.Model
	}
	if found != 1 {
		return "", ""
	}
	return foundID, foundModel
}

// MarkSessionMarkerEnded records that Codex sent SessionEnd for sessionID by
// rewriting THAT marker with EndedAt set. It never deletes and never creates a
// marker, and it leaves WrittenAt alone, so the 24 h TTL is unaffected.
// Idempotent: an already-ended marker is left as it is.
//
// It takes the marker lock and writes through a unique temp file, so it cannot
// clobber a concurrent SessionStart's fresh marker. On lock timeout it skips the
// annotation and returns errMarkerLockTimeout: a marker left un-ended costs only
// a supersede that does not happen until the TTL, never a wrong id.
func MarkSessionMarkerEnded(cwd, sessionID string) error {
	if strings.TrimSpace(cwd) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	path, err := safeSessionMarkerPath(cwd, sessionID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil // nothing to annotate; never create the lock directory for it
	}
	release, err := lockMarkers(cwd, markerLockBudget)
	if err != nil {
		return err
	}
	defer release()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc sessionMarker
	if json.Unmarshal(raw, &doc) != nil || doc.SessionID != sessionID || doc.EndedAt != nil {
		return nil
	}
	if annotateAfterReadHook != nil {
		annotateAfterReadHook()
	}
	now := markerNow()
	doc.EndedAt = &now
	out, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "marker-*.tmp") // unique, and not codex-session-*
	if err != nil {
		return err
	}
	_, werr := tmp.Write(append(out, '\n'))
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// RecordSessionStart is the SessionStart side. Under the marker lock it decides
// whether this is the FIRST marker for the id in this checkout, writes the
// marker (a fresh document, so a re-fire clears ended_at), and, only for a first
// start, removes sibling markers whose ended_at is set. The reap is
// compare-and-remove: each sibling is re-read, id-checked and ended-checked at
// the moment of decision, under the same lock that serializes re-fires and
// annotations, so a sibling that re-fired in between is never removed.
//
// ON LOCK FAILURE (a timeout, or any other error taking the lock, such as an
// unopenable lock file) it branches on whether the id already has a marker, decided by
// a Stat of the safe path:
//
//   - BRAND-NEW id (no own marker): write it anyway, outside the lock, and never
//     reap. Without it a live sibling would be the sole candidate and this
//     session's captures would resolve to the sibling. A reaper cannot delete
//     this fresh marker: it removes only markers whose re-read under the lock
//     shows ended_at, and a fresh marker has none (a half-written one fails to
//     parse and is skipped). Worst case it makes two candidates, which resolve
//     to "".
//   - RE-FIRE (own marker exists, or the Stat failed otherwise): write NOTHING.
//     An unlocked rewrite of an ended marker is what a reaper holding a stale
//     read would then delete, mis-stamping this session as the new one. Leaving
//     the marker alone costs at most the accepted residual owned by
//     codex-session-marker-is-not-correlated-to-the-requesting-session.
//
// Either way the lock error is returned so the caller can log it.
func RecordSessionStart(cwd, sessionID, model string) error {
	if strings.TrimSpace(cwd) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	// The safe path FIRST: only the path it returns is ever stat'ed.
	path, err := safeSessionMarkerPath(cwd, sessionID)
	if err != nil {
		return err
	}
	release, lerr := lockMarkers(cwd, markerStartLockBudget)
	if lerr != nil {
		// ANY failure to take the lock (a timeout, or a sidecar that cannot be
		// created or opened) leaves the same two cases: see the doc comment.
		if _, serr := os.Stat(path); os.IsNotExist(serr) {
			return errors.Join(WriteSessionMarker(cwd, sessionID, model), lerr)
		}
		return lerr
	}
	defer release()
	_, statErr := os.Stat(path)
	first := os.IsNotExist(statErr)
	if err := WriteSessionMarker(cwd, sessionID, model); err != nil {
		return err
	}
	if !first {
		return nil
	}
	return removeEndedSiblingsLocked(cwd, sessionID)
}

// removeEndedSiblingsLocked removes the markers of OTHER sessions whose own
// SessionEnd was seen (ended_at set). The marker lock must be held.
func removeEndedSiblingsLocked(cwd, keepID string) error {
	matches, err := filepath.Glob(filepath.Join(cwd, markerDirName, sessionMarkerPrefix+"*"))
	if err != nil {
		return err
	}
	var firstErr error
	for _, path := range matches {
		id := strings.TrimPrefix(filepath.Base(path), sessionMarkerPrefix)
		if id == "" || id == keepID {
			continue
		}
		safe, err := safeSessionMarkerPath(cwd, id)
		if err != nil || safe != path {
			continue
		}
		raw, err := os.ReadFile(safe) // re-read at the moment of decision
		if err != nil {
			continue
		}
		var doc sessionMarker
		if json.Unmarshal(raw, &doc) != nil || doc.SessionID != id || doc.EndedAt == nil {
			continue
		}
		if reapAfterCheckHook != nil {
			reapAfterCheckHook()
		}
		if err := RemoveSessionMarker(cwd, id); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
