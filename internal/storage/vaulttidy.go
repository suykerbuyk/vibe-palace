// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/departedpath"
	"github.com/suykerbuyk/vibe-palace/internal/gitproc"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// TidyResult reports the outcome of a TidyVault sweep.
//
// Reported vs ReportedUserContent semantics: Reported is the FULL catch-all of
// everything tidy declined to sweep (it needs human eyes; never staged) and is
// preserved exactly as before so existing consumers are unaffected.
// ReportedUserContent is an ADDITIVE classified SUBSET of Reported holding the
// paths that are user-persistent memory (Projects/<slug>/memory/...). These are
// deliberately un-swept user data (committed later by wrap/SessionEnd, not by
// tidy) — expected pending content, NOT genuinely-unexpected dirt. Every path in
// ReportedUserContent is also present in Reported; nothing here is ever Swept.
type TidyResult struct {
	Swept               []string         // vault-relative paths staged+committed
	Reported            []string         // dirt that needs human eyes; never staged (full catch-all)
	ReportedUserContent []string         // subset of Reported that is user memory (Projects/<slug>/memory/...); expected, not dirt
	Deferred            []string         // transcript .jsonl.zst whose sibling .manifest.json is not yet on disk and is younger than TranscriptPairGrace; left untracked, not committed, not blocking
	Orphaned            []string         // the same shape OLDER than TranscriptPairGrace: a capture that died between the two writes. Never swept, never committed, never blocking — but reported loudly (OrphanedNotice), because it will not complete by itself
	LeftDeparted        []string         // "<path>: left untouched: departed project <p>" — artifacts under a departed project's trees, never committed, never blocking the rest
	Committed           bool             // true if a commit was created
	CommitSHA           string           // short SHA of the tidy commit (empty if no-op)
	RemoteResults       map[string]error // per-remote push result (nil = success)
	PushDowngraded      bool             // push requested but no remotes → local commit only
	Stranded            bool             // commit created + push attempted but reached NO remote (local-only strand)
}

// SweepRule classifies a vault-relative path as a sweepable capture artifact.
//
// Matching strategy (decision M1 = option B, no new dependency): the real vault
// layout requires deep (`**`) matching — drawers nest as
// palace/<p>/drawers/<p>/<room>/drawers.jsonl and triples nest arbitrarily under
// a source-derived subpath. Go's stdlib filepath.Match has no `**`, and
// doublestar is not a dependency, so each rule carries an explicit
// segment-matcher func over parts = strings.Split(vaultRelPath, "/"). Pattern is
// documentation only (the human-readable shape Match implements) and is kept for
// the test table and audit trail.
type SweepRule struct {
	Category string
	Pattern  string                    // documentation only; e.g. "palace/*/drawers/**/*.jsonl"
	Match    func(parts []string) bool // parts = strings.Split(vaultRelPath, "/")
}

// surfaceCategory is the Category of the status-gated .surface rule. classifyDirty
// applies the H2 status gate (sweep " M", report "??") only to this rule.
const surfaceCategory = "Surface stamps (tracked, modified)"

// manifestSigSuffix ends a transcript manifest's detached signature.
const manifestSigSuffix = ".manifest.json.sig"

// suffix reports whether the final path segment ends with s.
func suffix(parts []string, s string) bool { return strings.HasSuffix(parts[len(parts)-1], s) }

