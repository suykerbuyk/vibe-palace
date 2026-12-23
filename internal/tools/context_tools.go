// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/agentfile"
	"github.com/suykerbuyk/vibe-palace/internal/apperr"
	"github.com/suykerbuyk/vibe-palace/internal/capture"
	"github.com/suykerbuyk/vibe-palace/internal/commands"
	vpctx "github.com/suykerbuyk/vibe-palace/internal/context"
	"github.com/suykerbuyk/vibe-palace/internal/kgread"
	"github.com/suykerbuyk/vibe-palace/internal/mcp"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/search"
	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/vaultaudit"
	"github.com/suykerbuyk/vibe-palace/internal/vplog"
)

// BootstrapResult is the response from vp_bootstrap_context.
//
// 🔴 DECLARATION ORDER IS WIRE ORDER IS CUT ORDER, AND THAT MAKES THIS FIELD
// LIST A TRANSPORT CONTRACT RATHER THAN A STYLE CHOICE. encoding/json emits
// struct fields in declaration order, and nothing on the response path
// re-serializes through a map (mcplib.NewToolResultJSON marshals this value
// directly; `vp inject` encodes it directly), so whatever is declared last is
// what a host with a fixed inline cap throws away first.
//
// It used to be declared bulk-first: project, workflow, resume, ... and then,
// at the very tail, the directive, the alerts and `budget`. Measured on a live
// Grok pane 2026-08-12: three payloads of 60.3 KB, 53.4 KB and 32.7 KB were
// each cut at exactly 19.5 KB — a FLAT cap, not a ratio — and the model
// received `project`, a whole `workflow`, and a `resume` that stopped
// mid-sentence. Every instrument and every recovery handle was past the cut.
//
// AN INSTRUMENT PLACED AFTER THE PAYLOAD IT MEASURES CANNOT REPORT ITS OWN
// LOSS. So the order below is: identity, then the budget report, then the
// recovery handles (URI + the digest that CAS-verifies what the URI serves),
// then the compact alerts and the directive — and only then the bulk that a cut
// is allowed to land in. A truncated payload now still carries everything the
// agent needs to go and fetch what it lost.
//
// Changing the order of this struct changes what survives truncation. See
// TestBootstrapInstrumentsPrecedeBulk and TestBootstrapTruncatedPrefixIsDetectable.
// DepartedProject is BootstrapResult.Departed: the project this bootstrap names
// left the vault. Source is "record" (the departure record says where it went)
// or "history" (git history says only that it existed; Kind and To are empty).
type DepartedProject struct {
	Source string `json:"source"`
	Kind   string `json:"kind,omitempty"`
	To     string `json:"to,omitempty"`
	Date   string `json:"date,omitempty"`
}

// departedAlert is the Departed instrument and its directive line, or nil when
// the named project is here (or has never been). It lives outside
// assembleBootstrap because that function's `project` parameter shadows the
// package.
func departedAlert(vault *storage.Vault, slug string) (*DepartedProject, string) {
	if vault == nil {
		return nil, ""
	}
	d, gone := project.Departed(vault.Root, slug)
	if !gone {
		return nil, ""
	}
	return &DepartedProject{Source: d.Source, Kind: string(d.Kind), To: d.To, Date: d.Date}, departedMessage(d)
}

// departedMessage is the Departed instrument's directive line — the one
// producer, which the ceiling fixture calls rather than paraphrasing.
func departedMessage(d project.Departure) string {
	return fmt.Sprintf("🔴 PROJECT DEPARTED: %q is not in this vault — %s. Every write naming %q is refused; "+
		"to bring it back deliberately, run `vp init` in its checkout.", d.Slug, d.Redirect(), d.Slug)
}

