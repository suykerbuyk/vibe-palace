# Commands and Skills

**Last updated:** 2026-12-21

Vibe-palace lets users create custom **commands** and **skills** as plain
markdown files. No recompilation, no config edits, no frontend-specific
plumbing. Drop a `.md` file in the right directory and any MCP-capable AI
frontend can discover and use it.

This document covers the two resource types, where they live, how to create
them, and how they reach the AI.

---

## Concepts

### Commands — Imperative Instructions

A command is a plain markdown file (no frontmatter) containing step-by-step
instructions. When invoked, the AI is told to **execute these instructions
now** — not summarize, not discuss, but perform them.

Use commands for repeatable workflows: session bootstrap, documentation
updates, architecture reviews, dependency audits, release checklists.

**Built-in commands** (embedded in the `vp` binary):

| Name | Purpose |
|------|---------|
| `restart` | Sync vault, restore context, sweep orphaned plans |
| `wrap` | Update resume and dependent docs to reflect current state |
| `stage` | Prepare a commit: light gate, author commit.msg, stage files by path (the commit-prep subset of wrap) |
| `review-plan` | Critical architecture review of a task plan |
| `cancel-plan` | Archive a planned task found not worth implementing |
| `capture` | Record a session summary with decisions and open threads |
| `execute-plan` | Dispatch subagents per phase to execute a task plan in an isolated `<root>/.vp/wt/<slug>` worktree (via `vp worktree`), gate the `<slug>` branch, and hand the human the fast-forward-only merge — so multiple plans run concurrently |
| `license` | Add or update dual MIT/Apache-2.0 licensing |
| `makefile` | Audit or create a Makefile facade for the build system |
| `vault-audit` | Adversarial whole-vault audit: runs `vp audit vault` and adds the Layer-2 human-judgment pass |
| `tasks-epics` | Roll-up table of every epic — open/total counts, priority, status |
| `tasks-epic <slug>` | One epic's subtree re-rooted, each task tagged with its derived role |
| `tasks-standalone` | Tasks with no parent and no children — the no-epic bucket |
| `tasks-read <name>` | Print one task/epic body verbatim; searches `active`/`done`/`cancelled` |
| `herdr` | Load the session's Herdr skill from the installed binary (`herdr --skill`). Inside a Herdr pane, or from outside with an operator-named persistent session (`herdr --session <name>`) |

