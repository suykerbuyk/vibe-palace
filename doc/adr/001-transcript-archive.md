# ADR 001: Transcript Archive Format

**Status:** Accepted (2026-04-15); the bidirectional note↔manifest link is
extended by ADR-007 (2026-07-17) — see the note under "Field notes"; amended
2026-09-28 (the `inline` adapter, signing shipped, git-notes and prune not
implemented — see the dated notes in place); 2026-11-20 (`regenerated`, and
repairing an orphaned archive); 2026-12-16 (one live archive per session for
opted-in adapters; `vp archive dedupe`); 2026-12-21 (`claude-code` joins the
session-keyed layout)
**Deciders:** Project owner
**Context:** Vibe-palace Plan 4 — Transcript Archive / Copyright Provenance Ledger

## Context

AI-assisted coding sessions produce code, designs, and intellectual
property. Under current US copyright law — reaffirmed by the Supreme
Court's March 2026 denial of certiorari in *Thaler v. Perlmutter* —
works of purely AI authorship are ineligible for copyright. Human
creative contributions to AI-assisted work remain copyrightable, but
only to the extent they can be **proved**.

Vibe-palace's session notes (markdown in the vault) are authored after
the fact and can be edited at any time. They are suitable as a working
memory. They are **not** suitable as evidentiary records of human
authorship.

Vibe-vault (`vv`) addressed this with `vv archive`: zstd-compressed
raw JSONL transcripts pulled from Claude Code's on-disk session log.
Vibe-palace inherits the need and must define its own archive format
before implementing adapters.

MCP servers observe tool calls, not user/assistant turns. The archive
cannot be produced by the vibe-palace MCP server itself. It must be
produced by **per-IDE adapters** invoked from host-level hooks
(SessionEnd in Claude Code, equivalent in Zed, etc.).

> **Amended 2026-09-28.** The MCP server does produce one kind of archive:
> for hosts with no transcript hook (or when the caller forces it with
> `archive_transcript`), `vp_capture_session` archives a
> caller-supplied `transcript` through the `inline` adapter
> (`internal/archive/inline_adapter.go`, called from
> `internal/tools/session_tools.go`; shipped 2026-07-23). The adapter is named
> for the mechanism, not a host: an inline transcript is the agent's own
> rendition of the session, not host ground truth. Hook-driven adapters remain
> the source of record where a host provides a transcript on disk.

## Decision

### Directory layout

```
<vault>/Projects/<slug>/transcripts/
  YYYY-MM-DD-<session-id>.jsonl.zst      # compressed transcript
  YYYY-MM-DD-<session-id>.manifest.json  # provenance manifest
  YYYY-MM-DD-<session-id>.manifest.json.sig  # optional signature (Phase 6)
```

- One pair of files per `(session_id, adapter)` tuple. Re-runs are
  idempotent no-ops.
- A re-create whose source changed preserves the prior manifest as
  `<...>.manifest.json.<hash12>.bak` and, when it was signed, its signature as
  `<...>.manifest.json.<hash12>.sig.bak` (a signature whose manifest is gone is
  kept as `<...>.manifest.json.<12 hex of the signature>.sig.bak`; a manifest
  that does not parse is kept as a `.bak` named by the hash of its bytes). Both
  names end in `.bak` on purpose: the vault's canonical `.gitignore` covers
  `*.bak` and nothing for `.sig`. A signature never stays beside a manifest it
  does not sign. To verify a preserved pair, put them back under live names
  (`<name>.manifest.json` and `<name>.manifest.json.sig`).
- Date prefix is capture-time UTC for filesystem ordering; the
  authoritative timestamp is inside the manifest.

### Manifest schema (v1)

