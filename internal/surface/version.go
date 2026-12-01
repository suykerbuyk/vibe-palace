// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package surface tracks the MCP tool-surface version stamped into a vault on
// every successful schema-bearing vault write. The stamp ("<dir>/.surface") is
// a TOML record that lets a future verifier detect a vault written by a newer
// client and refuse to write incompatible data over it.
//
// surface is a LEAF package: it imports only the standard library and
// BurntSushi/toml. It deliberately does NOT import internal/storage (whose
// path helpers are (*Vault) methods) — doing so would create the import cycle
// storage -> atomicfile -> surface -> storage. ResolveStampDir therefore
// reimplements the vault-layout mapping as pure string logic.
package surface

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
)

// MCPSurfaceVersion is the current MCP tool-surface schema version. It is a
// hand-bumped monotonic integer. Bump it whenever the MCP tool surface changes
// in a way that affects what gets written into the vault, so older binaries
// gate against vaults written by newer ones.
//
// It is ALSO half of the release-tag scheme, as of ADR-011 (2026-09-15): a
// bump here means the next cut git tag's MAJOR component must equal this
// value, and its MINOR component must equal RequiredDataFormat
// (internal/surface/format.go) — giving
// v<MCPSurfaceVersion>.<RequiredDataFormat>.<build> going forward, enforced
// by the `.github/workflows/release.yml` CI guard (and, as a local
// convenience only, `make release`) and reported by `vp check --check
// release-version`. Tags cut before ADR-011 (e.g. v5.0.0) predate this
// scheme and are grandfathered, not violations — see ADR-011 Decision 5.
//
// Baseline 1: fresh for vibe-palace (NOT inherited from vibe-vault's counter).
// Bumped 1->2 once the vault-portability epic's write-path changes landed and
// every host ran the surface-v1 binary: the KG triple-filename migration and
// the armed data-format axis changed what gets written into the vault, so an
// older binary must gate against a vault a v2 host has written.
//
// Bumped 2->3 (2026-09-05). Five distinct on-disk shapes moved while the
// counter stood still. Each is something a v2 binary either never writes or
// cannot read, so a v2 host must gate against a vault a v3 host has touched:
//
//   - SESSION-NOTE FRONTMATTER GAINED KEYS. `host` and `host_source` (1963057),
//     then `entrypoint` (9ad131b). SessionMeta is yaml.Marshal'd straight to
//     disk, so these are new lines in every note a v3 binary writes, and
//     c894fc0 then changed the VALUE vocabulary so one client writes different
//     bytes than it did a week earlier.
//   - A NEW ARTIFACT WITH NO v2 READER: palace/<project>/ingested-archives.jsonl
//     (c46f6be). A v2 binary neither emits it nor knows to skip what it records.
//   - CreateTask EMITS AN UNCONDITIONAL `## Context` (b22fd8a), so every task
//     file written from there forward carries a section a v2 binary never
//     produced; d55c96b then rewrote the existing ones to match.
//   - Audits/baseline.json GAINED `measured` (b621a18). This one is the sharpest,
//     because it is silent in the WRITE direction: a v2 binary parses the file
//     and ignores the key, then drops the whole block on its next
//     `vp audit vault --accept` with no error.
//   - EVERY DATE-STAMPED VAULT FILENAME MOVED FROM UTC TO THE WRITER'S LOCAL
//     ZONE (182be37) — session notes, transcript stems, manifests, audit
//     reports. Two binaries in different zones disagree about a file's NAME,
//     which no content check can reconcile after the fact.
//
// Bumped 3->4 (2026-09-10). What a binary does to vault Templates/ changed,
// and ADR-008 requires the gate for "any change to what/where instruction
// files are written":
//
//   - A v4 `vp config sync` NEVER OVERWRITES A TEMPLATES/ FILE, never writes the
//     prune's .bak, re-hashes a mirror before pruning it, and before committing
//     a prune checks HEAD's blob — restoring the committed copy from HEAD when it
//     is operator content instead of committing its deletion.
//   - A v3 binary on a lagging host does the opposite, and that was REPRODUCED
//     ACROSS TWO HOSTS: its --yes (or `o`) overwrites an override a v4 host keeps,
//     its next sync — answerless or not — prunes the result, and its prune
//     commit pushes the deletion of the operator's override to every host. A v4
//     host cannot defend against that by its own behaviour; only the gate stops
//     the v3 binary, and it does: `vp config sync`, `vp commands upgrade`,
//     `vp skills upgrade` and `vp init` are all mutates()-gated — true of v4
//     binaries; from v5 the upgrade commands write nothing under Templates/
//     and are ungated, and the destructive template verbs are `vp commands
//     reset` / `vp skills reset`, which are gated.
//
// Two further write-shape changes landed inside the v3 fleet and strengthen the
// case, because each is something a pre-change binary mishandles on its NEXT
// write:
//
//   - Audits/baseline.json GAINED `prior_accepted` (50b0f24). Silent in the WRITE
//     direction exactly like `measured`: a binary without the field parses the
//     file, ignores the key, and drops the whole record on its next
//     `vp audit vault --accept` — the history that makes a re-acceptance refuse.
//   - DECISION DRAWERS (39bc8e3, then ba64fce's filed_at and discriminated
//     source_ref, and e02b514's backfill) are filed into the palace `decisions`
//     room, which the room classifier cannot name. A binary from before 39bc8e3
//     scores every one as a 100% mismatch, and its `vp audit rooms --apply` would
//     MoveDrawer them all out of the room the palace query prunes to. 39bc8e3
//     ruled "no surface bump" on the Drawer JSON shape alone; the hazard is the
//     old binary's MOVE, which only the gate prevents.
//
// The floor rises at an upgraded host's first stamped write — any task write
// stamps Projects/<p>/.surface, which commitTaskWrite stages and pushes — and a
// lagging host meets it on its next pull. Rollout: `make install` on every host,
// then restart every AI harness on it (a running v3 `vp mcp` is refused
// mid-session once the host's own hooks stamp v4). A lagging host that runs
// `vp config sync` BEFORE it pulls the stamp, and VP_SURFACE_GATE=warn, still
// run the v3 chain; never use the escape hatch for `vp config sync`, `vp
// commands reset` / `vp skills reset`, or — on a host still running a v4 or
// older binary — the upgrade commands.
//
// Bumped 4->5 (2026-09-11). What a binary does to vault Templates/ changed
// again (upgrade-overwrite-resets-vault-template-overrides), and ADR-008's
// trigger — "any change to what/where instruction files are written" — is met
// literally: the upgrade commands stop writing Templates/, and a reset removes
// a file instead of writing one.
//
//   - A v5 `vp commands upgrade` / `vp skills upgrade` NEVER WRITES OR REMOVES
//     A TEMPLATES/ FILE, in any mode. Resetting an override is an explicit,
//     named `vp commands reset` / `vp skills reset`: it REMOVES the file instead
//     of writing the embedded bytes, keeps a content-addressed backup
//     (<file>.<sha12>.bak) that is never overwritten, and commits the removal
//     locally on the vault's own repository.
//   - A v4 binary on a lagging host runs `vp commands upgrade --overwrite` — its
//     documented non-TTY path, and where its own refusal text and the vp_check
//     remedies send agents — and that REPLACES EVERY OVERRIDE A v5 HOST KEEPS
//     with the embedded bytes: no backup for commands, one overwritable .bak for
//     skills. A v5 host cannot defend against that by its own behaviour. It is
//     the 3->4 shape exactly — an old binary destroys what the new one keeps,
//     and only the gate stops it: a v4 binary's upgrade commands are
//     mutates()-gated, so once it sees a v5 stamp it refuses them (exit 2).
//
// Operator decision (2026-09-11): bump. The v4 rollout was still open, so hosts
// upgrade once, straight to v5, and the marginal stranding cost is about nil.
// Considered and declined: not bumping, which would leave lagging v4 hosts able
// to reset what v5 hosts keep.
//
// The re-derivation, run over 26ead15..this change with the three queries
// below, found no other write-shape change: the first two return nothing, and
// the third (read, not grepped) lists no commit. Named and REJECTED on
// inspection: 1f3bb62 rewords the Projects/<slug>/{commands,skills}/README.md
// stubs vp writes only when absent — prose no reader parses — and this change's
// own epic-orchestrator SKILL.md edit is an embedded template body, which vp
// never writes into a vault.
//
// A RESET ITSELF STAMPS NOTHING: a removal is unstamped (vaultfs.RemoveNoLock)
// and ResolveStampDir skips a *.bak. The floor rises with an upgraded host's
// first STAMPED write — any task write stamps Projects/<p>/.surface, which
// commitTaskWrite stages — and a lagging host meets it once it has pulled that.
// Rollout: `make install` on every host, then restart every AI harness on it (a
// running v4 `vp mcp` is refused once the host's own hooks stamp v5). The
// residual windows: a lagging host that runs `vp commands upgrade --overwrite`
// before it pulls the stamp, and VP_SURFACE_GATE=warn.
//
// Kept at 5 (2026-09-11, operator) by
// template-provenance-manifest-retires-the-host-local-lock — decided by
// hazard, not by the letter of ADR-008. What a binary does to vault Templates/
// changed again: provenance is a frozen shipped-version manifest instead of the
// host-local templates.lock, which is retired (no longer read or written, and
// removed when untracked and un-ignored on a vault that is its own repository);
// an earlier shipped version and a CRLF mirror are pruned with no backup; a
// pending removal of vp-shipped bytes is committed; the keep/.new prompt and
// its .new sidecar are gone. ADR-008's letter ("any change to what/where
// instruction files are written") reads as "bump"; the review's independent
// pass read it that way, and the divergence is recorded. The rule above, and
// the 3->4 and 4->5 precedent — an OLD binary destroys what the new one keeps,
// and only the gate stops it — find no hazard:
//
//   - A v5 binary removes only its own embedded copy or its lock baselines —
//     vp-built bytes either way. It never overwrites, never resets without a
//     name, and verifies against HEAD and every remote tip before a removal.
//   - Every state this binary leaves is one v5 produces and reads itself: an
//     absent file, a committed deletion, a removed untracked host-local lock,
//     or an untouched tracked or ignored one. A v5 host that loses its
//     untracked lock re-adopts and re-prompts (and keeps): churn, never loss.
//   - The hazards that remain — earlier-version and CRLF pruning — are this
//     binary's own policy, which no gate can stop.
//   - Removals stamp nothing, so a bump would not even take effect on its own.
//   - Recorded residual, not a gate: once a later release edits a
//     post-boundary built-in, a lagging v5 host prunes an unedited copy of the
//     version it embeds, which this binary's successor keeps as operator
//     content — vp-shipped bytes, the documented "edit before syncing" misfire.
//
// The three queries below, re-run over 2c4ef40..this change, return nothing
// and list no commit.
//
// 🔴 RE-DERIVE THIS LIST, DO NOT EXTEND IT BY MEMORY. The commits above were
// each confirmed against their diffs, and three plausible-sounding candidates
// were REJECTED on inspection: e4f0f16 (archive-manifest serialisation) is
// locking only and changes no bytes, 0bfbf3a touches internal/storage/drawers.go
// but changes no drawer write shape, and ba79454's internal/storage/tasks.go
// half is a detector, not a writer. A commit that touches a writer is not a
// commit that changes what the writer writes. The queries that find the real
// ones:
//
//	git log -S'yaml:"' -- internal/storage/sessions.go
//	git log -S'json:"' -- internal/vaultaudit/baseline.go internal/archive/manifest.go
//	git log -- internal/storage/drawers.go internal/capture/
//
// The third is read, not grepped: a drawer-writing change can alter what an old
// binary does to the vault (39bc8e3) without touching a struct tag, which is why
// neither of the first two queries found it.
//
// and the audit dimension set is vaultaudit.DimensionNames() in internal/vaultaudit/audit.go
// — never a count written down here, which is the claim 9b19134 deleted from two
// documents for rotting.
//
// Bumped 5->6 (2026-09-15). Three coupled write-shape changes landed together,
// batched into one bump rather than three — same "multiple shapes, one bump"
// precedent as 2->3 and the 3->4 in-fleet additions:
//
//   - OPEN, EXTENSIBLE HEADER PARSER (board-reporting-open-header-schema,
//     landed e847892/4818b0e, ADR-011 Decision 1). isHeaderFieldLine
//     recognizes any well-formed "**Field:** value" line, not a closed
//     four-name list; an unrecognized field is preserved verbatim on rewrite.
//     A v5 binary's OWN write path still uses the closed four-field
//     headerBlock — it does not know how to preserve an extension field
//     (DataFormat, CreateTime, ModTime, SupersededBy) it cannot parse as
//     header, so a v5 write against a file a v6 binary has already touched
//     risks silently dropping one.
//   - WIDENED STATUS VOCABULARY (board-reporting-status-vocabulary-rename,
//     landed 47ac25d/af9c4e2/a30cc9b). validStatuses gained planning/reviewed
//     and retired->done. A v5 binary's update_status still validates against
//     its OWN four-value enum — it cannot write planning/reviewed, and its
//     own error path would refuse a status transition on a task already in
//     one of the new states.
//   - CreateTime/ModTime HEADER FIELDS (board-reporting-createtime-modtime-fields,
//     landed c401163/f9cb71b; idempotency of the header-spacing migration
//     restored separately by board-reporting-header-spacing-schema-aware-fix,
//     5ab1593/180d707). Stamped server-side on every mutating action from a
//     v6 binary forward; a v5 write simply never stamps them — a silent
//     write-shape disagreement vp board's readers depend on not happening.
//
// Two further write-shape changes landed in the same window, unrelated to
// board reporting, found by re-running the standing re-derivation queries
// below over 2c4ef40..this change rather than trusting a plan draft's own
// three-item list at face value — folded into this same bump rather than
// reserved for a later one, matching the 3->4 bump's own "found more since
// the plan was written" precedent:
//
//   - SESSION-NOTE FRONTMATTER GAINED THREE MORE KEYS (b8b6a5d).
//     SearchSummary/SearchSummaryAt/SearchSummaryModel join SessionMeta,
//     yaml.Marshal'd straight to disk exactly like the 2->3 bump's first
//     bullet — new lines in every note a v6 binary's summarization drain
//     writes.
//   - A NEW ARTIFACT WITH NO v5 READER: palace/<project>/iteration-summaries/
//     <n>.json (d203ff8's IterationSummaryFile). Same shape as the 2->3
//     bump's ingested-archives.jsonl — a v5 binary neither emits it nor knows
//     to skip what it records.
//
// Named and REJECTED on inspection: internal/jobqueue's durability hardening
// (fa03265) and the summarization queue infrastructure itself (d2f5f4d) —
// both are HOST-LOCAL (summarize.QueueDir), never vault-resident, so neither
// is a vault write-shape change the surface gate has any business seeing.
//
// Rollout: `make install` on every host, then restart every AI harness on it
// (a running v5 `vp mcp` is refused mid-session once the host's own hooks
// stamp v6). The floor rises at the first v6 stamped write anywhere in the
// vault — ordinary task-mutation traffic, not a special migration step for
// THIS axis.
//
// Bumped 6->7 (2026-09-21, operator ruling Q1 on
// move-per-project-config-out-of-the-shared-vault). The per-project vault
// config, Projects/<slug>/config.toml, is retired: a v7 binary never reads it
// (the layer-3 config decode is gone), never creates it (vp init, the
// VaultProject reconciler and `vp config upgrade --project` no longer write
// it), and no longer counts it as a project marker. The one-shot `vp migrate
// project-configs --apply` then deletes the tracked copies in one commit. The
// hazard is the 3->4 and 4->5 shape — an OLD binary undoes what the new one
// removed, and only the gate stops it:
//
//   - A v6 binary RE-CREATES the file. Its vp init and `vp config sync` run the
//     VaultProject reconciler, which writes Projects/<slug>/config.toml for
//     every project it sees, so a lagging host puts back, as vault dirt every
//     other host then syncs, exactly what the retirement committed away.
//   - A v6 binary still READS it, as layer 3 above the host global config, so
//     the same vault gives a v6 host and a v7 host different scoring, rooms,
//     search and summarization settings for one project, silently.
//   - The retirement's own precondition depends on this bump: --apply refuses
//     until a surface-7 stamp is committed in HEAD, or at every remote's tip,
//     so no host that could re-create the files can still write the vault.
//
// The three queries below, re-run over 1fd3b3d..this change, find no further
// write-shape change: the first two return nothing; the third lists 6dd7641
// (readers only: ListEntities becomes skip-and-report, and a result struct
// gains skipped_notes — nothing written to the vault changes) and 78cffad
// (marshalSessionFile normalises a first line that yaml.v3 could not
// round-trip; every field written is the one a v6 binary writes, so a v6
// binary reads a v7 note unchanged). Both were read, and both are REJECTED.
//
// Rollout: `make install` on every host, then restart every AI harness on it.
// The floor rises at the first v7 stamped write anywhere in the vault; run the
// retirement only after that stamp has been pushed and pulled everywhere.
//
// Bumped 7->8 (2026-09-28, operator decision on
// lc-u16-bump-mcp-surface-for-the-lifecycle-commands). The project lifecycle
// commands (vp vault init, copy, project delete, clone --bind) and the
// departure records they write changed what a vault holds, and — the reason
// the gate must enforce the upgrade — only a v8 binary refuses to write into
// a departed project:
//
//   - DEPARTURE RECORDS, Audits/departures/<p>.json (5284734, then e43cb65):
//     a v7 binary from before 5284734 never reads them at all, and every v7
//     binary misreads kind `deleted` and ignores `generation`, `copy_commit`
//     and `footprint`.
//   - THE RECORD WINS OVER THE DIRECTORY, and only lifecycle commands may
//     write a record (dfb010c). A v7 binary lets a stale session re-create a
//     moved project's tree — the directory won there — and its raw file tools
//     can forge or remove a record: after the quantum split a lagging host
//     would write qa-metabuild-system back into the personal vault and its
//     next wrap would publish it. Only the gate stops that binary.
//   - A NEW TRACKED FILE, .vibe-palace/remotes.toml (642efb2), written by vp
//     vault init and read by vp vault clone; a v7 binary neither writes nor
//     knows it.
//   - commit-log.anchor NOW TRAVELS WITH ITS PROJECT (ac51907): it names the
//     project repository's commit, so a copy carries it; a v7 split drops it.
//   - LIFECYCLE COMMITS carry Vp-Copy-*, Vp-Delete-* and Vp-Run trailers that
//     the delete's copy check and the redo's adoption read.
//
// The three standing queries above, re-run over ad544b1..this change, return
// nothing. The data format does NOT move: nothing already on disk needs
// migrating, record fields are optional (Parse accepts unknown fields), and an
// older binary already reads kind `deleted` as malformed-but-departed. The
// next release tag is therefore v10.2.0 (v<MCPSurfaceVersion>.<RequiredDataFormat>.<build>,
// build restarting at 0 on a new surface/format pair).
//
// Rollout: `make install` on every host, then restart every AI harness on it,
// BEFORE the quantum split (run-sheet step B1, which this bump turns from a
// request into an enforced rule). The floor rises at the first v8 stamped
// write anywhere in the vault.
//
// 🔴 A BUMP STRANDS EVERY HOST THAT HAS NOT RUN `make install`, vault-wide and
// at once: CheckCompatible takes the MAX across every stamp, so the first v3
// write anywhere raises the floor for everybody. That is the intended effect,
// and it is why the remediation text in IncompatibleError.Error() below is a
// TESTED contract rather than a convenience — a stranded host has to be able to
// read its way out. `vp check --check writer-identity` derives how many hosts
// that is; do not record the number here.
//
// Bumped 8->9 (2026-10-05, U9) for the supported in-vault rename: `vp vault
// rename` / vp_vault_rename and the `renamed` departure record join the gated
// surface. Bumped 9->10 (2026-10-05, operator decision on U12) for the ROSTER
// SHRINK: the one-shot `vp migrate project-slug` and the vp_vault_split /
// vp_vault_merge tools are retired, so a v10 binary serves a strictly smaller
// tool set. The data format does NOT move on either bump — no on-disk shape
// changes, record fields stay optional — so RequiredDataFormat is unchanged and
// the tag convention keeps its `.2` middle component.
//
// Bumped 10->11 (2026-11-20) for `vp archive repair-manifest` /
// vp_archive_repair_manifest: a repaired transcript manifest carries a NEW optional
// key, `regenerated`, which records that the manifest is not an original. The
// hazard is the one the 2->3 entry names ("silent in the WRITE direction"): an
// older binary reads a manifest into a Manifest type without the key, and
// LinkSessionNote writes it back WITHOUT it, with no error. The gate stops the
// surface-gated writers; it does NOT stop an older HOOK (hooks warn only on a newer
// stamp and continue), so the rule that goes with this bump is operational: do not
// run repair until every host, hooks included, runs surface 11 or later. The data
// format does NOT move (the field is optional and additive, ManifestSchemaVersion
// stays 1), so RequiredDataFormat is unchanged and the next release tag is
// v11.<RequiredDataFormat>.0.
//
// Bumped 11->12 (2026-11-29) for the vault identity (ADR-018 Decisions 1 and 2):
// `.vibe-palace/vault.toml` gains an immutable `id` and a shared `name`, minted at
// `vp vault init` and by the reconciler's create branch, and back-filled onto an
// existing vault by `vp vault id --backfill`. The hazard is the one the 10->11
// entry names, "silent in the WRITE direction": every writer of the manifest
// re-encodes it from a struct, so a binary that does not model `id`/`name` drops
// them with no error. The gate protects only where CheckCompatible scans
// (Projects/*, palace/*, Templates, Audits), and nothing maps vault.toml to a
// stamp, so the bump alone stamps nothing on an existing vault: the backfill writes
// its own `Audits/.surface` at this version, FIRST, then the id (StampThenIdentify),
// in one published commit. The gate stops the surface-gated writers; it does NOT
// stop an older HOOK (hooks warn only on a newer stamp and continue), and no hook
// writes vault.toml. The data format does NOT move (no data encoding changes, the
// keys are additive), so RequiredDataFormat is unchanged and the next release tag
// is v12.<RequiredDataFormat>.0.
//
// Rollout: install this release on EVERY host and restart every AI harness BEFORE
// the first backfill. The first write by a v12 binary anywhere raises the floor for
// every v11 binary vault-wide, exactly as every earlier bump did.
const MCPSurfaceVersion int = 12

