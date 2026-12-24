# ADR 003: Vault Write Locking

**Status:** Accepted (2026-06-07); amended 2026-07-11 (×2: *the resume.md
lost-update hole*, then *compare-and-set on blind whole-file overwrites*),
2026-07-12 (*the surgical editors and `EditResume` are deleted* — *read that one
first if you are here to write to `resume.md`*), 2026-08-18 (Windows
`LockFileEx` and the atomic-rename retry), 2026-09-19 (one ordered pair
acquisition, `AcquirePair`), 2026-09-27 (what the repo-root key covers),
2026-10-09 (ADR-014's index locks are separate from this ADR's locks), 2026-10-27 (a `.vp-locks` GC
coordination lock), 2026-11-19 (the lock primitive refuses an ambient vault under test), 2026-11-22 (vp
sweeps its own lock sidecars), 2026-12-17 (a session exit commits what it wrote, through a detached child),
2026-12-18 (single-field note writers refuse before they write), 2026-12-20 (a Codex SessionEnd that loses
the receipt lock retries, then hands it to the drain child), 2026-12-21 (git deadlines end the process
group; the shared `info/exclude` lock); dated in-place corrections 2026-09-28
**Deciders:** Project owner
**Context:** Vibe-palace vault-write-concurrency — serializing vault read-modify-write

## Context

The `mcp-surface-handshake` Phase 2 write-gate audit surfaced a lost-update
hole in the vault write path. Vibe-palace has two whole-file write disciplines
— `internal/atomicfile.Write` (temp-file + `os.Rename`) for whole-file
replacement, and seek+append for JSONL drawers/entities/iterations — but
neither provides mutual exclusion between concurrent writers.

`atomicfile.Write` gives **crash-atomicity**: a reader never sees a torn file
because the rename is atomic. It does **not** serialize two writers. Both can
read the same base, each compute a new whole-file body, and each rename its
temp over the target — the second rename silently discards the first writer's
update.

This is not hypothetical. Two real contention paths exist:

- **Cross-process** — the `vp` CLI and the `vp mcp serve` MCP server are separate
  OS processes that can edit the same vault file at the same time (a human
  running `vp vault edit` while an agent drives `vp_vault_write`).
- **In-process** — `vp mcp serve` handles MCP calls concurrently, so two
  goroutines can read-modify-write the same file simultaneously.

The pre-existing `DeleteDrawer` bug was the canonical demonstration: it flocked
the target file descriptor, but `atomicfile.Write` renames a fresh temp over
the target, so the inode the lock was held on was swapped out — the lock
guarded a file that no longer existed at that path, and a concurrent
`AppendDrawer` (which flocked the *new* inode) never contended with it.

`expected_sha256` (the MCP CAS guard) does not close the hole. It is a
TOCTOU optimistic check across two client calls (Read → Write), not a
serializer: between its pre-read and the write there is still an unguarded
window, and it is optional, so writers that omit it race freely.

## Decision

Introduce a per-path **exclusive advisory lock** that serializes the entire
read→modify→write of a vault file, shared by every writer of that path.

### Sidecar lockfile, not a lock on the target

`internal/vaultlock` exposes a single entry point:

```go
func Acquire(vaultRoot, targetAbsPath string) (release func() error, err error)
```

It `flock`s (`LOCK_EX`, exclusive, blocking) a **sidecar** file at:

```
<vaultRoot>/.vp-locks/<sha256(canonicalKey(targetAbsPath))>.lock
```

The lock is held on the sidecar, never on the target, precisely because the
whole-file writer renames a temp over the target. A lock on the target's inode
would be swapped out by that rename (the `DeleteDrawer` failure above); the
sidecar is a stable inode for the life of the read-modify-write.

### The lock wraps the caller's read, not just the write

The lost-update window opens at the **read**, not at the write, so the lock is
acquired by the caller around its whole read→compute→write sequence — not
buried inside `atomicfile.Write`, which only sees the final bytes and has
already lost the race by then. In `internal/vaultfs`, `Write`/`Edit`/`Delete`
acquire the lock after path validation (so a rejected path never creates a
sidecar) and hold it across the SHA pre-read and the write; `Move` locks the
destination only.

### One lock object per path, shared by all writers

Append writers, whole-file writers, and RMW writers of the same file must
contend on the **same** lock object or they do not interlock. `internal/storage`
routes them all through `vaultlock.Acquire(v.Root, path)`:

- A `lockedWrite` helper wraps blind whole-file writes.
- RMW sites (`DeleteDrawer`, `InvalidateTriple`, `UpdateTaskStatus`,
  `WriteScoringConfig`) acquire the lock at the top, spanning their read, then
  call raw `atomicfile.Write` under it. *(Amended 2026-09-28: `WriteScoringConfig`
  no longer exists. Its replacement, `WriteHostScoringConfig`, writes a
  host-local file outside every vault, so the live RMW sites here are the first
  three.)*
- Append writers (`AppendIterationOwned`, `AppendDrawers`, `AddEntities`) acquire
  the sidecar lock instead of flocking the target fd — so an append and
  `DeleteDrawer` finally interlock on the same lock object. `AppendDrawer` and
  `AddEntity` are the n=1 wrappers over the batch forms and acquire **nothing**
  themselves; the lock is taken one level down. Lock the batch function when you
  add a caller, and do not add an acquire to a wrapper: it would take the same
  path's lock twice, which is a permanent self-deadlock rather than an error.

`canonicalKey` resolves the path's deepest *existing* ancestor through
`EvalSymlinks` and rejoins the missing remainder, so a path supplied by `vaultfs`
(rooted in the symlink-resolved vault) and the same file supplied by `storage`
(a lexical `filepath.Join` of the configured root and relative path) hash to the
same key and contend on the same sidecar — including a file whose directories do
not exist yet, before and after they are created. (Until 2026-09-19 it resolved
only the parent and otherwise fell back to a lexical clean; see the amendment of
that date.)

### `expected_sha256` is kept as an orthogonal CAS guard

The lock provides serialization. `expected_sha256` is retained as the
independent cross-call optimistic guard (a client that reads in one MCP call
and writes in a later one can assert the file did not change in between). It is
**not** made mandatory — the lock makes single-call writes safe on its own, and
forcing CAS would break the common blind-write path.

> **Superseded for `resume.md` only** (see *Amendment: compare-and-set on blind
> whole-file overwrites*). The reasoning above still holds for CAS *as a
> serializer* — that is the lock's job, and it remains the lock's job. But for
> the one path that is a blind full-body overwrite, `expected_sha256` is now
> **required**: there is no "common blind-write path" worth preserving on
> `resume.md`, because a blind full-body write there is not a valid operation.
> Every other writer of every other path is unchanged.

### Platform scope

> **SUPERSEDED 2026-08-18** (see *Amendment (2026-08-18)* at the end of this
> ADR). Windows is **no longer a no-op stub**: `flock_windows.go` implements a
> real `LockFileEx`/`UnlockFileEx` byte-range lock, and the `windows-lock` CI
> job proves it cross-process. Every "no-op on Windows" statement in this
> section and in the two amendments below is **historical** — read it as what
> was true before that landed, not as current behaviour.

Unix uses a real `syscall.Flock` advisory lock; Windows is a no-op stub
(best-effort, unprotected). The implementation is build-tagged
(`flock_unix.go` / `flock_windows.go`). Advisory `flock` over NFS / network
filesystems is out of scope — vaults are assumed to live on a local
filesystem.

**Every locking claim in this ADR is a NO-OP ON WINDOWS.** `flock_windows.go`
returns `nil` from both `flockExclusive` and `funlock`, so `vaultlock.Acquire`
succeeds having locked nothing: it creates the sidecar, hands back a `release`
that unlocks nothing, and every writer "holds" the lock simultaneously. The
locking discipline therefore makes `resume.md` safe on unix and leaves it
**completely unprotected on Windows** — two concurrent writers there still lose
updates exactly as they did before the fix.

**This applies to the compare-and-set guard too, and CAS does not rescue it.**
Both surviving `resume.md` writers (`storage.WriteResume` and `vaultfs.Edit`)
compare the digest *inside* the lock — but on Windows that lock orders nothing,
so two writers can pass the same compare and one still loses. CAS **narrows** the
window on Windows; it does not close it. Do not read this ADR as "`resume.md` is
safe everywhere." Real Windows locking (`LockFileEx`) is the separate
`windows-lockfileex` task; until it lands, Windows is unprotected on *every*
vault path, not just this one.

## Consequences

**Positive:**

- Concurrent writers of the same vault file — CLI vs MCP, or two `vp mcp serve`
  goroutines — can no longer lose updates; the read-modify-write is
  serialized end to end.
- Append, whole-file, and RMW writers of one path share a single lock object,
  so the long-standing `AppendDrawer` / `DeleteDrawer` non-interlock is closed.
- The lock is anchored to a stable sidecar inode, immune to the rename-swap
  that defeated the old target-fd flock.
- `flock` is released automatically by the OS on process exit, so a `.lock`
  marker left behind by a crash is harmless: the next `Acquire` reopens and
  locks it cleanly.

**Negative / trade-offs:**

- A new `.vp-locks/` directory appears at the vault root. It is registered in
  `storage.CanonicalGitignorePatterns` (host-local, never synced) and refused
  by `vaultfs.IsRefusedWritePath` (the generic surface must never write content
  into it); it is not indexed (the search engine is project-scoped and never
  reads the vault root).
- `.lock` marker files accumulate (one per distinct path ever written) and are
  not garbage-collected; they are empty and harmless litter.
- **RMW callers must not double-acquire.** `flock` locks the open-file
  description, so a same-path second `Acquire` in the same process blocks
  forever. RMW sites therefore call raw `atomicfile.Write` under the held lock,
  never `lockedWrite` (which would re-acquire the same path and deadlock).

  The named RMW sites are the task and session writers in `internal/storage`
  (see `tasks.go`, `sessions.go`) and — since the config-upgrade path was routed
  through the funnel — **the vault branch of `internal/reconcile`'s
  `applyUpgrade`**. That branch reads a `Projects/<slug>/config.toml`, computes
  the missing canonical keys from what it read, and writes the result back: a
  textbook read-modify-write whose lost-update window opens at the read, not at
  the write. It runs the whole sequence inside `storage.LockedUpdate`, which
  acquires the per-path lock once and then reaches `atomicfile.Write` directly.
  `LockedUpdate` therefore carries the same prohibition as every other RMW site:
  it must never be re-pointed at `lockedWrite`, because that second `Acquire` on
  the same path is a permanent hang, not an error. The *host-local* branch of
  `applyUpgrade` (CWD project config, global config, `vaultRoot == ""`) is
  deliberately outside all of this — those files are not vault files, so they
  take no lock and keep their own raw backup-and-rename.

  > **Amended 2026-09-28.** The vault branch of `applyUpgrade` is gone: it went
  > with the per-project vault `config.toml` it existed for (task
  > `move-per-project-config-out-of-the-shared-vault`, 2026-09-21), and
  > `applyUpgrade` now reaches only host-local configs
  > (`internal/reconcile/upgrade.go`). The live `storage.LockedUpdate` caller is
  > `TopUpVaultGitignore` (`internal/storage/git.go`), which appends missing
  > canonical lines to the vault `.gitignore` — the same read-modify-write shape,
  > under the same no-double-acquire prohibition.