type BootstrapResult struct {
	Project string `json:"project"`

	// The recovery handles, ahead of the bulk they point at — a handle that
	// arrives only when the body already fit is not a recovery handle.
	//
	// ResumeSha256 sits WITH them rather than beside Resume: it covers the FULL
	// RAW file, so an agent that pages the body back through ResumeURI needs it
	// to compare-and-set against disk. Stranded on the far side of the bulk it
	// describes, it was reachable only by the sessions that never needed it.
	ResumeURI    string `json:"resume_uri"`
	WorkflowURI  string `json:"workflow_uri"`
	ResumeSha256 string `json:"resume_sha256"`

	// ActiveTaskCount is the whole open backlog, and it sits here — ahead of the
	// bulk, next to the handles — because a backlog that leaves no trace reads as
	// "no open tasks". head_of_queue carries at most headOfQueueN rows; this is
	// how a reader knows how much it is not seeing, and vp_list_tasks is where
	// the rest lives.
	ActiveTaskCount int `json:"active_task_count"`

	// InboxCount is the true total number of entries in the memory capture inbox
	// — never capped. It sits here, an instrument beside ActiveTaskCount and
	// ahead of the bulk, for the same reason: it survives a prefix truncation and
	// an empty inbox still reports a trace (0, serialized — no omitempty). The
	// bootstrap deliberately surfaces only this COUNT; the entry names and bodies
	// are fetched on demand via vp_memory_list / vp_memory_read, not pushed here.
	InboxCount int `json:"inbox_count"`

	// Ranking reports how the rows below were ordered and what they were ordered
	// against. It is the one instrument that is NEVER silent — see RankingReport
	// for why that exception is earned.
	Ranking *RankingReport `json:"ranking,omitempty"`

	// ── STOP-CLASS INSTRUMENTS. Departed, SurfaceMismatch, VaultGitState and
	// VaultDirt are the four conditions that stop a session from doing its work
	// rather than advising it, and they are the four that SUPPRESS the advisory
	// block below. All are computed unconditionally and can hold at once.

	// Departed reports that the PROJECT THIS CALL NAMES LEFT THE VAULT — renamed
	// to another slug, or moved to another vault (project.Departed) — NIL WHEN
	// THE PROJECT IS HERE, for the same reason the fields around it are.
	//
	// It is the first stop-class instrument because it is the most basic stop:
	// the session is bootstrapping a project that no longer exists here, the
	// payload below it is empty-ish for that reason, and every write for it is
	// refused at the dispatch seam. Bounded on purpose: kind, where to, and
	// when — the rename chain and the remedy ride in the directive line, and a
	// moved-to-vault label is capped at departure.MaxLabelLen and contains no
	// character JSON escapes.
	Departed *DepartedProject `json:"departed,omitempty"`

	// SurfaceMismatch reports that the VAULT IS AHEAD OF THIS BINARY — NIL WHEN
	// COMPATIBLE, for the same reason Health and AuditStaleness are.
	//
	// It is declared here, high in the instrument block, because it is the one
	// condition on this payload that makes the session itself unable to proceed:
	// every mutating tool is refused by the surface gate, and the way out is a
	// new binary, which is not something the agent can derive from a truncated
	// message. An instrument that survives the cut is the whole point of this
	// region.
	//
	// 🔴 IT IS STRICTLY THE WEAKER OF TWO ADVISORY SURFACES, AND IS ADDED ON
	// THOSE TERMS. It reports a mismatch that PREDATES session start; it cannot
	// see one that arises mid-session (a sibling host writing a v4 stamp an hour
	// in), and it is not a substitute for the runtime gate. That limitation is
	// ruled on in the task `a-stale-binary-can-still-write-vault-artifacts` — do
	// not re-argue it here, and do not widen this field to try to cover it.
	//
	// Before it existed, a stranded host's first call of the session said NOTHING
	// about the mismatch: the only thing that ever appeared was the generic
	// "vp logged warnings in the last 24h (mcp.makeHandler ×1)" health line, and
	// only AFTER a mutating call had already been refused — vplog categorises
	// "surface gate refused" down to a bucket it shares with schema rejections,
	// so the word "surface" never appeared at all.
	SurfaceMismatch *SurfaceMismatch `json:"surface_mismatch,omitempty"`

	// VaultDirt reports that the vault worktree carries uncommitted non-artifact
	// changes — NIL WHEN CLEAN, for the same reason the fields around it are.
	//
	// It is declared here, directly under SurfaceMismatch, because it is the
	// second of the two conditions on this payload that stop the session from
	// doing its work rather than merely advising it. A surface mismatch refuses
	// every mutating tool; this refuses every DURABLE one — vp_vault_sync will
	// not commit sessions, transcripts, drawers or KG triples while it holds, so
	// a session that ignores it does its work and then cannot save any of it.
	//
	// 🔴 IT IS BOUNDED ON PURPOSE AND MUST STAY SO. Count, plus a sample of
	// vaultDirtSampleN paths, plus one line; the enumeration lives behind
	// vp_vault_tidy, which the message names. See the Health field's note on RecentWarns for what
	// happens when a record list is carried in an alert's slot.
	VaultDirt *VaultDirt `json:"vault_dirt,omitempty"`

	// VaultGitState is the third stop: the vault is mid-operation or has
	// unmerged files ("merge", "cherry-pick", "revert", "rebase",
	// "sequencer", "unmerged"), or holds an index.lock older than vp's own
	// commits make ("index-lock", unverified), or could not be read
	// ("unknown"). NIL ("") WHEN HEALTHY, and while a merge may be a vp pull's
	// own, still running. It is one
	// short word because the bounded prefix has no room for more; the sentence
	// is the alert, and `vp check --check vault-git-state` the reader.
	VaultGitState string `json:"vault_git_state,omitempty"`

	// ── ADVISORY INSTRUMENTS BEGIN. Everything from here to ADVISORY INSTRUMENTS
	// END is ADVISORY: it reports something an operator may want to act on, in a
	// session that can still do its work.
	//
	// 🔴 EVERY FIELD IN THIS REGION IS SUPPRESSED WHENEVER A STOP-CLASS FIELD
	// ABOVE IS SET. See the advisory gate in assembleBootstrap for the reasoning
	// and the measurements; in short, this region has a byte budget and the
	// stop-class instruments plus all of these do not fit inside a host preview.
	// Their absence therefore does NOT mean the condition is healthy when
	// SurfaceMismatch or VaultDirt is present — the ordinary "nil means healthy"
	// reading applies only to a payload with no stop-class field on it.
	//
	// VaultStaleness was moved DOWN here, from above SurfaceMismatch, so that
	// declaration order says what this comment says. It sat inside the advisory
	// region while being declared ahead of both stop-class fields, which made
	// "a new alert added below this line inherits the gate" false for the two
	// fields it actually enclosed. The move is wire-safe precisely because the
	// gate exists: an advisory and a stop-class field are never on one payload,
	// so no reader can observe the reordering.
	//
	// The gate also suppresses one alert that has NO field here at all: the
	// caller-friction line (callerFrictionMessage), which is directive-only and
	// carries no JSON tag. It is invisible to the derived instrument guard for
	// that reason — the guard keys off declarations — so it is named here.
	//
	// A new alert added below this line inherits the gate. One that must survive
	// a stop belongs above it, and must be shown to fit the ceiling in the
	// stop-class branch of bootstrap_instrument_ceiling_test.go.

	// VaultStaleness reports the network-free fetch age of the vault view.
	VaultStaleness *VaultStaleness `json:"vault_staleness,omitempty"`

	// Health rides in the payload every session already loads, so a degraded vp
	// reaches every agent on every host WITHOUT the agent having to think to ask.
	// "Who calls vp_health?" was the wrong question: every pull-based answer is a
	// rule in prose, and `vp check` is this project's standing proof that prose
	// reaches nobody — it has an entire check suite that no template invokes.
	//
	// NIL WHEN HEALTHY, and that is deliberate. An always-on "healthy ✅" is the
	// soft signal agents learn to skim past, which is the same reasoning that
	// killed the `partial` capture status. This field appearing AT ALL means
	// something needs looking at.
	//
	// 🔴 IT CARRIES THE VERDICT, NOT THE RECORDS. `recent_warns` is cleared on
	// the copy that ships here; vp_health serves the full tail. See the clearing
	// site in assembleBootstrap for why — in short, an unbounded record list is
	// the one thing that must not sit in the region a host preview keeps.
	Health *vplog.Summary `json:"health,omitempty"`

	// AuditStaleness nags when the vault audit has gone stale — NIL WHEN FRESH, for
	// the same reason Health is.
	//
	// 🔴 THE RULE IS "SILENT WHEN HEALTHY", NOT A HEADCOUNT. Alerts that fire on a
	// healthy vault are how you train a reader to skim ALL of them — the same
	// reasoning that killed the `partial` capture status. So any new bootstrap
	// alert MUST be silent in the healthy case; one that cannot be needs a
	// priority order or a cap on the set first.
	//
	// THE PRIORITY ORDER THIS SENTENCE ANTICIPATED NOW EXISTS. It is the advisory
	// gate in assembleBootstrap, and it was added because the set outgrew the
	// region rather than because any single alert misbehaved: silence-when-healthy
	// bounds how OFTEN the block is wide, and nothing bounded how wide. A new
	// alert must still be silent when healthy AND must name which side of that
	// gate it sits on.
	//
	// 📏 RECORD THE GREP, NEVER THE COUNT. This comment used to assert "four
	// possible alerts" and the AuditStaleness site below used to call itself "the
	// fourth" — both were stale, and they were stale in the one comment whose job
	// is to gate additions. Caller friction was appended later and never counted,
	// and the ladder raises two more. Derive it, do not recall it:
	//
	//	grep -n "alerts = append" internal/tools/context_tools.go
	//
	// Note the set is two CLASSES, and only the first is about the vault:
	// CONDITION alerts (friction trend, vault staleness, health, caller friction,
	// audit staleness) report something an operator may need to act on; DELIVERY
	// alerts (task list shed, budget reason) report this payload's own reduction
	// and are raised by the ladder after the condition alerts are composed.
	//
	// A capability announcement is NEITHER. "Feature X is available" is not a
	// warning, nothing is wrong, and nobody must act — it belongs in the
	// capability directive (renderPostBootstrapInstructions), which shares this
	// field but not this channel. Do not spend an alert on one.
	AuditStaleness *vaultaudit.Staleness `json:"audit_staleness,omitempty"`

	// ProjectRepoFreshness reports whether the PROJECT checkout this session
	// is running in (not the vault) is behind, ahead of, diverged from, or
	// unverified against its git remote(s) — NIL WHEN UP TO DATE OR AHEAD, for
	// the same reason AuditStaleness is. Attached only when project_repo_path
	// was supplied on the call (bootstrapParams); omitted entirely otherwise,
	// exactly like every other opt-in advisory here.
	//
	// It exists because vault_staleness (above) answers this question for the
	// VAULT and nothing on this payload used to answer it for the code: a
	// session could plan and build against a project `main` another machine
	// had already moved past, with nothing in bootstrap or restart flagging
	// it. See the task that added this field for the incident that surfaced
	// the gap.
	ProjectRepoFreshness *storage.RepoFreshness `json:"project_repo_freshness,omitempty"`

	// FrictionTrend is computed early, with the session listing it derives from,
	// and CLEARED by the advisory gate rather than skipped. It is the one
	// advisory whose cost is already sunk by the time the gate is reached.
	FrictionTrend *capture.FrictionTrend `json:"friction_trend,omitempty"`

	// IndexCoverage is the BOUNDED PREFIX instrument for this host's search-index
	// coverage of the BOOTSTRAPPED project: the state alone, declared ahead of
	// the directive so that "search answers nothing here, and in what way"
	// SURVIVES a host preview cut — the silent-instrument failure on a fresh
	// post-migration host (an `unbuilt` project) that D1 exists to kill.
	//
	// 🔴 IT CARRIES THE STATE ONLY, BY A MEASURED BYTE BUDGET, NOT BY CHOICE.
	// The advisory prefix runs to 1,861 B with every other advisory firing, 139 B
	// short of the 2,000 B host preview; the full report (reason, the n-of-m and
	// pending/backlog/failing counts, the run in progress, the other-project
	// tally) is ~1,300 B and does not fit there without shrinking an existing
	// instrument or raising the ceiling, both forbidden. So the full report rides
	// in IndexCoverageDetail beside kg_snapshot (behind the cut), and the one
	// thing a truncating host must still see — the state, plus the stale/absent
	// alert below — lives here. It is ADVISORY: suppressed when a stop-class field
	// fires. Computed over a NO-EMBEDDER engine, per the project's own config.
	IndexCoverage *indexCoverageBrief `json:"index_coverage,omitempty"`

	// IndexCoverageAlert is the Scope 7 advisory alert: SILENT (empty) WHEN
	// HEALTHY, and set only for the BOOTSTRAPPED project and only when it is
	// `stale` or `absent` — the two states that mean search is broken or has
	// nothing, not merely unbuilt-yet. legacy/unbuilt/notes/partial are expected
	// after an install or migration and raise nothing. It is advisory, never
	// stop-class, so it does not suppress the other advisories; its line is also
	// appended to the alert slice, which leads the directive, so it survives a
	// cut from either side. It is kept SHORT (indexCoverageAlertMax) so the
	// prefix stays under the ceiling even at the longest project slug.
	IndexCoverageAlert string `json:"index_coverage_alert,omitempty"`

	// ── ADVISORY INSTRUMENTS END.

	// The directive carries the alerts in prose for a reader that skims the
	// structured fields, so it rides with them, ahead of the bulk.
	//
	// 🔴 IT MUST STAY LAST IN THIS BLOCK. It is the only variable-length
	// instrument here, so it is the only one that should absorb a host cut —
	// everything above it is bounded, and a cut that lands in a bounded field
	// destroys a whole instrument instead of a sentence tail.
	//
	// `command_invocation` used to follow it and was DELETED: a constant string,
	// identical on every call for every project forever, restating the vpc-/vps-
	// dispatch rule that mcp.ServerInstructions already delivers at initialize
	// (before any tool call) and internal/agentfile writes into the project
	// context file. Three copies of one sentence, and the per-call copy was the
	// one a preview ate — measured on a live restart, where it was lost whole
	// while the two that survive cost the payload nothing. Do not re-add it here;
	// if the rule needs to change, it changes in mcp.ServerInstructions.
	PostBootstrapInstructions string `json:"post_bootstrap_instructions,omitempty"`

	// ── THE INDEX. Everything below is a list of ROWS, never a document body:
	// each row names what it is and carries the handle that fetches it. This is
	// PRD §1.9 — session start returns an index plus what is relevant to what
	// comes next, and bulk is retrieved, never pushed.
	//
	// 🔴 NO DOCUMENT BODY IS INLINED HERE, UNCONDITIONALLY. `workflow` and
	// `resume` used to lead this block as whole files — 37,060 B of a 68,977 B
	// live payload — and are now reachable only through WorkflowURI / ResumeURI,
	// with ResumeSha256 to compare-and-set what the URI serves. `restart.md`
	// fetches both on every restart; it is not a recovery path any more, it is
	// THE path. That is safe now and was not before first-principles Phase 1,
	// which moved the rules those documents carried into check producers and tool
	// guards: a rule an agent never fetches is a rule it breaks, so lazy delivery
	// had to wait for enforcement to stop living in prose.
	//
	// HeadOfQueue carries no omitempty deliberately: it is the first key of this
	// block on the wire, so a reader (and the wire-order tests) can find the
	// boundary between the instruments and the index without depending on which
	// optional lists a given project happens to populate.
	HeadOfQueue    []headOfQueueRow `json:"head_of_queue"`
	RecentSessions []sessionSummary `json:"recent_sessions,omitempty"`
	KGSnapshot     *storage.KGStats `json:"kg_snapshot,omitempty"`

	// KGUnreadable carries why the knowledge graph could not be read, when it
	// could not. It is the discriminator that kg_snapshot alone cannot provide:
	// an absent snapshot used to mean "no graph" and "graph unreadable" at once.
	KGUnreadable string `json:"kg_unreadable,omitempty"`

	// KGStatus and KGReason say WHY the knowledge graph lacks facts when this
	// host excludes the transcript tier (tier_excluded), the index is
	// unbuilt/absent/stale/legacy, or coverage could not be read
	// (coverage_unavailable). They are the discriminator kg_snapshot's bare
	// zeros cannot give. Decided ABOVE the stop-class early return, so every
	// payload carrying the snapshot carries them. kg_unreadable stays the
	// separate signal for a graph that could not be read.
	KGStatus search.KGStatus `json:"kg_status,omitempty"`
	KGReason string          `json:"kg_reason,omitempty"`

	// IndexCoverageDetail is the FULL coverage report for the bootstrapped
	// project — state, reason, the n-of-m session counts, the
	// pending/backlog/failing split, the run in progress, and a count of the
	// OTHER projects in each non-current state (index-coverage-instrument,
	// Scope 6). It rides HERE, beside kg_snapshot, so a reader of the authored KG
	// counts sees the coverage reason and counts in the same place and a zero
	// really means zero (Scope 8). It is the bulk companion to the bounded
	// IndexCoverage (state only) in the prefix above: the detail is too large for
	// the prefix (see that field), so it lives behind the cut while the state and
	// the alert survive it. Both come from the one derivation.
	IndexCoverageDetail *indexCoverageReport `json:"index_coverage_detail,omitempty"`
	AvailableCommands   []commandSummary     `json:"available_commands,omitempty"`
	AvailableSkills     []skillSummary       `json:"available_skills,omitempty"`

	// 🔴 THE TERMINAL SENTINEL. LAST FIELD, NO omitempty, ALWAYS true — all three
	// properties are the mechanism, and each one is load-bearing.
	//
	// LAST, because its job is to be the thing a truncation removes. Reordering
	// the instruments above makes a cut payload RECOVERABLE on a host that
	// announces the cut; it does nothing on a host that truncates SILENTLY, and
	// Claude Code truncates silently. `complete` present ⇒ every byte arrived.
	// `complete` absent ⇒ the transport cut the payload, whatever the host said.
	// Any field moved below this one re-opens the hole.
	//
	// NO omitempty, because ABSENCE IS THE SIGNAL. `bool` with omitempty vanishes
	// when false, which would make "not delivered whole" and "delivered whole"
	// produce the same bytes — the exact absent-vs-cut ambiguity that made a
	// missing `budget` uninterpretable from inside the truncated channel.
	//
	// ALWAYS true, because it asserts nothing about the CONTENT. It is not "the
	// payload is complete" in the sense of un-shed — the shed ladder reports
	// that, honestly, in Budget. It is "this JSON document is the whole document
	// vp emitted". A false value would be unreachable anyway: the only writer is
	// the successful return path, and every failure path returns an error, not a
	// half-populated result.
	//
	// It costs ~18 bytes and is host-independent, which is why it beats asking an
	// agent in prose to remember that it might have been truncated (ADR-006: the
	// agent DERIVES its delivery state instead of being told to recall a rule).
	Complete bool `json:"complete"`
}

