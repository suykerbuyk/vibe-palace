# Restart — Context Restoration

Restore full AI session context for the {{PROJECT}} project.

This command covers only the session-start **mechanics**. Standing
behavioral rules — pair-programming paradigm, investigation-first
workflow, task-management discipline, core principles — are the
Vibe-Palace **doctrine**, served on demand from the binary. Fetch it
with `vp_get_doctrine` in Step 2 below and follow it for the rest of
the session; the project's `workflow.md` (FETCHED in Step 2 through
`workflow_uri` — bootstrap no longer inlines it) carries only
project-specific patterns.

## Step 1: Vault Sync (multi-machine)

Before loading context, run the surface preflight, sync the vault so you
pick up the latest state from other machines, then run the read-only
hygiene checks over the synced result. Every operation in this step is
an MCP tool call — no Bash is required, so the step works identically on
AI hosts without arbitrary-shell support (Claude, Grok, Zed).

### Surface preflight (run first)

Before pulling, loading context, or mutating anything, confirm this
binary can safely write to the vault. Call `vp_surface_check` (the MCP
tool). It returns the same surface verdict a mutating vault write would
face — `status` is `"pass"`, `"fail"`, or `"info"` — without loading the
embedder model, so it stays near-instant even on a cold cache.

- If `status` is `"fail"`, the vault was last written by a newer `vp`
  binary than this host has installed. **Halt the entire restart** — do
  not pull, tidy, bootstrap context, or retire tasks — and
  surface the tool's `details` lines to the human verbatim. They name
  the version mismatch and carry the remediation (the `git pull && make
  install` upgrade, plus the at-risk override); relay them as-is rather
  than paraphrasing.
- If `status` is `"pass"` or `"info"`, proceed to the vault git state check below.

### Vault git state (before anything writes)

The vault sync and the tidy below write to the vault. First call `vp_check`
with exactly this one selector:

```json
{"checks": ["vault-git-state"]}
```

**Only `"pass"` or `"skip"` lets vault writes go on.** Then proceed to the
vault sync.

On any other verdict (`"fail"` or `"info"`), a call error, or an unknown
selector: relay the row's `summary` and `details` lines to the human verbatim
(or the error in one line) and **make no vault write** (tidy, sync, capture,
resume, task). Skip the vault sync and the tidy, and continue with the reading
steps. If the row says a merge may be running, wait and check again first.

### Vault sync (pull)

Call `vp_vault_sync` with `action: "pull"` (the MCP tool). It discovers
configured remotes automatically and pulls from each, self-healing
stale local template copies before the merge. It returns
`{status, action, output}`, where `output` is the captured per-remote
git text (`[pull <remote>] …` lines, plus any `[heal] …` lines).

- 🔴 **Restart never waits on the embedder.** Regardless of what `output`
  shows — a merge, a no-op, or several files pulled — do **not** call
  `vp_refresh_index` here. A cold embedder loads an ONNX model and can spend
  minutes re-embedding a large corpus; structural ranking is bootstrap's
  designed cold-start path (`ranking.fallback_reason: "embedder_not_ready"`
  is expected, not a defect), and a pull from another machine is not a reason
  to pay that cost before the session has even started. If the human wants
  semantic ranking, read this host's `index_coverage` and its reason (or
  `vp_index_status <project>`): for `stale`, `unbuilt`, or `partial` with a
  backlog or failing archives, tell them in one line that `vp index rebuild
  <project>` is the explicit path — do not run it for them, and do not
  special-case "only if this project's files changed": a rebuild still blocks
  on a large corpus. Rebuilding on purpose is `vp index rebuild` (or
  `vp_refresh_index`) called explicitly, outside restart, by an operator who
  chose to pay for it.
- If `output` shows a merge conflict or files git flags for manual
  resolution (e.g. `CONFLICT`, "Automatic merge failed"), inform the
  user before proceeding.
- If the call returns an error (no remote configured, network failure),
  warn and proceed — local state is still valid. An ssh authentication
  failure (`Permission denied (publickey)`) on a host whose key has a
  passphrase means the key is not loaded in `ssh-agent` (vp runs git over
  ssh with `BatchMode`, so it cannot prompt): tell the human to `ssh-add` it;
  do not retry in a loop.
