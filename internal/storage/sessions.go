// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/atomicfile"
	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
	"gopkg.in/yaml.v3"
)

// FrictionBreakdown holds the four capped friction sub-scores that sum to the
// composite FrictionScore. It is stored as a pointer on SessionMeta with
// presence semantics: a nil pointer means friction was never broken down (old
// sessions), while a non-nil pointer with all-zero fields means a real,
// measured frictionless session. Each field is the already-capped sub-score
// (each 0-25), matching the composite computation. Total() reproduces the
// composite (sum, capped at 100).
type FrictionBreakdown struct {
	Corrections  int `yaml:"corrections"`
	Retries      int `yaml:"retries"`
	ErrorDensity int `yaml:"error_density"`
	Rework       int `yaml:"rework"`
}

// Total returns the composite friction score: the sum of the four sub-scores,
// capped at 100. It is the authoritative reconstruction of FrictionScore.
func (b FrictionBreakdown) Total() int {
	return min(b.Corrections+b.Retries+b.ErrorDensity+b.Rework, 100)
}

// SessionMeta is the lightweight metadata parsed from YAML frontmatter.
type SessionMeta struct {
	ID      string `yaml:"session_id"`
	Project string `yaml:"project"`
	Date    string `yaml:"date"`

	// SessionKey is the capture-attempt idempotency key, and SessionKeySource
	// records where it came from ("caller" | "minted"). A capture that resolves
	// an existing note by this key UPDATES it in place instead of minting a new
	// one, so a retry of a failed capture cannot leave a duplicate behind.
	//
	// The key identifies the CAPTURE ATTEMPT, not the session: an agent captures
	// once per WORK UNIT and a session holds several, so keying on the session
	// would make each work-unit capture overwrite the last. The server mints a key
	// when the caller supplies none and hands it back, so a retry can push it
	// again — identity is pushed, never derived.
	//
	// These sit high in the struct ON PURPOSE. yaml.Marshal emits fields in
	// declaration order, so keeping them above the free-text Title/Summary keeps
	// them inside the first few hundred bytes of every note — which is what lets
	// the key scan read a bounded HEAD of each file instead of the whole thing.
	SessionKey       string `yaml:"session_key,omitempty"`
	SessionKeySource string `yaml:"session_key_source,omitempty"`

	// ArchiveSessionID is the HOST session identifier this note was captured from
	// — the harness/transcript session, NOT the capture-attempt key above. It is
	// what makes a note findable from the transcript side, and it is recorded
	// UNCONDITIONALLY: at capture time the archive usually does not exist yet
	// (the hook only archives at SessionEnd/PreCompact), so the note that cannot
	// be linked NOW is precisely the one that must still be findable LATER.
	//
	// Its absence was the whole of capture-note-archive-link-never-closes. Capture
	// had ALWAYS received this value (SessionParams.ArchiveSessionID) and used it
	// to resolve the archive — then discarded it. So a note whose archive did not
	// exist yet kept no record of which session produced it, and nothing could ever
	// close the loop: 105 of 417 manifests vault-wide were stranded, and every
	// agent-written note (implementation 0/61) was divorced from its transcript.
	//
	// It is NOT SessionKey and must never be conflated with it. SessionKey keys the
	// capture ATTEMPT and drives UpsertSessionByKey's resolve-or-mint: reusing the
	// host session ID as the key would make the agent's wrap capture resolve the
	// hook's auto-capture note and REWRITE IT IN PLACE, silently collapsing two
	// notes into one. One session legitimately has several notes; that is why this
	// is a separate field and why the lookup below returns a SLICE.
	//
	// Declared high in the struct for the same reason as SessionKey: yaml.Marshal
	// emits in declaration order, so this stays inside the bounded head window the
	// scan below reads.
	ArchiveSessionID string `yaml:"archive_session_id,omitempty"`

	// ArchiveSessionIDSource records the provenance of ArchiveSessionID:
	// "derived" when the MCP server resolved it from the host's live session
	// map (internal/hostsession), empty when the hook pushed the id it was
	// handed (the hook IS the authority) or when no id was recorded. Lets the
	// vault audit — and a human reading the note — tell a derived link from a
	// pushed one.
	ArchiveSessionIDSource string `yaml:"archive_session_id_source,omitempty"`

	// Host is the MCP host application this session was captured from
	// ("claude-code", "Zed", ...), and HostSource records how it was
	// established — the HostSource* constants below. The MCP capture path
	// always writes BOTH: derived from the initialize handshake's clientInfo
	// when the transport confirmed it, a caller-declared identity only as a
	// fallback, and an explicit "unknown" when neither exists. Per ADR-006
	// absence is not a value: recording "unknown" is honest, while a silent
	// default is a fabricated value indistinguishable from a measured one —
	// which is exactly how every session was once implicitly attributed to
	// Claude Code. The hook path writes both as well, deriving Host from the
	// WIRE DIALECT of the hook payload it was handed — a signal that arrives on
	// the wire and therefore cannot leak across a process boundary — and
	// recording the explicit "unknown" when the dialect is indeterminate.
	// Codex SessionEnd records the host from that explicit lifecycle event.
	//
	// ONE VOCABULARY: Host names a host APPLICATION, and both writers close onto
	// the declared set below — HostClaudeCode, HostGrok, HostZed, HostCodex, HostXAI, or
	// HostUnknown. Claude/Grok hooks reach the first two from their payload
	// dialect; Codex SessionEnd reaches HostCodex from explicit event provenance.
	// The MCP path normalizes the vendor-chosen clientInfo.name onto
	// the set and fails closed to HostUnknown. It must never carry an answer to a
	// different question — not the model, and not "how was the host invoked",
	// which is what Entrypoint below is for.
	//
	// 🔴 NOTES WRITTEN BEFORE THE MCP PATH CLOSED ITS VOCABULARY carry raw
	// clientInfo.name values that are NOT in the set ("grok-shell-vibe-palace",
	// "capture-oneshot", "cli"). They are deliberately not backfilled — an
	// attribution that was never captured cannot be invented — so a reader
	// grouping by this field must expect values outside the set from older notes.
	//
	// 🔴 ABSENCE CARRIES NO SINGLE MEANING, so never read one into it. A note
	// with NO host key predates the field, OR came from a writer that makes no
	// host claim, OR was written by a build older than the hook-path change —
	// and all three are live in the vault today. Only a POSITIVE value is a
	// claim; "unknown" and absent are not evidence about which host ran.
	//
	// Host names the HOST, never the model. clientInfo carries no model field
	// (mcp.Implementation is name/version/title/...), so writing this value
	// into Model would feed model-identity consumers a host name — worse than
	// omission, and silent. Model stays caller-declared.
	Host       string `yaml:"host,omitempty"`
	HostSource string `yaml:"host_source,omitempty"`

	// Entrypoint records what CLAUDE_CODE_ENTRYPOINT held in the environment of
	// the process that wrote this note. That is ALL it claims, and the field is
	// named for what was measured rather than for what a reader might wish it
	// meant, because the variable is not a host identity:
	//
	//   - Claude Code sets it to describe HOW IT WAS INVOKED ("cli", "vscode",
	//     "sdk-*"). The value set is Anthropic's to change, not vp's to depend on.
	//   - Environment inheritance is TRANSITIVE. Everything launched from inside
	//     a Claude Code session inherits it — a wrapper script, a tmux pane, a
	//     different agent entirely — so a non-empty value proves only that Claude
	//     Code appears SOMEWHERE in this process's ancestry.
	//
	// Read together with Host it does carry real signal, and it is the only
	// signal the hook has for the question host-parity actually asks. Host says
	// which application; Entrypoint says whether that application was invoked as
	// a CLI. "claude-code" + "cli" is a Claude Code terminal session;
	// "claude-code" + "unknown" is Claude Code reached some other way — the Zed
	// ACP pane does not inherit the variable (measured 2026-08-05).
	//
	// The hook writes it on every capture, "unknown" included, so a positive
	// "unknown" stays distinguishable from an absent key. The MCP path never
	// writes it: that path has no such measurement to report, and absence there
	// means "this writer made no entrypoint claim".
	Entrypoint string `yaml:"entrypoint,omitempty"`

	// DELETED at 202: branch, domain, duration_minutes, messages, tokens_in,
	// tokens_out, tool_uses — and needs_indexing, below.
	//
	// All eight were yaml-tagged, omitempty, and NOTHING EVER ASSIGNED THEM. They
	// were the same defect as note_path, sitting in the same struct, and they
	// survived the note_path fix because that fix chased one field instead of asking
	// what else shared its shape.
	//
	// internal/sourceaudit found them mechanically, and the live vault confirmed the
	// verdict before a line was deleted: **0 of 273 session notes carry any of these
	// keys** — never written, not once, in the whole life of the project. Nothing
	// reads them either (the apparent readers are bare-name collisions on other
	// structs). So removing them is a provable no-op on disk, not a migration.
	//
	// Delete, don't "wire up": a field nobody produces and nobody consumes is not a
	// feature waiting to happen, it is a claim the struct was making and never
	// honoring. If session telemetry is wanted later, add it WITH a writer and a
	// reader in the same commit.
	Iteration     int                `yaml:"iteration"`
	Title         string             `yaml:"title,omitempty"`
	Summary       string             `yaml:"summary,omitempty"`
	Tag           string             `yaml:"tag,omitempty"`
	Model         string             `yaml:"model,omitempty"`
	FrictionScore int                `yaml:"friction_score,omitempty"`
	Breakdown     *FrictionBreakdown `yaml:"friction_breakdown,omitempty"`
	Decisions     []string           `yaml:"decisions,omitempty"`
	FilesChanged  []string           `yaml:"files_changed,omitempty"`
	OpenThreads   []string           `yaml:"open_threads,omitempty"`
	NotePath      string             `yaml:"note_path,omitempty"`
	// Archive is the vault-relative path to the transcript manifest
	// associated with this session, if one was archived. Written by
	// vp_capture_session when session_id + adapter resolve to an
	// existing archive. See doc/adr/001-transcript-archive.md.
	Archive string `yaml:"archive,omitempty"`
	// EnrichedBy and EnrichedAt mark a session whose summary/decisions/threads
	// were synthesized by an LLM enrichment pass (set by the enrichment pass or
	// the Step-7 drain). EnrichedBy is the enriching model; EnrichedAt is an
	// RFC3339 timestamp. Both are omitted for plain heuristic captures.
	EnrichedBy string `yaml:"enriched_by,omitempty"`
	EnrichedAt string `yaml:"enriched_at,omitempty"`

	// SearchSummary is an LLM-generated, search-oriented summary of this
	// session note — denser and more keyword-forward than the human-facing
	// Summary field above, tuned for embedding-similarity retrieval rather
	// than reading comfort. Summary is genuinely different in kind: it is
	// what buildSessionBody (internal/capture/session.go) renders directly
	// into the note's human-visible body, so overloading it here would
	// silently change what a human sees when they open the note. Populated
	// by internal/notesummary's SessionNoteSummarizer via the background
	// summarization queue (internal/summarize.KindSessionNote), never by the
	// human-facing enrichment pass.
	SearchSummary string `yaml:"search_summary,omitempty"`
	// SearchSummaryAt is the RFC3339 timestamp SearchSummary was generated
	// at.
	SearchSummaryAt string `yaml:"search_summary_at,omitempty"`
	// SearchSummaryModel is the model that generated SearchSummary — lets a
	// future selective re-summarization pass tell "written by an old/weak
	// model, worth redoing" from "already current", mirroring
	// IterationSummary.Model's exact same purpose for the iterations corpus
	// (internal/storage/iteration_summary.go). No separate staleness check
	// is needed here beyond that future comparison: summarize.
	// EnqueueSessionSummary already fires at most once per genuinely-new
	// note-content write (see internal/capture/session.go's "Enqueue-always"
	// block), so this Model/At pair is enough to support that later
	// selective-resummarization decision without this task needing to build
	// one now. Unlike IterationSummary there is no MatchIndex equivalent
	// here: a session note is one file per record, not a shared
	// append-only log with possible duplicate identities.
	SearchSummaryModel string `yaml:"search_summary_model,omitempty"`
}