// VaultStaleness reports the network-free fetch AGE of the vault view at
// bootstrap — how long since the last `git fetch` on this host. It never carries
// a "commits behind" count: a behind-count requires a fetch and is deliberately
// out of scope. LastFetched is a pointer (nil + omitempty) so an unknown fetch
// time is omitted rather than serialized as a zero timestamp.
type VaultStaleness struct {
	LastFetched *time.Time `json:"last_fetched,omitempty"`
	AgeHours    float64    `json:"age_hours"`
	Warn        bool       `json:"warn"`
	Message     string     `json:"message,omitempty"`
}

// vaultStaleThreshold is how old the last fetch may be before bootstrap warns.
const vaultStaleThreshold = 24 * time.Hour

// computeVaultStaleness derives the staleness verdict from a network-free fetch
// age. It warns when the vault was last fetched more than vaultStaleThreshold
// ago, or when the fetch age is unknown (never fetched / no tracking ref on this
// host). Kept separate from AssembleBootstrap so the threshold logic is unit
// testable without a git repo.
func computeVaultStaleness(age time.Duration, fetchedAt time.Time, known bool) VaultStaleness {
	if !known {
		return VaultStaleness{
			Warn:    true,
			Message: "vault fetch age unknown — never fetched on this host?",
		}
	}
	vs := VaultStaleness{
		AgeHours: age.Hours(),
	}
	lf := fetchedAt
	vs.LastFetched = &lf
	if age > vaultStaleThreshold {
		vs.Warn = true
		vs.Message = fmt.Sprintf("vault last fetched %.1f days ago — run a pull to refresh context", age.Hours()/24)
	}
	return vs
}

// skillSummary reuses the commandSummary shape; alias semantics differ
// (vps-<name> vs vpc-<name>) but the fields are identical.
type skillSummary = commandSummary

// sessionSummary is one row of the session INDEX: enough to decide whether a
// session is worth reading, plus the handle that reads it.
//
// It carries no Summary. The bodies were the second-largest field in the live
// payload — 17,200 B of 68,977 B, five whole narratives — and every one of them
// is one vp_read_resource away behind URI. rankSessions still reads the summary
// to score relevance; that is server-side parsing (PRD §1.9), and the text it
// scored stays where it lives.
type sessionSummary struct {
	Date      string `json:"date"`
	Iteration int    `json:"iteration"`
	Title     string `json:"title,omitempty"`
	Tag       string `json:"tag,omitempty"`
	URI       string `json:"uri,omitempty"`
}

type bootstrapParams struct {
	Project string `json:"project"`
	Wing    string `json:"wing,omitempty"`
	Room    string `json:"room,omitempty"`
	// ProjectRepoPath opts the call into the project_repo_freshness instrument
	// — see BootstrapResult.ProjectRepoFreshness. There is no cwd default: the
	// bit this instrument needs is exactly the one bootstrapParams cannot
	// derive on any transport (a per-client stdio process's own cwd IS the
	// caller's, but the server has no general way to confirm that without
	// being told), so an omitted value simply skips the instrument rather
	// than guessing.
	ProjectRepoPath string `json:"project_repo_path,omitempty"`
}

// bootstrapSchemaStdio is the stdio MCP schema: project is optional because the
// handler may high-confidence-default from cwd. MUST stay separate from the
// HTTP/explicit schema — sharing one literal made the machine-readable contract
// say optional while HTTP runtime required it (honest-instruments defect).
var bootstrapSchemaStdio = json.RawMessage(`{
	"type": "object",
	"properties": {
		"project": {
			"type": "string",
			"description": "Project slug. Prefer always passing it. Optional on stdio MCP when the process cwd has a high-confidence signal (.vibe-palace.toml [project].name or git origin remote) AND Projects/<slug>/ exists in the bound vault; never derived from directory basename. Whenever detection is ambiguous — pass explicitly or call vp_list_projects."
		},
		"wing": {
			"type": "string",
			"description": "Wing slug for palace-scoped command discovery."
		},
		"room": {
			"type": "string",
			"description": "Room slug for palace-scoped command discovery (requires wing)."
		},
		"project_repo_path": {
			"type": "string",
			"description": "Absolute path to the PROJECT's git checkout (not the vault) — opts into the project_repo_freshness instrument, which reports whether this checkout is behind its upstream remote. Pass your own session's working directory. Omit to skip the check entirely; it is never inferred from cwd."
		}
	}
}`)

// bootstrapSchemaExplicit is the HTTP serve schema: project is required in the
// machine-readable contract, matching the handler. Used only by
// BootstrapContextToolExplicit / WithRequireExplicitProject.
var bootstrapSchemaExplicit = json.RawMessage(`{
	"type": "object",
	"properties": {
		"project": {
			"type": "string",
			"description": "Project slug. Required on this transport (multiplexed HTTP serve does not default project from the server process cwd). Call vp_list_projects if unknown."
		},
		"wing": {
			"type": "string",
			"description": "Wing slug for palace-scoped command discovery."
		},
		"room": {
			"type": "string",
			"description": "Room slug for palace-scoped command discovery (requires wing)."
		},
		"project_repo_path": {
			"type": "string",
			"description": "Absolute path to the PROJECT's git checkout (not the vault) — opts into the project_repo_freshness instrument, which reports whether this checkout is behind its upstream remote. On this transport the server process cwd is not per-client, so pass this explicitly; there is no cwd fallback. Omit to skip the check entirely."
		}
	},
	"required": ["project"]
}`)

// BootstrapContextTool returns the MCP tool definition for vp_bootstrap_context.
//
// There is ONE reduction path and this description states it exactly. The old
// `slim` param advertised a second one; it is gone (see AssembleBootstrap).
//
// Cwd-based project defaulting is enabled (stdio MCP). Use
// BootstrapContextToolExplicit when the transport multiplexes clients over one
// process cwd (HTTP serve) and must keep project required.
func BootstrapContextTool(resolver *vpctx.Resolver, vault *storage.Vault, engine *search.Engine) mcp.Tool {
	return bootstrapContextTool(resolver, vault, engine, true)
}