// Stamp models the on-disk .surface TOML file recording the latest writer.
type Stamp struct {
	Surface     int    `toml:"surface"`
	LastWriter  string `toml:"last_writer,omitempty"`
	LastWriteAt string `toml:"last_write_at,omitempty"`
}

// stampFilename is the per-directory record relative to a stamp directory.
const stampFilename = ".surface"

// vaultGitignoreName is the vault-root .gitignore, which ResolveStampDir
// excludes by exact vault-relative path. See the exclusion block there.
const vaultGitignoreName = ".gitignore"

// ReadStamp reads the .surface file from stampDir.
//
// A missing file returns Stamp{Surface: 0}, nil. Malformed TOML returns a
// wrapped error.
func ReadStamp(stampDir string) (Stamp, error) {
	path := filepath.Join(stampDir, stampFilename)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Stamp{Surface: 0}, nil
		}
		return Stamp{}, fmt.Errorf("read .surface: %w", err)
	}
	var s Stamp
	if err := toml.Unmarshal(data, &s); err != nil {
		return Stamp{}, fmt.Errorf("parse .surface: %w", err)
	}
	return s, nil
}

// WriteStamp atomically writes <stampDir>/.surface with a surface-only stamp
// (the emitted file is exactly "surface = N\n").
//
// Byte-stable per version: WriteStamp is a no-op when an existing stamp is
// already at a surface version >= the requested version, so the file is never
// rewritten once it exists at the current version. This keeps the tracked stamp
// byte-identical across writers and vault writes, eliminating merge churn.
//
// The writerFingerprint parameter is retained for signature compatibility with
// callers but is no longer persisted. The provenance fields (LastWriter,
// LastWriteAt) remain on the Stamp struct solely so ReadStamp can decode legacy
// on-disk stamps that still contain them.
//
// The .surface file is written via a direct temp-file + rename rather than
// internal/atomicfile.Write — surface must not import atomicfile (which imports
// surface to stamp on vault writes), so it keeps a private minimal copy here.
func WriteStamp(stampDir string, version int, writerFingerprint string) error {
	existing, err := ReadStamp(stampDir)
	if err != nil {
		return err
	}
	if existing.Surface >= version {
		return nil
	}

	if err := os.MkdirAll(stampDir, 0o755); err != nil {
		return fmt.Errorf("create stamp dir: %w", err)
	}

	s := Stamp{Surface: version}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(s); err != nil {
		return fmt.Errorf("encode .surface: %w", err)
	}

	path := filepath.Join(stampDir, stampFilename)
	if err := writeStampFileAtomic(path, buf.Bytes()); err != nil {
		return fmt.Errorf("write .surface: %w", err)
	}
	return nil
}