- A `git is disabled` refusal is expected on a host whose operator set
  `git_enabled = false`: proceed to the next step, do not retry, do not fall
  back to the Bash `vp vault …` command (it refuses too), and do not edit
  the config.

### Vault tidy (heal capture residue)

After the Surface preflight passes (and only then), sweep any
uncommitted capture artifacts left by prior sessions, crashes, or
other machines so the vault is clean before context loads. Pull ran
first, so this tidies the already-merged state.

Call `vp_vault_tidy` (the MCP tool — prefer it over Bash so the
command works in AI hosts without arbitrary-shell support; fall back
to `vp vault tidy` via Bash only if the tool is unavailable). It
commits **only** machine-generated capture artifacts (session
summaries, transcript archives, `.surface` stamps, knowledge-graph
entities/triples; on a vault that carries the migration marker only
authored knowledge-graph records and never drawers, which are then
per-host derived data) and pushes to every configured remote,
degrading to a local-only commit when no remote is configured. It
**never** runs `git add -A`: non-artifact dirt is reported, never
committed.

If the result lists any **Reported** paths, surface them to the user
— they are unexpected vault dirt that needs human eyes (e.g. a stray
`Projects/<slug>/` scaffold from an accidental `vp init`). Then
run the hygiene checks below.

A `git is disabled` refusal is expected on a host whose operator set
`git_enabled = false`: proceed to the next step, do not retry, do not fall
back to the Bash `vp vault …` command (it refuses too), and do not edit
the config.

### Vault hygiene checks (advisory — reported, never a gate)

The pull and the tidy have settled the vault, so run the read-only
diagnostic suite on the state you are about to load context from. Call
`vp_check` (the MCP tool) with an **explicit** selector list:

```json
{"checks": ["vault-filesystem", "vault-git-state", "stray-scaffolds", "surface-merge-driver", "resume-caps", "resume-refs", "vault-abs-paths", "template-drift", "writer-identity", "stale-mcp", "release-version"]}
```

Name that list deliberately. Do **not** omit the argument, and do
**not** add `surface`: `vp_surface_check` already ran at the top of this
step, so including it would repeat a scan for no new information.

`template-drift` is why this step no longer prescribes a shell `vp check`
alongside the MCP call: the vault's `Templates/` tree is now compared
against the binary's embedded corpus over MCP, so a shell-less host
reaches it too.

`stray-scaffolds` is the reason the tidy step above does not have to
keep nagging: scaffold-only orphan projects are reported **once, here**,
where they can be acted on, instead of re-listed on every tidy until the
operator stops reading tidy output.

The result is `{status, summary, checks: [{name, status, summary,
details[]}]}`. Report the **per-check rows** to the human — for every
row that is not `"pass"`, give its name, its status, its summary, and
its `details` lines verbatim. The top-level `status` is an **advisory**
worst-of roll-up across independent scans that disagree about an absent
vault; key nothing off it.

- 🔴 **An `"info"` verdict is a REPORT, never a gate.** These are
  Info-or-Pass by design. The exception is `vault-filesystem`,
  which returns `"fail"` for a vault sitting on a filesystem that
  rejects `":"` in filenames (NTFS/exFAT) — a real finding, and still
  only a finding here: relocating a vault is a deliberate human move,
  not something a restart performs or waits on. Whatever comes back,
  report it and **continue to Step 2 regardless**. Vaults carry standing
  `resume-caps` findings today; a restart that
  refused to proceed on those would strand every host.
- **`vault-git-state` is the one row that stops writes.** Anything but `"pass"`
  or `"skip"` there is handled as in the check before the sync. Reading context
  continues.
- **Report, do not auto-fix.** Do not rewrite `resume.md`, retune caps,
  or add pins to close a finding as part of the restart. Surface it; the
  human decides whether it becomes work.
- If the call itself errors (an older `vp` on this host may not carry
  the tool), say so once and continue — these are diagnostics, not a
  gate.

