# ADR 018: Vault Identity and the Host Vault Registry

**Status:** Accepted (2026-11-28)
**Deciders:** Project owner
**Context:** Epic `host-vault-registry`; decision task `adr-018-host-vault-registry-and-vault-identity`.
The operator approved the five rulings recorded under *Operator rulings* and the defaults under
*Decided by source* on 2026-11-28 ("With regards to the rulings, I agree with all of your defaults."),
and authorised drafting this ADR ("Yes, proceed with ADR-018"). This ADR **records** them; it does not
reopen them. It was scoped by a read-only pass over `main` at `9e85068` and reviewed twice by codex
(two rounds, no blocker, nine follow-ons all folded into the epic's tasks). It amends
[ADR-012](012-vault-resolution-precedence-and-host-project-bindings.md) and
[ADR-013](013-vault-project-lifecycle-and-departure-records.md); see *What this amends*. Nothing here
is implemented yet: each Decision names the epic task that delivers it.

## Context

A host can bind projects to several vaults, and nothing in vp knows which vaults exist. The set of vaults a
host uses is the union of the global `vault_path` and the distinct values of `[project_vaults]`
(`internal/storage/project_vaults.go:57-125`, `internal/storage/resolve.go:409`); no code computes it.
Vaults are identified three weak ways:

- by **path** (`sameVaultRoot`, which compares resolved paths only);
- by **git remote string** (a departure record's `to`, `internal/departure/departure.go:82`, and the
  bind-time check that a destination "equals a remote of the target"), which is why `vp config bind`
  refuses when two hosts name the same quantum vault by its github and its gitlab clone;
- by **nothing**: the Phase A cross-vault ID table in `cross-project-provider-consumer-epics` hand-lists
  remotes per label.

The operator's proposal (2026-11-28) was that the host config track every vault the user interacts with,
so vp can keep track of them and move projects between them.

Source facts the decisions rest on:

- `.vibe-palace/vault.toml` holds `format` and the optional `authored_only` marker
  (`internal/surface/format.go`, `VaultManifest`). Readers ignore unknown keys. Every writer goes through
  `ManifestBytes` (`format.go:272`), a STRUCT encode, so a binary that does not model a key drops it
  (`WriteFormat`, `internal/storage/authored_only_migration.go:674`, `internal/storage/vault_init.go:389`).
- `CheckCompatible` scans only `Projects/*`, `palace/*`, `Templates` and `Audits` stamp files
  (`internal/surface/version.go:844-849`), and `ResolveStampDir` does not map `.vibe-palace/vault.toml` to a
  stamp (`version.go:597-627`). Raising `MCPSurfaceVersion` stamps nothing on an existing vault by itself.
  `vp vault init` already stamps `Audits/.surface` at creation (`internal/storage/vault_init.go:358-399`).
- Older binaries decode the global config with `toml.DecodeFile` into `tomlConfig`
  (`internal/storage/config.go:448-458`), which ignores unknown tables, and refuse only a higher MAJOR
  (`config.go:567-582`). They read `Config.VaultPath` (`config.go:174`) and fail if it is absent.
- `boundVaultRoot` refuses a non-absolute `[project_vaults]` value (`project_vaults.go:143-168`).
- `vp hook` falls back to the global vault for any resolution error other than `ErrVaultBindingRejected`
  or `ErrHostConfigUnreadable` (`cmd/vp/cmd_hook.go:107-136`); Codex SessionEnd propagates the error
  (`internal/codexhook/session_end.go:125-134`, sentinel test at `:156`).
- A departure record is written by constructing a fresh typed `departure.Record` from the caller's arguments
  (`RecordDepartureForDelete` and its sibling, `internal/storage/departures.go:54-65`, `:90-101`; the one
  encode path is `writeDeparture`, `:178-215`) and `Record.Encode` marshals that struct
  (`internal/departure/departure.go:190-200`). A record is read with `json.Unmarshal` (`departure.go:236`),
  which ignores unknown fields, but a writer that predates a field never carries it, so a reader's tolerance
  does not protect a field from an older WRITER.

## Decision

**1. A vault has an identity stored in the vault: `id` and `name` in `.vibe-palace/vault.toml`.**
`id` is random, minted once at `vp vault init`, and immutable. `name` is a shared, advisory,
human-readable handle, changed only by an explicit command. `ManifestBytes` round-trips unknown keys
(decode into a map as well as the struct), so a later additive field cannot be erased by this binary's
successors. Adding `id`/`name` is **not** a data-format bump: the format axis answers "is the data encoded
the old or the new way" (a READ hazard, fires when the vault is BEHIND the binary), and no data encoding
changes. `RequiredDataFormat` stays 2.
*Why:* `id` is the only identity that survives a clone, a move on disk, a remote rename and the
github-versus-gitlab dual clones; it replaces three weak identities. A `name` in the vault, not the
registry, is what a cross-vault ID needs, because that name must be the same on every host.
*Delivered by:* `vault-manifest-id-and-name` (R1).

**2. The backfill of an existing vault is explicit, manual and windowed, and writes its own surface stamp.**
`vp vault id` writes a v12 `Audits/.surface` stamp FIRST and then the id, in ONE published commit, and
refuses if the stamp write fails. `MCPSurfaceVersion` goes to 12; release tag `v12.2.x`. It is rehearsed on a
remote-stripped copy before any live run, and runs only after every host has installed v12 and restarted its
harnesses.
*Why:* the surface gate protects only where it scans (Context). Without the stamp a v11 binary is told
`pass` for an id-bearing vault and its struct writers can erase the id. The hazard is an old WRITER erasing
keys, which is the surface axis, not the format axis (ADR-010). The window is operator-ruled (Operator
ruling 3) and follows the standing rule that a live-vault migration is manual and rehearsed first.
*Delivered by:* R1.

*Amendment, 2026-12-01 (operator ruling, task `vp-init-converges-vault-identity-and-registration`).* For the
`vp init` path ONLY, init may back-fill a vault's identity itself, through R1's `BackfillVaultIdentity` and every
one of its safeguards, when the vault is already stamped at surface 12 or later and the operator passes
`--vault-name` (a shared, permanent name is never guessed; an id-bearing vault is never renamed). Below that
surface init does not back-fill: it reports an Info row, exits 0, and names the manual procedure (`vp vault id
--backfill`); this is not a refusal. `vp vault id --backfill` is unchanged, and hooks never back-fill. This amends operator
ruling 3 ("explicit, manual, windowed") for the init path only.

*Amendment (task `vault-register-adopt-id`).* A second, narrower entry to the same writer exists: `vp vault register
<path> --adopt-id` fills a MISSING id with the registry's cached id, by path, in one published commit. It adds no
writer: it is the backfill with the id supplied (a distinct marker command and `adopt=<id>` in the digest keep a
pending backfill and a pending adopt from resuming each other), it requires evidence in the vault's own history
that the id lived there, and it never writes the host config.

*Amendment (task `backfill-refuses-over-a-cached-registry-id`).* The backfill and `vp init` refuse to mint an id for a
vault whose path is a registry entry that caches one (a guard in the backfill's plan, which dry run, real run and init
all pass through, plus init's preflight); the refusal writes nothing and points at `vp vault register <path> --adopt-id`.
An entry that caches no id, or no entry, leaves the backfill unchanged. There is no override: unregister the entry first.

*Amendment (task `identity-digest-binds-publish-destinations`).* The `--expect` digest of the backfill and the adopt also binds
WHERE the commit is published: each remote's effective fetch and push URL(s), after `url`, `pushurl`, `insteadOf` and
`pushInsteadOf` (layout `vault-id/2`; a vault with no remote, a rehearsal, keeps `vault-id/1`). A tip says what a remote holds,
not where `git push <remote>` goes, so an edited `url` or `pushurl` with an unchanged tip is now refused. A destination holding a
literal control character is refused before it is hashed, so the digest's encoding stays unambiguous.

**3. The host config becomes a registry: `[vaults.<label>]`.**
Each entry has `path` and a cached `id`, verified at open: a path that now holds a different id is refused
(a swapped mount, the same posture as ADR-012's stale-binding refusal). One entry is the default. The
`<label>` is a **host-local** key that defaults to the vault's `name`. `vault_path` stays as a **written
mirror** of the default entry until the label floor (Decision 12): the registry writer keeps it equal to the
default's path, and if both exist and disagree, resolution refuses (fail closed). The global config schema
goes 1.2 to 1.3.
*Why:* older binaries read `vault_path`, so removing it is a total outage for them; they ignore unknown
tables and refuse only a higher major, so a minor bump is safe. A host-local label can differ between
operators and hosts without a commit.
*Delivered by:* `host-vault-registry-read-side` (R2), `vault-register-and-explicit-registry-writes` (R3).

**4. Per id, one path is primary; every other path is a mirror, and a mirror is never a target.**
A second path with an existing id is registered only with `--mirror`. A mirror is never a routing target,
never a write target, never the default, and never a binding target. `vp vault list` shows each clone's head
and ahead/behind; divergence (the same slug present in primary and mirror with different heads) is a
`vp check` row. A slug present only in a mirror is **refused**, not routed to the default. Selecting a mirror
by label or path (`--vault`) refuses for every write.
*Why:* two clones of one vault can diverge, so counting ids chooses a logical vault without choosing a
physical tree. Routing a mirror-only slug to the default would scaffold a duplicate project. This is the
mirror policy the operator approved (Operator rulings 2 and 5).
*Delivered by:* R2 (list and checks), R3 (`--mirror`, no mirror as default or binding), `route-through-the-
registry` (R4, routing), `global-vault-selector-flag` (R8, the write refusal).

**5. No vault reference lives in any tracked project file.**
The tracked `.vibe-palace.toml` stays identity only (ADR-012 Decision 2): no label, no name, no id. The
per-checkout pointer to a vault is the gitignored `.vibe-palace/local.toml` (`vault = "<label>"`, tier 1,
co-located with the identity marker). Per-host project bindings stay in the host config.
*Why:* whether a project lives in a given vault is a fact about one operator's host, not about the project;
a tracked label drifts exactly as a tracked path did (ADR-012 Decision 2 and its 2026-10-25 structural
split), and in a public repository such as pveforge a label like `quantum` names a private vault. A vault
`id` in the tracked file would not leak but would be useless to any other operator, whose vault has a
different id (Operator ruling 1).
*Delivered by:* `label-valued-bindings-and-local-vault-key` (R5).
*Amendment, 2026-12-01 (operator ruling, R5 plan v2).* `local.toml` carries BOTH keys on a converted checkout:
`vault_path` (the absolute path, for binaries that predate labels) and `vault = "<label>"` (for binaries that
resolve labels). This deviates from the text above, which names `vault` alone. The reason is that an older
binary silently ignores an unknown `vault` key and would fall through to tier 2 or the default vault, which is
a wrong-vault write, not a refusal. Keeping the `vault_path` line makes the older binary resolve the same
vault. A resolver that sees both keys requires them to name the same root and refuses with
`ErrVaultBindingRejected` when they disagree. A `vault` key in a git-tracked identity marker always refuses.

**6. Discovery is a verifier and a placer over primaries; it is never the primary resolver.**
The effective set of vaults is **derived in memory** (Decision 7). Discovery is built ONCE into the startup
snapshot by a readdir of `Projects/` and `Audits/departures/` of each primary vault. It never opens a stack,
never runs git, and never runs in a hook (hooks keep resolving from cwd alone, tiers 1-3, O(1)). An
unreachable vault is marked unavailable without bricking startup; a request that can only be served there
fails with that cause. For an unbound slug: exactly one primary vault holds it and no departure record names
it, route there; none, the default vault (a new project); more than one, refuse and ask for a binding; a
slug held only by a mirror, refuse. A stored binding remains authoritative and is the disambiguator.
`vp vault where <slug>` reports the answer. `vp check` rows report binding-versus-data disagreement and a
slug present in two vaults. **A new unbound project** (no primary holds it) on a host with **two or more
registered vaults** is placed in the default vault, as ruled 2026-11-28, and `vp check` reports a **warning
row** naming the project and the default vault, so a project meant for another vault is noticed rather than
silently scaffolded; the host is not refused. *Acceptance:* R4 includes a test that creates an unbound project
on a two-vault host and asserts both the placement in the default vault and the warning row.
*Why:* presence is not intent. `chimera` lives in the quantum vault though ruled personal; a discovery-first
resolver would make that misplacement self-confirming, and a stray write could change routing. Departure
records win over a directory (`departure.Find`, ADR-013 Decision 6). ADR-012 amendment 2026-10-23 section 2
forbids a live re-read, so discovery is as fresh as the bindings (a project created elsewhere after startup is
invisible until reload). ADR-014 keeps derived indexes inside each vault, project-scoped, and the standing
no-cold-op ruling on quantum projects means discovery must not call `StackFor`.
*Delivered by:* R4.

**7. The registry is derived in memory; only explicit writers persist it.**
The effective registry is computed from explicit `[vaults.*]`, plus `vault_path` as the default entry (label
`default`, or the vault's `name`), plus every distinct `[project_vaults]` path (label from `name`, else the
directory's basename). It is persisted only by an explicit writer: `vp vault register`, `vp vault list
--write`, or the next `vp config bind`, each one compare-and-set in the `BindProjectVaults` pattern
(`internal/storage/project_bind.go:136`). **Nothing writes the host config from a hook, from MCP startup or
from any read path.** A vault without an id is `id unknown`, and everything works as today.
*Why:* hooks and MCP startup run concurrently under tight budgets (the Codex hook has a 3-second ceiling), and
a surprise write is a surprise rollback.
*Delivered by:* R2 (derivation), R3 (writers).

**8. Every invalid explicit label and every stale registry identity refuses with the existing typed sentinel.**
An unknown label, a label that names no registered vault, a cached id that no longer matches the path, and any
other registry failure on a resolution path is returned wrapping `storage.ErrVaultBindingRejected` (or, if a
new sentinel is introduced, the two fallback tests below change in the same task). Parity tests cover both
host paths: the Claude hook (`cmd/vp/cmd_hook.go:107-136`) and Codex SessionEnd
(`internal/codexhook/session_end.go:125-134`).
*Why:* `vp hook` falls back to `OpenVaultGlobal` for any other error, so an ordinary error while the
`vault_path` mirror still exists would capture into the default vault instead of refusing (the iteration 210
class). Codex propagates instead; both must refuse.
*Delivered by:* R4 and R5 (parity tests are acceptance for both).

**9. Moving a project between registered vaults coordinates the lifecycle commands; it never writes a host path.**
`vp vault project move <slug> --to <label>` resolves the destination by registry label and its published
remote, then COORDINATES the receiver-side published-remote copy (`vp vault copy`, run on the receiving
vault) and the source-side delete (`vp vault project delete`, run on the source vault) through their owning
commands, then binds. It reuses `vp vault migrate-to`'s plan/copy/delete stages so a failed run is resumable.
Delete runs only after the published destination copy is verified. A mirror is never a destination. The
registry supplies names and remotes, never a path to write through.
*Why:* ADR-013 Decisions 1 and 2: a vault's own `vp` is the only writer of that vault, copy is receiver-run
and delete is source-run, each side writes only its own vault. A one-command goal must not drift into a
host-path writer.
*Delivered by:* `vault-project-move-between-registered-vaults` (R6).

**10. A departure record also names its destination by id: `to_id`, guarded by the surface gate alone.**
New departure records carry `to_id` beside `to`. `to` is a remote-string hint, never a destination identity.
Old records are not migrated. The guard is ONLY the surface gate: the release that first writes `to_id` (R6's)
bumps `MCPSurfaceVersion` and stamps `Audits/.surface` at that new surface in the SAME commit as the first
`to_id` record, so every binary without a `to_id`-aware writer is refused (`CheckCompatible`,
`internal/surface/version.go:844-849`) before it can rewrite a departure record. That is what justifies keeping
the format string `vp-departure/1`; a future field added without a surface bump would need the format string to
change.
*Why:* identity by remote string is what makes `vp config bind` refuse across a github and a gitlab clone of
one vault. An id does not depend on which clone's URL was recorded.
*Tests (required, in R6):* a pre-bump checker (`checkCompatibleAs(vault, previousSurface)`) refuses the vault
after the first `to_id` write; and a `to_id`-aware rewrite of a record keeps `to_id` or recomputes it from the
verified destination.
*Delivered by:* R6 only (`vault-project-move-between-registered-vaults`).

**11. A cross-vault ID resolves a vault by name, checked by id, by reading; and CLI vault selection is by label or path.**
`<name>:<project>/<slug>` resolves `<name>` through the registry to a primary vault and reads the task
through the routed stack, read-only. A stale or unknown name, an id mismatch or an unreachable vault fails
loudly with the cause; a mirror is never read and there is no fallback to another vault. A global
`--vault <label|path>` selector selects that vault or refuses; it prints the resolved vault and its source
before any mutating run.
*Why:* the hand-written "Vault names" table in the cross-project epic is replaced by `vault.toml` `name`
plus `vp vault list`. The selector closes the incident where `vp index rebuild --vault-root <copy>` silently
hit the live vault (`vault-root-flag-and-env-do-not-redirect-vault-selection`).
*Delivered by:* `cross-vault-ids-resolve-through-the-registry` (R7), R8.
*Amendment (R8).* A `--vault` value that is a bare slug is a label if registered, else a directory of that
name. Both, naming different trees, is refused, as is neither; anything else is a path. A label is id-checked
even for a read; `config bind --vault`, which stores its value, keeps its own rule.

**12. Label-valued bindings arrive at a floor: the first release that resolves labels, in a pinned order.**
The floor is the first release that resolves labels; its release number is fixed when the epic's releases
are sequenced. `[project_vaults]` accepting labels, `local.toml` `vault = "<label>"` and the retirement of
the `vault_path` mirror each require every active host and harness at that release or later AND restarted.
The order: (1) install that release everywhere and restart every harness; (2) the operator attests the floor
(`--floor-confirmed`; vp cannot see other hosts) and the converting host passes the local preflight (its
binary is at or past the floor, `stale-mcp` shows no older `vp mcp`, the registry verifies); (3) convert
bindings to labels in one compare-and-set; (4) only later, retire the `vault_path` mirror, as a separate
step. `vp config convert-bindings` refuses without the attestation, refuses on a local binary older than the
floor, refuses while a stale `vp mcp` runs on the host, and never runs from a hook. The floor date and the
mirror retirement are operator-ruled (Operator ruling 4); no date is set.
*Why:* a resolver that predates label resolution expects an absolute path and `boundVaultRoot` refuses a
label, so such a host fails project resolution after conversion (a recoverable outage, not a wrong-vault
write).
*Delivered by:* R5.
*Amendment, 2026-12-01 (R5 as implemented).*
- The "recoverable outage" in the Why holds for tier 2 only. A label in `[project_vaults]` is refused by an
  older binary (fail closed). A `vault` key in `local.toml` is ignored by an older binary, so tier 1 needed the
  dual key (Decision 5 amendment) to avoid a silent wrong-vault write.
- `--floor-confirmed` is a bare attestation: vp cannot see other hosts and there is no mechanical fence. The
  local preflight compares the running release against the floor with the exported `check.AtOrPastFloor`
  (below the floor, an unparseable release and a malformed floor all refuse), requires `stale-mcp` to pass
  (or skip with a warning), and requires the registry to derive. The floor constant `LabelFloorRelease` lives
  in one file, `internal/storage/label_floor.go`; an empty floor refuses as unset (see the 2026-12-24
  amendment). The `vault_path` mirror is not retired by conversion.
- `vp config bind --vault <label>` writes a label under the same preflight; a path still resolves and is
  reported by `vp check` as the info finding `path-valued-bindings`. MCP `vp_config_bind` refuses a label and
  points at the CLI.
- Convert and revert are transactional: prepare and validate every file, write the host config, then each
  checkout's `local.toml`, verify through the resolver, and on any failure restore last-written-first, only
  where a file still holds the bytes we wrote. Each written file's `.bak` holds the pre-transaction bytes; the
  previous `.bak` generation is lost, as with `vp config bind`.
- Neither command runs from a hook, from MCP or from any session-capture path.

*Amendment, 2026-12-24.*
- The floor is **12.2.2**, set in `LabelFloorRelease`. v12.2.1 refuses a label in `[project_vaults]` and ignores
  `local.toml`'s `vault`; v12.2.2 resolves both. The empty-floor refusal stays for an unset constant. Setting the
  number converts nothing: each host's operator still attests and converts.
- `config bind --renamed` moves an existing value, label or path, to the new slug without the preflight; it never
  turns a path into a label.

**13. Rollback is two-stage, and the second stage is a reverse migration over a complete inventory.**
Before any label conversion: delete the `[vaults]` table. Nothing else depended on it; the id is harmless to
old readers; a dropped id is refused loudly by the cached id and repaired with `vp vault register
<path> --adopt-id`, the one mode of `register` that writes a vault: it is the Decision 2 backfill with the
id taken from the registry's cache, gated on the vault's surface as `vp vault id` is (a flag-conditional
gate, `MutatesVaultWhenFlag`, that internal/sourceaudit pins), while plain `register` stays a host-config
writer. Adopt it before moving the vault. After conversion, deleting `[vaults]` would orphan every label reference, so
`vp config revert-labels` runs first: it restores absolute paths to every `[project_vaults]` entry and the
`vault_path` default mirror in one compare-and-set, and rewrites each per-checkout `local.toml` selector back
to a path. vp cannot enumerate checkouts, so the command requires a COMPLETE checkout inventory or an explicit
attestation of completeness (the `--checkout` precedent of `vp config bind`), and it refuses to remove any
registry entry while a known label reference remains; an omitted stale `local.toml` selector must refuse
before any registry entry is removed.
*Why:* the first-stage rollback is wrong once labels exist, and an omitted checkout would retain a selector
that cannot resolve after the registry is gone.
*Delivered by:* R5.
*Amendment, 2026-12-01 (R5 as implemented).*
- `vp config revert-labels` promises that every reverted binding resolves to the same vault root using the
  registry's current path spelling. It does not promise byte-identical text to what was there before conversion.
- `vp vault unregister` sees `[project_vaults]` itself; it cannot enumerate checkouts, so it reads only the
  `local.toml` of each `--checkout` the operator lists. It refuses (in storage, after a valid plan and before the
  dry-run return and the write, so a refusal writes nothing) while a listed checkout's top-level `vault` equals the
  label being removed, mirrors included; the match is exact, and a `vault_path`-only file never blocks. A listed
  checkout that is missing, has no marker, or has an unreadable or malformed `local.toml` also refuses; a valid
  checkout with no `local.toml` is clear. The default and primary-with-mirrors refusals stay first. The report
  states the scope on every outcome: complete by attestation (`--checkouts-complete`), only the listed checkouts, or
  zero inspected. The scan takes no lock (registry writes are compare-then-replace). A checkout the operator omits
  is still unseen, so the workflow stays: run `revert-labels` over a complete checkout inventory, then unregister.

## Operator rulings

All five approved by the operator, 2026-11-28 ("With regards to the rulings, I agree with all of your
defaults."). Each is stated in the Decision named.

| # | Ruling | Stated in |
|---|---|---|
| 1 | Shared vault naming: `id` + `name` in `vault.toml`; the registry key is a host-local label defaulting to `name`; no vault reference in any tracked project file; per-checkout pointer in gitignored `local.toml` | Decisions 1, 3, 5 |
| 2 | Mirror and canonical-remote policy: one primary path per id per host, others `--mirror`. Which quantum remote is canonical stays the separate, outstanding ruling (resume, "THE VAULTS ARE NOT LEVELLED") and a precondition for choosing the primary there | Decision 4; *Open questions* |
| 3 | The live id-backfill window: explicit, manual, windowed, rehearsed, after every host runs v12; stamp and id in one published commit | Decision 2 |
| 4 | `vault_path` mirror retirement and the label floor date: no date until the fleet is confirmed on the first release that resolves labels and restarted; conversion and mirror retirement are separate; rollback is the reverse migration | Decisions 12, 13 |
| 5 | How mirrors route: never a routing or write target; primaries only; a mirror-only holder refuses; divergence is a `vp check` row | Decisions 4, 6 |

## Decided by source

Defaults that follow from the code and earlier decisions, so they block nothing on a ruling.

| Decision | Default | Why | Stated in |
|---|---|---|---|
| New unbound project on a host with 2+ vaults | goes to the default vault, plus a `vp check` warning row; do not refuse | already ruled 2026-11-28 (ADR-012 amendment 2026-11-28) | Decision 6 (placement, warning row, and its R4 acceptance test) |
| Surface vs data-format bump | `MCPSurfaceVersion` 12, stamp where `CheckCompatible` scans; `RequiredDataFormat` stays 2 | the format axis is a READ hazard; `id`/`name` change no encoding; the hazard is an old writer erasing keys (ADR-010) | Decisions 1, 2 |
| Discovery's role | verifier and placer over primaries, never the primary resolver, opens no stack, built once at startup | a stray write would make a misplacement self-confirming; ADR-012 amendment 2026-10-23 s2; ADR-014 | Decision 6 |
| Automatic migration | derive in memory; persist only from explicit writers, never from a hook, MCP startup or a read | hook ceiling and concurrency; the `BindProjectVaults` precedent | Decision 7 |
| Sequencing | ADR-018 first; finish `audit-cli-project-flag-vault-routing` before R4 | the audit ports callers onto `RouteSlug`; the registry changes only its inputs | Consequences |
| One primary path per id per host | a second path needs `--mirror` | `sameVaultRoot` compares paths only; ids make duplicates provable | Decision 4 |
| Config schema | global config minor bump 1.2 to 1.3 | older readers ignore unknown tables and refuse only a higher major (`config.go:448-458`, `:567-582`) | Decision 3 |
| Hook refusal contract | invalid label and stale identity wrap `ErrVaultBindingRejected` | `cmd/vp/cmd_hook.go:107-136` falls back on any other error | Decision 8 |

## What this amends

- **ADR-012 Decision 1 (the three tiers).** Tier 3, the global `vault_path`, becomes "the default registry
  entry" (still mirrored to `vault_path`, Decision 3). Tier 2's binding gains a label form only at the label
  floor, the first release that resolves labels (Decision 12). Tier 1's `local.toml` gains `vault = "<label>"` (Decision 5). The number and order of
  the tiers are unchanged.
- **ADR-012 amendment 2026-10-23, section 2 (the startup snapshot).** The snapshot also carries the registry
  and the discovery map, built once; routing still never re-reads config (Decisions 6, 7).
- **ADR-012 amendment 2026-11-28 (an unbound slug is the host default).** Generalised, not reverted: a
  session started on a binding still sends an unbound slug that no registered primary holds to the default;
  when exactly one primary holds it, discovery sends it there (Decision 6).
- **ADR-012 Decisions 2, 3, 4 and rule 6 stand** (identity-only marker, binding keyed on the marker's
  name, fail-closed resolution, global-only file-CRUD).
- **ADR-013 Decision 6 (departure records).** A record gains the optional `to_id` (Decision 10), guarded by
  a surface bump and stamp in the release that first writes it.
  ADR-013 Decisions 1 and 2 (side ownership) are the basis of Decision 9 and are unchanged.

## Consequences

- Hosts get an inventory (`vp vault list`), an identity check at open, and a one-command move. None of it
  changes where an existing project resolves until R4 lands.
- A v11 binary keeps working on a registry host: it reads the written `vault_path` mirror and ignores
  `[vaults]`. Once a vault carries the v12 `Audits/.surface` stamp, a v11 binary is refused writes.
- Rollout: install v12 on every host and restart harnesses BEFORE the first backfill (Decision 2); install
  the first release that resolves labels everywhere and restart BEFORE any label conversion (Decision 12).
- Sequencing: `audit-cli-project-flag-vault-routing` lands before R4, so one router surface migrates once.
- Discovery is as stale as the startup snapshot; reload the MCP server after a registry change.
- Cross-vault search fan-out stays out of scope: it would open stacks and trigger cold indexes, which the
  standing quantum ruling forbids (`bounded-cross-vault-inference-parallelism`).
- Rehearsal copies of a vault duplicate its id; a copy made for rehearsal mints a fresh id or stays
  unregistered (`rehearsal-copy-remote-strip-is-load-bearing-not-ceremonial`).

## Open questions

These are not decided here; each needs its own decision before the task it gates. None blocks accepting this ADR.

- **Which quantum remote is canonical** (github or gitlab clone). Operator ruling 2 leaves it outstanding.
  *Gates:* choosing the primary for the quantum vault (R3 registration and R4 routing for that vault).
- **`name` uniqueness and the rename command.** Two vaults may be created with the same `name`; whether
  registration refuses, forces a label, or warns is not decided, nor is who may run the `name` rename.
  *Gates:* nothing before R1; it is decided in R1 (minting, rename) and R7 (name resolution), for example by
  refusing an ambiguous name.
- **What "holds a slug" means for discovery.** Whether a directory holding only ignored residue counts is the
  question in `departed-ignores-a-directory-holding-only-ignored-residue`; Decision 6 uses the departure record
  and the presence of `Projects/<slug>/` and inherits that task's answer. *Gates:* R4's discovery acceptance,
  through that task.
- **Choosing the primary when a legacy host's migration finds two paths with one id** (for example two
  `[project_vaults]` paths that resolve to one id). *Gates:* that host's registry migration. **Safe default,
  stated here:** an ambiguous legacy duplicate-id import fails closed and asks for explicit selection (the
  operator names the primary and any `--mirror`); it never picks a primary itself. Decision 4 separately
  refuses a second explicit registration of an id without `--mirror`.