// writeStampFileAtomic writes data to path via temp-file + rename in the same
// directory (safe cross-rename), with 0o644 perms.
func writeStampFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".vp-surface-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmp.Name()
	removeTemp := true
	defer func() {
		if removeTemp {
			os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("chmod temp: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	removeTemp = false
	return nil
}

// stampedDirs caches stamp directories already written in this process. Because
// MCPSurfaceVersion is a process constant, a directory needs stamping at most
// once per process — this bounds bulk paths (e.g. migrate writing tens of
// thousands of drawers/entities/triples, all mapping to one palace/<p>/.surface)
// to a single write instead of one per append. Side effect: last_write_at
// reflects the first write of the process, not the last (acceptable for
// best-effort provenance metadata).
var stampedDirs sync.Map // map[string]struct{}

// StampForPath resolves the stamp directory for a successful vault write at
// writePath under vaultPath and stamps it with MCPSurfaceVersion. It is the
// single entry point callers (internal/atomicfile and the append-style writers)
// use as a best-effort side effect after a write.
//
// Returns nil (no-op) when the write is outside the vault, under an excluded
// path (.local/.git/.bak/.surface, or the vault-root .gitignore), or already
// stamped this process. Stamp errors are returned for the caller to log;
// callers must NOT fail the primary write on a stamp error.
func StampForPath(vaultPath, writePath string) error {
	stampDir, err := ResolveStampDir(vaultPath, writePath)
	if err != nil {
		return err
	}
	if stampDir == "" {
		return nil
	}
	// The under-test vault-write tripwire used to sit here. It now sits at the
	// first statement of both write funnels (atomicfile.writeAtomic and
	// storage.appendUnderLock), where it runs before every refusal and before
	// any filesystem effect — here it ran after the rename, after MkdirAll, and
	// only for the path classes ResolveStampDir accepts.
	if _, done := stampedDirs.Load(stampDir); done {
		return nil
	}
	if err := WriteStamp(stampDir, MCPSurfaceVersion, WriterFingerprint(vaultPath)); err != nil {
		return err
	}
	stampedDirs.Store(stampDir, struct{}{})
	return nil
}

// unrecognizedTopWarn keys a sync.Once per unrecognized top-level directory so
// the stderr warning fires at most once per process per name.
var (
	unrecognizedTopWarnMu sync.Mutex
	unrecognizedTopWarn   = map[string]*sync.Once{}
)

// ResolveStampDir maps a vault write target (writePath) under vaultPath to the
// directory whose .surface file should be touched.
//
// Returns ("", nil) when:
//   - writePath is outside vaultPath (host-local write)
//   - writePath is under an excluded segment: .local (machine-local),
//     .git, or has a .bak / .surface basename (non-schema / self)
//   - writePath is exactly <vault>/.gitignore (non-schema; see below)
//   - writePath is under vaultPath but the top-level dir is not
//     Projects / palace / Templates / Audits (a stderr warning fires once per
//     process per top-level name)
//
// Recognized layouts (vibe-palace; note: NO agentctx/ subdir, unlike vv):
//   - <vault>/Projects/<p>/...   → <vault>/Projects/<p>
//   - <vault>/palace/<p>/...     → <vault>/palace/<p>   (excluding .local/)
//   - <vault>/Templates/...      → <vault>/Templates
//   - <vault>/Audits/...         → <vault>/Audits       (vault-global audit output)
//
// Any root added here MUST also be added to CheckCompatible's glob list, or the
// stamp is written and never read.
func ResolveStampDir(vaultPath, writePath string) (string, error) {
	if vaultPath == "" {
		return "", nil
	}
	absVault, err := filepath.Abs(vaultPath)
	if err != nil {
		return "", fmt.Errorf("abs vault path: %w", err)
	}
	absWrite, err := filepath.Abs(writePath)
	if err != nil {
		return "", fmt.Errorf("abs write path: %w", err)
	}
	rel, err := filepath.Rel(absVault, absWrite)
	if err != nil {
		// Different volumes / unrelated paths — host-local write.
		return "", nil
	}
	if rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		// Outside the vault — host-local write, no stamp, no warning.
		return "", nil
	}

	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) == 0 || parts[0] == "" {
		return "", nil
	}

	// Excluded segments / basenames — non-schema writes are not stamped.
	base := parts[len(parts)-1]
	if strings.HasSuffix(base, ".bak") || base == stampFilename {
		return "", nil
	}
	for _, seg := range parts {
		if seg == ".local" || seg == ".git" {
			return "", nil
		}
	}
	// The vault-root .gitignore is git hygiene, not schema content: no reader
	// parses it against a surface version, so there is nothing to stamp. The
	// Vault reconciler tops it up through storage.LockedUpdate, which reaches
	// atomicfile.Write and so asks for a stamp; without this exclusion that
	// deliberate write fell through to the unrecognized-top warning below,
	// whose value is that it fires only for writes nobody planned for.
	//
	// Matched by EXACT vault-relative path, one segment. A .gitignore anywhere
	// else keeps the rule for its location: stamped under a recognized root,
	// warned about under an unrecognized one.
	if len(parts) == 1 && parts[0] == vaultGitignoreName {
		return "", nil
	}
	// .vibe-palace/remotes.toml is the vault's record of its own remotes
	// (`vp vault init`, read by `vp vault clone`): vault metadata beside
	// vault.toml, not schema content, so nothing to stamp and nothing to warn
	// about. Matched by exact path.
	if len(parts) == 2 && parts[0] == ".vibe-palace" && parts[1] == "remotes.toml" {
		return "", nil
	}

	top := parts[0]
	switch top {
	case "Projects":
		if len(parts) < 2 || parts[1] == "" {
			return "", nil
		}
		return filepath.Join(absVault, "Projects", parts[1]), nil
	case "palace":
		if len(parts) < 2 || parts[1] == "" {
			return "", nil
		}
		return filepath.Join(absVault, "palace", parts[1]), nil
	case "Templates":
		return filepath.Join(absVault, "Templates"), nil
	case "Audits":
		// Vault-global audit output. Stamped like Templates (one stamp for the
		// whole root, not one per subdir) because the reports are not
		// project-scoped -- the thing being audited is the vault.
		return filepath.Join(absVault, "Audits"), nil
	default:
		// Vault-relative but unrecognized — warn once per top-level name.
		warnUnrecognizedTopOnce(top, writePath)
		return "", nil
	}
}