// BootstrapContextToolExplicit is vp_bootstrap_context with no cwd defaulting —
// project must be supplied on every call. Used by `vp mcp serve` (HTTP).
// Its schema retains required:["project"] so schema-driven clients cannot omit
// it and only learn the requirement from a runtime error string.
func BootstrapContextToolExplicit(resolver *vpctx.Resolver, vault *storage.Vault, engine *search.Engine) mcp.Tool {
	return bootstrapContextTool(resolver, vault, engine, false)
}

func bootstrapContextTool(resolver *vpctx.Resolver, vault *storage.Vault, engine *search.Engine, allowCwdDefault bool) mcp.Tool {
	schema := bootstrapSchemaStdio
	if !allowCwdDefault {
		schema = bootstrapSchemaExplicit
	}
	return mcp.Tool{
		Name:        "vp_bootstrap_context",
		Description: "Single-call context restoration, delivered as an INDEX: head of queue + session index + inbox count + KG snapshot + available commands + available skills + post-bootstrap capability-announcement directive. NO DOCUMENT BODY IS INLINED — `resume` and `workflow` are NOT in this payload and never arrive by waiting; FETCH them with vp_read_resource via `resume_uri` and `workflow_uri` on every restart, and `resume_sha256` covers the FULL RAW resume so a caller can compare-and-set against disk. `head_of_queue` is what comes NEXT, derived from the task graph (unblocked, in-progress first, then priority, then dependency order), each row carrying the URI of its task body; `active_task_count` is the whole open backlog, so a count larger than the rows means more work exists — call vp_list_tasks for it. `inbox_count` is the true total of memory capture-inbox entries pending triage (never capped); the payload surfaces only this COUNT — fetch the entry names and bodies on demand with vp_memory_list / vp_memory_read. `recent_sessions` are index rows, not narratives: read one via its `uri`. `ranking` states which ranker ordered those rows (structural or semantic), the head-of-queue slug it ranked against, how many candidates it chose from, and fallback_reason when semantic could not run without blocking. The payload LEADS with its instruments (health, vault staleness, friction, ranking, alerts) because those are what a host preview keeps, and it ENDS with `complete: true`: if you do not see that field, your HOST truncated the result.",
		Schema:      schema,
		Handler:     bootstrapHandler(resolver, vault, engine, allowCwdDefault),
	}
}

// AssembleBootstrap builds context restoration payload.
// Used by both the MCP tool handler and the CLI inject command.
// When wing/room are provided, palace-scoped commands are included in discovery.
//
// AssembleBootstrap is the entry point for callers that carry NO transport
// knowledge — `vp inject` and the integration harnesses. It delegates with the
// Herdr announcement gated OFF, which is the only honest default: HERDR_ENV
// describes whichever process happens to be running, and outside the
// per-client stdio MCP server that process is not the agent's pane. See
// assembleBootstrap for why the bit cannot be derived here.
func AssembleBootstrap(resolver *vpctx.Resolver, vault *storage.Vault, project string, wing, room string) BootstrapResult {
	// Inject/CLI path: no search engine → structural ranker with fallback_reason.
	// MCP RegisterAll wires the engine through BootstrapContextTool instead.
	// projectRepoPath is "" here: the CLI harnesses this serves have no single
	// caller cwd to assume is the project's own, so the instrument is skipped
	// rather than guessed — see assembleBootstrap's projectRepoPath param.
	return assembleBootstrap(resolver, vault, project, wing, room, "", nil, false)
}

// assembleBootstrap is AssembleBootstrap plus the one fact this payload cannot
// derive for itself: whether it is being assembled by the per-client stdio MCP
// server (stdioMCP true) or by the multiplexed HTTP one `vp mcp serve` stands
// up (false).
//
// 🔴 THE BIT IS PASSED IN BECAUSE NOTHING IN HERE CAN OBSERVE IT. Both
// transports run the same binary, the same registry and the same handler; the
// only place the difference is already recorded is registerOptions'
// requireExplicitProject, threaded down as bootstrapHandler's allowCwdDefault
// — the same flag, for the same reason: on stdio the process is spawned per
// client so its environment IS the caller's, while on serve the process
// environment belongs to whoever started the server, days ago, possibly on
// another machine. Sniffing os.Args or stdin's file type would be guessing at a
// fact the caller already knows for certain, so the caller states it.
// indexCoverageReport is the bootstrap payload's index-coverage instrument. It
// embeds the bootstrapped project's search.Coverage (state, reason, n/m,
// pending/backlog/failing and the run in progress) and adds Others: a count of
// the OTHER projects in each non-current state (index-coverage-instrument,
// Scope 6).
type indexCoverageReport struct {
	search.Coverage
	Others map[string]int `json:"others,omitempty"`
}

// indexCoverageBrief is the bounded prefix instrument: the bootstrapped
// project's coverage STATE alone. It is all the prefix byte budget allows (see
// BootstrapResult.IndexCoverage); the rest of the report is IndexCoverageDetail.
type indexCoverageBrief struct {
	State search.CoverageState `json:"state"`
}

// indexCoverageAlertMax caps the Scope 7 alert line so the bounded prefix stays
// under the host-preview ceiling even for the longest project slug: the advisory
// prefix has only ~139 B of headroom and the state brief takes part of it.
const indexCoverageAlertMax = 96

// coverageForProject derives one project's coverage over a no-embedder engine
// (search.NewCoverageEngine) built from THAT PROJECT'S OWN config, so a project
// whose embedder config differs from the bootstrapped one is not mis-derived as
// stale by a fingerprint comparison against the wrong config (SF1). It loads no
// model and opens no archive.
func coverageForProject(vault *storage.Vault, project string) (search.Coverage, error) {
	cfg, err := vault.LoadConfig(project)
	if err != nil {
		return search.Coverage{}, err
	}
	eng := search.NewCoverageEngine(vault, cfg)
	defer eng.Close()
	return eng.CoverageState(project)
}

// completeIndexCoverage adds to an already-derived project coverage the run in
// progress (read ONCE for the whole vault, Scope 5/10) and a tally of the OTHER
// projects' states, each over a NO-EMBEDDER engine built from its OWN config
// (SF1). Graceful per project: one that cannot be read is skipped, not fatal.
func completeIndexCoverage(vault *storage.Vault, project string, cov search.Coverage) *indexCoverageReport {
	if cfg, err := vault.LoadConfig(project); err == nil {
		eng := search.NewCoverageEngine(vault, cfg)
		if run, err := eng.RunInProgress(); err == nil {
			cov.Run = run
		}
		eng.Close()
	}

	rep := &indexCoverageReport{Coverage: cov}

	if others, err := vault.ListAllProjects(); err == nil {
		counts := map[string]int{}
		for _, p := range others {
			if p.Slug == project {
				continue
			}
			oc, err := coverageForProject(vault, p.Slug)
			if err != nil {
				continue
			}
			// 🔴 authored is excluded alongside current: it is a healthy,
			// chosen state, and a host that excludes transcripts everywhere
			// would otherwise report others: {authored: 29} at every session
			// start for ever.
			if oc.State != search.CoverageCurrent && oc.State != search.CoverageAuthored {
				counts[string(oc.State)]++
			}
		}
		if len(counts) > 0 {
			rep.Others = counts
		}
	}
	return rep
}

// indexCoverageAlert returns the Scope 7 advisory alert line for the
// bootstrapped project's coverage, or "" when none fires. It fires ONLY on
// `stale` or `absent`: the two states that mean search is broken or has nothing.
// legacy/unbuilt/notes/partial/authored are expected after an install or
// migration, or deliberately chosen (authored), so none of them fires. The
// line is TERSE and capped (indexCoverageAlertMax) so it fits the bounded prefix
// even at the longest slug; the full reason rides in IndexCoverageDetail and in
// `vp index status`.
func indexCoverageAlert(cov search.Coverage) string {
	// The project is named by the payload's top-level `project`, so the alert
	// omits the slug and stays short regardless of how long the slug is.
	var msg string
	switch cov.State {
	case search.CoverageStale:
		msg = "⚠ index coverage STALE on this host — run `vp index rebuild`"
	case search.CoverageAbsent:
		msg = "ℹ index coverage: project is empty, nothing to index"
	default:
		return ""
	}
	return truncateRunes(msg, indexCoverageAlertMax)
}

// truncateRunes caps s to at most max runes, appending "…" when it cuts, so the
// cap is on the rune count a reader sees, not a byte slice that could split a
// multibyte rune.
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}

