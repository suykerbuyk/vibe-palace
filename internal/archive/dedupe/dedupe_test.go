// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package dedupe

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// A1: a dry run changes nothing, and reports the plan.
func TestDryRunChangesNothingAndReportsThePlan(t *testing.T) {
	e := standard(t)
	before := e.snapshot()
	r := e.run(e.opts(false))
	if r.Status != StatusOK {
		t.Fatalf("status = %s: %s %s", r.Status, r.Refusal, r.Error)
	}
	e.mustEqual(before, e.snapshot())

	if got := eligibleVictims(findSession(t, r, "alpha", "s1")); got != 2 {
		t.Fatalf("s1 eligible = %d, want 2", got)
	}
	if got := eligibleVictims(findSession(t, r, "alpha", "s2")); got != 1 {
		t.Fatalf("s2 eligible = %d, want 1", got)
	}
	if got := eligibleVictims(findSession(t, r, "alpha", "c1")); got != 1 {
		t.Fatalf("c1 eligible = %d, want 1 (claude-code is in scope by default)", got)
	}
	for _, p := range r.Projects {
		for _, s := range p.Sessions {
			if s.SessionID == "single" {
				t.Fatal("a single-archive session must not appear")
			}
		}
	}
	cx, cc := r.Totals.ByAdapter["codex-raw"], r.Totals.ByAdapter["claude-code"]
	if cx == nil || cc == nil {
		t.Fatalf("totals = %+v", r.Totals.ByAdapter)
	}
	if cx.EligibleCount != 4 || cx.DuplicateCount != 1 || cx.PrefixCount != 3 || cc.EligibleCount != 1 {
		t.Fatalf("codex %+v claude %+v", *cx, *cc)
	}
	if cx.EligibleBytes <= 0 {
		t.Fatal("eligible bytes must be counted")
	}
}

