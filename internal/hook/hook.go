// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/capture"
	"github.com/suykerbuyk/vibe-palace/internal/detachlaunch"
	"github.com/suykerbuyk/vibe-palace/internal/enrichment"
	"github.com/suykerbuyk/vibe-palace/internal/memory"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// Payload carries the fields extracted from a hook invocation's stdin JSON.
// Two clients emit it in two different wire formats, and UnmarshalJSON below
// reconciles them: Claude Code sends snake_case keys (session_id) with
// PascalCase event values ("SessionEnd"); Grok sends camelCase keys
// (sessionId) with snake_case event values ("session_end"). The struct itself
// is the canonical, post-normalization shape — snake_case keys, PascalCase
// event — so every consumer below (the ValidEvents gate, the
// HookEventName == "SessionEnd" branches) sees one format regardless of client.
type Payload struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	CWD            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`

	// Dialect names which of those two wire formats this payload actually
	// arrived in — the discriminator UnmarshalJSON used to compute and throw
	// away. It is set ONLY by UnmarshalJSON, so a Payload built as a struct
	// literal carries DialectUnknown, which is correct: nothing was observed.
	Dialect string `json:"-"`
}

// Wire dialects a hook payload can arrive in. These are HOST EVIDENCE, and the
// strongest kind this path has: the dialect is a property of the bytes the host
// itself wrote to our stdin, so unlike an environment variable it cannot be
// inherited by an unrelated process launched from inside a host's session. That
// distinction is the whole reason it is recorded — see the Host resolution in
// Run below.
const (
	DialectClaude  = "claude"
	DialectGrok    = "grok"
	DialectUnknown = ""
)

// detectDialect reports which wire format supplied this payload's fields.
//
// It answers on the SPELLING of the keys, not their values: Claude Code sends
// snake_case (session_id), Grok sends camelCase (sessionId), and no client sends
// both. A payload mixing the two is not a client vp knows — it is a synthetic or
// malformed invocation — and returns DialectUnknown rather than picking a winner,
// because the point of this signal is that it identifies a host and a guess
// identifies nothing. `cwd` is spelled identically by both and contributes no
// evidence, so it is not consulted.
func detectDialect(snake, camel []string) string {
	snakeSeen, camelSeen := false, false
	for _, v := range snake {
		if v != "" {
			snakeSeen = true
		}
	}
	for _, v := range camel {
		if v != "" {
			camelSeen = true
		}
	}
	switch {
	case snakeSeen && !camelSeen:
		return DialectClaude
	case camelSeen && !snakeSeen:
		return DialectGrok
	default:
		return DialectUnknown
	}
}

// UnmarshalJSON accepts BOTH the Claude Code (snake_case key) and Grok
// (camelCase key) hook wire formats and normalizes to the canonical Payload.
//
// Go's encoding/json key matching is case-insensitive but not
// separator-insensitive, so `sessionId` never binds to a `session_id` tag — the
// underscore differs. That single gap is why a Grok hook payload used to land
// with only `cwd` populated and fail at "session_id is required": Grok sends a
// COMPLETE payload, just under different keys. We therefore read every field
// under both spellings and take the first non-empty, then canonicalize the
// event value. A genuinely empty payload still yields an empty SessionID and is
// still rejected by Run — this reconciles formats, it does not swallow blanks.
func (p *Payload) UnmarshalJSON(data []byte) error {
	var raw struct {
		SessionID           string `json:"session_id"`
		SessionIDCamel      string `json:"sessionId"`
		TranscriptPath      string `json:"transcript_path"`
		TranscriptPathCamel string `json:"transcriptPath"`
		CWD                 string `json:"cwd"`
		HookEventName       string `json:"hook_event_name"`
		HookEventNameCamel  string `json:"hookEventName"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.SessionID = firstNonEmpty(raw.SessionID, raw.SessionIDCamel)
	p.TranscriptPath = firstNonEmpty(raw.TranscriptPath, raw.TranscriptPathCamel)
	p.CWD = raw.CWD
	p.HookEventName = canonicalHookEvent(firstNonEmpty(raw.HookEventName, raw.HookEventNameCamel))
	// Keep WHICH spelling matched. This used to be computed implicitly by the
	// firstNonEmpty calls above and discarded on the next line — transport-observed
	// evidence about the client, thrown away by the one function in the tree that
	// could see it.
	p.Dialect = detectDialect(
		[]string{raw.SessionID, raw.TranscriptPath, raw.HookEventName},
		[]string{raw.SessionIDCamel, raw.TranscriptPathCamel, raw.HookEventNameCamel},
	)
	return nil
}

