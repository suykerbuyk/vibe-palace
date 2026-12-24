# Vault lifecycle: new vaults, moving projects, and per-host bindings

This guide covers the commands that create a vault, move projects between
vaults, and bind a project to a vault on one host:

| Command | Runs on | What it does |
|---|---|---|
| `vp vault init` | the host creating the vault | Creates a new, empty vault and publishes it to every remote |
| `vp vault copy` | the **receiving** vault | Copies projects in from another vault's published remote (with `--as <newname>`, copies one project under a new slug) |
| `vp vault rename` | the vault that holds the project | Renames a project from one slug to another in place, in one published commit that writes a `renamed` departure record |
| `vp vault project delete` | the vault the projects **leave** | Deletes projects in one published commit that writes their departure records |
| `vp config bind` | each host | Binds one or more projects to a vault in this host's global config |
| `vp vault clone --bind` | each other host | Clones a published vault and binds projects to it in one step |
| `vp vault id` | the host that owns the vault | Shows a vault's id and name, back-fills them onto an existing vault, or regenerates a rehearsal copy's id |
| `vp vault register` / `unregister` / `default` | each host | Records, forgets and chooses the default among the vaults this host's registry knows (`[vaults.<label>]` in the global config) |

The design and its reasoning are in two ADRs:
[ADR-012](adr/012-vault-resolution-precedence-and-host-project-bindings.md)
covers how a host resolves a project's vault, and
[ADR-013](adr/013-vault-project-lifecycle-and-departure-records.md)
covers the lifecycle commands and departure records. `vp <command> --help`
is the authoritative flag reference. This guide describes behaviour as of
v12.2.4.

## How a host finds a project's vault

Every vp entry point (CLI, MCP server, hooks) resolves the vault in three
tiers. The first tier that matches wins
([ADR-012](adr/012-vault-resolution-precedence-and-host-project-bindings.md) § Decision 1):

1. **A throwaway-tree override.** This is a top-level `vault_path` (and, on a
   checkout converted to labels, `vault = "<label>"`) in the
   gitignored `.vibe-palace/local.toml`, co-located with the identity marker and
   found by the same `$HOME`-bounded walk. It is scoped to throwaway/rehearsal
   trees; `vp init --vault-path` writes it, and it is never committed.
2. **A per-host binding.** This is the `[project_vaults]` entry in the global
   config for the `[project].name` in the tracked `.vibe-palace.toml` identity
   marker. This is the normal per-host mechanism (`vp config bind`).
3. **The global default.** This is `vault_path` in the global config.

```toml
# ~/.config/vibe-palace/config.toml
vault_path = "~/vibe-palace-vault"

[project_vaults]
my-team-project = "~/team-vault"
```

The tracked `.vibe-palace.toml` names the project and is **identity only**: it
must never set `vault_path`. A path belongs to one host, so each host binds the
project in its own global config instead. The resolver **refuses** a git-tracked
marker that carries `vault_path` (fail-closed) — the checkout will not resolve
its vault until the key is removed — and `vp check` flags one as a friendly
pre-flight before you hit that refusal. (A legacy *untracked* `.vibe-palace.toml`
`vault_path` is still honored during a deprecation window, warned in both
`vp status` and `vp check`; prefer `.vibe-palace/local.toml`.)

Resolution **fails closed**. The following refuse instead of falling through
to the default vault:
- an unreadable marker or override
- a git-tracked marker carrying `vault_path`
- tiers 1 and 2 naming different vaults
- a binding whose target is not an existing vault
- a malformed `[project_vaults]` table

No environment variable selects a vault: `VP_VAULT_PATH` is not read.

`vp index rebuild --vault-root <path>` is outside the tiers: it names the vault
itself, so the working directory, the bindings and the default are not consulted.
`<path>` must be the absolute path of the vault's own top-level directory, holding
`.vibe-palace/vault.toml` at the required data format (git is not required). A
registered mirror, a registered path that now holds another vault id and an
invalid registry are refused; an unregistered copy is accepted. vp's own
background rebuilds pass this flag. An error returned by the rebuild itself (other
than a held run lock) is also logged as a warning in that vault's
`palace/.local/vp.log`, which `vp_health` reads. A refusal to open the vault goes
to stderr only.

## Departure records

When a project leaves a vault, the vault keeps a small tracked record of
where it went. The record lives at `Audits/departures/<project>.json`, with
one file per project (`internal/departure/departure.go`). It stores the
format tag `vp-departure/1`, the project slug, a `kind` (`moved-to-vault`,
`renamed` or `deleted`), the destination label `to` (empty for `deleted`),
and the date. When `vp vault project delete` writes it, it also carries the
footprint digest of the trees it removed, a per-project `generation`
counter and, for `--moved-to`, the verified `copy_commit`. A `vp vault
rename` record (kind `renamed`, `to` = the new slug) carries the `generation`
counter too.

While a project's departure record exists, that project counts as
**departed** in that vault, whatever `Projects/<project>/` holds:

- **Writes are refused.** This covers `vp vault write`/`edit`/`move`, the MCP
  vault tools, and every storage writer (capture, iterations, memory, tasks,
  knowledge graph). The refusal says the project departed and names where it
  went.
- **Tidy and commit leave it alone.** `vp vault tidy` reports the project as
  "left untouched: departed project", and an explicit `vp vault commit` into
  its tree refuses.