- Protection is unix-only (**historical** — superseded 2026-08-18, the Windows
  lock is real; see the final amendment). On Windows the lock is a no-op, so concurrent
  writers there remain unprotected.

## Alternatives considered

- **Flock the target file directly.** Rejected: `atomicfile.Write` renames a
  temp over the target, swapping the inode out from under any lock held on the
  target — the exact failure the pre-existing `DeleteDrawer` bug demonstrated.
  A sidecar with a stable inode is required.
- **Make `expected_sha256` mandatory (compare-and-set as the serializer).**
  Rejected: CAS is a TOCTOU optimistic check across two calls, not a
  serializer; it leaves an unguarded window and would break the blind
  single-call write path. CAS is kept as an orthogonal cross-call guard, not a
  replacement for the lock.
- **Put the lock inside `atomicfile.Write`.** Rejected: the lost-update window
  opens at the caller's read, which `atomicfile.Write` never sees. Locking only
  the final write is too late.

## Amendment (2026-07-11): the resume.md lost-update hole

> **Partly superseded — see the third amendment, *the surgical editors and
> `EditResume` are deleted*.** The diagnosis in this section still stands and is
> why the layering rule exists. The *remedy* does not: the six tools,
> `internal/mdutil`, and `storage.EditResume` have all been deleted. Do not reach
> for `EditResume`; it no longer exists. This text is kept as the record of the
> hole and of why vault I/O must stay in `storage` / `vaultfs`.

The discipline above was correct and the primitive worked — and `resume.md` was
losing updates anyway, because the layer that edits it never took the lock.

### The hole

Six MCP tools — `vp_thread_insert` / `_replace` / `_remove` and
`vp_carried_add` / `_remove` / `_promote_to_task` — did their own lock-free
read-modify-write of `Projects/<slug>/resume.md` from `internal/tools`: a bare
`os.ReadFile`, a mutation via `internal/mdutil`, and an `atomicfile.Write`.
Meanwhile `storage.WriteResume` → `lockedWrite` dutifully took the `vaultlock`
on that same path.

**An advisory lock only excludes the writers who take it.** A writer that
reaches around it is not blocked by it and does not block it; the lock provided
*zero* mutual exclusion for `resume.md`. A regression test firing 32 concurrent
`vp_thread_insert` calls lost 22 of them — every lost insert returning a nil
error and a `bytes_written` payload, so the caller was told it succeeded.

The root cause is **layering**, not a missing `Acquire` call. Every
`vaultlock.Acquire` site lives in `internal/storage` / `internal/vaultfs`; the
tools layer performed vault I/O directly and so sat *outside* the discipline
this ADR describes. A rule that a caller can silently opt out of is not a rule.

### `storage.EditResume` — the sanctioned locked-RMW combinator (DELETED)

> **This combinator no longer exists.** It went callerless when the six surgical
> editors were deleted, and was removed with them. The locked-RMW *shape* it
> describes remains the correct pattern for any future multi-step vault mutation,
> which is why the reasoning is preserved — but there is no `EditResume` to call.
> For `resume.md`, use `vp_vault_read` + `vp_vault_edit` (CAS-chained); see the
> third amendment.

```go
func (v *Vault) EditResume(project string, mutate func(string) (string, error)) error
```

`EditResume` acquires the per-path lock, `defer`s the release, ensures the
project dir, reads the **authoritative** content under the lock, calls `mutate`,
and writes the result — all inside one critical section. A `mutate` error aborts
the edit without writing.

**RULE: a surgical editor must never do its own read or write of a vault file.**
It supplies a pure transform and lets `internal/storage` own the I/O and the
lock. The six tools are now exactly that — pure `mdutil` transforms with zero
I/O and zero lock knowledge, routed through `EditResume`. This makes the
discipline structural: there is no lock to forget, because there is no I/O in
the tools layer to forget it around.

A bonus falls out of reading under the lock: the transform sees current content,
so the surgical editors need no CAS guard. They carry a slug plus a delta, not a
whole-file body.

### Never `lockedWrite` under a held lock

`EditResume` writes with a raw `atomicfile.Write`, **not** `lockedWrite`.
`lockedWrite` re-acquires the same per-path lock, and `vaultlock.Acquire` is a
blocking `LOCK_EX` with no `LOCK_NB` and no timeout — so the re-entry is a
**permanent self-deadlock, not an error**. Nothing times out, nothing returns,
nothing is logged; the goroutine hangs forever. This is the pre-existing
"RMW callers must not double-acquire" trade-off below, restated because it is
easy to reintroduce: *inside a held lock, write with `atomicfile.Write`.*

### Sequential locks, never nested

`vp_carried_promote_to_task` touches two locked files (a task file and
`resume.md`). It is structured so the two locks are held **sequentially and
never nested**:

1. read + validate the carried bullet **unlocked** (a snapshot, never written
   back);
2. `vault.CreateTask` — takes and releases the **task** file's lock;
3. `vault.EditResume` — re-reads `resume.md` under the **resume** lock and
   removes the bullet from the authoritative content.

Because no lock is ever held while another is acquired, **no lock order exists
to invert**, and there is no deadlock to document or defend. Given that
`Acquire` is a blocking `LOCK_EX` with no timeout, a future inversion would be a
permanent hang rather than a detectable error — so the invariant is: do not
hoist the resume lock across the `CreateTask` call.

The two-file operation is still not atomic across a crash (a task can exist
while its bullet remains). Locking never claimed to fix that.

**One exception exists, and only one:** `vaultlock.AcquirePair`, used by
`MoveTaskToProject` alone. See *Amendment (2026-09-19): one ordered pair
acquisition*.

### `CreateTask` TOCTOU

`CreateTask`'s "already exists" `os.Stat` ran **outside** the lock: two
concurrent creates of the same slug both passed the check, and one silently
overwrote the other, breaking the already-exists contract the promote path
relies on. The check now runs **inside** the per-path lock, and the write is the
raw `atomicfile.Write` the section above requires.

### What this does NOT fix

Nothing here addresses the **stale-read** mode: an agent that reads `resume.md`,
thinks for several minutes, computes a full-file body from that stale snapshot,
and blind-writes it through `vp_update_resume` is not racing anyone. It is
simply wrong — and it now holds the lock while being wrong. Serialization cannot
help a writer whose input is out of date; that needs a compare-and-set default
on blind whole-file overwrites, which is the separate
`default-cas-for-blind-overwrites` task. `expected_sha256` remains the
(currently optional) guard for that class.

> **Since closed** — `default-cas-for-blind-overwrites` shipped on 2026-07-11.
> `expected_sha256` is no longer optional on `resume.md`. See the next
> amendment.

And, per *Platform scope* above: on Windows this fix protects nothing.
(**Historical** — superseded 2026-08-18; the Windows lock is real. See the
final amendment.)

### Consequences of the amendment

**Positive:**

- `resume.md` is finally covered by the discipline this ADR claims to describe
  (on unix): concurrent surgical editors, `WriteResume`, and the CLI all contend
  on the same lock object.
- The tools layer can no longer reach around the lock, because it no longer does
  vault I/O at all.
- `CreateTask`'s already-exists contract holds under concurrency.

**Negative / trade-offs:**

- `EditResume` is resume-specific. Other files still get their locked-RMW
  ad hoc inside `internal/storage`; if a second surgical-edit surface appears,
  the combinator should be generalized rather than copied.
- Every surgical edit now serializes on one lock per project. Wrap-time edits are
  small and infrequent, so the contention cost is irrelevant — but a future
  high-volume editor would feel it.

## Amendment (2026-07-11): compare-and-set on blind whole-file overwrites

The lock closed the *race*. It could not close the *stale read* — and the
previous amendment said so explicitly ("What this does NOT fix"). This closes
it, for the one path where a blind full-body overwrite exists.

### `WriteResume` is now compare-and-set; there is no blind path left

```go
func (v *Vault) WriteResume(project, content, expectedSha256 string) error
```

- **`expectedSha256` non-empty** — `resume.md`'s current on-disk SHA-256 must
  equal it, or the write is refused and the file is left untouched.
- **`expectedSha256 == ""`** — *assert-absent*. The write succeeds only if no
  `resume.md` exists yet (first-wrap / bootstrap create). If one **does** exist,
  that is a conflict and is refused.

There is no third case, and that is the whole point: **an omitted guard can
never silently degrade to last-writer-wins.** `expected_sha256` is a REQUIRED
argument on `vp_update_resume`, which returns a machine-parseable conflict
carrying the actual current digest so a caller can re-read and retry without
scraping an error string. The refusal is `*storage.ResumeConflictError`, which
unwraps to `vaultfs.ErrShaConflict` — so `errors.Is(err, vaultfs.ErrShaConflict)`
holds uniformly across both CAS writers in the repo rather than forking a second
conflict concept.

The compare runs **inside** the held per-path lock. A compare outside it is a
TOCTOU — the same mistake the original Context section rejects CAS for. CAS here
is not a replacement for the lock; it is a second, orthogonal guard *stacked on
top of* the lock, and it only works because the lock is underneath it.

The cleanup that fell out: `WriteWorkflow`, `WriteKnowledge`, `WriteDoc`, and
`WriteAbsorbed` (blind whole-file `lockedWrite`s of `project_dirs.go`, reachable
only from tests) are **deleted**, and the dead `resume.md` branch in
`internal/absorb`'s `resolveDestPath` is **deleted**. That branch was
unreachable — every resume-bound absorb item is `DestResumeScratch` and is
diverted to `absorbed/resume-suggestions.md` for human merge — but it was a live
trap: absorb's private `atomicWrite` takes no `vaultlock`, so wiring it up would
have blind-overwritten `resume.md` outside *both* the lock and the new CAS,
reopening from the CLI exactly the hole this amendment closes in the MCP surface.

### Why CAS belongs here and was correctly rejected on `EditResume`