func assembleBootstrap(resolver *vpctx.Resolver, vault *storage.Vault, project string, wing, room string, projectRepoPath string, engine *search.Engine, stdioMCP bool) BootstrapResult {

	// The Herdr line is built ONCE, here, into a local that is threaded into
	// BOTH renderPostBootstrapInstructions calls below.
	//
	// 🔴 IT IS A LOCAL, NOT AN APPEND TO result.PostBootstrapInstructions. That
	// field is composed twice — the provisional compose before the shed ladder
	// and the FINAL compose after it, which REBUILDS the directive from scratch
	// — so anything appended to the field itself is erased by the rebuild. That
	// is not hypothetical: it is exactly how the friction / staleness / health
	// alerts were lost before they were moved into their own slice (see the
	// ALERTS ARE COLLECTED SEPARATELY note below). A value the rebuild consumes
	// as an INPUT cannot lose that fight.
	//
	// It is deliberately NOT an alert either. Nothing is wrong and nobody must
	// act — see the AuditStaleness field comment: a capability announcement
	// belongs in the capability directive, and spending an alert on one trains
	// the reader to skim the alerts that do matter.
	herdrLine := herdrAnnouncement(stdioMCP)

	// Complete is set HERE, at assembly, not just before the return, so no path
	// through this function can reach a successful result without it.
	result := BootstrapResult{
		Project:     project,
		ResumeURI:   mcp.ResumeURI(project),
		WorkflowURI: mcp.WorkflowURI(project),
		Complete:    true,
	}

	// The resume DIGEST, without the resume. ResolveDigest reads the file to hash
	// it and hands back both; only the hash is kept, because the body's route is
	// ResumeURI and the hash is what lets a caller that pages it back
	// compare-and-set against disk. It is empty when no project-tier resume.md
	// exists (vault/embedded fallback) — the writer reads that as "assert absent".
	if _, _, sha, err := resolver.ResolveDigest("resume", project); err == nil {
		result.ResumeSha256 = sha
	}

	// The open backlog COUNT — graceful on error.
	//
	// Iceboxed tasks are dropped: bootstrap carries what the project INTENDS to
	// do, not everything it KNOWS. An agent that opens a session to a list where
	// the critical work sits beside a dozen deliberately-unscheduled
	// found-in-passing items has to re-derive the difference every time.
	// storage.DropIcebox is the ONE definition of that filter, shared with
	// vp tasks and vp_list_tasks.
	if tasks, err := vault.ListTasks(project, false); err == nil {
		result.ActiveTaskCount = len(storage.DropIcebox(tasks))
	}

	// Head of queue — what comes NEXT, derived from the task graph rather than
	// asked for or guessed from recency (PRD §1.9). It is also the query the
	// session index is ranked against, so it is built before the sessions.
	result.HeadOfQueue = deriveHeadOfQueue(vault, project, headOfQueueN)
	terms := headOfQueueTerms(result.HeadOfQueue)
	ranking := RankingReport{Ranker: rankerStructural}
	if len(result.HeadOfQueue) > 0 {
		ranking.RankedAgainst = result.HeadOfQueue[0].Slug
	}

	// The session INDEX, ranked against the head of queue — graceful on error.
	if sessions, skipped, err := vault.ListSessions(project, "", "", 0); err == nil {
		// Compute the friction trend from the FULL history BEFORE the index trim
		// — computing after it would leave the 30d/90d windows meaningless.
		// GetFrictionWindows always returns one window per request, so guard on
		// real data (any window covering at least one session) rather than
		// len(Windows): a zero-session project attaches nothing, while a
		// frictionless-but-active project (RecentAvg 0, direction "stable")
		// legitimately attaches. The omitempty pointer means nil = not attached.
		if trend := capture.ComputeFrictionTrend(sessions, time.Now(), vault.CalendarLocation()); frictionTrendHasData(trend) {
			result.FrictionTrend = &trend
		}
		rows, report := rankSessionIndex(project, sessions, terms, headOfQueueN, engine, skipped)
		result.RecentSessions = rows
		ranking.Ranker = report.Ranker
		ranking.Candidates = report.Candidates
		ranking.Returned = report.Returned
		ranking.FallbackReason = report.FallbackReason
		ranking.SkippedNotes = report.SkippedNotes
	}

	// The ranking report is attached UNCONDITIONALLY, including when the session
	// listing failed and it has zero of zero to report. Attaching it only on the
	// success path would make "the ranker found nothing" and "the ranker never
	// ran" the same bytes — the absent-versus-empty ambiguity that made a missing
	// `budget` uninterpretable from inside a truncated channel (286).
	result.Ranking = &ranking

	// KG snapshot — Phase 7 may not exist yet, graceful.
	//
	// 🔴 GRACEFUL ABOUT ABSENCE, NEVER SILENT ABOUT UNREADABILITY. This `err ==
	// nil` was written for one reason — a project with no knowledge graph must
	// not fail bootstrap — and it silently covered a second: a knowledge graph
	// that could not be READ produced the identical payload, no snapshot and no
	// word about why. That is the same defect as the session index returning
	// zero rows, in a different field, and it is the half that actually reaches
	// a user.
	//
	// The two cases are now distinguishable from inside the payload:
	// kg_unreadable carries the error, and a project that simply has no graph
	// still carries nothing at all.
	//
	// Every error is reported, with no not-exist exemption, because MEASURED:
	// KGStats returns a NIL error and a zero-valued stats block for a project
	// with no knowledge graph — ListEntities maps a missing file to (nil, nil,
	// nil) and a missing triples dir globs to no matches. So absence never
	// reaches this branch at all, and an fs.ErrNotExist guard here would be a
	// plausible-looking line that can never run.
	if stats, err := kgread.KGStats(vault, project); err == nil {
		result.KGSnapshot = &stats
	} else {
		result.KGUnreadable = err.Error()
	}

	// KG honesty — decided HERE, once, ABOVE the stop-class early return below,
	// so every return that carries the snapshot carries the explanation too.
	//
	// 🔴 THE COVERAGE ERROR IS KEPT, NOT SWALLOWED. An empty graph whose
	// coverage cannot be read says `coverage_unavailable` with the error; it
	// never degrades to "no kg_status", which would be the bare zero again. The
	// one derivation is reused below the gate for index_coverage, so the stop
	// class path pays for exactly one CoverageState and no tally. A graph that
	// could not be READ keeps its own signal (kg_unreadable) and gets no status.
	var projCov search.Coverage
	var projCovErr error
	if project != "" {
		projCov, projCovErr = coverageForProject(vault, project)
		if result.KGSnapshot != nil {
			covArg := &projCov
			if projCovErr != nil {
				covArg = nil
			}
			kgEmpty := result.KGSnapshot.EntityCount == 0 && result.KGSnapshot.TripleCount == 0
			result.KGStatus, result.KGReason = search.KGHonesty(covArg, projCovErr, kgEmpty)
		}
	}

	// Inbox COUNT — the true total of capture-inbox entries, never capped.
	// ListMemories with a limit <= 0 returns every match, so len is the full
	// count; bodies and names are fetched on demand via vp_memory_list /
	// vp_memory_read. Graceful: a missing dir or read error must never hard-fail
	// bootstrap, and leaves the count at its zero value.
	if mems, err := vault.ListMemories(project, 0); err == nil {
		result.InboxCount = len(mems)
	}

	// Available commands for discovery (palace-scoped when wing/room provided).
	if cmds, err := resolver.ListResourcesScoped("command", project, wing, room); err == nil {
		for _, cmd := range cmds {
			cs := commandSummary{Name: cmd.Name, Alias: commandAlias(cmd.Name), Source: cmd.Source}
			if content, _, err := resolver.ResolveScoped(fmt.Sprintf("command:%s", cmd.Name), project, wing, room); err == nil {
				cs.Brief = extractBrief(content, 60)
			}
			result.AvailableCommands = append(result.AvailableCommands, cs)
		}
	}

	// Available skills for discovery (palace-scoped when wing/room provided).
	if skills, err := resolver.ListResourcesScoped("skill", project, wing, room); err == nil {
		for _, sk := range skills {
			ss := skillSummary{Name: sk.Name, Alias: commands.SkillAlias(sk.Name), Source: sk.Source}
			if content, _, err := resolver.ResolveScoped(fmt.Sprintf("skill:%s", sk.Name), project, wing, room); err == nil {
				ss.Brief = extractBrief(content, 60)
			}
			result.AvailableSkills = append(result.AvailableSkills, ss)
		}
	}

	// ALERTS ARE COLLECTED SEPARATELY FROM THE DIRECTIVE, and that separation is a
	// bug fix, not bookkeeping.
	//
	// The friction, staleness and health warnings used to be appended straight onto
	// PostBootstrapInstructions — and the token-budget shed ladder RE-RENDERED that
	// field with a blind assignment when it shed the command list, which silently
	// DISCARDED every warning appended before it. So the payload dropped its alerts
	// exactly when it was too big, i.e. on a busy project, which is precisely when
	// they matter. The alerts are the highest-value thing in this payload and they
	// were the first thing thrown away.
	//
	// Keeping them in their own slice and composing ONCE, at the single exit in
	// finishBootstrap, makes that unrepresentable: there is no re-render left to
	// drop them.
	//
	// A PROVISIONAL COMPOSE USED TO SIT HERE and was DELETED. It assigned the
	// directive from the command list before the alerts existed, so the ladder
	// would have something to shed against; the ladder is gone (ADR-009), both
	// returns below now overwrite the field through finishBootstrap, and what was
	// left was a dead store that made this function look like it composed the
	// directive twice. A second composition is exactly the shape the paragraph
	// above is about — do not re-add one.
	var alerts []string

	// Surface mismatch — the vault is ahead of this binary, and it LEADS.
	//
	// Order within the alert slice is delivery order (composeDirective joins in
	// append order, and the alerts themselves lead the directive), so the first
	// append is the last thing a host cut can reach. This one goes first because
	// it is the only alert here that says the session cannot do its work at all:
	// every mutating tool will be refused, and the remedy is a new binary. A
	// stale audit or a slow fetch is advice; this is a stop.
	//
	// 🔴 SILENT WHEN COMPATIBLE, and only IncompatibleError fires it.
	// CheckCompatible also reports ErrNoVault (a normal pre-`vp init` state) and
	// *VaultUnreachableError (a different condition with a different remedy —
	// vault_path, not `make install`). Neither is a surface mismatch, and
	// spending this alert on them is how a reader is trained to skim all of
	// them.
	//
	// It is cheap enough for the hottest path in the system: four globs plus a
	// stamp read per match, less than the audit-staleness check already here.
	// A departed project FIRST: a stale checkout is the session most likely to
	// be in trouble, and the one whose payload is otherwise nearly empty.
	if dp, msg := departedAlert(vault, project); dp != nil {
		result.Departed = dp
		alerts = append(alerts, msg)
	}

	if err := surface.CheckCompatible(vault.Root); err != nil {
		var ie *surface.IncompatibleError
		if errors.As(err, &ie) {
			sm := SurfaceMismatch{
				BinarySurface: ie.BinarySurface,
				VaultSurface:  ie.VaultSurface,
				StampDir:      ie.StampDir,
				Remediation:   ie.Remediation(),
			}
			sm.Message = surfaceMismatchMessage(ie)
			result.SurfaceMismatch = &sm
			alerts = append(alerts, sm.Message)
		}
	}

	// Uncommitted vault dirt — SECOND, and second for the same reason the
	// surface mismatch is first. Append order is delivery order and the alerts
	// lead the directive, so a host cut reaches the LAST append first. These two
	// are the alerts that report a stop rather than advice: the one above says
	// no mutating tool will run, this one says nothing the session produces can
	// be saved. A stale audit, a slow fetch and a friction trend are all things
	// a session can proceed past; these are not.
	//
	// 🔴 SILENT WHEN CLEAN, gated on genuine dirt and NOT on tidy's Reported
	// catch-all — Reported includes deliberately-pending user memory, which is
	// present on a perfectly healthy vault. See VaultDirt for why that
	// distinction is the whole difference between an alert and noise.
	//
	// It is the most expensive check on this path and the only one that shells
	// out: one `git status --porcelain -z -uall` over the whole vault, measured
	// at ~56-62 ms warm on the operator's 64,893-file vault against a handshake
	// optimized to ~0.012 s. That cost was priced and accepted with the option
	// (task `task-writes-leave-the-vault-dirty-with-no-sweeper`, Operator
	// decision 2026-09-06). It is bounded by vaultDirtScanBudget and degrades to
	// silence rather than to a slow handshake.
	// The git state takes the dirt ALERT's place while it fires: mid-merge the
	// tree is dirty, and advice to tidy or commit it would be wrong. During a
	// young merge it is held back too, because the dirt MAY be that merge's.
	// The structured vault_dirt field stays.
	gitState, gitAlert, mergeRunning := computeVaultGitState(vault.Root)
	if gitState != "" {
		result.VaultGitState = gitState
		alerts = append(alerts, gitAlert)
	}
	vd, orphans := computeVaultDirt(vault.Root)
	if vd != nil {
		result.VaultDirt = vd
		if gitState == "" && !mergeRunning {
			alerts = append(alerts, vd.Message)
		}
	}
	// Orphaned transcript archives: a repair notice from the same scan, one line,
	// silent when there are none, and never a stop (it does not set VaultDirt, so
	// it does not trip the advisory gate below).
	if len(orphans) > 0 {
		alerts = append(alerts, vaultOrphanMessage(len(orphans)))
	}

	// ── THE ADVISORY GATE ────────────────────────────────────────────────────
	//
	// 🔴 STOP-CLASS AND ADVISORY INSTRUMENTS DO NOT COEXIST IN THE BOUNDED
	// PREFIX. Everything above this line is stop-class; everything below it is
	// advisory, and when a stop is firing the advisories are not attached and
	// their alert lines are not appended.
	//
	// This is a BYTE BUDGET, enforced because the region has one. Measured on
	// the worst case with every field populated, the bounded prefix ran to
	// 2,731 B against a 2,000 B host preview — 731 B over — and the overflow did
	// not land on the advisories. It landed on `post_bootstrap_instructions`,
	// which started 731 B PAST the cut, so the payload that carried every alert
	// in prose delivered none of them. The two stop-class structs survived only
	// by the luck of being declared early.
	//
	// Shrinking the stop-class instruments was measured and rejected: the whole
	// budget left for SurfaceMismatch was 134 B, and its minimum possible form —
	// three facts, no Message, no Remediation — costs 161 B. It does not fit
	// even after being gutted of the remedy that is the only reason it exists.
	// Removing it instead put the cut mid-diagnosis with no structured field
	// behind it and no remedy anywhere in the surviving payload, which is the
	// pre-012c2ae failure restored. (Chair ruling 2026-09-06, option (d), on
	// `the-instrument-ceiling-fixture-is-a-hand-maintained-list`.)
	//
	// 🔴 THE JUSTIFICATION IS ACTIONABILITY, NOT ARITHMETIC. A stop-class alert
	// says the session cannot do its work: SurfaceMismatch means every mutating
	// tool is refused and the remedy is a new binary; VaultDirt means nothing the
	// session produces can be saved. Against either of those, a friction trend
	// and a stale audit are not merely lower priority — they are not actionable
	// at all until the stop clears. The AuditStaleness field comment already
	// wrote the escape hatch this uses: an alert that cannot be silent in the
	// healthy case "needs a priority order or a cap on the set first".
	//
	// NOTHING IS LOST WITHOUT A NAMED READER. Each suppressed instrument has a
	// tool that serves it in full — vp_health, vp_trends, vp_vault_sync,
	// `vp audit vault` — and the stop-class alert the reader DOES get is the one
	// thing they must act on first. The next handshake, after the stop clears,
	// carries the advisories again.
	//
	// 🔴 FIVE ALERTS ARE SUPPRESSED HERE, NOT FOUR. The four advisory STRUCTS have
	// JSON tags and are therefore visible to the derived instrument guard in
	// bootstrap_instrument_ceiling_test.go. callerFrictionMessage is not: it is
	// DIRECTIVE-ONLY, appended below with no field of its own, so no declaration
	// exists for that guard to key off. It is named here and in the ADVISORY
	// INSTRUMENTS BEGIN block because a reader auditing this gate from either end
	// would otherwise count four and miss it.
	//
	// 🔴 IT MUST NOT BE CLOSED BY RELOCATING ADVISORY CONTENT ONTO THE DIRECTIVE.
	// The directive is the field a cut EATS, so anything moved there in the name
	// of saving it is deleted from the surviving prefix rather than saved. The
	// suppressed alerts are suppressed, not rehoused.
	//
	// Ranking and the handle fields (project, the URIs, the digest,
	// active_task_count) are NOT advisory and stay on every payload: they are how
	// a reader reaches the bulk at all.
	//
	// The stop-class fields are still computed above, unconditionally — they can
	// fire together, and a reader stranded on a dirty vault needs them all. The
	// advisories below are SKIPPED, not computed-then-dropped, which also takes
	// vplog.Summarize, VaultFetchAge and the audit staleness glob off the
	// handshake on exactly the sessions that are already in trouble.
	if result.Departed != nil || result.SurfaceMismatch != nil || result.VaultGitState != "" || result.VaultDirt != nil {
		// FrictionTrend is the one advisory computed earlier, as a byproduct of
		// the session listing this payload already needed. Clearing it here is
		// what keeps the gate ONE decision in ONE place: the alternative is a
		// second copy of this condition up at the compute site, which is the
		// duplicated-predicate defect this file has unwound before.
		result.FrictionTrend = nil

		return finishBootstrap(result, alerts, herdrLine)
	}

	// Surface the proactive friction nudge in the directive itself. The directive
	// is excluded from the token-shed truncation below, so appending the trend's
	// actionable Message here guarantees the agent sees (and acts on) it even when
	// the friction_trend field would otherwise be missed in a large payload.
	if result.FrictionTrend != nil && result.FrictionTrend.Warn && result.FrictionTrend.Message != "" {
		alerts = append(alerts, result.FrictionTrend.Message)
	}

	// Vault-staleness warning — NETWORK-FREE. VaultFetchAge reads only local git
	// plumbing + os.Stat (no fetch, no ls-remote, no GetRemoteStatus), so it is
	// safe on the session-start critical path and on offline hosts. Best-effort:
	// a stale/unknown fetch age never fails the bootstrap. When it warns, mirror
	// the friction pattern above and surface a human-visible line in the directive
	// in addition to the structured vault_staleness field.
	age, fetchedAt, known := storage.VaultFetchAge(vault.Root)
	vs := computeVaultStaleness(age, fetchedAt, known)
	result.VaultStaleness = &vs
	if vs.Warn && vs.Message != "" {
		alerts = append(alerts, vs.Message)
	}

	// Index coverage — ADVISORY, so it is computed HERE (below the gate), skipped
	// on a stop-class payload like every advisory. The bounded report rides in the
	// prefix (result.IndexCoverage, Scope 6) so "search answers nothing here, and
	// why" survives a host preview cut; a copy of the state rides beside
	// kg_snapshot in the bulk (result.IndexCoverageState, Scope 8). The alert fires
	// only on stale/absent and is appended to the directive's alert slice so it
	// leads the directive and survives a cut. Nothing here loads a model; each
	// project is read over its own config (SF1).
	if project != "" {
		var cov *indexCoverageReport
		if projCovErr == nil {
			cov = completeIndexCoverage(vault, project, projCov)
		}
		if cov != nil {
			// The bounded prefix instrument: the state alone (survives a cut).
			result.IndexCoverage = &indexCoverageBrief{State: cov.State}
			// The full report beside kg_snapshot (behind the cut).
			result.IndexCoverageDetail = cov
			// The Scope 7 alert: prefix field AND a directive-leading line.
			if msg := indexCoverageAlert(cov.Coverage); msg != "" {
				result.IndexCoverageAlert = msg
				alerts = append(alerts, msg)
			}
		}
	}

	// Health — PUSHED, not pulled, and SILENT WHEN HEALTHY.
	//
	// vp_health existed for a long time and NOTHING EVER CALLED IT: not a template,
	// not a command, not a skill. It was itself a member of the very class it was
	// built to detect — capability built, nothing invokes it. Riding in the payload
	// every session already loads fixes that structurally, instead of asking agents
	// to remember a rule. ("Who calls vp_health?" was the wrong question: every
	// pull-based answer is a rule in prose, and `vp check` is the standing proof
	// that prose reaches nobody.)
	//
	// Summarize reads a BOUNDED TAIL (vplog.TailBytes), never the whole log: this is
	// the hottest path in the system — 190 spent a session taking the handshake from
	// ~0.4 s to 0.012 s — and the log is capped at 8 MiB. It also never errors: a
	// health probe that fails is itself a health signal, so it degrades to status
	// "unknown" rather than failing the bootstrap.
	h := vplog.Summarize(vaultLogPath(vault), healthWindowHours, healthDisplayLimit)
	if !h.Healthy() {
		// 🔴 THE ALERT CARRIES THE VERDICT; vp_health CARRIES THE RECORDS.
		// RecentWarns is dropped from the bootstrap copy — and ONLY from this
		// copy, on a local value, so vp_health and the CLI still serve the full
		// tail from the same vplog.Summarize.
		//
		// It was the single largest instrument in the payload: 609 B of the
		// 2,214 B header on a live restart, 28% of everything ahead of the bulk,
		// spent on five log records whose only differing content was a timestamp
		// and a fault label — the message string repeated verbatim five times.
		// Its tally already rides in WarnCounts, and healthMessage below prints
		// that tally AND names vp_health as the reader. So the records were the
		// one part of this field nothing else could reach, in the one region of
		// the payload that must survive a host preview.
		//
		// That inversion is the point: a bounded ALERT belongs in the instrument
		// block, an unbounded RECORD belongs behind the reader the alert names.
		// Carrying the reader's payload in the alert's slot is what pushed the
		// block past a host preview and cost it the fields declared after it.
		// Re-adding a record list here re-opens that.
		h.RecentWarns = nil
		result.Health = &h
		alerts = append(alerts, healthMessage(h))
	}
	// Caller friction is a SEPARATE, non-amber signal: guards that correctly
	// rejected bad input. It is surfaced distinctly from health.status and only
	// when the count is non-zero — silent in the healthy case, per the standing
	// operator rule and the payload's ~110-token headroom.
	if msg := callerFrictionMessage(h); msg != "" {
		alerts = append(alerts, msg)
	}

	// Audit staleness — PUSHED, not pulled, and SILENT WHEN FRESH.
	//
	// The operator arrived at this independently of the vp_health work ("it's easy
	// to forget to run QA-like tools such as vault-audit… perhaps on startup, if an
	// audit has not been run for 50 or so iterations, it suggests one be performed"),
	// which is the strongest evidence it is right. "Agents and humans forget to call
	// the QA tool" is EXACTLY the vp_health problem, and the answer is already proved:
	// do not write a rule in prose asking someone to remember — have the SERVER
	// notice and say so. `vp check` is this project's standing proof that prose
	// reaches nobody.
	//
	// It is essentially FREE (see vaultaudit.CheckStaleness): churn is a glob of
	// session-note filenames with zero file reads, and the only read is a bounded
	// 512-byte head of the newest report's frontmatter. The AUDIT may be slow; the
	// STALENESS CHECK may not — this is the hottest path in the system.
	//
	// 🔴 THIS ALERT COULD ONLY BE ADDED ONCE THE PAYLOAD COULD ACTUALLY DELIVER THE
	// ONES ALREADY ON IT (bootstrap-payload-exceeds-its-own-token-budget, landed at
	// 209). Adding an alert to a vehicle returning 2.4x over budget would not have
	// been a feature; it would have been one more thing nobody reads, reporting
	// success while being silently truncated away. That is the bar for the next one
	// too — the constraint is delivery and silence-when-healthy, not a headcount.
	//
	// This comment used to open "THIS IS THE FOURTH ALERT ON THIS PAYLOAD" while
	// sitting at the FIFTH append site. See AuditStaleness's field comment: record
	// the grep, never the count.
	if as := vaultaudit.CheckStaleness(vault, time.Now()); as.Warn {
		result.AuditStaleness = &as
		alerts = append(alerts, as.Message)
	}

	// Project-repo freshness — OPT-IN via project_repo_path, and best-effort:
	// any error (bad path, not a git repo) leaves the field nil rather than
	// failing bootstrap, mirroring the "these are diagnostics, not a gate"
	// rule restart.md's own hygiene checks already follow.
	//
	// NIL WHEN UP TO DATE OR AHEAD — both are fine states, nothing to look at.
	// Present (but silent, no alert) when UNVERIFIED: a repo bootstrap cannot
	// check against anything is worth seeing structurally without being loud
	// about it, since it fires on every offline host and every remoteless
	// checkout. Loud (alert appended) only for BEHIND or DIVERGED — the two
	// states a real fetch actually confirmed, matching the vault-staleness and
	// audit-staleness alerts already on this path.
	if projectRepoPath != "" {
		if rf, err := storage.CheckRepoFreshness(projectRepoPath, "", "", true, projectRepoFreshnessSubjectLimit); err == nil {
			if rf.Status != storage.RepoUpToDate && rf.Status != storage.RepoAhead {
				result.ProjectRepoFreshness = &rf
			}
			if msg := projectRepoFreshnessMessage(rf); msg != "" {
				alerts = append(alerts, msg)
			}
		}
	}

	return finishBootstrap(result, alerts, herdrLine)
}