The four `tasks-*` commands are thin wrappers over the `vp_list_tasks` /
`vp_get_task` MCP tools (see [MCP Tools](#mcp-tools) below).

### Skills — Behavioral Guidelines

A skill is a markdown file **with YAML frontmatter** that defines a persona
or analytical framework the AI adopts for the session. Skills have two
required frontmatter fields:

- `name` — identifier used in MCP tool calls
- `description` — what the persona is for, leading with a short noun
  phrase. Host shims show only a one-line label derived from its first
  60 bytes. The user invokes a persona with `/vps-<name>` or a typed
  `vps-<name>`. Claude Code cannot invoke one itself
  (`disable-model-invocation`); on Cursor and Grok the short label makes
  that unlikely but not impossible

Skills can include a `references/` subdirectory with supporting documents
(checklists, frameworks, domain knowledge) that the AI can pull in as needed.

**Built-in skills** (embedded in the `vp` binary):

| Name | Purpose |
|------|---------|
| `chair` | The Chair over one or more implementor agents — visible Herdr panes or ephemeral subagents; loads `herdr` only when the topology resolves to Herdr mode; runs `restart` first if this session has not bootstrapped |
| `code-digger` | Read-only codebase cartographer and auditor — onboarding maps, architecture deep-dives, a severity-ranked issue register |
| `epic-orchestrator` | Parallel epic-closure orchestrator — isolated worktrees and subagents, adversarial review before implementation, human gate at the end |
| `pair-reviewer` | Dual-agent pairing: review chair beside an implementation orchestrator |
| `second-opinion` | Adversarial review by a different model, headless; findings are witness statements until re-derived from source |
| `startup-analyst` | Startup and early-stage business plan analyst |

---

## 5-Tier Palace-Scoped Precedence

Resource resolution uses five tiers. First match wins — no merging across
tiers.

| Tier | Location | Scope |
|------|----------|-------|
| 1 (highest) | `{vault}/Projects/{project}/commands/{wing}/{room}/{name}.md` | Room-specific |
| 2 | `{vault}/Projects/{project}/commands/{wing}/.wing/{name}.md` | Wing-specific |
| 3 | `{vault}/Projects/{project}/commands/{name}.md` | Project-wide |
| 4 | `{vault}/Templates/commands/{name}.md` | Shared across all projects |
| 5 (lowest) | Compiled into the `vp` binary | Fallback defaults |

Same structure applies with `skills/` in place of `commands/`.

**`.wing/`** is a sentinel directory that distinguishes wing-level resources
from room subdirectories. Without it, a file at `commands/backend/deploy.md`
would be ambiguous — is `backend` a wing or a room?

**`{vault}`** is the vault this project resolves to: a `vault_path` in the
gitignored `.vibe-palace/local.toml` (throwaway trees), else the project's
`[project_vaults]` binding in `~/.config/vibe-palace/config.toml`, else that
file's `vault_path`
([ADR-012](adr/012-vault-resolution-precedence-and-host-project-bindings.md));
the tracked `.vibe-palace.toml` is identity only, and a malformed or conflicting
tier — or a git-tracked marker carrying `vault_path` — refuses rather than
falling through.

**`{project}`** is the project slug detected from the working directory or
passed explicitly via the `project` parameter.

When `wing` and `room` are not provided, resolution falls back to the 3-tier
chain (tiers 3–5: project > vault > embedded).

### Override behavior

There are two override tiers, and both are supported:

- **Vault-wide**: a file in `Templates/commands/` applies to every project
  in that vault. Under a name no built-in uses it adds a vault-wide command —
  the only way to publish a command to every project in the vault. Under a
  built-in's name it overrides that built-in for every project in the vault.
- **Per project**: a file with the same name in the project's `commands/`
  directory overrides the built-in (and any vault-wide override) for that
  project only.

An override completely replaces the lower-tier version — there is no
inheritance or merging.

**`Templates/` is per vault.** A project bound to another vault
(`vp config bind`, ADR-012) sees that vault's `Templates/`, not the default
vault's. `vp vault copy` carries a project's footprint, `Projects/<slug>/`
and `palace/<slug>/`, and never `Templates/`; `vp vault rename` moves that
same footprint within one vault and leaves `Templates/` untouched. So
project-tier overrides travel with the project and vault-wide `Templates/`
overrides do not: re-create any the project needs in the target vault. See
[Vault lifecycle](VAULT-LIFECYCLE.md) and
[ADR-013](adr/013-vault-project-lifecycle-and-departure-records.md).

No vp reconciler and no upgrade command changes an override in either tier.
`vp config sync` never writes a template, never prompts about one, and
never commits the deletion of a committed override. An override it finds
under a vp mirror in the worktree is restored from HEAD. One you deleted is
left uncommitted: sync prints the reset verb that finishes the removal, or
the `git -C <vault> checkout HEAD -- <file>` that restores it; the upgrade
commands list an override as `[keep]`. "Safe"
here means safe from vp's reconcilers and upgrade commands:
`vp_vault_write` / `vp_vault_edit` / `vp_vault_move` / `vp_vault_delete` and
`vp vault commit --paths .` are direct edits and reach any tier.

Three things to know about a vault-wide override of a built-in:

- **Edit it before you sync.** `vp config sync` judges a `Templates/` copy by
  its bytes alone: a copy identical, line endings aside, to the current
  built-in or to a version in the frozen `internal/templates/shipped.txt`
  (every version reachable from `1f3bb62`, plus two rows carried from the
  since-deleted tag `pre-rebase-501c96e`, pinned by hash in the file) is
  vp's, not an override, and is pruned.
- **It shadows the built-in for every project**, and it misses changes the
  binary relies on — `commands/wrap.md` supplies the `expected_sha256` that
  `vp_update_resume` demands, for example. `vp_check` `template-drift` lists
  every override as `Info` so it stays visible.
- **To drop one, name it** with a reset, not `vp vault delete`.

To remove a vault override of a built-in, name it: `vp commands reset NAME`
(or `vp skills reset NAME` for a skill or one skill file). The reset removes
the file so the built-in serves it again, keeps a backup named by the file's
content (`<file>.<sha12>.bak`, never overwritten), and on a vault that is its
own git repository commits the removal locally. `--dry-run` previews it. See
[Resetting an override](TUTORIAL.md#resetting-an-override).

To scope a command to a specific wing or room, place it in the appropriate
subdirectory under `commands/{wing}/.wing/` or `commands/{wing}/{room}/`.

---

## Creating a Command

### 1. Choose a location

- **All projects in the vault**: `{vault}/Templates/commands/{name}.md` — a new name
  adds a command; a built-in's name overrides it vault-wide (edit the copy
  before syncing; see [Override behavior](#override-behavior))
- **One project**: `{vault}/Projects/{project}/commands/{name}.md`
- **One wing**: `{vault}/Projects/{project}/commands/{wing}/.wing/{name}.md`
- **One room**: `{vault}/Projects/{project}/commands/{wing}/{room}/{name}.md`

### 2. Write the markdown

Commands are plain markdown — the body is the instructions. An optional
leading YAML frontmatter fence may carry `argument-hint: <hint>`, which is
lifted into the generated slash-command shim; everything else is body. Write
instructions the way you'd brief a capable developer:

```markdown
Audit Go module dependencies for this project.

1. Run `go list -m all` to get the full dependency tree
2. Run `go mod verify` to check integrity
3. Check for known vulnerabilities with `govulncheck ./...`
4. Report: total deps, any verification failures, any CVEs
5. If CVEs found, propose `go get` commands to upgrade affected modules
```

Save this as `audit-deps.md` and `vp_cmd` (a typed `vpc-audit-deps`) finds
it at once: the resolver reads the vault on every call. A `/vpc-audit-deps`
slash-menu entry needs a shim refresh (`vp init` or `vp commands upgrade`
for project shims; `vp mcp install --claude-plugin` or `--grok` for the
user-global plugins). The user-global plugins list commands without a
project, so a project-tier command never gets a user-global menu entry; it
stays reachable through `vp_cmd`.

### Placeholders

The resolver expands four placeholders in every command body and `SKILL.md`
body it serves (`internal/scopetoken`); `references/` sections returned by
`vp_get_skill_section` are served unexpanded:

| Placeholder | Expands to |
|-------------|-----------|
| `{{PROJECT}}` | The project slug |
| `{{WING}}` | The wing slug |
| `{{ROOM}}` | The room slug |
| `{{DATE}}` | Today's date, `YYYY-MM-DD` |

A placeholder whose scope is not set expands to nothing: the built-in
`capture` says "work for {{PROJECT}} without", which resolved with no
project reads "work for  without". Other `{{UPPER}}` shapes are left as
written. A whole-file vault write that carries fewer of a placeholder than
the file on disk is refused, so compose an edit from the raw bytes
(`vp_vault_read`), not from an expanded `vp_cmd` / `vp_get_command` result;
remove a placeholder deliberately with `vp_vault_edit`.

### 3. Guidelines for effective commands

- **Be imperative**: "Run X", "Check Y", "Report Z" — not "You could try..."
- **Reference MCP tools by name**: The AI knows its tools; tell it which to use
- **Include verification steps**: Don't just say "do it", say "then confirm it worked"
- **Keep it self-contained**: A command should work without external context
- **Use conditionals for branching**: "If X, do A; otherwise do B"

---

## Creating a Skill

### 1. Create the directory structure

```
{vault}/Templates/skills/{name}/
    SKILL.md              # Required: frontmatter + guidelines
    references/           # Optional: supporting documents
        checklist.md
        framework.md
```

This is the vault-wide location: a skill with a **new** name is added for
every project in the vault, and a built-in's name overrides that built-in
for all of them
(edit every copied file before syncing — an unedited one is vp's bytes and
is pruned; see [Override behavior](#override-behavior)). To override a skill
for one project only, use `{vault}/Projects/{project}/skills/{name}/`.
`vp skills reset NAME` removes a vault-wide override, keeping a backup.

Skills are always **directory-form** — a `{name}/` subdirectory
containing `SKILL.md` (and optionally a `references/` tree). Flat-file
skills (`skills/{name}.md`) are not supported; the resolver ignores
them (they are neither listed nor resolved) and the embedded seed ships
only directory-form skills. The
directory is the unit of override: a project-tier
`Projects/<slug>/skills/{name}/SKILL.md` shadows the vault's persona
entry, while each `references/<section>.md` file falls through
independently to the next tier if the higher tier doesn't supply it.
This lets a project override the persona without re-authoring every
reference file.

### Frontmatter schema

`SKILL.md` begins with a YAML frontmatter fence parsed by
`internal/skills/frontmatter.go`:

| Field | Type | Purpose |
|-------|------|---------|
| `name` | string | Canonical identifier (matches the directory name). |
| `description` | string | What the persona is for. Host shims carry only the label `Vibe-palace skill — ` plus its first 60 bytes (`commands.ExtractBrief`); no host sees the rest. |
| `paths` | `[]string` | Optional glob hints; rendered only into the Cursor rule's `globs`. |
| `lifetime` | string | `"postural"` (default) or `"transactional"`. Parsed and defaulted only; nothing in vp acts on it. |

A missing `lifetime` defaults to `"postural"`. vp does not enforce either
value: `vp_skill` returns the same activation frame for both, and shims do
not render the field. The stay-active-until-`vps-clear` contract is taught by
the agent-file managed block and the shim text. Malformed or
missing frontmatter produces a parser error; Phase 1 requires every
directory-form skill to carry a frontmatter block.

### Per-file fallthrough

`ResolveSkillDir(name, project, wing, room)` locates the first tier supplying a
`SKILL.md` and returns it. `ResolveSkillSection(name, section, project, wing, room)`
walks the 5-tier chain independently for each
`references/<section>.md`. Concretely: if a project override ships
only `SKILL.md` and a single custom reference, every other reference
continues to resolve from vault or embedded tiers. The
`ReferenceNames` list returned by `ResolveSkillDir` is the union of
reference basenames discovered at every tier.

### 2. Write the SKILL.md

Skills require YAML frontmatter with `name` and `description`:

```markdown
---
name: code-reviewer
description: >
  Rigorous code reviewer. Triggers when the user asks for a code review,
  shares a diff, or asks "what do you think of this code?"
---

# Code Reviewer

You are a senior staff engineer performing a thorough code review.

Focus on: correctness, edge cases, performance cliffs, API design.
Do NOT comment on style or formatting unless it obscures intent.

## Review Structure

1. **Summary**: What does this change do?
2. **Correctness**: Will it work? What breaks?
3. **Design**: Is the abstraction right?
4. **Verdict**: Ship / Ship with changes / Rethink
```

### 3. Guidelines for effective skills

- **Lead the `description` with a short noun phrase**: host shims show only
  its first 60 bytes, as the label `Vibe-palace skill — <brief>`. A persona
  is meant to be adopted when the user types `/vps-<name>` or `vps-<name>`.
  Claude Code enforces that; Cursor and Grok see only the label, which
  makes a description match unlikely but not impossible. Anything after the
  first sentence is documentation for people choosing a skill. Discovery
  lists (`vp_skill` with no name, `vp_list_skills`, bootstrap
  `available_skills`, `vp skills list`) brief the SKILL.md **body's** first
  non-heading line instead, so write that line as a summary too. Setting
  `paths:` renders into the Cursor rule's `globs`, which Cursor attaches
  automatically whenever a matching file is in play.
- **Define a persona**: Skills work best when they give the AI a clear role
  with specific priorities and constraints.
- **Include anti-patterns**: "Do NOT X" is as valuable as "Do Y."
- **Use references for bulk material**: Domain knowledge, checklists, and
  frameworks go in `references/` so the main SKILL.md stays focused on
  behavior.

---

## MCP Tools

Any MCP-capable frontend can call these — Claude Code, Cursor, VS Code,
or a custom client.

### Canonical: Execute / Activate (with built-in discovery)

`vp_cmd` and `vp_skill` are the canonical entry points. Both do double
duty: with a `name`, they wrap and deliver the target; with no
arguments, they return a formatted discovery list. The managed block
that `vp init` writes into `CLAUDE.md` / `AGENTS.md` points users here,
and `vp_bootstrap_context` surfaces them via the `vpc-<name>` and
`vps-<name>` aliases. When `project` is omitted, both default it from a
high-confidence cwd marker whose `Projects/<slug>/` exists in the vault
(never the directory basename); with no such marker the project is left
unset. That is why global shims need not pass `project`; project-tier
command shims pass `project="<slug>"` explicitly.

| Tool | Parameters | Returns |
|------|-----------|---------|
| `vp_cmd` | `name` (optional), `project` (optional), `wing` (optional), `room` (optional) | Execution frame (see below), or discovery list if name omitted |
| `vp_skill` | `name` (optional), `project` (optional), `wing` (optional), `room` (optional) | Activation frame (see below), or discovery list if name omitted |

### Secondary: read-only inspection

These return structured JSON (`name`, `content`, `source` metadata)
rather than execution-framed text — useful for programmatic callers
that want raw content without the "perform these instructions" wrapper.

| Tool | Parameters | Returns |
|------|-----------|---------|
| `vp_list_commands` | `project` (optional), `wing` (optional), `room` (optional) | Names, sources, and brief descriptions |
| `vp_list_skills` | `project` (optional), `wing` (optional), `room` (optional) | Names, sources, and brief descriptions |
| `vp_get_command` | `name` (required), `project` (optional), `wing` (optional), `room` (optional) | Raw markdown content + source tier |
| `vp_get_skill` | `name` (required), `project` (optional), `wing` (optional), `room` (optional) | Raw markdown content + source tier |
| `vp_get_skill_section` | `name` (required), `section` (required), `project` (optional), `wing` (optional), `room` (optional) | `{content, source}` — one reference file from `skills/<name>/references/<section>.md` |
| `vp_list_tasks` | `project` (required), `include_done` (bool), `include_icebox` (bool), + at most one of `epic` (subtree slug), `standalone` (bool), `epics_only` (bool) | `{tasks: [TaskMeta+role]}` for the flat/epic/standalone views; `{epics: [{slug, title, priority, status, open, total, role}]}` for `epics_only` |
| `vp_get_task` | `project` (required), `task` (required), `include_content` (bool, default true) | Task metadata and markdown, resolved across `active`/`done`/`cancelled`. The result leads with `content_uri` and ends with `complete`; without `complete: true` the body was cut, so page it with `vp_read_resource`. `include_content: false` returns `content_uri` + an excerpt for a large body |

The epic tree and each task's `role` (epic / story / task) are **derived
server-side** from the task `Parent` links — callers never re-scan or re-ask
(see `doc/adr/006-derive-dont-ask.md`). The four `/vpc-tasks-epics`,
`/vpc-tasks-epic`, `/vpc-tasks-standalone`, and `/vpc-tasks-read` slash commands
are thin wrappers over these two tools.

### Doctrine and workflow

Two context-resource tools live alongside the command/skill surface (the
authoritative tool inventory is `internal/mcp/tool_surface.golden.json`):

| Tool | Parameters | Returns |
|------|-----------|---------|
| `vp_get_workflow` | `project` (required) | Resolved `workflow.md` content + source tier + project-file sha256 |
| `vp_get_doctrine` | `project` (required) | The embedded agent operating doctrine + source tier + `doctrine_uri` |

`vp_get_doctrine` (ADR-008 Phase 1) serves the generic, host-agnostic
operating manual — pair-programming contract, investigation-first workflow,
task-management rules, vault-accessor rules — on demand. It is **deliberately
not part of the bootstrap payload**: the embedded `workflow.md` template is
now thin by design, carrying only project-specific patterns plus a contract
paragraph pointing at the doctrine. The doctrine also has a resource form,
`vibe-palace://doctrine/<project>`, and resolves through the same precedence
chain as `workflow` / `resume` — a project may override the embedded copy,
but the embedded copy is the tested floor.

### Execution frames

When `vp_cmd` is called with a name, it wraps the markdown in a directive
frame that tells the AI to act:

```
=== EXECUTE COMMAND: restart ===
Project: vibe-palace | Wing: backend | Room: api | Source: project

The following are instructions for you to execute now. Follow each step.
Do not merely summarize or describe these instructions — perform them.

---

{markdown content}

---

End of command: restart
```

When `vp_skill` is called, the frame says:

```
=== ACTIVATE SKILL: startup-analyst ===
Project: (none) | Source: vault

The following describes a skill you should apply during this session.
Internalize these guidelines and apply them when relevant.

---

{markdown content}

---

End of skill: startup-analyst

References (fetch on demand via vp_get_skill_section):
  - capex-opex
  - competitive-landscape
  - funding-sources
  - reality-validation
  - strategic-partnerships
```

The references list is appended only when the resolved skill directory
actually contains one or more `references/*.md` files. Names are
deduplicated and sorted alphabetically across all five precedence
tiers.

### Fetching references

Once a skill has been activated, the references listed in the frame
can be pulled individually with `vp_get_skill_section`. Sample call:

```json
{
  "jsonrpc": "2.0", "id": 3, "method": "tools/call",
  "params": {
    "name": "vp_get_skill_section",
    "arguments": {"name": "startup-analyst", "section": "capex-opex"}
  }
}
```

The response returns `{"content": "<reference body>", "source":
"<tier>"}`. Reference resolution is **per-file**: a project may
override `SKILL.md` without shipping every reference, and the resolver
transparently falls back to vault or embedded copies for anything the
project did not override.

The same surface is available from the CLI:

```
vp skills list
vp skills show startup-analyst
vp skills show startup-analyst --section capex-opex
vp skills show startup-analyst --no-project
```

Run from a project directory, `vp skills show` resolves the project
detected there by default, exactly as `vp_skill` does, so both serve the
same tier; `--no-project` skips the project tier and `--project SLUG`
names another. With no vault configured it prints the built-in skill.
`vp skills list` does not default the project; pass `--project` to see
project-tier overrides. Every persona shim's MCP-less fallback is
`vp skills show <name>`, run from the project directory.

### Write and wrap tools

The tools above cover command/skill discovery and execution. The wider
write/wrap surface lets an agent complete a session end-to-end without
shelling out to the filesystem. These are catalogued in full (with
parameters) in `doc/PRD-vibe-palace.md` §6.8–6.11; the families are:

- **Vault file CRUD** (§6.8): `vp_vault_read`, `vp_vault_list`,
  `vp_vault_exists`, `vp_vault_sha256`, `vp_vault_write`, `vp_vault_edit`,
  `vp_vault_delete`, `vp_vault_move`. Generic, schema-agnostic access over
  vault-relative paths. `vp_vault_write` performs no schema validation —
  prefer the typed writers below for files that have one.
- **Vault git**: `vp_vault_status`, `vp_vault_sync`, `vp_vault_tidy` —
  sync state, pull/push and capture-artifact tidy for the vault.
- **Vault lifecycle**: `vp_vault_copy`, `vp_vault_rename`,
  `vp_vault_project_delete` and `vp_config_bind` (see
  [Vault lifecycle](VAULT-LIFECYCLE.md)). The earlier MCP-only
  `vp_vault_split` / `vp_vault_merge` were retired in U12. The full list is
  `internal/mcp/tool_surface.golden.json`.
- **Commit lifecycle** (§6.9): `vp_ingest_commit_msg` reads
  `<project>/commit.msg` off disk and writes a stamped vault copy.
- **Wrap state** (§6.11): `vp_collect_wrap_state`, `vp_stamp_iter`,
  `vp_preflight_wrap` — readiness and bookkeeping driven by `.vibe-palace/`
  anchors, which are host-local and never committed; the wrap window comes from
  the `anchor_sha` the stamp records (see
  `doc/adr/002-wrap-state-anchors.md` and its 2026-08-29 amendment).

- **Orphaned transcript archive repair**: `vp archive repair-manifest` /
  `vp_archive_repair_manifest`. With no ARCHIVE argument (CLI) or
  `dry_run:true` (MCP) it lists orphans read-only, with file mtime and filename
  day as hints and the exact apply command. To apply, give the archive plus
  `--adapter` and `--captured-at` (both required operator claims; the latter is
  stored in UTC). An orphan with a stray `.sig` is refused. The manifest carries a `regenerated` marker; the zst is never
  touched; a young archive is refused. **Do not use until every host, hooks
  included, runs v11 or later** (ADR-001, 2026-11-20 amendment).

- **Redundant transcript archive cleanup**: `vp archive dedupe (--project P |
  --all-projects) [--adapter NAME] [--apply] [--allow-local-history] [--vault PATH]
  [--json]`. CLI only (no MCP tool). Covers exactly `codex-raw` and `claude-code` (any other adapter is rejected in v1); `--adapter`
  narrows. The bare command is a dry run. A session archived more than once keeps
  its older archives beside the newest; one is removed only when hashing proves its
  bytes equal, or a byte prefix of, the newest archive's, it and the survivor are
  committed and clean, no symlink is on its path, its bytes are on every remote's live
  tip (else LOCAL-ONLY, skipped unless `--allow-local-history`), and no note is left
  naming it (notes in every project are re-pointed to the survivor first). `.bak`
  files, orphan blobs, signed and distinct archives are reported, never removed.
  One local commit per project, never pushed. Exit 0 done, 1 refused (nothing
  changed), 2 failed (pre-commit deletions restored from HEAD), 3 coverage lost
  (see VAULT-LIFECYCLE). `vp audit vault` reports the same candidates as dimension
  `archive-redundancy`.

The CLI mirrors the vault-CRUD family: `vp vault read|write|edit|delete|move|exists|sha256`,
plus `vp vault commit --paths <p1,p2,...> --message <msg> [--push]` for the
explicit-path commit-then-push that `vp_vault_sync`'s `paths` argument exposes.

---

## Frontend Integration

### The thin CLAUDE.md / AGENTS.md approach

The frontend config file (`.claude/`, `AGENTS.md`, Cursor rules, etc.)
should be a **tool catalog**, not a behavior specification. Its job:

1. **Declare what MCP tools exist** — list the tools the AI can call
2. **State when to call them** — "call `vp_bootstrap_context` at session
   start", "call `vp_capture_session` at end of work units"
3. **Map user shortcuts to tools** — `/vpc-restart` or a typed
   `vpc-restart` → `vp_cmd("restart")`

All actual behavior, workflow rules, and prompt content lives in the vault's
markdown files, served through MCP. The frontend file is the routing table;
vibe-palace is the engine.

This keeps the system **frontend-agnostic**. The same commands and skills
work identically whether the user runs Claude Code, Cursor, Windsurf, or a
custom MCP client.

### User invocation patterns

How users trigger commands depends on their frontend:

| Frontend | Invocation |
|----------|-----------|
| Claude Code | **Preferred:** user-global plugin from `vp mcp install --claude-plugin`. Claude Code loads the **cache** copy and typically offers **`/vibe-palace:vpc-<name>`** (namespaced). Bare `/vpc-*` is the legacy **project** tree (`.claude/commands/`), still emitted by `vp init` when the Claude cache surface is **not** healthy. |
| Grok Build | **Preferred:** user-global `~/.grok/plugins/vibe-palace/commands/vpc-*.md` (+ hub under `…/skills/vpc/`) from `vp mcp install --grok` (often bare `/vpc-*` when no collision). Legacy: project `.grok/plugins/…` still emitted by `vp init` when the Grok user plugin is **not** healthy. Note: `GrokPresent` remains host-wide (`~/.grok` or `grok` on PATH), so fallback project emit can still touch every repo until that host is migrated. |
| Cursor | The agent-file managed block (`AGENTS.md`, `.cursorrules`, `.rules`) routes typed `vpc-<name>` / `vps-<name>` to `vp_cmd` / `vp_skill`. `vp init` also writes one `.cursor/rules/vps-<name>.mdc` per skill when `.cursor/` exists; there are no Cursor command shims. vp registers no MCP server with Cursor: register `vp mcp` yourself. Without it a skill rule falls back to `vp skills show <name>`; commands have no CLI fallback. |
| Zed | MCP-registered host: `internal/mcphost` writes a `context_servers.vibe-palace` entry in Zed settings; no shim files — commands/skills are reached via the `AGENTS.md` managed block instructing `vp_cmd` / `vp_skill` calls. **Invocation works in either pane; durability does not — see [Durability by host](#durability-by-host-claude-vs-hook-less).** |
| Custom MCP client | Direct `vp_cmd` / `vp_skill` tool calls, over stdio (`vp mcp`) or Streamable HTTP (`vp mcp serve`, read-only unless `--allow-writes`) |
| CLI fallback | `vp inject` prints the bootstrap context as JSON; `vp skills show <name>` prints a skill. No CLI prints a command body — commands need MCP (`vp_cmd`). `vp tasks` (`epics`, `read`, `--epic`, `--standalone`) is the CLI twin of the `tasks-*` commands. |

**Claude Code bootstrap primitive.** `/vpc-restart` is the recommended
first message of every Claude Code session. Claude Code does not load
`CLAUDE.md` until after the human's first turn, so the
`BEFORE … call vp_bootstrap_context` directive in the agent-file
managed block fires on turn 2+ at the earliest. A slash shim is
resolved before turn 1 completes — making `/vpc-restart` the
deterministic turn-1 bootstrap trigger. Cursor / Zed / Copilot load
their rules files early enough that the managed-block directive does
the job there; the two mechanisms are complementary. Grok Build's
`/vpc-restart` (and the managed `AGENTS.md` block) likewise names
`project` on the bootstrap call; on stdio the server may also default
from a high-confidence cwd marker when the slug is omitted.

### Shims

A shim is the small host file that puts a command or skill in a host's menu.
It carries a label and a delegation, never the body: the body is served by
`vp_cmd` / `vp_skill` at call time, so editing a command never requires a
shim refresh unless its name or label changes.

| Surface | Command shims | Skill shims |
|---------|---------------|-------------|
| Claude Code, project | `.claude/commands/vpc-<name>.md` | `.claude/skills/vps-<name>/SKILL.md` |
| Claude Code, user-global plugin | `commands/` in the plugin cache (`~/.claude/plugins/cache/vibe-palace-local/vibe-palace/<stamp>/`) | `skills/vps-<name>/SKILL.md` there |
| Grok Build, project | `.grok/plugins/vibe-palace/commands/vpc-<name>.md`, plus the `.grok/skills/vpc/SKILL.md` hub | `.grok/skills/vps-<name>/SKILL.md` |
| Grok Build, user-global plugin | `~/.grok/plugins/vibe-palace/commands/` | `~/.grok/plugins/vibe-palace/skills/` |
| Cursor, project | none | `.cursor/rules/vps-<name>.mdc` (only when `.cursor/` exists) |

- **Content.** Frontmatter with the label (`Vibe-palace command — <brief>` or
  `Vibe-palace skill — <60-byte brief of description>`), a
  `<!-- vibe-palace:shim v=1 sha=… -->` marker, and one instruction to call
  `vp_cmd` / `vp_skill`. The marker's sha is taken over the rendered bytes
  (with the sha blanked) for a skill shim, and derived from the render inputs
  plus the template version for a command shim. Skill shims add a
  `vp skills show <name>` fallback for when `vp_skill` cannot be loaded.
- **`disable-model-invocation: true`** is written on Claude Code skill shims
  only, so Claude Code adopts a persona only when the user invokes it. Cursor
  and Grok shims omit the key; there the short label is the only safeguard.
- **Who writes them.** `vp init` writes project shims, but skips a host's
  project shims (commands and skills) when that host's user-global plugin is
  healthy, reporting an `Info` row. `vp commands upgrade` refreshes and
  removes project shims; `vp skills upgrade` never touches shims.
  `vp mcp install --claude-plugin` / `--grok` write the user-global plugins.
- **Tracked agent files are the team's.** `vp init`, `vp commands upgrade`,
  `vp absorb` and the host installers never write into an agent file
  (`CLAUDE.md`, `AGENTS.md`, `.cursorrules`, `.rules`,
  `.github/copilot-instructions.md`) that git tracks. `init`, `upgrade` and
  `absorb` report the skip; the host installers (`vp mcp install --codex` /
  `--grok` / `--zed`) leave a tracked `AGENTS.md` untouched and print nothing
  about it. When `CLAUDE.md` is tracked, vp's managed block goes in
  an untracked `CLAUDE.local.md`, which Claude Code loads beside `CLAUDE.md`,
  and `/CLAUDE.local.md` is added to this clone's `.git/info/exclude` first
  (never a shared `.gitignore`; no rule, no file). With a CLAUDE file present
  Claude reads CLAUDE files only, not `AGENTS.md`, unless Project instructions
  is `claude-md-and-agents-md`
  (<https://code.claude.com/docs/en/memory>). An agent file that is a symlink
  leading outside the project gets no block. The project ignore lines follow
  the same rule: a tracked `.gitignore` is never edited (the lines go to
  `.git/info/exclude`) and a pattern covering a tracked path is replaced by
  narrow `vpc-*` / `vps-*` globs.

### Durability by host (Claude vs hook-less)

The Zed and Grok Build setup steps are also in the Tutorial
([Zed](TUTORIAL.md#zed), [Grok Build](TUTORIAL.md#grok-build-xai)).

The real axis is **how a session becomes durable**, not "native vs shim."
Shims are host UX that eventually call `vp_cmd` / `vp_capture_session`;
they are not an alternate archive pipeline.

| Host class | Authoritative archive | Capture notes | Memory commit |
|------------|----------------------|---------------|---------------|
| **Claude Code** (hooks) | `vp hook` SessionEnd on the host JSONL | Agent `vp_capture_session` (claim sentinel skips double-note) **or** hook auto-summary | SessionEnd harvest of Claude native memory **and** wrap's `Projects/<slug>/memory/` sync |
| **Zed, Claude-shaped ACP agent** (the supported Zed path) | `vp hook` SessionEnd — **fired by ARCHIVING THE THREAD**, not by idling, `restart`, or `exit`. SessionEnd flushes the `.zst` and closes the note↔manifest link (manifest prefers the wrap note over the Stop stub) | **Stop** writes the attributed note (`host`/`entrypoint`), with no archive yet. Friction is scored at SessionEnd from the complete transcript onto wrap notes that were never scored — not at Stop (early JSONL is bootstrap; auto-capture is not an interaction record). `model` comes from the Claude JSONL | Same as Claude Code |
| **Grok Build** | `vp hook` SessionEnd — **Grok is NOT hook-less** (measured 2026-08-15). It reads Claude's `~/.claude/settings.json`, so the `vp hook` entries there fire for it; `grep -rln "vp hook" ~/.grok/` returns nothing, and the pane's status line reports `stop [hooks: 1]` | Hook auto-summary lands with no agent capture call; agent `vp_capture_session` still supported. Inline archive also available on the MCP path | `vp_memory_*` + wrap sync of `memory/`; Claude-native harvest is a clean no-op |
| **Hook-less MCP capture** (Zed **native** pane) | **Inline archive inside** `vp_capture_session` — **default on** when handshake-derived host ∈ {grok, xai, zed} and `transcript` is non-empty. With **no** transcript the capture **fails loud**: nothing can archive it later | Agent must call capture (usually via `/vpc-wrap` / `vpc-capture`); no SessionEnd fallback | `vp_memory_*` + wrap sync of `memory/` only — harvest is a clean no-op |
| **Unknown / declared-only** | No auto inline archive; pass `archive_transcript: true` + transcript to force | Same MCP capture | Same as hook-less |

**Vibe-Palace in Zed (what the operator must do).** Zed is the one host where durability
depends on a choice the operator makes outside vibe-palace, and neither half is
discoverable:

1. **Configure a Claude-shaped ACP agent** under Zed's `agent_servers` (e.g.
   `claude-acp`) and work in the agent panel. That pane reaches the full durable
   footprint with no vibe-palace change. **This is not a property of ACP** — a
   Claude-shaped agent inherits Claude Code's hook path, ACP itself supplies nothing, and
   `gemini` configured and ended the same way produced **nothing**. Name the
   Claude-shaped agent specifically; do not generalize to "an ACP agent".
2. **Archive the thread to close the session.** Archiving is what ends the ACP session
   and fires `SessionEnd`, which flushes the `.zst` transcript, closes the note↔manifest
   link, and scores friction on wrap notes that were never scored. Idling does not
   (measured: 12m43s, no archive); `restart` and `exit` do not. Threads left open leave
   every transcript archive **and** the wrap-note friction score deferred indefinitely —
   while the session note, which lands at `Stop`, makes it look like capture worked.

The enabling mechanism is `claude-agent-acp` loading
`settingSources: ["user","project","local"]`, which brings `~/.claude/settings.json` and
its `vp hook` entries into scope. That is an **upstream implementation detail of a
third-party package**, not a contract vibe-palace controls — treat a change to it as a
regression risk.

**The native pane is Zed's default and is not the supported path.** It is MCP-only, so it
falls in the hook-less row above: durable only when the agent passes `transcript`, and a
transcript-less capture there now fails loud instead of reporting success. Zed is not a
first-class host; `doc/PRD-vibe-palace-zed-assistant.md` describes an unbuilt extension
and is bannered accordingly.

**Vibe-Palace in Grok Build (index).** Install with `vp mcp install --grok`
([Tutorial](TUTORIAL.md#grok-build-xai)). Commands arrive as
`.grok/plugins/vibe-palace/commands/vpc-*.md` plus a `/vpc` skill hub
(emitted by `vp init` / `vp commands upgrade` from `internal/shims` — do
not hand-edit host-local `.grok/**` as the source of truth). Daily loop:

1. `/vpc-restart` → `vp_bootstrap_context` with `project=<slug>` (stdio may
   cwd-default when high-confidence).
2. Work; use `vp_memory_*` for durable project memory.
3. `/vpc-wrap` → capture with transcript → server auto-inlines the archive
   → wrap commits resume, sessions, and `memory/`.

List fields on capture (`decisions`, `files_changed`, `open_threads`) accept
either a JSON array or a single string (coerced to a one-element list) so
Grok shims that send a lone string do not lose the session at schema
validation. Enrichment-queue drain remains Claude-hook-only; see
[ARCHITECTURE](ARCHITECTURE.md#inline-transcript-archive-on-hook-less-hosts).

---

## Directory Layout Reference

```
{vault}/
├── Templates/                  # Overrides YOU author — empty by default
│   ├── commands/               # Vault-wide commands (illustrative)
│   │   ├── audit-deps.md       # a NEW name: applies to every project
│   │   └── wrap.md             # a built-in's name: overrides it everywhere
│   └── skills/                 # Vault-wide skills (illustrative)
│       └── my-reviewer/        # a NEW name
│           ├── SKILL.md
│           └── references/
│               └── checklist.md
└── Projects/
    └── {project}/
        ├── commands/           # Project overrides + palace-scoped
        │   ├── restart.md      # Project scope (overrides the built-in)
        │   └── backend/        # Wing directory
        │       ├── .wing/
        │       │   └── deploy.md   # Wing scope (backend wing)
        │       └── api/
        │           └── validate.md # Room scope (backend/api room)
        └── skills/             # Same layout as commands/
```

`vp init` never creates `Templates/`; every built-in is served from the
embedded defaults below. The files shown under it are illustrative. An
override of a built-in may live at either tier — `Templates/` for every
project, `Projects/{project}/` for one — and no vp reconciler or upgrade
command changes it; see [Override behavior](#override-behavior).

Embedded defaults (compiled into `vp`):

```
internal/templates/templates/
├── commands/
│   ├── cancel-plan.md
│   ├── capture.md
│   ├── execute-plan.md
│   ├── herdr.md
│   ├── license.md
│   ├── makefile.md
│   ├── restart.md
│   ├── review-plan.md
│   ├── stage.md
│   ├── tasks-epic.md
│   ├── tasks-epics.md
│   ├── tasks-read.md
│   ├── tasks-standalone.md
│   ├── vault-audit.md
│   └── wrap.md
├── skills/
│   ├── chair/                  # SKILL.md
│   ├── code-digger/            # SKILL.md + references/
│   ├── epic-orchestrator/      # SKILL.md + references/
│   ├── pair-reviewer/          # SKILL.md
│   ├── second-opinion/         # SKILL.md
│   └── startup-analyst/        # SKILL.md + references/
├── doctrine.md                 # Served via vp_get_doctrine (ADR-008)
├── enrichment.md
├── resume.md
└── workflow.md                 # Thin: project patterns + doctrine pointer
```

---

## Implementation Details

For contributors working on the command/skill system itself:

- **`internal/context/precedence.go`** — `Resolver` struct implements 5-tier
  palace-scoped lookup. `ResolveScoped(resource, project, wing, room)` returns
  `(content, source, error)`. `ListResourcesScoped(resourceType, project,
  wing, room)` deduplicates across tiers (higher wins). The legacy
  `Resolve(resource, project)` and `ListResources(resourceType, project)`
  delegate with empty wing/room. Resource names are validated against path
  traversal.

### Resource-identifier grammar

Resolver methods accept the following identifier forms. Phase 5 of
`vps-skill-artifacts-cross-ide` extended the grammar so the upgrade
machinery can address per-file skill resources; the original directory
form still works for top-level SKILL.md access.

| Identifier                            | Resolves to                                       |
|---------------------------------------|---------------------------------------------------|
| `workflow`                            | `workflow.md` (tier-walked)                       |
| `resume`                              | `resume.md` (tier-walked)                         |
| `command:<name>`                      | `commands/<name>.md`                              |
| `skill:<name>`                        | `skills/<name>/SKILL.md` (directory form)         |
| `skill:<name>/<relpath>`              | `skills/<name>/<relpath>` (per-file nested form)  |

The nested form `skill:<name>/<relpath>` is what `commands.Plan`
consumes for per-file skill diffs — e.g.
`skill:startup-analyst/references/capex-opex.md` addresses that single
reference. `ListEmbedded("skill")` returns every nested identifier
(SKILL.md + references) so `commands.Plan`, which is override-only,
can classify each skill file as its own `Change`; `ListResourcesScoped("skill", …)` continues to
return skill *names* for the directory-oriented surfaces
(`vp skills list`, `vp_list_skills` MCP tool). The `<relpath>` is
checked for traversal (no leading `/`, no `..`, no empty segments, no
backslashes).

- **`internal/tools/cmd_tools.go`** — `CmdTool()` and `SkillCmdTool()` return
  the `vp_cmd` and `vp_skill` MCP tools. `buildExecutionFrame()` wraps content
  in the directive frame. `buildDiscoveryList()` generates the listing when
  called with no name. `extractBrief()` pulls the first non-heading line for
  discovery output.

- **`internal/tools/command_tools.go`** — `GetCommandTool()`, `GetSkillTool()`,
  `ListCommandsTool()`, `ListSkillsTool()` return the four read-only MCP tools.

- **`internal/tools/register.go`** — `RegisterAll()` wires all tools into the
  MCP registry.

- **`internal/mcp/tools.go`** — `Registry` validates JSON schemas at
  registration time and dispatches handler calls at runtime.

- **`internal/tools/skill_section_tool.go`** — `vp_get_skill_section`.

- **`internal/commands/`** — `list.go`, `upgrade.go` (`Plan`), `reset.go`
  back `vp commands|skills list|upgrade|reset`.

- **`internal/shims/`** — renders and reconciles every host shim (see
  [Shims](#shims)).

- **`internal/scopetoken/`** — the placeholder vocabulary and the
  write-back guard (see [Placeholders](#placeholders)).

## Codex

- `vp mcp install --codex` adds or enables `[mcp_servers.vibe-palace]` in
  Codex's shared `config.toml`; `vp mcp uninstall --codex` disables that entry
  while retaining the operator's approval tables. Reinstall to re-enable it.
- `vp commands upgrade` generates project skills in `.agents/skills/`. Invoke
  a command explicitly as `$vpc-<name>` and a persona as `$vps-<name>`; generated
  `agents/openai.yaml` disables implicit invocation. The managed AGENTS.md
  dispatch rule remains the MCP `vp_cmd` / `vp_skill` path.
  `vp archive dedupe (--project P | --all-projects)` is a dry run by default;
  with `--apply` it removes provably redundant older archives (codex-raw and
  claude-code sessions) from before one archive per session.
- Review and trust the installed hooks in Codex. SessionStart asks the model to
  call `vp_bootstrap_context` with the explicit marker slug before responding.
  SessionEnd archives the supplied transcript path as `codex-raw` and writes a
  fixed-summary receipt. A SessionEnd event is not proof the session ended: the
  Codex daemon's self-updater restarts it on each release and sends the same
  event for every live thread. The archive is therefore a snapshot, the receipt
  says so, and SessionEnd keeps the session marker (`.vibe-palace/codex-session-<id>`),
  only stamping it `ended_at`. The marker is ignored after 24 h; a brand-new
  session's first SessionStart in the checkout removes only siblings carrying
  `ended_at`, under a per-checkout lock. The hook has a 3-second ceiling and archives up to the
  18 MiB compressed cap; if it cannot finish, it exits with an incomplete
  diagnostic and leaves the source available for retry with
  `vp archive create --adapter codex-raw --session-id <id> --project <slug>
  --source <transcript_path>`.
- “Complete transcript unavailable” means Codex did not hand Vibe-Palace a
  usable regular, non-empty file, or the file changed during the read. The
  second hash is best-effort and does not prove a stable snapshot or semantic
  completeness. Raw Codex archives are not claimed searchable. A session has one
  archive: a later SessionEnd with the same bytes changes nothing, and a longer
  transcript that extends the archived one replaces it in place; a rewritten or
  shortened transcript first keeps the old archive as `.bak` files.