// StampPath returns the vault-relative path of the .surface stamp a write to
// writePath will touch, or "" when that write is stamped nowhere.
//
// It exists so a caller that has to NAME the files a write dirties — an operator
// instruction to commit them, say — does not have to join ResolveStampDir with a
// literal ".surface" and thereby own a second copy of the stamp filename.
func StampPath(vaultPath, writePath string) (string, error) {
	dir, err := ResolveStampDir(vaultPath, writePath)
	if err != nil || dir == "" {
		return "", err
	}
	absVault, err := filepath.Abs(vaultPath)
	if err != nil {
		return "", fmt.Errorf("abs vault path: %w", err)
	}
	rel, err := filepath.Rel(absVault, filepath.Join(dir, stampFilename))
	if err != nil {
		return "", fmt.Errorf("relativize stamp path: %w", err)
	}
	return filepath.ToSlash(rel), nil
}

// warnUnrecognizedTopOnce emits the unrecognized-vault-path warning for the
// given top-level directory at most once per process.
func warnUnrecognizedTopOnce(top, writePath string) {
	unrecognizedTopWarnMu.Lock()
	once, ok := unrecognizedTopWarn[top]
	if !ok {
		once = &sync.Once{}
		unrecognizedTopWarn[top] = once
	}
	unrecognizedTopWarnMu.Unlock()
	once.Do(func() {
		fmt.Fprintf(os.Stderr, "vp: warning — vault write at unrecognized path %q (no .surface stamp)\n", writePath)
	})
}