- **Pulls protect local work.** `vp vault pull` removes the departed
  project's tracked files and its host-local embedding cache. If this host
  has **unpushed** work under the project, the pull refuses with "refusing to
  bring … onto this host's work", then prints the steps to carry that work
  across. See [If a host's pull refuses](#if-a-hosts-pull-refuses).
- **Only two writers write records**: `vp vault project delete` and
  `vp vault rename`. Ordinary writes (the raw vault file tools and every
  storage writer) cannot create, edit or delete anything under
  `Audits/departures/`.

Only a `git revert` of the delete commit restores a departed project. A
`vp init` re-scaffold does not.

## The common rules of the lifecycle commands

- **Dry run first, then paste the printed line.** `vault copy`,
  `vault rename`, `vault project delete` and `vault clone` print a plan, a
  digest, and a line under `To run it:`. That line carries `--expect
  <digest>`, so the real run refuses if anything changed since the plan. Every
  printed line is shell-quoted and can be pasted as printed. `vault init` and
  `config bind` take `--dry-run` too, but print no digest.
- **They publish one commit, unmodified, to every remote.** This applies to
  `init`, `copy`, `rename` and `delete`, and `copy` and `rename` have no
  `--no-push`.
  - **If the first remote refuses** the commit, the run rolls back. `init`
    also removes the new directory if no remote took the commit.
  - **If a later remote fails** (unreachable, or a mirror that diverged), the
    commit stays on the remotes that took it. A pending marker
    (`.git/vp-lifecycle-pending`) then makes every other vp commit and pull
    on that vault refuse. Fix the cause and re-run **the same command**; do
    not start a new dry run.
- **They print their undo, and the undo blocks differ.** Run each block
  only as printed, and only the block of the step you are undoing.
  - `copy` prints `undo:` and `delete` prints
    `Undo (restores everything but the leftovers):`. Each is a
    `git -C <vault> revert --no-edit <commit>` line followed by one push
    line per remote.
  - `init` and `clone` also print an undo block, but theirs **removes the
    new directory** (`rm -rf <path>`). Init's also names the branch to
    delete on each git host, and clone's restores `config.toml.bak` when
    `--bind` wrote the config.
- **They read other vaults only through git.** `copy` reads the source vault
  only through its **published remote URL** (`--from`), never a host path.
  `delete --moved-to` checks the destination the same way.
- **A left-over `.git/index.lock` stops them.** `copy` and a full `delete` refuse before writing anything,
  the dry run included. A re-run that has to roll back, or a lock that appears mid-run, fails on git's own
  error with vp's guidance: the lock's path and age, how to check that no git process holds it, and the
  command that removes it. Check first, remove it yourself (vp never removes the lock of an existing vault),
  then re-run the same command. A dry run over a pending marker reports the marker only; the real re-run
  names the lock.
  A lock that appeared mid-run can leave the pending marker; the same re-run finishes it. `vault init`
  needs no step: its re-run of an unpublished init removes the directory that run made, lock included,
  and starts over.
- **To see a vault's git state**, run `vp check --check vault-git-state`. It fails on an unfinished merge,
  cherry-pick, revert, rebase or sequence and on unmerged files, and prints the steps by hand, saving
  uncommitted work first. An old `index.lock`, or a merge young enough to be a running `vp` pull, is `info`. It changes nothing.
- **While it is unfinished, `vp` makes no commit there.** `vault commit`, `tidy`, `sync`, `copy`, `delete`,
  `rename`, `vault id --backfill`, template reset, the mirror prune of `config sync` and every `vp migrate`
  subcommand that writes refuse in one line that names the state, before they change anything. (The rest of a
  `config sync` still runs, and what it writes is not committed.) `vp_manage_task` refuses before it writes
  anything, and a memory harvest is deferred whole. `init` and a project scaffold do write their files, and say
  that they are written but not committed. `--abort` discards changes to tracked files: copy them out first.
- **Migrations.** The check is made on the vault the run would write: the one `--vault` names, the one
  `migrate mempalace --project` routes to, or the configured one. `mempalace` is refused too, although it writes
  only ignored, host-local files. A refused write leaves vault content, the index and the refs as they were;
  empty lock files may appear under the ignored `.vp-locks/`. A dry run still runs, and warns that the write run
  would be refused; the check behind that warning takes no lock. `authored-only-palace` is the exception: after
  the warning its own check takes the vault lock, can leave such lock files, and refuses the dry run.
  `kg-census` writes nothing and does not check. **With `git_enabled = false`, or in a vault that is not its own git repository,
  the check passes**, and a migration that runs there writes. A dry run gives no warning where git cannot be
  inspected (git missing, a broken repository, an unreadable `git_enabled`); the write run refuses there. An
  operation started after the check is not seen.
- **They refuse a URL that may carry a credential**, before any write: a password, http(s) userinfo or a
  query string. `copy`, `delete` and `init` record the URL in published history or a tracked file. A plain
  ssh username is fine (`john@host:path`), so a token used as the whole username is **not** detected. The
  check over-flags `https://git@host/r`, an `@` in a URL's path or in an scp path with no username
  (`host:dir@x`; write `git@host:dir@x`), a Windows drive path holding `@` (write `file:///C:/...`),
  `file://` with `?`, and ssh usernames with characters outside `A-Za-z0-9._~-`. `clone`, which publishes
  nothing, accepts a query string only after the repository path and with no `@` after the `?`, and prints
  it, query included, in its report.
- **An interrupted run from an older vp may hold a URL that is now refused. Do not re-run it**: a re-run
  can publish the recorded commit with the URL in it. Revoke the credential, then inspect the marker
  (`git rev-parse --git-path vp-lifecycle-pending`) and its commit by hand before removing anything.
- **They act on this host's default vault unless you pass `--vault`.** The
  working directory does not matter. Without `--vault <path>`, `copy`,
  `delete`, `vault pull`, `vault sync` and `vault status` act on the global
  `vault_path`. With it, they act on the named vault (the top level of its
  own git repository). A blank `--vault` (an empty variable) is refused, never
  read as omitted.
- **`--vault` takes a path or a registered label** (`vp vault list`). A value
  with a `/`, a leading `~`, or one that is not a slug is a path. A bare slug
  that is a label names that vault, and its cached id is checked even for a
  read; if a different directory of that name is also here, it is refused:
  give the vault's path, or `./name` for the directory. A bare slug that is
  neither a label nor a directory is refused. A command given a label prints the
  path it chose; printed "To run:" lines and lifecycle markers keep paths.
  `vp config bind --vault` is not covered by this rule (see its section).
- **`--vault` never writes a registered mirror.** Write-capable commands that
  take `--vault` refuse a registered mirror, dry runs and reports included, and so
  does `migrate-to` for its destination; `vp vault status` (which then does not
  fetch) and read-only `vp vault id` (without `--backfill` or `--regenerate`)
  may inspect it. A registered path
  that now holds another vault id, and an invalid registry, are refused the same
  way. A path the registry does not name, such as a rehearsal copy, is not
  checked. `vp vault status` also does not fetch when the registry cannot be
  read well enough to say whether the vault is a mirror. To level a mirror, run git in it yourself: `git -C <mirror> pull
  --ff-only <primary path>`. This check runs first, so `vp vault id --backfill
  --vault` over such a path prints it on stderr and no plan, `--json` included.
- **Network git never prompts.** vp runs `fetch`, `push`, `pull`, `clone` and `ls-remote` under ssh
  `BatchMode=yes` with keepalives (`ServerAliveInterval=15`, `ServerAliveCountMax=4`,
  `ConnectTimeout=20`); a value you already set in `GIT_SSH_COMMAND` or `core.sshCommand` wins on the
  command line. A passphrase-protected ssh key therefore needs a running ssh-agent, because the git
  process group cannot read the terminal and a prompt cannot be answered; a passphrase-protected ssh
  signing key that is not in ssh-agent can likewise stall vp's commits until their deadline. If `GIT_SSH`
  is set without `GIT_SSH_COMMAND`, vp cannot add BatchMode and an ssh prompt can only wait out the limit.
  (`internal/gitenv/sshbatch.go`, `internal/storage/lifecycle_git.go`.)
- **Publishing a vault to an empty remote.** `vp vault sync` (or `vp vault push`) to a remote that
  answers and holds no refs at all is a first publication: sync prints `<remote> is empty (no refs);
  nothing to pull` and pushes the vault's own branch (not the literal `main`). `vp vault status`
  reports it as `<remote>: remote is empty — N commit(s) to publish (run vp vault sync)`; its JSON carries
  `remote_empty: true` and the status report is schema 5. A remote that holds ANY ref (another branch such
  as `master`, or only a tag) is not treated as empty: vp will not publish into what may be the same vault
  under another name, and the sync reports a stranded remote. An unreachable remote and any auth or
  protocol error keep the old failure. (`internal/storage/vaultpull.go`, `lifecycle_publish.go`,
  `vaultstatus.go`.)

## The commands

### `vp vault init`: create a new vault

```bash
vp vault init ~/team-vault \
  --remote origin=git@git.example.com:team/vault.git \
  --remote mirror=git@github.com:me/team-vault.git --dry-run
# then the same line without --dry-run
```

`init` requires three things:
- `<path>` must not exist, and must not be inside a vault or a git work tree.
- Every `--remote` must be reachable and **empty**. A non-empty remote
  refuses, and nothing is published.
- The first `--remote` becomes the upstream.

On success, `init` records the remotes in the tracked
`.vibe-palace/remotes.toml`, makes one commit on `main`, and pushes it to
every remote. It is not `vp init`: it onboards no project, touches no
checkout, and writes no host config.

### `vp vault id`: a vault's identity

A vault carries an immutable **id** (a random UUID v4) and a shared **name** (a slug such as
`personal` or `quantum`) in `.vibe-palace/vault.toml` ([ADR-018](adr/018-host-vault-registry-and-vault-identity.md)).
The id is how vp can tell that two paths, or the github and gitlab clones of one vault, are the same
vault. A vault created by `vp vault init` (`--vault-name NAME`, default the directory's basename) or by
`vp init` is born with both. A vault created before surface 12 has neither and reads as `id unknown`
until it is back-filled; everything works meanwhile. This is not a data-format change
(`RequiredDataFormat` stays 2) and the identity work moved the MCP surface from 11 to 12.

```sh
vp vault id                                   # show: "id <uuid>, name personal" or "id unknown"
vp vault status                               # the same, on the Identity: line
vp vault id --backfill --name personal --dry-run
# then paste the "To run:" line: it names the vault (--vault) and carries --expect <digest>
```

**A backfill never mints over a registered id.** If the vault's path is a host-registry entry that caches an id (and the
vault holds none), `vp vault id --backfill` (dry run and real run) and `vp init` refuse and WRITE NOTHING (no marker,
manifest, stamp, commit or push; the refusal is reached under the vault-root lock after read-only git and manifest
probes), and name the remedy: `vp vault register <path> --adopt-id --dry-run`. A mirror entry gets its own text (unregister
the mirror or use its primary). There is no override flag; the escape hatch is to unregister the entry, then back-fill. A
pending backfill's redo is not guarded: it only completes a run that already minted its id.

**The backfill is an explicit, manual operation, and it has an order.** It writes the surface stamp
`Audits/.surface` at version 12 FIRST, then the id and name in `vault.toml`, and commits exactly those two
files as ONE commit, published to every remote. The stamp comes first so that an older `vp` is refused by the
surface gate before it could run a manifest writer of its own and drop the id (an id alone gates nothing).
It refuses unless the vault is its own clean git repository, HEAD equals every remote, no lifecycle command
is unfinished, and no remote already carries an id (it reads each remote's own manifest, so two hosts cannot
mint two ids). It refuses if `Audits` or `.vibe-palace` is a symbolic link (it would write outside the vault).
A failed stamp write stops it before the manifest is touched. **A real run requires `--expect <digest>`** from a
dry run: without it the command refuses. A live vault must have its remotes: a vault with none is refused
unless `--rehearsal` is passed, which only permits a local commit and is itself refused on a vault that has a
remote. If `Audits/.surface` is already committed at this surface or higher, the commit is the manifest alone
(the published stamp already refuses an older binary).

**What the digest binds.** The HEAD, the name, the branch, the manifest bytes, every remote's tip, and every remote's
effective FETCH and PUSH URL(s) as git resolves them (`git remote get-url --all` and `--push --all`, so `url`, `pushurl`,
`insteadOf` and `pushInsteadOf` are applied exactly as `git push <remote>` applies them; a remote with several push URLs
binds them all). The dry run prints them under `Destinations`, with credentials redacted; the digest hashes the unredacted
values. A destination changed between the dry run and the real run, with the tip unchanged, makes the digest differ, and the
refusal names each remote's CURRENT destinations (a digest is a hash, so it cannot show the dry run's: compare with your dry
run's `Destinations` lines). The real run also re-reads a remote's destinations immediately before pushing to it and refuses,
naming the planned and the current destination, if they changed; a git-config edit in the last milliseconds between that read
and the push is outside what can be checked, because the push goes by remote name. Any URL, `pushurl` or `url.*.insteadOf` /
`pushInsteadOf` value that holds a literal control character (a newline, carriage return, NUL, tab or any other byte below
0x20, or DEL) is refused before it is hashed, so two different destinations can never hash alike; the rewrite-rule scan covers
every rule in every scope, including one that does not apply to this remote, on purpose. Percent escapes are not decoded: they are
ordinary bytes. The delete, copy and rename digests and the interrupted-run redo do not yet bind publish destinations (follow-on
`lifecycle-digests-bind-publish-destinations`). A vault with no remote (`--rehearsal`) has no destination and keeps its earlier
digest layout.

**Rollout order, before the first backfill:** install this release on EVERY host and restart every AI
harness first. The first write by a v12 binary anywhere raises the floor for every older binary, vault-wide.
Then back-fill one vault at a time, from one host, in a window. On every other clone, `vp vault pull`.

**Rehearse on a copy.** Make the copy, strip every remote, back-fill it with `--rehearsal` (the commit is
local):

```sh
cp -r ~/my-vault ~/scratch/vault-copy
git -C ~/scratch/vault-copy remote remove origin     # every remote
vp vault id --backfill --name personal --rehearsal --dry-run --vault ~/scratch/vault-copy
# then paste the "To run:" line
```

A copy made with `cp -r` carries the original's id, which would duplicate it. After stripping the remotes,
give the copy its own: `vp vault id --regenerate --vault ~/scratch/vault-copy`. It refuses while any remote
is configured, because a published id is the vault's identity.

**Undo.** The backfill prints a `git revert` and one push per remote. Reverting the commit removes the id
and name and returns `Audits/.surface` to what it held before (both files are in that one commit). Once the
stamp is reverted an older `vp` is no longer refused, so revert only while no older binary can write.

### `vp init`: the one-command path

`vp init` converges a host onto its vault. It first **preflights everything read-only**, then writes, in this
order: the vault's identity, the host config, the vault step, the registration, the project binding, and the
onboarding. Each step is checked first and is a no-op when it is already done, so **a second `vp init` on a
converged host changes nothing** (host config, `local.toml`, project files and vault) and needs no network.

```sh
# a fresh host, and a vault that is already stamped surface 12 but has no id yet
vp init --vault-path ~/my-vault --vault-name personal --dry-run   # the whole plan, writing nothing
vp init --vault-path ~/my-vault --vault-name personal             # then the same line without --dry-run
```

- **The target vault** is `--vault-path`, else (on a first install) `~/vibe-palace-vault`, else the vault the
  project already resolves to (its `local.toml` override, its `[project_vaults]` binding, or the host default).
  Only that one vault is converged.
- **The identity is back-filled** through the same machinery as `vp vault id --backfill` (the surface stamp
  first, then the id, in one published commit, with every safeguard), but ONLY when the vault is already stamped
  at surface 12 or later, so no older host can be stranded, and ONLY with `--vault-name NAME`. The name is
  shared and permanent, so init never guesses it, not even from a name the manifest already holds. A vault with
  no id and no `--vault-name` is refused before anything is written. A vault whose path is a registry entry that
  caches an id is refused too (the Vault identity row FAILS, nothing is written) and pointed at `--adopt-id`. A vault stamped below 12 is not refused:
  init reports that it was not back-filled, names `vp vault id --backfill`, and carries on (the vault is
  registered without an id, and a later `vp init` caches the id once it exists). For a vault that already has an
  id, `--vault-name` must be absent or equal to its name: a different name is refused (init never renames). A
  vault init itself creates takes `--vault-name` as its name (default: the directory's basename).
- **Refusals write nothing.** An identity refusal (a dirty vault, a vault behind or ahead of a remote, an
  unreachable remote, a remote that already holds an id, a symbolic-linked `Audits` or `.vibe-palace`)
  stops init before the host config, the vault step, the registration, the binding and the onboarding. The
  same proof (clean, level with every remote, reachable) runs whenever init will WRITE the vault: the identity
  back-fill, and the vault step's `.gitignore` top-up, which is re-derived under the vault lock at the write and
  committed under that same lock. A converged re-run writes nothing, so it does not run it: a dirty or behind
  vault is reported as an Info row (`run vp vault sync`, from local state and the last fetch) and an unreachable
  remote does not matter. vp's own lock sidecars (`.vp-locks/.gc` and `.vp-locks/<hash>.lock`) never count as
  dirt, even on a vault whose `.gitignore` predates them; any other file under `.vp-locks/` does.
- **An interrupted back-fill is finished by re-running `vp init`.** If one remote accepted the back-fill commit
  and another refused it, the id and R1's marker stay on this host. The next `vp init` (with or without
  `--vault-name`) publishes the SAME id to the remaining remotes before it registers or binds anything. Until it
  does, init registers and binds nothing.
- **Two hosts racing** produce one id: the second publish is refused, rolled back, and init says to pull and
  re-run.
- **The registration** is the same single write as `vp vault register` (and a plain `vp init` now registers the
  vault it uses too). A tier-2 bind registers in its own write.
- **`--dry-run`** prints the identity plan (name, branch, HEAD, remotes, files, digest) or the refusal, the
  registration and binding previews with their refusals, and the onboarding steps with the paths each may
  write (their effects are not previewed). It exits non-zero when any row is a refusal. Nothing is written.
- **Restart your AI hosts.** When init changed the host config or a vault identity it prints a notice (and the
  stale-`vp mcp` row when a running server is stale): a running MCP server resolved its vault at startup and
  refuses writes until the AI host reloads it. vp cannot restart an AI host. A no-op re-run prints neither.

Exit codes: 0 converged (including "not back-filled, stamped below 12"); 1 a refusal the operator can fix;
2 an I/O failure or a publication whose state could not be read back. `vp init` does not close the host-config
write race that every host-config writer has; do not run two of them at once.

### `vp vault list`: the vaults this host knows

```sh
vp vault list            # one block per vault, then any findings
vp vault list --json     # the versioned report (version 1)
```

A host can bind projects to several vaults, and nothing used to say which vaults it uses.
`vp vault list` answers: the registry is **derived in memory** from the global `vault_path` (the default)
the distinct `[project_vaults]` targets and, when the host config has them, the explicit `[vaults.<label>]`
entries ([ADR-018](adr/018-host-vault-registry-and-vault-identity.md)).
It is read-only and host-wide: it takes no `--vault`, writes **no config and no vault file** (`.git`
included), never runs `git fetch`, opens no index and loads no embedder. It does not change where any
project resolves: routing is still the three tiers of ADR-012.

For each vault it shows:

- **label**: host-local. An explicit `[vaults.<label>]` entry fixes it (shown as `registered`); otherwise it is
  derived (the vault's `name`, else `default` for the default vault, else the directory name), and two different
  vaults deriving one label are suffixed `-2`, `-3` and reported. An explicit label always wins a collision, and
  registering a vault does not change the label it already had;
- **path**, **id** and **name** (`id unknown` for a vault with none: everything still works);
- whether it is the **default**, whether it is **reachable** (a directory holding `.vibe-palace/vault.toml`);
- a **project count**: `Projects/<slug>` directories without a departure record. It is a directory count,
  not proof that a project's content is present;
- the clone's **HEAD** and branch, and its **remotes** with credentials redacted (userinfo other than
  `git` becomes `***`; a URL's query and fragment are dropped). Ahead and behind counts come from the
  **cached** remote-tracking ref and can be stale: run `vp vault status` on a vault for live counts. There is
  no `--fetch`, because a fetch writes into the vault.

**One id is one vault.** Two paths holding one id are two clones of one vault (for example the github and
gitlab clones). When the default vault is one of them it is the **primary** and the others are **mirrors**,
listed under it and only reported: a mirror is never a routing, write, default or binding target. A mirror at a
different head from its primary is shown with how they relate (`mirror-ahead`, `mirror-behind`, `diverged`, or
`heads-differ` when neither clone holds the other's head: vp never fetches to find out). When the default is
**not** among them the group is **ambiguous**: no primary is chosen, and it stays so until the operator rules on
which clone is canonical. A vault with no id is never grouped.

**The explicit registry (schema 1.3).** A host config may carry a `[vaults.<label>]` table per vault:

```toml
vault_path = "~/vibe-palace-vault"     # unchanged: the default entry's mirror, which older vp reads

[vaults.personal]
path    = "~/vibe-palace-vault"
id      = "<uuid>"                     # cached from the vault's vault.toml; absent means "id unknown"
default = true                         # exactly one entry

[vaults.quantum-gitlab]
path   = "~/vaults/quantum-gitlab"
id     = "<uuid>"                      # the same id as its primary
mirror = true
```

When a registered (non-mirror) entry holds an id, it is that id's **primary** and every other path holding the
id is a mirror: this is how the operator's ruling on which clone is canonical is recorded, and the ambiguous
group above disappears. `vp vault list` and `vp check` report an entry whose cached id differs from the id its
path now holds (a swapped mount, or an old writer dropped the id), an entry with no cached id whose vault now has
one, a `vault_path` that is not the default entry's path, and a registry that breaks a rule (not exactly one
default, a mirror that is the default or has no primary, two primaries for one id, two entries on one path).
A table that is malformed (a bad label, a relative path, an id that is not a UUID) makes `vp vault list` refuse
with the user exit code. **What reads it, and what it refuses.** Where a project resolves is still ADR-012's three tiers; the registry only
verifies, on every open. Before ANY tier returns, vp checks that the registry is valid (exactly one default, mirrors
match a primary, ...) and that `vault_path` is the default entry's path, and refuses if not (on tier 1 and tier 2 as
well as tier 3). A vault that resolves to a registered entry is refused when it is a **mirror** (a mirror is never a
routing or write target) or when the id in its `vault.toml` is not the id the entry cached (a **swapped mount**, or the
wrong disk). A vault that lost its id is refused with the repair in the message: `vp vault register <path> --adopt-id` writes
the registry's cached id back (see "A vault whose id was dropped"). A path no entry names, and an entry
that cached no id, are not checked. Every refusal is `ErrVaultBindingRejected`: the Claude hook and Codex SessionEnd capture
nothing rather than fall back to the global vault, an MCP server whose startup resolution is refused fails closed, and
`vp vault list` and `vp check` still run and report the cause (they read the config without the check). The check costs one
small read of the matched vault's `vault.toml` per open, and nothing on a host with no `[vaults]` table. An older vp
ignores the table and still reads `vault_path`, which the registry writer keeps equal to the default entry.

`vp check` reports the same findings as `Vault registry` rows (also selectable with `--check vault-registry`
and through the MCP `vp_check`): a duplicate id (both paths named), a binding whose target is a mirror, a mirror
whose head differs from its primary's while both hold a directory for one project, an unreachable vault, a
binding whose target has no `Projects/<slug>` directory (a directory-presence proxy, not proof of content), a
label collision, and a manifest with no usable id. All are Info rows: a duplicate id is not a failure.

### `vp vault where`: which vault is a project placed in

```sh
vp vault where chimera          # the vault routing sends it to, or why it is refused
vp vault where chimera --json   # the versioned report (version 1)
```

`vp vault where <slug>` prints the answer `--project <slug>` and the MCP `project` parameter get. It is not a
second implementation: routing (`storage.RouteSlug`) and this command are both `storage.PlaceProject`, so they
cannot disagree ([ADR-018](adr/018-host-vault-registry-and-vault-identity.md) Decision 6). Like `vp vault list` it
is read-only and host-wide: it writes no config and no vault file, opens no stack and loads no embedder, and
discovery's probe runs no git (validating a stored binding may inspect the project tree with git, as every
resolution does). A checkout whose own vault resolution is refused makes it refuse with the resolver's error. Discovery lists `Projects/` and `Audits/departures/` of each vault of the effective registry **once, when
the command starts** (each read bounded, so a missing or hung vault delays it and does not fail it). It is as fresh as
that start: a long-running `vp mcp serve` placed a project by its own startup inventory, so a project created in
another vault after it started is invisible to that server until it is reloaded.

