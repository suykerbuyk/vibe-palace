// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package codexhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/capture"
	"github.com/suykerbuyk/vibe-palace/internal/detachlaunch"
	"github.com/suykerbuyk/vibe-palace/internal/hook"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

const sessionEndArchiveBudget = 2600 * time.Millisecond

// archiveBudget is sessionEndArchiveBudget in production; a test shrinks it to
// prove the hook returns inside its ceiling when a receipt attempt is slow.
var archiveBudget = sessionEndArchiveBudget

// Options carries what cmd/vp resolves once per process and the handler cannot
// resolve for itself.
type Options struct {
	// endMarked is set by HandleSessionEnd, which has already annotated the
	// session marker, so ProcessSessionEnd does not annotate it a second time.
	endMarked bool

	// Now is a test seam for the clock the archive names its day from. It is nil
	// in production, which leaves CreateOptions.Now zero so archive.Create keeps
	// its time.Now() default; a test sets it to place two SessionEnd events on
	// different calendar days.
	Now func() time.Time

	// VPVersion is the vp binary version string, recorded in the manifest for
	// schema forensics. cmd/vp passes cli.BuildInfo.Version; the zero value
	// writes no vp_version, which is what every Codex manifest before this
	// change recorded.
	VPVersion string

	// Launch starts the detached pending-archive ingester after a successful
	// archive + receipt. A nil Launch spawns nothing, which is the library and
	// test default — see hook.LaunchArchiveIngester.
	Launch detachlaunch.LaunchFunc

	// OnVaultResolved runs ONCE, after the vault is resolved from the event's
	// cwd and before any work, so the caller can point logging and the surface
	// check at the vault this run actually writes.
	//
	// It is a callback rather than a return value because the re-point has to
	// happen BEFORE the work for the work's own log lines to land in the right
	// file, and because initLoggingForVault lives in cmd/vp, which this package
	// cannot import. Nil is a no-op.
	OnVaultResolved func(*storage.Vault)

	// OnLiveVaultRefusal runs when resolution was REFUSED to protect the live
	// vault, immediately before the one diagnostic line is written, so the
	// caller can attach a log destination where there is otherwise none: the
	// refusal happens before any vault is known, so without this the diagnostic
	// has nowhere to go.
	//
	// This package decides WHETHER (the sentinel) and WHAT (the message); the
	// caller decides WHERE, because that is a vault-logging policy question and
	// initLoggingForVault lives in cmd/vp. Nil is a no-op.
	OnLiveVaultRefusal func()
}

type SessionEndEvent struct {
	SessionID      string `json:"session_id"`
	CWD            string `json:"cwd"`
	TranscriptPath string `json:"transcript_path"`
	Reason         string `json:"reason"`
	HookEventName  string `json:"hook_event_name"`
}