The two rejections are not in tension; they are about two different operations.

**The surgical editors carry a delta, not a body.** `vp_thread_replace(slug,
body)`, `vp_carried_add(bullet)`, and their siblings supply a slug plus one
block. `EditResume` reads the authoritative content *under the lock* and the
transform recomputes the new body from **that fresh read** — never from whatever
the caller last saw. They are **stale-read-immune by construction**: there is no
stale snapshot in the write path to be stale about. Bolting a whole-file CAS
onto them would only manufacture **spurious conflicts** — two agents editing two
*disjoint* blocks of `resume.md` would collide on a whole-file digest and one
would be refused, despite neither having lost anything. The original rejection
stands, unamended.

**A blind full-body overwrite carries no delta and has no fresh read.**
`vp_update_resume` hands over an entire replacement body computed from a snapshot
the caller took at some arbitrary earlier time. Reading under the lock buys it
*nothing* — the content it is about to write was already decided. And for this
operation there is no such thing as a spurious conflict: if the file changed
since the caller read it, the caller's body genuinely **does** revert that
change. Every conflict is a real one. That asymmetry — *delta + fresh in-lock
read* vs. *whole body + stale snapshot* — is the entire criterion for where CAS
belongs.

### Read-path contract: the digest is of the RAW pre-expansion bytes

`vpctx.Resolver.ResolveDigest` (package `internal/context`; amended 2026-09-28) hashes the bytes **as they sit on disk**, before
template expansion. `vp_get_resume` / `vp_get_workflow` return that as
`sha256`; `vp_bootstrap_context` returns `resume_sha256` (of the full body,
computed pre-excerpt so a truncated preview still yields a usable guard).

> **Amended 2026-09-28.** Bootstrap no longer carries an excerpt or preview:
> since 2026-08-18 it is an index that inlines no document body, and the resume
> is fetched with `vp_read_resource` via `resume_uri`. `resume_sha256` is still
> the digest of the full raw resume (`internal/tools/context_tools.go`).

This is not an implementation detail — it is a correctness requirement. The
resolver runs `expandScoped` (`{{PROJECT}}`, `{{DATE}}`, …) over what it
returns, so hashing the **returned string** would produce a digest matching
nothing on disk, and every CAS would fail. Worse, `{{DATE}}` expands from
`time.Now()`, so the returned string's digest would differ **on every call** —
a guard that can never be satisfied. Hash what a writer will compare against:
the file.

### Known, ACCEPTED residual: block-granularity staleness

The surgical editors are stale-read-immune at **file** granularity, not at
**block** granularity. An agent that reads a thread block, thinks for ten
minutes, and calls `vp_thread_replace(slug, body)` with a body derived from that
stale block will clobber a concurrent rewrite of *that same block*. The write is
correctly serialized and the rest of the file is correctly preserved — the
**blast radius is exactly one block**, and only when two agents rewrite the same
block concurrently.

This is accepted, not overlooked. If it is ever closed, the unit is a **per-block
digest compared inside the lock** — the caller asserts the digest of the block it
read, and `EditResume`'s transform refuses if that one block moved. It is
**never** a whole-file CAS on `EditResume`: that would reintroduce precisely the
spurious-conflict failure the section above rejects.

### Platform caveat (unchanged, and it applies to CAS too)

> **HISTORICAL — superseded 2026-08-18.** The Windows lock is real; see the
> final amendment. The CAS reasoning below stands on its own and is unaffected.

Per *Platform scope*: `vaultlock` is a no-op stub on Windows. The CAS
**pre-read is therefore unprotected there** — the compare still happens and a
genuinely stale write is still refused, but nothing serializes the read against
a concurrent writer, so two writers can both observe the same digest, both pass
the compare, and one can still lose. CAS narrows the window on Windows; it does
not close it. Only `windows-lockfileex` does.

### Consequences of this amendment

**Positive:**

- The stale-read mode the previous amendment left open is closed for
  `resume.md`: an agent writing a body computed from an out-of-date snapshot is
  now **refused with the current digest**, not silently obeyed.
- CAS cannot be forgotten into last-writer-wins: the guard is a required
  argument, and its empty value means *assert-absent*, not *skip the check*.
- Four blind whole-file writers and one unreachable blind-write branch into
  `resume.md` are gone, so the invariant "no blind whole-file resume overwrite
  path exists" is enforced by the absence of code, not by discipline.

**Negative / trade-offs:**

- `vp_update_resume` callers must now read before they write. The wrap and
  cancel-plan templates thread the sha through; an out-of-band caller that skips
  the read gets a conflict, by design.
- The guard is file-granular, so the block-granularity residual above remains.
- On Windows the compare is unserialized (above).

## Amendment (2026-07-12): the surgical editors and `EditResume` are deleted

**Read this before writing to `resume.md`.** The two amendments above describe a
write path that no longer exists.

### What was removed

The six surgical editors (`vp_thread_insert` / `_replace` / `_remove`,
`vp_carried_add` / `_remove` / `_promote_to_task`), the `internal/mdutil` package
that backed them, and `storage.EditResume` — the locked-RMW combinator the first
amendment introduced — have all been deleted. `EditResume` went callerless the
moment the six tools did; keeping a locked-RMW combinator with no callers would
have been a trap, not a safety net. The MCP surface went 68 → 62 tools, 24 → 18
mutating. `MCPSurfaceVersion` stays **1**: removing tools changes nothing about
what is written on disk.

The tools were not merely unused — they were **broken**. They target `###`
sub-headings, and no `resume.md` in the vault has any; `vp_thread_insert` with
`position: "top"` against a bullet-shaped `## Open Threads` silently reparented
the whole section body under a new `### slug` block, which a later
`vp_thread_remove` would then delete wholesale. That is a two-call silent
data-loss path, and no command template ever named the tools, so the safety
apparatus of the first amendment was protecting code no agent could reach.

### `resume.md` now has exactly two writers, both locked AND CAS'd

- **`storage.WriteResume`** — whole-file regeneration and migrations, behind
  `vp_update_resume`. `expected_sha256` required; `""` means *assert-absent*.
- **`vaultfs.Edit`** — one section at a time, behind `vp_vault_edit`. **This is
  the routine wrap path**: every ordinary resume update now goes through it.

`vaultlock.canonicalKey` normalizes both path spellings to one key, so
`vaultfs.Edit` takes the *same* lock `EditResume` did. The locking discipline of
this ADR is intact; only the combinator is gone.

**CAS is now the primary discipline, not a backstop.** Every routine resume write
is a compare-and-set edit.

### The spurious-conflict objection now bites — and we accepted it

*Why CAS belongs here and was correctly rejected on `EditResume`* argued that a
whole-file CAS would manufacture **spurious conflicts**: two agents editing
*disjoint* blocks would collide on a whole-file digest though neither lost
anything. That objection was sound, and the wrap path now **incurs exactly it** —
`vaultfs.Edit`'s guard is file-granular, so two agents editing different sections
of `resume.md` concurrently will conflict.

This is an accepted trade, made with open eyes: a **loud, recoverable** spurious
conflict (re-read, re-derive the anchor, resubmit) is strictly better than the
**silent data-loss path** the editors actually were. The cure for a spurious
conflict is a retry; the cure for a silent clobber is a restore from git.

### The block-granularity residual is improved, not merely carried forward

`vaultfs.Edit` asserts the *content* it is replacing via `old_string`, which is a
**finer** assertion than the per-block digest the previous amendment proposed as
the eventual fix. If the region moved, the anchor no longer matches and the edit
fails **loudly** (`old_string not found`) instead of clobbering. Ambiguity fails
loudly too (`old_string occurs N times`). The three loud failures — not-found,
ambiguous, sha-mismatch — are the safety net. **Fix a failing anchor by making it
more specific, never by broadening it until something matches.**

### The write path inherits the raw-vs-expanded trap

*Read-path contract* above says the digest is of the RAW pre-expansion bytes.
That is now a **write-path** correctness requirement as well. `vp_get_resume` /
`vp_bootstrap_context` (amended 2026-09-28: historical — bootstrap has inlined
no body since 2026-08-18) serve placeholder-**expanded** bodies while hashing the
**raw** ones, so text taken from them is poison for a write-back: an `old_string`
spanning a placeholder will not match disk (loud, harmless), and a whole-file body
composed from them **passes CAS and silently bakes the expanded values onto disk**,
destroying the live tokens. `expandScoped` is a blind `strings.ReplaceAll` — it
does not respect code spans, so tokens inside backticks are eaten too.

**`vp_vault_read` is the only legal source of text you intend to write back.**
`vp_get_resume` is for reading. `vp_update_resume`'s description, its schema, and
the `remedy` in its conflict payload all say so — that last one matters most,
because it fires exactly when an agent is recovering from a conflict and is most
likely to do what it is told.

### What this does NOT deliver

- **Structural validation.** `vaultfs.Edit` will happily accept an edit that
  mangles section structure. That is the one guarantee typed editors would have
  given, and it is deliberately forgone. Loud failure on a bad anchor is the
  mitigation, not a substitute. Cap violations are now **detected**, not
  prevented: `vp check --check resume-caps` (read-only) warns on size and row
  overruns, because with the typed editors gone there is no write path left to
  enforce a cap *at*.
- **Windows protection.** Unchanged and still absent at the time of this
  amendment; see *Platform scope*. (**Superseded 2026-08-18** — the Windows
  lock is now real; see the final amendment.)

### Consequences of this amendment

**Positive:**

- The only two known silent-corruption paths into `resume.md` are gone: the
  editors' reparenting bug (deleted) and the blind whole-file rewrite composed
  from expanded content (now refused, and documented at all three places the tool
  speaks to the agent).
- ~2,360 net lines removed, including a whole package, with zero new tool code.
- The end-to-end guarantee is pinned by
  `TestIntegration_UpdateResumeStaleWriteRefused`
  (`internal/integration/resume_cas_test.go`), which drives the refusal through
  real JSON-RPC dispatch with `vp_vault_edit` as the racing writer, and is
  mutation-proven against the in-lock compare.

**Negative / trade-offs:**

- Spurious file-granular conflicts on concurrent disjoint edits (above).
- Anchors are composed by hand, so a careless `old_string` fails loudly rather
  than doing something clever. This is the intended posture.

## Amendment (2026-08-18): Windows locking is real, and the atomic rename retries

Two changes retire the *Platform scope* caveat above.

### `vaultlock` is no longer a no-op on Windows