How a project is placed, in order:

1. A stored `[project_vaults]` binding is **authoritative**. It is the disambiguator for everything below.
2. Otherwise, with two or more vaults known, any vault whose inventory is unknown (offline, or `Projects/`
   unreadable), mirrors included, **refuses**: it cannot be ruled out as the holder.
3. More than one vault holds `Projects/<slug>/` (a departure record means a vault does not hold it), or a vault of
   ambiguous role does, **refuses** and names every holder.
4. Exactly one vault holds it: it goes there.
5. Only a mirror holds it: **refuses** (a mirror is never a routing target, and the default would start a duplicate).
6. Only this checkout's own `local.toml` `vault_path` vault holds it and that vault is not registered: **refuses**
   (`vp vault register <path>`, or bind the project).
7. Nobody holds it: a **new project** goes to the **default** vault, from every startup tier.

A refusal exits 1, prints the vaults and what each holds on stdout and the reason and remedy on stderr, and always
names `vp config bind`. For each vault the report shows its label, path, role, whether it holds the project and
whether a departure record names it.

`vp check` reports the same discovery as `Vault registry` rows, and none of them changes where anything routes:

- **project live in two vaults**: a project held by two or more non-mirror vaults, **whether or not it is bound**
  (a bound-and-duplicated project names its binding target);