// HandleSessionEnd is the JSON protocol boundary. Unlike SessionStart, a
// missing or unusable transcript is a hard failure: no archive is claimed.
//
// It is the ONLY place that logs a resolution failure. Everything downstream of
// the vault — archive failure, receipt failure, a gate skip, a failed ingester
// launch — is logged by ProcessSessionEnd or by the hook package, because those
// happen after OnVaultResolved has pointed logging at the right vault.
func HandleSessionEnd(in io.Reader, out io.Writer, opts Options) error {
	var event SessionEndEvent
	if err := json.NewDecoder(in).Decode(&event); err != nil {
		return fmt.Errorf("decode Codex SessionEnd event: %w", err)
	}
	if event.HookEventName != "" && event.HookEventName != "SessionEnd" {
		return fmt.Errorf("unexpected Codex hook event %q", event.HookEventName)
	}
	if event.CWD == "" {
		return fmt.Errorf("Codex SessionEnd event has no cwd")
	}
	// A SessionEnd event is NOT proof the session ended. Codex's app-server
	// self-updater restarts the shared daemon on every scheduled release (five
	// times between 2026-12-09 and 2026-12-11; daemon-updater.stderr.log:
	// restart_requested -> shutdown_requested), and the daemon's thread teardown
	// sends SessionEnd with reason "other" — the only value Codex has — for every
	// live thread, indistinguishable from a real exit. The TUIs survive and the
	// same thread id keeps working. Deleting the marker stranded every live
	// session: vp_capture_session derived no archive id and its notes were never
	// linked.
	//
	// So SessionEnd ANNOTATES the marker (ended_at) and never deletes it, and it
	// does so HERE, first, before any step that can refuse or run long: the hook
	// is killed at its 3 s ceiling and a Go defer does not run on a kill. This
	// covers the three arms ProcessSessionEnd never reaches (no project signal,
	// an unusable project marker, a REFUSED vault binding), because a refusal
	// does not change what the event says about the marker. It is placed before
	// DetectSignal for the same reason it was before: a marker written at
	// SessionStart outlives a project marker that is removed or invalidated
	// mid-session.
	//
	// A marker stops being used in exactly two ways: the reader IGNORES it once
	// its TTL has passed (the file stays on disk), or the first SessionStart of a
	// different, brand-new session id in this checkout removes it, and only if it
	// carries ended_at (RecordSessionStart, under the marker lock). An un-ended
	// marker is never removed and a re-fire of a known id removes nothing.
	//
	// LIMITS: ended_at is a hint, not a fact. A session ended by a restart but
	// still live can lose its marker to a brand-new session before it re-fires
	// SessionStart, and a SessionStart that cannot take the lock leaves a
	// re-firing session as it was; see
	// codex-session-marker-is-not-correlated-to-the-requesting-session.
	markSessionEnded(event)
	opts.endMarked = true
	if project.DetectSignal(event.CWD) != project.SignalVibeConfig {
		return fmt.Errorf("Codex SessionEnd cwd has no Vibe-Palace project marker")
	}
	marker, err := project.LocateMarker(event.CWD)
	if err != nil {
		return fmt.Errorf("read Vibe-Palace project marker: %w", err)
	}
	if marker.Path == "" || marker.Name == "" || marker.NameErr != nil {
		return fmt.Errorf("Codex SessionEnd requires a valid [project].name marker")
	}
	vaultRoot, _, err := storage.ResolveVaultPath(event.CWD)
	if err != nil {
		logRefusedResolution(event, err, opts.OnLiveVaultRefusal)
		return fmt.Errorf("resolve Vibe-Palace vault: %w", err)
	}
	vault := storage.NewVault(vaultRoot)
	if opts.OnVaultResolved != nil {
		opts.OnVaultResolved(vault)
	}
	return ProcessSessionEnd(context.Background(), event, vault, marker.Name, out, opts)
}

// afterEndMarked and atSlowWork are test seams, nil in production.
// afterEndMarked runs right after the annotation; atSlowWork runs at the top of
// ProcessSessionEnd's work, before the transcript stat, the capture gates and
// the archive, so a test can prove the marker was annotated BEFORE slow work.
var (
	afterEndMarked func()
	atSlowWork     func()
	// afterArchive runs right after archive.Create succeeds: a test sleeps here
	// to spend the hook's budget on the archive step.
	afterArchive func()
	// writeReceipt is the receipt writer; a test replaces it to return the
	// populated-ref-plus-error shape the real writer has when the note landed
	// and the link step did not.
	writeReceipt = capture.WriteCodexArchiveReceipt
)

// markSessionEnded annotates this session's marker with ended_at. It never
// deletes and never fails the hook: an error is logged and the marker stays as
// it was (a lock timeout leaves it un-ended, so a later new session is not
// superseded until the TTL).
func markSessionEnded(event SessionEndEvent) {
	if err := MarkSessionMarkerEnded(event.CWD, event.SessionID); err != nil {
		slog.Warn("codex hook: could not annotate the session marker; it stays un-ended",
			"cwd", event.CWD, "session_id", event.SessionID, "err", err)
	}
	if afterEndMarked != nil {
		afterEndMarked()
	}
}

