// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package dedupe is the remedy behind `vp archive dedupe`: it removes the older
// archives of a session (the "victims") that the session's newest archive (the
// "survivor") provably covers, and nothing else.
//
// # What it never does
//
//   - It deletes only on proof. internal/archive.ProveSession hashes both blobs;
//     a victim is a candidate only if it is the survivor's duplicate or a proven
//     byte prefix of it.
//   - It never deletes an untracked or locally modified file, a signed archive, an
//     orphan blob, a .bak, or anything reached through a symlink. Every removal
//     goes through removeVictimFile, and TestRemovalCensus fails if any other
//     removal primitive appears in this package's code.
//   - It never deletes a victim whose committed bytes exist only in this clone's
//     git history, unless --allow-local-history says so.
//   - It never pushes and never commits anything but removals.
//
// # Order (one run)
//
//  1. Preflight (no writes): git enabled, own repository, identity, no pending
//     departure or lifecycle marker, no merge/cherry-pick/revert/rebase, no
//     unmerged index, touched paths direct and clean, commit lock free.
//  2. Plan (read-only): scan, prove, git state, remote gate, a strict vault-wide
//     note scan that fails closed.
//  3. Apply: relink notes (compare-and-set), set survivor back-links, then per
//     project delete the blobs then the manifests, re-check each survivor under
//     its lock, and make ONE commit through storage.CommitRemovals. Any failure
//     BEFORE the commit restores every deletion from HEAD.
//  4. After the commit, with every lock released, re-prove each survivor under its
//     lock. If coverage was lost, the run STOPS: non-zero, status coverage-lost,
//     the removal commit, every path and the exact recovery command. It makes no
//     automatic restore and commits nothing further.
//
// # The residual window (documented, not closed)
//
// ADR-003 forbids a per-path lock holder from waiting on the vault root key, so
// the survivor lock cannot be held across the commit. A compaction capture can
// therefore replace a survivor between the last pre-commit check and the commit.
// The post-commit re-prove detects that. The remote-reachability gate makes it
// lossless: every removed victim's bytes are in REMOTE history (unless the
// operator passed --allow-local-history). A crash between the commit and the
// re-prove leaves the same state with nothing to report it: the bytes are safe in
// remote history, the run simply could not say so. Re-running `vp archive dedupe`
// does not detect it (there is no victim left to see); `git log` shows the commit.
package dedupe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultfs"
)

// Hooks are test seams, all nil in production.
type Hooks struct {
	// BeforeDelete runs immediately before a victim file's direct-path check.
	BeforeDelete func(rel string)
	// AfterDelete runs after the n-th deletion of a project (1-based); an error it
	// returns fails the run at that point.
	AfterDelete func(n int) error
	// AfterRecheck runs after the pre-commit survivor re-check passed and before
	// CommitRemovals: the window a capture can slip into.
	AfterRecheck func(project string)
	// AfterBackLink runs right after a survivor's back-link write returned (its stamp
	// already taken under the manifest lock): the window a capture can slip into
	// before a later pre-commit failure rolls the back-link back.
	AfterBackLink func(sessionID string)
	// AfterCommit runs after the removal commit and before the post-commit re-prove.
	AfterCommit func(project string)
}

// SupportedAdapters is the v1 scope, and the default when Options.Adapters is empty.
func SupportedAdapters() []string {
	return []string{archive.CodexRawAdapterName, archive.ClaudeCodeAdapterName}
}

// resolveAdapters returns the adapters a run covers, or an error naming an
// unsupported one.
func resolveAdapters(in []string) ([]string, error) {
	if len(in) == 0 {
		return SupportedAdapters(), nil
	}
	for _, a := range in {
		if !contains(SupportedAdapters(), a) {
			return nil, fmt.Errorf("adapter %q is not supported by archive dedupe v1 (supported: %s)", a, strings.Join(SupportedAdapters(), ", "))
		}
	}
	return in, nil
}

// Options configures a run.
type Options struct {
	VaultRoot string
	// Projects limits the run to these slugs; empty means every project.
	Projects []string
	// Adapters limits the run to these adapters; empty means ALL SUPPORTED adapters
	// (SupportedAdapters). A value outside that set is refused: v1 cleans only the
	// adapters whose duplicate archives were proven out (the inline and zed adapters
	// are not in scope).
	Adapters []string
	// Apply executes the plan. Without it the run only reports.
	Apply bool
	// AllowLocalHistory makes victims whose history is local-only eligible.
	AllowLocalHistory bool
	Hooks             *Hooks
}

func (o Options) hook() *Hooks {
	if o.Hooks == nil {
		return &Hooks{}
	}
	return o.Hooks
}

type victimPlan struct {
	entry    *archive.Entry
	proof    archive.VictimProof
	rep      *VictimReport
	manifest string // rel
	blob     string // rel
	mSHA     string // sha256 of the manifest file's bytes
	bSHA     string // sha256 of the blob file's bytes
	claim    archive.Claim
}