- **binding disagrees with the data**: the binding's target holds no live copy while another vault does;
- **project only in a mirror**: routing refuses it;
- **new project placement** (a warning): the project in the current directory is not bound, no vault holds it, and
  the host has two or more **registered** vaults (a primary and its mirror count as two), so it will be created in the
  default vault. If it belongs elsewhere, bind it first.

These rows are computed by the same discovery build `vp mcp serve` uses: no stack, no git in the probe, bounded.
The git probing in the stale-binding refusal (`staleProjectBinding`) is unchanged: the rows sit beside it. The
binding-versus-data row also fires when `staleProjectBinding` refuses the binding, naming the refusal.

**These four rows appear in `vp check` only, not in `vp vault list`.** `vp vault list` derives its registry with
git (remotes and heads) and with R2's lenient project count, which treats an unreadable `Projects/` as empty; the
rows need git-free, bounded discovery that tells an unreadable inventory from an empty one, so they are computed from
the routing snapshot instead. The **new project placement** row is contextual: the CLI `vp check` adds it for the
project in the current directory; the MCP `vp_check` has no caller directory and reports only the host-wide rows.

### `vp vault register`, `unregister`, `default`: the registry writers

```sh
vp vault register ~/vaults/quantum --label quantum --dry-run   # show the change
vp vault register ~/vaults/quantum --label quantum             # record it
vp vault register ~/vaults/quantum-gitlab --mirror             # a second clone of one vault
vp vault register ~/new/place --relocate quantum               # the vault an entry names moved
vp vault default quantum                                       # make it the host default
vp vault unregister quantum-gitlab
```