// sweepRules is the single source of truth for what tidy commits. Order matters
// only in that classifyDirty uses the first match; the rules are mutually
// exclusive in practice.
var sweepRules = []SweepRule{
	// Project-scoped capture output.
	{Category: "Session summaries", Pattern: "Projects/*/sessions/*.md",
		Match: func(p []string) bool {
			return len(p) == 4 && p[0] == "Projects" && p[2] == "sessions" && suffix(p, ".md")
		}},
	//
	// A manifest's detached signature (<name>.manifest.json.sig) travels with its
	// manifest. See "Manifest signature" on classifyDirty for the sibling guard
	// and the accepted manifest-then-signature window.
	{Category: "Transcript archives", Pattern: "Projects/*/transcripts/*.{manifest.json,manifest.json.sig,jsonl.zst}",
		Match: func(p []string) bool {
			return len(p) == 4 && p[0] == "Projects" && p[2] == "transcripts" &&
				(suffix(p, ".manifest.json") || suffix(p, manifestSigSuffix) || suffix(p, ".jsonl.zst"))
		}},

	// Palace knowledge/capture store. On a vault WITHOUT the migration marker
	// all three are machine-generated and swept. On a migrated vault the
	// drawers are derived per-host data (gitignored, never swept) and a KG
	// record is swept only when it is authored; see classifyDirty.
	{Category: kgEntitiesCategory, Pattern: "palace/*/kg/entities.jsonl",
		Match: func(p []string) bool {
			return len(p) == 4 && p[0] == "palace" && p[2] == "kg" && p[3] == "entities.jsonl"
		}},
	// H1 FIX: triples nest arbitrarily deep under a source-derived subpath — MUST
	// match deep. A single-level palace/*/kg/triples/*.json would match ZERO real
	// triples. Triple paths legitimately contain .claude/ segments (L2) — never
	// add a .claude exclusion here.
	{Category: kgTriplesCategory, Pattern: "palace/*/kg/triples/**/*.json",
		Match: func(p []string) bool {
			return len(p) >= 5 && p[0] == "palace" && p[2] == "kg" && p[3] == "triples" && suffix(p, ".json")
		}},
	{Category: drawersCategory, Pattern: "palace/*/drawers/**/*.jsonl",
		Match: func(p []string) bool {
			return len(p) >= 4 && p[0] == "palace" && p[2] == "drawers" && suffix(p, ".jsonl")
		}},

	// Vault-global audit output. Reports are machine-generated and dated; the
	// baseline is the audit's watermark. Both are FLAT under Audits/ — a nested
	// path is an unknown shape and gets human eyes (default-deny), which is why
	// these match on an exact length rather than a prefix.
	{Category: "Audit reports", Pattern: "Audits/*.md",
		Match: func(p []string) bool {
			return len(p) == 2 && p[0] == "Audits" && suffix(p, ".md")
		}},
	{Category: "Audit baseline", Pattern: "Audits/baseline.json",
		Match: func(p []string) bool {
			return len(p) == 2 && p[0] == "Audits" && p[1] == "baseline.json"
		}},

	// Surface provenance stamps — STATUS-GATED, not path-only (see H2). Match is
	// path-only here; the " M" (sweep) vs "??" (report) gate is applied by
	// classifyDirty.
	{Category: surfaceCategory, Pattern: "{Projects/*,palace/*,Templates,Audits}/.surface",
		Match: func(p []string) bool {
			if p[len(p)-1] != ".surface" {
				return false
			}
			switch {
			case len(p) == 3 && p[0] == "Projects": // Projects/<p>/.surface
				return true
			case len(p) == 3 && p[0] == "palace": // palace/<p>/.surface
				return true
			case len(p) == 2 && p[0] == "Templates": // Templates/.surface
				return true
			case len(p) == 2 && p[0] == "Audits": // Audits/.surface
				return true
			}
			return false
		}},
}

// PorcelainEntry is one record from `git status --porcelain -z`.
type PorcelainEntry struct {
	Status string // the 2-char XY code (e.g. " M", "M ", "MM", "??", "A ", "D ", "R ")
	Path   string // vault-relative path (the NEW path for renames/copies)
}

// parsePorcelainZ parses NUL-delimited `git status --porcelain -z` output into
// entries.
//
// Each ordinary record is `XY<space>PATH` terminated by NUL. A rename/copy
// record (R or C in the XY code) is followed by a SECOND NUL-separated field
// holding the OLD path; that extra field MUST be consumed or every subsequent
// record misaligns (review M2). The new (current) path is reported; rename/copy
// entries are routed to Reported by classifyDirty.
func parsePorcelainZ(out string) []PorcelainEntry {
	var entries []PorcelainEntry
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if f == "" {
			continue // trailing NUL / empty field
		}
		if len(f) < 3 {
			continue // malformed; nothing parseable
		}
		status := f[:2]
		path := f[3:] // skip the single space at index 2
		entries = append(entries, PorcelainEntry{Status: status, Path: path})

		// Rename/copy consumes the following field (the old path). Detect R/C in
		// either column and skip the extra field to keep records aligned.
		if strings.ContainsAny(status, "RC") {
			i++
		}
	}
	return entries
}