```json
{
  "schema_version": 1,
  "adapter": "claude-code",
  "adapter_version": "1.0.0",
  "session_id": "abc123...",
  "model": "claude-opus-4-6",
  "turn_count": 47,
  "source_sha256": "e3b0c44...",
  "source_bytes": 184523,
  "compressed_bytes": 18934,
  "git_head": "2869ff5...",
  "project_slug": "vibe-palace",
  "vault_rel_session_note": "Projects/vibe-palace/sessions/2026-04-15-restart.md",
  "captured_at": "2026-04-15T14:32:07Z",
  "captured_by_hostname": "workstation-01",
  "vp_version": "0.X.Y"
}
```

Field notes:

- **`source_sha256`** is the hash of the **pre-compression** JSONL
  byte stream. This is the evidentiary anchor. Post-compression SHAs
  are implementation details — zstd frame headers can vary across
  versions — and would not survive a recompression. The pre-compression
  hash survives extraction, re-examination, and re-archiving.
- **`git_head`** pins the work-in-progress to a point in the repo
  history. Combined with a Phase-7 git-note, this binds the ledger
  to the commit graph.
- **`vault_rel_session_note`** closes the loop with the session
  markdown, which in turn carries an `archive:` frontmatter key
  pointing back to the manifest. Bidirectional traversal.

  > **Superseded/extended by ADR-007.** This ADR describes the *intended*
  > bidirectional link. In practice that loop **regressed at the 2026-06-06
  > capture cutover and stayed broken for six weeks** — 105 of 417 manifests
  > vault-wide carried no `vault_rel_session_note`, and the agent's own wrap
  > note was linked 0/61 times. The link is now closed at SessionEnd (the note
  > carries an `archive_session_id`, derived server-side), the failure class is
  > detected by the vault audit's `archive-roundtrip` dimension, and stranded
  > transcripts are recovered by `vp archive backfill` / `vp archive link`. See
  > **ADR-007: The Vault Audit and the Archive Backfill.**
- **`vp_version`** lets us evolve the manifest schema without breaking
  older archives.

### Idempotency

The tuple `(session_id, adapter)` is the identity key. Calling
`vp archive create --adapter=X --session-id=Y` twice produces the same two
files (amended 2026-09-28: subcommand name — originally written as
`vp archive --adapter=X`); the second call is a no-op if the manifest already exists and
its `source_sha256` matches the current source.

If the source has changed (e.g., Claude Code appended turns to an
ongoing session), the archive is regenerated; the previous manifest
is written beside the new one as `<...>.manifest.json.<prev-hash>.bak`
so no prior ledger entry is destroyed.

### Amendment 2026-12-16: one live archive per session across days, for opted-in adapters

A Codex SessionEnd also fires when the app-server daemon restarts under a live
session, so the same session is archived again, often on a later calendar day. A
day-named archive then duplicated the whole transcript, and a same-day changed
source left a `.bak` manifest naming bytes that no longer existed. For an adapter
that implements the optional `archive.SessionKeyed` interface (initially only
`codex-raw`; `claude-code` joined on 2026-12-21, see below):

1. `Create` first looks for an existing manifest for the same `(adapter,
   session_id)` under ANY day prefix (names matching exactly
   `YYYY-MM-DD-<session>.manifest.json`, confirmed by adapter and session inside the
   manifest; a directory that is absent is "no prior", but any other scan error, an
   exact-name manifest that cannot be read, or one whose recorded session id
   disagrees with its name makes `Create` REFUSE without writing, naming the path
   and the remedy `vp archive repair-manifest`: attribution is never guessed).
   If the newest by `captured_at` equals the source sha, the call is a
   no-op (`Skipped`) at that path. The day prefix of an archive is the day the
   session was FIRST archived; the authoritative timestamp stays in the manifest.
   Legacy day-named archives stay readable and this amendment migrates nothing;
   removing duplicates is a separate, operator-gated cleanup. The lookup, lock,
   re-lookup under the lock sequence retries at most three times and never holds
   two locks (ADR-003). Two writers creating a brand-new session either side of
   local midnight remain a documented residual.