// sessionKeyScanBytes bounds how much of a note the key scan reads. Frontmatter
// sits at the top of the file and session_key is declared high in SessionMeta, so
// the key is always well inside this window. The bound is the whole point: notes
// are ~20 KB of narrative each and grow forever, so a whole-file scan of the
// directory would cost megabytes of I/O on EVERY capture, inside an exclusive
// lock every other writer queues behind. A head read makes it cents.
const sessionKeyScanBytes = 4096

// frontmatterFieldFromHead returns the value of a top-level frontmatter field,
// reading only the first sessionKeyScanBytes of the file. It returns "" for a
// note that does not carry the field (every note written before the field
// existed), for an unreadable file, and for anything that is not frontmatter — a
// miss is never an error, because a caller's fallback is simply to mint a new
// note, or to skip a note it cannot associate.
//
// It deliberately does NOT yaml.Unmarshal: the head is a TRUNCATED document, so a
// real parse would fail on exactly the large notes we are trying not to read.
//
// ONE definition, parameterized by field name — session_key and archive_session_id
// are read by the same scanner on purpose. A second hand-rolled copy of "parse the
// frontmatter head" is how two readers of one file format drift apart (see mdfence,
// whose naive fence check had been copied three times before one definition
// replaced them).
//
// field is matched as a top-level key only: the "name:" prefix must start the line,
// so a nested or body line of the same name cannot match.
func frontmatterFieldFromHead(path, field string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	buf := make([]byte, sessionKeyScanBytes)
	n, err := f.Read(buf)
	if n == 0 || (err != nil && err != io.EOF) {
		return ""
	}
	head := string(buf[:n])
	if !strings.HasPrefix(head, "---\n") {
		return ""
	}
	front := head[4:]
	// Stop at the closing delimiter when it is inside the window, so a key-shaped
	// line in the BODY can never be mistaken for frontmatter.
	if end := strings.Index(front, "\n---\n"); end >= 0 {
		front = front[:end]
	}
	return frontmatterField(front, field)
}

// frontmatterField extracts one TOP-LEVEL scalar from the text BETWEEN a
// frontmatter block's delimiters. It is the shared half of the two readers in
// this package, and it is deliberately the KEY-MATCHING half.
//
// The delimiter policy is NOT shared, because the two callers legitimately
// differ: frontmatterFieldFromHead reads a bounded window off disk and tolerates
// a block whose closing delimiter falls outside it, while frontmatterValue has
// the whole file and refuses an unterminated block outright. Deciding what
// counts as a KEY is the part that must not be answered twice — a second copy of
// that is how two readers of one file format drift apart (see mdfence, whose
// naive fence check had been copied three times before one definition replaced
// them).
//
// TOP-LEVEL ONLY, and that is the guarantee, not an accident: the match is
// CutPrefix on the raw line, so "  priority: critical" nested under a "meta:"
// key does not match and neither does a body line indented under anything else.
// A TrimSpace here would silently drop that guarantee. The key match is
// case-SENSITIVE for the same reason every other key match in this package is.
func frontmatterField(front, field string) string {
	for line := range strings.SplitSeq(front, "\n") {
		rest, ok := strings.CutPrefix(line, field+":")
		if !ok {
			continue
		}
		return strings.Trim(strings.TrimSpace(rest), `"'`)
	}
	return ""
}

// sessionKeyFromHead returns the session_key recorded in a note's frontmatter.
func sessionKeyFromHead(path string) string {
	return frontmatterFieldFromHead(path, "session_key")
}