// firstNonEmpty returns the first non-empty string in order.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// canonicalHookEvent maps the wire event name onto the PascalCase form the rest
// of this package gates on (ValidEvents, the SessionEnd/PreCompact branches).
// Claude already sends PascalCase, so those pass through the default arm
// unchanged; Grok sends snake_case ("session_end"), so those are translated.
// Only the three events vp actually handles are mapped — an unhandled event
// keeps its wire spelling and is correctly rejected by the ValidEvents gate.
func canonicalHookEvent(s string) string {
	switch s {
	case "session_end":
		return "SessionEnd"
	case "stop":
		return "Stop"
	case "pre_compact":
		return "PreCompact"
	default:
		return s
	}
}

// resolveHookHost settles host attribution for one hook capture from the two
// signals this path has, and keeps them in separate fields because they answer
// separate questions.
//
// HOST comes from the wire dialect ONLY. The MCP path derives its host from the
// initialize handshake; the hook has no handshake, and the dialect is its nearest
// equivalent — evidence the transport itself carried. A Claude-shaped payload is
// written by Claude Code, a Grok-shaped payload by Grok, and neither client can
// produce the other's spelling.
//
// 🔴 The env var deliberately does NOT decide the host. It used to (2026-08-05 to
// 2026-08-15), and that was wrong for the reason this project had already settled
// one session earlier for HERDR_ENV: environment inheritance is TRANSITIVE, so a
// grok pane, a wrapper script, or any agent launched from inside a Claude Code
// session inherits CLAUDE_CODE_ENTRYPOINT=cli and would have recorded
// host_source: derived — a confidently wrong attribution wearing a provenance
// that says it was measured. The dialect cannot leak that way, which is exactly
// why it is the one allowed to name the host.
//
// ENTRYPOINT still carries the env var, under a name that claims only what was
// measured (see storage.SessionMeta.Entrypoint). It is written on every capture,
// EntrypointUnknown included, so an explicit "we looked and found nothing" stays
// distinguishable from a note whose writer never looked.
//
// No branch invents a value: an indeterminate dialect yields the explicit unknown
// pair, per ADR-006.
func resolveHookHost(dialect, envEntrypoint string) (host, hostSource, entrypoint string) {
	host, hostSource = storage.HostUnknown, storage.HostSourceUnknown
	switch dialect {
	case DialectClaude:
		host, hostSource = storage.HostClaudeCode, storage.HostSourceDerived
	case DialectGrok:
		host, hostSource = storage.HostGrok, storage.HostSourceDerived
	}

	entrypoint = storage.EntrypointUnknown
	if envEntrypoint != "" {
		entrypoint = envEntrypoint
	}
	return host, hostSource, entrypoint
}

// RunOptions carries configuration that is resolved once per vp
// process (vault root, project slug, binary version).
type RunOptions struct {
	VaultRoot   string
	ProjectSlug string
	VPVersion   string
	ClaimDir    string // override for testing; default: ClaimDir(payload.CWD), the project root's .vibe-palace
	// Launch starts the pending-archive ingester as a detached process after a
	// SessionEnd/PreCompact archive is created. cmd/vp passes detachlaunch.Launch;
	// a nil Launch (the library/test default) spawns nothing, so a hook library
	// test never relaunches the test binary.
	Launch detachlaunch.LaunchFunc
	// Now is a test seam for the clock the archive names its day from. Nil in
	// production, which leaves CreateOptions.Now zero so archive.Create keeps its
	// time.Now() default; a test sets it to place two events on different days.
	Now func() time.Time
}