2. When the source changed, the prior archive is replaced in place WITHOUT a `.bak`
   only when the new source is a proven superset of it: the prior manifest is
   parseable and unsigned, its `source_bytes` is not negative and its
   `source_sha256` is well formed, and `sha256(new_source[:prior.source_bytes]) ==
   prior.source_sha256`, computed in the pass that already hashes the source. It is
   never inferred from the adapter, append-only behaviour or version-control history.
3. Otherwise (shrunk, rewritten or compacted source, a negative or malformed prior,
   a signed prior) the new archive is first STAGED in
   a disposable `<blob>.stage.new` and checked against the size ceiling and the
   source-stability check, so a refusal leaves the vault unchanged. `*.new` is a
   canonical `.gitignore` line, so an ignored stage is invisible to tidy; it is
   removed on every failure path, and a stale one is removed under the lock before
   any early Skip. Only then is the old pair preserved: the blob as
   `<base>.jsonl.zst.<H12>.bak`, `H12` being the first 12 hex characters of the
   SHA-256 of the live blob file's own bytes (hashed while it streams into the
   backup; the full digest if the short name is held by a file whose bytes do not
   match, which is never overwritten); the manifest, as a COPY so a live manifest
   always exists, named by the same rule from the SHA-256 of the manifest file's own
   bytes, `<base>.manifest.json.<H12>.bak` (so a source version seen twice, A, B, A,
   C, keeps both A manifests: an existing file with the same hash counts as present,
   one with a different hash is never overwritten and the full digest names the
   copy). When the live blob is already absent (an orphan manifest) no blob is
   preserved, only the manifest, and `CreateResult.NoBlobPreserved` says so; it is
   not a complete prior-pair backup. The staged blob is then installed atomically
   and the new manifest written, carrying `vault_rel_session_note` forward when the
   caller supplies none. Every `.bak` names bytes that exist. In a crash state the
   manifest backup and the blob backup may not pair by name; no bytes are lost, and
   `vp archive verify` confirms a restored pair. A signed prior keeps the rename
   arm for its manifest and signature (named as in the 2026-11-20 text, with a
   content-derived name when its `source_sha256` is malformed).
4. Other adapters are unchanged: a changed source still preserves only the prior
   manifest as `<...>.manifest.json.<hash12>.bak`, as in the text above.

No manifest field is added, so `ManifestSchemaVersion`, `RequiredDataFormat` and the
MCP surface version are unchanged.

### Amendment 2026-12-21: claude-code joins the session-keyed layout

The layout of the 2026-12-16 amendment now also covers `claude-code`, which
implements `archive.SessionKeyed` too. A Claude Code session resumed on a later
day, or a PreCompact followed by a later SessionEnd, keeps ONE live archive at
the first-day path instead of a full growth version per day. `inline` and `zed`
are unchanged: they keep the day-named layout of the original text, and `inline`
in particular is excluded because its bytes are an agent's own rendition of the
session, not host ground truth. Two rules apply to every session-keyed adapter:

1. A proven-superset replace is STAGED like the backup arm: the new blob is
   compressed to `<blob>.stage.new` and the source-stability check runs while the
   live pair is untouched; only then is the staged blob installed atomically. A
   refusal (source changed during compression, over the ceiling) leaves the prior
   blob and manifest byte-for-byte as they were. A successful superset replace
   still leaves no `.bak`.
2. Archive names carry no adapter, so `Create` REFUSES, writing nothing, when the
   manifest already at its target path belongs to a different adapter (for example
   a same-day `inline` and `claude-code` archive of one session id).

The hook takes the manifest lock non-blocking, so a capture that finds the lock
held refuses and is not retried: best-effort under contention, never a partial
write. Nothing is migrated; `vp archive dedupe` (which already covers claude-code)
removes the older per-day archives.

### Amendment 2026-12-16: removing redundant archives of one session