// classifyDirty routes each porcelain entry into swept (committable capture
// artifacts), reported (everything else; needs human eyes), or deferred (an
// in-flight transcript half; left for the next sweep). It is the data-driven
// heart of tidy: each path is matched against the first applicable sweepRule.
//
// Status gating (H2): for the .surface rule only, routing depends on the status
// code, not the path alone. Porcelain -z encodes status as two columns XY where
// X is the index (staged) state and Y is the worktree state:
//   - "??" → untracked. Untracked .surface is REPORTED, never swept. The
//     writers that create a project on purpose commit their own stamp — `vp
//     init`/vp_init and `vp config sync` through CommitProjectScaffold, task
//     writes through commitTaskWrite, the memory harvest — so an untracked
//     Projects/<p>/.surface reaching tidy was left by a writer that does NOT
//     commit: vp_memory_write or vp_vault_write/move into a slug that was
//     never initialised (a Phantom dir), or hook capture into a fresh slug.
//     That is the case that needs human eyes, and sweeping it would commit a
//     stray. (Task untracked-project-stamps-from-writers-that-never-commit
//     owns the hook-capture half.)
//   - any tracked modification (" M" worktree-modified — the hook stamp churn —
//     plus "M " staged and "MM" both-modified) → SWEPT. The gate is simply
//     "untracked ('??') reports; everything else sweeps".
//
// Transcript pair split: transcripts are written by a background hook as a PAIR
// — Projects/<slug>/transcripts/<name>.jsonl.zst (atomic temp+rename, written
// first) THEN <name>.manifest.json (written second, NOT atomic). A sweep that
// runs between the two writes would commit the .jsonl.zst without its manifest.
// So when a .jsonl.zst matches the transcript rule but its sibling manifest is
// not yet on disk (os.IsNotExist), the zst is DEFERRED — left untracked for the
// next sweep once the pair is complete. The manifest is ALWAYS swept as before:
// its zst was written first so it exists, and this also covers the steady state
// where the zst is already committed and only the manifest is now dirty. The
// probe stats the sibling on disk (NOT the dirty entry set) — gating on the
// dirty set would defer the follow-up manifest forever.
//
// Manifest signature: <name>.manifest.json.sig is swept WITH its manifest, so a
// new signature never becomes Reported dirt (which would make SyncFlow refuse).
// A worktree-present .sig (status "??", " M", "A ", "MM", ...) is swept only when
// its sibling .manifest.json exists on disk; an on-disk orphan .sig stays
// REPORTED (Create moves orphan signatures aside, so a live one needs human
// eyes). A DELETION status (carrying a "D" and no "U": " D", "D ", "MD", "AD", "DD")
// is swept by the rule with NO stat. An unmerged status ("DU", "UD") is a merge
// conflict, not a plain deletion, and still runs the sibling guard below. The no-stat rule exists because the
// pair-deletion of a tracked manifest and its .sig leaves both files off disk, and a sibling check there would Report a
// deletion the rule must sweep. <manifest>.<tag>.sig.bak and .bak are covered by
// the canonical "*.bak" gitignore and never reach porcelain.
//
// Accepted window (task signing-policy-for-capture-paths-and-signed-project-
// rename, Stage 1, operator-scoped 2026-11-21): the manifest is written first,
// then the old .sig is removed, then the new one is produced. A sweep landing
// between the manifest write and the new .sig can commit a manifest whose
// signature is absent or stale; the next sweep commits the .sig and heals
// history. A defer-guard for this was deliberately refused. Do not add one here.
//
// All other rules sweep regardless of status, including "??" for newly created
// sessions/transcripts/drawers/triples and "D " deletes (git add stages
// deletions). Rename/copy (R/C in either column) never matches a sweep rule's
// intent — capture artifacts are append-only and timestamped, so a rename
// signals human activity — and is routed to Reported.
//
// Migrated vaults (migrated == true; the vault carries the migration marker,
// ADR-014 decision 11):
//   - drawers are never swept: they are derived per-host data, gitignored, and
//     a dirty one means a re-tracked drawer, which is reported;
//   - a KG triple file is swept only when storage.ClassifyTriple calls it
//     authored. An extracted triple, or one tidy cannot read (deleted, or not
//     valid JSON), is reported, never an error;
//   - kg/entities.jsonl is swept only when every line it adds against HEAD is
//     one storage.ClassifyEntityLine calls authored; otherwise the whole file
//     is reported.
//
// The classifiers are the ones the KG readers and the kg-tracked-extracted
// audit use, so tidy and the audit cannot disagree about a record.
func classifyDirty(vaultPath string, entries []PorcelainEntry, migrated bool) (swept, reported, deferred []string) {
	for _, e := range entries {
		// .vp-locks/ holds transient advisory-lock sidecars — pure runtime state,
		// never content. Production vaults gitignore it so it never reaches
		// porcelain, but skip it defensively regardless: a lock file must never be
		// committed (not swept) nor block a push (not reported). This matters for
		// the repo-root commit lock, whose sidecar persists past release and would
		// otherwise be re-scanned as dirt by the post-merge sync gate.
		if strings.SplitN(e.Path, "/", 2)[0] == ".vp-locks" {
			continue
		}

		// Vault-root .vp-fs-probe-* files are the transient probes
		// check.CheckVaultFilesystem creates and deletes to test whether the
		// filesystem accepts ":" in a filename. Same class as .vp-locks above,
		// and skipped for the same reason plus one that bites sooner: a probe
		// is Reported dirt, and Reported dirt makes SyncFlow REFUSE TO SYNC.
		// The .gitignore pattern keeps it out of porcelain — but only on a
		// vault whose .gitignore has been reconciled since that pattern was
		// added, which is no existing vault until the operator deploys. Until
		// then this skip is the only thing standing between a crashed check
		// and a wedged sync.
		if !strings.Contains(e.Path, "/") && strings.HasPrefix(e.Path, ".vp-fs-probe-") {
			continue
		}

		// Rename/copy always needs human eyes regardless of path.
		if strings.ContainsAny(e.Status, "RC") {
			reported = append(reported, e.Path)
			continue
		}

		rule := matchRule(e.Path)
		if rule == nil {
			reported = append(reported, e.Path)
			continue
		}

		if rule.Category == surfaceCategory {
			// H2 status gate: untracked .surface is reported, tracked is swept,
			// except the palace stamp of a committed project (sweepableUntrackedPalaceStamp).
			if e.Status == "??" && !sweepableUntrackedPalaceStamp(vaultPath, e.Path) {
				reported = append(reported, e.Path)
			} else {
				swept = append(swept, e.Path)
			}
			continue
		}

		if migrated && !sweepableWhenMigrated(vaultPath, rule, e.Path) {
			reported = append(reported, e.Path)
			continue
		}

		// Manifest signature guard (A-1): only a worktree-present .sig needs its
		// manifest on disk; a plain deletion (a "D" and no "U") is swept with no stat.
		if strings.HasSuffix(e.Path, manifestSigSuffix) && !(strings.Contains(e.Status, "D") && !strings.Contains(e.Status, "U")) {
			manifest := strings.TrimSuffix(e.Path, ".sig")
			if _, err := os.Stat(filepath.Join(vaultPath, manifest)); os.IsNotExist(err) {
				reported = append(reported, e.Path)
				continue
			}
		}

		// Transcript pair-split guard: a lone .jsonl.zst whose sibling manifest is
		// not yet on disk is deferred, not swept.
		if base, ok := strings.CutSuffix(e.Path, ".jsonl.zst"); ok {
			sibling := base + ".manifest.json"
			if _, err := os.Stat(filepath.Join(vaultPath, sibling)); os.IsNotExist(err) {
				deferred = append(deferred, e.Path)
				continue
			}
		}

		swept = append(swept, e.Path)
	}
	return swept, reported, deferred
}