// parseSessionStem splits a session filename stem back into the coordinates that
// resolve it: "YYYY-MM-DD-<fp>-NN" (host-scoped) or "YYYY-MM-DD-NN" (legacy).
func parseSessionStem(stem string) (date, fp string, iteration int, ok bool) {
	parts := strings.Split(stem, "-")
	if len(parts) < 4 {
		return "", "", 0, false
	}
	date = strings.Join(parts[:3], "-")
	if !datePattern.MatchString(date) {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(parts[len(parts)-1])
	if err != nil || n < 1 {
		return "", "", 0, false
	}
	if len(parts) >= 5 {
		fp = parts[3]
	}
	return date, fp, n, true
}

// findSessionByKey scans a project's session notes for one carrying sessionKey.
// Callers MUST hold the sessions-directory lock: this is a read that a concurrent
// capture could invalidate, and its whole purpose is to decide whether to mint.
func (v *Vault) findSessionByKey(project, sessionKey string) (SessionRef, bool, error) {
	dir, err := v.SessionDir(project)
	if err != nil {
		return SessionRef{}, false, err
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return SessionRef{}, false, fmt.Errorf("glob sessions: %w", err)
	}
	for _, m := range matches {
		if sessionKeyFromHead(m) != sessionKey {
			continue
		}
		stem := strings.TrimSuffix(filepath.Base(m), ".md")
		date, fp, iteration, ok := parseSessionStem(stem)
		if !ok {
			continue
		}
		rel, relErr := v.SessionRelPath(project, date, fp, iteration)
		if relErr != nil {
			continue
		}
		return SessionRef{
			ID:          stem,
			NotePath:    rel,
			Date:        date,
			Fingerprint: fp,
			Iteration:   iteration,
		}, true, nil
	}
	return SessionRef{}, false, nil
}

// MergeSessionFunc reconciles a capture against the note it is updating. It
// receives the note as it exists on disk and the metadata the new capture wants
// to write, and returns the metadata and body to persist.
type MergeSessionFunc func(old SessionMeta, oldBody string, next SessionMeta) (SessionMeta, string)

// UpsertSessionByKey is the ONE critical section of a capture: it resolves
// sessionKey, and then either rewrites the note that key already names or mints a
// brand new one — under a single lock, so the two cannot race.
//
// The lock closes a hole that PREDATES idempotency. NextIteration globs the
// directory and takes max(NN)+1, and it did so OUTSIDE any lock: the lock was
// taken later, on the already-decided path. So two concurrent captures on one
// host+date both computed the same N+1, both locked the same note path, and the
// second CLOBBERED the first — today, with no keys involved. Resolving a key in
// front of an unlocked mint would have inherited that race; holding one lock over
// resolve + mint + write removes it instead.
//
// LOCK ORDER — DIRECTORY BEFORE FILE, NEVER THE REVERSE. This takes the lock on
// the sessions DIRECTORY, and the writers it calls (WriteSessionRef,
// RewriteSession) take the lock on the NOTE PATH. vaultlock keys on a sha256 of
// the canonical path, so those are different lock files and the nesting is safe —
// but vaultlock.Acquire is a blocking LOCK_EX with no LOCK_NB and no timeout, so
// a caller that ever inverts this order gets a PERMANENT HANG, not an error.
//
// Returns the note's identity and whether an existing note was updated (true) or
// a new one minted (false). An empty sessionKey always mints.
func (v *Vault) UpsertSessionByKey(project, sessionKey string, meta SessionMeta, body string, merge MergeSessionFunc) (SessionRef, bool, error) {
	dir, err := v.SessionDir(project)
	if err != nil {
		return SessionRef{}, false, err
	}
	if err := v.EnsureVaultDir(dir); err != nil {
		return SessionRef{}, false, fmt.Errorf("ensure sessions dir: %w", err)
	}

	release, err := vaultlock.Acquire(v.Root, dir)
	if err != nil {
		return SessionRef{}, false, fmt.Errorf("storage: lock sessions dir: %w", err)
	}
	defer func() { _ = release() }()

	if sessionKey != "" {
		ref, found, ferr := v.findSessionByKey(project, sessionKey)
		if ferr != nil {
			return SessionRef{}, false, ferr
		}
		if found {
			// READ-MERGE-REWRITE, never rewrite-blind. RewriteSession marshals
			// EXACTLY what it is handed and every field is omitempty, so handing it
			// the new capture's meta alone would silently delete everything the note
			// already carried that this capture did not recompute: archive:,
			// friction_breakdown (whose nil is load-bearing — it means "never
			// scored"), and the LLM-synthesized enriched_by/enriched_at narrative the
			// async drain may have written since. This is the same read-then-apply
			// shape the enrichment drain already uses; it is preservation, not
			// convenience.
			oldMeta, oldBody, rerr := v.ReadSession(project, ref.Date, ref.Fingerprint, ref.Iteration)
			if rerr != nil {
				return SessionRef{}, false, fmt.Errorf("read session for update: %w", rerr)
			}
			finalMeta, finalBody := merge(oldMeta, oldBody, meta)
			// Source the coordinates from the note we ACTUALLY READ. RewriteSession
			// never checks that its target exists, so a wrong iteration here would
			// overwrite a DIFFERENT note and stamp it with that note's ID — producing
			// a perfectly well-formed, self-consistent, wrong file.
			normalized, err := v.RewriteSession(project, ref.Date, ref.Fingerprint, ref.Iteration, finalMeta, finalBody)
			if err != nil {
				return SessionRef{}, false, err
			}
			ref.Normalized = normalized
			return ref, true, nil
		}
	}

	ref, err := v.WriteSessionRef(project, meta, body)
	return ref, false, err
}

// TryUpsertSessionByKey is the single-attempt, non-blocking counterpart used by
// short-lived host hooks. It takes the sessions-directory lock once, then the
// target note lock once; the note bytes are written directly while that lock is
// held, never through RewriteSession/lockedWrite (which would acquire it again).
func (v *Vault) TryUpsertSessionByKey(project, sessionKey string, meta SessionMeta, body string, merge MergeSessionFunc) (SessionRef, bool, error) {
	dir, err := v.SessionDir(project)
	if err != nil {
		return SessionRef{}, false, err
	}
	if err := v.EnsureVaultDir(dir); err != nil {
		return SessionRef{}, false, fmt.Errorf("ensure sessions dir: %w", err)
	}
	release, ok, err := vaultlock.TryAcquire(v.Root, dir)
	if err != nil {
		return SessionRef{}, false, fmt.Errorf("storage: lock sessions dir: %w", err)
	}
	if !ok {
		return SessionRef{}, false, fmt.Errorf("%w: %s", ErrSessionsDirLocked, dir)
	}
	defer func() { _ = release() }()

	var ref SessionRef
	updated := false
	if sessionKey != "" {
		foundRef, found, ferr := v.findSessionByKey(project, sessionKey)
		if ferr != nil {
			return SessionRef{}, false, ferr
		}
		if found {
			if merge == nil {
				return SessionRef{}, false, fmt.Errorf("merge function is required when updating a session key")
			}
			oldMeta, oldBody, rerr := v.ReadSession(project, foundRef.Date, foundRef.Fingerprint, foundRef.Iteration)
			if rerr != nil {
				return SessionRef{}, false, fmt.Errorf("read session for update: %w", rerr)
			}
			meta, body = merge(oldMeta, oldBody, meta)
			ref, err = v.tryWriteSessionAt(project, foundRef.Date, foundRef.Fingerprint, foundRef.Iteration, meta, body)
			if err != nil {
				return SessionRef{}, false, err
			}
			return ref, true, nil
		}
	}

	if !datePattern.MatchString(meta.Date) {
		return SessionRef{}, false, fmt.Errorf("date %q must be in YYYY-MM-DD format", meta.Date)
	}
	fp := surface.WriterFingerprint(v.Root)
	iteration, err := v.NextIteration(project, meta.Date, fp)
	if err != nil {
		return SessionRef{}, false, err
	}
	ref, err = v.tryWriteSessionAt(project, meta.Date, fp, iteration, meta, body)
	return ref, updated, err
}

// tryWriteSessionAt writes to a path while holding exactly one non-blocking
// note-path lock. The caller already holds the sessions-directory lock.
//
// It OWNS the prose it is given: normalization repairs it and the repair is
// reported in SessionRef.Normalized, never refused. A single-field rewrite of a
// note already at rest must not use it; see tryWriteSingleFieldSession.
func (v *Vault) tryWriteSessionAt(project, date, fp string, iteration int, meta SessionMeta, body string) (SessionRef, error) {
	m, err := v.marshalSessionAt(project, date, fp, iteration, meta, body)
	if err != nil {
		return SessionRef{}, err
	}
	if err := tryLockedWriteNote(v, m.path, m.data); err != nil {
		return SessionRef{}, err
	}
	return m.ref(date, fp, iteration), nil
}

// tryWriteSingleFieldSession is the single-field writers' non-blocking write: it
// changes only the fields its caller owns on a note it just read, so it must not
// also rewrite prose it does not own (session_yaml_safety.go,
// errRewriteWouldNormalize). It marshals first and refuses on normalization
// BEFORE the note lock and the write, so a refused note is left byte-for-byte
// unchanged and the caller never reports it as rewritten. The lock and write are
// the shared tail, tryLockedWriteNote; a held note lock is ErrSessionNoteLocked.
//
// writeSingleFieldSession is its blocking sibling. A purpose-named entry point
// rather than a flag on tryWriteSessionAt: which callers may move prose is
// decided per entry point and visible to a reader, never a boolean threaded
// through a shared writer.
func (v *Vault) tryWriteSingleFieldSession(project, date, fp string, iteration int, meta SessionMeta, body string) (SessionRef, error) {
	m, err := v.marshalSessionAt(project, date, fp, iteration, meta, body)
	if err != nil {
		return SessionRef{}, err
	}
	if len(m.normalized) > 0 {
		return SessionRef{}, errRewriteWouldNormalize(m.normalized)
	}
	if err := tryLockedWriteNote(v, m.path, m.data); err != nil {
		return SessionRef{}, err
	}
	return m.ref(date, fp, iteration), nil
}

// writeSingleFieldSession refuses a normalizing note before writing it, then
// takes the BLOCKING note lock (for the CLI and apply paths, which may wait).
func (v *Vault) writeSingleFieldSession(project, date, fp string, iteration int, meta SessionMeta, body string) (SessionRef, error) {
	m, err := v.marshalSessionAt(project, date, fp, iteration, meta, body)
	if err != nil {
		return SessionRef{}, err
	}
	if len(m.normalized) > 0 {
		return SessionRef{}, errRewriteWouldNormalize(m.normalized)
	}
	if err := v.lockedWrite(m.path, m.data, atomicfile.WithFsync()); err != nil {
		return SessionRef{}, err
	}
	return m.ref(date, fp, iteration), nil
}

// marshaledSession is a note ready to write: where it goes, its bytes, and the
// fields normalization repaired on the way.
type marshaledSession struct {
	path, rel, id string
	data          []byte
	normalized    []string
}

func (m marshaledSession) ref(date, fp string, iteration int) SessionRef {
	return SessionRef{ID: m.id, NotePath: m.rel, Date: date, Fingerprint: fp, Iteration: iteration, Normalized: m.normalized}
}

// marshalSessionAt resolves a note's coordinates and marshals it. It writes
// nothing and takes no lock.
func (v *Vault) marshalSessionAt(project, date, fp string, iteration int, meta SessionMeta, body string) (marshaledSession, error) {
	path, err := v.SessionFile(project, date, fp, iteration)
	if err != nil {
		return marshaledSession{}, err
	}
	if err := v.EnsureVaultDir(filepath.Dir(path)); err != nil {
		return marshaledSession{}, fmt.Errorf("ensure sessions dir: %w", err)
	}
	meta.Project, meta.Date, meta.Iteration = project, date, iteration
	meta.ID = SessionStem(date, fp, iteration)
	rel, err := v.SessionRelPath(project, date, fp, iteration)
	if err != nil {
		return marshaledSession{}, err
	}
	meta.NotePath = rel
	data, normalized, err := marshalSessionFile(meta, body)
	if err != nil {
		return marshaledSession{}, err
	}
	return marshaledSession{path: path, rel: rel, id: meta.ID, data: data, normalized: normalized}, nil
}

// tryLockedWriteNote is the shared tail of the try-writers: one non-blocking
// note-path lock, then the atomic fsynced write.
func tryLockedWriteNote(v *Vault, path string, data []byte) error {
	release, ok, err := vaultlock.TryAcquire(v.Root, path)
	if err != nil {
		return fmt.Errorf("storage: try lock session note: %w", err)
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrSessionNoteLocked, path)
	}
	defer func() { _ = release() }()
	if err := atomicfile.Write(v.Root, path, data, atomicfile.WithFsync()); err != nil {
		return fmt.Errorf("write session file: %w", err)
	}
	return nil
}