// Result reports what the hook run produced.
type Result struct {
	Event            string `json:"event"`
	SkippedNoProject bool   `json:"skipped_no_project"`
	ArchiveSkipped   bool   `json:"archive_skipped"`
	ArchivePath      string `json:"archive_path,omitempty"`
	SessionNoteID    string `json:"session_note_id,omitempty"`
	// LinkedNotes counts the session notes whose archive: field this run pointed at
	// the transcript. Zero is the steady state once a session is linked (the link is
	// idempotent and rewrites nothing), so this reports work DONE, not health.
	LinkedNotes int `json:"linked_notes,omitempty"`
	// FrictionScored counts wrap notes this run wrote a friction breakdown onto.
	// Zero is the steady state (already scored, or only an auto-capture stub).
	FrictionScored int            `json:"friction_scored,omitempty"`
	ClaimedSkip    bool           `json:"claimed_skip"`
	MemoryHarvest  *memory.Result `json:"memory_harvest,omitempty"`
	Error          string         `json:"error,omitempty"`

	// Failures lists the capture stages this run lost. On the hook path a loss
	// is reported here and in vp.log — never as a non-zero exit. The hook has no
	// agent and no human in the loop, and its only hard-failure primitive is exit
	// code 2, which Claude Code reads as a BLOCKING error: the hook is installed
	// on Stop, which fires once per assistant turn, so a deterministically-failing
	// capture would block the first turn of every session and feed its own error
	// back into the model. A loop. Loudness here is the durable log, not the exit.
	Failures []capture.CaptureFailure `json:"failures,omitempty"`
	// SkippedRemovedSlug is set when the marker names a project whose
	// Projects/<slug>/ departed the vault (project.Departed): the
	// checkout is stale, and the whole run is skipped rather than resurrecting
	// the old tree. Like Failures, its loudness is vp.log (a Warn), not the exit.
	SkippedRemovedSlug bool `json:"skipped_removed_slug,omitempty"`
	// SkippedUninitialised is set when the marker names a project the vault
	// has not initialised (storage.ClassifyProjectDir): every writer below
	// would be refused, and a refused write must not be a hook failure per
	// turn. Like SkippedRemovedSlug, its loudness is vp.log (a Warn).
	SkippedUninitialised bool `json:"skipped_uninitialised,omitempty"`
}

// enrichDrainBudget bounds how many queued enrichment jobs a single SessionEnd
// hook run will drain, so a large backlog (e.g. after an LLM outage) cannot
// stall Claude Code session teardown. Remaining jobs drain on later sessions.
const enrichDrainBudget = 5

// ValidEvents are the Claude Code hook events we handle.
var ValidEvents = map[string]bool{
	"SessionEnd": true,
	"Stop":       true,
	"PreCompact": true,
}