// projectRepoFreshnessSubjectLimit caps newest_upstream_subjects per remote on
// the bootstrap instrument — smaller than vp_repo_freshness's own default
// (repoFreshnessDefaultSubjectLimit) because this copy rides the bounded
// instrument prefix a host preview must fit, not a tool result a caller asked
// for by name.
const projectRepoFreshnessSubjectLimit = 2

// projectRepoFreshnessMessage renders the alert line for a BEHIND or DIVERGED
// project-repo freshness verdict, or "" for every other status (including
// unverified, which is visible in the structured field but deliberately
// silent — see the call site).
//
// It selects the remote whose OWN per-remote verdict matches rf.Status —
// never merely the first remote with Behind>0 — because in a no-upstream,
// multi-remote check the worst-of winner need not be first in Remotes: a
// merely-behind remote earlier in the slice must not steal the alert from a
// later, genuinely DIVERGED sibling and undersell it as "N commits behind".
// It names the offending remote and, for behind, the newest subject a plan
// branch cut from this checkout would miss; the full remote list already
// rides in project_repo_freshness.remotes ahead of the directive, so this
// prose does not repeat it.
func projectRepoFreshnessMessage(rf storage.RepoFreshness) string {
	if rf.Status != storage.RepoBehind && rf.Status != storage.RepoDiverged {
		return ""
	}
	for _, r := range rf.Remotes {
		wantDiverged := rf.Status == storage.RepoDiverged
		if r.Diverged != wantDiverged {
			continue
		}
		if !r.BehindKnown || r.Behind == 0 {
			continue
		}
		newest := ""
		if len(r.NewestUpstreamSubjects) > 0 {
			newest = fmt.Sprintf(" Newest: %q.", r.NewestUpstreamSubjects[0])
		}
		if r.Diverged {
			return fmt.Sprintf(
				"⚠ project repo branch %q has DIVERGED from %s: %d commit(s) unpushed locally and %d commit(s) "+
					"behind upstream — see project_repo_freshness.remotes before trusting this checkout.%s",
				rf.Branch, r.Remote, r.Ahead, r.Behind, newest)
		}
		return fmt.Sprintf(
			"⚠ project repo branch %q is %d commit(s) behind %s/%s — cutting a plan branch from this checkout "+
				"risks building on code another machine already replaced. See project_repo_freshness.remotes.%s",
			rf.Branch, r.Behind, r.Remote, rf.Branch, newest)
	}
	return ""
}

