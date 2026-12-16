// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package vaultaudit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultfs"
)

// DimArchiveRedundancy reports the older archives of a session that the
// session's newest archive provably covers: the duplicate and superseded-prefix
// copies a daemon restart (codex-raw) or a day rollover (claude-code) leaves.
// It is REPORT-ONLY; `vp archive dedupe` is the remedy.
const DimArchiveRedundancy = "archive-redundancy"

// EvidenceArchiveRedundancy reproduces the grouping by hand: the sessions that
// have more than one manifest.
//
// Invariant 3: RECORD THE GREP, NEVER THE COUNT.
const EvidenceArchiveRedundancy = `jq -r '[.adapter,.session_id] | @tsv' Projects/*/transcripts/*.manifest.json | sort | uniq -d`

// RedundancyBudgetBytes bounds the decompressed bytes one audit run reads. A
// session the budget cannot cover is UNKNOWN, never a claim. (The remedy has no
// budget: it always proves.)
const RedundancyBudgetBytes int64 = 512 << 20

// redundancyBudget is the budget a run uses; a variable only so a test can shrink it.
var redundancyBudget = RedundancyBudgetBytes

// auditArchiveRedundancy proves, per multi-archive session, which victims the
// survivor covers. One finding per session, keyed by the SURVIVOR manifest path:
// finding identity is (Dimension, Artifact), so editing the Detail never churns an
// accepted baseline. An orphan blob (a .jsonl.zst with no manifest) gets one
// finding each, and is never a candidate for anything.
//
// BLINDNESS. It enumerates manifests with archive.ScanTranscripts, not ListEntries
// (which skips an unreadable manifest in silence): an unreadable manifest, an
// unreadable blob, an indirect path and an exhausted budget are each an UNKNOWN
// line, so the dimension can never pass over a corner it could not see.
func auditArchiveRedundancy(vault *storage.Vault) ([]Finding, []string, error) {
	projects, err := vault.ListAllProjects()
	if err != nil {
		return nil, nil, fmt.Errorf("enumerate projects: %w", err)
	}
	ctx := context.Background()
	budget := archive.NewBudget(redundancyBudget)
	var findings []Finding
	var unknowns []string

	for _, p := range projects {
		if !p.InProjects {
			continue
		}
		tdirRel := "Projects/" + p.Slug + "/transcripts"
		if err := vaultfs.CheckDirectPath(vault.Root, tdirRel+"/.audit-probe"); err != nil {
			unknowns = append(unknowns, fmt.Sprintf("%s: transcripts directory not read (%v)", p.Slug, err))
			continue
		}
		scan, err := archive.ScanTranscriptsChecked(vault.Root, filepath.Join(vault.Root, filepath.FromSlash(tdirRel)))
		if err != nil {
			unknowns = append(unknowns, fmt.Sprintf("%s: cannot list transcripts: %v", p.Slug, err))
			continue
		}
		blocked := map[string]bool{}
		for _, f := range scan.Failures {
			unknowns = append(unknowns, fmt.Sprintf("%s: unreadable manifest %s: %s", p.Slug, archive.VaultRelPath(vault.Root, f.Path), f.Reason))
			if f.SessionID != "" {
				blocked[f.SessionID] = true
			}
		}

		baks := archive.ClassifyBaks(ctx, vault.Root, scan, budget)
		unknowns = append(unknowns, prefixAll(p.Slug+": ", baks.Unknowns)...)
		bakBySession := map[string]int{}
		var bakBytes = map[string]int64{}
		for _, b := range baks.Reports {
			bakBySession[b.Session]++
			bakBytes[b.Session] += b.Bytes
		}

		type cand struct {
			g     *archive.SessionGroup
			proof *archive.SessionProof
		}
		var cands []cand
		var gitFiles []string
		for _, g := range archive.GroupSessions(scan) {
			if len(g.Entries) < 2 {
				continue
			}
			if blocked[g.SessionID] {
				unknowns = append(unknowns, fmt.Sprintf("%s: session %s blocked by an unreadable manifest; not proven", p.Slug, g.SessionID))
				continue
			}
			// A blob reached through a symlink is never read or counted: the session is
			// UNKNOWN (dedupe would refuse the same path, so the audit must not promise
			// bytes the remedy will not reclaim).
			if bad := indirectBlob(vault.Root, g); bad != "" {
				unknowns = append(unknowns, fmt.Sprintf("%s: session %s not proven: %s", p.Slug, g.SessionID, bad))
				continue
			}
			proof := archive.ProveSession(ctx, g, nil, budget)
			rel := archive.VaultRelPath(vault.Root, g.Survivor().ManifestPath)
			switch proof.Block {
			case archive.BlockUnproven:
				unknowns = append(unknowns, fmt.Sprintf("%s: session %s unproven: %s", p.Slug, g.SessionID, proof.BlockWhy))
				continue
			case archive.BlockSurvivorUnverified:
				findings = append(findings, Finding{Dimension: DimArchiveRedundancy, Artifact: rel,
					Detail: fmt.Sprintf("session %s (%s): the NEWEST archive does not verify (%s); none of its %d older archive(s) can be proven redundant",
						g.SessionID, g.Adapter, proof.BlockWhy, len(g.Victims()))})
				continue
			}
			cands = append(cands, cand{g, proof})
			for _, v := range proof.Victims {
				if v.Class.Candidate() {
					gitFiles = append(gitFiles, archive.VaultRelPath(vault.Root, v.Entry.ManifestPath), archive.VaultRelPath(vault.Root, v.Entry.ArchivePath))
				}
			}
		}
		states, gitErr := map[string]storage.FileGitState{}, error(nil)
		if len(gitFiles) > 0 {
			states, gitErr = storage.GitTrackedClean(vault.Root, gitFiles)
		}
		for _, c := range cands {
			var dup, pref, distinct, other int
			var bytes int64
			var tracked, untracked int
			for _, v := range c.proof.Victims {
				switch v.Class {
				case archive.CoverDuplicate:
					dup++
				case archive.CoverSupersededPrefix:
					pref++
				case archive.CoverDistinct:
					distinct++
				default:
					other++
				}
				if v.Class.Candidate() {
					bytes += v.BlobBytes
					st := states[archive.VaultRelPath(vault.Root, v.Entry.ManifestPath)]
					bt := states[archive.VaultRelPath(vault.Root, v.Entry.ArchivePath)]
					if st.Clean && bt.Clean {
						tracked++
					} else {
						untracked++
					}
				}
			}
			if dup+pref == 0 {
				continue
			}
			state := fmt.Sprintf("%d committed / %d not committed", tracked, untracked)
			if gitErr != nil {
				state = "git state unavailable"
			}
			detail := fmt.Sprintf("session %s (%s): %d older archive(s) are redundant (%d duplicate, %d superseded-prefix), reclaimable %d B (%s)",
				c.g.SessionID, c.g.Adapter, dup+pref, dup, pref, bytes, state)
			if distinct+other > 0 {
				detail += fmt.Sprintf("; %d other older archive(s) are kept (distinct or unverifiable)", distinct+other)
			}
			if n := bakBySession[c.g.SessionID]; n > 0 {
				detail += fmt.Sprintf("; %d .bak file(s), %d B, report-only", n, bakBytes[c.g.SessionID])
			}
			detail += fmt.Sprintf("; remedy: vp archive dedupe --project %s --adapter %s", p.Slug, c.g.Adapter)
			findings = append(findings, Finding{Dimension: DimArchiveRedundancy, Artifact: archive.VaultRelPath(vault.Root, c.g.Survivor().ManifestPath), Detail: detail})
		}

		// Orphan blobs: reported with their bytes and the repair command; never a candidate.
		orphans, oerr := archive.ListOrphans(vault.Root, p.Slug, time.Now())
		if oerr != nil {
			unknowns = append(unknowns, fmt.Sprintf("%s: list orphan blobs: %v", p.Slug, oerr))
			continue
		}
		live := map[string]bool{}
		for _, e := range scan.Entries {
			live[e.Manifest.SourceSHA256] = true
		}
		sort.Slice(orphans, func(i, j int) bool { return orphans[i].Name < orphans[j].Name })
		for _, o := range orphans {
			rel := archive.VaultRelPath(vault.Root, o.ArchivePath)
			if err := vaultfs.CheckDirectPath(vault.Root, rel); err != nil && errors.Is(err, vaultfs.ErrIndirectPath) {
				unknowns = append(unknowns, fmt.Sprintf("%s: orphan blob %s is reached through a link and was not read (%v)", p.Slug, rel, err))
				continue
			}
			var size int64
			if st, serr := os.Stat(o.ArchivePath); serr == nil {
				size = st.Size()
			}
			equal := "not read"
			if sha, _, herr := archive.HashArchiveBlob(ctx, o.ArchivePath, budget); herr == nil {
				equal = "no live manifest holds its bytes"
				if live[sha] {
					equal = "a live manifest holds the same bytes"
				}
			} else {
				unknowns = append(unknowns, fmt.Sprintf("%s: orphan blob %s not hashed: %v", p.Slug, rel, herr))
			}
			findings = append(findings, Finding{Dimension: DimArchiveRedundancy, Artifact: rel,
				Detail: fmt.Sprintf("ORPHAN BLOB (no manifest), %d B; %s; never deleted by vp; repair: vp archive repair-manifest %s -p %s --adapter <name> --captured-at <RFC3339>",
					size, equal, o.Name, p.Slug)})
		}
	}
	sort.Slice(findings, func(i, j int) bool { return findings[i].Artifact < findings[j].Artifact })
	return findings, unknowns, nil
}

// indirectBlob returns a description of the first archive blob of g that is
// reached through a symlink, or "".
func indirectBlob(root string, g *archive.SessionGroup) string {
	for _, e := range g.Entries {
		rel := archive.VaultRelPath(root, e.ArchivePath)
		if err := vaultfs.CheckDirectPath(root, rel); err != nil && errors.Is(err, vaultfs.ErrIndirectPath) {
			return fmt.Sprintf("blob %s is reached through a link and was not read (%v)", rel, err)
		}
	}
	return ""
}

func prefixAll(prefix string, in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = prefix + s
	}
	return out
}