They write the **host** config's `[vaults.<label>]` entries and nothing else: no vault file, no git, no index, no
network. They take no `--vault` and are not vault mutators, so they work against a vault a newer vp wrote.

- **`register <path>`** records the vault's path and caches its id (read from `.vibe-palace/vault.toml`). The label
  is `--label`, else the vault's `name`, else its directory name, the same label `vp vault list` already showed, so
  registering does not rename anything. A vault with no id registers without one and says so; run `register` on the
  same path again after the vault has an id to cache it. A path that is already registered is **verified, not
  rewritten**: a cached id that no longer matches the vault is a swapped mount and refuses.
- **The default.** Once any entry exists the registry holds exactly one default, and `vault_path` is kept equal to
  it, so the first registration on a host also writes the default entry for the existing `vault_path`, in the same
  write. `--default` makes the new entry the default and rewrites `vault_path`; `vp vault default <label>` does the
  same for an existing entry and prints how many projects are bound to the old and the new default, because every
  project without a binding of its own then resolves elsewhere.
- **One primary per id.** A second path holding an id that is already registered (or is the default `vault_path`, or a
  binding target) is **refused** unless it is a mirror. `--mirror` needs a vault id and a registered primary; a mirror
  is never the default, never a binding target, and is reported, not routed. The report shows both clones' redacted
  remotes and heads so you can confirm which is which.
- **`--relocate <label>`** records that the vault an entry names moved on disk: the new path must hold the same id and
  the old path must be gone (if it still holds the vault it was copied, not moved: register the copy `--mirror`). One
  write rewrites the entry, `vault_path` if it is the default, and every `[project_vaults]` value that named the old
  path.
- **`unregister <label>`** refuses the default, a primary that still has registered mirrors, and an entry that
  projects are bound to. It deletes no vault and no binding. It cannot enumerate checkouts: name each with
  `--checkout <dir>` and it refuses (writing nothing, in a dry run too) while a checkout's `local.toml` has
  `vault = "<label>"` naming the entry, and also for a listed checkout that is missing, has no marker, or has an
  unreadable or malformed `local.toml`. The report says what was inspected: `--checkouts-complete` attests the list
  is every such checkout; without it only the listed ones were checked, and with no `--checkout` none were.

Every command takes `--dry-run` (check everything, print the change, write nothing) and `--json`.

**The quantum vault: GitHub is canonical** (operator ruling, 2026-11-29). On each host, the clone whose remote is
`github.com:suykerbuyk/quantum-vibe-palace-vault` is the quantum vault's primary, and any clone of the GitLab
repository (`gitlab.mdh.quantum.com`) is a mirror. Both clones must carry the same id first (the vault's id back-fill
has run), and levelling their heads is operational work that `vp vault list` shows (`mirror-behind`, `diverged`).

