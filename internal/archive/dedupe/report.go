// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package dedupe

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// Run statuses. The CLI maps them to exit codes.
const (
	// StatusOK: the run did what it was asked (dry run: the plan is complete).
	StatusOK = "ok"
	// StatusRefused: a preflight or a vault-wide scan refused; nothing was written.
	StatusRefused = "refused"
	// StatusFailed: a step failed; every deletion made before the commit was
	// restored from HEAD.
	StatusFailed = "failed"
	// StatusCoverageLost: the removal commit landed, and the post-commit re-prove
	// found that a survivor no longer covers a deleted victim. Nothing further was
	// committed; the report carries the commit, the paths and the recovery command.
	StatusCoverageLost = "coverage-lost"
)

// Skip reasons. Every victim or session the run does not remove carries exactly
// one.
const (
	SkipIndirectPath         = "indirect-path"
	SkipUnreadableManifest   = "unreadable-manifest"
	SkipSurvivorUnverified   = "survivor-unverified"
	SkipUnproven             = "unproven"
	SkipSurvivorNotCommitted = "survivor-not-committed"
	SkipVictimNotCommitted   = "victim-not-committed"
	SkipLocalHistoryOnly     = "local-history-only"
	SkipRemoteUnverified     = "remote-unverified"
	SkipRemoteAhead          = "remote-ahead"
	SkipAmbiguousReference   = "ambiguous-reference"
	SkipNoteNotCommitted     = "note-not-committed"
	SkipRelinkFailed         = "relink-failed"
	SkipBacklinkFailed       = "backlink-failed"
	SkipSurvivorChanged      = "survivor-changed"
	SkipNamedByNote          = "named-by-note"
)

