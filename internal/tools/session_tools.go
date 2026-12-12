// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/capture"
	"github.com/suykerbuyk/vibe-palace/internal/codexhook"
	"github.com/suykerbuyk/vibe-palace/internal/detachlaunch"
	"github.com/suykerbuyk/vibe-palace/internal/hook"
	"github.com/suykerbuyk/vibe-palace/internal/hostsession"
	"github.com/suykerbuyk/vibe-palace/internal/mcp"
	"github.com/suykerbuyk/vibe-palace/internal/projectdir"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// hostSessionID resolves the live session id of the host process that spawned
// this server, or "" when it cannot be CONFIRMED. It is a var so handler tests
// can stub the derivation. The default reads Claude Code's per-process session
// map keyed by this process's parent pid — the server is a DIRECT child of the
// host (verified live: no intermediate shell) — guarded against pid reuse by
// /proc start-time. Non-Claude hosts (Zed, HTTP serve) simply have no such
// file and resolve to "": an honest unknown, never a guess.
var hostSessionID = func() string {
	home, err := archive.ClaudeHome()
	if err != nil {
		return ""
	}
	return hostsession.ClaudeSessionID(os.Getppid(), home, hostsession.ReadProcStart)
}

// codexMarkerDir names the directory whose Codex session marker this server may
// read: its OWN working directory.
//
// 🔴 It is the CWD SOURCE that is replaceable, never the reader. Stubbing the
// reader would prove the assignment below and nothing else — not the glob, not
// the single-marker rule, not that the hook and the handler agree on the path.
// Pointing this at a temp directory keeps all of that under test.
//
// The server's own cwd is the right key because a Codex vp mcp child is
// launched in its SESSION's working directory (measured: two concurrent
// servers, two different cwds, one shared app-server ppid), and because it is
// not agent-reachable. The capture tool's `cwd` argument is caller-supplied and
// optional, so deriving from it would hand an agent the path to the id — the
// very thing the DERIVE-ONLY rule below exists to prevent.
//
// This is the same value cmd/vp's bootstrap captures and hands to
// Registry.WatchVaultBinding; read directly so the capture handler needs no
// registry dependency.
var codexMarkerDir = func() (string, error) { return os.Getwd() }

// codexSessionID resolves the live Codex session id and model for dir, or
// "", "" when it cannot be CONFIRMED.
//
// Deliberately a plain func, not a var: see codexMarkerDir. The resolution
// itself — glob, parse, TTL, filename/body agreement and the
// exactly-one-candidate rule — lives with the writer in internal/codexhook so
// there is ONE definition of the marker's shape and filename convention.
func codexSessionID(dir string) (sessionID, model string) {
	return codexhook.ReadSessionMarker(dir)
}

// clientInfoHost resolves the host name the MCP initialize handshake recorded
// on the client session flowing in ctx, or "" when it cannot be CONFIRMED (no
// session on the context, a session without clientInfo, or an unnamed client).
// It is a var so handler tests can stub the derivation, mirroring
// hostSessionID above. "" is an honest absent, never a guess.
var clientInfoHost = func(ctx context.Context) string {
	if info, ok := mcp.ClientInfoFromContext(ctx); ok {
		return info.Name
	}
	return ""
}

// declaredClientName extracts the client name from a caller-supplied
// client_info parameter. The canonical shape is the initialize clientInfo
// object ({"name": ...}); a bare JSON string is tolerated because the field
// exists for wire compatibility with hosts whose exact shape we do not
// control. Anything else — absent, null, unparseable, or nameless — is "",
// an honest absent.
func declaredClientName(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var impl struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &impl); err == nil {
		return strings.TrimSpace(impl.Name)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	return ""
}

// hostVocabulary is the ONE declared client-name vocabulary, keyed by the
// token a vendor-chosen clientInfo.name may carry, and it answers BOTH
// questions asked of that name: which host application it is, and whether that
// host is hook-less. It exists once because two copies of this table are how a
// normalizer and an auto-inline predicate come to disagree about the same
// client — the normalizer sending "Zed" to unknown while the predicate still
// calls it hook-less would silently drop the inline archive that is Zed's only
// durable capture.
//
// Keys are TOKENS, not names: matching is token equality over letter/digit
// runs (see hostNameTokens), never substring. clientInfo.name is vendor-chosen
// and English words embed these tokens — "optimized" and "authorized" both
// contain "zed".
var hostVocabulary = map[string]struct {
	// host is the canonical storage.Host* value this token names.
	host string
	// hookless reports whether that host has no SessionEnd hook and therefore
	// needs an inline transcript archive for durable capture.
	hookless bool
}{
	"claude": {host: storage.HostClaudeCode, hookless: false},
	"grok":   {host: storage.HostGrok, hookless: true},
	"zed":    {host: storage.HostZed, hookless: true},
	"codex":  {host: storage.HostCodex, hookless: false},
	"xai":    {host: storage.HostXAI, hookless: true},
}