// TagAutoCapture marks the note the hook writes unattended at the first Stop — a
// git-log summary of recent commits, not a narrative of the session.
//
// It lives here, as ONE definition, because the canonical-note rule below turns on
// this exact string matching what the hook actually writes. Two string literals in
// two packages would let them drift, and the failure would be SILENT AND INVERTED:
// the transcript's back-link would quietly point at the throwaway stub instead of
// the note carrying the session's decisions — which is the very defect this whole
// change exists to fix.
const TagAutoCapture = "auto-capture"

// Where a capture's idempotency key came from. These are values of
// SessionMeta.SessionKeySource, so they live beside the struct they describe —
// storage cannot import capture, and the backfill writer below needs
// KeySourceCaller to recognize a derivable note. (Moved from capture at Phase 4
// of capture-note-archive-link-never-closes; one home per value.)
const (
	KeySourceCaller = "caller" // the caller pushed it — a retry of a known attempt
	KeySourceMinted = "minted" // the server minted it, and hands it back
)

// Values of SessionMeta.ArchiveSessionIDSource. Absence is not a value: a note
// with no source carries either a hook-pushed id or no id at all.
const (
	// ArchiveIDSourceDerived marks an ArchiveSessionID the MCP server resolved
	// itself from the host's live session map (internal/hostsession), as opposed
	// to one the hook pushed from its payload.
	ArchiveIDSourceDerived = "derived"

	// ArchiveIDSourceBackfilled marks an ArchiveSessionID recovered after the
	// fact by BackfillArchiveLink: derived from a caller-pushed session_key, on
	// explicit human command, never at capture time. Distinct from "derived" so
	// an audit (or a human) can always tell a live link from a repaired one.
	ArchiveIDSourceBackfilled = "backfilled"

	// ArchiveIDSourceInline marks an ArchiveSessionID the server MINTED for an
	// inline archive created at capture time — nothing about it is
	// caller-controlled, it cannot collide with a real harness id, and it is
	// deliberately never joinable to the host's own session naming, because
	// that information does not exist on hook-less hosts (ADR-006
	// correct-or-absent).
	ArchiveIDSourceInline = "inline"

	// ArchiveIDSourceCodexSessionEnd identifies the id supplied by Codex's
	// SessionEnd lifecycle event.
	ArchiveIDSourceCodexSessionEnd = "codex-session-end"

	// ArchiveIDSourceCodexSessionStart marks an ArchiveSessionID the MCP server
	// read from the marker Codex's SessionStart hook wrote into the checkout.
	//
	// Distinct from "derived" on purpose: that value means specifically "read
	// from the host's live session map via the server's parent pid", a route
	// that does not exist under Codex — vp mcp is a child of the SHARED
	// app-server daemon, so the pid names the daemon and collides across
	// concurrent sessions. Two provenances that were obtained differently must
	// not share one token, or an audit cannot tell them apart.
	ArchiveIDSourceCodexSessionStart = "codex-session-start"
)

// Values of SessionMeta.HostSource, plus the explicit unknown-host value.
// Precedence is DERIVED-WINS: a caller-declared identity never overrides what
// the transport itself confirmed, because any caller could claim any host and
// the note would record it indistinguishably. The source sibling exists so a
// reader (or an audit) can always tell the three apart.
const (
	// HostSourceDerived marks a Host the MCP server read from the initialize
	// handshake's clientInfo on the live session — the transport saw the
	// client name itself. Authoritative.
	HostSourceDerived = "derived"

	// HostSourceDeclared marks a Host taken from a caller-supplied client_info
	// parameter because no handshake identity was available. Honored only as a
	// fallback, and labeled so it is never mistaken for a derived value.
	HostSourceDeclared = "declared"

	// HostSourceUnknown marks a capture where neither the handshake nor the
	// caller supplied a client identity. The paired Host value is HostUnknown:
	// recorded explicitly rather than omitted, so "we could not tell" is
	// distinguishable from "this note predates the field".
	HostSourceUnknown = "unknown"
)

// HostUnknown is the SessionMeta.Host value written when no host could be
// established. Never a guessed host name: a default that is silently wrong for
// one host is worse than no default, because it produces a record that LOOKS
// attributed.
const HostUnknown = "unknown"

// The DECLARED host vocabulary — the complete set of positive Host values any
// writer may record, alongside HostUnknown. Spelled once here so writers and
// readers cannot drift.
//
// BOTH paths now close onto this set. The hook has no handshake and infers the
// host from the wire dialect of its own payload, so it can only ever reach
// HostClaudeCode or HostGrok. The MCP path derives from the initialize
// handshake's clientInfo.name, which is vendor-chosen and open-ended — it
// NORMALIZES that name onto this set and fails closed to HostUnknown, rather
// than passing the raw name through. Before that normalization the vault
// accumulated client-INSTANCE names ("grok-shell-vibe-palace",
// "capture-oneshot") in a field that names a host APPLICATION, so the two
// writers disagreed about what the value meant and any per-host count silently
// split. HostZed and HostXAI are reachable only from the MCP path: no hook
// payload dialect names them. Codex is reachable from its MCP handshake and
// from explicit SessionEnd hook provenance.
//
// 🔴 HostClaudeCode is a DERIVATION, never a fallback. ADR-006 forbids defaulting
// to Claude Code when nothing was measured — that default is what made the Zed
// adapter unreachable. It does not forbid CONCLUDING Claude Code from a signal
// that was measured. The hook writes this only when the payload arrived in
// Claude's wire dialect; an indeterminate dialect writes HostUnknown, and an
// unrecognized client name normalizes to HostUnknown, so there is still no
// default anywhere on either path.
const (
	HostClaudeCode = "claude-code"
	HostGrok       = "grok"
	HostZed        = "zed"
	HostCodex      = "codex"
	HostXAI        = "xai"
)

// HostSourceCodexHookEvent records host identity supplied by Codex's
// SessionEnd lifecycle event rather than inferred from an MCP handshake.
const HostSourceCodexHookEvent = "codex-hook-event"

// EntrypointUnknown is the SessionMeta.Entrypoint value written when
// CLAUDE_CODE_ENTRYPOINT was absent from the writing process's environment.
// Written explicitly for the same reason as HostUnknown: "we looked and found
// nothing" must stay distinguishable from "this writer never looked".
const EntrypointUnknown = "unknown"

// ArchiveLinkResult reports what TryLinkArchiveToSessions did.
type ArchiveLinkResult struct {
	// Updated names every note whose archive: field now points at the manifest.
	// Empty when the notes already carried it — the operation is idempotent, and
	// "nothing to do" is reported as nothing updated, never as a failure.
	//
	// On an ERROR it still names the notes rewritten BEFORE the failure (the
	// earlier rewrites are on disk and are not rolled back), so a caller that
	// commits what it wrote can name them. It never names the note that failed:
	// one whose read failed, whose write failed, or which was refused because
	// rewriting it would also alter prose the linker does not own — that note is
	// untouched on disk. Errors raised before the loop return the zero result.
	Updated []SessionRef

	// Canonical is the note the MANIFEST should point back at, and Found reports
	// whether any note for this session exists at all. A session with no notes is
	// an ordinary, expected outcome (the hook archives before it captures), NOT an
	// error: Found is false and the caller simply does not write a back-link.
	// 🔴 THERE IS DELIBERATELY NO CanonicalIsStub HERE. One existed, and
	// internal/capture's Codex receipt was its ONLY consumer: it withheld the
	// manifest back-link whenever the canonical note was an auto-capture stub.
	// Because the receipt IS tagged auto-capture and is the only note in
	// existence at Codex SessionEnd, that condition was always true and the
	// back-link was never written — while internal/hook, the other back-link
	// call site, carried a comment describing the same rule and did not
	// implement it. One rule, two call sites, one of each: see the task
	// codex-back-link-withheld-by-a-guard-only-one-call-site-applies.
	//
	// The rule is now "at NO call site", and the field's absence is what keeps
	// it there: re-splitting it requires re-adding this field, which is a
	// reviewable change rather than a one-word edit. Stub RANKING is not gone —
	// preferCanonical still promotes a real note over a stub — only the
	// withholding is. Do not re-add this field without re-reading that task.
	Canonical SessionRef
	Found     bool
}