## Step 2: Bootstrap Context, then FETCH the documents

Call `vp_bootstrap_context` with the project slug:

```json
{"project": "<slug>"}
```

- **project**: always pass the project slug when known (replace `<slug>` —
  e.g. `vibe-palace`). Do **not** copy a blank value. If you do not know it,
  read `.vibe-palace.toml` `[project].name` or call `vp_list_projects`. On
  stdio MCP the server may high-confidence-default from cwd when omitted; on
  HTTP serve (`vp mcp serve`) project is schema-required. Prefer naming it
  explicitly either way.

Also add `project_repo_path` — the absolute path of the PROJECT checkout this
session is running in (not the vault), normally just your own primary working
directory, which you already know from your environment:

```json
{"project": "<slug>", "project_repo_path": "<your session's own working directory, absolute>"}
```

This is what opts you into the `project_repo_freshness` instrument below: the
vault gets synced in Step 1, but nothing checks the PROJECT repo against its
remote unless you pass this. There is no cwd fallback on any transport — an
omitted value silently skips the check rather than guessing at a path.

### 🔴 The payload is an INDEX. The documents do not arrive — you fetch them.

`resume` and `workflow` are **not fields of this payload**. Waiting for them,
or reporting that they were "truncated", is reading a contract this tool no
longer has. What you get is an index: instruments, handles, `head_of_queue`,
a session index, and the command and skill lists.

**Fetch both documents now, every restart — not only when something looks
wrong.** Two calls, before Step 3:

```json
{"uri": "<workflow_uri from the payload>"}
{"uri": "<resume_uri from the payload>"}
```

Use `vp_read_resource`, and page until `eof` is true — advance `offset` by the
returned `offset + length`, never by the limit you asked for. `resume_sha256`
covers the FULL RAW resume, so a later compare-and-set write can key on it.

You cannot skip this. `workflow.md` carries this project's standing rules and
`resume.md` carries its state; a restart that reads neither is a session
operating on the doctrine alone. **The rules moved into the server before this
delivery changed** — checks and tool guards now enforce what those documents
used to assert in prose — which is what makes fetching-instead-of-receiving
safe. It is not licence to skip the fetch.

### Read the delivery state before you read the payload

- 🔴 **`complete` missing, or a host truncation banner** (`showing first
  N KB of M KB`, or any "result truncated" notice) ⇒ **the HOST cut the
  result.** `complete: true` is the last field of the payload and carries no
  `omitempty`, so it arrives on every whole result and on no cut one. The
  fields you cannot see are the ones that would have told you what is missing.
  **Re-call `vp_bootstrap_context`.** Do not go looking for the result
  somewhere else on this host — a persisted copy is host-local state, and a
  restart that reads one works only on the machine the agent happens to run on.
  The payload is an index of handles, so re-calling is cheap; the documents
  themselves are fetched by URI above and cannot be cut without `eof` saying so.
  Do not carry a cut payload into Step 3.
- **`complete: true` present** ⇒ you have the whole document vp emitted.

The instruments (`health`, `vault_staleness`, `friction_trend`,
`project_repo_freshness`, `ranking`, alerts) LEAD the payload deliberately,
because they are what a host preview keeps. Read them first; the condition
alerts are silent when healthy, so anything you see there wants attention.

- 🔴 **`project_repo_freshness` present with `status: "behind"` or
  `"diverged"`** ⇒ **tell the human before doing anything else.** It means the
  PROJECT checkout (not the vault) is confirmed behind or diverged from its
  upstream remote — planning or building against it risks working on code
  another machine already replaced. Report the remote, the behind count, and
  the newest upstream commit subjects from `project_repo_freshness.remotes`
  verbatim; do not fast-forward or otherwise mutate the checkout yourself —
  syncing it is the human's call.
- `status: "unverified"` (no remote configured, network unreachable, or the
  field is simply absent because `project_repo_path` was not passed) is not an
  error and needs no report — it means the check could not run, not that
  anything is wrong.