// WriterFingerprint returns an 8-hex-char prefix of sha256(hostname+vaultPath).
// The raw hostname is never written to the vault.
func WriterFingerprint(vaultPath string) string {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	sum := sha256.Sum256([]byte(host + vaultPath))
	return hex.EncodeToString(sum[:])[:8]
}

// IncompatibleError is returned by CheckCompatible when a vault stamp's surface
// version exceeds MCPSurfaceVersion.
type IncompatibleError struct {
	BinarySurface int
	VaultSurface  int
	StampDir      string // worst (highest) stamp's directory

	// LastWriter is LEGACY-ONLY and is empty for every stamp a current binary
	// wrote: WriteStamp persists Surface alone, so this is populated only when
	// CheckCompatible decoded an older on-disk stamp that still carried the
	// field. Error() renders its line only when it is non-empty.
	LastWriter string
}

// Remediation returns the way out, one line per element, and it is THE ONLY
// PLACE THIS PROSE EXISTS.
//
// # Why a method and not a constant
//
// A stranded host's only route back is TEXT. It cannot pull its way out — pulling
// raises the vault floor further, and the fix is a new binary, not new vault
// content — and the MCP server it is talking to is the thing that is out of date.
// So every consumer of an IncompatibleError owes the operator these lines, and the
// consumers that re-rendered them from the struct fields instead were shipping
// messages that are accurate, well-formed, and useless.
//
// The prose used to live in two independently maintained copies (here and a
// hand-written literal in internal/check/surface.go) and THEY HAD ALREADY
// DRIFTED: `action:` became `Upgrade:`, `<original-command>` became `<command>`,
// and the framing line was dropped entirely. Nothing pinned the copy, so nothing
// noticed. One source of prose makes that divergence structurally impossible —
// which is the half of the problem a method can actually solve. The other half
// (a consumer that simply declines to call it) is not expressible in Go and is
// enforced by internal/sourceaudit's surface-remediation rule instead.
//
// # The indentation contract
//
// Lines carry their RELATIVE indentation and no leading margin. Error() adds a
// uniform four-space margin to each; a list consumer (check.Result.Details,
// vp_surface_check's details[], the bootstrap alert) takes them as-is. That is
// what lets Error()'s rendered bytes stay unchanged while the same strings serve
// a JSON array.
//
// Three tests hold this down, and it is worth naming which does what, because
// this comment previously credited TestStrandedHostCanReadItsWayOut with pinning
// the rendered bytes and that test asserts SUBSTRINGS. Under substrings alone the
// last-writer margin could go from four spaces to eight with the whole suite
// green:
//
//   - TestErrorRendersExactBytes pins the rendered BYTES for both LastWriter states —
//     the populated one that renders the line, and the empty one that omits it.
//   - TestRemediationContentIsPinned pins the CONTENT of these lines, stated
//     independently — every other assertion in the repo derives its expectation
//     from this function and so would not notice a deleted line.
//   - TestRemediationIsErrorsOnlyProseSource pins the RELATIONSHIP: Error()'s tail
//     is exactly these lines under the margin, and nothing else.
func (e *IncompatibleError) Remediation() []string {
	return []string{
		"action:    cd ~/code/vibe-palace && git pull && make install",
		"if you cannot upgrade right now (deploy host, network outage):",
		"   VP_SURFACE_GATE=warn <original-command>   (proceed at risk)",
	}
}