`flock_windows.go` implements `flockExclusive` / `flockTryExclusive` / `funlock`
with `LockFileEx` / `UnlockFileEx` over byte 0 of the sidecar. The sidecar is
empty and `LockFileEx` over a zero-length range is a no-op, so byte 0 of an
empty file is the standard idiom. `LOCKFILE_EXCLUSIVE_LOCK` without
`LOCKFILE_FAIL_IMMEDIATELY` blocks, matching unix `LOCK_EX`; adding the flag
gives the non-blocking form, where contention surfaces as
`ERROR_LOCK_VIOLATION` and maps to `ok=false`.

Windows byte-range locks are **per-HANDLE**, and each `Acquire` opens a fresh
handle, so the ADR-003 "sequential locks, never nested" rule holds there too —
via per-handle contention rather than unix's per-open-file-description
mechanism. Same shape, same guidance.

The `windows-lock` CI job is the only runtime proof, since the windows-tagged
file is never compiled on the Linux jobs. It runs the in-process
`TestSerialization` overlap detector and the cross-process
`TestIntegration_VaultLockCrossProcess`, which launches sixteen real
`vp vault edit` processes against one file.

### The lock was never the flake — the rename was

`TestIntegration_VaultLockCrossProcess` failed intermittently with:

```
vp vault edit: vaultfs: atomic write notes.md: rename:
  rename <tmp>\.vp-atomic-<n> → <tmp>\vault\notes.md: Access is denied.
lost update: DONE_004 missing
```

This reads as a lock miss and is not one. `vaultfs.Edit` holds
`vaultlock.Acquire` across the whole read→replace→`atomicfile.Write`, and
fifteen of sixteen children serialized correctly. The failure is in
`atomicfile.Write`'s final rename: `MoveFileEx(MOVEFILE_REPLACE_EXISTING)` fails
with `ERROR_ACCESS_DENIED` (5) or `ERROR_SHARING_VIOLATION` (32) when any other
process holds a handle to the destination without `FILE_SHARE_DELETE` — a virus
scanner or search indexer, for a few milliseconds. One child lost its write; the
lock did its job.

**Decision:** absorb the transient failure in the production write path rather
than weaken the test. `renameWithRetry` retries those two errno values with
bounded backoff (7 attempts, 785ms worst case, deliberately under a second);
every other error returns immediately and unwrapped. The classifier is
build-tagged and returns false unconditionally off Windows, so unix behaviour is
unchanged. Go's own `cmd/go/internal/robustio` exists for exactly this failure
mode and uses the same shape.

`atomicfile` reaches `os.Rename`, the classifier and `time.Sleep` through
unexported package vars, so the retry policy is unit-tested on Linux — the
retry, the bound and the no-retry path are all mutation-proven there, rather
than being a claim only the Windows runner could check.

**What this does NOT change.** The locking discipline, the CAS contract, the
sequential-locks rule and every call-site obligation are untouched. The rename
retry is crash-atomicity plumbing, not mutual exclusion: it cannot substitute
for a lock and no caller should treat it as one.

## Amendment (2026-09-19): one ordered pair acquisition

Approved by the operator on 2026-09-19 ("Amend ADR-003 to allow this one ordered
pair of locks"). Task: `retire-racing-a-cross-project-move-duplicates-the-task`.

### Why a second lock was needed

`storage.MoveTaskToProject` moves `Projects/<p>/tasks/<slug>.md` to
`Projects/<q>/tasks/<slug>.md` and needs both ends serialised:

- **The destination**, because two moves of one slug out of two projects resolve
  to the same `destPath`; unserialised, the second rename destroys the first
  task.
- **The source**, because every writer of the source path holds that path's lock
  and reads the file under it. With only the destination locked, a retire or an
  amend could read the source, lose it to the move's rename, and re-create it
  from memory: the task ended up in both projects, and both calls reported
  success.

No single per-path key covers both, and re-keying every task writer to a
per-slug key would change this ADR's idiom for a whole class of files at once.

### What is allowed

**Exactly one nested acquisition:** `vaultlock.AcquirePair(vaultRoot, pathA,
pathB)`, whose only caller is `MoveTaskToProject`, taking its source and
destination task-file locks. It reuses this ADR's idiom unchanged — the same
per-path sidecars, keys, `flock`/`LockFileEx` and `releaser` — and adds only an
order:

- Each key is computed **once** by `canonicalKey`; that value both orders the
  pair and names the sidecar.
- The **lower key is acquired first**. The order is owned by `vaultlock`;
  callers pass two paths and cannot choose it.
- Equal keys take one lock. A failed second acquire releases the first. The
  release frees both, higher first.

Everything the move decides and does — the authoritative source read, the
dangling-edge check, `EnsureDir`, the taken-slug check and the rename — runs
inside the pair.

**Nothing else may nest.** Every other caller keeps *Sequential locks, never
nested*. In particular, **a holder of a task-file lock never acquires another
lock** (premise P below); a new writer that does breaks the proof.

### Why it cannot deadlock

Model the locks as nodes, with an edge `L1 → L2` when a holder of `L1` is
blocked acquiring `L2`; a deadlock is a cycle.

- **Premise P:** no holder of a task-file lock waits on another lock, except
  `AcquirePair` holding its lower key and waiting for its higher one. Audited
  twice on 2026-09-19 (call graphs, and a package-qualified sweep): 13 task-file
  lock holders, each taking exactly one lock, none reaching a second.
- So every edge that leaves a task-file lock goes from a lower key to a strictly
  higher task-file key, and no path can return to where it started. The
  pre-existing directory → file nestings (session directories, `pruneMirrors`,
  `vp drain`) take their outer lock first and never wait while holding a
  task-file lock. ∎

Opposing moves `p→q` and `q→p` take the same two keys, lower first; a retire or
a create holds one key and waits on nothing.

### The key had to become stable too

The order is only as good as the key. Before this amendment `canonicalKey`
resolved the path, then its parent, and otherwise fell back to a lexical clean.
With the vault reached through a symlink and more than the leaf missing, a file
was keyed by its unresolved spelling until its directory was created, and by its
resolved spelling afterwards — two sidecars for one file. `canonicalKey` now
walks up to the deepest existing ancestor, resolves it, and rejoins the missing
remainder, continuing only past ancestors that do not exist.

**Upgrade consequence: none that needs coordination.** Keys are unchanged for
every existing path and every path whose parent exists. Only a path with a
missing parent, reached through a symlinked vault root, gets a new key — and old
binaries already keyed that path inconsistently, so an old process and a new one
side by side are no worse off than two old ones.

**Residual:** a path component that is, or later becomes, a symlink — including
an existing dangling symlink whose target is created later — can still move the
key. vp creates no symlinks inside the vault; this needs a hand-made link.

### Pins

`internal/vaultlock`: `TestAcquirePairTakesTheLowerKeyFirst`,
`TestAcquirePairSameKeyIsOneLock`, `TestAcquirePairReleasesFirstOnSecondFailure`,
`TestCanonicalKeyStableAcrossMissingDirectories`. `internal/storage`:
`TestMoveTaskSourceIsLocked`, `TestMoveTaskDestinationIsTheLockedPath`, and the
contended race and deadlock tests in `task_move_race_test.go`.

## Amendment (2026-09-27): what the repo-root key covers

The split purge now commits its own result, and the rejected-push reconcile and
the pull merge can no longer run over a purge in flight. Both changes widen who
holds the repo-root key. None of them adds a nesting.

### The repo-root key

The root key (`vaultlock.Acquire(vaultRoot, vaultRoot)`) serialises the vault's
git index and working tree. Its holders are:

- the index critical section of every committer (`commitAndPushPathsCore`,
  `CommitRemovals`, `pruneMirrors`);
- **`pushCommitted`'s rejected-push reconcile** (fetch → departure guard →
  `merge` / `merge --abort`), taken per remote and released before the
  retried push;
- **`pullCore`'s guard → heal → merge**, taken per remote after the fetch;
- **split purge's commit step** (`CommitSplitPurge`: HEAD re-check → `git rm` →
  stage → commit → assert, or its rollback).

The network push and the pull's fetch are never inside it. A root-key holder
runs git only and never acquires a per-path key, with the one existing
exception of `pruneMirrors`' directory → file prune (root, then `vaultfs.Delete`
per mirror). Split purge writes its departure records (per-path keys) *before*
taking the root key, and removes or restores them and cleans up *after*
releasing it.

### Premise P extends to the root key

No holder of a per-path key waits on the root key. Re-audited at `4679728`: none
of the 55 per-path lock sites' files calls a committer, and every caller of a
root-key holder starts from a holder of nothing — `memory.Harvest` releases each
memory lock in a closure before it commits; `commitTaskWrite` runs after the task
writer returns; `RetireProjectConfigs` calls `vaultfs.Delete` and then
`CommitRemovals`; `template_reset` holds nothing when it commits; the hook
releases the archive manifest lock before `Harvest`; the one-shot migration
releases the root key before committing. The only edge out of the root key,
`pruneMirrors`' root → file, ends at a per-path key whose holders never wait on
the root key, so no cycle can pass through it. *Why it cannot deadlock* holds
unchanged.

### A pending departure blocks every commit but purge's own

`commitOnlyPaths`, the single sink every vp commit reaches, refuses while an
uncommitted `Audits/departures/*.json` exists; only the split purge's own commit
is exempt. This is a guard, not a lock: it closes the crash window between the
purge writing its records and committing them, which no lock can span.

### Pins

`internal/storage`: `TestPushReconcileWaitsForTheCommitLock`,
`TestPullMergeWaitsForTheCommitLock`,
`TestCommitGuardRefusesEveryCommitterWhileADepartureIsPending`.
`internal/tools`: `TestPurgeRefusesWhenHEADMovesBeforeTheLock`,
`TestPurgeInterruptedAfterTheRecordsIsGuarded`,
`TestPurgeRollbackIsLossless`.

## Amendment (2026-10-09): the search-index locks are ADR-014's, separate from this ADR

ADR-014 (`doc/adr/014-search-index-compiled-per-host-from-vault-artifacts.md`)
makes the per-host search index **derived** data — drawers, extracted triples and
the ledger are rebuilt locally from vault artifacts, not vault content — and gives
it its own lock layout. Those index locks are **not** the locks this ADR
describes, and nothing here changes.

### Two index locks, and where they live

ADR-014 introduces an **index run lock** (one per host per vault, non-blocking,
held for a whole ingest run or a whole `vp index rebuild` run) and an **index
commit lock** (one per project per vault per host, short and blocking, held only
to commit already-computed data). Both live under the vault's **host-local
`palace/.local/locks/`** — so both are **per host, per vault** — never inside
`index/<p>/` (a discard deletes that), and they are host-local, never synced.