// logRefusedResolution writes the ONE diagnostic line for a resolution that was
// refused to protect the live vault, and writes nothing else anywhere.
//
// 🔴 THIS IS A DIAGNOSTIC, NOT A FALLBACK. The global vault is opened to reach
// a LOG FILE and for no other reason: this path captures nothing, into that
// vault or any other, and the caller still returns the error. An operator whose
// binding was refused currently gets no vp.log line at all, because the refusal
// happens before any vault is known; this is that line.
//
// 🔴 ErrVaultBindingRejected ONLY — deliberately. ErrHostConfigUnreadable does
// NOT need an arm here, and adding one would add a branch no test can show
// capable of failing. readProjectVaults() runs unconditionally in
// storage.ResolveVaultBinding, ahead of any tier selection, and its error
// returns immediately, so an unreadable host config never reaches the tier-3
// global fall-through and Codex never captures on it. Claude's paired guard
// (cmd/vp/cmd_hook.go) exists to stop CLAUDE's own extra storage.OpenVaultGlobal
// fallback, which re-reads the same config and may succeed. This path has no
// such fallback. See the task's Plan C6: examined twice, not a defect.
func logRefusedResolution(event SessionEndEvent, err error, attachLog func()) {
	if !errors.Is(err, storage.ErrVaultBindingRejected) {
		return
	}
	if attachLog != nil {
		attachLog()
	}
	slog.Error("codex hook: refusing to capture into the live vault",
		"cwd", event.CWD, "event", "SessionEnd", "session_id", event.SessionID,
		"host", storage.HostCodex, "err", err)
}