Under the earlier per-day naming, and for any adapter that still re-archives,
one session can own several archives. `vp archive dedupe` (CLI only) removes an
older archive only when hashing the blobs proves its source bytes equal, or a
byte prefix of, the newest archive's; manifests' claims are never trusted. Each
removal requires the files be committed and clean, reached by direct paths, and
present on every remote's live tip (or the operator passes
`--allow-local-history`). Notes naming a removed archive are re-pointed first.
Removals are committed locally per project and never pushed. `.bak` files are
reported, not deleted. If a compaction capture lands after the last check and
before the commit, the run exits non-zero with the removal commit and the exact
recovery command rather than auto-restoring; a crash in that window is the
documented residual, recoverable from git history.

### Amendment 2026-11-20: `regenerated`, and repairing an orphaned archive

An archive is written in two steps: the `.jsonl.zst`, then the manifest. A
process killed between them leaves an orphan (a valid zst, no manifest). The
manifest field set above stays frozen; this amendment adds ONE optional field,
`regenerated`, and one operator command, `vp archive repair-manifest` (MCP:
`vp_archive_repair_manifest`).

- `regenerated` is absent from every ordinary manifest (`omitempty`), so
  `ManifestSchemaVersion` stays 1. It is present only on a manifest written by
  repair and records `at`, `by_hostname`, `by_vp_version`, a `bases` map naming
  where each non-byte-derived claim came from (`session_id` and `project_slug`:
  filename/path; `adapter`: operator-supplied; `adapter_version`: the inspecting
  version at repair time; `captured_at`: operator-supplied) and `unrecoverable`
  (`git_head`, `captured_by_hostname`, `vp_version`, `vault_rel_session_note`
  are left empty because only the capture hook knew them).
- Byte-derived fields (`source_sha256` of the decompressed bytes, `source_bytes`,
  `compressed_bytes`, the inspected turn data) are recomputed from the existing
  zst. The zst is never opened for writing; its bytes and mtime are untouched.
- `--adapter` and `--captured-at` are required operator claims: the adapter
  cannot be derived from bytes (claude-code, inline and zed share one shape) and
  file mtime is never used as `captured_at`. An offset `--captured-at` is stored in UTC.
- Repair takes the same per-manifest lock key as `Create`, refuses an archive
  younger than `storage.TranscriptPairGrace`, re-checks under the lock and never
  overwrites an existing manifest (no `.bak` arm), and refuses an orphan that has a
  `.sig` beside it but no manifest (an anomaly; listed as not repairable), so its
  rollback can only remove what it wrote. On a signing failure it removes the
  manifest it wrote so a retry is possible, and reports any removal that failed.
- **Rollout rule: do not repair until every host, hooks included, runs v11 or
  later.** A pre-v11 binary's link path rewrites the manifest through a struct
  that lacks `regenerated` and would silently drop it (a hook warns on a newer
  surface stamp but continues). `MCPSurfaceVersion` moved 10 to 11 for this reason.
  This is documented, not gated.
- `LinkSessionNote` keeps a signed manifest signed (task
  `link-session-note-rewrites-a-signed-manifest-without-re-signing`): when a
  `.sig` sits beside the manifest it re-signs under the same lock, using the
  manifest's own project's `[archive]` configuration; if that configuration or key
  is unusable it refuses and writes nothing; if re-signing fails it restores the
  previous manifest and signature byte for byte. `vp vault rename` supports a project
  that holds signed manifests: it proves the signing key usable with a throwaway
  sign and verify before anything is written, then re-signs every moved manifest
  through the same write core (`writeManifestBytes`), one bounded per-manifest lock
  on the destination path at a time, inside the vault commit lock (a strictly leaf
  key, ADR-003). Limits: the rename signs non-interactively, so a
  passphrase-protected key refuses at plan time, and a capture writing into the
  moving tree mid-rename races as it always did. The capture paths (hook, MCP,
  Codex) still never sign; that is a separate task,
  `signing-policy-for-capture-paths-and-signed-project-rename`.