// TryLinkArchiveToSessions closes the note <-> transcript loop for one host session:
// it stamps archiveRel onto the archive: field of EVERY note captured from that
// session, and reports which of them the manifest should point back at.
//
// THIS IS THE FIX for capture-note-archive-link-never-closes. Capture can only
// link a note to an archive that ALREADY EXISTS, and at capture time it usually
// does not: the hook archives at SessionEnd, while the auto-capture note is
// written at the first Stop ~90 s in, and the agent's wrap note lands somewhere in
// between. The claim sentinel then guarantees capture never runs again, so the
// archive that appears at SessionEnd was never linked to anything. The loop must
// therefore be closed from the ARCHIVE side, after archive.Create — which is
// exactly the "future hook run can call LinkSessionNote" recovery path that
// session.go's comment has promised since it was written and that nothing ever
// built.
//
// It returns a SLICE because one session legitimately produces several notes (the
// hook's auto-capture stub plus the agent's wrap note): every one of them gets the
// forward link, so the transcript is reachable from any note of that session.
//
// CANONICAL-NOTE RULE (deterministic, and NOT order-dependent on hook arrival):
// the manifest points back at the note a human would actually want to land on —
// the one that is not the auto-capture stub, latest by (date, iteration) if there
// is more than one. Only when the stub is the session's ONLY note does the
// manifest point at it. Ordering by note coordinates rather than by mtime or by
// arrival keeps a re-run, a PreCompact, and a SessionEnd all converging on the
// same answer.
//
// Idempotent by construction: a note already carrying archiveRel is left untouched
// (not rewritten), so PreCompact-then-SessionEnd converges instead of thrashing.
//
// LOCK ORDER — DIRECTORY BEFORE FILE. This holds the sessions-directory lock and
// calls RewriteSession, which takes the NOTE-PATH lock. That nesting is the same
// one UpsertSessionByKey documents and is safe; INVERTING it is a permanent hang,
// because vaultlock.Acquire is a blocking LOCK_EX with no LOCK_NB and no timeout.
//
// # WHY THIS IS NON-BLOCKING AND HAS NO BLOCKING SIBLING
//
// Its two callers are the Claude SessionEnd hook (internal/hook) and the Codex
// receipt (capture.WriteCodexArchiveReceipt, from internal/codexhook), once per
// SessionEnd each. The Claude hook has no timeout and no cancellation of its
// own (cmd/vp/cmd_hook.go passes context.Background()) and the Codex hook has a
// 3 s one. A blocking Acquire on the sessions-directory lock is
// fine when only one session ends at a time. It is not fine under a
// Chair-orchestrated multi-pane workflow where several subordinate panes'
// SessionEnd hooks land on the SAME project within the same fraction of a
// second (a batch of Implementor panes finishing together): those hooks would
// then queue on one directory lock, and a hook still waiting when Claude
// Code's own hook-execution timeout fires is killed — silently, with no log,
// because it never reaches any of this function's error-handling paths. That
// is a strictly worse outcome than a clean, logged refusal: it is how a note
// that WOULD have derived cleanly (an exact session_key match, per ADR-007)
// never got the chance to try.
//
// This trades a blocking wait for one non-blocking attempt. If the lock is
// already held, it returns an error wrapping ErrSessionsDirLocked — a contention outcome, never a
// corruption, exactly like archive.ErrManifestLocked. Nothing here weakens the
// exact-match predicate ADR-007 requires; it only changes whether a hook that
// hits a slow moment gets a logged miss instead of no chance at all. A session
// this misses is not lost: it stays an ordinary stranded-but-recoverable entry,
// closeable later by `vp archive backfill` / `vp archive link` exactly as
// today.
//
// 🔴 THIS PACKAGE DELIBERATELY HAS NO BLOCKING FORM. One existed as
// LinkArchiveToSessions until this function's only caller (the hook) moved off
// it — at that point it had zero production callers (source-audit's
// capability-built-nothing-invokes-it class) and was deleted rather than kept
// as an unused parallel API. Do not re-add a blocking sibling speculatively;
// add it only alongside a real caller that needs to wait rather than retry.
func (v *Vault) TryLinkArchiveToSessions(project, archiveSessionID, archiveRel string) (ArchiveLinkResult, error) {
	if archiveSessionID == "" {
		return ArchiveLinkResult{}, fmt.Errorf("archive session id is empty")
	}
	if archiveRel == "" {
		return ArchiveLinkResult{}, fmt.Errorf("archive path is empty")
	}

	dir, err := v.SessionDir(project)
	if err != nil {
		return ArchiveLinkResult{}, err
	}

	release, ok, err := vaultlock.TryAcquire(v.Root, dir)
	if err != nil {
		return ArchiveLinkResult{}, fmt.Errorf("storage: lock sessions dir: %w", err)
	}
	if !ok {
		return ArchiveLinkResult{}, fmt.Errorf("%w: %s", ErrSessionsDirLocked, dir)
	}
	defer func() { _ = release() }()

	matches, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return ArchiveLinkResult{}, fmt.Errorf("glob sessions: %w", err)
	}

	var res ArchiveLinkResult
	var canonicalMeta SessionMeta

	for _, m := range matches {
		if frontmatterFieldFromHead(m, "archive_session_id") != archiveSessionID {
			continue
		}
		stem := strings.TrimSuffix(filepath.Base(m), ".md")
		date, fp, iteration, ok := parseSessionStem(stem)
		if !ok {
			continue
		}
		rel, relErr := v.SessionRelPath(project, date, fp, iteration)
		if relErr != nil {
			continue
		}
		meta, body, rerr := v.ReadSession(project, date, fp, iteration)
		if rerr != nil {
			return res, fmt.Errorf("read session %s: %w", stem, rerr)
		}

		ref := SessionRef{ID: stem, NotePath: rel, Date: date, Fingerprint: fp, Iteration: iteration}

		// Forward link (note -> transcript). Skip the write when it is already
		// correct: re-marshalling an unchanged note would churn the vault's git
		// history on every SessionEnd for no gain.
		if meta.Archive != archiveRel {
			meta.Archive = archiveRel
			// Refuses a normalizing note BEFORE writing it (tryWriteSingleFieldSession), so
			// a failure here leaves THIS note untouched and res names exactly the
			// notes already rewritten: returned with the error, never discarded.
			if _, werr := v.tryWriteSingleFieldSession(project, date, fp, iteration, meta, body); werr != nil {
				return res, fmt.Errorf("link session %s: %w", stem, werr)
			}
			res.Updated = append(res.Updated, ref)
		}

		if !res.Found || preferCanonical(canonicalMeta, res.Canonical, meta, ref) {
			res.Canonical, canonicalMeta = ref, meta
		}
		res.Found = true
	}

	return res, nil
}

// ErrSessionsDirLocked reports that a non-blocking session operation found the
// project's sessions-directory lock already held. A contention outcome,
// never a corruption — nothing was read and nothing written. Mirrors
// archive.ErrManifestLocked one layer up.
var ErrSessionsDirLocked = errors.New("storage: sessions directory is locked by another writer")

// ErrSessionNoteLocked reports that a non-blocking note write found the note's
// path lock held. A contention outcome: the note was left untouched. Its text
// is the message the try-writers have always produced, so assertions on it hold.
var ErrSessionNoteLocked = errors.New("storage: session note is locked")

// preferCanonical reports whether candidate (nextMeta, next) should displace the
// incumbent (curMeta, cur) as the note a transcript points back at. A real note
// always beats the auto-capture stub; between two of the same kind, the later
// (date, iteration) wins. See TryLinkArchiveToSessions for why this must not
// depend on filesystem mtime or on the order the hook happened to see events in.
func preferCanonical(curMeta SessionMeta, cur SessionRef, nextMeta SessionMeta, next SessionRef) bool {
	curStub := curMeta.Tag == TagAutoCapture
	nextStub := nextMeta.Tag == TagAutoCapture
	if curStub != nextStub {
		return curStub // a non-stub displaces a stub, never the reverse
	}
	if next.Date != cur.Date {
		return next.Date > cur.Date
	}
	return next.Iteration > cur.Iteration
}

// TryScoreUnscoredNotes writes a precomputed friction breakdown onto every note of
// one host session that has never been scored, except the auto-capture stub.
//
// The stub is skipped because it is a crash-net, not an interaction record:
// WriteSession already refuses to score TagAutoCapture (early-Stop transcripts
// measure bootstrap/resume keywords). Filling it here would launder that skip.
// Wrap notes captured without a transcript (the MCP path on a claimed session)
// stay never-scored until a preserve-now hook event (SessionEnd / PreCompact)
// has the complete transcript; this is that write.
//
// Nil breakdown is refused: a nil pointer means "never scored", and writing it
// would be a no-op that looks like success. An all-zero non-nil breakdown is a
// measured frictionless session and is accepted.
//
// Idempotent: a note whose Breakdown is already non-nil is left untouched, so a
// second SessionEnd does not rewrite a real score. Same lock order as
// TryLinkArchiveToSessions (directory, then note path), and like it NEVER WAITS:
// its one caller is the SessionEnd/PreCompact hook, which Claude kills at its
// timeout, and a killed hook never hands off its capture artifacts.
//
//   - A held sessions-directory lock returns ErrSessionsDirLocked with nothing
//     scored.
//   - A held note lock, or a note whose rewrite would normalize prose this
//     writer does not own, is SKIPPED: left byte-for-byte unchanged, absent from
//     the returned paths, and the scan continues. The refusals come back joined
//     in the error (errors.Is(err, ErrSessionNoteLocked) still works), together
//     with the paths that WERE scored, so a caller owns what it wrote.
//   - A read or other write failure aborts, as before.
//
// BEST-EFFORT: a skipped note, or a missed directory lock, is retried only if
// another SessionEnd or PreCompact event for the session occurs. There is no
// durable retry queue. Per-note refusals are logged at Debug here; the caller
// owns the one Warn.
func (v *Vault) TryScoreUnscoredNotes(project, archiveSessionID string, score int, breakdown *FrictionBreakdown) ([]string, error) {
	if archiveSessionID == "" {
		return nil, fmt.Errorf("archive session id is empty")
	}
	if breakdown == nil {
		return nil, fmt.Errorf("friction breakdown is nil")
	}

	dir, err := v.SessionDir(project)
	if err != nil {
		return nil, err
	}

	release, ok, err := vaultlock.TryAcquire(v.Root, dir)
	if err != nil {
		return nil, fmt.Errorf("storage: try lock sessions dir: %w", err)
	}
	if !ok {
		return nil, ErrSessionsDirLocked
	}
	defer func() { _ = release() }()

	matches, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return nil, fmt.Errorf("glob sessions: %w", err)
	}

	var updated []string
	var refused []error
	for _, m := range matches {
		if frontmatterFieldFromHead(m, "archive_session_id") != archiveSessionID {
			continue
		}
		stem := strings.TrimSuffix(filepath.Base(m), ".md")
		date, fp, iteration, ok := parseSessionStem(stem)
		if !ok {
			continue
		}
		meta, body, rerr := v.ReadSession(project, date, fp, iteration)
		if rerr != nil {
			return updated, errors.Join(append(refused, fmt.Errorf("read session %s: %w", stem, rerr))...)
		}
		if meta.Tag == TagAutoCapture {
			continue
		}
		// The hook pushes session_key = host session id. That identity survives
		// an enrichment retag of the stub; TagAutoCapture alone does not.
		if meta.SessionKey != "" && meta.SessionKey == meta.ArchiveSessionID {
			continue
		}
		if meta.Breakdown != nil {
			continue
		}
		cp := *breakdown
		meta.Breakdown = &cp
		meta.FrictionScore = score
		_, werr := v.tryWriteSingleFieldSession(project, date, fp, iteration, meta, body)
		if werr != nil {
			var norm *wouldNormalizeError
			if errors.As(werr, &norm) || errors.Is(werr, ErrSessionNoteLocked) {
				slog.Debug("friction rescoring skipped a note", "note", stem, "err", werr)
				refused = append(refused, fmt.Errorf("score session %s: %w", stem, werr))
				continue
			}
			return updated, errors.Join(append(refused, fmt.Errorf("score session %s: %w", stem, werr))...)
		}
		if rel, relErr := v.SessionRelPath(project, date, fp, iteration); relErr == nil {
			updated = append(updated, rel)
		}
	}
	return updated, errors.Join(refused...)
}