// ProcessSessionEnd archives Codex's supplied file path. Its split deadline
// keeps archive work bounded and leaves the remainder for the typed receipt.
func ProcessSessionEnd(parent context.Context, event SessionEndEvent, vault *storage.Vault, projectSlug string, out io.Writer, opts Options) error {
	// The marker is annotated at the top of this call (or by HandleSessionEnd,
	// which sets opts.endMarked), before any step below that can fail, skip or
	// take long; nothing in this function removes it. It is here as well as in
	// HandleSessionEnd because every SessionEnd test drives this function
	// directly. See HandleSessionEnd for why SessionEnd is not terminal.
	if !opts.endMarked {
		markSessionEnded(event)
	}
	if atSlowWork != nil {
		atSlowWork()
	}
	if parent == nil {
		parent = context.Background()
	}
	if event.SessionID == "" || event.TranscriptPath == "" || vault == nil || projectSlug == "" {
		return fmt.Errorf("SessionEnd requires session_id, transcript_path, project marker, and vault")
	}
	info, err := os.Stat(event.TranscriptPath)
	if err != nil {
		return fmt.Errorf("Codex transcript unavailable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("Codex transcript unavailable: expected a usable non-empty regular file")
	}
	// The capture opt-in gates, shared with the Claude hook. They run BEFORE
	// archive.Create because archive, receipt and link all lazily create
	// Projects/<slug>/, so a refusal afterwards would already have resurrected
	// a departed project's tree.
	//
	// A skip returns nil, not an error: the hook did exactly what it should
	// have, and cmd/vp turns a nil into exit 0. Returning an error here would
	// make every stale checkout read as a hook crash. GateCapture has already
	// logged which gate fired and why.
	if skip := hook.GateCapture(storage.HostCodex, vault.Root, projectSlug, event.CWD, event.SessionID); skip != hook.SkipNone {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, archiveBudget)
	defer cancel()
	// The owned set is armed before the first capture write: it snapshots the
	// project's .surface stamp as it is now. This hook runs NO git. What it
	// wrote is handed to the detached `vp drain archives` child, which commits
	// exactly those paths with no 3 s ceiling over it (hook.LaunchCaptureFollowUp).
	owned := hook.NewOwnedSet(vault.Root, projectSlug)
	var archiveNow time.Time
	if opts.Now != nil {
		archiveNow = opts.Now()
	}
	created, err := archive.Create(archive.CreateOptions{
		Now:     archiveNow,
		Context: ctx, Adapter: archive.CodexRawAdapterName, SessionID: event.SessionID,
		SourcePath: event.TranscriptPath, SourceCWD: event.CWD, VaultRoot: vault.Root, ProjectSlug: projectSlug,
		VPVersion:   opts.VPVersion,
		LockPosture: archive.LockNonBlocking, MaxArchiveBytes: archive.DefaultMaxArchiveBytes,
	})
	if err != nil {
		slog.Warn("codex hook: archive failed; no receipt written",
			"project", projectSlug, "session_id", event.SessionID, "host", storage.HostCodex, "err", err)
		return fmt.Errorf("archive Codex transcript: %w", err)
	}
	owned.AddAbs(created.ManifestPath)
	owned.AddAbs(created.ArchivePath)
	owned.AddIfExists(created.ManifestPath + ".sig")
	if afterArchive != nil {
		afterArchive()
	}
	// Retried inside the SAME ctx that bounds the archive: a loser of the
	// sessions-directory lock race (every SessionEnd of a daemon restart for one
	// project contends for it) retries its non-blocking try-locks with 2-10 ms
	// jitter, holding no lock while it waits, and stops admitting attempts the
	// remaining budget cannot cover (capture.RetryReceipt). The hook never
	// blocks in Acquire and never outlives its ceiling for the retry's sake.
	//
	// An already-expired budget attempts NOTHING (not even RetryReceipt's
	// unconditional first attempt: the archive used the hook's time) and takes the
	// same failure path below, so the receipt is handed to the child instead of
	// being lost to a --commit-only launch.
	var (
		receipt   storage.SessionRef
		repointed []string
	)
	budgetSpent := false
	if cerr := ctx.Err(); cerr != nil {
		budgetSpent = true
		slog.Warn("codex hook: archive created but the receipt budget expired; note and link incomplete",
			"project", projectSlug, "session_id", event.SessionID, "host", storage.HostCodex, "err", cerr)
		err = fmt.Errorf("receipt budget exhausted: %w", cerr)
	} else {
		receipt, repointed, err = capture.RetryReceipt(ctx, func() (storage.SessionRef, []string, error) {
			return writeReceipt(vault, projectSlug, event.SessionID, created.ManifestPath)
		})
	}
	// A receipt can fail AFTER its note landed (the note upsert succeeded and
	// the link step did not): the ref comes back populated beside the error,
	// and that note is this run's write whether or not the call succeeded.
	owned.AddRel(receipt.NotePath)
	// The link step also re-points OTHER notes of this session (an MCP wrap note,
	// say) at the archive; each is this run's write, partial error or not.
	for _, rel := range repointed {
		owned.AddRel(rel)
	}
	if err != nil {
		if !budgetSpent {
			slog.Warn("codex hook: archive created but the receipt failed; note and link incomplete",
				"project", projectSlug, "session_id", event.SessionID, "host", storage.HostCodex, "err", err)
		}
		// Hand the receipt to the detached child: it has no 3 s ceiling, retries
		// for up to 30 s, then commits what it wrote with the pair. The archive
		// is on disk, so --first still tells it which archive to ingest first.
		hook.LaunchReceiptFollowUp(opts.Launch, vault.Root, projectSlug, created.Manifest.SourceSHA256,
			archive.VaultRelPath(vault.Root, created.ManifestPath), owned)
		return fmt.Errorf("archive created; note/link incomplete: %w", err)
	}
	if _, err := fmt.Fprintf(out, "archived: %s\n", created.ManifestPath); err != nil {
		hook.LaunchCaptureFollowUp(opts.Launch, vault.Root, projectSlug, "", false, owned)
		return fmt.Errorf("write SessionEnd result: %w", err)
	}
	// LAST, and only on full success. After the receipt so the detached drain
	// cannot race the note write, and after the success line so the hook's
	// observable result never depends on an exec that may not start. A launch
	// failure is one Warn inside LaunchArchiveIngester and nothing else.
	//
	// 🔴 The --first argument is the archive's source_sha256, never its path:
	// `vp drain archives` silently ignores a non-hash --first.
	hook.LaunchCaptureFollowUp(opts.Launch, vault.Root, projectSlug, created.Manifest.SourceSHA256, true, owned)
	return nil
}