// Error renders the standard remediation message.
//
// 🔴 THE RENDERED BYTES ARE A PINNED CONTRACT. Remediation() was extracted from
// this function ADDITIVELY: the header line and the four-space margin below
// reproduce what this rendered before the extraction, byte for byte, and
// TestErrorRendersExactBytes pins exactly that — including this margin, which no
// substring assertion can see. Change the tail by changing Remediation(), never
// by re-inlining it here.
//
// # Why the last-writer line is conditional
//
// It renders only when LastWriter is populated, which no stamp written by a
// current binary can be: WriteStamp persists Surface alone (see its comment), so
// the field survives only to decode LEGACY on-disk stamps that still carry it.
// Rendering it unconditionally meant substituting "unknown" — one of five lines
// that was guaranteed content-free on every mismatch a current vault can
// produce, and that the next reader would take for real provenance. Omitting it
// is not the same as deleting it: a legacy stamp still decodes, and its writer
// is still worth naming when triaging which host raised the floor.
func (e *IncompatibleError) Error() string {
	var msg strings.Builder
	fmt.Fprintf(&msg, "vp: this binary supports MCP surface v%d; vault target '%s' is at v%d",
		e.BinarySurface, e.StampDir, e.VaultSurface)
	if e.LastWriter != "" {
		fmt.Fprintf(&msg, "\n    last writer: %s (best-effort, not enforced)", e.LastWriter)
	}
	for _, line := range e.Remediation() {
		msg.WriteString("\n    ")
		msg.WriteString(line)
	}
	return msg.String()
}