// sweepableUntrackedPalaceStamp is the one untracked .surface tidy sweeps: an
// untracked palace/<p>/.surface of a project the vault has committed. The first
// write into palace/<p>/ of an initialised project (a KG add, a drawer) stamps
// palace/<p>/ and nothing commits that stamp; reporting it would make every
// such vault refuse to sync on a file no human needs to look at. It sweeps only
// when ALL of these hold, and is reported otherwise:
//   - the path is palace/<p>/.surface;
//   - Projects/<p> is initialised (projectdir) AND Projects/<p>/.surface is
//     tracked: the project itself is committed, so this is not a stray;
//   - <p> has no departure record (the record wins);
//   - the stamp is a regular file (Lstat: no symlink) whose bytes are exactly
//     what surface.WriteStamp writes, "surface = N\n" with N >= 1.
//
// Task untracked-project-stamps-from-writers-that-never-commit, F1.
func sweepableUntrackedPalaceStamp(vaultPath, rel string) bool {
	parts := strings.Split(rel, "/")
	if len(parts) != 3 || parts[0] != "palace" || parts[2] != ".surface" {
		return false
	}
	p := parts[1]
	if state, err := ClassifyProjectDir(vaultPath, p); err != nil || !state.Initialised() {
		return false
	}
	if departedpath.RecordExists(vaultPath, p) {
		return false
	}
	abs := filepath.Join(vaultPath, "palace", p, ".surface")
	if fi, err := os.Lstat(abs); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	data, err := os.ReadFile(abs)
	if err != nil || !isWrittenStamp(data) {
		return false
	}
	tracked, err := GitPathIsTracked(vaultPath, "Projects/"+p+"/.surface")
	return err == nil && tracked
}