### Separate from the per-path vault-write lock and its CAS contract

This ADR's primitive is the per-path exclusive sidecar lock under `.vp-locks/`
(plus the `expected_sha256` compare-and-set contract on `resume.md`) that
serializes a read→modify→write of a **vault file**. ADR-014's index locks guard
the host-local derived store instead. They are a distinct keyspace with a distinct
purpose and a distinct lifetime: a holder of an index lock never contends with a
holder of a `.vp-locks/` per-path lock, and the resume CAS contract does not reach
the index.

### Index lock order (ADR-014's, internal to it)

Within ADR-014 the index commit lock is a **leaf** — no process holds two at once
— and the index run lock is taken **before** an index commit lock, never the
reverse. This order lives entirely inside ADR-014; it does not interact with this
ADR's *Sequential locks, never nested* rule, the ordered-pair acquisition
(`AcquirePair`), or the repo-root key. See ADR-014 for its own deadlock argument.

## Amendment (2026-10-27): a `.vp-locks` GC coordination lock (quiescence-gated)

The *Consequences* above accepted the `.lock` sidecars as "empty and harmless
litter … not garbage-collected." They now have a garbage collector (`vp vault
gc`), and collecting them safely required closing the hazard this package's own
doc comment names: *removing a lock file while another process may have it open
would let two holders lock two different files.* The unguarded window is
`openLockFile`'s `O_CREATE` open followed by the caller's `flock`.

### Decision

A single coordination lock file, `<vaultRoot>/.vp-locks/.gc` (named without a
`.lock` suffix so the sweep's `*.lock` enumeration never sees it, and so it can
never collide with a `<sha256(key)>.lock` sidecar name).

- **Writers take `.gc` SHARED** across their sidecar's open→flock window. This is
  done inside `openLockFile` (split into a `.gc`-shared wrapper over the raw
  `openLockFileNoGC`), which returns a `gcRelease` the acquire path calls *after*
  its per-path flock succeeds — so the shared hold spans exactly the open→flock
  window and no longer. The timeout path (`AcquireWithTimeout` →
  `pollExclusive`) holds `.gc` shared across the **whole** poll loop, because its
  open→flock window is the entire loop, not a single attempt. **No key is
  exempt** — the vault root's own key takes `.gc` shared like every other.
- **GC takes `.gc` EXCLUSIVE via a BOUNDED NON-BLOCKING POLL** (repeated
  `flockTryExclusive` + a short sleep, up to a bounded timeout) — never a blocking
  or pending exclusive. On success it sweeps; **on timeout it aborts and unlinks
  nothing** ("busy, retry").
- **GC sweeps sidecar files directly:** it enumerates `.vp-locks/*.lock` (never
  `.gc`), opens each with `flockTryExclusiveFile` — `O_RDWR` **without**
  `O_CREATE`, taking no `.gc` (it already holds `.gc` exclusive; taking it shared
  would self-deadlock) — and `os.Remove`s the unheld ones, **closing the fd
  before the remove** (so Windows's default share mode, which lacks
  `FILE_SHARE_DELETE`, does not refuse the delete). All removals happen inside the
  exclusive hold. New primitives `flockShared`/`flockTryShared` are added on both
  platforms.

### Why it is deadlock-free on both platforms

The deadlock class that an earlier (blocking/pending-exclusive) GC design would
have had — a *pending* exclusive `.gc` request blocking a nested shared acquire
while that acquire's owner holds a sidecar a writer-in-its-window is blocked on —
cannot form, because **GC never issues a pending exclusive request.** A
non-blocking try either succeeds (and then, by flock semantics, at that instant
there are **zero** shared holders — so nobody is mid open→flock, and GC waits on
nothing: it has no outgoing wait edge) or fails immediately, leaving no queued
request to block any shared acquirer. On **Windows** this is the decisive point:
a *pending* `LockFileEx` exclusive *does* block later shared requests, so GC uses
`LOCKFILE_FAIL_IMMEDIATELY` and never pends. On **unix** a pending `flock`
exclusive does not block new shared acquires in the first place; the non-blocking
poll is still used so the two platforms share one argument.

This holds even though vault writes pervasively nest a `.vp-locks` acquire under
an outer `.vp-locks` lock: a committer holding the repo-root key then calling
`vaultfs.Delete` (`pruneMirrors`, the merge heal, `ApplyDelete`) or
`WriteDepartureRecord`, and a non-root nest where `UpsertSessionByKey` holds the
sessions-**directory** lock and then takes a note-path lock. Each such nested
acquire simply takes `.gc` shared again; none can deadlock GC, because GC has no
outgoing wait edge. They only make the vault **non-quiescent**, which makes GC
abort — the intended behaviour.

> **Correction to the 2026-09-27 amendment's audit.** That amendment stated a
> root-key holder "never acquires a per-path key, with the one existing exception
> of `pruneMirrors`." That is stale: `vaultfs.Delete` under the merge heal and
> under `ApplyDelete`, and `WriteDepartureRecord`/`RemoveDepartureRecord` under a
> lifecycle root token, all acquire a non-root per-path key while holding the
> root key. This does not affect the pre-existing deadlock argument (those nests
> take their outer lock first and the inner key is strictly a leaf), and it does
> not affect the GC argument (GC has no outgoing wait edge regardless).

### Why the split is closed

GC unlinks a sidecar only while holding `.gc` exclusive, which it obtains only at
an instant with **zero** shared holders — i.e. no process is in any sidecar's
open→flock window. So `flockTryExclusiveFile` returning `ok=true` proves the
sidecar is unheld **and** not mid-creation, and the `os.Remove` cannot race an
`O_CREATE`+flock. The vault root's own sidecar is swept like any other, and this
is safe because `.gc` separates *mid-acquire* from *finished-acquire*: a holder
still INSIDE `openLockFile`/`flockExclusive` (the open→flock window) keeps `.gc`
shared, so GC cannot take `.gc` exclusive and aborts; a holder that has FINISHED
its acquire — a committer mid-`git fetch`, say — holds ONLY its sidecar and NO
`.gc`, so GC takes `.gc`, finds that sidecar held (`flockTryExclusiveFile`
returns `ok=false`), SKIPS it, and may still sweep OTHER unheld sidecars. GC
never waits on a network-holding lock. A swept, unheld root sidecar is recreated
by the next committer cleanly, as *Consequences* already notes a crash-left
marker is recreated. This closes "two holders on two inodes for one **key**" —
not "one **file**", which the
`canonicalKey` symlink residual still permits and which is out of scope here.

### Scope and limits

- **Named-path lock openers are out of GC scope.** `TryAcquireFile` (the clone
  lock) and `AcquireFileWithTimeout` (the host-local `palace/.local/locks/` index
  locks) open caller-named paths **outside** `<vaultRoot>/.vp-locks/`, so GC never
  unlinks them and they take no `.gc`. The model-cache download lock holds across
  the network on purpose, but its sidecar lives under `modelCacheDir/.vp-locks/`,
  **not** the vault's — also out of scope. A future "sweep every lock dir" must
  not inherit this amendment's quiescence argument for those directories.
- **Quiescence is the chosen trade-off.** GC is a no-op/abort whenever the vault
  is active (a long `git fetch`/merge holding the root lock, an in-flight capture
  holding the sessions-dir lock, any writer mid open→flock). This is accepted
  deliberately over the invasive alternative — threading a lock-held inner-flock
  variant through every nested writer so GC could run concurrently — which would
  reintroduce "GC waits on a network-holding lock." The litter is empty and
  harmless, and GC is an occasional operator action, so a correct no-op beats any
  removal under concurrency.
- **🔴 Never promote `.gc` from shared to exclusive on one fd.** `flock` converts
  a same-fd lock by drop-then-reacquire (a visible window); Windows `LockFileEx`
  refuses the in-place upgrade with `ERROR_LOCK_VIOLATION`. Close and reopen, or
  use a distinct fd.
- **Platform/NFS.** The argument is local-filesystem `flock`/`LockFileEx` only.
  `flock` over NFS is unreliable across clients, so a shared-filesystem vault root
  is outside what `.gc` promises — the same caveat the *Platform scope* section
  makes for the per-path locks.

### Pins

`internal/vaultlock`: the shared-primitive and `flockTryExclusiveFile` unit
tests; the `SweepDeadLocks` tests (removes an unheld sidecar, skips a held one,
aborts removing nothing while a `.gc` shared holder exists, no-op on timeout); the
split-revert test (coordination present ⇒ GC aborts and no split; coordination
absent ⇒ unlink + a fresh `O_CREATE` yield two inodes for one key, and both
holders' exclusive flocks succeed at once — mutual exclusion lost); the
blocking-revert leg (a blocking `.gc` exclusive stays blocked while a shared
holder exists, so a blocking GC would hang and remove nothing — which is why the
production acquire is a non-blocking poll). `internal/storage`: `GCLocks`.
`cmd/vp`: `cmdVaultGC` registered **without** `mutates()`; `internal/sourceaudit`
asserts it is declared ungated (it reaches no vault-write funnel sink).

## References

- Lock primitive: `internal/vaultlock/` (`vaultlock.go`, `flock_unix.go`,
  `flock_windows.go`)
- Write-path call sites: `internal/vaultfs/write.go`;
  `internal/storage/` (`vaultlock_write.go`, `drawers.go`,
  `knowledge_graph.go`, `tasks.go`, `config.go`, `project_dirs.go`)
- Gitignore registration: `internal/storage/git.go`
  (`CanonicalGitignorePatterns`); path refusal:
  `internal/vaultfs/safety.go` (`IsRefusedWritePath`)
- The write-gate audit that surfaced the hole: `mcp-surface-handshake`
  Phase 2 (see ADR-002 references and PRD §1.1)
- Locked-RMW combinator (1st Amendment) — **DELETED** (3rd Amendment):
  `storage.(*Vault).EditResume`, `internal/tools/thread_tools.go`,
  `internal/tools/carried_tools.go`, and `internal/mdutil/` no longer exist; they
  survive only in git history. The TOCTOU fix in `internal/storage/tasks.go`
  (`CreateTask`) **does** survive — `CreateTask` outlived the editor that was its
  second caller
- Surviving `resume.md` writers (3rd Amendment): `internal/storage/project_dirs.go`
  (`(*Vault).WriteResume` — whole-file, behind `vp_update_resume`) and
  `internal/vaultfs/write.go` (`Edit` — surgical, behind `vp_vault_edit`, the
  routine wrap path). Cap detection: `internal/check/resume.go`
  (`vp check --check resume-caps`)
- Amendment coverage: `internal/storage/project_dirs_test.go`,
  `internal/storage/tasks_test.go`, and the full-stack
  `internal/integration/resume_cas_test.go`
  (`TestIntegration_UpdateResumeStaleWriteRefused` — `vp_vault_edit` as the
  racing writer; it replaces the deleted `resume_editors_concurrent_test.go`).
  See `doc/TESTING.md`
- Compare-and-set writer (2nd Amendment): `internal/storage/project_dirs.go`
  (`(*Vault).WriteResume`, `ResumeConflictError`); the conflict sentinel
  `internal/vaultfs` (`ErrShaConflict`); the required guard in
  `internal/tools/context_query_tools.go` (`vp_update_resume`; amended
  2026-09-28, was `context_tools.go`); the read-path digest
  in `internal/context` (`Resolver.ResolveDigest`, hashing RAW pre-expansion
  bytes) surfaced by `vp_get_resume` / `vp_get_workflow` (`sha256`) and
  `vp_bootstrap_context` (`resume_sha256`); the templates that thread it
  through: `internal/templates/templates/commands/{wrap,cancel-plan}.md`
- Formerly listed as still open, both closed (amended 2026-09-28):
  `windows-lockfileex` (real locking on Windows) — closed by the 2026-08-18
  amendment (`internal/vaultlock/flock_windows.go`); and
  `unlocked-rmw-writers-beyond-resume` (absorb's `workflow.md` / `knowledge.md`
  / `doc/*.md` writes took no `vaultlock`) — absorb now holds `vaultlock.Acquire`
  across each destination's read-dedup-append (`internal/absorb/writer.go`,
  since 2026-07-22)

## Amendment 2026-11-19 — the lock primitive refuses an ambient vault under test

A test that appended to the operator's configured vault was refused at the
append primitive, but only after `vaultlock.Acquire` had created
`<vault>/.vp-locks/`, `.gc` and a lock sidecar (never unlinked) and
`EnsureVaultDir` had created the project directory. Both now refuse first.

- Every `vaultlock` function that creates or removes something on disk calls
  `surface.GuardTestPathWrite` as its **first statement**, ahead of any lock:
  `acquireGCShared` (the first effect of `Acquire`, `AcquirePair`, `TryAcquire`,
  `AcquireWithTimeout`, `AcquireHeld`), `acquireGCExclusiveBounded`,
  `sweepDeadLocks`, `TryAcquireFile`, `AcquireFileWithTimeout`; and
  `(*Vault).EnsureVaultDir`. A no-op outside `go test`.
- **No panic-capable seat may run after a lock is held.** `openLockFileNoGC` runs
  after the `.gc` shared flock is taken and carries no seat; it is reachable only
  through `openLockFile`, which calls the seated `acquireGCShared` first, and
  `TestFilesystemEffectsAreSeatedFirst` re-proves that on every run.
- `AcquirePair` is the one sanctioned nested acquisition, so its second leg is the
  one place a refusal could fire with a lock held (the verdict reads live
  filesystem state). `acquireSecondLeg` releases the lower lock on every way out
  that is not success, by a deferred release driven by a success flag (no
  `recover`, so the tripwire's panic reaches the caller unchanged).
- The nested holders that take a per-path lock under a caller's root lock
  (`vaultfs.WriteDepartureRecord` and `RemoveDepartureRecord`) rely on every
  caller releasing the root lock by `defer`; that is true of all `AcquireHeld`
  call sites today and is not enforced by a test.
- Not covered: other raw directory creation in the vault (`internal/archive`'s
  `MkdirAll` of the transcripts directory, absorb's backup directory), filed as a
  follow-on.

## Amendment 2026-11-22 — vp sweeps its own lock sidecars (bounded, rate-limited, cursor-rotating)

The 2026-10-27 amendment gave the sidecars a safe collector but left it reachable
only from the manual `vp vault gc`. `.vp-locks/` grew to 174,905 files in one vault
before an operator ran it. The housekeeping now runs by itself. Nothing about the
safety argument changes; only *when*, *how much per pass*, and *how long each hold
lasts*.

### Decision

- **One core, bounded.** `vaultlock.sweepDeadLocks` stays the only sweep. It now
  takes `SweepOptions` (zero value = the manual `vp vault gc` behaviour: one hold,
  no age filter, two-second poll): `MinAge`, `BatchSize`, `MaxPerPass`, `HoldMax`,
  `Timeout`, `AcquireTimeout`, `Cursor`. `SweepReport` gains `Examined`,
  `NextCursor`, `Partial`; `Quiescent` keeps its meaning (at least one `.gc`
  exclusive hold was obtained). `vp vault gc` and its JSON v1 are unchanged.
- **Age is a cost filter, never the proof.** A sidecar younger than
  `DefaultSweepMinAge` (20 h) is skipped without a probe. mtime is creation time
  and flock never touches it, so a 20-hour-old sidecar can be held right now; the
  non-blocking probe under `.gc` exclusive remains the only safety proof.
- **`.gc` is released between batches.** Each batch takes `.gc` exclusive by the
  existing bounded non-blocking poll, ages/probes/unlinks inside that one hold, and
  releases it; a 20 ms pause (`gcAcquirePoll`) follows so writers woken by the
  release can take `.gc` shared before the next non-blocking try can barge. A
  writer's worst stall per pass is one hold, capped by `HoldMax` (25 ms hook, 40 ms
  tidy) plus one item's overrun. A pass that cannot take `.gc` for its first batch
  returns `Quiescent=false` and removes nothing; one that loses it later stops with
  `Partial=true` and keeps what it removed. Neither is an error.
- **A rotating cursor guarantees forward progress.** Candidate names are put in
  circle order after `Cursor` and cut to `MaxPerPass`, young and held entries
  counting, so an entry is examined within `ceil(N/MaxPerPass)` passes however many
  young or held entries sit ahead of it. The cursor is a *hint*, never a
  correctness input: a stale or garbled one costs a re-examination, and the probe
  under `.gc` is untouched.
- **Rate limit and cursor live in one marker, `.vp-locks/.gc-swept`.** Its mtime is
  the last claim; its body is `cursor=<name>`. It does not end in `.lock` (never
  enumerated) and is not `.gc`. `.vp-locks/` is gitignored in every vault
  (`CanonicalGitignorePatterns`), skipped by the tidy classifier and listed in
  `departure.MachineLocalDirNames`, so the marker creates no sync dirt. The claim is
  best-effort coalescing, not mutual exclusion: concurrent callers can each start a
  pass, they serialize on `.gc`, and the loser reports busy/partial. The cursor is
  persisted by compare-and-set inside the **final** exclusive hold (re-read the
  marker, write only if it still equals the cursor the pass started from), so
  cursor writers are serialized by `.gc` itself and a delayed earlier pass cannot
  roll it back. A pass that ended having lost `.gc` writes no cursor; it still
  back-dates the marker mtime (`BusyRetry` / `MoreRetry`) so a retry is soon.
- **Two seats, both in shared layers.** `internal/hook` step 3b2 (after
  `sweepClaimsBestEffort`; the Claude hook is registered for SessionEnd, Stop and
  PreCompact — there is no SessionStart — so it fires every assistant turn and the
  common path is one `os.Stat` of the marker) and `storage.TidyVault` after the
  commit/push (apply path only; covers `vp vault tidy` and the MCP `vault_tidy`
  tool). Each vault is swept by the sessions of its own projects and by the tidy
  run against it. Codex-only hosts are not covered by the hook seat (Codex SessionEnd
  has a 3 s ceiling and SessionStart no vault resolution); they get tidy.
- **Best-effort, non-fatal.** Busy, partial, every error and every panic are
  swallowed at debug level and never fail a hook or a tidy, with one exception: the
  under-test tripwire panic (`surface.GuardTestPathWrite`) is re-raised, because
  swallowing it would make the hermetic protection vacuous. The hook's ~250 ms is a
  SOFT budget under a local-filesystem assumption, checked between operations; one
  slow syscall can overshoot it, and enumeration (names only, no lock) is not
  interruptible. A pass over a 175k-entry directory is estimated at 100–170 ms
  (measure with `VP_LOCKGC_MEASURE=1`); steady state is under a millisecond.

### Why the split stays closed

Unchanged and re-pinned. Every `probe` and `unlink` happens inside a `.gc`
exclusive hold; `TestSweepInterleavesWithAcquirerAcrossBatchBoundary` parks an
acquirer between its sidecar open and its flock (through the test-only
`testHookAfterSidecarOpen` seam in `openLockFile`, a nil-checked package variable
assigned only from `_test.go`) across a forced batch boundary, and shows the batch
cannot take `.gc` while it is parked and no inode is removed or recreated. Its
trace helper (`liveTrace`) also checks the REAL `.gc` state at every emitted
`probe`, `unlink`, `cursor-commit` and `cursor-skip` event (a fresh shared try on
`.gc` must fail), so a sweep that acts outside an exclusive hold fails the test.
That check sees only events the code emits: it would not notice an unlink that
emits nothing. That the single `os.Remove` and the cursor write sit inside the hold
is pinned by source order (`TestFilesystemEffectsAreSeatedFirst` asserts that
`commitCursor` is invoked once, after the hold-start event and before every
non-deferred `gcRelease()`), not by the trace. The per-batch release is also
deferred, so a panic inside a hold (which both seats recover and carry on from)
cannot strand `.gc` exclusive for the life of the process; the explicit release on
the normal path and the deferred one are idempotent. A real filesystem error taking
`.gc` on a later batch returns the report of what earlier batches removed, flagged
`Partial` with a cursor, alongside the error.

### Seats

`SweepDeadLocksIfDue` and `touchMarker`/`backdateMarker` are seated first with
`surface.GuardTestPathWrite`. The cursor compare-and-set (`casMarkerCursor`) runs
inside the final `.gc` hold and **deliberately has no seat**: a panic-capable seat
after a lock is held would strand `.gc` (the 2026-11-19 rule). It is a private
post-seat helper whose only caller is a closure: `SweepDeadLocksIfDue` stores a
func literal in `SweepOptions.commitCursor` and `sweepDeadLocks` invokes it. The
proof is therefore by reference, not by call: `TestFilesystemEffectsAreSeatedFirst`
fails on ANY mention of `casMarkerCursor` in the package's non-test code (a call, a
func-value assignment, a package-level literal) other than inside a literal
assigned to `.commitCursor` within `SweepDeadLocksIfDue`, whose first statement is
the seat. The sourceaudit baseline is keyed by function, so a NEW raw write added
inside `sweepDeadLocks` would stay hidden behind its existing entry; the tests above
pin the seat and the hold order, and a change to those functions needs a human read.

### Version skew

The automatic path raises exposure to any still-running `vp` older than the
2026-10-27 amendment, which never took `.gc` shared. All hosts are v11.2.0 and the
oldest live `vp mcp` seen was from Nov 21, so none exists today; stated, not
assumed. No MCP surface version bump: no tool name, parameter or output changed.

### Out of scope

Bulk operations that mint one sidecar per file (the real generator of the 174,905)
should hold one coarse lock or sweep at end of run; a `vp check` row for
`.vp-locks` population; named-path and model-cache lock directories (the scope
limit above still holds and must not inherit this amendment's quiescence argument).

## Amendment 2026-12-17 — a session exit commits what it wrote, through a detached child

### Why

A wrap runs `vp vault tidy` while the session is still alive; the SessionEnd
hooks of the panes the operator then exits write their own transcript archives
and re-point `archive:` on their session notes AFTER that tidy. The vault reads
"would sweep" for the artifacts the exit itself produced. A SessionEnd hook
cannot commit them itself: it has no deadline of its own (Claude's is 30 s,
Codex's is 3 s), and a git child killed mid-`add` leaves `.git/index.lock` or a
half-staged index.

### What the hooks do, and what they do not

**Neither hook runs git or takes the vault root lock, and neither blocks in
`Acquire` or holds a lock while it waits** (2026-12-20: the Codex hook retries its
non-blocking receipt try-locks inside its own deadline; see that amendment). Each
collects the vault-relative paths it wrote (`hook.OwnedSet`, armed before its
first write and appended as each writer succeeds, independent of whether the
archive succeeded) and hands them to the detached `vp drain archives` child as
repeated `--owned` flags (`--commit-only` when no ingest is wanted). The child
has no hook deadline and calls `storage.CommitOwnedCaptureArtifacts`, which
commits exactly the validated `--owned` paths (and, under `--receipt-manifest`,
the receipt note and the notes the child itself wrote or re-pointed; see the
2026-12-20 amendment), LOCALLY, through the unchanged seated path
(`CommitAndPushPaths`: git_enabled gate, the blocking vault root lock,
pending-departure guard, pathspec commit, hostname stamp). It never pushes; the
next harvest, tidy or sync does. The commit runs before the child's config load
and ingest, so neither an unloadable project config nor an excluded transcript
tier can skip it. The ADR's lock order is unchanged: the hook holds no per-path
lock when it exits, and the child takes the root key with no per-path lock held.
Concurrent children queue on the blocking root lock; a later one finds its
paths already committed and does nothing.

What counts as a capture artifact is `sweepRules`/`classifyDirty` and nothing
else: the owned list is validated against that same classifier (a path that is
absolute, escapes the vault, is not clean, or is not a sweepable artifact is
dropped), and the scoped status (`git --literal-pathspecs status … -- <owned>`)
never sees anyone else's dirt. The project `.surface` stamp is owned only when
the run changed it (compared against a snapshot taken before the first write; a
read that cannot prove "unchanged" does not claim it).

### The departed-project check now runs BEFORE staging

`refuseDepartedInCommit` used to run inside the path commit, AFTER
`stageAndCommitLocked` had staged the paths; a refusal then rewrote the index to
put it back. The shared staging path now runs `refuseDepartedBeforeStaging`
first: the tracked-change form (`git diff HEAD`) plus an untracked listing
(`git ls-files --others --exclude-standard`), because a new transcript pair or
note is untracked until it is staged and `git diff HEAD` does not list it. A
refused commit leaves the index byte-for-byte as it was. This covers every
caller of the shared path (tidy, harvest, `vp vault commit`, this commit).
`refuseDepartedInCommit` stays as the backstop inside the commit.

### Documented limitations (accepted; not closed in code)

1. **Same-path worktree race.** The commit takes WORKTREE bytes for each named
   path (that is what a pathspec commit means), and ordinary per-path writers do
   not take the root key. If another writer edits the same owned path between
   our write and the commit, its bytes ride our commit. Paths outside the owned
   list are never staged or committed and other writers' staged entries stay
   staged. Exact byte ownership is not claimed.
2. **Delete/rename between the scan and the commit.** Entries whose scoped
   status shows a deletion or rename are skipped, but that status is read
   BEFORE the commit takes the root lock. A tracked owned path deleted or
   renamed after the scan is staged as a deletion and committed: it is the same
   owned path, not a foreign one. There is no locked recheck;
   `TestCommitOwnedCaptureArtifacts_DeleteAfterScanIsCommittedAsOwnedDeletion`
   pins the behavior.
3. **Vault move or departure between launch and child.** The child acts only on
   the vault root captured in its argv and never resolves a new binding. A
   recorded departure is refused by the commit path (before staging, see above);
   a root that no longer exists is one logged failure and exit 0; a path that was
   deleted or renamed is skipped. A move operation is responsible for committing
   whatever it moves; the child never follows it.
4. **A brief dirty window.** The artifacts are dirty from the hook's last write
   until the child's commit lands (seconds). A failed launch, a busy or wedged
   lock, a foreign merge/rebase in progress, or `git_enabled = false` leaves
   them for the next tidy.

## Amendment 2026-12-18 — single-field session-note writers refuse before they write, and SessionEnd rescoring never waits

### Refuse before the write

Four writers change a fixed set of fields of a session note they just read:
`TryLinkArchiveToSessions`, `TryScoreUnscoredNotes` (friction scoring),
`BackfillArchiveLink` and the dedupe relink (`RelinkArchive`). If the write-side
normalization guard would also repair prose they do not own, they refuse. They
now refuse on the marshal result, BEFORE the note lock and the write
(`tryWriteSingleFieldSession` non-blocking, `writeSingleFieldSession` blocking),
so a refused note is byte-for-byte unchanged. Previously `RewriteSession` wrote
the normalized bytes and the writer refused afterwards. `RewriteSession` itself is
unchanged: its prose-owning callers (the summarizer, the enrichment drain,
`UpsertSessionByKey`'s merge) still normalize and report. The seam is per entry
point, never a boolean threaded through the shared writer.

### `BackfillArchiveLink` is all-or-nothing on identity

Under the one sessions-directory lock it first PREFLIGHTS every candidate (one
shared candidate filter chain) and refuses the whole call on an identity conflict
before any write. The preflight is detection only: the write pass re-reads each
note right before writing it, re-checks the conflict, and changes only the fields
Backfill owns. The summarizer and the enrichment drain rewrite notes WITHOUT the
directory lock, so a cached preflight snapshot written back would erase their
prose. A note-path lock spanning read and write for every single-field writer
would close the remaining (pre-existing) window; it is not part of this change.

### SessionEnd rescoring is non-blocking and best-effort

`TryScoreUnscoredNotes`, called only by the SessionEnd/PreCompact hook, never
waits: a held sessions-directory lock returns `ErrSessionsDirLocked` with nothing
scored, and a held note lock (`ErrSessionNoteLocked`) or a normalizing note is
skipped while the scan continues. A hook that Claude kills at its timeout never
hands off its capture artifacts, so waiting is the costlier failure. The contract
is BEST-EFFORT: a skipped note or a missed directory lock is retried only if
another SessionEnd or PreCompact event for the session occurs; there is no
durable retry queue. The hook owns the one Warn and still owns and counts every
path that was scored.

## Amendment 2026-12-20 — a Codex SessionEnd that loses the receipt lock retries, then hands the receipt to the drain child

### Why

A daemon restart ends every live Codex session of a project at once, so N
SessionEnd hooks race for one sessions-directory lock. `WriteCodexArchiveReceipt`
took it with a single non-blocking attempt: the loser kept its archive pair but
got no receipt and no manifest back-link, and its follow-up was `--commit-only`,
which writes nothing. Six concurrent real hooks left 1 receipt (5 of 5 runs).

### What changes (the 2026-12-17 claims are edited above)

- **The hook retries; it still never blocks.** It calls the receipt sequence
  through `capture.RetryReceipt` inside the SAME 2.6 s budget that bounds its
  archive. Every lock in the sequence stays non-blocking (the sessions directory,
  a session note, the archive manifest); the retry waits 2-10 ms between whole
  attempts, in a timer/context select, holding NO lock. A hook never calls
  `Acquire`. The retry is limited to those three lock sentinels
  (`ErrSessionsDirLocked`, `ErrSessionNoteLocked`, `ErrManifestLocked`);
  a normalization refusal, a malformed manifest or any other error is permanent
  and returned at once.
- **Admission control.** The first attempt is always made (today's single-call
  behaviour). A retry starts only if the remaining budget is at least
  max(2 x the longest attempt seen in this call, 250 ms): the writer is not
  preemptible, so an attempt the budget cannot cover is not begun. 250 ms is about
  4.6x a receipt attempt measured on a 1806-note copy of a real sessions
  directory (47-55 ms).
- **The receipt moves to the child when the hook cannot finish it.** A failed
  receipt, or one not attempted because the archive step already spent the hook's
  budget, launches `vp drain archives --first <sha256> --owned <pair> ...
  --receipt-manifest <manifest>` instead of `--commit-only`. The child writes the
  receipt through the same retry helper under a 30 s bound (it may give up
  slightly before 30 s: the same admission cutoff applies), then commits, then
  ingests. `--receipt-manifest` is refused unless it is one of the validated
  `--owned` paths, sits under `Projects/<project>/transcripts/`, ends in
  `.manifest.json`, and names a `codex-raw` archive; the session id comes from the
  manifest, never from the argv. A refusal writes nothing and the owned pair is
  still committed.
- **The child's commit set grows by exactly what the child wrote.** The receipt
  note and every note the link step re-pointed (also on a partial failure) join
  the owned commit. All receipt locks are released before the commit takes the
  vault root lock, so the lock order is unchanged.
- **Idempotent.** The receipt is an upsert by `codex-session-end:<session id>`,
  already-correct links are left alone and a matching back-link is a no-op, so a
  hook that finishes after its child, or a second SessionEnd for the same
  session, converges on one note and one link.

### Residuals (accepted; not closed in code)

1. **The writer is not preemptible.** Any admitted attempt that is an outlier can
   outlast the remaining budget, not only the first; a single attempt that itself
   exceeds the hook's ceiling is today's pre-existing exposure, unchanged. A
   follow-on makes the sessions note scan context-aware.
2. **Launch failure.** `LaunchArchiveIngester` logs one Warn and drops a failed
   launch; the receipt is then retried only by the next SessionEnd or tidy.
3. **The child's bound.** A lock held for more than about 30 s ends the child's
   retry (one Warn; the pair is still committed, the receipt is left).
4. **Contention costs time.** Under heavy contention the hook may now use up to
   ~2.6 s instead of ~26 ms.
5. **Commit policy still applies.** With `commit_capture_artifacts` off or git
   disabled the receipt is written but left uncommitted, as for every capture
   artifact; the receipt hand-off passes its `--owned` list regardless and the
   child's commit step re-checks the opt-in.
6. **Receipts lost before this change are not backfilled.**

## Amendment 2026-12-21 — git deadlines end the process group; the shared `info/exclude` lock

**Status:** Accepted (shipped in the v12.2.4 build: `9cc2bc1`, `d799604`, `7a27f63`; item 3 records `caea1d3`, which shipped earlier, in v12.2.3).

The root lock can be held across git calls (a fetch, a merge, a commit, a push), so what a git
deadline does decides how long the lock is held.

1. **A deadline ends the whole process group.** A lifecycle or `gitCmd`-family git call runs through
   `internal/gitproc`: git gets its own process group and the deadline kills the group, so a child (ssh
   on a stalled link, a filter, a credential helper) can no longer keep the output pipe, or the vault
   lock, past the limit. The limits are 30 seconds for the small network calls (`ls-remote`, a remote's
   live tip, the publish push of `init` and `delete`) and 30 minutes for the project-sized steps
   (`lifecycleNetTimeout`, `lifecycleBulkTimeout`, `internal/storage/lifecycle_git.go`). On Windows
   `gitproc` is the plain `os/exec` call and only `git` itself is killed. An interrupted `vp` (SIGINT,
   SIGTERM, SIGHUP, SIGQUIT; or `vp mcp` shutting down) kills every live git group. If vp itself is
   SIGKILLed, a child can outlive it until ssh's keepalive expires; it holds no vp lock, because the
   lock file is close-on-exec.
2. **Network git never prompts.** `fetch`, `push`, `pull`, `clone` and `ls-remote` run under ssh
   `BatchMode=yes` with `ServerAliveInterval=15`, `ServerAliveCountMax=4` and `ConnectTimeout=20`,
   composed onto the operator's own ssh command (`internal/gitenv/sshbatch.go`). A process group
   cannot read the terminal, so a passphrase-protected ssh key must be in ssh-agent: a prompt fails
   clearly instead of waiting out the limit. A commit that needs a passphrase-protected ssh signing key
   outside ssh-agent can likewise stall until its deadline (the vault commit runs through `gitCmd`,
   `internal/storage/vaultsync.go`).
3. **vp's git reads take no `index.lock`.** `SafeGitEnv` sets `GIT_OPTIONAL_LOCKS=0`
   authoritatively, so a read never races a committer for the lock this ADR's repo-root key serializes.
4. **One lock outside `.vp-locks`.** `internal/gitexclude` serializes appends to a clone's
   `.git/info/exclude` with `vp-ignore.lock` in the git COMMON dir (`vaultlock.AcquireFileWithTimeout`,
   a 10 s wait budget). It is used by `vp worktree create`, `vp paths --tmp --unit`, the project
   ignore reconcile and `CLAUDE.local.md`. It guards a project clone's exclude file, not a vault path.
   This amendment makes no claim about its order relative to the vault root lock.

## Amendment 2026-12-23 — a left-over `index.lock` is named, never removed

**Status:** Accepted.

A git killed while writing the index leaves `.git/index.lock`, and every later index write fails on it.

1. **The failure says so.** A failed git command whose own text names `index.lock`, while the file
   exists, carries its path and age, the command that checks for a holder on this OS, and the removal
   command (`internal/storage/index_lock.go`). The same text is attached when an index-writing git
   command is killed at its deadline and an `index.lock` is present, whether or not git's text names it.
   The error types are unchanged, and output parsed on success is never touched.
2. **vp never removes the lock of an existing vault** (`vault init`'s restart is item 4). Another process may own it, and git closes the lock's descriptor while
   it still holds the lock, so no file-descriptor scan can tell.
3. **Copy and full delete refuse before their marker**, the dry run included. Without this a run over a
   lock left its files and marker behind, with a rollback that failed on the same lock. A redo that only
   publishes needs no index and is not gated.
4. **`vault init` is unchanged:** its re-run of an init no remote holds removes the directory that run
   made, lock included, and starts over.

## Amendment 2026-12-23 — an unfinished git operation is reported, never repaired

**Status:** Accepted.

A vault left mid-merge, mid-cherry-pick, mid-revert, mid-rebase, mid-sequence, or with unmerged files was
named only when a pull or sync refused over it.

1. **One probe.** `unfinishedOperation` (`internal/storage/vaultsync.go`) serves the guard and the report,
   so they cannot disagree. The guard's probe order and messages are unchanged.
2. **Two readers.** `vp check --check vault-git-state` fails on an unfinished state and gives the steps by
   hand, work saved first. The bootstrap carries `vault_git_state` and one alert line, which takes the
   `vault_dirt` line's place. Both only read.
3. **An old lock is unverified, never a failure.** Past 5 minutes (35 while a lifecycle marker is pending)
   the row is `info` and the bootstrap says vp cannot tell whether a process still holds it.
4. **The delivery templates write only on `pass` or `skip`.** `restart`, `wrap` and the epic rollout run
   this one row before their first write; any other verdict, or a call that cannot run, skips or stops the
   writes.
5. **What a state does not block.** git refuses vp's commits only mid-merge and mid-cherry-pick. Mid-revert,
   mid-rebase, mid-sequence and with unmerged files a vp commit of other files can succeed: a revert's
   marker is then removed by git, and commits made during a rebase are orphaned by `--abort`. This
   amendment reports those states; it does not stop such a commit. The rebase case is task
   `vp-commits-during-a-rebase-are-lost-on-abort`.
6. **A young merge may be vp's own.** A `MERGE_HEAD` younger than 5 minutes (the lock's limit), with
   nothing else found, is `info` with no recovery steps, and the bootstrap is silent. The
   uncommitted-changes alert is held back too, because the dirt may be that merge's.
7. **A probe that fails is said.** The bootstrap carries `vault_git_state: unknown` and stops advisories.

## Amendment 2026-12-23 — a writer probes before it writes into a vault

**Status:** Accepted.

While a vault is mid-merge, mid-cherry-pick, mid-revert, mid-rebase, mid-sequence or holds unmerged entries,
`vp_manage_task` and the memory harvest write nothing into it (`internal/storage/unfinished_vault.go`,
`unfinishedOperation`). An `--abort` can discard a tracked write, so it is refused before it is made.

1. **The task gate** (`RefuseWriteToUnfinishedVault`) covers every `vp_manage_task` action. It probes with no
   lock. Only when that probe is not clean does it take the vault root lock and probe again, so a running vp
   merge is waited for and a healthy vault never waits. The lock is released before any per-path lock, so
   nothing new nests. It fails closed: an unreadable `git_enabled`, git not available, a broken repository and
   a failed probe refuse. Git disabled by the operator, no repository and a nested vault pass.
2. **The harvest gate** (`DeferForUnfinishedVault`) is one probe and never the root lock. Unfinished, or a
   failed probe, defers the whole harvest: nothing is read, copied or deleted. A dry run is not gated; it writes nothing. Where git cannot be inspected it
   passes, and the harvest keeps the originals as before.
3. **Hooks.** Neither gate makes a hook wait on the root lock. The harvest's own commit still takes that lock
   when there is something to commit, as it did before these gates; the 2026-12-17 amendment's rule, that a
   hook leaves capture commits to the detached child, is unchanged.
4. **The window.** An operation started after the probe is not seen.
5. **Committers are guarded** by the amendment below.

## Amendment 2026-12-23 — vp makes no commit over an unfinished git operation

**Status:** Accepted.

git takes a path-scoped commit mid-rebase, mid-revert, mid-sequence and over unmerged entries. Such a commit
is orphaned by `--abort`, carries conflict markers, or makes git forget the revert. vp now makes none, in any
of the six states, and writes the same one line the two gates above write.

1. **Where.** Each committer runs the guard before it stages anything: the path committers, the removal and
   prune commits, rename and project delete, the vault id back-fill and the authored-only migration. Commands
   that write before they commit (copy, delete, rename, template reset, dedupe, the config retirement, tidy,
   sync) run it before their first write. The sourceaudit rule `vault-commit-past-unfinished-operation` keeps
   the set closed.
2. **The lock.** `refuseUnfinishedCommit` takes no lock and is for a caller that holds the vault root lock.
   A caller that does not uses `RefuseWriteToUnfinishedVault`, which takes it only when the first probe is not
   clean. Either way a running vp merge is waited for, not refused. The backstop inside `commitOnlyPathsFor`
   does not probe.
3. **Exempt.** The derived-heal and untrack commits finish vp's own merge, so they run unguarded. A lifecycle
   command's redo, which publishes or rolls back an interrupted run, happens before its guard.
4. **A refusal that comes late** (the operation started after a gate passed) reports the files as written but
   not committed: a task write (`commit: "failed"`), a harvest (deferred, native files kept), a scaffold or
   init (skipped).
5. **Not covered.** An operation started between a probe and its commit is not seen, and a commit on a
   detached HEAD with no operation is still made.

## Amendment 2026-12-24 — a migration probes before it writes

**Status:** Accepted.

The committer amendment above names two migrations. The others rewrote files in an unfinished vault and left
only the commit refused, so an `--abort` could discard the migration and its writes could mix with a conflict
resolution. Every `vp migrate` subcommand that writes is now gated (`cmd/vp/migrate_gate.go`).

1. **One gate, on the written root.** `gateMigration` is given the root the run will write. A migration that
   takes `--vault` gets its root from `openMigrationVault`, which calls it; `kg-filenames`, `vibevault` and
   `mempalace` resolve their vault differently and call it themselves. A table test walks the command registry,
   so a new subcommand without a row fails.
2. **A writing run** runs `RefuseWriteToUnfinishedVault` before its first change and exits 1. Vault content,
   the index and the refs are as they were; the guard's lock can leave empty files under the ignored
   `.vp-locks/`.
3. **A dry run** is warned by `DeferForUnfinishedVault`: this probe takes no lock, so it creates no lock file
   and waits for nothing. It passes what it cannot inspect, and a running vp merge can be warned about.
4. **The storage guards stay.** The authored-only migration and the config retirement keep their own guard in
   front of their commits, which is why `authored-only-palace` still refuses its dry run: after the warning, its
   own guard takes the vault lock, can leave empty lock files under `.vp-locks/`, and refuses.
5. **Passes.** Git disabled by the operator, no repository and a nested vault, as for the task gate.