// hostNameTokens splits a client name into lowercase letter/digit runs — the
// single splitter both the normalizer and the hook-less predicate match on, so
// they cannot tokenize the same name differently.
func hostNameTokens(name string) []string {
	h := strings.ToLower(strings.TrimSpace(name))
	if h == "" {
		return nil
	}
	return strings.FieldsFunc(h, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	})
}

// resolveHostName maps a vendor-chosen client name onto the declared closed
// vocabulary, reporting the canonical host and whether it is hook-less.
//
// FAIL CLOSED: a name carrying no known token, or carrying two tokens that
// name DIFFERENT hosts, resolves to storage.HostUnknown — never a pass-through
// of the raw name and never a guess between the two. ADR-006 is DECLARE+ENFORCE:
// an unrecognized client is honestly unknown, which is what the vault's
// "grok-shell-vibe-palace" and "capture-oneshot" values should always have been.
//
// Claude wins outright over any other token in the same name. That is the
// existing load-bearing guard, not a new rule: "claude-grok-bridge" is a Claude
// host, and auto-inlining there would dual-note against the SessionEnd hook
// that Claude-shaped hosts do fire.
func resolveHostName(name string) (host string, hookless bool) {
	found := ""
	foundHookless := false
	for _, tok := range hostNameTokens(name) {
		entry, ok := hostVocabulary[tok]
		if !ok {
			continue
		}
		if entry.host == storage.HostClaudeCode {
			return entry.host, entry.hookless
		}
		if found != "" && found != entry.host {
			// Two different hosts named by one client name: nothing was
			// established, so say so rather than picking a winner.
			return storage.HostUnknown, false
		}
		found, foundHookless = entry.host, entry.hookless
	}
	if found == "" {
		return storage.HostUnknown, false
	}
	return found, foundHookless
}

// resolveCaptureHost settles the host attribution for one capture:
// DERIVED-WINS, declared as fallback, explicit unknown when neither exists —
// and the chosen name is NORMALIZED onto the declared vocabulary before it is
// written.
//
// The handshake-derived value is authoritative because the transport saw the
// client name itself; a caller-declared client_info could claim anything, so
// it is honored only when there is nothing derived, and its provenance says
// "declared" so a reader can always tell. When a declared claim loses to the
// derived value, the override is logged so the discarded claim is still
// recorded somewhere. Per ADR-006 the empty case records storage.HostUnknown,
// never a default host: absence is not a value, and a fabricated host is
// indistinguishable from a measured one.
//
// NORMALIZATION does not change the provenance branch — which of derived /
// declared / unknown fires is decided first, on the RAW name, and only the name
// is then closed onto the vocabulary. So a handshake that reported an
// unrecognized client writes host "unknown" with source "derived": the writer
// did look, and a reader can still tell that from the source=unknown case where
// nothing identified itself at all. The raw name is debug-logged rather than
// persisted — no reader needs it, and a second field holding a client-instance
// name would reopen the vocabulary this closes.
func resolveCaptureHost(ctx context.Context, clientInfo json.RawMessage) (host, source string) {
	derived := strings.TrimSpace(clientInfoHost(ctx))
	declared := declaredClientName(clientInfo)
	var raw string
	switch {
	case derived != "":
		if declared != "" && declared != derived {
			slog.Debug("vp_capture_session: caller-declared client_info loses to handshake-derived host",
				"derived", derived, "declared", declared)
		}
		raw, source = derived, storage.HostSourceDerived
	case declared != "":
		raw, source = declared, storage.HostSourceDeclared
	default:
		return storage.HostUnknown, storage.HostSourceUnknown
	}
	host, _ = resolveHostName(raw)
	if host != raw {
		slog.Debug("vp_capture_session: client name normalized onto the declared host vocabulary",
			"raw", raw, "host", host, "host_source", source)
	}
	return host, source
}