### Compression

zstd, default level. Rationale: ~10:1 ratio on JSONL (observed in
vv), streaming decompression, ubiquitous tooling, well-understood
long-term stability. We deliberately avoid chained or custom
compression — a future forensic examiner must be able to unpack the
archive with stock tools.

### Signing (Phase 6, forward reference)

Detached signature over the manifest (not the compressed transcript —
the manifest already pins the transcript via `source_sha256`). Stored
as `<...>.manifest.json.sig`. Supports gpg and ssh-sig. Without this,
manifest tampering is undetectable; with it, the ledger becomes
attributable rather than merely timestamped.

> **Amended 2026-09-28: implemented.** Signing shipped with the first archive
> implementation (`internal/archive/sign.go`, modes `ssh` and `gpg`). It is
> configured by the `[archive]` keys `sign_mode`, `sign_key`, `sign_namespace`,
> `allowed_signers` and `signer_identity` (`internal/storage/config.go`), and
> `vp archive verify` checks the signature when one is present and
> `allowed_signers` / `signer_identity` are both configured; otherwise it
> reports the signature as unchecked, not failed (`internal/archive/verify.go`).

### Git-notes anchoring (Phase 7, forward reference)

On each archive, `git notes add -m "archive: <manifest-sha256>"` on
the current HEAD. Binds the ledger to the commit graph — forging
provenance requires rewriting history, which is detectable.

> **Amended 2026-09-28: not implemented (as of v8.2.0).** No code writes git
> notes; the manifest's `git_head` field is the only binding to the commit
> graph.

## Consequences

**Positive:**

- Evidentiary record of human↔AI turns, hashed pre-compression for
  durability.
- IDE-agnostic format; Claude Code and Zed adapters (and future ones)
  produce identical manifest shapes. (Amended 2026-09-28: a third adapter,
  `inline`, archives caller-supplied content — see the note under Context;
  `vp archive create --help` lists the adapters.)
- Bidirectional links between session markdown and archives make
  human auditing straightforward.
- Schema-versioned for forward compatibility.

**Negative / trade-offs:**

- Storage: full raw transcripts are large. Mitigated by zstd (~10:1)
  and a future `vp archive prune` subcommand (not implemented as of v8.2.0;
  `vp archive --help` lists the subcommands). For the copyright use
  case, retention is the point — pruning is user-initiated.
- The archive is only as trustworthy as the hook chain. A hostile
  local environment could suppress SessionEnd. Out of scope for this
  ADR; addressed partially by Phases 6–7.
- Adding adapters for new IDEs is ongoing work. The format is stable
  precisely so that adapter churn doesn't invalidate old archives.

## Alternatives considered

- **Compress the manifest + transcript as a single tarball.** Rejected:
  forensic tooling expects atomic files; having the manifest directly
  readable (JSON on disk) is more useful than requiring a tar extract
  before any query.
- **Hash the compressed bytes instead of the source.** Rejected: zstd
  frame headers vary across versions; a re-compression would break
  verification even when the underlying transcript is unchanged.
- **Store only a pointer into the IDE's own log directory.** Rejected:
  IDE log directories are ephemeral, host-specific, and not under
  version control; the whole point is to capture the record into the
  user's vault.
- **Sign the compressed bytes instead of the manifest.** Rejected:
  signing the manifest (which pins the source hash) is equivalent in
  security and lets us re-compress without re-signing.

## References

- *Thaler v. Perlmutter*, SCOTUS cert. denied March 2026:
  https://www.mayerbrown.com/en/insights/publications/2026/03/supreme-court-denies-review-in-ai-authorship-case
- Vibe-vault archive format: `vv archive` command (prior art).
- Task plan: `<vault>/Projects/vibe-palace/tasks/transcript-archive-ledger.md`
  (reached via the MCP task tools; the `agentctx/` segment named in the
  original draft of this ADR no longer exists in the vibe-palace layout)