// finishBootstrap composes the directive and returns the payload. It is the ONE
// exit from assembleBootstrap, shared by the advisory-gate return above and the
// full path below it.
//
// 🔴 IT IS A FUNCTION SO THERE IS ONLY ONE OF IT. The advisory gate introduced a
// second return, and an inlined copy of this composition on that path would be a
// second place for the directive to be built — which is precisely how the blind
// re-assignment described below got away with dropping every alert. One exit,
// one composition, no copy to disagree.
//
// RE-COMPOSE, DO NOT RE-ASSIGN: this used to be a blind assignment inside the
// shed loop, which threw away the friction / staleness / health alerts appended
// by the caller — dropping the payload's most important content precisely when
// the payload was too big to fit, which is when a project is busiest. Rendering
// from the POST-ladder command list also means the examples can no longer point
// at aliases that were just shed.
func finishBootstrap(result BootstrapResult, alerts []string, herdrLine string) BootstrapResult {
	baseDirective := renderPostBootstrapInstructions(result.AvailableCommands, result.AvailableSkills, herdrLine)
	result.PostBootstrapInstructions = composeDirective(baseDirective, alerts)
	return result
}

// composeDirective joins any alerts (friction, vault staleness, health) with the
// capability directive. They are never folded into the directive string itself —
// see the truncation path, which re-renders the directive and would otherwise
// erase them.
//
// 🔴 ALERTS COME FIRST, AND THIS ORDER IS A DELIVERY CONTRACT, NOT A READING
// PREFERENCE. post_bootstrap_instructions is the LAST field before the bulk and
// the only variable-length instrument in the payload, which makes it the field a
// host preview is designed to cut into. Whatever sits at its tail is what the
// cut destroys.
//
// It used to read `directive + " " + alerts`, on the reasoning that alerts last
// are "the final thing the model reads". That is true only of a payload that
// arrives whole. Measured on a live /vpc-restart 2026-08-16: a 2 KB host preview
// ended inside this field at `…(guards working, not fa` — the entire capability
// announcement survived intact and the caller-friction alert died mid-word. The
// payload spent its surviving bytes telling the agent which commands exist and
// lost the one sentence saying something was wrong.
//
// So the order is inverted: alerts, then the announcement. A cut now lands on
// the capability announcement, which is the correct casualty — it is not an
// alert, nothing is wrong, nobody must act on it, and every host already gets
// the same dispatch rule from mcp.ServerInstructions at initialize. The alerts
// are the reason this field is in the surviving region at all.
//
// This also means an alert must never be appended to the base directive by its
// renderer: doing so puts it back on the far side of the cut.
func composeDirective(directive string, alerts []string) string {
	if len(alerts) == 0 {
		return directive
	}
	joined := strings.Join(alerts, " ")
	if directive == "" {
		return joined
	}
	return joined + " " + directive
}