// isHooklessClient reports whether host names a known non-Claude MCP client
// that has no SessionEnd hook and therefore needs inline transcript archive
// for durable capture.
//
// It reads the same hostVocabulary table the normalizer does, so it accepts
// either a raw clientInfo.name ("zed-editor") or an already-normalized value
// ("zed") and answers identically — which matters because the capture path now
// hands it a normalized host while its own contract is stated over raw names.
func isHooklessClient(host string) bool {
	_, hookless := resolveHostName(host)
	return hookless
}

// wantInlineTranscriptArchive decides whether this capture should create an
// inline archive pair before WriteSession. Requires empty derived host session
// id and a non-empty transcript, plus either an explicit archive_transcript
// force or a positive hook-less signal (handshake-derived host in the known
// hook-less set). Omit/false does not force; auto still applies on the
// predicate. See Decision (2026-07-28) on capture-defaults-for-hookless-hosts.
func wantInlineTranscriptArchive(force bool, archiveSessionID, transcript, host, hostSource string) bool {
	if archiveSessionID != "" || strings.TrimSpace(transcript) == "" {
		return false
	}
	if force {
		return true
	}
	return hostSource == storage.HostSourceDerived && isHooklessClient(host)
}

// flexStringList unmarshals from either a JSON array of strings or a single JSON
// string. Some MCP clients (Grok's capture shim, observed 2026-07-21) send the
// list-valued capture fields — decisions, files_changed, open_threads — as one
// string rather than an array; before this the strict "type: array" schema
// rejected the whole vp_capture_session call at validation and the session was
// LOST. A lone string is coerced to a one-element list (never split on a guessed
// delimiter); an empty string or null yields an empty list. Its underlying type
// is []string, so it assigns straight into capture.SessionParams.
type flexStringList []string

func (f *flexStringList) UnmarshalJSON(data []byte) error {
	switch trimmed := strings.TrimSpace(string(data)); {
	case trimmed == "" || trimmed == "null":
		*f = nil
	case trimmed[0] == '[':
		var arr []string
		if err := json.Unmarshal(data, &arr); err != nil {
			return err
		}
		*f = arr
	default:
		// A lone JSON string → one-element list; empty string → empty list.
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		if s == "" {
			*f = nil
		} else {
			*f = flexStringList{s}
		}
	}
	return nil
}

type captureSessionParams struct {
	Project      string         `json:"project"`
	Summary      string         `json:"summary"`
	Title        string         `json:"title,omitempty"`
	Tag          string         `json:"tag,omitempty"`
	Model        string         `json:"model,omitempty"`
	Decisions    flexStringList `json:"decisions,omitempty"`
	FilesChanged flexStringList `json:"files_changed,omitempty"`
	OpenThreads  flexStringList `json:"open_threads,omitempty"`
	Transcript   string         `json:"transcript,omitempty"`
	// ArchiveSessionID is accepted for wire compatibility and IGNORED. The
	// handler derives the host session id itself (see hostSessionID) and never
	// trusts a caller-supplied one: the only caller of this tool is the agent,
	// and agents are demonstrably fed WRONG ids in their context (the commit
	// template's bridge session id, a CLAUDE_CODE_SESSION_ID frozen across
	// /clear). The archive linker matches on the stamped id alone, so a wrong
	// id would mis-link ANOTHER session's transcript — the id must be
	// correct-or-absent, never best-effort-possibly-wrong.
	ArchiveSessionID string `json:"archive_session_id,omitempty"`
	// ArchiveAdapter names the adapter to resolve against. Defaults
	// to claude-code when ArchiveSessionID is set and this is empty.
	ArchiveAdapter string `json:"archive_adapter,omitempty"`
	// ArchiveTranscript forces an INLINE transcript archive when the server
	// cannot derive a host session id and Transcript is non-empty. On a
	// derivable host it is a no-op — the SessionEnd hook owns the
	// authoritative archive. Omit/false does not force; the handler still
	// auto-enables for handshake-derived hook-less clients (grok/xai/zed)
	// under the same empty-id + transcript gate. Requires non-empty Transcript.
	ArchiveTranscript bool `json:"archive_transcript,omitempty"`
	// CWD is the working directory for writing a claim sentinel so
	// the SessionEnd hook skips sessions already captured via MCP.
	CWD string `json:"cwd,omitempty"`
	// Enrich opts this capture into an LLM synthesis pass over the
	// transcript (refining summary/decisions/threads/tag) when [enrichment]
	// is enabled in config. Default false: agent-authored notes are already
	// good, so enrichment is opt-in for the MCP path.
	Enrich bool `json:"enrich,omitempty"`
	// SessionKey is the idempotency key of a capture attempt. Pass back the
	// session_key a previous call returned to RETRY that attempt: the note is
	// updated in place instead of duplicated. Omit it for new work.
	SessionKey string `json:"session_key,omitempty"`
	// ClientInfo is a caller-DECLARED client identity, accepted for wire
	// compatibility with hosts that supply it ({"name": ...} in the initialize
	// clientInfo shape; a bare string is tolerated). It NEVER overrides the
	// server's own derivation: the handler reads the host from the initialize
	// handshake's clientInfo on the live session (mcp.ClientInfoFromContext),
	// and that derived value is authoritative — any caller could claim any
	// host, and a declared claim recorded indistinguishably from a measured
	// one is exactly the fabricated-value failure ADR-006 forbids. A declared
	// identity is honored only when no handshake identity exists, and then the
	// note's host_source says "declared" so a reader can tell them apart.
	ClientInfo json.RawMessage `json:"client_info,omitempty"`
}