1. If this host's `[project_vaults]` bindings point at the **GitLab** clone, re-point them to the GitHub clone by hand
   first. A mirror is never a binding target, and a registration that would turn a bound vault into a mirror is
   refused; `config.toml.bak` keeps the previous bytes of any vp write.
2. `vp vault register <github clone> --label quantum --dry-run`, read it, then run it without `--dry-run`.
3. `vp vault register <gitlab clone> --mirror --dry-run`, read the two clones' remotes, then run it.
4. `vp vault list` now shows the GitHub clone as primary and the GitLab clone as its mirror, with no ambiguous group.

**`vp config bind`, `vp vault clone --bind`, `vp vault migrate-to` and `vp init --vault-path` register the vault they
use**, in the **same write** as their binding (the report prints a `registry:` line), when that is unambiguous. The
first registration on a host also writes the default entry. They **refuse**, writing nothing, when the target is a
registered mirror, its cached id does not match the vault, or it holds an id that another path this host knows also
holds (it is a clone of a known vault, and a bind cannot choose which clone is the primary: register it yourself,
`--mirror` if it is one, then bind to the primary). A host that already binds two projects to two paths holding one id
therefore cannot bind a third project to either until you have made that choice with `vp vault register`. `vp vault
clone --bind` and `migrate-to --delete` refuse **before** they clone or delete. `vp init` registers a vault it created
in a second write after the vault exists (the id does not exist earlier), and **only when the Vault row is not FAIL**:
a vault whose init commit failed is not registered. A vault with no manifest is reported as "not registered", not a
failure. A bind refuses when the host's default vault cannot be read, because the registry must name the default.

**Rollback.** Delete the `[vaults.*]` tables from the global config (or restore `config.toml.bak`). `vault_path` is
always kept equal to the default entry, so it stays valid, `[project_vaults]` is unchanged, and the schema minor 3 is
harmless to older vp.

**A vault whose id was dropped.** If an old writer dropped the `id` from a vault's `vault.toml` while the registry
caches one, the vault is refused when opened. Repair it with `vp vault register <path> --adopt-id`:

1. `vp vault register <path> --adopt-id --dry-run` prints the plan: the cached id, the evidence that the id once lived in
   this vault's `vault.toml` history, the remotes it will publish to, and a digest.
2. `vp vault register <path> --adopt-id --expect <digest>` writes the id back as ONE commit and publishes it to every remote.

Adopt is the identity backfill with the id taken from the registry instead of minted, so it has the backfill's safeguards
(clean, in-sync vault; every remote; marker and redo; the digest binds what was planned) and no writer of its own. It fills
a MISSING id only: a vault that holds any id is refused. It never changes the host config, and it is gated on the vault's
MCP surface exactly as `vp vault id` is. The id is chosen by PATH (never by label) from exactly one non-mirror entry; the
registry must pass the open-time checks first. The name is the manifest's own, or `--name`. History must be complete: a
shallow clone that shows no occurrence of the id is refused (`git fetch --unshallow`), a partial (promisor) clone is
refused on git older than 2.45, and no object is ever fetched for the check. A plain `vp vault register <path>` (no
`--adopt-id`) remains a host-config-only write and works on a vault of a newer surface. Reload your AI host afterwards.

A plain `vp vault id --backfill` and `vp init` do NOT pre-empt this repair: over a registered entry that caches an id
they refuse, write nothing, and point here.

**Adopt BEFORE moving the vault.** The registry entry is found by the vault's current path, and `--relocate` needs the new
path's manifest to hold the cached id, so a vault that lost its id AND moved cannot be adopted or relocated. Adopt it at its
old path first, then move it and `vp vault register <new> --relocate <label>`. For a vault already moved: restore
`.vibe-palace/vault.toml` from history by hand (`git -C <vault> log -S<id> -- .vibe-palace/vault.toml`, then `git checkout
<sha>^ -- ...` of the commit before the one that dropped it), publish it as any vault change, then relocate. If no commit
has the id, `vp vault unregister <label>` then `vp vault register <path>` once you accept the vault as the one it was.

**A race to know about.** Every registry write is **one compare-then-replace write** of the global config, the same one
`vp config bind` uses: it re-reads the file, compares the bytes, then writes a `.bak` and replaces the file. It is
**not** an atomic compare-and-set. A `vp config bind`, `vp config upgrade` or hand edit that lands in the instant
between the compare and the rename is silently overwritten, and the verification that follows checks only the keys
this write set. Every host-config writer shares this window; closing it takes one lock that all of them take (task
`host-config-writers-share-one-lock`). Until then, do not run two host-config writers at once.

### `vp vault copy`: bring projects into this vault

It acts on the **receiving** vault: your default vault, or the one
`--vault` names:

```bash
vp vault copy proj-a proj-b --from git@github.com:me/vibe-palace-vault.git \
  --vault ~/team-vault --dry-run
# then paste the "To run it:" line
```

`copy` reads the source through a private blobless snapshot of its remote:
the commit history and the directory listings, without file contents. It
then fetches the contents of the projects' files in one request.
Each project's footprint is its trees under `Projects/<project>/` and
`palace/<project>/`. `copy` copies each footprint and makes **one** commit
with `Vp-Copy-*` trailers. It then checks that the committed footprint
hashes equal the source's, and publishes that commit to every remote.

What that costs, for a project of a few thousand files:
- **The dry run downloads the projects' files too**, and so does the real
  run, each into a snapshot of its own that it removes afterwards. The
  download comes before the destination is checked, so a copy that the
  receiving vault then refuses (it already holds the project, say) has
  downloaded the files first.
- **A re-run after a partial publish downloads them again** before it
  finishes the publish, and cannot finish while the source remote is
  unreachable.
- **A commit in the receiving vault waits, with no message, while a copy's
  push runs.** The copy holds that vault's lock while it commits and until
  every remote has the commit. On a slow link that can be minutes.
- Every network git call has a limit: 30 seconds for the small ones (`ls-remote`, a remote's live tip,
  the publish push of `init` and `delete`) and 30 minutes for the project-sized steps (the snapshot and
  blob fetches, the footprint checkout, `clone`, and the copy's `git add`, `git commit` and publish
  push). At the limit vp kills git's whole process group, ssh included, so the call returns at the limit
  and the vault lock is released with it (on Windows only `git` itself is killed). Interrupting vp
  (Ctrl-C, SIGTERM, SIGHUP, SIGQUIT, or closing the MCP server) ends its git children the same way.

A vault that holds a departure record for a project refuses a copy of that
project ("a project cannot be copied back over its own departure in v1").

`--at <sha>` pins the source commit; the dry run prints it. Undo is a
`git revert` of the copy commit plus one push line per remote, and the run
prints them.

**`--as <newname>`** copies a **single** named project in under a new slug:
`copy` brings it in, then renames it in this vault, so the project lands at
`<newname>` without first colliding with any `<project>` the vault already
holds. It requires exactly one project (you cannot copy a batch under one
name). `--expect <digest>`, with `--as`, binds the copy half of the plan.

### `vp vault rename`: rename a project in place

It acts on the vault that holds the project — your default vault, or the one
`--vault` names — and renames one project's slug without it leaving:

```bash
vp vault rename old-name new-name --dry-run
# then paste the "To run it:" line
```

`rename` moves the project's footprint (`Projects/<old>/` to
`Projects/<new>/` and `palace/<old>/` to `palace/<new>/`), rewrites every
stored identifier that named the old slug, and writes a `renamed` departure
record for the old slug. It makes **one** commit with `Vp-Rename-*` trailers,
checks that nothing still names the old slug, and publishes exactly that
commit to every remote — or refuses and rolls back. The target must be a
**fresh** slug: a rename onto a project the vault already holds is refused up
front. There is no `--no-push`; with a remote, the command refuses unless
HEAD is already at every remote tip and then publishes immediately. With no
remote it commits locally.

After the tracked commit publishes, the rename runs its **host-local index
step**: it renames this host's index store `index/<old>/` to `index/<new>/`
and re-labels it. The embed cache is rebuilt, not carried (`<new>` re-embeds
lazily); chunks, ledger and baseline survive. A crash in this window leaves a
rename-pending marker that the next run clears.

**A signed project is re-signed.** A transcript manifest with a detached
signature (`<name>.manifest.json.sig` beside it) has its `project_slug` and note
link rewritten by a rename, so the rename re-signs it. Before anything is written
(so under `--dry-run` and the MCP `plan` too) the rename **proves** the project's
signing works: it signs and verifies a throwaway file in the system temp directory
(never inside the vault; a temp directory that resolves inside the vault is
refused) with the same command and environment the real re-signing will use,
bounded to about 10 s. A key that cannot sign is a plan refusal and nothing is
written. The signing options are resolved from the *old* slug before the move and
reused for every manifest.

The rename signs **non-interactively**: no stdin, no controlling terminal, no
askpass program and, for gpg, no pinentry. A **passphrase-protected key is
therefore not supported for rename** and refuses at plan time (a key held by a
running agent that needs no prompt is fine). Each manifest is rewritten under one
bounded (30 s) per-manifest lock on its destination path, one at a time, inside
the vault commit lock; on any failure the whole rename is rolled back (the old
project is restored from `HEAD`, the new one removed). A capture writing into the
moving tree while a rename runs still races exactly as it does without signing.
On Windows the no-console launch is compile-checked only; Windows CI does not run
the signing tests.

What `rename` deliberately does **not** touch:
- the project checkout's `[project].name` and any host binding — the
  departed-slug alert names those fixes;
- the knowledge-graph defaults, which are unchanged;
- cross-project links, which are not rewritten;
- the `files_changed` history.

Undo is a `git revert` of the rename commit plus a push; to also move this
host's index store back, run `vp vault rename --undo` after the revert (old
back, new gone). `--expect <digest>` refuses unless the plan still digests to
the value the dry run printed.

### `vp vault project delete`: remove projects from the vault they leave

Once the copy is published, run it against the **source** vault. That is
your default vault when the source is your default; otherwise pass
`--vault <path>`:

```bash
vp vault project delete proj-a proj-b \
  --moved-to git@git.example.com:team/vault.git --dry-run
# then paste the "To run it:" line
```

The two modes are:
- `--moved-to <url>` is refused unless the destination's published remote
  holds a verified copy of each project. The footprint must match at the
  copy commit, in its trailer, at this vault's `HEAD`, and at the
  destination tip.
- `--discard` deletes with no destination and writes a `deleted` record.

In both modes the vault must equal every remote's live tip. If another host
pushed after your dry run, the real run refuses with "pull or push first"
and writes nothing. Pull, then run the same printed line again. If that
other push changed a moving project, the rerun refuses because the
footprints no longer match. In that case, run the copy's undo lines and
redo from the copy.

`delete` writes one commit that removes the trees and adds the departure
records, and publishes it to every remote without rebasing. The ignored
leftovers, which `git revert` cannot restore, are removed only once every
remote holds the commit, and the dry run lists them. If a run stopped
partway, running the same command again finishes it.

### `vp config bind`: bind projects to a vault on this host

```bash
vp config bind proj-a proj-b --vault ~/team-vault --checkout ~/code/proj-a --dry-run
```

`bind` writes one `[project_vaults].<slug>` line per slug in the global
config, all in **one** write.

It refuses in these cases:
- **For a moved project:** this host's default vault must record the
  project as moved (if it does not, pull first). The target vault must
  hold the project. One of the target vault's remotes must equal the
  recorded destination; `--allow-unlabelled` accepts a record that names no
  destination.
- **For a project born in the target vault:** such a project has no
  departure record, so pass `--new`.
- **Always:** it refuses a target vault that holds a departure record for
  the project. It never re-points an existing binding, never writes a
  checkout, and never creates the global config.

Each `--checkout` is re-resolved after the write to prove the binding took
effect. Any failure restores the file.

**Reload your AI host afterwards:** a running MCP server resolved its vault
at startup.

### Label-valued bindings