// VictimReport is one non-newest archive of a session.
type VictimReport struct {
	ManifestRel string `json:"manifest"`
	BlobRel     string `json:"blob"`
	// Class is the redundancy proof's verdict (duplicate, superseded-prefix,
	// distinct, victim-corrupt, signed, unusable-claim).
	Class string `json:"class"`
	// BlobBytes is the blob's size on disk: what removing it frees.
	BlobBytes   int64  `json:"blob_bytes"`
	SourceBytes int64  `json:"source_bytes"`
	SHA256      string `json:"source_sha256"`
	Tracked     bool   `json:"tracked"`
	Clean       bool   `json:"clean"`
	// History is "recoverable: origin, github", "LOCAL-ONLY (...)", or the gate's
	// refusal, for a candidate.
	History string `json:"history,omitempty"`
	// Eligible: this run removes (apply) or would remove (dry run) it.
	Eligible bool `json:"eligible"`
	// Removed: an apply removed it and its commit landed.
	Removed bool   `json:"removed,omitempty"`
	Skip    string `json:"skip,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// RelinkReport is one session note re-pointed from a victim to the survivor.
type RelinkReport struct {
	Project string `json:"project"`
	NoteRel string `json:"note"`
	From    string `json:"from"`
	To      string `json:"to"`
	Done    bool   `json:"done,omitempty"`
}

// SessionReport is one multi-archive session.
type SessionReport struct {
	Adapter     string         `json:"adapter"`
	SessionID   string         `json:"session_id"`
	SurvivorRel string         `json:"survivor"`
	Skip        string         `json:"skip,omitempty"`
	Detail      string         `json:"detail,omitempty"`
	Victims     []VictimReport `json:"victims"`
	Relinks     []RelinkReport `json:"relinks,omitempty"`
	// BackLink names what the run does to the survivor's vault_rel_session_note.
	BackLink string `json:"back_link,omitempty"`
	// Recoverable summarizes where the eligible victims' bytes survive.
	Recoverable string `json:"recoverable,omitempty"`
}

// ProjectReport is one project.
type ProjectReport struct {
	Project  string          `json:"project"`
	Skip     string          `json:"skip,omitempty"`
	Detail   string          `json:"detail,omitempty"`
	Sessions []SessionReport `json:"sessions"`
	// Commit is the removal commit's full sha (apply).
	Commit string `json:"commit,omitempty"`
}

// BakLine is one .bak file the detector classified. REPORT-ONLY.
type BakLine struct {
	Rel     string `json:"path"`
	Kind    string `json:"kind"`
	Class   string `json:"class"`
	Bytes   int64  `json:"bytes"`
	Session string `json:"session,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// AdapterTotals counts one adapter's victims.
type AdapterTotals struct {
	Sessions        int   `json:"multi_archive_sessions"`
	EligibleCount   int   `json:"eligible_archives"`
	EligibleBytes   int64 `json:"eligible_bytes"`
	SkippedCount    int   `json:"skipped_archives"`
	SkippedBytes    int64 `json:"skipped_bytes"`
	DuplicateCount  int   `json:"eligible_duplicates"`
	PrefixCount     int   `json:"eligible_prefixes"`
	LocalOnlyCount  int   `json:"eligible_local_only"`
	RemovedCount    int   `json:"removed_archives"`
	RemovedBytes    int64 `json:"removed_bytes"`
	UntrackedSkips  int   `json:"skipped_not_committed"`
	SessionsSkipped int   `json:"sessions_skipped"`
}

// SkipTotal is one skip reason's tally.
type SkipTotal struct {
	Reason string `json:"reason"`
	Count  int    `json:"archives"`
	Bytes  int64  `json:"bytes"`
}

// Totals summarizes a run.
type Totals struct {
	ByAdapter map[string]*AdapterTotals `json:"by_adapter"`
	Skips     []SkipTotal               `json:"skips_by_reason"`
}

// CoverageLostSession is one session whose survivor stopped covering a victim.
type CoverageLostSession struct {
	Adapter   string   `json:"adapter"`
	SessionID string   `json:"session_id"`
	Survivor  string   `json:"survivor"`
	Why       string   `json:"why"`
	Removed   []string `json:"paths"`
}

// CoverageLost is the evidence a coverage-lost run reports.
type CoverageLost struct {
	Project        string                `json:"project"`
	RemovalCommit  string                `json:"removal_commit"`
	Sessions       []CoverageLostSession `json:"sessions"`
	Removed        []string              `json:"paths"`
	RecoveryScript string                `json:"recovery_command"`
}

// Report is everything a run found and did.
type Report struct {
	Vault   string `json:"vault"`
	Apply   bool   `json:"apply"`
	Status  string `json:"status"`
	Refusal string `json:"refusal,omitempty"`
	// Remote describes the reachability gate's inputs.
	Remote struct {
		Branch  string   `json:"branch,omitempty"`
		Remotes []string `json:"remotes"`
	} `json:"remote"`
	AllowLocalHistory bool            `json:"allow_local_history"`
	Projects          []ProjectReport `json:"projects"`
	Totals            Totals          `json:"totals"`
	Baks              []BakLine       `json:"baks,omitempty"`
	Unknowns          []string        `json:"unknowns,omitempty"`
	CoverageLost      *CoverageLost   `json:"coverage_lost,omitempty"`
	Commits           []string        `json:"commits,omitempty"`
	// Error is the failure text of a StatusFailed run.
	Error string `json:"error,omitempty"`
}

func (r *Report) addSkip(reason string, bytes int64) {
	for i := range r.Totals.Skips {
		if r.Totals.Skips[i].Reason == reason {
			r.Totals.Skips[i].Count++
			r.Totals.Skips[i].Bytes += bytes
			return
		}
	}
	r.Totals.Skips = append(r.Totals.Skips, SkipTotal{Reason: reason, Count: 1, Bytes: bytes})
}

func (r *Report) adapter(name string) *AdapterTotals {
	if r.Totals.ByAdapter == nil {
		r.Totals.ByAdapter = map[string]*AdapterTotals{}
	}
	t := r.Totals.ByAdapter[name]
	if t == nil {
		t = &AdapterTotals{}
		r.Totals.ByAdapter[name] = t
	}
	return t
}

// finalizeTotals recomputes Totals from the per-victim records.
func (r *Report) finalizeTotals() {
	r.Totals = Totals{}
	for pi := range r.Projects {
		for si := range r.Projects[pi].Sessions {
			s := &r.Projects[pi].Sessions[si]
			t := r.adapter(s.Adapter)
			t.Sessions++
			if s.Skip != "" {
				t.SessionsSkipped++
			}
			for _, v := range s.Victims {
				switch {
				case v.Eligible || v.Removed:
					t.EligibleCount++
					t.EligibleBytes += v.BlobBytes
					switch v.Class {
					case "duplicate":
						t.DuplicateCount++
					case "superseded-prefix":
						t.PrefixCount++
					}
					if strings.HasPrefix(v.History, "LOCAL-ONLY") {
						t.LocalOnlyCount++
					}
					if v.Removed {
						t.RemovedCount++
						t.RemovedBytes += v.BlobBytes
					}
				case v.Skip != "":
					// A class that is not a candidate is reported, not "skipped for a reason".
					if strings.HasPrefix(v.Skip, "class:") {
						continue
					}
					t.SkippedCount++
					t.SkippedBytes += v.BlobBytes
					if v.Skip == SkipVictimNotCommitted || v.Skip == SkipSurvivorNotCommitted {
						t.UntrackedSkips++
					}
					r.addSkip(v.Skip, v.BlobBytes)
				}
			}
		}
	}
	sort.Slice(r.Totals.Skips, func(i, j int) bool { return r.Totals.Skips[i].Reason < r.Totals.Skips[j].Reason })
}

// Render writes the human report.
func Render(w io.Writer, r *Report) {
	mode := "DRY RUN (nothing is changed; pass --apply to execute this plan)"
	if r.Apply {
		mode = "APPLY"
	}
	fmt.Fprintf(w, "vp archive dedupe: %s\nvault: %s\n", mode, r.Vault)
	if len(r.Remote.Remotes) == 0 {
		fmt.Fprintf(w, "remotes: none configured (every victim is LOCAL-ONLY)\n")
	} else {
		fmt.Fprintf(w, "remotes: %s (branch %s; live tips read with git ls-remote)\n", strings.Join(r.Remote.Remotes, ", "), r.Remote.Branch)
	}
	if r.AllowLocalHistory {
		fmt.Fprintf(w, "--allow-local-history: victims whose history is LOCAL-ONLY are eligible\n")
	}
	if r.Refusal != "" {
		fmt.Fprintf(w, "\nREFUSED: %s\nNothing was changed.\n", r.Refusal)
	}
	for _, p := range r.Projects {
		if p.Skip != "" {
			fmt.Fprintf(w, "\n[%s] skipped: %s %s\n", p.Project, p.Skip, p.Detail)
			continue
		}
		var lines []string
		for _, s := range p.Sessions {
			lines = append(lines, renderSession(s)...)
		}
		if len(lines) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n[%s]%s\n", p.Project, commitSuffix(p.Commit))
		for _, l := range lines {
			fmt.Fprintln(w, l)
		}
	}
	fmt.Fprintf(w, "\nsummary:\n")
	adapters := make([]string, 0, len(r.Totals.ByAdapter))
	for a := range r.Totals.ByAdapter {
		adapters = append(adapters, a)
	}
	sort.Strings(adapters)
	for _, a := range adapters {
		t := r.Totals.ByAdapter[a]
		verb := "eligible"
		count, bytes := t.EligibleCount, t.EligibleBytes
		if r.Apply && r.Status != StatusRefused {
			verb = "removed"
			count, bytes = t.RemovedCount, t.RemovedBytes
		}
		fmt.Fprintf(w, "  %s: %d multi-archive sessions; %s %d archives (%s): %d duplicate, %d superseded-prefix, %d LOCAL-ONLY; skipped %d archives (%s)\n",
			a, t.Sessions, verb, count, humanBytes(bytes), t.DuplicateCount, t.PrefixCount, t.LocalOnlyCount, t.SkippedCount, humanBytes(t.SkippedBytes))
	}
	if len(r.Totals.Skips) > 0 {
		fmt.Fprintf(w, "  skips by reason:\n")
		for _, s := range r.Totals.Skips {
			fmt.Fprintf(w, "    %-24s %4d archives  %s\n", s.Reason, s.Count, humanBytes(s.Bytes))
		}
	}
	if len(r.Baks) > 0 {
		counts := map[string]int{}
		var bytes int64
		for _, b := range r.Baks {
			counts[b.Class]++
			bytes += b.Bytes
		}
		fmt.Fprintf(w, "  .bak files (report only; vp never deletes one): %d, %s", len(r.Baks), humanBytes(bytes))
		classes := make([]string, 0, len(counts))
		for c := range counts {
			classes = append(classes, c)
		}
		sort.Strings(classes)
		for _, c := range classes {
			fmt.Fprintf(w, "; %s %d", c, counts[c])
		}
		fmt.Fprintln(w)
	}
	for _, u := range r.Unknowns {
		fmt.Fprintf(w, "  UNKNOWN: %s\n", u)
	}
	if r.Error != "" {
		fmt.Fprintf(w, "\nFAILED: %s\n", r.Error)
	}
	if cl := r.CoverageLost; cl != nil {
		fmt.Fprintf(w, "\nCOVERAGE LOST (status %s)\n", StatusCoverageLost)
		fmt.Fprintf(w, "The removal commit %s landed in project %s, and a survivor no longer covers a deleted archive.\n", cl.RemovalCommit, cl.Project)
		fmt.Fprintf(w, "Nothing further was committed. The bytes are in git history (the commit's parent).\n")
		for _, s := range cl.Sessions {
			fmt.Fprintf(w, "  %s session %s (survivor %s): %s\n", s.Adapter, s.SessionID, s.Survivor, s.Why)
		}
		fmt.Fprintf(w, "affected paths:\n")
		for _, p := range cl.Removed {
			fmt.Fprintf(w, "  %s\n", p)
		}
		fmt.Fprintf(w, "recovery command:\n  %s\n", cl.RecoveryScript)
	}
	if r.Apply && len(r.Commits) > 0 && r.Status == StatusOK {
		fmt.Fprintf(w, "\ncommitted locally (never pushed): %s\nrun `vp vault sync` to publish.\n", strings.Join(r.Commits, ", "))
	}
}

func commitSuffix(c string) string {
	if c == "" {
		return ""
	}
	return " commit " + c[:min(12, len(c))]
}

func renderSession(s SessionReport) []string {
	head := fmt.Sprintf("  %s %s", s.Adapter, s.SessionID)
	if s.Skip != "" {
		return []string{head + ": SKIPPED " + s.Skip + " " + s.Detail}
	}
	var out []string
	any := false
	for _, v := range s.Victims {
		if v.Eligible || v.Removed || (v.Skip != "" && !strings.HasPrefix(v.Skip, "class:")) {
			any = true
		}
	}
	if !any {
		return nil
	}
	out = append(out, head+"  survivor "+baseName(s.SurvivorRel))
	for _, v := range s.Victims {
		state := "would remove"
		switch {
		case v.Removed:
			state = "removed"
		case !v.Eligible && v.Skip != "":
			if strings.HasPrefix(v.Skip, "class:") {
				continue
			}
			state = "KEPT " + v.Skip
		}
		line := fmt.Sprintf("    %-14s %-18s %10s  %s", state, v.Class, humanBytes(v.BlobBytes), baseName(v.ManifestRel))
		if v.History != "" && (v.Eligible || v.Removed) {
			line += "  [" + v.History + "]"
		}
		if v.Detail != "" && !v.Eligible {
			line += "  (" + v.Detail + ")"
		}
		out = append(out, line)
	}
	for _, rl := range s.Relinks {
		out = append(out, fmt.Sprintf("    relink note %s: %s -> %s", rl.NoteRel, baseName(rl.From), baseName(rl.To)))
	}
	if s.BackLink != "" {
		out = append(out, "    survivor back-link: "+s.BackLink)
	}
	return out
}

func baseName(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[i+1:]
	}
	return rel
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