// CallerKeyedNote is one session note whose capture key was PUSHED by the hook
// (session_key_source: caller) and that carries no archive_session_id. Such a
// note's session_key IS the harness session id — the hook passed
// payload.SessionID — so pairing it with a stranded manifest is a DERIVATION,
// not a guess. Notes with a minted key are excluded by definition: a random
// UUID that happens to equal a manifest's session id identifies nothing.
type CallerKeyedNote struct {
	SessionKey string
	NoteRel    string
}

// ListCallerKeyedUnstampedNotes scans one project's session notes for backfill
// candidates: caller-keyed, not yet stamped with an archive_session_id. It is
// the NOTE-SIDE HALF of the backfill candidate predicate — the manifest-side
// half lives with the manifest parser (internal/vaultaudit pairs the two;
// storage cannot import internal/archive).
//
// Read-only and LOCK-FREE by design: this feeds reports (the audit annotation,
// `vp archive backfill`). The applier, BackfillArchiveLink, re-derives its own
// match set under the sessions-directory lock, so a stale answer here can
// mislead a human reading a report but can never corrupt a write.
func (v *Vault) ListCallerKeyedUnstampedNotes(project string) ([]CallerKeyedNote, error) {
	dir, err := v.SessionDir(project)
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return nil, fmt.Errorf("glob sessions: %w", err)
	}

	var out []CallerKeyedNote
	for _, m := range matches {
		if frontmatterFieldFromHead(m, "session_key_source") != KeySourceCaller {
			continue
		}
		if frontmatterFieldFromHead(m, "archive_session_id") != "" {
			continue
		}
		key := sessionKeyFromHead(m)
		if key == "" {
			continue
		}
		stem := strings.TrimSuffix(filepath.Base(m), ".md")
		date, fp, iteration, ok := parseSessionStem(stem)
		if !ok {
			continue
		}
		rel, relErr := v.SessionRelPath(project, date, fp, iteration)
		if relErr != nil {
			continue
		}
		out = append(out, CallerKeyedNote{SessionKey: key, NoteRel: rel})
	}
	return out, nil
}

// ArchiveForwardLinkedNote is one note that ALREADY names a transcript manifest
// in its archive: field. It is the note-side half of the HALF-LINKED class: the
// note -> transcript direction is closed and only the manifest's own back-link
// is missing.
//
// Identity here is RECORDED, never derived. ArchiveSessionID is the host session
// the note itself claims, and ArchiveRel is the exact vault-relative manifest
// path the note itself stores. A consumer pairs on BOTH, so a note that names a
// different manifest of the same session, or the same manifest under a different
// session, cannot match. That is what makes this class stronger evidence than the
// caller-keyed class above rather than a softening of it — nothing is inferred
// from a key.
type ArchiveForwardLinkedNote struct {
	ArchiveRel       string
	ArchiveSessionID string
	NoteRel          string
	Date             string
	Iteration        int

	// IsStub mirrors preferCanonical's stub test so a consumer can rank two
	// notes of one session the same way every other linker does. It is a
	// REPORTED property, not a decision: preferCanonical remains the one place
	// that chooses.
	IsStub bool
}

// ListArchiveForwardLinkedNotes scans one project's session notes for every note
// carrying a non-empty archive: field. It is the note-side half of the
// half-linked predicate — the manifest-side half lives with the manifest parser,
// and internal/vaultaudit pairs the two, because storage cannot import
// internal/archive.
//
// Read-only and LOCK-FREE by design, the same posture as
// ListCallerKeyedUnstampedNotes and for the same reason: this feeds REPORTS (the
// audit dimension, `vp archive backfill`). The applier re-derives its own match
// set when it writes, so a stale answer here can mislead a human reading a
// report but can never corrupt a write.
func (v *Vault) ListArchiveForwardLinkedNotes(project string) ([]ArchiveForwardLinkedNote, error) {
	dir, err := v.SessionDir(project)
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return nil, fmt.Errorf("glob sessions: %w", err)
	}

	var out []ArchiveForwardLinkedNote
	for _, m := range matches {
		archiveRel := frontmatterFieldFromHead(m, "archive")
		if archiveRel == "" {
			continue
		}
		stem := strings.TrimSuffix(filepath.Base(m), ".md")
		date, fp, iteration, ok := parseSessionStem(stem)
		if !ok {
			continue
		}
		rel, relErr := v.SessionRelPath(project, date, fp, iteration)
		if relErr != nil {
			continue
		}
		out = append(out, ArchiveForwardLinkedNote{
			ArchiveRel:       archiveRel,
			ArchiveSessionID: frontmatterFieldFromHead(m, "archive_session_id"),
			NoteRel:          rel,
			Date:             date,
			Iteration:        iteration,
			IsStub:           frontmatterFieldFromHead(m, "tag") == TagAutoCapture,
		})
	}
	return out, nil
}

// PreferCanonicalNote reports whether the candidate note should displace the
// incumbent as the note a transcript points back at, for a caller that holds
// only the reported shape of each note rather than its full SessionMeta.
//
// 🔴 IT IS A THIN ADAPTER OVER preferCanonical AND MUST STAY ONE. The ranking
// rule — a real note always beats the auto-capture stub, and between two of the
// same kind the later (date, iteration) wins — is answered in exactly one place
// in this package. A second copy of it is how the back-link rule came to be
// implemented at one call site and merely described at another.
func PreferCanonicalNote(cur, next ArchiveForwardLinkedNote) bool {
	return preferCanonical(
		SessionMeta{Tag: stubTag(cur.IsStub)}, SessionRef{Date: cur.Date, Iteration: cur.Iteration},
		SessionMeta{Tag: stubTag(next.IsStub)}, SessionRef{Date: next.Date, Iteration: next.Iteration},
	)
}

// stubTag maps the reported boolean back onto the tag value preferCanonical
// tests, so the adapter above feeds it the real comparison rather than a
// parallel one.
func stubTag(isStub bool) string {
	if isStub {
		return TagAutoCapture
	}
	return ""
}

// backfillAfterPreflight is a test seam: it runs once, after the identity
// preflight and before the write pass, while the sessions-directory lock is held.
// Nil in production; set only from a _test.go file and restored with defer.
var backfillAfterPreflight func()