type captureSessionResult struct {
	Status        string `json:"status"`
	Project       string `json:"project"`
	NotePath      string `json:"note_path"`
	Iteration     int    `json:"iteration"`
	SessionID     string `json:"session_id"`
	FrictionScore int    `json:"friction_score,omitempty"`
	// SessionKey identifies this capture attempt; pass it back to retry.
	SessionKey string `json:"session_key"`
	// Updated is true when this call rewrote an existing note rather than
	// minting a new one.
	Updated bool `json:"updated,omitempty"`
}

// captureIncompleteError renders a partially-lost capture as a machine-parseable
// FAILURE. The note has already landed — capture accumulates rather than throws —
// but something around it did not, and reporting that as `status: ok` is the
// original sin this whole task exists to delete.
//
// It is an ERROR, never a successful result carrying a warning flag, because a
// soft tier is one agents learn to skim past. And the payload is JSON EMBEDDED IN
// THE ERROR STRING rather than a structured body, because there is no structured
// channel on the error path: internal/mcp/tools.go turns a non-nil handler error
// into mcplib.NewToolResultError(err.Error()) and DISCARDS the result body. So
// "isError with a payload" is not representable, and this follows the precedent
// already set by resumeConflictError.
//
// The payload names session_key because that is the whole point: it tells the
// agent how to retry WITHOUT duplicating the note it already wrote.
func captureIncompleteError(result *capture.SessionResult) error {
	lost := make([]string, 0, len(result.Failures))
	adapterMismatch := false
	for _, f := range result.Failures {
		lost = append(lost, f.Stage)
		if f.Stage == capture.StageArchiveAdapter {
			adapterMismatch = true
		}
	}
	remedy := "The session note WAS written and is safe at note_path — do not capture again as if it were lost. " +
		"To retry the parts that failed, call vp_capture_session again with the SAME session_key: " +
		"the existing note is updated in place, never duplicated. If the loss is not retryable " +
		"(e.g. no transcript archive exists for this session), the note stands and you may proceed."
	if adapterMismatch {
		remedy += " archive_adapter_mismatch is not cured by a retry: retrying with the same inputs repeats the mismatch. " +
			"The note stands, and the note-to-transcript link needs repair."
	}
	detail, merr := json.Marshal(map[string]any{
		"captured":    true, // the note DID land — do not blindly re-capture
		"note_path":   result.NotePath,
		"session_id":  result.SessionID,
		"session_key": result.SessionKey,
		"lost":        lost,
		"failures":    result.Failures,
		"remedy":      remedy,
	})
	if merr != nil {
		return fmt.Errorf("capture incomplete: lost %v", lost)
	}
	return fmt.Errorf("capture incomplete: %s", detail)
}

var captureSessionSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"project": {
			"type": "string",
			"description": "Project slug."
		},
		"summary": {
			"type": "string",
			"description": "Session summary (required)."
		},
		"title": {
			"type": "string",
			"description": "Short session title."
		},
		"tag": {
			"type": "string",
			"description": "Session tag (e.g. implementation, debugging, design)."
		},
		"model": {
			"type": "string",
			"description": "LLM model used."
		},
		"decisions": {
			"type": ["array", "string"],
			"items": {"type": "string"},
			"description": "Key decisions made. An array of strings, or a single string (coerced to a one-element list)."
		},
		"files_changed": {
			"type": ["array", "string"],
			"items": {"type": "string"},
			"description": "Files modified. An array of strings, or a single string (coerced to a one-element list)."
		},
		"open_threads": {
			"type": ["array", "string"],
			"items": {"type": "string"},
			"description": "Open items for next session. An array of strings, or a single string (coerced to a one-element list)."
		},
		"transcript": {
			"type": "string",
			"description": "Full session transcript (optional). It is NOT indexed: on a hook-less host it is archived (see archive_transcript) and the pending-archive ingester indexes it from the archive; on a hooked host the SessionEnd hook archives the authoritative transcript."
		},
		"archive_session_id": {
			"type": "string",
			"description": "IGNORED (accepted for wire compatibility). The server derives the host session id itself from the host's live session map and never trusts a caller-supplied one — a wrong id would mis-link another session's transcript. Omit it."
		},
		"archive_adapter": {
			"type": "string",
			"description": "Adapter name for archive lookup (default: claude-code)."
		},
		"archive_transcript": {
			"type": "boolean",
			"description": "Force-archive the supplied transcript as this capture's compressed archive pair, linked to the note at birth. Takes effect ONLY when the server cannot derive a host session id — on a derivable host (Claude Code) it is a no-op, because the hook archives the authoritative host transcript at SessionEnd. When omitted/false, the server still auto-archives for handshake-derived hook-less clients (grok/xai/zed) given a non-empty transcript; unknown or Claude-miss-shaped hosts never auto-on. Requires a non-empty transcript."
		},
		"cwd": {
			"type": "string",
			"description": "Working directory for claim sentinel (optional). When set and the server could derive the host session id, writes a claim so the SessionEnd hook skips re-capturing this session."
		},
		"enrich": {
			"type": "boolean",
			"description": "When true and [enrichment] is enabled in config, run an LLM synthesis pass over the transcript to refine summary/decisions/threads/tag. Default false."
		},
		"session_key": {
			"type": "string",
			"description": "Idempotency key for this capture attempt. RETRY: if a previous call failed with 'capture incomplete', pass back the session_key from its error payload — the existing note is updated in place instead of duplicated. Omit for new work: the server mints a key and returns it."
		}
	},
	"required": ["project", "summary"]
}`)

// CaptureSessionTool returns the MCP tool for vp_capture_session. launch is the
// detached-process launcher used to start the pending-archive ingester after a
// hook-less inline archive is created; a nil launcher spawns nothing (the
// library/test default), so a plain library call never relaunches a binary.
func CaptureSessionTool(vault *storage.Vault, launch detachlaunch.LaunchFunc) mcp.Tool {
	return mcp.Tool{
		Name:     "vp_capture_session",
		Mutating: true,
		Description: "Capture a coding session: write session markdown to the vault, and on a hook-less host optionally archive the supplied transcript. " +
			"The transcript is never indexed on this path — the search index is built from archives by the pending-archive ingester. " +
			"Returns a session_key identifying this capture attempt. If the call fails with 'capture incomplete', the NOTE WAS STILL WRITTEN " +
			"(the error payload carries note_path) — retry by calling again with the SAME session_key, which updates that note in place rather than duplicating it.",
		Schema:  captureSessionSchema,
		Handler: captureSessionHandler(vault, launch),
	}
}

func captureSessionHandler(vault *storage.Vault, launch detachlaunch.LaunchFunc) mcp.HandlerFunc {
	return func(ctx context.Context, params json.RawMessage) (any, error) {
		vault := vaultFromCtx(ctx, vault)
		var p captureSessionParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, fmt.Errorf("parse params: %w", err)
		}
		// Refuse a project the vault has not initialised (or that departed)
		// BEFORE anything is minted or archived: the writers below would each
		// refuse it anyway (projectdir), and a refusal halfway through leaves an
		// archive with no note. The hook skips the same project (hook gate 2c),
		// so nothing captures it until `vp init` has run.
		if p.Project != "" {
			if err := projectdir.RefuseUninitialisedDirAbs(vault.Root, filepath.Join(vault.Root, "Projects", p.Project)); err != nil {
				return nil, err
			}
		}

		sp := capture.SessionParams{
			Project:        p.Project,
			Summary:        p.Summary,
			Title:          p.Title,
			Tag:            p.Tag,
			Model:          p.Model,
			Decisions:      p.Decisions,
			FilesChanged:   p.FilesChanged,
			OpenThreads:    p.OpenThreads,
			Transcript:     p.Transcript,
			ArchiveAdapter: p.ArchiveAdapter,
			CWD:            p.CWD,
			SessionKey:     p.SessionKey,
		}

		// HOST ATTRIBUTION — always set, never defaulted. Derived from the
		// initialize handshake's clientInfo when the transport confirmed it
		// (derived-wins over any caller-declared client_info); the declared
		// identity only as a fallback with its own provenance; an explicit
		// "unknown" when neither exists. See resolveCaptureHost.
		sp.Host, sp.HostSource = resolveCaptureHost(ctx, p.ClientInfo)

		// DERIVE ONLY — p.ArchiveSessionID is deliberately not copied above.
		// The server resolves the host session id from the host's live session
		// map and stamps it with provenance; when it cannot be confirmed the
		// note stays honestly unlinked. Deriving here (not trusting the caller)
		// is what lets the SessionEnd hook find the agent's wrap note and link
		// it to the transcript once the archive exists.
		//
		// Codex has no live session map to read: vp mcp is a child of the
		// SHARED app-server daemon, so the parent pid names the daemon rather
		// than a session and collides across concurrent sessions; the process
		// environment carries no session id; and vp's MCP library parses none
		// from the initialize handshake. Its id arrives instead through the
		// marker the SessionStart hook wrote into the checkout — still derived
		// by the server from an authoritative host payload, still never taken
		// from the caller.
		if sp.Host == storage.HostCodex {
			if dir, err := codexMarkerDir(); err == nil {
				// 🔴 The caller's cwd NEVER widens the glob. It is accepted
				// only when it names the directory this server is already
				// going to read, which makes it informational. filepath.Clean
				// resolves neither symlinks nor relative paths, so both forms
				// fail the comparison and are ignored — the fail-closed
				// direction. Do not "fix" that with EvalSymlinks: it would let
				// an agent point the lookup at another checkout's marker.
				if p.CWD != "" && filepath.Clean(p.CWD) != filepath.Clean(dir) {
					slog.Debug("vp_capture_session: ignoring a cwd argument that is not this server's working directory",
						"arg_cwd", p.CWD, "server_cwd", dir)
				}
				if id, model := codexSessionID(dir); id != "" {
					sp.ArchiveSessionID = id
					sp.ArchiveSessionIDSource = storage.ArchiveIDSourceCodexSessionStart
					// The adapter is part of the derived identity: a Codex
					// SessionStart id names a Codex rollout, whose archive is
					// codex-raw. It overrides any caller archive_adapter, as the
					// caller's id is already ignored; left empty, capture would
					// default it to claude-code and report a mismatch against
					// every codex-raw archive that already exists.
					sp.ArchiveAdapter = archive.CodexRawAdapterName
					// The marker's model is a fallback, never an override: the
					// caller knows which model is answering now, while a marker
					// records what SessionStart saw.
					if sp.Model == "" {
						sp.Model = model
					}
				}
			}
		} else if id := hostSessionID(); id != "" {
			sp.ArchiveSessionID = id
			sp.ArchiveSessionIDSource = storage.ArchiveIDSourceDerived
		}

		// INLINE TRANSCRIPT ARCHIVE — transcript-archive parity for hook-less
		// hosts. Fires when wantInlineTranscriptArchive says so:
		//
		//   - DERIVED-EMPTY GATE: only when the derivation above honestly
		//     failed. On a derivable host (Claude Code) the SessionEnd hook
		//     archives the AUTHORITATIVE host transcript later — never a
		//     competitor for the inline path.
		//   - POSITIVE HOOK-LESS SIGNAL or EXPLICIT FORCE: auto-on requires
		//     handshake-derived host in the known hook-less set (grok/xai/zed).
		//     Empty id alone is NOT enough — that shape is also Claude
		//     derivation-miss, and auto-inlining there dual-notes against
		//     SessionEnd. Explicit archive_transcript:true still forces under
		//     empty-id + transcript for any host (template pin path).
		//   - MINT, NEVER TRUST: the archive id is server-controlled — the
		//     caller's session_key when this is a retry (retries must converge
		//     on the SAME manifest), a fresh uuid otherwise. A minted id is
		//     collision-free by construction, so the mis-link failure the
		//     DERIVE-ONLY block above exists to prevent cannot occur here.
		//   - INLINE ADAPTER, NOT A HOST ADAPTER: the content is the agent's
		//     own rendition of the session, not host ground truth; the manifest
		//     records the mechanism (see archive.InlineAdapterName) and the
		//     host is recorded separately by the note's host provenance.
		//   - CREATE BEFORE WriteSession: the manifest must exist when
		//     WriteSession resolves the archive, so ResolveEntry finds it and
		//     the EXISTING linking machinery writes both link directions at
		//     birth — no new linking code, no deferred loop to close.
		//
		// A Create failure is stashed, never fatal: the note is capture's one
		// irreplaceable output, and a capture that loses the note over a failed
		// archive inverts the priority. The stash joins result.Failures after
		// WriteSession returns, where the accumulation lives.
		//
		// THE ELSE BRANCH IS WHERE THE SILENT LOSS LIVED. When the predicate
		// says no on a derived hook-less host with no derivable session id and
		// no transcript, this capture has no archive and no way to ever get
		// one: the inline path has nothing to write, and there is no SessionEnd
		// hook to write it later. Before this it returned status: ok and said
		// nothing, which is the same "reports success for work it did not do"
		// the adapter mismatch above was already made loud for. See
		// capture.StageTranscriptArchiveUnreachable for why this is NOT the
		// deleted StageArchiveResolve — a missing archive in general is still
		// deferred and still Debug.
		var inlineArchiveFailure *capture.CaptureFailure
		var archiveUnreachable *capture.CaptureFailure
		// inlineArchiveSHA is the source_sha256 of an inline archive created on
		// this call (empty on every path that creates none). It is what the
		// hook-less ingester trigger below passes as --first, so a ledger that
		// trigger creates leaves its own archive out of the baseline set
		// (ADR-014 decision 7; this child's Scope 1). It is a HASH, never a path.
		var inlineArchiveSHA string
		if wantInlineTranscriptArchive(p.ArchiveTranscript, sp.ArchiveSessionID, p.Transcript, sp.Host, sp.HostSource) {
			archiveID := p.SessionKey
			if archiveID == "" {
				// Fresh attempt: mint the id and make it the idempotency key,
				// so the note and its archive pair share one id and a retry
				// converges on both. SessionKeySource records the mint
				// honestly — a handler-minted key must never masquerade as
				// caller-supplied (see capture.SessionParams.SessionKeySource).
				archiveID = uuid.NewString()
				sp.SessionKey = archiveID
				sp.SessionKeySource = storage.KeySourceMinted
			}
			// LOCKING POSTURE: BLOCKING (the CreateOptions zero value). This is
			// the MCP server, which is fail-stop and has a request context — it
			// can afford to wait on a contended manifest, exactly as every other
			// vault writer reached from this surface does. Do not copy this
			// omission onto a path with no timeout; see archive.LockPosture.
			createRes, aerr := archive.Create(archive.CreateOptions{
				Adapter:       archive.InlineAdapterName,
				SessionID:     archiveID,
				SourceContent: []byte(p.Transcript),
				VaultRoot:     vault.Root,
				ProjectSlug:   p.Project,
				SourceCWD:     p.CWD,
			})
			if aerr != nil {
				slog.Warn("vp_capture_session: inline transcript archive failed", "err", aerr)
				inlineArchiveFailure = &capture.CaptureFailure{
					Stage: capture.StageTranscriptArchive,
					Err:   aerr.Error(),
				}
				// sp.ArchiveSessionID stays empty: nothing pretends to link.
			} else {
				sp.ArchiveSessionID = archiveID
				sp.ArchiveSessionIDSource = storage.ArchiveIDSourceInline
				sp.ArchiveAdapter = archive.InlineAdapterName
				// Keep the manifest hash (set on a freshly written archive AND on
				// a dedup/Skipped one) for the ingester trigger's --first.
				if createRes != nil && createRes.Manifest != nil {
					inlineArchiveSHA = createRes.Manifest.SourceSHA256
				}
			}
		} else if sp.HostSource == storage.HostSourceDerived &&
			isHooklessClient(sp.Host) &&
			sp.ArchiveSessionID == "" &&
			strings.TrimSpace(p.Transcript) == "" {
			// All three terms are load-bearing. HostSourceDerived: a DECLARED
			// host could claim anything, and refusing a capture on a caller's
			// own claim is a denial of service the transport never confirmed.
			// Empty ArchiveSessionID: a derived id means a hook DID resolve, so
			// the archive is deferred, not absent. Empty transcript: a non-empty
			// one is archived inline by the branch above and nothing is lost.
			archiveUnreachable = &capture.CaptureFailure{
				Stage: capture.StageTranscriptArchiveUnreachable,
				Err: fmt.Sprintf("host %q was derived as hook-less, so no SessionEnd hook will "+
					"archive this session later, and no transcript was supplied to archive inline: "+
					"this note will never have a transcript archive. Retry with the same session_key "+
					"and the session transcript in `transcript` to archive it alongside the note.", sp.Host),
			}
			slog.Warn("vp_capture_session: transcript archive unreachable",
				"host", sp.Host, "host_source", sp.HostSource)
		}

		// Opt-in LLM enrichment. Resolve an Enricher from config only when the
		// caller asked for it; a nil sp.Enricher leaves the plain-note behavior
		// unchanged. Every failure here is non-fatal — capture proceeds with the
		// agent-authored note and no error is surfaced to the caller.
		if p.Enrich {
			if cfg, cfgErr := vault.LoadConfig(p.Project); cfgErr != nil {
				slog.Warn("vp_capture_session: load config for enrichment failed", "err", cfgErr)
			} else if e, eerr := capture.NewEnricherFromConfig(cfg.Enrichment, vault.Root); eerr != nil {
				slog.Warn("vp_capture_session: enrichment disabled", "err", eerr)
			} else {
				sp.Enricher = e
			}
		}

		result, err := capture.WriteSession(ctx, vault, sp)
		if err != nil {
			// The note itself was not written. Nothing landed, so there is nothing to
			// tell the agent to preserve; this is a plain failure.
			return nil, err
		}

		// The inline-archive loss (if any) joins the accumulation HERE, not at
		// the Create site: result.Failures is where every peripheral loss lands,
		// and the note had to land before there was a result to append to.
		if inlineArchiveFailure != nil {
			result.Failures = append(result.Failures, *inlineArchiveFailure)
		}
		if archiveUnreachable != nil {
			result.Failures = append(result.Failures, *archiveUnreachable)
		}

		// HOOK-LESS CAPTURE TRIGGER (ADR-014 decision 7; this child's Scope 1).
		// The note has landed (WriteSession returned without error). If this call
		// created an inline archive, start the pending-archive ingester as a
		// DETACHED process so the session becomes searchable through that archive,
		// then return at once — capture never embeds. --first carries the
		// archive's source_sha256 (a hash, never a path) so a ledger this trigger
		// creates leaves its own archive out of the baseline set. A launch failure
		// is a warning, never an error: the note is safe, and the `vp mcp` startup
		// backstop or the next trigger ingests the archive later. A nil launcher
		// (the library/test default) spawns nothing.
		if launch != nil && inlineArchiveSHA != "" {
			args := []string{"drain", "archives", "--vault-root", vault.Root, "--project", p.Project, "--first", inlineArchiveSHA}
			logPath := filepath.Join(vault.VaultLocalDir(), "ingester.log")
			if _, lerr := launch("", args, logPath); lerr != nil {
				slog.Warn("vp_capture_session: could not launch the archive ingester",
					"project", p.Project, "error", lerr)
			}
		}

		// Write claim sentinel so the SessionEnd hook skips this session.
		//
		// THIS RUNS BEFORE THE ERROR RETURN BELOW, AND THAT ORDER IS LOAD-BEARING.
		// The note exists at this point, and the claim asserts exactly that: "this
		// session has a note". A partial loss does not make that false. Moving this
		// after the error return — the obvious-looking tidy — would mean every
		// hard-failing capture leaves the session unclaimed, so the SessionEnd hook
		// captures it AGAIN and duplicates the note, over a loss as trivial as a
		// missing archive link.
		//
		// DERIVED IDS ONLY. A claim is keyed by the HOST's session id — the id the
		// SessionEnd hook queries — so only a derived id can ever match one. A
		// minted inline id is one no hook will ever ask about: writing a claim for
		// it would be a sentinel with no reader, and on a hook-less host there is
		// no hook to skip in the first place.
		if p.CWD != "" && sp.ArchiveSessionID != "" && sp.ArchiveSessionIDSource == storage.ArchiveIDSourceDerived {
			claimDir := hook.ClaimDir(p.CWD)
			if claimErr := hook.WriteClaim(claimDir, sp.ArchiveSessionID, result.SessionID); claimErr != nil {
				slog.Warn("vp_capture_session: claim sentinel write failed", "err", claimErr)
				result.Failures = append(result.Failures, capture.CaptureFailure{
					Stage: capture.StageClaimSentinel,
					Err:   claimErr.Error(),
				})
			}
		}

		// THE STATUS STOPS LYING HERE. Any loss is an error the agent can see and
		// act on — never an "ok" for work that was not done.
		if result.Failed() {
			return nil, captureIncompleteError(result)
		}

		return captureSessionResult{
			Status:        result.Status,
			Project:       result.Project,
			NotePath:      result.NotePath,
			Iteration:     result.Iteration,
			SessionID:     result.SessionID,
			FrictionScore: result.FrictionScore,
			SessionKey:    result.SessionKey,
			Updated:       result.Updated,
		}, nil
	}
}