// isWrittenStamp reports whether data is exactly the bytes surface.WriteStamp
// writes: "surface = N\n", N a decimal integer >= 1 with no leading zero.
func isWrittenStamp(data []byte) bool {
	n, ok := strings.CutPrefix(string(data), "surface = ")
	if !ok {
		return false
	}
	n, ok = strings.CutSuffix(n, "\n")
	if !ok || n == "" || n[0] == '0' {
		return false
	}
	for _, c := range n {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Category names of the palace store rules, which a migrated vault gates.
const (
	kgEntitiesCategory = "Knowledge graph entities"
	kgTriplesCategory  = "Knowledge graph triples"
	drawersCategory    = "Drawers (capture artifacts)"
)

// sweepableWhenMigrated applies a migrated vault's rules to a path that
// matched rule. Paths outside the palace store rules are unaffected.
func sweepableWhenMigrated(vaultPath string, rule *SweepRule, rel string) bool {
	switch rule.Category {
	case drawersCategory:
		return false
	case kgTriplesCategory:
		return isAuthoredTripleFile(vaultPath, rel)
	case kgEntitiesCategory:
		return entitiesAddOnlyAuthoredLines(vaultPath, rel)
	}
	return true
}

// isAuthoredTripleFile reports whether the triple file at rel reads as an
// authored record. A file that is gone or does not decode is not.
func isAuthoredTripleFile(vaultPath, rel string) bool {
	data, err := os.ReadFile(filepath.Join(vaultPath, filepath.FromSlash(rel)))
	if err != nil {
		return false
	}
	var t Triple
	if err := json.Unmarshal(data, &t); err != nil {
		return false
	}
	return ClassifyTriple(t) == OriginAuthored
}

// entitiesAddOnlyAuthoredLines reports whether every line the entities file
// at rel adds against HEAD is an authored entity line. A file that is gone,
// HEAD that cannot be read, or an added line that does not decode, is not.
// Lines are compared as a multiset, so a re-ordered or repeated line is not
// mistaken for an addition.
func entitiesAddOnlyAuthoredLines(vaultPath, rel string) bool {
	data, err := os.ReadFile(filepath.Join(vaultPath, filepath.FromSlash(rel)))
	if err != nil {
		return false
	}
	base, err := headBlob(vaultPath, rel)
	if err != nil {
		return false
	}
	had := map[string]int{}
	for l := range strings.SplitSeq(string(base), "\n") {
		had[l]++
	}
	for l := range strings.SplitSeq(string(data), "\n") {
		if had[l] > 0 {
			had[l]--
			continue
		}
		if strings.TrimSpace(l) == "" {
			continue
		}
		var e Entity
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			return false
		}
		if ClassifyEntityLine(e) != OriginAuthored {
			return false
		}
	}
	return true
}

// isUserMemoryPath reports whether a vault-relative path is user-persistent
// memory under Projects/<slug>/memory/. These files are deliberately NOT covered
// by any sweepRule (memory is user data, committed by wrap/SessionEnd, never by
// tidy); this segment check mirrors the sweepRules matchers (parts =
// strings.Split(vaultRelPath, "/")) so tidy can label them as expected user
// content rather than lumping them into the generic "needs human eyes" dirt.
func isUserMemoryPath(parts []string) bool {
	return len(parts) >= 4 && parts[0] == "Projects" && parts[2] == "memory"
}

// classifyReportedUserContent returns the subset of reported paths that are
// user-persistent memory. The returned slice is a classified view ONLY — every
// element is still present in reported (decision: Reported stays the full catch-
// all; ReportedUserContent is additive).
func classifyReportedUserContent(reported []string) []string {
	var userContent []string
	for _, p := range reported {
		if isUserMemoryPath(strings.Split(p, "/")) {
			userContent = append(userContent, p)
		}
	}
	return userContent
}

// matchRule returns the first sweepRule whose Match accepts vaultRelPath, or nil.
func matchRule(vaultRelPath string) *SweepRule {
	parts := strings.Split(vaultRelPath, "/")
	for i := range sweepRules {
		if sweepRules[i].Match(parts) {
			return &sweepRules[i]
		}
	}
	return nil
}

// scanPorcelain runs the whole-vault status scan. -uall surfaces files inside
// untracked directories (not just the directory). Output is raw (NOT trimmed)
// because records are NUL-delimited. Mirrors gitCmd's prompt-suppressing env.
func scanPorcelain(vaultPath string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", vaultPath, "status", "--porcelain", "-z", "-uall")
	cmd.Env = SafeGitEnv("GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	out, err := gitproc.Output(cmd)
	if err != nil {
		return "", fmt.Errorf("git status: %w", err)
	}
	return string(out), nil
}

// scanPorcelainPaths is scanPorcelain scoped to paths: the same `-z -uall`
// status, asked only about the named paths, which git is told to read
// LITERALLY (a name with `*` or `[` matches only itself). Nothing outside the
// pathspec is ever seen, which is what keeps another writer's dirt out of a
// caller that commits only what it wrote.
func scanPorcelainPaths(vaultPath string, timeout time.Duration, paths []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	args := append([]string{"-C", vaultPath, "--literal-pathspecs", "status", "--porcelain", "-z", "-uall", "--"}, paths...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = SafeGitEnv("GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	out, err := gitproc.Output(cmd)
	if err != nil {
		return "", fmt.Errorf("git status: %w", err)
	}
	return string(out), nil
}

// TidyScan runs the scan→parse→classify half of tidy and returns a TidyResult
// with Swept/Reported populated and Committed=false. It NEVER commits and NEVER
// probes remotes — it is the read-only classification path shared with
// TidyVault (one classification code path) and backs `--dry-run`.
func TidyScan(vaultPath string) (*TidyResult, error) {
	return TidyScanWithTimeout(vaultPath, DefaultTidyScanTimeout)
}

// DefaultTidyScanTimeout is the budget TidyScan gives `git status`. It is
// generous because the callers that use it — `vp vault tidy`, vp_vault_tidy,
// SyncVault — are operator-initiated and would rather wait than mis-report a
// vault as clean.
//
// 🔴 A CALLER ON A LATENCY-CRITICAL PATH MUST NOT INHERIT IT. See
// TidyScanWithTimeout.
const DefaultTidyScanTimeout = 30 * time.Second

// TidyScanWithTimeout is TidyScan with a caller-chosen budget for the single
// `git status` it shells out to.
//
// It exists for the bootstrap dirt alert, which runs on the hottest path in the
// system (the session handshake, measured at ~0.012 s) and must be BEST-EFFORT:
// a scan that cannot finish inside its budget has to degrade to "no signal"
// rather than hold the handshake for the default half-minute. The classification
// is unchanged and shared — there is still exactly one classifier — so the
// bootstrap alert and SyncVault's refusal gate cannot come to different verdicts
// about the same worktree.
func TidyScanWithTimeout(vaultPath string, timeout time.Duration) (*TidyResult, error) {
	// The marker decides the palace store rules. A marker that cannot be read
	// fails the scan (and so every tidy and sync): tidy is a writer, and
	// reading the error as "unmigrated" would sweep extracted records into a
	// migrated vault.
	migrated, err := VaultMigrated(vaultPath)
	if err != nil {
		return nil, fmt.Errorf("tidy: %w", err)
	}
	raw, err := scanPorcelain(vaultPath, timeout)
	if err != nil {
		return nil, err
	}
	return tidyResultFromRaw(vaultPath, raw, migrated, os.Stat), nil
}

// TranscriptPairGrace is how long a lone .jsonl.zst may wait for its manifest
// before it stops being "mid-write" and becomes an orphan. The real gap between
// the two writes is milliseconds; the cost of choosing too short is a false
// orphan REPORT, never data loss, because nothing here commits or deletes it.
const TranscriptPairGrace = 10 * time.Minute

// tidyResultFromRaw is the one classification path over a raw `-z -uall`
// porcelain scan, shared by TidyScanWithTimeout and PushPlain so the push guard
// and the sweep cannot read the same tree two ways. stat is the seam
// splitOrphanedDeferred ages deferred archives through; production passes
// os.Stat.
func tidyResultFromRaw(vaultPath, raw string, migrated bool, stat func(string) (os.FileInfo, error)) *TidyResult {
	swept, reported, deferred := classifyDirty(vaultPath, parsePorcelainZ(raw), migrated)
	swept, leftDeparted := splitDepartedSweep(vaultPath, swept)
	deferred, orphaned := splitOrphanedDeferred(vaultPath, deferred, stat, time.Now())
	return &TidyResult{
		Swept:               swept,
		LeftDeparted:        leftDeparted,
		Reported:            reported,
		ReportedUserContent: classifyReportedUserContent(reported),
		Deferred:            deferred,
		Orphaned:            orphaned,
	}
}

// splitOrphanedDeferred moves out of the deferred set every archive whose mtime
// is at least TranscriptPairGrace old. It is a post-step on classifyDirty's
// output, the same shape as splitDepartedSweep, so classifyDirty is untouched.
// Uncertainty never escalates: a stat failure, or an mtime in the future, leaves
// the path deferred.
func splitOrphanedDeferred(vaultPath string, deferred []string, stat func(string) (os.FileInfo, error), now time.Time) (young, orphaned []string) {
	for _, rel := range deferred {
		info, err := stat(filepath.Join(vaultPath, filepath.FromSlash(rel)))
		if err == nil && now.Sub(info.ModTime()) >= TranscriptPairGrace {
			orphaned = append(orphaned, rel)
			continue
		}
		young = append(young, rel)
	}
	return young, orphaned
}

// OrphanedNotice is the user-facing text for TidyResult.Orphaned, rendered by
// every front-end so the wording cannot drift. It is empty when there are none.
func OrphanedNotice(orphaned []string) string {
	if len(orphaned) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ORPHANED %d transcript archive(s): the .jsonl.zst was written but its manifest never arrived "+
		"(older than %s) — the capture died mid-write and will not complete by itself. Not committed, not blocking. "+
		"Repair: `vp archive repair-manifest` writes the missing manifest beside the existing archive without re-dating it "+
		"(list orphans with `vp archive repair-manifest`; it needs --adapter and --captured-at), or delete the failed capture:",
		len(orphaned), TranscriptPairGrace)
	// One path per line, never joined: a comma is legal in a filename, so a
	// joined list cannot be split back into paths. A path with a line break would
	// still forge a line, so that one is Go-quoted.
	for _, p := range orphaned {
		if strings.ContainsAny(p, "\n\r") {
			p = strconv.Quote(p)
		}
		b.WriteString("\n  " + p)
	}
	return b.String()
}

// splitDepartedSweep takes out of the sweep every artifact that lies under a
// departed project's trees (departedpath, the record wins): the commit
// backstop would refuse the whole batch for it, stranding every other
// project's artifacts behind one stale host's write. Each is reported as left
// untouched instead. A deletion stays in the sweep — removing a file mutates no
// project, and the backstop lets deletions through.
func splitDepartedSweep(vaultPath string, swept []string) (kept, left []string) {
	for _, rel := range swept {
		if _, err := os.Lstat(filepath.Join(vaultPath, filepath.FromSlash(rel))); err == nil {
			if s, departed := departedpath.DepartedTree(vaultPath, rel); departed {
				left = append(left, fmt.Sprintf("%s: left untouched: departed project %s", rel, s))
				continue
			}
		}
		kept = append(kept, rel)
	}
	return kept, left
}

// TidyPreview is a DRY RUN's verdict: TidyScan plus the checks a real tidy
// makes that classification cannot — the unfinished-operation gate, then the U1
// commit guard under the real run's own condition (previewCommitGuard). The
// real path does not come through here: it meets the same departure guard
// inside the committer, under the vault commit lock (commitAndPushPathsCore),
// which a preview of a healthy vault does not take.
//
// A scan failure returns a nil result. A refusal returns the full result AND
// the error (errors.Is ErrVaultUnfinished or ErrPendingDeparture), so a dry run
// can still print what it would have swept before saying why a real run would
// not.
func TidyPreview(vaultPath string) (*TidyResult, error) {
	result, err := TidyScan(vaultPath)
	if err != nil {
		return nil, err
	}
	// What tidyVaultCore refuses first, an empty sweep included.
	if err := RefuseWriteToUnfinishedVault(vaultPath, "tidy", outcomeNotCommitted); err != nil {
		return result, err
	}
	return result, previewCommitGuard(vaultPath, result)
}

// previewCommitGuard is what a real tidy commit of scan.Swept would meet from
// the U1 commit guard: the guard itself, refuseOnPendingDepartures, reached
// only when there is something to sweep — an empty sweep set is a no-op that
// never reaches a committer (tidyVaultCore's early return), so it is never
// refused. Previews only; the real path keeps the guard inside its committer.
func previewCommitGuard(vaultPath string, scan *TidyResult) error {
	if len(scan.Swept) == 0 {
		return nil
	}
	return refuseOnPendingDepartures(vaultPath)
}

// TidyVault scans the whole vault for uncommitted dirt, classifies it into
// host-generated capture artifacts (swept) versus everything else (reported),
// and commits ONLY the swept set via CommitAndPushPaths. It NEVER runs
// `git add -A`; non-artifact dirt is reported, never staged, preserving the
// deliberate never-add-A invariant.
//
// When push is true the function probes for configured remotes; if none exist it
// downgrades to a local-only commit and sets PushDowngraded (decision #2 —
// degrade gracefully; no-remotes != offline). When remotes exist the push policy
// is passed straight through; per-remote push failures are recorded in
// RemoteResults and do NOT become a returned error (offline tolerance inherited
// from CommitAndPushPaths). Only real failures (scan/commit) return a non-nil
// error.
//
// An empty swept set is a no-op: CommitAndPushPaths errors on zero paths, so it
// is never called; the returned TidyResult has Committed=false with Reported
// populated.
//
// The git_enabled gate is the first statement, so an empty sweep refuses too.
func TidyVault(vaultPath string, push bool) (*TidyResult, error) {
	if err := RefuseIfGitDisabled(vaultPath, "tidy"); err != nil {
		return nil, err
	}
	res, err := tidyVaultCore(vaultPath, push)
	// Housekeeping after the commit/push, so it never overlaps the repo-root lock.
	// Best effort and silent: a busy vault or a sweep error never changes tidy's result.
	tidyLockSweepImpl(vaultPath)
	return res, err
}

// tidyLockSweepImpl runs the bounded automatic lock-sidecar sweep after a tidy.
// A var so a test can substitute it.
var tidyLockSweepImpl = sweepLocksAfterTidy

// tidyAutoGCImpl is the sweep itself, a var so a test can make the seat's
// recover path run against a panicking implementation.
var tidyAutoGCImpl = func(vaultPath string) (vaultlock.SweepReport, bool, error) {
	return NewVault(vaultPath).AutoGCLocks(AutoProfileTidy)
}

// sweepLocksAfterTidy is the seat: it swallows every error and every panic except
// the test tripwire's (a swallowed tripwire would make the hermetic protection
// vacuous). The tripwire test is the one shared surface.IsTripwirePanic.
func sweepLocksAfterTidy(vaultPath string) {
	defer func() {
		if r := recover(); r != nil {
			if surface.IsTripwirePanic(r) {
				panic(r)
			}
			slog.Debug("tidy: lock sweep panicked (non-fatal)", "recover", r)
		}
	}()
	rep, ran, err := tidyAutoGCImpl(vaultPath)
	if err != nil {
		slog.Debug("tidy: lock sweep failed (non-fatal)", "err", err)
		return
	}
	if ran {
		slog.Debug("tidy: lock sweep", "removed", len(rep.Removed()), "quiescent", rep.Quiescent, "partial", rep.Partial)
	}
}

// tidyVaultCore is TidyVault after its git_enabled gate, for storage-internal
// composition (SyncVault).
func tidyVaultCore(vaultPath string, push bool) (*TidyResult, error) {
	// Before the scan, so an empty sweep refuses too.
	if err := RefuseWriteToUnfinishedVault(vaultPath, "tidy", outcomeNotCommitted); err != nil {
		return nil, err
	}
	result, err := TidyScan(vaultPath)
	if err != nil {
		return nil, err
	}
	swept := result.Swept

	// Empty sweep set → no-op. Do NOT call CommitAndPushPaths (it errors on
	// len(paths)==0).
	if len(swept) == 0 {
		return result, nil
	}

	// Remote downgrade: requesting push against a remote-less vault would error
	// in CommitAndPushPaths ("no git remotes configured"). The shared helper
	// downgrades to a local commit instead and reports it.
	msg := tidyCommitMessage(swept)

	pushRes, downgraded, err := commitAndPushPathsWithDowngradeCore(vaultPath, msg, swept, push)
	if err != nil {
		return nil, err
	}

	result.Committed = true
	result.CommitSHA = pushRes.CommitSHA
	result.RemoteResults = pushRes.RemoteResults
	result.PushDowngraded = downgraded
	result.Stranded = pushRes.Stranded()
	return result, nil
}

// tidyCommitMessage builds a terse, self-describing commit subject summarizing
// the sweep counts. The hostname stamp is appended by CommitAndPushPaths.
func tidyCommitMessage(swept []string) string {
	n := len(swept)
	plural := "s"
	if n == 1 {
		plural = ""
	}
	return fmt.Sprintf("vault tidy: sweep %d capture artifact%s", n, plural)
}