// ErrNoVault is returned by CheckCompatible when vaultPath is empty — no vault
// was configured, or none was carried in the caller's context. It is a distinct
// condition from VaultUnreachableError: "nobody said where the vault is" is a
// normal state for a read on a host that has not run `vp init`, whereas a
// configured-but-absent vault is always wrong. Callers that cannot proceed
// without a vault (every mutating path) must refuse on it; read-only paths may
// ignore it.
var ErrNoVault = errors.New("vp: no vault configured (empty vault path)")

// VaultUnreachableError is returned by CheckCompatible when vaultPath is
// non-empty but cannot be stat'd — the configured vault root is absent,
// deleted out from under a running server, or unreadable. Unlike an
// IncompatibleError this is NOT a "proceed at risk" condition: there is nothing
// to write to, so VP_SURFACE_GATE=warn does not bypass it (see gate.go).
type VaultUnreachableError struct {
	Path string
	Err  error
}

func (e *VaultUnreachableError) Error() string {
	return fmt.Sprintf(
		"vp: configured vault root '%s' is unreachable: %v\n"+
			"    the vault may have been moved, deleted, or unmounted since this process started\n"+
			"    action:    check vault_path in ~/.config/vibe-palace/config.toml, then restart the MCP server",
		e.Path, e.Err,
	)
}