// Run executes the hook pipeline. Ordering (claim-decoupling): validate →
// opt-in gate (.vibe-palace.toml signal) → removed-slug gate → resolve claimDir → archive (ALWAYS,
// non-fatal) → memory harvest (SessionEnd only, non-fatal) → claim-gated session
// capture (auto-summary, transcript read, WriteSession, WriteClaim). Archive and
// harvest run regardless of claim state — both are idempotent housekeeping; only
// the rich session capture is gated by the claim sentinel. The opt-in gate runs
// before everything so a non-project CWD scaffolds nothing and claims nothing.
func Run(ctx context.Context, payload Payload, opts RunOptions) (*Result, error) {
	// 1. Validate required fields.
	if payload.SessionID == "" {
		return nil, fmt.Errorf("session_id is required")
	}
	if payload.CWD == "" {
		return nil, fmt.Errorf("cwd is required")
	}
	if !ValidEvents[payload.HookEventName] {
		return nil, fmt.Errorf("unsupported hook event: %q", payload.HookEventName)
	}

	res := &Result{Event: payload.HookEventName}

	// 2. The capture opt-in gates — marker signal, stale checkout, uninitialised
	// project — now live in GateCapture (gate.go) because the Codex SessionEnd
	// hook needs the same three and they depend on nothing Claude-shaped:
	// (vaultRoot, projectSlug, cwd) is their whole input. The three Warn/Info
	// messages, their attributes and their ORDER moved verbatim; this is an
	// extraction, not a rewrite, and hook_removed_slug_test.go,
	// hook_residue_test.go and hook_uninitialised_gate_test.go pin that by
	// asserting the message text and the redirect attribute unchanged.
	//
	// Each arm still returns (res, nil): a skip is a correct outcome, not a
	// hook failure, and the Result flag is what reports it.
	switch GateCapture(storage.HostClaudeCode, opts.VaultRoot, opts.ProjectSlug, payload.CWD, payload.SessionID) {
	case SkipNoProject:
		res.SkippedNoProject = true
		return res, nil
	case SkipDeparted:
		res.SkippedRemovedSlug = true
		return res, nil
	case SkipUninitialised:
		res.SkippedUninitialised = true
		return res, nil
	}

	// 3. Resolve claim directory.
	claimDir := opts.ClaimDir
	if claimDir == "" {
		claimDir = ClaimDir(payload.CWD)
	}

	// 3b. Opportunistic claim-sentinel sweep: purge claimed-<id> sentinels whose
	// host session is no longer live, so a crashed host does not leave a sentinel
	// that short-circuits a later real capture of a reused id. Best-effort and
	// bounded; sweepClaimsBestEffort swallows every error and panic, so it can
	// never fail the hook. The current session (payload.SessionID) is live by
	// definition, so its own claim is never a sweep target.
	sweepClaimsBestEffort(claimDir, payload.SessionID)

	// 3b2. Opportunistic lock-sidecar sweep (ADR-003 amendment 2026-11-22). Stop
	// fires once per assistant turn, so this is rate-limited by a marker (one
	// os.Stat on the common path) and bounded; sweepLocksBestEffort swallows every
	// error and panic except the test tripwire, so it can never fail the hook.
	sweepLocksBestEffort(opts.VaultRoot)

	// 4. Archive transcript at the "preserve now" events — SessionEnd (the
	// complete transcript) and PreCompact (before compaction discards history) —
	// but NOT on Stop. Stop fires once per assistant turn, and archive's dedup
	// keys on the transcript content hash, which grows every turn; archiving on
	// every Stop would re-hash + re-compress the whole (growing) transcript and
	// leak a manifest .bak per turn. Archive runs BEFORE the claim gate (non-fatal)
	// so a session already claimed by an MCP vp_capture_session still gets its
	// transcript ledger — archive's own dedup keeps that from duplicating.
	//
	// archiveManifestPath carries the manifest OUT of this block so step 7b below can
	// close the note <-> transcript loop against it. It is set even when the archive
	// was DEDUPED (Skipped): CreateResult.ManifestPath names the written OR
	// pre-existing manifest, and a re-run must still be able to link.
	var archiveManifestPath string

	// OWNED SET + HAND-OFF (SessionEnd only: Stop is per-turn and PreCompact is
	// mid-session, neither commits). Armed HERE, before the first capture write
	// and independent of whether the archive succeeds, so a failed archive that
	// is followed by a friction score or a session note still hands those off.
	// owned collects the paths each writer below leaves on disk; the one
	// deferred finish launches the detached `vp drain archives` child that
	// commits exactly them (storage.CommitOwnedCaptureArtifacts). The hook runs
	// no git, takes no vault lock and cannot be killed mid-index. A launch
	// failure is one Warn and the dirt is left for the next tidy.
	var (
		owned      *OwnedSet
		archiveOK  bool
		spawnFirst string
	)
	if payload.HookEventName == "SessionEnd" {
		owned = NewOwnedSet(opts.VaultRoot, opts.ProjectSlug)
		defer func() {
			LaunchCaptureFollowUp(opts.Launch, opts.VaultRoot, opts.ProjectSlug, spawnFirst, archiveOK, owned)
		}()
	}
	if payload.HookEventName == "SessionEnd" || payload.HookEventName == "PreCompact" {
		// LockNonBlocking is NOT optional here. archive.Create serializes its
		// manifest read-modify-write on a bare LOCK_EX with no timeout (ADR-003),
		// and THIS PATH HAS NO TIMEOUT EITHER: cmdHook is registered UNWRAPPED in
		// cmd/vp/commands.go and cmd_hook.go passes context.Background() into
		// Run. A blocking acquire under contention would not degrade the capture,
		// it would hang SessionEnd forever with no error and no log — strictly
		// worse than losing the archive, which this project has already ruled is
		// the trade never to take. Refusing instead lands in the non-fatal warn
		// immediately below, exactly like any other archive failure.
		var archiveNow time.Time
		if opts.Now != nil {
			archiveNow = opts.Now()
		}
		archiveResult, archiveErr := archive.Create(archive.CreateOptions{
			Now:         archiveNow,
			Adapter:     archive.ClaudeCodeAdapterName,
			SessionID:   payload.SessionID,
			SourcePath:  payload.TranscriptPath,
			SourceCWD:   payload.CWD,
			VaultRoot:   opts.VaultRoot,
			ProjectSlug: opts.ProjectSlug,
			VPVersion:   opts.VPVersion,
			LockPosture: archive.LockNonBlocking,
		})
		if archiveErr != nil {
			slog.Warn("hook: archive failed (non-fatal)", "err", archiveErr)
			res.Error = archiveErr.Error()
		} else {
			res.ArchivePath = archiveResult.ArchivePath
			res.ArchiveSkipped = archiveResult.Skipped
			archiveManifestPath = archiveResult.ManifestPath
			owned.AddAbs(archiveResult.ManifestPath)
			owned.AddAbs(archiveResult.ArchivePath)
			owned.AddIfExists(archiveResult.ManifestPath + ".sig")

			// HOOK LAST-STEP INGESTER SPAWN (ADR-014 decision 7; this child's
			// Scope 1). Registered as a DEFER here, inside the archive success
			// branch, so it is the LAST action on EVERY return path after the
			// archive — the claimed-session early return, the WriteSession
			// failure return, and the success return alike — without a spawn
			// call having to be threaded onto each. Deferred functions run LIFO,
			// and this is registered before any later defer, so it runs last. A
			// failed archive registers nothing (this is the success branch), and
			// a Stop run never reaches here (it does not archive). The hook NEVER
			// embeds: it only spawns the detached ingester and returns.
			//
			// --first carries the archive's source_sha256 (set on a freshly
			// written archive AND on a deduped/Skipped one), a HASH never a path,
			// so a ledger this trigger creates leaves its own archive out of the
			// baseline set. A launch failure is a vp.log warning, never an error.
			//
			// SessionEnd registers no defer of its own here: its single finish (armed
			// above, before the archive) launches the same child, with the owned list,
			// after every later write. PreCompact keeps the plain launch.
			if archiveResult.Manifest != nil {
				first := archiveResult.Manifest.SourceSHA256
				if payload.HookEventName == "SessionEnd" {
					archiveOK, spawnFirst = true, first
				} else if opts.Launch != nil {
					defer func() {
						LaunchArchiveIngester(opts.Launch, opts.VaultRoot, opts.ProjectSlug, first, nil, false)
					}()
				}
			}
		}
	}

	// 5. Memory harvest — SessionEnd only, and only when a transcript path is
	// known (the native memory dir is resolved from it). Runs before the claim
	// gate so it happens once at SessionEnd regardless of claim state; it is
	// idempotent housekeeping (a drained native dir is simply missing/empty next
	// time). Stop and PreCompact never harvest. Failures are non-fatal.
	if payload.HookEventName == "SessionEnd" {
		if payload.TranscriptPath == "" {
			slog.Debug("hook: skipping memory harvest (no transcript path to locate native dir)")
		} else {
			nativeDir := memory.NativeDirFromTranscript(payload.TranscriptPath)
			hr, herr := memory.Harvest(memory.Options{
				VaultRoot: opts.VaultRoot,
				Project:   opts.ProjectSlug,
				NativeDir: nativeDir,
				DryRun:    false,
				Push:      true,
			})
			if herr != nil {
				slog.Warn("hook: memory harvest failed (non-fatal)", "err", herr)
			} else {
				res.MemoryHarvest = hr
			}
		}
	}

	// 6. Open the vault and resolve the LLM enricher from project config (both
	// non-fatal). Built before the claim gate so the SessionEnd drain below runs
	// even for sessions already captured (claimed) via vp_capture_session, and
	// reused for this run's capture.
	vault := storage.NewVault(opts.VaultRoot)
	var enricher *enrichment.Enricher
	if cfg, cfgErr := vault.LoadConfig(opts.ProjectSlug); cfgErr != nil {
		slog.Debug("hook: load config for enrichment failed (non-fatal)", "err", cfgErr)
	} else {
		e, eerr := capture.NewEnricherFromConfig(cfg.Enrichment, opts.VaultRoot)
		if eerr != nil {
			slog.Warn("hook: enrichment disabled", "err", eerr)
		}
		enricher = e
	}

	// 7. Drain previously-queued enrichment jobs at SessionEnd, BEFORE this run's
	// capture and BEFORE the claim gate. Draining before capture means a job
	// enqueued by THIS run's own inline miss waits for the next session rather
	// than being retried immediately against the just-failed endpoint; running
	// before the claim gate means MCP-captured (claimed) sessions still drain the
	// backlog. Bounded so a large backlog cannot stall session teardown. A nil
	// enricher (enrichment disabled) makes this a no-op.
	if payload.HookEventName == "SessionEnd" {
		if n, derr := capture.DrainEnrichmentQueue(ctx, vault, payload.CWD, enricher, enrichDrainBudget); derr != nil {
			slog.Warn("hook: enrichment drain failed (non-fatal)", "err", derr)
		} else if n > 0 {
			slog.Info("hook: drained enrichment queue", "count", n)
		}
	}

	// 7b. CLOSE THE NOTE <-> TRANSCRIPT LOOP. This runs BEFORE the claim gate on
	// purpose: the gate is the entire reason the link was never closed.
	//
	// Capture can only link a note to an archive that already exists, and it almost
	// never does at capture time — the auto-capture note is written at the first
	// Stop (~90 s in) and the agent's wrap note lands mid-session, while the archive
	// is not created until SessionEnd. The claim written by that first Stop then
	// short-circuits capture forever, so the archive that finally appeared here was
	// linked to nothing. Measured: 105 of 417 manifests vault-wide stranded, and
	// every agent-written note divorced from its transcript (implementation 0/61).
	//
	// Linking from the ARCHIVE side, after archive.Create, is the "future hook run
	// can call LinkSessionNote" recovery path that capture/session.go's comment has
	// promised since the day it was written and that NOTHING ever built.
	//
	// Non-fatal in every branch: a failure to link must never cost the session its
	// note or its transcript — both are already durable by this point — but it is
	// never silent either.
	if archiveManifestPath != "" {
		archiveRel := archive.VaultRelPath(opts.VaultRoot, archiveManifestPath)
		// TryLinkArchiveToSessions, not LinkArchiveToSessions: this hook has no
		// timeout and no cancellation, and the sessions-directory lock is
		// blocking with no timeout of its own. Several subordinate panes'
		// SessionEnd hooks landing on the SAME project within the same
		// fraction of a second (a Chair-orchestrated batch finishing
		// together) would otherwise queue on that one lock, and a hook still
		// waiting when Claude Code's own hook timeout fires is killed
		// silently — worse than the logged, non-fatal miss below. A session
		// missed here is not lost: it stays an ordinary, recoverable stranded
		// entry, closeable later via `vp archive backfill` / `vp archive
		// link` (ADR-007).
		link, linkErr := vault.TryLinkArchiveToSessions(opts.ProjectSlug, payload.SessionID, archiveRel)
		// link.Updated names every note rewritten, ALSO when a later note failed:
		// those rewrites are on disk and are this run's writes, so they are owned
		// (and counted) whatever the error. Nothing else of a failed link is used.
		for _, ref := range link.Updated {
			owned.AddRel(ref.NotePath)
		}
		res.LinkedNotes = len(link.Updated)
		switch {
		case linkErr != nil:
			slog.Warn("hook: could not link session notes to transcript (non-fatal, recoverable via vp archive backfill)",
				"err", linkErr, "archive_session_id", payload.SessionID, "archive", archiveRel,
				"updated", len(link.Updated))
		case !link.Found:
			// No note carries this session id. Expected and fine: a session captured
			// before ArchiveSessionID was recorded, or one whose only capture is still
			// to come at step 9 below (which links inline, as it always has). Not a
			// warning — there is nothing wrong and nothing an operator would do.
			slog.Debug("hook: no session note to link yet", "archive_session_id", payload.SessionID)
		default:
			// Back-link (transcript -> note). Points at whatever
			// TryLinkArchiveToSessions chose as canonical — the note a human
			// would want to land on, which is the real note whenever one
			// exists and the auto-capture stub when it is the only note of
			// the session.
			//
			// 🔴 THE CHOICE IS MADE THERE, NOT HERE, and this comment used to
			// imply otherwise: it read "never the auto-capture stub when a
			// real one exists" beside code that tests nothing, while
			// internal/capture's Codex receipt tested a CanonicalIsStub field
			// and withheld the link outright. A rule implemented at one of two
			// call sites and merely described at the other is how every Codex
			// session came to strand its own transcript. The field is now
			// deleted and NEITHER site tests it; storage.preferCanonical is the
			// one place that ranks a stub against a real note. See task
			// codex-back-link-withheld-by-a-guard-only-one-call-site-applies.
			// TryLinkSessionNote, not LinkSessionNote: same non-negotiable reason
			// as the archive.Create call above. The blocking form is a
			// timeout-free LOCK_EX and this path has no timeout, so contention
			// there would wedge SessionEnd instead of costing it a back-link.
			// A refusal (archive.ErrManifestLocked) lands in the non-fatal warn
			// immediately below, which is where every other link failure already
			// goes.
			if err := archive.TryLinkSessionNote(opts.VaultRoot, archiveManifestPath, link.Canonical.NotePath); err != nil {
				slog.Warn("hook: archive manifest back-link failed; transcript is reachable from the note but not the reverse (non-fatal)",
					"err", err, "manifest", archiveManifestPath, "note_path", link.Canonical.NotePath)
			}
			slog.Info("hook: linked session notes to transcript",
				"updated", len(link.Updated), "canonical", link.Canonical.NotePath, "archive", archiveRel)
		}
	}

	// 7c. SCORE WRAP NOTES FROM THE COMPLETE TRANSCRIPT. Stop writes the
	// auto-capture stub with TagAutoCapture, which WriteSession refuses to score
	// (early-Stop JSONL is bootstrap keywords, not interaction). The wrap note
	// is often captured over MCP with no transcript at all, so it is born
	// never-scored. SessionEnd / PreCompact is the first moment the complete
	// transcript exists AND the claim gate is about to skip recapture — if
	// scoring does not happen here, friction_score stays absent forever.
	//
	// Runs BEFORE the claim gate so an MCP-captured (claimed) session still
	// gets scored. Non-fatal: a scoring miss must not cost the note or the
	// archive. Idempotent: notes that already carry a breakdown are left
	// untouched. Auto-capture stubs are skipped. NEVER WAITS on a lock held by
	// another writer (TryScoreUnscoredNotes): a hook Claude kills at its timeout
	// never hands off its capture artifacts.
	if payload.HookEventName == "SessionEnd" || payload.HookEventName == "PreCompact" {
		if payload.TranscriptPath == "" {
			slog.Debug("hook: skipping friction backfill (no transcript path)")
		} else if data, rerr := os.ReadFile(payload.TranscriptPath); rerr != nil {
			slog.Warn("hook: could not read transcript for friction backfill (non-fatal)", "err", rerr)
		} else if scored, serr := capture.ScoreUnscoredNotesFromTranscript(vault, opts.ProjectSlug, payload.SessionID, string(data)); serr != nil {
			// The ONE Warn for this step (storage logs per-note skips at Debug).
			// A partial run may already have rewritten notes: whatever paths it
			// returned alongside the error are this run's write, so they are owned
			// and counted. Best-effort: a note skipped here (note lock held, or a
			// rewrite that would normalize prose) or a missed directory lock is
			// retried only if another SessionEnd/PreCompact event occurs.
			slog.Warn("hook: friction rescoring skipped or partial (non-fatal)", "scored", len(scored), "err", serr)
			for _, rel := range scored {
				owned.AddRel(rel)
			}
			res.FrictionScored = len(scored)
		} else if len(scored) > 0 {
			for _, rel := range scored {
				owned.AddRel(rel)
			}
			res.FrictionScored = len(scored)
			slog.Info("hook: scored friction from complete transcript", "updated", len(scored))
		}
	}

	// 8. Check claim sentinel (idempotency). The claim gates ONLY the rich
	// session capture below — archive, harvest, and drain above already ran.
	if IsClaimed(claimDir, payload.SessionID) {
		res.ClaimedSkip = true
		return res, nil
	}

	// 7. Honest crash-net placeholder (AutoSummary no longer reads git log).
	summary := AutoSummary(payload.CWD)

	// 8. Read transcript for model extraction and for WriteSession (best-effort).
	// Friction is NOT scored on this path: TagAutoCapture makes WriteSession
	// leave FrictionScore unset. Never fail capture on a missing transcript.
	transcript := ""
	model := ""
	if payload.TranscriptPath != "" {
		if data, err := os.ReadFile(payload.TranscriptPath); err == nil {
			transcript = string(data)
		} else {
			slog.Warn("hook: could not read transcript", "err", err)
		}
		if _, m, err := archive.InspectClaudeJSONL(payload.TranscriptPath); err == nil {
			model = m
		} else {
			slog.Warn("hook: could not extract model from transcript", "err", err)
		}
	}

	// 9. Capture the session, reusing the vault + enricher built above.
	host, hostSource, entrypoint := resolveHookHost(payload.Dialect, os.Getenv("CLAUDE_CODE_ENTRYPOINT"))
	sessionResult, err := capture.WriteSession(ctx, vault, capture.SessionParams{
		Project:          opts.ProjectSlug,
		Summary:          summary,
		Tag:              storage.TagAutoCapture,
		Model:            model,
		Transcript:       transcript,
		ArchiveSessionID: payload.SessionID,
		CWD:              payload.CWD,
		Enricher:         enricher,
		Host:             host,
		HostSource:       hostSource,
		Entrypoint:       entrypoint,
		// The hook PUSHES its key: the harness session ID it was handed. The hook
		// captures a given session at most once, so this makes a re-run idempotent
		// on its own terms rather than depending on the claim sentinel — which is a
		// host-local file, and therefore gone the moment .vibe-palace/ is cleaned.
		// Belt and braces: the claim still short-circuits before we get here.
		SessionKey: payload.SessionID,
	})
	if err != nil {
		// The note did not land — capture's one fatal error. This is the total
		// loss, and it is precisely the failure that used to leave NO trace
		// anywhere: it was surfaced by returning an error that cmd_hook printed
		// with a bare fmt.Fprintf to stderr and turned into exit 2. It never
		// touched slog, so it never reached vp.log, while the failures that did
		// not matter (archive, harvest, drain) were all durably logged. Report it
		// where someone can actually see it, and do NOT fail the hook.
		slog.Error("hook: session capture failed; no note was written",
			"err", err, "project", opts.ProjectSlug, "event", payload.HookEventName)
		res.Error = fmt.Sprintf("capture session: %v", err)
		return res, nil
	}

	owned.AddRel(sessionResult.NotePath)
	res.SessionNoteID = sessionResult.SessionID
	res.Failures = sessionResult.Failures

	// Write the claim sentinel on the SUCCESS path, even when a peripheral stage
	// was lost. The claim asserts "this session has a note", which is still true
	// when the archive back-link or the friction score went missing. Gating it on
	// a clean run would mean every subsequent hook event re-captures the same
	// session — a duplicate note per turn, forever, over a missing link.
	if err := WriteClaim(claimDir, payload.SessionID, sessionResult.SessionID); err != nil {
		slog.Warn("hook: could not write claim sentinel", "err", err)
		res.Failures = append(res.Failures, capture.CaptureFailure{
			Stage: capture.StageClaimSentinel,
			Err:   err.Error(),
		})
	}

	return res, nil
}