// BackfillArchiveLink is the Phase-4 APPLIER for
// capture-note-archive-link-never-closes: it stamps archiveRel (and the
// recovered archive_session_id, provenance "backfilled") onto every note whose
// caller-pushed session_key equals sessionID, and reports which note the
// manifest should point back at. It is the after-the-fact sibling of
// TryLinkArchiveToSessions, which handles the live path where the note already
// carries archive_session_id.
//
// The match predicate is deliberately NARROWER than "key equals id":
//
//   - session_key_source must be "caller" — a minted key is a random UUID, and
//     one that collides with a manifest's session id identifies nothing.
//   - a note already stamped with a DIFFERENT archive_session_id is an identity
//     CONFLICT and fails the whole call loudly, BEFORE any note is written (a
//     preflight over every candidate; the write pass re-reads and re-checks).
//     Identity is never overwritten: a wrong stamp is sticky (mergeCaptureMeta carries it forward), so writing
//     over one would trade a visible conflict for a silent mis-link.
//   - a note already stamped with THIS id converges: nothing is rewritten
//     unless its archive: field is still empty.
//
// Idempotent end to end: a re-run matches the same notes, finds them stamped,
// and writes nothing.
//
// LOCK ORDER — DIRECTORY BEFORE FILE, exactly as TryLinkArchiveToSessions: one
// sessions-directory lock spans the whole scan-and-write, with the note-path
// lock nested inside via writeSingleFieldSession. It does NOT call TryLinkArchiveToSessions
// (which re-acquires the directory lock — a permanent hang, since
// vaultlock.Acquire is a blocking LOCK_EX with no LOCK_NB and no timeout).
func (v *Vault) BackfillArchiveLink(project, sessionID, archiveRel string) (ArchiveLinkResult, error) {
	if sessionID == "" {
		return ArchiveLinkResult{}, fmt.Errorf("session id is empty")
	}
	if archiveRel == "" {
		return ArchiveLinkResult{}, fmt.Errorf("archive path is empty")
	}

	dir, err := v.SessionDir(project)
	if err != nil {
		return ArchiveLinkResult{}, err
	}

	release, err := vaultlock.Acquire(v.Root, dir)
	if err != nil {
		return ArchiveLinkResult{}, fmt.Errorf("storage: lock sessions dir: %w", err)
	}
	defer func() { _ = release() }()

	cands, err := backfillCandidates(v, project, dir, sessionID)
	if err != nil {
		return ArchiveLinkResult{}, err
	}

	// PREFLIGHT: the identity conflict refuses the WHOLE call, so it is decided
	// before the first write. Detection only: nothing read here is kept, because
	// the summarizer and the enrichment drain rewrite notes WITHOUT the directory
	// lock, and a snapshot written back later would erase their prose.
	for _, c := range cands {
		meta, _, rerr := v.ReadSession(project, c.date, c.fp, c.iteration)
		if rerr != nil {
			return ArchiveLinkResult{}, fmt.Errorf("read session %s: %w", c.stem, rerr)
		}
		if cerr := backfillIdentityConflict(c.stem, meta, sessionID); cerr != nil {
			return ArchiveLinkResult{}, cerr
		}
	}
	if backfillAfterPreflight != nil {
		backfillAfterPreflight()
	}

	var res ArchiveLinkResult
	var canonicalMeta SessionMeta

	// WRITE PASS: re-read each note immediately before writing it (the same
	// read-to-write window the single-pass loop had), re-check the conflict on the
	// fresh read, and change only the fields Backfill owns.
	for _, c := range cands {
		meta, body, rerr := v.ReadSession(project, c.date, c.fp, c.iteration)
		if rerr != nil {
			return res, fmt.Errorf("read session %s: %w", c.stem, rerr)
		}
		if cerr := backfillIdentityConflict(c.stem, meta, sessionID); cerr != nil {
			return res, cerr
		}

		ref := SessionRef{ID: c.stem, NotePath: c.rel, Date: c.date, Fingerprint: c.fp, Iteration: c.iteration}

		changed := false
		if meta.ArchiveSessionID == "" {
			meta.ArchiveSessionID = sessionID
			meta.ArchiveSessionIDSource = ArchiveIDSourceBackfilled
			changed = true
		}
		// Never re-point a note that already links SOMEWHERE: the live path
		// (TryLinkArchiveToSessions) may have linked it to a different manifest of
		// this session, and a backfill that fights the live writer converges on
		// whichever ran last — the thrash preferCanonical exists to prevent.
		if meta.Archive == "" {
			meta.Archive = archiveRel
			changed = true
		}
		if changed {
			// Refuses a normalizing note BEFORE writing it: this note is left
			// untouched and res names exactly the notes already rewritten.
			if _, werr := v.writeSingleFieldSession(project, c.date, c.fp, c.iteration, meta, body); werr != nil {
				return res, fmt.Errorf("backfill session %s: %w", c.stem, werr)
			}
			res.Updated = append(res.Updated, ref)
		}

		if !res.Found || preferCanonical(canonicalMeta, res.Canonical, meta, ref) {
			res.Canonical, canonicalMeta = ref, meta
		}
		res.Found = true
	}

	return res, nil
}

// backfillCandidate is one note BackfillArchiveLink may stamp.
type backfillCandidate struct {
	stem, rel, fp string
	date          string
	iteration     int
}

// backfillCandidates is the ONE candidate filter chain, shared by the preflight
// and the write pass so they cannot disagree about which notes are in play: glob,
// session_key == sessionID, session_key_source == caller, a parseable stem, a
// valid SessionRelPath. A note failing any of them is simply not a candidate.
func backfillCandidates(v *Vault, project, dir, sessionID string) ([]backfillCandidate, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return nil, fmt.Errorf("glob sessions: %w", err)
	}
	var out []backfillCandidate
	for _, m := range matches {
		if sessionKeyFromHead(m) != sessionID {
			continue
		}
		if frontmatterFieldFromHead(m, "session_key_source") != KeySourceCaller {
			continue
		}
		stem := strings.TrimSuffix(filepath.Base(m), ".md")
		date, fp, iteration, ok := parseSessionStem(stem)
		if !ok {
			continue
		}
		rel, relErr := v.SessionRelPath(project, date, fp, iteration)
		if relErr != nil {
			continue
		}
		out = append(out, backfillCandidate{stem: stem, rel: rel, fp: fp, date: date, iteration: iteration})
	}
	return out, nil
}

// backfillIdentityConflict: a note already claiming to come from a DIFFERENT host
// session refuses the whole call — a human must look, because one of the two
// identities is wrong and the writer cannot know which.
func backfillIdentityConflict(stem string, meta SessionMeta, sessionID string) error {
	if meta.ArchiveSessionID != "" && meta.ArchiveSessionID != sessionID {
		return fmt.Errorf(
			"identity conflict: note %s carries archive_session_id %q, refusing to backfill %q over it",
			stem, meta.ArchiveSessionID, sessionID)
	}
	return nil
}

// SessionRef identifies a session note that was just written: its ID plus the
// coordinates that resolve it again. It exists so a caller never has to
// re-derive where the note went by parsing the ID back apart — the writer that
// placed the file is the only thing entitled to say where it landed, and it now
// simply says so. NotePath is vault-relative (see SessionRelPath).
type SessionRef struct {
	ID          string
	NotePath    string
	Date        string
	Fingerprint string
	Iteration   int

	// Normalized names the frontmatter fields the write-side guard repaired to
	// keep this note readable — empty on a clean write. It rides the ref rather
	// than being logged inside the writer so the CALLER decides how to surface
	// it; a repair nobody is told about is a silent edit to a historical record.
	// See session_yaml_safety.go.
	Normalized []string
}

// WriteSession writes a session markdown file with YAML frontmatter.
// It auto-increments the iteration number and returns the session ID.
// It is a thin wrapper over WriteSessionRef, which additionally reports where
// the note landed; prefer that one when you need the note's path.
func (v *Vault) WriteSession(project string, meta SessionMeta, body string) (string, error) {
	ref, err := v.WriteSessionRef(project, meta, body)
	if err != nil {
		return "", err
	}
	return ref.ID, nil
}

// WriteSessionRef writes a session markdown file with YAML frontmatter,
// auto-incrementing the iteration number, and returns the full identity of the
// note it wrote — ID, vault-relative path, and the (date, fp, iteration)
// coordinates that resolve it.
func (v *Vault) WriteSessionRef(project string, meta SessionMeta, body string) (SessionRef, error) {
	if err := slug.Validate(project); err != nil {
		return SessionRef{}, fmt.Errorf("project: %w", err)
	}
	if !datePattern.MatchString(meta.Date) {
		return SessionRef{}, fmt.Errorf("date %q must be in YYYY-MM-DD format", meta.Date)
	}

	// Fingerprint this writer (host+vault) so two offline hosts minting the
	// same (date, iteration) produce distinct filenames AND distinct meta.IDs,
	// avoiding git add/add conflicts and ambiguous session identity on sync.
	fp := surface.WriterFingerprint(v.Root)

	iteration, err := v.NextIteration(project, meta.Date, fp)
	if err != nil {
		return SessionRef{}, err
	}

	meta.Iteration = iteration
	meta.Project = project
	meta.ID = SessionStem(meta.Date, fp, iteration)

	// note_path is an identity coordinate, so the writer that decides where the
	// note goes is the only thing entitled to state where it went. It was yaml-
	// tagged and never assigned, so omitempty dropped the key from every note
	// ever written and every read-back unmarshalled a field that was not there:
	// vp_capture_session had reported note_path: "" for the entire life of the
	// project while returning status ok.
	rel, err := v.SessionRelPath(project, meta.Date, fp, iteration)
	if err != nil {
		return SessionRef{}, err
	}
	meta.NotePath = rel

	path, err := v.SessionFile(project, meta.Date, fp, iteration)
	if err != nil {
		return SessionRef{}, err
	}
	if err := v.EnsureVaultDir(filepath.Dir(path)); err != nil {
		return SessionRef{}, fmt.Errorf("ensure sessions dir: %w", err)
	}

	data, normalized, err := marshalSessionFile(meta, body)
	if err != nil {
		return SessionRef{}, err
	}

	// Capture-only fsync (ADR-003, atomicfile-options task): the shared
	// atomicfile primitive stays no-fsync-by-default so the hot bootstrap read
	// path pays nothing, but a session capture note is the one vault write that
	// is both durability-critical and unrecoverable if lost before it is
	// committed (the vault is git-backed, so anything already committed can be
	// recovered — an uncommitted note cannot). So this write opts into fsync.
	if err := v.lockedWrite(path, data, atomicfile.WithFsync()); err != nil {
		return SessionRef{}, fmt.Errorf("write session file: %w", err)
	}
	return SessionRef{
		ID:          meta.ID,
		NotePath:    rel,
		Date:        meta.Date,
		Fingerprint: fp,
		Iteration:   iteration,
		Normalized:  normalized,
	}, nil
}