func (e *VaultUnreachableError) Unwrap() error { return e.Err }

// CheckCompatible scans known stamp targets under vaultPath and returns a
// non-nil *IncompatibleError if any stamp's surface > MCPSurfaceVersion (i.e.,
// the vault was written by a newer binary than this one).
//
// A vault it cannot reach is reported, never swallowed: an empty vaultPath
// returns ErrNoVault and an un-stat-able one returns *VaultUnreachableError.
// Both were previously folded into a nil return ("best-effort; gates proceed"),
// which let gateIfMutating admit a mutating tool with no vault in context at
// all, and let a write proceed against a vault root that had been deleted.
// Distinguishing the two lets each caller decide: mutating paths refuse on
// both, read-only paths may tolerate ErrNoVault.
func CheckCompatible(vaultPath string) error {
	return checkCompatibleAs(vaultPath, MCPSurfaceVersion)
}

// checkCompatibleAs is CheckCompatible parameterized on the surface version of
// the binary doing the check. CheckCompatible passes MCPSurfaceVersion; it is
// the only production caller. The parameter is the test seam the migration's
// gating rows use: a test stamps a vault at MCPSurfaceVersion and asserts
// checkCompatibleAs(vault, MCPSurfaceVersion-1) refuses it, which is exactly how
// a one-older binary would be gated out of a vault the migration (or a v9+
// `vp vault init`) stamped, without that older binary having to exist.
//
// Keeping the parameter OUT of production (every real caller is pinned to
// MCPSurfaceVersion) is deliberate: a binarySurface below the constant is a test
// condition, never a running state.
func checkCompatibleAs(vaultPath string, binarySurface int) error {
	if vaultPath == "" {
		return ErrNoVault
	}
	if _, err := os.Stat(vaultPath); err != nil {
		return &VaultUnreachableError{Path: vaultPath, Err: err}
	}

	maxSurface, worstDir, worstWriter := scanMaxStamp(vaultPath)

	if maxSurface > binarySurface {
		return &IncompatibleError{
			BinarySurface: binarySurface,
			VaultSurface:  maxSurface,
			StampDir:      worstDir,
			LastWriter:    worstWriter,
		}
	}
	return nil
}

// stampScanPatterns is every root ResolveStampDir can return. A stamp this scan
// does not read is a stamp that gates nothing: the vault's version floor would
// ignore it, and an older binary would be told `pass` for a vault only a newer
// one can safely write. It is the ONE list: CheckCompatible and MaxStampSurface
// both read it.
func stampScanPatterns(vaultPath string) []string {
	return []string{
		filepath.Join(vaultPath, "Projects", "*", stampFilename),
		filepath.Join(vaultPath, "palace", "*", stampFilename),
		filepath.Join(vaultPath, "Templates", stampFilename),
		filepath.Join(vaultPath, "Audits", stampFilename),
	}
}

// scanMaxStamp returns the highest surface any stamp under vaultPath records,
// the directory that holds it and its last writer. Malformed stamps are not
// gating events and are skipped.
func scanMaxStamp(vaultPath string) (maxSurface int, worstDir, worstWriter string) {
	for _, pat := range stampScanPatterns(vaultPath) {
		matches, err := filepath.Glob(pat)
		if err != nil {
			continue
		}
		for _, m := range matches {
			stampDir := filepath.Dir(m)
			s, err := ReadStamp(stampDir)
			if err != nil {
				continue
			}
			if s.Surface > maxSurface {
				maxSurface = s.Surface
				worstDir = stampDir
				worstWriter = s.LastWriter
			}
		}
	}
	return maxSurface, worstDir, worstWriter
}

// IdentityFloorSurface is the surface at which vault ids exist (ADR-018). `vp
// init` back-fills an id only into a vault already stamped at or above it: every
// older binary is then already refused writes by CheckCompatible, so the
// back-fill strands no host. It is deliberately NOT MCPSurfaceVersion, which
// moves.
const IdentityFloorSurface = 12

// MaxStampSurface returns the highest surface recorded by any stamp the vault
// scan reads (the same roots CheckCompatible reads). 0 means no stamp.
func MaxStampSurface(vaultPath string) (int, error) {
	if vaultPath == "" {
		return 0, ErrNoVault
	}
	if _, err := os.Stat(vaultPath); err != nil {
		return 0, &VaultUnreachableError{Path: vaultPath, Err: err}
	}
	m, _, _ := scanMaxStamp(vaultPath)
	return m, nil
}