A binding (and a checkout's `local.toml`) can name a vault by its registry
**label** instead of an absolute path
([ADR-018](adr/018-host-vault-registry-and-vault-identity.md) Decisions 5, 12, 13).
A value is a label when it is a valid slug with no `/` and no leading `~`; every
path has one of those, so no existing value changes meaning. Paths still resolve
(deprecated); `vp check` reports them as the info finding `path-valued-bindings`.

```bash
vp config bind proj-a --vault team --floor-confirmed      # write a label
vp config convert-bindings --floor-confirmed --checkout ~/code/proj-a --dry-run
vp config revert-labels --checkouts-complete --checkout ~/code/proj-a
```

- **The floor.** A binary that predates label resolution refuses a label in
  `[project_vaults]`. Install v12.2.2 (the floor) or later on every host that
  shares the config and restart every harness first. v12.2.1 and older refuse a
  label binding and capture nothing for that project. Before downgrading below
  12.2.2, successfully run `vp config revert-labels --checkouts-complete`, adding
  a repeated `--checkout <DIR>` for every checkout on this host whose `local.toml`
  has a `vault` selector; do not downgrade if the command refuses. vp cannot see
  other hosts, so `--floor-confirmed` is your attestation; the converting host
  also passes a local preflight (its binary is at or past the floor, no stale
  `vp mcp`, the registry derives).
- **`local.toml` carries both keys** after conversion: `vault_path` for older
  binaries and `vault = "<label>"` for new ones. They must name the same vault;
  a disagreement refuses.
- **Convert and revert are all-or-nothing.** Everything is validated first, then
  the host config and each checkout are written and re-resolved; any failure
  restores the files. Each written file's `.bak` holds its pre-run contents.
- **Revert** restores absolute paths, resolving to the same vault using the
  registry's current spelling (not necessarily the original text). vp cannot
  enumerate checkouts: pass `--checkouts-complete`, without which it refuses,
  and a `--checkout <DIR>` for every checkout whose `local.toml` has a `vault`
  selector. An unlisted selector is not reverted.
- **Before `vp vault unregister`** of a vault that bindings name by label, run
  `revert-labels` in that form first, then list every checkout with `vp vault unregister --checkout`. Unregister checks only
  the checkouts you list; an omitted checkout's selector is not seen and fails closed once the entry is gone.
- Neither command runs from a hook or the MCP server; MCP `vp_config_bind`
  refuses a label.

### `vp vault clone --bind`: join a vault on another host

```bash
vp vault clone git@git.example.com:team/vault.git ~/team-vault --bind proj-a proj-b --dry-run
# then paste the "To run it:" line
```

`clone` adds and fetches every remote the vault records. The `<url>` must
be one of them, and it refuses if a mirror is unreachable or has diverged.
The clone must be at this binary's data format.

With `--bind`, `clone` also binds the listed projects in one write. It
checks three things first:
- This host's default vault must record each project as moved to one of
  the clone's remotes. If it refuses with "pull first", run `vp vault pull`
  in the default vault and retry.
- The clone must hold each project.
- The clone must record none of them as departed.

`clone` makes no commit and no push in any vault.

## Cleaning up redundant transcript archives (`vp archive dedupe`)

A session captured more than once (a Codex daemon restart, a Claude Code session
across days) leaves every earlier archive beside the newest. `vp archive dedupe`
removes the earlier ones that the newest provably covers.

- **Proof, not claims.** The survivor is the newest by `captured_at`, as
  `ResolveEntry` chooses. Each other archive is hashed and classed duplicate,
  superseded-prefix (its bytes are the first N bytes of the survivor), distinct,
  corrupt, signed or unusable. Only the first two are candidates.
- **Safety gates** (all must hold, per file): committed and unmodified; direct path
  (no symlink, checked again before every delete); on every remote's live tip via
  `git ls-remote` (otherwise LOCAL-ONLY: skipped unless `--allow-local-history`;
  an unreachable or ahead remote is never overridable); no note left naming it.
  A vault-wide strict note scan fails closed on any unreadable note.
- **Preflight writes nothing.** Merge/cherry-pick/revert/rebase in progress,
  unmerged index, pending departures, git disabled, nested vault repository or a
  held commit lock refuse the whole run.
- **Order.** Notes are re-pointed (compare-and-set) and the survivor gains the
  back-link its victims carried; then per project: delete blob, then manifest;
  re-check the survivor; commit once; re-prove coverage. Any failure before the
  commit restores every deleted file from HEAD. Locks are never nested across the
  commit (ADR-003).
- **One commit per project carries everything.** The removal commit also carries the notes the run re-pointed (a cross-project note rides with the project of the session whose victim it named) and the survivors' new back-links, so the worktree is clean afterwards. A failure before the commit restores those from HEAD as well.
- **Scope.** Exactly `codex-raw` and `claude-code`; any other `--adapter` is refused in v1.
- **`.bak` files are never deleted** (gitignored, local); they are classified
  truthful, covered or vanished in the report.
- **Coverage lost (exit 3).** If a compaction capture lands between the last
  survivor check and the commit, the removal commit stands and the run stops: no
  automatic restore, nothing further is committed. The report names the removal
  commit, every path and the exact `git checkout <sha>^ -- <paths>` plus commit
  command that brings the archives back.
- **Residual.** A crash between the removal commit and the re-prove leaves the same
  state with no report. The removed bytes remain in git history, and on the remote
  whenever the gate found them there, so nothing is unrecoverable; re-run the
  dry run and `vp audit vault` to see the state.

## Worked example: move two projects into a new team vault

This is the sequence proven end to end by
`internal/integration/lifecycle_e2e_test.go`. That test runs the real
binary across two hosts, with vault paths that contain spaces, and runs each
printed line exactly as printed. Host **A** does the move. Host **H** is
every other host that works on the projects.

**Before you start:** every host that uses these vaults must run surface 8
or later (`vp version --surface`; current binaries print 12). After
installing it, restart every AI host on that host: a running older
`vp mcp` is not replaced by the install. The first v8-stamped write raises
the vault's surface floor for every host.

**On every host:** run `vp vault sync`, then
`vp vault status`. Each remote must read `in sync`. A host with unpushed
work under a moving project will hit the refusal in the last section. Stop
sessions on the moving projects on each host until that host has finished
step 6.

**On host A:**

1. `vp vault init ~/team-vault --remote origin=<team-url> [--remote mirror=<url>]`.
   Run it with `--dry-run` first, then without.
2. `vp vault copy proj-a proj-b --from <source-vault-remote> --vault ~/team-vault --dry-run`,
   then paste the printed line. **Keep the `undo:` lines this copy prints**
   (not step 1's, which remove the new vault).
3. `vp vault project delete proj-a proj-b --moved-to <team-url> --dry-run`,
   against the source vault (add `--vault <path>` if the source is not your
   default vault), then paste the printed line. **Keep the `Undo` lines it
   prints.**
4. `vp config bind proj-a proj-b --vault ~/team-vault`, then reload the AI
   host.

**On each host H:**

5. `vp vault pull` (it acts on the default vault). This brings in the
   departure records and removes the moved trees.
6. `vp vault clone <team-url> ~/team-vault --bind proj-a proj-b --dry-run`,
   then paste the printed line, then reload the AI host.

From then on, a session in any checkout of `proj-a` or `proj-b` reads and
writes the team vault on both hosts.

### Undo

On host A, run the `undo:` lines that step 2 printed, **then** the `Undo`
lines that step 3 printed. Each set is a `git revert` plus one push line per
remote. Run them in that order.

Undo is plain git, so it applies only while the destination still holds
exactly what the copy put there. `git revert` does not check this for you.
Before undoing, confirm that this prints nothing:

```bash
git -C ~/team-vault log --oneline <copy-commit>..origin/main -- Projects/proj-a palace/proj-a
```

Repeat it for each project. Once anyone has written to the project in the
destination, plain-git undo no longer applies. In v1 a project cannot be
copied back into a vault that holds its departure record (`vp vault copy`
refuses), so moving it back is not supported by the commands as of v12.2.4.

After the undo, every host, A included, pulls **both** vaults:
`vp vault pull` and `vp vault pull --vault ~/team-vault`. Once the
team-vault pull brings in the copy revert, any write through the old
binding refuses with `stale project binding`, because vp will not write to
a vault that no longer holds the project. To clear the binding, remove the
project's `[project_vaults]` line (or restore `config.toml.bak`). If you
removed the line, bind again after a redo. If you left it, it works again
once the redo lands and the host has pulled both vaults.

To redo the move, A runs `vp vault pull` in the source vault and repeats
steps 2–3.

### If a host's pull refuses

If step 5 refuses with "refusing to bring … onto this host's work", host H
had unpushed work under a moving project. Nothing was merged, and HEAD and
the working tree are unchanged.

The supported recovery is to **undo and redo the move**. This is the path
the end-to-end test proves, and the one
[ADR-013](adr/013-vault-project-lifecycle-and-departure-records.md) specifies:
1. A runs the undo lines (see [Undo](#undo)).
2. H runs `vp vault pull`, then `vp vault sync`, to publish its work.
3. A runs `vp vault pull` and repeats steps 2–3. The copy now includes H's
   work.
4. H does steps 5–6.

The refusal also prints a manual route for one host: keep the work on a
`hold/departed-<project>-<date>` branch, carry it to the destination vault,
reset, and pull again. The end-to-end test does not cover that route, and
its "bind this host first" step refuses (`pull first`) until the host's
default vault holds the departure, which happens only after the reset. Use
undo-and-redo.