// marshalSessionFile assembles the on-disk session file bytes: the YAML
// frontmatter (marshaled from meta) framed by "---\n…---\n", followed by the
// body with exactly one trailing newline. WriteSession and RewriteSession
// share this helper so both writers produce byte-identical framing for the
// same (meta, body) pair.
//
// It is also the one place a session note is proven READABLE before it is
// written. Both write surfaces reach it and neither can skip it, which is the
// property that makes the guarantee hold without either caller remembering:
//
//	grep -rn "marshalSessionFile" --include='*.go' .
//
// The second return value names the fields normalization repaired, empty when
// nothing was touched. Callers surface it; see session_yaml_safety.go on why a
// silent repair is the same defect as a silent skip.
func marshalSessionFile(meta SessionMeta, body string) ([]byte, []string, error) {
	meta, normalized := normalizeSessionMeta(meta)

	yamlBytes, err := yaml.Marshal(meta)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal session meta: %w", err)
	}

	var buf bytes.Buffer
	buf.WriteString("---\n")
	buf.Write(yamlBytes)
	buf.WriteString("---\n")
	if body != "" {
		buf.WriteString(body)
		if !strings.HasSuffix(body, "\n") {
			buf.WriteByte('\n')
		}
	}
	data := buf.Bytes()

	// 🔴 THE WRITE-SIDE GUARD. Normalization is best-effort against the shapes
	// that have been measured; this asks the actual reader. A note that reaches
	// here unreadable is genuine capture loss and fails HARD rather than landing
	// on disk to take a project's session index down later (iteration 196: no
	// `partial` tier).
	if verr := verifySessionRoundTrip(data, meta); verr != nil {
		return nil, normalized, fmt.Errorf(
			"refusing to write a session note that cannot be read back: %w\n"+
				"This is gopkg.in/yaml.v3's emitter disagreeing with its own parser, and there is no "+
				"newer release to upgrade to. Normalization already ran%s. Writing anyway would put a "+
				"file on disk that fails every later read of this project's session index.",
			verr, normalizedSuffix(normalized))
	}
	return data, normalized, nil
}

// normalizedSuffix renders the normalization report for an error message.
func normalizedSuffix(normalized []string) string {
	if len(normalized) == 0 {
		return " and changed nothing"
	}
	return " and repaired " + strings.Join(normalized, ", ")
}

// RewriteSession overwrites an EXISTING session file in place at the fixed
// (project, date, iteration) path. Unlike WriteSession it does NOT allocate a
// new iteration — the iteration is the caller's responsibility — so it is
// idempotent: re-running it with the same (meta, body) yields byte-identical
// bytes. It is used by the Step-7 enrichment drain to rewrite a previously
// captured note with synthesized summary/decisions/threads. It shares only the
// marshalSessionFile framing helper with WriteSession and serializes against a
// concurrent WriteSession via the same per-path advisory lock (lockedWrite).
func (v *Vault) RewriteSession(project, date, fp string, iteration int, meta SessionMeta, body string) ([]string, error) {
	if err := slug.Validate(project); err != nil {
		return nil, fmt.Errorf("project: %w", err)
	}
	if !datePattern.MatchString(date) {
		return nil, fmt.Errorf("date %q must be in YYYY-MM-DD format", date)
	}

	path, err := v.SessionFile(project, date, fp, iteration)
	if err != nil {
		return nil, err
	}
	if err := v.EnsureVaultDir(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("ensure sessions dir: %w", err)
	}

	// Defensively pin the identity fields so a rewrite cannot drift the
	// note's own coordinates away from its path. The ID carries the
	// fingerprint when present so it matches the host-scoped filename.
	// note_path is pinned here too — it is a coordinate like the rest, and
	// pinning it backfills every note written before WriteSession set it
	// (the drain rewrites from a ReadSession whose note_path is empty for
	// those, and an empty field would otherwise be written straight back).
	meta.Project = project
	meta.Date = date
	meta.Iteration = iteration
	meta.ID = SessionStem(date, fp, iteration)

	rel, err := v.SessionRelPath(project, date, fp, iteration)
	if err != nil {
		return nil, err
	}
	meta.NotePath = rel

	data, normalized, err := marshalSessionFile(meta, body)
	if err != nil {
		return nil, err
	}

	// Capture-only fsync — see the rationale at WriteSession above. The drain
	// rewrite is the same durability-critical capture write, so it fsyncs too.
	if err := v.lockedWrite(path, data, atomicfile.WithFsync()); err != nil {
		return nil, fmt.Errorf("rewrite session file: %w", err)
	}
	return normalized, nil
}

// ReadSession reads a session file and returns its metadata and body. fp is
// the writer fingerprint that scoped the file at write time (empty for legacy
// host-agnostic notes). Because this resolves arbitrary — possibly other-host
// — sessions (e.g. via the MCP session resource), fp must be supplied by the
// caller, not recomputed for the local host.
func (v *Vault) ReadSession(project, date, fp string, iteration int) (SessionMeta, string, error) {
	path, err := v.SessionFile(project, date, fp, iteration)
	if err != nil {
		return SessionMeta{}, "", err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return SessionMeta{}, "", fmt.Errorf("read session file: %w", err)
	}

	return ParseFrontmatter(data)
}

// ListSessions returns session metadata filtered by date range and limited
// to the specified count. Pass empty strings for dateFrom/dateTo to skip
// date filtering. Pass 0 for limit to return all matches.
func (v *Vault) ListSessions(project, dateFrom, dateTo string, limit int) ([]SessionMeta, []RecordSkip, error) {
	dir, err := v.SessionDir(project)
	if err != nil {
		return nil, nil, err
	}

	matches, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return nil, nil, fmt.Errorf("glob sessions: %w", err)
	}
	sort.Strings(matches)

	var result []SessionMeta
	var skipped []RecordSkip
	for _, m := range matches {
		base := filepath.Base(m)
		// Filename format: YYYY-MM-DD-NN.md — date is first 10 chars.
		if len(base) < 10 {
			continue
		}
		date := base[:10]
		if dateFrom != "" && date < dateFrom {
			continue
		}
		if dateTo != "" && date > dateTo {
			continue
		}

		// 🔴 A READ failure stays FATAL and a PARSE failure does not, and the
		// asymmetry is the whole point. An unreadable file is a HOST problem —
		// a bad mount, a permission change, a disk fault — and it says nothing
		// about the file's content, so continuing would report a partial index
		// as if the vault were intact. An unparseable file is a CONTENT problem
		// scoped to that one note, and every other note is still true.
		data, err := os.ReadFile(m)
		if err != nil {
			return nil, nil, fmt.Errorf("read session %s: %w", m, err)
		}
		meta, _, err := ParseFrontmatter(data)
		if err != nil {
			skipped = append(skipped, RecordSkip{
				Path:   vaultRelPath(v.Root, m),
				Reason: err.Error(),
			})
			continue
		}
		result = append(result, meta)
		if limit > 0 && len(result) >= limit {
			break
		}
	}
	return result, skipped, nil
}

// NextIteration returns the next available iteration number for a
// project+date combination (1-based). It is max(NN)+1 over the matching files
// — not count+1 — so a gap in the iteration set (e.g. 01 and 03 present, 02
// deleted) never re-mints an existing iteration and overwrites its note. The
// scan is scoped to the writer fingerprint fp so two offline hosts each
// allocate iterations independently (both may legitimately start at 01 for the
// same date). When fp is empty the legacy host-agnostic glob is used.
func (v *Vault) NextIteration(project, date, fp string) (int, error) {
	dir, err := v.SessionDir(project)
	if err != nil {
		return 0, err
	}

	pattern := filepath.Join(dir, SessionGlobPrefix(date, fp)+"*.md")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return 0, fmt.Errorf("glob iterations: %w", err)
	}
	next := 0
	for _, m := range matches {
		if it := iterationFromSessionFilename(m); it > next {
			next = it
		}
	}
	return next + 1, nil
}

// iterationFromSessionFilename extracts the trailing NN iteration from a session
// filename's base (the last hyphen segment of the stem). It returns 0 for names
// with too few segments to carry an iteration, so a malformed match cannot
// inflate NextIteration. Kept storage-local — storage must not import capture.
func iterationFromSessionFilename(name string) int {
	base := strings.TrimSuffix(filepath.Base(name), ".md")
	parts := strings.Split(base, "-")
	if len(parts) < 4 {
		return 0
	}
	n, _ := strconv.Atoi(parts[len(parts)-1])
	return n
}

// ParseFrontmatter splits a markdown file with YAML frontmatter into
// metadata and body. The frontmatter is delimited by "---" on its own lines.
func ParseFrontmatter(data []byte) (SessionMeta, string, error) {
	content := string(data)

	if !strings.HasPrefix(content, "---\n") {
		return SessionMeta{}, "", fmt.Errorf("missing opening frontmatter delimiter")
	}

	// Find the closing "---" after the opening one.
	rest := content[4:] // skip opening "---\n"
	idx := strings.Index(rest, "\n---\n")
	if idx < 0 {
		// Try ending with "---" at EOF (no trailing newline after delimiter).
		if strings.HasSuffix(rest, "\n---") {
			idx = len(rest) - 4
		} else {
			return SessionMeta{}, "", fmt.Errorf("missing closing frontmatter delimiter")
		}
	}

	yamlStr := rest[:idx]
	body := ""
	closingEnd := idx + 5 // len("\n---\n")
	if closingEnd <= len(rest) {
		body = rest[closingEnd:]
	}

	var meta SessionMeta
	if err := yaml.Unmarshal([]byte(yamlStr), &meta); err != nil {
		return SessionMeta{}, "", fmt.Errorf("parse frontmatter YAML: %w", err)
	}
	return meta, body, nil
}