// A2, A12, A8: apply removes exactly the planned files in ONE commit per project,
// nothing else; the survivors verify; a re-run is a no-op.
func TestApplyRemovesExactlyThePlannedFilesInOneCommitPerProject(t *testing.T) {
	e := standard(t)
	base := git(t, e.root, "rev-parse", "HEAD")
	r := e.run(e.opts(true))
	if r.Status != StatusOK {
		t.Fatalf("status = %s: %s %s", r.Status, r.Refusal, r.Error)
	}
	commits := e.commitsSince(base)
	if len(commits) != 2 {
		t.Fatalf("commits = %v, want one per project", commits)
	}
	var removedByCommit []string
	for _, c := range commits {
		for _, l := range e.filesOf(c) {
			if !strings.HasPrefix(l, "D ") {
				t.Fatalf("commit %s carries a non-deletion: %s", c, l)
			}
			removedByCommit = append(removedByCommit, strings.TrimPrefix(l, "D "))
		}
	}
	want := victimFiles(standardVictims)
	if !reflect.DeepEqual(sortedCopy(removedByCommit), want) {
		t.Fatalf("removed\n%v\nwant\n%v", sortedCopy(removedByCommit), want)
	}
	for _, rel := range want {
		if e.exists(rel) {
			t.Fatalf("%s still on disk", rel)
		}
	}
	// Survivors, and the unrelated single archive, are untouched and verify.
	for _, stem := range []string{"alpha/transcripts/2026-12-12-s1", "alpha/transcripts/2026-12-11-s2", "alpha/transcripts/2026-12-11-c1",
		"alpha/transcripts/2026-12-10-single", "beta/transcripts/2026-12-11-b1"} {
		mp := e.abs("Projects/" + stem + ".manifest.json")
		m, err := archive.ReadManifest(mp)
		if err != nil {
			t.Fatal(err)
		}
		if res := archive.VerifyWithOptions(&archive.Entry{ManifestPath: mp, ArchivePath: strings.TrimSuffix(mp, ".manifest.json") + ".jsonl.zst", Manifest: m}, archive.VerifyOptions{}); !res.OK {
			t.Fatalf("%s: %v", stem, res.Problems)
		}
	}
	if out := git(t, e.root, "status", "--porcelain"); out != "" {
		t.Fatalf("worktree not clean:\n%s", out)
	}
	if tr, err := storage.TidyScan(e.root); err != nil || len(tr.Swept) != 0 || len(tr.Reported) != 0 {
		t.Fatalf("tidy would sweep or report %v %v (err %v)", tr.Swept, tr.Reported, err)
	}
	for _, p := range r.Projects {
		for _, s := range p.Sessions {
			for _, v := range s.Victims {
				if v.Eligible && !v.Removed {
					t.Fatalf("%s eligible but not reported removed", v.ManifestRel)
				}
			}
		}
	}

	// A8: idempotent.
	head := git(t, e.root, "rev-parse", "HEAD")
	r2 := e.run(e.opts(true))
	if r2.Status != StatusOK || git(t, e.root, "rev-parse", "HEAD") != head || len(r2.Commits) != 0 {
		t.Fatalf("a second apply must be a no-op: %+v", r2.Commits)
	}
	// A victim restored from history is removed again.
	git(t, e.root, "checkout", "HEAD~2", "--", "Projects/alpha/transcripts/2026-12-10-s2.jsonl.zst", "Projects/alpha/transcripts/2026-12-10-s2.manifest.json")
	e.commit("restore one victim")
	r3 := e.run(e.opts(true))
	if r3.Status != StatusOK || len(r3.Commits) != 1 || e.exists("Projects/alpha/transcripts/2026-12-10-s2.manifest.json") {
		t.Fatalf("a restored victim must be removed again: %+v %v", r3.Commits, r3.Status)
	}
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// A12: --adapter narrows; the other adapter is left alone.
func TestAdapterScopeNarrows(t *testing.T) {
	e := standard(t)
	o := e.opts(true)
	o.Adapters = []string{"codex-raw"}
	r := e.run(o)
	if r.Status != StatusOK {
		t.Fatalf("status %s %s", r.Status, r.Refusal)
	}
	if !e.exists("Projects/alpha/transcripts/2026-12-10-c1.manifest.json") || !e.exists("Projects/alpha/transcripts/2026-12-10-c1.jsonl.zst") {
		t.Fatal("--adapter codex-raw must leave claude-code untouched")
	}
	if e.exists("Projects/alpha/transcripts/2026-12-10-s1.manifest.json") {
		t.Fatal("the codex victim should be gone")
	}
	o2 := e.opts(true)
	o2.Adapters = []string{"claude-code"}
	if r := e.run(o2); r.Status != StatusOK || e.exists("Projects/alpha/transcripts/2026-12-10-c1.manifest.json") {
		t.Fatalf("claude-code pass: %s %v", r.Status, e.exists("Projects/alpha/transcripts/2026-12-10-c1.manifest.json"))
	}
}

func TestProjectFilter(t *testing.T) {
	e := standard(t)
	o := e.opts(true)
	o.Projects = []string{"beta"}
	if r := e.run(o); r.Status != StatusOK {
		t.Fatal(r.Refusal)
	}
	if !e.exists("Projects/alpha/transcripts/2026-12-10-s1.manifest.json") || e.exists("Projects/beta/transcripts/2026-12-10-b1.manifest.json") {
		t.Fatal("only beta should have been cleaned")
	}
	o.Projects = []string{"nope"}
	if r := e.run(o); r.Status != StatusRefused {
		t.Fatalf("an unknown project must refuse, got %s", r.Status)
	}
}

// A3: untracked and locally modified victims are skipped; an uncommitted
// survivor skips its session.
func TestNotCommittedIsSkipped(t *testing.T) {
	e := newEnv(t, "alpha")
	e.put(arch{project: "alpha", day: "2026-12-10", session: "s1", at: "2026-12-10T10:00:00Z", content: recs(20)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "s1", at: "2026-12-11T10:00:00Z", content: recs(60)})
	e.put(arch{project: "alpha", day: "2026-12-12", session: "s1", at: "2026-12-12T10:00:00Z", content: recs(100)})
	e.put(arch{project: "alpha", day: "2026-12-10", session: "s2", at: "2026-12-10T10:00:00Z", content: recs(20)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "s2", at: "2026-12-11T10:00:00Z", content: recs(60)})
	e.commit("committed")
	// s3: its victim is untracked.
	e.put(arch{project: "alpha", day: "2026-12-10", session: "s3", at: "2026-12-10T10:00:00Z", content: recs(20)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "s3", at: "2026-12-11T10:00:00Z", content: recs(60)})
	e.commit("s3")
	git(t, e.root, "rm", "-q", "--cached", "Projects/alpha/transcripts/2026-12-10-s3.jsonl.zst")
	git(t, e.root, "commit", "-q", "-m", "untrack the s3 victim blob")
	// s1's older victim is locally modified (a non-byte-identical blob).
	if err := os.WriteFile(e.abs("Projects/alpha/transcripts/2026-12-10-s1.jsonl.zst"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	// s2's survivor is modified (uncommitted).
	e.put(arch{project: "alpha", day: "2026-12-11", session: "s2", at: "2026-12-11T10:00:00Z", content: recs(60), note: ""})
	if err := os.WriteFile(e.abs("Projects/alpha/transcripts/2026-12-11-s2.manifest.json"), []byte(readFile(t, e.abs("Projects/alpha/transcripts/2026-12-11-s2.manifest.json"))+" "), 0o644); err != nil {
		t.Fatal(err)
	}
	// Preflight refuses on the dirty survivor? No: only the touched set (eligible) is checked.
	base := git(t, e.root, "rev-parse", "HEAD")
	r := e.run(e.opts(true))
	if r.Status != StatusOK {
		t.Fatalf("status = %s %s %s", r.Status, r.Refusal, r.Error)
	}
	if n := len(e.commitsSince(base)); n > 1 {
		t.Fatalf("%d commits", n)
	}
	skipOf := func(session string) []string {
		var out []string
		for _, v := range findSession(t, r, "alpha", session).Victims {
			out = append(out, v.Skip)
		}
		return out
	}
	if got := skipOf("s3"); got[0] != SkipVictimNotCommitted {
		t.Fatalf("s3 skips = %v", got)
	}
	// s1's tampered blob does not hash to its manifest: kept as corrupt, before git is asked.
	if got := skipOf("s1"); got[0] != "class:victim-corrupt" {
		t.Fatalf("s1 skips = %v", got)
	}
	if got := skipOf("s2"); got[0] != SkipSurvivorNotCommitted {
		t.Fatalf("s2 skips = %v", got)
	}
	for _, rel := range []string{"2026-12-10-s3.manifest.json", "2026-12-10-s3.jsonl.zst", "2026-12-10-s1.manifest.json", "2026-12-10-s2.manifest.json"} {
		if !e.exists("Projects/alpha/transcripts/" + rel) {
			t.Fatalf("%s must be kept", rel)
		}
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A5: a failure after the n-th deletion restores every deletion from HEAD: no
// " D" is left for tidy to sweep, and nothing is committed.
func TestFailureAfterNthDeletionRestoresFromHEAD(t *testing.T) {
	e := standard(t)
	base := git(t, e.root, "rev-parse", "HEAD")
	o := e.opts(true)
	o.Hooks = &Hooks{AfterDelete: func(n int) error {
		if n == 3 {
			return errors.New("simulated failure after the third deletion")
		}
		return nil
	}}
	r := e.run(o)
	if r.Status != StatusFailed || !strings.Contains(r.Error, "simulated") {
		t.Fatalf("status = %s error = %q", r.Status, r.Error)
	}
	if got := git(t, e.root, "rev-parse", "HEAD"); got != base {
		t.Fatal("nothing may be committed by a failed run")
	}
	if out := git(t, e.root, "status", "--porcelain"); out != "" {
		t.Fatalf("a failed run left dirt behind:\n%s", out)
	}
	tr, err := storage.TidyScan(e.root)
	if err != nil || len(tr.Swept) != 0 {
		t.Fatalf("tidy would sweep %v (err %v): the failure left deletions for tidy to commit blindly", tr.Swept, err)
	}
}

// A6: a survivor replaced after the deletions but before the commit is caught by
// the pre-commit re-check (an early exit), and its victims are restored.
func TestSurvivorChangedBeforeCommitRestoresThoseVictims(t *testing.T) {
	e := standard(t)
	base := git(t, e.root, "rev-parse", "HEAD")
	o := e.opts(true)
	hit := false
	o.Hooks = &Hooks{AfterDelete: func(n int) error {
		if n == 2 && !hit { // the alpha s1 victims' first two files are gone; replace that survivor now
			hit = true
			e.put(arch{project: "alpha", day: "2026-12-12", session: "s1", at: "2026-12-13T10:00:00Z", content: recs(150)})
		}
		return nil
	}}
	r := e.run(o)
	if r.Status != StatusOK {
		t.Fatalf("status %s %s %s", r.Status, r.Refusal, r.Error)
	}
	s1 := findSession(t, r, "alpha", "s1")
	for _, v := range s1.Victims {
		if v.Skip != SkipSurvivorChanged || v.Removed {
			t.Fatalf("s1 victim %+v must be restored as survivor-changed", v)
		}
	}
	for _, rel := range victimFiles(standardVictims[:2]) {
		if !e.exists(rel) {
			t.Fatalf("%s must be restored from HEAD", rel)
		}
	}
	// The other sessions still went through, in one commit for alpha and one for beta.
	if n := len(e.commitsSince(base)); n != 2 {
		t.Fatalf("commits = %d", n)
	}
	if e.exists("Projects/alpha/transcripts/2026-12-10-s2.manifest.json") {
		t.Fatal("the unaffected session must still be cleaned")
	}
}

// A unreadable exact-name manifest blocks its session and leaves the rest alone.
func TestUnreadableManifestBlocksItsSession(t *testing.T) {
	e := standard(t)
	if err := os.WriteFile(e.abs("Projects/alpha/transcripts/2026-12-13-s1.manifest.json"), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.commit("broken manifest")
	r := e.run(e.opts(true))
	if r.Status != StatusOK {
		t.Fatalf("%s %s", r.Status, r.Refusal)
	}
	s1 := findSession(t, r, "alpha", "s1")
	if s1.Skip != SkipUnreadableManifest {
		t.Fatalf("s1 = %+v", s1)
	}
	if !e.exists("Projects/alpha/transcripts/2026-12-10-s1.manifest.json") {
		t.Fatal("a session with an unreadable manifest must not lose anything")
	}
	if e.exists("Projects/alpha/transcripts/2026-12-10-s2.manifest.json") {
		t.Fatal("other sessions proceed")
	}
	found := false
	for _, u := range r.Unknowns {
		if strings.Contains(u, "2026-12-13-s1.manifest.json") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the unreadable manifest must be an UNKNOWN line: %v", r.Unknowns)
	}
}

func TestBadSurvivorAndDistinctAreKept(t *testing.T) {
	e := newEnv(t, "alpha")
	// distinct: a rewrite.
	e.put(arch{project: "alpha", day: "2026-12-10", session: "d1", at: "2026-12-10T10:00:00Z", content: []byte("aaaaaaaa\n")})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "d1", at: "2026-12-11T10:00:00Z", content: []byte("bbbbbbbb\n")})
	// survivor blob does not match its manifest.
	e.put(arch{project: "alpha", day: "2026-12-10", session: "d2", at: "2026-12-10T10:00:00Z", content: recs(5)})
	good := recs(10)
	e.put(arch{project: "alpha", day: "2026-12-11", session: "d2", at: "2026-12-11T10:00:00Z", content: recs(11), claim: &archive.Claim{Bytes: int64(len(good)), SHA: shaHex(good)}})
	e.commit("x")
	r := e.run(e.opts(true))
	if r.Status != StatusOK || len(r.Commits) != 0 {
		t.Fatalf("%s commits=%v", r.Status, r.Commits)
	}
	if findSession(t, r, "alpha", "d1").Victims[0].Skip != "class:distinct" {
		t.Fatalf("d1 = %+v", findSession(t, r, "alpha", "d1").Victims[0])
	}
	if findSession(t, r, "alpha", "d2").Skip != SkipSurvivorUnverified {
		t.Fatalf("d2 = %+v", findSession(t, r, "alpha", "d2"))
	}
	for _, rel := range []string{"d1", "d2"} {
		if !e.exists("Projects/alpha/transcripts/2026-12-10-" + rel + ".manifest.json") {
			t.Fatalf("%s victim must be kept", rel)
		}
	}
}

// A4/A15 (+claude-code): notes naming a victim are relinked to the survivor, in
// their OWN project, compare-and-set; the survivor's back-link is filled or kept.
func TestRelinkNotesAndBackLinks(t *testing.T) {
	e := newEnv(t, "alpha", "beta")
	vC := e.put(arch{project: "alpha", day: "2026-12-10", session: "c1", adapter: "claude-code", at: "2026-12-10T10:00:00Z", content: recs(30)})
	sC := e.put(arch{project: "alpha", day: "2026-12-11", session: "c1", adapter: "claude-code", at: "2026-12-11T10:00:00Z", content: recs(90)})
	vX := e.put(arch{project: "alpha", day: "2026-12-10", session: "x1", at: "2026-12-10T10:00:00Z", content: recs(30)})
	sX := e.put(arch{project: "alpha", day: "2026-12-11", session: "x1", at: "2026-12-11T10:00:00Z", content: recs(90)})
	// The notes: one in alpha naming the claude-code victim, one in BETA naming the codex victim.
	own, err := e.v.WriteSessionRef("alpha", storage.SessionMeta{Date: "2026-12-10", Title: "own", Tag: "implementation"}, "body\n")
	if err != nil {
		t.Fatal(err)
	}
	cross, err := e.v.WriteSessionRef("beta", storage.SessionMeta{Date: "2026-12-10", Title: "cross", Tag: "implementation"}, "body\n")
	if err != nil {
		t.Fatal(err)
	}
	setArchive := func(project string, ref storage.SessionRef, archiveRel string) {
		meta, body, err := e.v.ReadSession(project, ref.Date, ref.Fingerprint, ref.Iteration)
		if err != nil {
			t.Fatal(err)
		}
		meta.Archive = archiveRel
		if _, err := e.v.RewriteSession(project, ref.Date, ref.Fingerprint, ref.Iteration, meta, body); err != nil {
			t.Fatal(err)
		}
	}
	setArchive("alpha", own, vC)
	setArchive("beta", cross, vX)
	// The victims carry back-links to those notes; the survivors carry none.
	rewriteBackLink := func(manifestRel, note string) {
		if err := archive.LinkSessionNote(e.root, e.abs(manifestRel), note); err != nil {
			t.Fatal(err)
		}
	}
	rewriteBackLink(vC, own.NotePath)
	rewriteBackLink(vX, cross.NotePath)
	e.commit("notes and back-links")

	r := e.run(e.opts(true))
	if r.Status != StatusOK {
		t.Fatalf("%s %s %s", r.Status, r.Refusal, r.Error)
	}
	noteArchive := func(project string, ref storage.SessionRef) string {
		meta, _, err := e.v.ReadSession(project, ref.Date, ref.Fingerprint, ref.Iteration)
		if err != nil {
			t.Fatal(err)
		}
		return meta.Archive
	}
	if got := noteArchive("alpha", own); got != sC {
		t.Fatalf("claude-code note archive = %q, want %q", got, sC)
	}
	if got := noteArchive("beta", cross); got != sX {
		t.Fatalf("cross-project note archive = %q, want %q", got, sX)
	}
	for _, rel := range []string{vC, vX} {
		if e.exists(rel) {
			t.Fatalf("%s must be removed once its note is relinked", rel)
		}
	}
	// Survivors gained the back-link (exactly one note named by the victims).
	for survivor, note := range map[string]string{sC: own.NotePath, sX: cross.NotePath} {
		m, err := archive.ReadManifest(e.abs(survivor))
		if err != nil || m.VaultRelSessionNote != note {
			t.Fatalf("%s back-link = %q (err %v), want %q", survivor, m.VaultRelSessionNote, err, note)
		}
	}
	cc := findSession(t, r, "alpha", "c1")
	if len(cc.Relinks) != 1 || !cc.Relinks[0].Done || !strings.HasPrefix(cc.BackLink, "set to ") {
		t.Fatalf("c1 report = %+v", cc)
	}

	// The relinked notes (incl. the cross-project one) and the survivors' back-links
	// are in HEAD, in the SAME single commit as the deletions, and nothing is left dirty.
	if out := git(t, e.root, "status", "--porcelain"); out != "" {
		t.Fatalf("apply left the worktree dirty:\n%s", out)
	}
	if len(r.Commits) != 1 {
		t.Fatalf("commits = %v; the rule is one commit per project, the cross-project note rides with the session's project (alpha)", r.Commits)
	}
	for note, want := range map[string]string{own.NotePath: sC, cross.NotePath: sX} {
		if head := git(t, e.root, "show", "HEAD:"+note); !strings.Contains(head, want) {
			t.Fatalf("HEAD:%s does not name %s:\n%s", note, want, head)
		}
	}
	for survivor, note := range map[string]string{sC: own.NotePath, sX: cross.NotePath} {
		if head := git(t, e.root, "show", "HEAD:"+survivor); !strings.Contains(head, note) {
			t.Fatalf("HEAD:%s lacks the back-link %s", survivor, note)
		}
	}
	files := strings.Fields(git(t, e.root, "show", "--name-only", "--format=", r.Commits[0]))
	for _, want := range []string{own.NotePath, cross.NotePath, sC, sX, vC, vX} {
		if !contains(files, want) {
			t.Fatalf("the removal commit does not carry %s: %v", want, files)
		}
	}
}

// A failure before the commit restores the relinked notes and the back-linked
// survivors too: nothing dirty, nothing committed.
func TestFailureAfterRelinkRestoresNotesAndSurvivors(t *testing.T) {
	e := newEnv(t, "alpha", "beta")
	v := e.put(arch{project: "alpha", day: "2026-12-10", session: "x1", at: "2026-12-10T10:00:00Z", content: recs(30)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "x1", at: "2026-12-11T10:00:00Z", content: recs(90)})
	cross, err := e.v.WriteSessionRef("beta", storage.SessionMeta{Date: "2026-12-10", Title: "cross", Tag: "implementation"}, "body\n")
	if err != nil {
		t.Fatal(err)
	}
	meta, body, _ := e.v.ReadSession("beta", cross.Date, cross.Fingerprint, cross.Iteration)
	meta.Archive = v
	if _, err := e.v.RewriteSession("beta", cross.Date, cross.Fingerprint, cross.Iteration, meta, body); err != nil {
		t.Fatal(err)
	}
	if err := archive.LinkSessionNote(e.root, e.abs(v), cross.NotePath); err != nil {
		t.Fatal(err)
	}
	e.commit("notes")
	base := git(t, e.root, "rev-parse", "HEAD")
	o := e.opts(true)
	o.Hooks = &Hooks{AfterDelete: func(n int) error { return errors.New("simulated failure") }}
	r := e.run(o)
	if r.Status != StatusFailed {
		t.Fatalf("status %s", r.Status)
	}
	if git(t, e.root, "rev-parse", "HEAD") != base {
		t.Fatal("a failed run committed")
	}
	if out := git(t, e.root, "status", "--porcelain"); out != "" {
		t.Fatalf("a failed run left dirt (relinked note or survivor back-link not restored):\n%s", out)
	}
}

func TestBackLinkDisagreementIsReportedAndKept(t *testing.T) {
	e := newEnv(t, "alpha")
	n1, _ := e.v.WriteSessionRef("alpha", storage.SessionMeta{Date: "2026-12-10", Title: "one", Tag: "implementation"}, "b\n")
	n2, _ := e.v.WriteSessionRef("alpha", storage.SessionMeta{Date: "2026-12-10", Title: "two", Tag: "implementation"}, "b\n")
	e.put(arch{project: "alpha", day: "2026-12-10", session: "s1", at: "2026-12-10T10:00:00Z", content: recs(10), note: n1.NotePath})
	surv := e.put(arch{project: "alpha", day: "2026-12-11", session: "s1", at: "2026-12-11T10:00:00Z", content: recs(30), note: n2.NotePath})
	e.commit("x")
	r := e.run(e.opts(true))
	if r.Status != StatusOK {
		t.Fatal(r.Refusal, r.Error)
	}
	m, _ := archive.ReadManifest(e.abs(surv))
	if m.VaultRelSessionNote != n2.NotePath {
		t.Fatalf("the survivor's own back-link must be kept, got %q", m.VaultRelSessionNote)
	}
	if bl := findSession(t, r, "alpha", "s1").BackLink; !strings.Contains(bl, "DISAGREES") {
		t.Fatalf("back-link report = %q", bl)
	}
}

// A mention that is not the archive: field blocks that victim only.
func TestAmbiguousNoteReferenceKeepsTheVictim(t *testing.T) {
	e := newEnv(t, "alpha")
	vic := e.put(arch{project: "alpha", day: "2026-12-10", session: "s1", at: "2026-12-10T10:00:00Z", content: recs(10)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "s1", at: "2026-12-11T10:00:00Z", content: recs(30)})
	ref, _ := e.v.WriteSessionRef("alpha", storage.SessionMeta{Date: "2026-12-10", Title: "t", Tag: "implementation"}, "b\n")
	b := readFile(t, e.abs(ref.NotePath))
	e.write(ref.NotePath, strings.Replace(b, "---\n", "---\nsee_also: "+filepath.Base(vic)+"\n", 1))
	e.commit("x")
	r := e.run(e.opts(true))
	if r.Status != StatusOK {
		t.Fatal(r.Refusal)
	}
	if v := findSession(t, r, "alpha", "s1").Victims[0]; v.Skip != SkipAmbiguousReference || !e.exists(vic) {
		t.Fatalf("victim = %+v", v)
	}
}

// A9: no code path deletes a .bak. The bytes of every .bak (and a link's target)
// are identical after an apply, and the report lists their classes.
func TestNoBakIsEverDeleted(t *testing.T) {
	e := standard(t)
	dir := "Projects/alpha/transcripts/"
	surv := dir + "2026-12-12-s1.manifest.json"
	// a covered manifest .bak
	m, _ := archive.ReadManifest(e.abs(surv))
	cm := *m
	cm.SourceBytes = int64(len(recs(40)))
	cm.SourceSHA256 = shaHex(recs(40))
	cb, _ := archive.MarshalManifest(&cm)
	e.write(surv+".aaaaaaaaaaaa.bak", string(cb))
	// a vanished manifest .bak
	vm := *m
	vm.SourceBytes, vm.SourceSHA256 = 11, shaHex([]byte("nothing holds this"))
	vb, _ := archive.MarshalManifest(&vm)
	e.write(surv+".bbbbbbbbbbbb.bak", string(vb))
	// a truthful blob .bak
	old := zstBytes(t, recs(15))
	e.write(dir+"2026-12-12-s1.jsonl.zst."+shaHex(old)[:12]+".bak", string(old))
	// a .bak that is a SYMLINK to another project's live archive
	if err := os.Symlink(e.abs("Projects/beta/transcripts/2026-12-11-b1.jsonl.zst"), e.abs(dir+"2026-12-11-s2.jsonl.zst.cccccccccccc.bak")); err != nil {
		t.Fatal(err)
	}
	before := e.snapshot()
	baks := map[string]string{}
	for k, v := range before {
		if strings.HasSuffix(k, ".bak") {
			baks[k] = v
		}
	}
	if len(baks) != 4 {
		t.Fatalf("fixture has %d baks", len(baks))
	}
	r := e.run(e.opts(true))
	if r.Status != StatusOK {
		t.Fatalf("%s %s %s", r.Status, r.Refusal, r.Error)
	}
	after := e.snapshot()
	for k, v := range baks {
		if after[k] != v {
			t.Fatalf("%s changed or was deleted", k)
		}
	}
	if after["Projects/beta/transcripts/2026-12-11-b1.jsonl.zst"] != before["Projects/beta/transcripts/2026-12-11-b1.jsonl.zst"] {
		t.Fatal("the symlink target changed")
	}
	classes := map[string]string{}
	for _, b := range r.Baks {
		classes[filepath.Base(b.Rel)] = b.Class
	}
	if classes["2026-12-12-s1.manifest.json.aaaaaaaaaaaa.bak"] != string(archive.BakCovered) ||
		classes["2026-12-12-s1.manifest.json.bbbbbbbbbbbb.bak"] != string(archive.BakVanished) {
		t.Fatalf("classes = %v", classes)
	}
	// The symlinked .bak is an Unknown, never read through the link.
	found := false
	for _, u := range r.Unknowns {
		if strings.Contains(u, "cccccccccccc.bak") && strings.Contains(u, "not read") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the symlinked .bak must be an Unknowns line: %v", r.Unknowns)
	}
}

// The guard in the one removal function.
func TestRemoveVictimFileGuard(t *testing.T) {
	e := standard(t)
	set := newVictimSet()
	planned := "Projects/alpha/transcripts/2026-12-10-s1.manifest.json"
	set.add(planned, shaHex([]byte(readFile(t, e.abs(planned)))))
	bak := "Projects/alpha/transcripts/2026-12-10-s1.manifest.json.abc.bak"
	e.write(bak, "bak")
	set.add(bak, shaHex([]byte("bak")))
	notVictim := "Projects/alpha/transcripts/2026-12-12-s1.manifest.json"
	// A path that IS planned (with a matching sha) but is not a transcript file.
	e.write("Projects/alpha/sessions/planned-note.md", "note")
	set.add("Projects/alpha/sessions/planned-note.md", shaHex([]byte("note")))
	for name, rel := range map[string]string{"a .bak even when planned": bak, "not in the plan": notVictim, "a note": "Projects/alpha/sessions/x.md", "a planned non-transcript path": "Projects/alpha/sessions/planned-note.md"} {
		before := e.snapshot()
		if err := removeVictimFile(e.root, set, rel, nil); !errors.Is(err, ErrNotAVictim) {
			t.Fatalf("%s: err = %v, want ErrNotAVictim", name, err)
		}
		e.mustEqual(before, e.snapshot())
	}
	// A stale sha is a compare-and-set refusal, not a removal.
	set.add(planned, shaHex([]byte("something else")))
	if err := removeVictimFile(e.root, set, planned, nil); err == nil || !e.exists(planned) {
		t.Fatalf("a stale sha must refuse: %v", err)
	}
}

// guard: fixtures with an empty transcripts dir and other degenerate vaults.
func TestEmptyAndMissingTranscripts(t *testing.T) {
	e := newEnv(t, "alpha")
	if r := e.run(e.opts(true)); r.Status != StatusOK || len(r.Commits) != 0 {
		t.Fatalf("%+v", r)
	}
	if err := os.MkdirAll(e.abs("Projects/alpha/transcripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if r := e.run(e.opts(false)); r.Status != StatusOK {
		t.Fatal(r.Refusal)
	}
}

// A note that names a victim but is not committed and clean cannot be re-pointed
// (the rewrite would be unrecoverable), so the victim is skipped and nothing changes.
func TestUncommittedNoteNamingAVictimSkipsIt(t *testing.T) {
	e := newEnv(t, "alpha")
	v := e.put(arch{project: "alpha", day: "2026-12-10", session: "s1", at: "2026-12-10T10:00:00Z", content: recs(10)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "s1", at: "2026-12-11T10:00:00Z", content: recs(30)})
	e.commit("archives")
	ref, err := e.v.WriteSessionRef("alpha", storage.SessionMeta{Date: "2026-12-10", Title: "n", Tag: "implementation"}, "body\n")
	if err != nil {
		t.Fatal(err)
	}
	meta, body, err := e.v.ReadSession("alpha", ref.Date, ref.Fingerprint, ref.Iteration)
	if err != nil {
		t.Fatal(err)
	}
	meta.Archive = v
	if _, err := e.v.RewriteSession("alpha", ref.Date, ref.Fingerprint, ref.Iteration, meta, body); err != nil {
		t.Fatal(err)
	}
	// The note is deliberately left uncommitted.
	before := e.snapshot()
	r := e.run(e.opts(true))
	if r.Status != StatusOK || len(r.Commits) != 0 {
		t.Fatalf("%s commits=%v", r.Status, r.Commits)
	}
	if got := findSession(t, r, "alpha", "s1").Victims[0].Skip; got != SkipNoteNotCommitted {
		t.Fatalf("skip = %q, want %q", got, SkipNoteNotCommitted)
	}
	e.mustEqual(before, e.snapshot())
}

// v1 scope is exactly codex-raw and claude-code: the default never touches an
// inline or zed archive, and any other --adapter value is refused.
func TestDefaultScopeExcludesOtherAdaptersAndRejectsThem(t *testing.T) {
	e := newEnv(t, "alpha")
	for _, ad := range []string{"inline", "zed"} {
		e.put(arch{project: "alpha", day: "2026-12-10", session: ad + "1", adapter: ad, at: "2026-12-10T10:00:00Z", content: recs(10)})
		e.put(arch{project: "alpha", day: "2026-12-11", session: ad + "1", adapter: ad, at: "2026-12-11T10:00:00Z", content: recs(30)})
	}
	e.put(arch{project: "alpha", day: "2026-12-10", session: "cx", at: "2026-12-10T10:00:00Z", content: recs(10)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "cx", at: "2026-12-11T10:00:00Z", content: recs(30)})
	e.commit("archives")

	r := e.run(e.opts(true)) // no Adapters: the default
	if r.Status != StatusOK || len(r.Commits) != 1 {
		t.Fatalf("%s %v %s", r.Status, r.Commits, r.Refusal)
	}
	for _, ad := range []string{"inline", "zed"} {
		for _, ext := range []string{".manifest.json", ".jsonl.zst"} {
			if !e.exists("Projects/alpha/transcripts/2026-12-10-" + ad + "1" + ext) {
				t.Fatalf("the default scope removed an %s archive", ad)
			}
		}
	}
	if e.exists("Projects/alpha/transcripts/2026-12-10-cx.manifest.json") {
		t.Fatal("the codex-raw victim should have been removed")
	}
	if _, ok := r.Totals.ByAdapter["zed"]; ok {
		t.Fatalf("zed appears in the report: %+v", r.Totals.ByAdapter)
	}
	for _, bad := range []string{"zed", "inline", "nope"} {
		o := e.opts(true)
		o.Adapters = []string{bad}
		before := e.snapshot()
		rr := e.run(o)
		if rr.Status != StatusRefused || !strings.Contains(rr.Refusal, "not supported") {
			t.Fatalf("adapter %q: status %s refusal %q", bad, rr.Status, rr.Refusal)
		}
		e.mustEqual(before, e.snapshot())
	}
}

// A note naming a victim whose rewrite would also normalize prose the relink does
// not own is refused BEFORE the write: the note stays byte-for-byte identical,
// the victim is kept, and the session is reported relink-failed (S1-F3: the
// fixture names the victim, so it passes the compare-and-set and reaches the
// normalization refusal).
func TestRelinkRefusesANormalizingNoteBeforeWritingIt(t *testing.T) {
	e := newEnv(t, "alpha")
	vC := e.put(arch{project: "alpha", day: "2026-12-10", session: "c1", adapter: "claude-code", at: "2026-12-10T10:00:00Z", content: recs(30)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "c1", adapter: "claude-code", at: "2026-12-11T10:00:00Z", content: recs(90)})
	own, err := e.v.WriteSessionRef("alpha", storage.SessionMeta{Date: "2026-12-10", Title: "own", Tag: "implementation", Archive: vC}, "body\n")
	if err != nil {
		t.Fatal(err)
	}
	notePath := e.abs(own.NotePath)
	data, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(data[4:], []byte("\n---\n")) + 4
	raw := append(append(append([]byte{}, data[:i]...), []byte("\nsummary: |+\n  one line\n\n")...), data[i+1:]...)
	if err := os.WriteFile(notePath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	e.commit("normalizing note")

	r := e.run(e.opts(true))
	if r.Status != StatusOK {
		t.Fatalf("%s %s %s", r.Status, r.Refusal, r.Error)
	}
	if got, _ := os.ReadFile(notePath); !bytes.Equal(got, raw) {
		t.Error("the refused note changed on disk")
	}
	if !e.exists(vC) {
		t.Error("the victim was removed although its note could not be relinked")
	}
	cc := findSession(t, r, "alpha", "c1")
	skipped := false
	for _, vp := range cc.Victims {
		if vp.Skip == SkipRelinkFailed {
			skipped = true
		}
	}
	if !skipped {
		t.Errorf("c1 report = %+v, want a %s victim", cc, SkipRelinkFailed)
	}
	if out := git(t, e.root, "status", "--porcelain"); out != "" {
		t.Errorf("the run left the worktree dirty:\n%s", out)
	}
}