`ranking` is the exception that is never silent: it names the ranker that
ordered the rows below, the head-of-queue slug they were ranked against, and
how many candidates it chose from. `active_task_count` larger than the number
of `head_of_queue` rows means there is more open work than the queue shows —
call `vp_list_tasks` for the rest. Session rows carry a `uri` and no summary:
read one when you need the narrative.

Then fetch the full operating doctrine with `vp_get_doctrine`:

```json
{"project": "<slug>"}
```

The project `workflow.md` you fetched above is deliberately **thin** — it
carries only this project's patterns plus a minimal pointer at the doctrine —
so the doctrine fetch is not optional: it is where the standing behavioral
rules arrive.

One of those rules bites the moment you write your first task section this
session, so it is worth knowing before you do: **name an H2 section by its
topic, never by a claim.** `amend` is keyed on the heading text and cannot
rewrite it, so `## Options` survives and `## Options — none of these is
decided` is false the moment one is. The doctrine's Task Management section
carries the rule, the worked examples, and the preamble-is-provenance half.

After bootstrap, the two document fetches and the doctrine fetch, continue
loading context in the order below.

## Step 3: Plans Live in the Vault

There is nothing to sweep here. A plan is a **task**, and tasks live in the
vault under `Projects/<slug>/tasks/`, reached only through `vp_list_tasks`,
`vp_get_task` and `vp_manage_task`.

**Do not walk a host directory looking for plan files.** A restart that globs
a host-local plan/scratch area reads the filesystem of the machine the *agent*
happens to run on, which is not where the vault lives — the MCP server may be
reached over the network with the vault mounted beside it. That step failed the
network test, and it is deleted rather than fixed.

List the open plans with `vp_list_tasks`, and write a new one with
`vp_manage_task` `action: create`.

## Step 4: Report Retirement Candidates (never retire)

**Never retire a task here. Never retire a task anywhere without explicit
human approval.** The operator's standing Rule 0 is: *nothing is ever done
until the human says it is done.* A session-start sweep that retires tasks on
its own reasoning violates that directly — and a plan that was written but
never implemented would get filed into `done/` at the next session start,
where nobody would look at it again.

So this step **reports**, it does not act:

- List active tasks with `vp_list_tasks` (excludes `done/` and `cancelled/`).
- For each, read its title and status line, and check
  `git log --oneline -20` for commits that plausibly implement it.
- If a task **looks** complete (status says "Done"/"Complete", or every
  checklist item is checked and recent commits match its subject), add it to
  a **"possible retirement candidates"** list you show the human.
- Present that list and stop. The human decides. If they approve a
  retirement, then — and only then — call `vp_manage_task` with
  `action: retire` and `approved_by_human: true`, and record it with
  `vp_append_iteration`.
- Report candidates as "Task {slug} may be complete — review recommended".
  Leaving a finished task active costs nothing; burying an unfinished one in
  `done/` costs a whole plan.

## Step 5: Structured Context (optional)

- Call `vp_get_project_context` for structured context (sessions,
  threads, decisions, friction trends, knowledge).
- Read `iterations.md` on demand only — not required for routine work.
- `doc/*.md` — stable reference (architecture, design, testing) —
  read on demand when needed.
- **Vault-audit staleness rides in the `vp_bootstrap_context` payload and is
  silent when fresh.** If it fired, that is your cue to run `vp audit vault`
  (or the `/vpc-vault-audit` command for the full adversarial pass). The audit
  is advisory — a FAIL exits 0 — so it never blocks the restart; surface any
  new/stale/unknown findings to the human. Do NOT run it unprompted when the
  payload is quiet.

## Step 6: Confirm and Recommend

Briefly confirm what you loaded and note the current state: test
count, open tasks, recent session activity, and what was last worked
on based on recent git history. If active task files exist,
summarize each with its priority and status, and recommend which to
start based on priority order and dependencies.

`head_of_queue` is the server's own answer to that last question,
derived from the task graph. Say where you agree with it and where you
do not — it orders by structure, and you have read the bodies.

After this command, follow the doctrine (fetched with `vp_get_doctrine`
in Step 2) for the standing rules that govern the rest of the session,
and the project's `workflow.md` (fetched in Step 2 via `workflow_uri`)
for this project's own patterns.