// renderPostBootstrapInstructions returns a short directive telling the model
// to announce the available commands and skills after the bootstrap summary.
// Includes up to two live examples drawn from cmds (or a degraded fallback
// when nothing was enumerated) so the directive stays accurate without
// per-project hand-editing.
//
// herdrLine is appended verbatim: it is FINISHED TEXT, already built and
// already gated by herdrAnnouncement, so this function knows nothing about
// Herdr and carries no third state to get wrong. Empty means SILENT, and the
// returned string is then byte-for-byte what it was before the announcement
// existed — which TestPostBootstrapDirectiveUnchangedOutsideHerdr pins.
//
// The skills parameter is still deliberately unused (issue 177 — the directive
// names skills generically and draws examples only from commands); this is not
// the change that fixes it.
func renderPostBootstrapInstructions(cmds []commandSummary, _ []skillSummary, herdrLine string) string {
	const base = "After presenting this bootstrap summary, tell the user in one or two lines which commands and skills are now available and how to invoke them (`vpc-<name>`, `vps-<name>`)."
	examples := make([]string, 0, 2)
	for i := 0; i < len(cmds) && len(examples) < 2; i++ {
		if cmds[i].Alias != "" {
			examples = append(examples, "`"+cmds[i].Alias+"`")
		}
	}
	if len(examples) == 0 {
		return base + " If no examples survived truncation, call `" + agentfile.CommandToolName + "` or `" + agentfile.SkillToolName + "` with no arguments to list them." + herdrLine
	}
	return base + " Examples from this project: " + joinExamples(examples) + "." + herdrLine
}

// herdrAnnouncement returns the finished one-sentence Herdr capability line, or
// "" when there is nothing to announce.
//
// 🔴 IT RETURNS THE SENTENCE, NOT THE PANE. Threading the pane id out to the
// renderer would make one string carry two facts — announce-or-stay-silent, and
// which pane — and the empty string is already spoken for by the silent case.
// That forces a sentinel for "in a pane, but Herdr exported no HERDR_PANE_ID",
// and a magic value in a plain string parameter is a trap: passing
// os.Getenv("HERDR_PANE_ID") straight in reads perfectly and silently suppresses
// the announcement for exactly that case. Returning finished text keeps the only
// distinction the parameter carries — empty or not — the one a string can state
// honestly, and leaves renderPostBootstrapInstructions knowing nothing about
// Herdr at all.
//
// The line rides the capability directive rather than the alerts slice on
// purpose: this is "a capability is available here", not "something needs
// looking at". The directive is also excluded from the token-shed ladder, so
// every byte here is guaranteed-delivered weight — which is why it is one
// sentence and not a paragraph.
//
// 🔴 HERDR_ENV IS ONLY EVIDENCE ON THE STDIO MCP PATH, which is what stdioMCP
// gates. A stdio server is spawned per client by the agent's own host, so its
// environment IS the agent's environment and HERDR_ENV=1 really does mean the
// agent lives in that pane. `vp mcp serve` inherits the environment of whoever
// started it — a shell that may itself have sat in a Herdr pane hours earlier,
// on another host entirely — so the same variable there describes a pane no
// connecting agent can see, and telling that agent to drive it would point it
// at somebody else's terminal. Note this is the same reasoning that makes serve
// refuse to default `project` from the process cwd (resolveBootstrapProject):
// on a multiplexed transport, process-scoped facts are not client-scoped facts.
//
// The gate is HERDR_ENV alone. HERDR_PANE_ID is context, never the gate — a
// missing id downgrades the sentence, it does not suppress it, exactly as the
// vpc-herdr command body specifies. An id is never invented: a fabricated one is
// indistinguishable from a measured one and would be refused by herdr (ADR-006).
func herdrAnnouncement(stdioMCP bool) string {
	if !stdioMCP || os.Getenv("HERDR_ENV") != "1" {
		return ""
	}
	if id := strings.TrimSpace(os.Getenv("HERDR_PANE_ID")); id != "" {
		return " This session is running inside Herdr pane " + id + ": `vpc-herdr` loads Herdr pane and agent control on demand."
	}
	return " This session is running inside a Herdr pane: `vpc-herdr` loads Herdr pane and agent control on demand."
}

// frictionTrendHasData reports whether a computed trend covers at least one
// session in any of its windows. Used to decide whether to attach the trend to
// the bootstrap result: a zero-session project produces all-empty windows and
// must not attach a misleading empty trend.
func frictionTrendHasData(t capture.FrictionTrend) bool {
	for _, w := range t.Windows {
		if w.SessionCount > 0 {
			return true
		}
	}
	return false
}

func joinExamples(xs []string) string {
	switch len(xs) {
	case 0:
		return ""
	case 1:
		return xs[0]
	default:
		return xs[0] + ", " + xs[1]
	}
}

func bootstrapHandler(resolver *vpctx.Resolver, vault *storage.Vault, engine *search.Engine, allowCwdDefault bool) mcp.HandlerFunc {
	return func(ctx context.Context, params json.RawMessage) (any, error) {
		resolver := resolverFromCtx(ctx, resolver)
		vault := vaultFromCtx(ctx, vault)
		engine := engineFromCtx(ctx, engine)
		var p bootstrapParams
		// Malformed params are the caller's JSON, not our state.
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, apperr.Caller(err)
		}
		projectSlug, err := resolveBootstrapProject(p.Project, vault, allowCwdDefault)
		if err != nil {
			return nil, err
		}
		// Validate the project up front: the result advertises resume_uri /
		// workflow_uri built from it, and those URIs are later re-validated by
		// ResolveURI / vp_read_resource. Reject a non-slug project here so we
		// never hand out an URI the read path will refuse.
		if err := slug.Validate(projectSlug); err != nil {
			return nil, apperr.Caller(fmt.Errorf("invalid project %q: %w", projectSlug, err))
		}
		// allowCwdDefault is the transport bit, not just a defaulting knob: it is
		// true exactly on stdio and false exactly on `vp mcp serve`, and both
		// process-scoped facts this handler reads — the cwd and the Herdr
		// environment — are only client-scoped on the first of those. Passing it
		// through as stdioMCP names the bit for what it is at the seam that
		// needs it; see herdrAnnouncement.
		result := assembleBootstrap(resolver, vault, projectSlug, p.Wing, p.Room, p.ProjectRepoPath, engine, allowCwdDefault)

		// Phase 4a / D4: bootstrap no longer writes project (or HOME) shims.
		// Host surfaces refresh only via `vp mcp install` / user install paths.
		return result, nil
	}
}

// resolveBootstrapProject returns an explicit project slug, or — when
// allowCwdDefault is set and the argument is empty — a high-confidence
// cwd-derived slug that already has Projects/<slug>/ in the bound vault.
// Basename fallback is never used. HTTP serve passes allowCwdDefault=false so
// multiplexed clients cannot inherit the server process cwd.
func resolveBootstrapProject(explicit string, vault *storage.Vault, allowCwdDefault bool) (string, error) {
	if s := strings.TrimSpace(explicit); s != "" {
		return s, nil
	}
	if !allowCwdDefault {
		return "", apperr.Caller(fmt.Errorf("project is required: this transport does not default project from cwd (multiplexed HTTP serve) — pass project explicitly or call vp_list_projects"))
	}
	cwd, err := os.Getwd()
	if err != nil {
		// DELIBERATELY NOT apperr.Caller, unlike its three siblings: os.Getwd
		// fails when the server process's own working directory has been removed
		// or become unreadable. That is an I/O fault in vp's environment, not a
		// caller supplying bad input, and amber is the correct health signal for
		// it — classifying it caller would hide a genuinely broken process
		// behind the friction counter.
		return "", fmt.Errorf("project is required: cannot resolve cwd for defaulting (%v) — pass project explicitly or call vp_list_projects", err)
	}
	detected, err := project.DetectProjectHighConfidence(cwd)
	if err != nil {
		return "", apperr.Caller(fmt.Errorf("project is required: %w", err))
	}
	if vault != nil {
		if d, gone := project.Departed(vault.Root, detected); gone {
			return "", apperr.Caller(fmt.Errorf("project is required: detected %q from cwd, but %s — pass project explicitly or call vp_list_projects", detected, d.Redirect()))
		}
	}
	if !vaultProjectDirExists(vault, detected) {
		return "", apperr.Caller(fmt.Errorf("project is required: detected %q from cwd but Projects/%s/ is absent from the vault — pass project explicitly, run vp init, or call vp_list_projects", detected, detected))
	}
	return detected, nil
}

// vaultProjectDirExists reports whether Projects/<slug>/ is a directory in the
// bound vault. Used as the second gate on cwd-defaulted bootstrap so a
// high-confidence detect that names a phantom slug fails loud instead of
// returning a successful empty-ish payload (AssembleBootstrap is graceful on
// missing project trees).
func vaultProjectDirExists(vault *storage.Vault, projectSlug string) bool {
	if vault == nil {
		return false
	}
	dir, err := vault.ProjectDir(projectSlug)
	if err != nil {
		return false
	}
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}