type sessionPlan struct {
	project  string
	group    *archive.SessionGroup
	rep      *SessionReport
	survivor string // rel manifest
	surBlob  string // rel blob
	victims  []*victimPlan
	backlink string // note rel to set on the survivor, "" none
	stamp    archive.SurvivorStamp

	// What the relink step actually wrote, so the commit carries it and a failure
	// restores it. A note is committed with the project of the SESSION whose victim it
	// pointed at (the project that owns the removal commit), even when the note lives
	// in another project.
	notesTouched []string              // vault-relative notes re-pointed to the survivor
	noteSHA      map[string]string     // sha256 of each re-pointed note as our write left it
	blTouched    bool                  // the survivor manifest gained a back-link
	blStamp      archive.SurvivorStamp // the manifest as our back-link write left it, stamped under its lock
}

// edits are the modified (never removed) paths this session's removal commit carries.
// Each maps to the sha256 of the bytes our own write left, which the commit helper
// verifies before staging and again in HEAD.
func (s *sessionPlan) edits() map[string]string {
	out := map[string]string{}
	for _, n := range s.notesTouched {
		out[n] = s.noteSHA[n]
	}
	if s.blTouched {
		out[s.survivor] = s.blStamp.FileSHA256
	}
	return out
}

// restoreTouched puts the notes the relink step re-pointed back to HEAD, and the
// survivor manifest too unless it has been replaced since (a compaction capture's
// manifest must never be rolled back).
func restoreTouched(root string, sp *sessionPlan) error {
	paths := append([]string(nil), sp.notesTouched...)
	if sp.blTouched {
		if cur, err := archive.ReadSurvivorStamp(root, sp.group.Survivor().ManifestPath); err == nil && cur == sp.blStamp {
			paths = append(paths, sp.survivor)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	if err := storage.RestoreDedupeVictimsFromHEAD(root, paths); err != nil {
		return err
	}
	sp.notesTouched, sp.blTouched = nil, false
	return nil
}

func (s *sessionPlan) eligible() []*victimPlan {
	var out []*victimPlan
	for _, v := range s.victims {
		if v.rep.Eligible {
			out = append(out, v)
		}
	}
	return out
}

type projectPlan struct {
	name     string
	rep      *ProjectReport
	sessions []*sessionPlan
}

// Run plans, and (with Apply) executes, a cleanup. It always returns a report; a
// failure is the report's Status.
func Run(ctx context.Context, o Options) *Report {
	if ctx == nil {
		ctx = context.Background()
	}
	r := &Report{Vault: o.VaultRoot, Apply: o.Apply, Status: StatusOK, AllowLocalHistory: o.AllowLocalHistory}
	r.Remote.Remotes = []string{}
	root := o.VaultRoot
	adapters, aerr := resolveAdapters(o.Adapters)
	if aerr != nil {
		return refuse(r, aerr)
	}
	o.Adapters = adapters

	// The repository-level refusals, before reading anything else.
	if err := storage.PreflightDedupe(root, storage.DedupePreflightInput{}); err != nil {
		return refuse(r, err)
	}
	v := storage.NewVault(root)
	pl, err := buildPlan(ctx, o, v, r)
	if err != nil {
		r.finalizeTotals()
		return refuse(r, err)
	}
	r.finalizeTotals()

	// The preflight again with the exact set of paths this run will touch.
	var files, notes []string
	for _, pp := range pl {
		for _, sp := range pp.sessions {
			el := sp.eligible()
			if len(el) == 0 {
				continue
			}
			files = append(files, sp.survivor, sp.surBlob)
			for _, vp := range el {
				files = append(files, vp.manifest, vp.blob)
			}
			for _, rl := range sp.rep.Relinks {
				notes = append(notes, rl.NoteRel)
			}
		}
	}
	if err := storage.PreflightDedupe(root, storage.DedupePreflightInput{Files: files, Notes: notes}); err != nil {
		return refuse(r, err)
	}
	if !o.Apply {
		return r
	}
	applyPlan(ctx, o, v, pl, r)
	r.finalizeTotals()
	return r
}

func refuse(r *Report, err error) *Report {
	r.Status = StatusRefused
	r.Refusal = err.Error()
	return r
}

// checkDirectDir refuses a directory reached through a symlink. It probes a name
// that does not exist inside rel so the component walk names a symlinked
// directory without refusing a directory for not being a regular file.
func checkDirectDir(root, rel string) error {
	return vaultfs.CheckDirectPath(root, rel+"/.dedupe-probe")
}

func relOf(root, abs string) string { return archive.VaultRelPath(root, abs) }

func fileSHA256(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func buildPlan(ctx context.Context, o Options, v *storage.Vault, r *Report) ([]*projectPlan, error) {
	root := o.VaultRoot
	presences, err := v.ListAllProjects()
	if err != nil {
		return nil, fmt.Errorf("enumerate projects: %w", err)
	}
	var selected []string
	have := map[string]bool{}
	for _, p := range presences {
		have[p.Slug] = p.InProjects
		if !p.InProjects {
			continue
		}
		if len(o.Projects) == 0 || contains(o.Projects, p.Slug) {
			selected = append(selected, p.Slug)
		}
	}
	for _, want := range o.Projects {
		if !have[want] {
			return nil, fmt.Errorf("project %q has no Projects/ directory in this vault", want)
		}
	}
	sort.Strings(selected)

	var plans []*projectPlan
	for _, name := range selected {
		pp := &projectPlan{name: name}
		rep := ProjectReport{Project: name, Sessions: []SessionReport{}}
		pp.rep = &rep
		plans = append(plans, pp)
		planProject(ctx, o, root, pp, r)
	}

	// Git state of every file a candidate would touch.
	var gitFiles []string
	for _, pp := range plans {
		for _, sp := range pp.sessions {
			if sp.rep.Skip != "" {
				continue
			}
			gitFiles = append(gitFiles, sp.survivor, sp.surBlob)
			for _, vp := range sp.victims {
				if vp.proof.Class.Candidate() {
					gitFiles = append(gitFiles, vp.manifest, vp.blob)
				}
			}
		}
	}
	states := map[string]storage.FileGitState{}
	if len(gitFiles) > 0 {
		if states, err = storage.GitTrackedClean(root, gitFiles); err != nil {
			return nil, err
		}
	}
	for _, pp := range plans {
		for _, sp := range pp.sessions {
			if sp.rep.Skip != "" {
				continue
			}
			surOK := states[sp.survivor].Clean && states[sp.surBlob].Clean
			for _, vp := range sp.victims {
				if !vp.proof.Class.Candidate() {
					continue
				}
				ms, bs := states[vp.manifest], states[vp.blob]
				vp.rep.Tracked = ms.Tracked && bs.Tracked
				vp.rep.Clean = ms.Clean && bs.Clean
				switch {
				case !surOK:
					vp.rep.Skip = SkipSurvivorNotCommitted
					vp.rep.Detail = "the survivor is not committed and clean; run `vp vault tidy`, then re-run"
				case !vp.rep.Tracked || !vp.rep.Clean:
					vp.rep.Skip = SkipVictimNotCommitted
					vp.rep.Detail = "git cannot restore it (untracked or modified)"
				default:
					vp.rep.Eligible = true
				}
			}
			if !surOK {
				sp.rep.Skip, sp.rep.Detail = SkipSurvivorNotCommitted, "the survivor is not committed and clean"
			}
		}
	}

	// The remote gate, for victims still eligible.
	var gateFiles []string
	for _, pp := range plans {
		for _, sp := range pp.sessions {
			for _, vp := range sp.eligible() {
				gateFiles = append(gateFiles, vp.manifest, vp.blob)
			}
		}
	}
	if len(gateFiles) > 0 {
		gate, gerr := storage.CheckRemoteRecoverability(root, gateFiles)
		if gerr != nil {
			return nil, fmt.Errorf("remote-reachability gate: %w", gerr)
		}
		r.Remote.Branch = gate.Branch
		r.Remote.Remotes = append(r.Remote.Remotes[:0], gate.Remotes...)
		for _, pp := range plans {
			for _, sp := range pp.sessions {
				applyGate(o, gate, sp)
			}
		}
	}

	// The strict, vault-wide note scan: a note in ANY project may name a victim.
	var names []string
	byName := map[string]*victimPlan{}
	sessOf := map[string]*sessionPlan{}
	for _, pp := range plans {
		for _, sp := range pp.sessions {
			for _, vp := range sp.eligible() {
				names = append(names, vp.manifest)
				byName[vp.manifest] = vp
				sessOf[vp.manifest] = sp
			}
		}
	}
	if len(names) > 0 {
		refs, serr := scanAllNotes(v, presences, names)
		if serr != nil {
			return nil, fmt.Errorf("vault-wide session-note scan (fail-closed): %w", serr)
		}
		var noteRels []string
		for _, ref := range refs {
			vp := byName[ref.Mentioned]
			sp := sessOf[ref.Mentioned]
			if vp == nil || sp == nil {
				continue
			}
			if !ref.Exact {
				vp.rep.Eligible = false
				vp.rep.Skip = SkipAmbiguousReference
				vp.rep.Detail = fmt.Sprintf("note %s mentions it without naming it in archive:", ref.NoteRel)
				continue
			}
			sp.rep.Relinks = append(sp.rep.Relinks, RelinkReport{Project: ref.Project, NoteRel: ref.NoteRel, From: ref.ArchiveRel, To: sp.survivor})
			noteRels = append(noteRels, ref.NoteRel)
		}
		if len(noteRels) > 0 {
			nstates, nerr := storage.GitTrackedClean(root, noteRels)
			if nerr != nil {
				return nil, nerr
			}
			for _, pp := range plans {
				for _, sp := range pp.sessions {
					for _, rl := range sp.rep.Relinks {
						if st := nstates[rl.NoteRel]; !st.Tracked || !st.Clean {
							for _, vp := range sp.victims {
								if vp.manifest == rl.From && vp.rep.Eligible {
									vp.rep.Eligible = false
									vp.rep.Skip = SkipNoteNotCommitted
									vp.rep.Detail = fmt.Sprintf("note %s is not committed and clean", rl.NoteRel)
								}
							}
						}
					}
				}
			}
		}
	}
	// A relink belongs to a victim that is still eligible.
	for _, pp := range plans {
		for _, sp := range pp.sessions {
			keep := sp.rep.Relinks[:0]
			for _, rl := range sp.rep.Relinks {
				for _, vp := range sp.victims {
					if vp.manifest == rl.From && vp.rep.Eligible {
						keep = append(keep, rl)
						break
					}
				}
			}
			sp.rep.Relinks = keep
			planBackLink(root, sp)
		}
	}
	for _, pp := range plans {
		for _, sp := range pp.sessions {
			pp.rep.Sessions = append(pp.rep.Sessions, *sp.rep)
		}
		r.Projects = append(r.Projects, *pp.rep)
	}
	// The plans hold pointers into reports that were copied: re-point them.
	for pi, pp := range plans {
		for si, sp := range pp.sessions {
			sp.rep = &r.Projects[pi].Sessions[si]
			for vi, vp := range sp.victims {
				vp.rep = &sp.rep.Victims[vi]
			}
		}
	}
	return plans, nil
}

func scanAllNotes(v *storage.Vault, presences []storage.ProjectPresence, names []string) ([]storage.ArchiveReference, error) {
	var all []storage.ArchiveReference
	for _, p := range presences {
		if !p.InProjects {
			continue
		}
		refs, err := v.ScanArchiveReferences(p.Slug, names)
		if err != nil {
			return nil, fmt.Errorf("project %s: %w", p.Slug, err)
		}
		all = append(all, refs...)
	}
	return all, nil
}

// planProject scans one project's transcripts, proves every multi-archive
// session and fills pp.
func planProject(ctx context.Context, o Options, root string, pp *projectPlan, r *Report) {
	tdirRel := "Projects/" + pp.name + "/transcripts"
	if err := checkDirectDir(root, tdirRel); err != nil {
		pp.rep.Skip, pp.rep.Detail = SkipIndirectPath, err.Error()
		return
	}
	scan, err := archive.ScanTranscripts(filepath.Join(root, filepath.FromSlash(tdirRel)))
	if err != nil {
		pp.rep.Skip, pp.rep.Detail = SkipUnreadableManifest, err.Error()
		r.Unknowns = append(r.Unknowns, fmt.Sprintf("%s: %v", pp.name, err))
		return
	}
	failBy := map[string][]archive.ScanFailure{}
	var unattributed []archive.ScanFailure
	for _, f := range scan.Failures {
		r.Unknowns = append(r.Unknowns, fmt.Sprintf("%s: unreadable manifest %s: %s", pp.name, relOf(root, f.Path), f.Reason))
		if f.SessionID == "" {
			unattributed = append(unattributed, f)
			continue
		}
		failBy[f.SessionID] = append(failBy[f.SessionID], f)
	}

	baks := archive.ClassifyBaks(ctx, root, scan, nil)
	for _, b := range baks.Reports {
		r.Baks = append(r.Baks, BakLine{Rel: b.Rel, Kind: b.Kind, Class: string(b.Class), Bytes: b.Bytes, Session: b.Session, Detail: b.Detail})
	}
	for _, u := range baks.Unknowns {
		r.Unknowns = append(r.Unknowns, pp.name+": "+u)
	}

	if len(unattributed) > 0 {
		pp.rep.Skip = SkipUnreadableManifest
		pp.rep.Detail = fmt.Sprintf("%d manifest(s) cannot be attributed to a session (first: %s)", len(unattributed), relOf(root, unattributed[0].Path))
		return
	}

	for _, g := range archive.GroupSessions(scan) {
		if len(g.Entries) < 2 {
			continue
		}
		if len(o.Adapters) > 0 && !contains(o.Adapters, g.Adapter) {
			continue
		}
		surv := g.Survivor()
		sp := &sessionPlan{project: pp.name, group: g, survivor: relOf(root, surv.ManifestPath), surBlob: relOf(root, surv.ArchivePath)}
		sp.rep = &SessionReport{Adapter: g.Adapter, SessionID: g.SessionID, SurvivorRel: sp.survivor, Victims: []VictimReport{}}
		pp.sessions = append(pp.sessions, sp)
		for _, e := range g.Victims() {
			vp := &victimPlan{entry: e, manifest: relOf(root, e.ManifestPath), blob: relOf(root, e.ArchivePath), claim: archive.ClaimOf(e.Manifest)}
			vp.rep = &VictimReport{ManifestRel: vp.manifest, BlobRel: vp.blob, SourceBytes: e.Manifest.SourceBytes, SHA256: e.Manifest.SourceSHA256}
			sp.victims = append(sp.victims, vp)
		}
		syncVictimReports(sp)

		if fs := failBy[g.SessionID]; len(fs) > 0 {
			sp.rep.Skip, sp.rep.Detail = SkipUnreadableManifest, relOf(root, fs[0].Path)+": "+fs[0].Reason
			markVictims(sp, SkipUnreadableManifest, sp.rep.Detail)
			continue
		}
		// Every file of the session must be reached directly BEFORE anything reads
		// or removes it.
		var indirect error
		for _, e := range g.Entries {
			for _, p := range []string{relOf(root, e.ManifestPath), relOf(root, e.ArchivePath), relOf(root, archive.SignaturePath(e.ManifestPath))} {
				if err := vaultfs.CheckDirectPath(root, p); err != nil {
					indirect = err
					break
				}
			}
			if indirect != nil {
				break
			}
		}
		if indirect != nil {
			sp.rep.Skip, sp.rep.Detail = SkipIndirectPath, indirect.Error()
			markVictims(sp, SkipIndirectPath, sp.rep.Detail)
			continue
		}

		proof := archive.ProveSession(ctx, g, nil, nil)
		switch proof.Block {
		case archive.BlockSurvivorUnverified:
			sp.rep.Skip, sp.rep.Detail = SkipSurvivorUnverified, proof.BlockWhy
			markVictims(sp, SkipSurvivorUnverified, proof.BlockWhy)
			continue
		case archive.BlockUnproven:
			sp.rep.Skip, sp.rep.Detail = SkipUnproven, proof.BlockWhy
			markVictims(sp, SkipUnproven, proof.BlockWhy)
			r.Unknowns = append(r.Unknowns, fmt.Sprintf("%s: session %s unproven: %s", pp.name, g.SessionID, proof.BlockWhy))
			continue
		}
		for i, vproof := range proof.Victims {
			vp := sp.victims[i]
			vp.proof = vproof
			vp.rep.Class = string(vproof.Class)
			vp.rep.BlobBytes = vproof.BlobBytes
			if !vproof.Class.Candidate() {
				vp.rep.Skip = "class:" + string(vproof.Class)
				vp.rep.Detail = vproof.Reason
				continue
			}
			var herr1, herr2 error
			vp.mSHA, herr1 = fileSHA256(vp.entry.ManifestPath)
			vp.bSHA, herr2 = fileSHA256(vp.entry.ArchivePath)
			if herr1 != nil || herr2 != nil {
				vp.rep.Skip, vp.rep.Detail = SkipUnproven, fmt.Sprintf("cannot hash for the compare-and-set: %v %v", herr1, herr2)
				r.Unknowns = append(r.Unknowns, fmt.Sprintf("%s: %s: %s", pp.name, vp.manifest, vp.rep.Detail))
			}
		}
		if st, serr := archive.StampOf(surv.ManifestPath); serr == nil {
			sp.stamp = st
		}
	}
	sort.Slice(pp.sessions, func(i, j int) bool {
		a, b := pp.sessions[i].group, pp.sessions[j].group
		if a.Adapter != b.Adapter {
			return a.Adapter < b.Adapter
		}
		return a.SessionID < b.SessionID
	})
}

// syncVictimReports gives each victim report its slot in the session report, in
// order, so the plan's pointers can be re-pointed after the reports are copied.
func syncVictimReports(sp *sessionPlan) {
	sp.rep.Victims = sp.rep.Victims[:0]
	for _, vp := range sp.victims {
		sp.rep.Victims = append(sp.rep.Victims, *vp.rep)
	}
	for i, vp := range sp.victims {
		vp.rep = &sp.rep.Victims[i]
	}
}

func markVictims(sp *sessionPlan, reason, detail string) {
	for _, vp := range sp.victims {
		vp.rep.Skip, vp.rep.Detail = reason, detail
		if st, err := os.Stat(vp.entry.ArchivePath); err == nil {
			vp.rep.BlobBytes = st.Size()
		}
	}
}

// applyGate sets each eligible victim's history label and skips the ones the
// remote gate refuses.
func applyGate(o Options, gate storage.RemoteGate, sp *sessionPlan) {
	var labels []string
	for _, vp := range sp.victims {
		if !vp.rep.Eligible {
			continue
		}
		worst := storage.HistoryRemoteRecoverable
		detail := ""
		rank := map[storage.RemoteHistory]int{
			storage.HistoryRemoteRecoverable: 0, storage.HistoryLocalOnly: 1, storage.HistoryRemoteAhead: 2, storage.HistoryUnverified: 3,
		}
		for _, rel := range []string{vp.manifest, vp.blob} {
			fr := gate.Files[rel]
			if rank[fr.Status] > rank[worst] {
				worst = fr.Status
				detail = fr.Detail
			}
		}
		switch worst {
		case storage.HistoryRemoteRecoverable:
			vp.rep.History = "recoverable: " + strings.Join(gate.Remotes, ", ")
		case storage.HistoryLocalOnly:
			if detail == "" {
				detail = "not on every remote's live tip"
			}
			vp.rep.History = "LOCAL-ONLY (" + detail + ")"
			if !o.AllowLocalHistory {
				vp.rep.Eligible = false
				vp.rep.Skip = SkipLocalHistoryOnly
				vp.rep.Detail = detail + "; its bytes would exist only in this clone's history (--allow-local-history accepts that)"
			}
		case storage.HistoryRemoteAhead:
			vp.rep.Eligible = false
			vp.rep.Skip, vp.rep.Detail = SkipRemoteAhead, detail
		default:
			vp.rep.Eligible = false
			vp.rep.Skip, vp.rep.Detail = SkipRemoteUnverified, detail
		}
		if vp.rep.History != "" {
			labels = append(labels, vp.rep.History)
		}
	}
	sp.rep.Recoverable = strings.Join(uniqueStrings(labels), "; ")
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// planBackLink decides what happens to the survivor's vault_rel_session_note.
func planBackLink(root string, sp *sessionPlan) {
	el := sp.eligible()
	if len(el) == 0 {
		return
	}
	named := map[string]bool{}
	for _, vp := range el {
		if n := vp.entry.Manifest.VaultRelSessionNote; n != "" {
			named[n] = true
		}
	}
	for _, rl := range sp.rep.Relinks {
		named[rl.NoteRel] = true
	}
	var list []string
	for n := range named {
		list = append(list, n)
	}
	sort.Strings(list)
	cur := sp.group.Survivor().Manifest.VaultRelSessionNote
	switch {
	case cur == "" && len(list) == 1:
		if err := vaultfs.CheckDirectPath(root, list[0]); err != nil {
			sp.rep.BackLink = "NOT SET: " + err.Error()
		} else if _, serr := os.Stat(filepath.Join(root, filepath.FromSlash(list[0]))); serr != nil {
			sp.rep.BackLink = "NOT SET: the note " + list[0] + " does not exist"
		} else {
			sp.backlink = list[0]
			sp.rep.BackLink = "set to " + list[0]
		}
	case cur == "" && len(list) > 1:
		sp.rep.BackLink = "NOT SET: the victims name " + fmt.Sprint(len(list)) + " different notes (" + strings.Join(list, ", ") + ")"
	case cur != "":
		var others []string
		for _, n := range list {
			if n != cur {
				others = append(others, n)
			}
		}
		if len(others) > 0 {
			sp.rep.BackLink = "kept " + cur + "; DISAGREES with the victims' " + strings.Join(others, ", ")
		}
	}
}

// ---- apply ----

func applyPlan(ctx context.Context, o Options, v *storage.Vault, pl []*projectPlan, r *Report) {
	root := o.VaultRoot
	h := o.hook()

	// 1. Relink notes and set back-links for every eligible session.
	for _, pp := range pl {
		for _, sp := range pp.sessions {
			if len(sp.eligible()) == 0 {
				continue
			}
			if !relinkSession(root, v, sp, h) {
				continue
			}
		}
	}

	// 2. A note must not still name a victim: re-scan, vault-wide, fail closed.
	var names []string
	for _, pp := range pl {
		for _, sp := range pp.sessions {
			for _, vp := range sp.eligible() {
				names = append(names, vp.manifest)
			}
		}
	}
	if len(names) > 0 {
		presences, err := v.ListAllProjects()
		var refs []storage.ArchiveReference
		if err == nil {
			refs, err = scanAllNotes(v, presences, names)
		}
		if err != nil {
			r.Status, r.Error = StatusFailed, "re-scan of session notes after the relinks (fail-closed): "+err.Error()
			restoreAll(root, pl, r)
			return
		}
		named := map[string]string{}
		for _, ref := range refs {
			named[ref.Mentioned] = ref.NoteRel
		}
		for _, pp := range pl {
			for _, sp := range pp.sessions {
				for _, vp := range sp.eligible() {
					if note, bad := named[vp.manifest]; bad {
						vp.rep.Eligible = false
						vp.rep.Skip, vp.rep.Detail = SkipNamedByNote, "note "+note+" still names it after the relink"
					}
				}
			}
		}
	}

	// 3. Per project: delete, re-check, commit, re-prove.
	stop := false
	for _, pp := range pl {
		if stop {
			if pp.rep != nil {
				idx := indexOfProject(r, pp.name)
				if idx >= 0 && hasEligible(pp) {
					r.Projects[idx].Skip, r.Projects[idx].Detail = "not-attempted", "an earlier project stopped the run"
				}
			}
			restoreProject(root, pp, r)
			continue
		}
		if !applyProject(ctx, o, h, root, pp, r) {
			stop = true
		}
	}
}

func restoreProject(root string, pp *projectPlan, r *Report) {
	for _, sp := range pp.sessions {
		if err := restoreTouched(root, sp); err != nil {
			r.Error = strings.TrimPrefix(r.Error+"; "+err.Error(), "; ")
		}
	}
}

func restoreAll(root string, pl []*projectPlan, r *Report) {
	for _, pp := range pl {
		restoreProject(root, pp, r)
	}
}

func indexOfProject(r *Report, name string) int {
	for i := range r.Projects {
		if r.Projects[i].Project == name {
			return i
		}
	}
	return -1
}

func hasEligible(pp *projectPlan) bool {
	for _, sp := range pp.sessions {
		if len(sp.eligible()) > 0 {
			return true
		}
	}
	return false
}

// relinkSession re-points every note naming an eligible victim and sets the
// survivor's back-link. It returns false (and un-eligibles the session) if a
// step cannot be completed: nothing has been deleted yet.
func relinkSession(root string, v *storage.Vault, sp *sessionPlan, h *Hooks) bool {
	fail := func(reason, detail string) bool {
		for _, vp := range sp.victims {
			if vp.rep.Eligible {
				vp.rep.Eligible = false
				vp.rep.Skip, vp.rep.Detail = reason, detail
			}
		}
		return false
	}
	for i, rl := range sp.rep.Relinks {
		changed, err := v.RelinkArchive(rl.Project, rl.NoteRel, rl.From, rl.To)
		if err != nil {
			_ = restoreTouched(root, sp)
			return fail(SkipRelinkFailed, err.Error())
		}
		if changed {
			sum, herr := fileSHA256(filepath.Join(root, filepath.FromSlash(rl.NoteRel)))
			if herr != nil {
				_ = restoreTouched(root, sp)
				return fail(SkipRelinkFailed, "hash re-pointed note: "+herr.Error())
			}
			if sp.noteSHA == nil {
				sp.noteSHA = map[string]string{}
			}
			sp.noteSHA[rl.NoteRel] = sum
			sp.notesTouched = append(sp.notesTouched, rl.NoteRel)
		}
		sp.rep.Relinks[i].Done = true
	}
	if sp.backlink != "" {
		st, err := archive.LinkSessionNoteStamped(root, sp.group.Survivor().ManifestPath, sp.backlink)
		if err != nil {
			_ = restoreTouched(root, sp)
			return fail(SkipBacklinkFailed, err.Error())
		}
		// The stamp of OUR write, taken under the manifest lock that spanned it. It is
		// both the pre-commit recheck reference and the only version a rollback may
		// restore over.
		sp.stamp, sp.blStamp, sp.blTouched = st, st, true
		if h.AfterBackLink != nil {
			h.AfterBackLink(sp.group.SessionID)
		}
	}
	return true
}

// applyProject removes, commits and re-proves one project. It returns false when
// the run must stop (a failure, or lost coverage).
func applyProject(ctx context.Context, o Options, h *Hooks, root string, pp *projectPlan, r *Report) bool {
	set := newVictimSet()
	type removal struct {
		sp *sessionPlan
		vp *victimPlan
	}
	var plan []removal
	for _, sp := range pp.sessions {
		for _, vp := range sp.eligible() {
			set.add(vp.blob, vp.bSHA)
			set.add(vp.manifest, vp.mSHA)
			plan = append(plan, removal{sp, vp})
		}
	}
	// Sessions whose relink landed but that have nothing left to remove (a later
	// check made every victim ineligible): put their edits back.
	for _, sp := range pp.sessions {
		if len(sp.eligible()) == 0 {
			if err := restoreTouched(root, sp); err != nil {
				r.Status, r.Error = StatusFailed, err.Error()
				return false
			}
		}
	}
	if len(plan) == 0 {
		return true
	}

	var deleted []string
	restore := func(paths []string) error { return storage.RestoreDedupeVictimsFromHEAD(root, paths) }
	failRun := func(err error) bool {
		if rerr := restore(deleted); rerr != nil {
			err = fmt.Errorf("%w; %v", err, rerr)
		}
		for _, sp := range pp.sessions {
			if rerr := restoreTouched(root, sp); rerr != nil {
				err = fmt.Errorf("%w; %v", err, rerr)
			}
		}
		r.Status, r.Error = StatusFailed, err.Error()
		return false
	}

	n := 0
	for _, rm := range plan {
		// The blob first, then the manifest: a crash leaves a manifest without its
		// blob (a state Create and the audit already handle), never an orphan blob.
		for _, rel := range []string{rm.vp.blob, rm.vp.manifest} {
			if err := removeVictimFile(root, set, rel, h.BeforeDelete); err != nil {
				if errors.Is(err, vaultfs.ErrIndirectPath) {
					return failRun(fmt.Errorf("%s: %w (a path was swapped for a link after the plan was made)", rel, err))
				}
				return failRun(err)
			}
			deleted = append(deleted, rel)
			n++
			if h.AfterDelete != nil {
				if err := h.AfterDelete(n); err != nil {
					return failRun(err)
				}
			}
		}
	}

	// Pre-commit re-check of each survivor, under its lock. An early exit only: it
	// is not the safety guarantee (the post-commit re-prove is).
	changed := map[*sessionPlan]bool{}
	for _, sp := range pp.sessions {
		if len(sp.eligible()) == 0 {
			continue
		}
		cur, err := archive.ReadSurvivorStamp(root, sp.group.Survivor().ManifestPath)
		if err != nil || cur != sp.stamp {
			changed[sp] = true
		}
	}
	if len(changed) > 0 {
		var back []string
		for _, rm := range plan {
			if changed[rm.sp] {
				back = append(back, rm.vp.blob, rm.vp.manifest)
				rm.vp.rep.Eligible = false
				rm.vp.rep.Skip, rm.vp.rep.Detail = SkipSurvivorChanged, "the survivor was replaced after the plan was made"
			}
		}
		if err := restore(back); err != nil {
			return failRun(err)
		}
		deleted = subtract(deleted, back)
		for sp := range changed {
			if err := restoreTouched(root, sp); err != nil {
				return failRun(err)
			}
		}
	}
	if h.AfterRecheck != nil {
		h.AfterRecheck(pp.name)
	}
	if len(deleted) == 0 {
		return true
	}

	edits := map[string]string{}
	for _, sp := range pp.sessions {
		if len(sp.eligible()) > 0 {
			for k, v := range sp.edits() {
				edits[k] = v
			}
		}
	}
	res, err := storage.CommitRemovalsWithEdits(root, commitMessage(pp, plan2sessions(plan, func(x removal) (*sessionPlan, *victimPlan) { return x.sp, x.vp }), changed), deleted, edits)
	var partial error
	landed := deleted
	var wrongEdits *storage.EditsLeftWrongInHEADError
	if err != nil && errors.As(err, &wrongEdits) {
		// The commit landed; an edit's bytes in HEAD are not what we wrote. Never
		// silent: report it, still re-prove coverage below.
		partial = fmt.Errorf("PARTIAL: commit %s landed but HEAD does not hold the expected content of %s; inspect with git show and re-run: %w",
			wrongEdits.SHA, strings.Join(wrongEdits.Paths, ", "), err)
		err = nil
	}
	if err != nil {
		var left *storage.RemovalsLeftInHEADError
		if !errors.As(err, &left) {
			return failRun(err)
		}
		if rerr := restore(left.Paths); rerr != nil {
			return failRun(fmt.Errorf("%w; %v", err, rerr))
		}
		landed = subtract(deleted, left.Paths)
		deleted = landed
		partial = fmt.Errorf("PARTIAL: commit %s landed and removes %s but left %s in HEAD (restored); re-run to finish: %w",
			left.SHA, strings.Join(landed, ", "), strings.Join(left.Paths, ", "), err)
	}
	if res == nil || res.CommitSHA == "" {
		return true
	}
	sha, serr := storage.FullSHA(root, res.CommitSHA)
	if serr != nil {
		sha = res.CommitSHA
	}
	if idx := indexOfProject(r, pp.name); idx >= 0 {
		r.Projects[idx].Commit = sha
	}
	r.Commits = append(r.Commits, sha)
	landedSet := map[string]bool{}
	for _, p := range landed {
		landedSet[p] = true
	}
	for _, rm := range plan {
		if landedSet[rm.vp.blob] && landedSet[rm.vp.manifest] {
			rm.vp.rep.Removed = true
		}
	}
	if h.AfterCommit != nil {
		h.AfterCommit(pp.name)
	}

	// Post-commit re-prove, every lock released, each survivor under its own lock.
	lost := &CoverageLost{Project: pp.name, RemovalCommit: sha}
	for _, sp := range pp.sessions {
		var claims []archive.Claim
		var paths []string
		for _, vp := range sp.eligible() {
			if vp.rep.Removed {
				claims = append(claims, vp.claim)
				paths = append(paths, vp.blob, vp.manifest)
			}
		}
		if len(claims) == 0 {
			continue
		}
		chk, perr := archive.ReproveCoverage(ctx, root, sp.group.Survivor().ManifestPath, claims)
		why := chk.Why
		if perr != nil {
			why = "could not re-prove: " + perr.Error()
		}
		if perr == nil && chk.Covered {
			continue
		}
		if why == "" {
			why = fmt.Sprintf("the survivor no longer holds %d of the deleted archive(s)", len(chk.Missing))
		}
		lost.Sessions = append(lost.Sessions, CoverageLostSession{Adapter: sp.group.Adapter, SessionID: sp.group.SessionID, Survivor: sp.survivor, Why: why, Removed: paths})
		lost.Removed = append(lost.Removed, paths...)
	}
	if len(lost.Sessions) > 0 {
		lost.RecoveryScript = recoveryCommand(root, sha, lost.Removed)
		r.Status = StatusCoverageLost
		r.CoverageLost = lost
		return false
	}
	if partial != nil {
		r.Status, r.Error = StatusFailed, partial.Error()
		return false
	}
	return true
}

func plan2sessions[T any](in []T, f func(T) (*sessionPlan, *victimPlan)) map[*sessionPlan][]*victimPlan {
	out := map[*sessionPlan][]*victimPlan{}
	for _, x := range in {
		sp, vp := f(x)
		out[sp] = append(out[sp], vp)
	}
	return out
}

func subtract(from, remove []string) []string {
	drop := map[string]bool{}
	for _, p := range remove {
		drop[p] = true
	}
	var out []string
	for _, p := range from {
		if !drop[p] {
			out = append(out, p)
		}
	}
	return out
}

func commitMessage(pp *projectPlan, bySession map[*sessionPlan][]*victimPlan, changed map[*sessionPlan]bool) string {
	var b strings.Builder
	count := 0
	var sessions []*sessionPlan
	for sp, vs := range bySession {
		if changed[sp] {
			continue
		}
		count += len(vs)
		sessions = append(sessions, sp)
	}
	sort.Slice(sessions, func(i, j int) bool {
		a, c := sessions[i].group, sessions[j].group
		if a.Adapter != c.Adapter {
			return a.Adapter < c.Adapter
		}
		return a.SessionID < c.SessionID
	})
	fmt.Fprintf(&b, "archive dedupe: remove %d redundant transcript archive(s) from %s\n\n", count, pp.name)
	b.WriteString("Each removed archive's bytes are proven (by hashing both blobs) to be held by the\nsession's newest archive, which is kept. Recoverable from the parent commit.\n")
	for _, sp := range sessions {
		fmt.Fprintf(&b, "\n%s session %s, survivor %s\n", sp.group.Adapter, sp.group.SessionID, sp.survivor)
		for _, vp := range bySession[sp] {
			if !vp.rep.Eligible {
				continue
			}
			fmt.Fprintf(&b, "  - %s %s (%d B) [%s]\n", vp.rep.Class, vp.manifest, vp.rep.BlobBytes, vp.rep.History)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// recoveryCommand is the exact command that puts every listed path back from the
// removal commit's parent, then commits it path-scoped.
func recoveryCommand(vault, sha string, paths []string) string {
	q := make([]string, len(paths))
	for i, p := range paths {
		q[i] = shQuote(p)
	}
	list := strings.Join(q, " ")
	return fmt.Sprintf("git -C %s --literal-pathspecs checkout %s^ -- %s && git -C %s --literal-pathspecs commit -m %s -- %s",
		shQuote(vault), sha, list, shQuote(vault), shQuote("restore: archive dedupe lost coverage"), list)
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
