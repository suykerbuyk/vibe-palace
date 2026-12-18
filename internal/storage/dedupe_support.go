// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/vaultfs"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// This file holds the vault-side halves of `vp archive dedupe`
// (internal/archive/dedupe): the no-write preflight, the git facts a deletion
// needs (tracked-and-clean, last-touch commit, remote reachability), the strict
// vault-wide session-note scan, and the compare-and-set note relink.
//
// storage cannot import internal/archive, so nothing here knows what an archive
// is. Nothing in this file removes a file: the one removal is the caller's.

// DedupePreflightInput names what a cleanup run is about to touch.
type DedupePreflightInput struct {
	// Files are the vault-relative archive files the run will remove or read as
	// a survivor. They must be direct paths and clean against HEAD.
	Files []string
	// Notes are the vault-relative session notes the run will rewrite. They
	// must be direct paths and clean against HEAD.
	Notes []string
}

// PreflightDedupe runs EVERY refusal a cleanup apply has, in order, BEFORE the
// first relink, delete or commit, and writes nothing. CommitRemovals repeats its
// own gates as a backstop, but they run after the run's side effects and it has
// no nested-repo or merge check, so a run must not rely on them.
//
// A merge, cherry-pick, revert or rebase in progress refuses here: git rejects a
// path-scoped commit during a merge, which would strand a half-applied cleanup.
func PreflightDedupe(root string, in DedupePreflightInput) error {
	const verb = "deduplicate transcript archives"
	if err := RefuseIfGitDisabled(root, verb); err != nil {
		return err
	}
	if err := RefuseIfNestedVaultGit(root, verb); err != nil {
		return err
	}
	if err := CheckCommitIdentity(root); err != nil {
		return err
	}
	if err := refuseOnPendingDepartures(root); err != nil {
		return err
	}
	op, err := operationInProgress(root)
	if err != nil {
		return err
	}
	if op != "" {
		friendly := map[string]string{"MERGE_HEAD": "a merge", "CHERRY_PICK_HEAD": "a cherry-pick", "REVERT_HEAD": "a revert"}
		if f, ok := friendly[op]; ok {
			op = f
		}
		return fmt.Errorf("%s is in progress in %s; finish or abort it first, then re-run", op, root)
	}
	unmerged, err := gitCmd(root, 10*time.Second, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return fmt.Errorf("check for an unmerged index: %w", err)
	}
	if unmerged != "" {
		return fmt.Errorf("the index has unmerged paths; resolve them first:\n%s", unmerged)
	}
	touched := append(append([]string(nil), in.Files...), in.Notes...)
	for _, rel := range touched {
		if err := vaultfs.CheckDirectPath(root, rel); err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
	}
	if len(touched) > 0 {
		states, err := GitTrackedClean(root, touched)
		if err != nil {
			return err
		}
		for _, rel := range touched {
			if st := states[rel]; !st.Tracked || !st.Clean {
				return fmt.Errorf("%s is not committed and clean (tracked=%v clean=%v); commit or tidy it first (vp vault tidy)", rel, st.Tracked, st.Clean)
			}
		}
	}
	release, ok, err := vaultlock.TryAcquire(root, root)
	if err != nil {
		return fmt.Errorf("check the vault commit lock: %w", err)
	}
	if !ok {
		return fmt.Errorf("the vault commit lock is held by another writer; retry when it is free")
	}
	_ = release()
	return nil
}

// FileGitState is one path's standing against HEAD.
type FileGitState struct {
	Tracked bool
	// Clean is true when the worktree and index both equal HEAD for the path.
	Clean bool
}

const gitPathBatch = 100

// GitTrackedClean reports, for every rel, whether git tracks it and whether it is
// byte-identical to HEAD. A git failure is an error, never "untracked".
func GitTrackedClean(root string, rels []string) (map[string]FileGitState, error) {
	out := make(map[string]FileGitState, len(rels))
	for start := 0; start < len(rels); start += gitPathBatch {
		end := min(start+gitPathBatch, len(rels))
		batch := rels[start:end]
		tracked, err := gitRawZ(root, append([]string{"--literal-pathspecs", "ls-files", "-z", "--"}, batch...)...)
		if err != nil {
			return nil, fmt.Errorf("git ls-files: %w", err)
		}
		trackedSet := map[string]bool{}
		for _, p := range strings.Split(tracked, "\x00") {
			if p != "" {
				trackedSet[p] = true
			}
		}
		status, err := gitRawZ(root, append([]string{"--literal-pathspecs", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--"}, batch...)...)
		if err != nil {
			return nil, fmt.Errorf("git status: %w", err)
		}
		dirty := map[string]bool{}
		for _, e := range parsePorcelainZ(status) {
			dirty[e.Path] = true
		}
		for _, rel := range batch {
			out[rel] = FileGitState{Tracked: trackedSet[rel], Clean: trackedSet[rel] && !dirty[rel]}
		}
	}
	return out, nil
}

// gitRawZ runs git in dir and returns its RAW stdout (never trimmed: -z records
// start with a two-character status whose leading space is significant).
func gitRawZ(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = SafeGitEnv("GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return string(raw), nil
}

// HeadSHA is the full sha of HEAD.
func HeadSHA(root string) (string, error) {
	return gitCmd(root, 10*time.Second, "rev-parse", "HEAD")
}

// FullSHA expands a (possibly abbreviated) commit-ish to its full sha.
func FullSHA(root, rev string) (string, error) {
	return gitCmd(root, 10*time.Second, "rev-parse", "--verify", rev+"^{commit}")
}

// RestoreDedupeVictimsFromHEAD puts paths back from HEAD (`git checkout HEAD -- <paths>`,
// literal pathspecs), so a failed run leaves no " D" entries for a later
// `vp vault tidy` to sweep as capture artifacts. It is used only BEFORE the
// removal commit exists. On failure the error names the manual command.
func RestoreDedupeVictimsFromHEAD(root string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	args := append([]string{"--literal-pathspecs", "checkout", "HEAD", "--"}, paths...)
	if _, err := gitCmd(root, 60*time.Second, args...); err != nil {
		return fmt.Errorf("restoring from HEAD failed: %w (run: git -C %s checkout HEAD -- %s)", err, root, strings.Join(paths, " "))
	}
	return nil
}

// RemoteHistory is how a file's committed bytes stand against the live remotes.
type RemoteHistory string

const (
	// HistoryRemoteRecoverable: the commit holding the bytes is an ancestor of every
	// configured remote's LIVE tip.
	HistoryRemoteRecoverable RemoteHistory = "recoverable"
	// HistoryLocalOnly: at least one remote does not hold the commit (or there is
	// no remote at all). The bytes live only in this clone's history there.
	HistoryLocalOnly RemoteHistory = "local-only"
	// HistoryUnverified: a remote could not be asked. Never overridable.
	HistoryUnverified RemoteHistory = "unverified"
	// HistoryRemoteAhead: a remote's tip is not in the local object database, so the
	// remote has moved on and the question cannot be answered. Never overridable.
	HistoryRemoteAhead RemoteHistory = "remote-ahead"
)

// FileRecoverability is one file's verdict.
type FileRecoverability struct {
	Status RemoteHistory
	// Commit is the commit that last touched the path (the one holding HEAD's bytes).
	Commit string
	// Remotes lists the remotes whose live tip holds Commit.
	Remotes []string
	Detail  string
}

// RemoteGate is the per-file result of CheckRemoteRecoverability.
type RemoteGate struct {
	Branch  string
	Remotes []string
	Files   map[string]FileRecoverability
}

// CheckRemoteRecoverability decides, per file, whether the commit holding the
// file's committed bytes is reachable from EVERY configured remote's LIVE tip.
// The tip is read with `git ls-remote`, a network read of the remote itself,
// NEVER a remote-tracking ref, which is the stale cache this repo distrusts
// (reposync.go: a cached ref says what the remote looked like at the last fetch).
//
// A remote that cannot be reached makes every file `unverified`; a tip the local
// object database lacks makes every file `remote-ahead`. Neither fails open.
func CheckRemoteRecoverability(root string, rels []string) (RemoteGate, error) {
	gate := RemoteGate{Files: make(map[string]FileRecoverability, len(rels))}
	branch, err := currentBranch(root)
	if err != nil {
		return gate, err
	}
	gate.Branch = branch
	remotes, err := ListRemotes(root)
	if err != nil {
		return gate, fmt.Errorf("list remotes: %w", err)
	}
	gate.Remotes = remotes

	type tipState struct {
		sha    string
		err    error
		absent bool // reachable, but it has no such branch
		ahead  bool // the tip object is not in the local database
	}
	tips := map[string]tipState{}
	for _, r := range remotes {
		out, lerr := gitCmd(root, 60*time.Second, "ls-remote", "--", r, "refs/heads/"+branch)
		if lerr != nil {
			tips[r] = tipState{err: lerr}
			continue
		}
		var tip string
		for line := range strings.SplitSeq(out, "\n") {
			f := strings.Fields(line)
			if len(f) == 2 && f[1] == "refs/heads/"+branch {
				tip = f[0]
			}
		}
		if tip == "" {
			tips[r] = tipState{absent: true}
			continue
		}
		if _, cerr := gitCmd(root, 10*time.Second, "cat-file", "-e", tip+"^{commit}"); cerr != nil {
			tips[r] = tipState{sha: tip, ahead: true}
			continue
		}
		tips[r] = tipState{sha: tip}
	}

	ancestor := map[[2]string]bool{}
	holds := func(commit, remote string) bool {
		k := [2]string{commit, remote}
		if v, ok := ancestor[k]; ok {
			return v
		}
		_, aerr := gitCmd(root, 10*time.Second, "merge-base", "--is-ancestor", commit, tips[remote].sha)
		ancestor[k] = aerr == nil
		return aerr == nil
	}

	for _, rel := range rels {
		last, lerr := gitCmd(root, 10*time.Second, "--literal-pathspecs", "log", "-n1", "--format=%H", "--", rel)
		if lerr != nil || last == "" {
			gate.Files[rel] = FileRecoverability{Status: HistoryUnverified, Detail: fmt.Sprintf("no commit holds %s (%v)", rel, lerr)}
			continue
		}
		fr := FileRecoverability{Commit: last}
		var unverified, ahead []string
		for _, r := range remotes {
			t := tips[r]
			switch {
			case t.err != nil:
				unverified = append(unverified, r)
			case t.ahead:
				ahead = append(ahead, r)
			case t.absent:
			case holds(last, r):
				fr.Remotes = append(fr.Remotes, r)
			}
		}
		switch {
		case len(unverified) > 0:
			fr.Status = HistoryUnverified
			fr.Detail = "cannot reach remote(s) " + strings.Join(unverified, ", ") + " (read with git ls-remote)"
		case len(ahead) > 0:
			fr.Status = HistoryRemoteAhead
			fr.Detail = "remote(s) " + strings.Join(ahead, ", ") + " moved ahead of this clone; fetch first (vp vault sync)"
		case len(remotes) > 0 && len(fr.Remotes) == len(remotes):
			fr.Status = HistoryRemoteRecoverable
		default:
			fr.Status = HistoryLocalOnly
			if len(remotes) == 0 {
				fr.Detail = "no remote is configured"
			} else {
				fr.Detail = "not on the live tip of every remote (held by: " + strings.Join(fr.Remotes, ", ") + ")"
			}
		}
		gate.Files[rel] = fr
	}
	return gate, nil
}

// ErrIndirectNote marks a session note (or its sessions directory) that is
// reached through a symlink or is not a regular file. The strict note scan
// refuses it BEFORE opening it.
var ErrIndirectNote = errors.New("storage: session note not reached directly")

// ArchiveReference is one session note that names one of the archives asked
// about.
type ArchiveReference struct {
	Project string
	NoteRel string
	// ArchiveRel is the note's own archive: value ("" when it has none).
	ArchiveRel string
	// Exact is true when ArchiveRel IS one of the named manifests. A false value
	// means the note's frontmatter MENTIONS a named archive without that being its
	// archive: field, which a relink cannot resolve: the caller refuses.
	Exact bool
	// Mentioned is the named archive the note mentions (the exact one when Exact).
	Mentioned string
}

// noteScanReadHook is a test seam, nil in production: called with every note
// path the scan is about to open.
var noteScanReadHook func(path string)

// maxNoteFrontmatter bounds the frontmatter window read per note.
const maxNoteFrontmatter = 64 * 1024

// ScanArchiveReferences is the STRICT, fail-closed sibling of
// ListArchiveForwardLinkedNotes. For project's session notes it reports every
// note whose archive: field equals one of manifests (vault-relative manifest
// paths), and every note whose frontmatter mentions one of them (the manifest's
// path or file name, or its blob's) without that being its archive: value.
//
// It differs from the lenient scan in the way that matters to a deletion: any
// note it cannot read is an ERROR, never a note with no link. And every note is
// checked with vaultfs.CheckDirectPath BEFORE it is opened, so a symlinked note,
// or a symlinked sessions/ directory, is a refusal (ErrIndirectNote) and the file
// is never read.
func (v *Vault) ScanArchiveReferences(project string, manifests []string) ([]ArchiveReference, error) {
	dir, err := v.SessionDir(project)
	if err != nil {
		return nil, err
	}
	dirRel := "Projects/" + project + "/sessions"
	// The directory itself: probe through a name that does not exist, so the
	// component walk names a symlinked sessions/ without refusing a directory
	// for not being a regular file.
	if cerr := vaultfs.CheckDirectPath(v.Root, dirRel+"/.dedupe-scan-probe"); cerr != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrIndirectNote, dirRel, cerr)
	}
	dirents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dirRel, err)
	}

	exact := map[string]bool{}
	var needles []string
	needleOf := map[string]string{} // needle -> manifest rel
	for _, m := range manifests {
		exact[m] = true
		blob := strings.TrimSuffix(m, ".manifest.json") + ".jsonl.zst"
		for _, n := range []string{m, path.Base(m), blob, path.Base(blob)} {
			needles = append(needles, n)
			needleOf[n] = m
		}
	}

	noteBuf := make([]byte, maxNoteFrontmatter)
	var out []ArchiveReference
	for _, de := range dirents {
		name := de.Name()
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		rel := dirRel + "/" + name
		if cerr := vaultfs.CheckDirectPath(v.Root, rel); cerr != nil {
			if errors.Is(cerr, vaultfs.ErrIndirectPath) {
				return nil, fmt.Errorf("%w: %s: %v", ErrIndirectNote, rel, cerr)
			}
			return nil, fmt.Errorf("inspect %s: %w", rel, cerr)
		}
		abs := filepath.Join(dir, name)
		front, ferr := readFrontmatterStrict(abs, noteBuf)
		if ferr != nil {
			return nil, fmt.Errorf("read %s: %w", rel, ferr)
		}
		if front == "" {
			continue
		}
		archiveRel := frontmatterField(front, "archive")
		if archiveRel != "" && exact[archiveRel] {
			out = append(out, ArchiveReference{Project: project, NoteRel: rel, ArchiveRel: archiveRel, Exact: true, Mentioned: archiveRel})
			// The exact value does not excuse the rest of the frontmatter: any OTHER
			// mention of a candidate (this victim or another, in this or another
			// project) is an ambiguous, non-exact reference, so the note can never be
			// assigned to a second removal commit.
			rest := strings.Replace(front, "archive: "+archiveRel, "", 1)
			if rest == front {
				rest = strings.Replace(front, archiveRel, "", 1)
			}
			seen := map[string]bool{}
			for _, n := range needles {
				if m := needleOf[n]; !seen[m] && strings.Contains(rest, n) {
					seen[m] = true
					out = append(out, ArchiveReference{Project: project, NoteRel: rel, ArchiveRel: archiveRel, Mentioned: m})
				}
			}
			continue
		}
		for _, n := range needles {
			if strings.Contains(front, n) {
				out = append(out, ArchiveReference{Project: project, NoteRel: rel, ArchiveRel: archiveRel, Mentioned: needleOf[n]})
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NoteRel < out[j].NoteRel })
	return out, nil
}

// readFrontmatterStrict returns the text between a note's opening and closing
// "---" lines ("" for a note with no frontmatter). Unlike frontmatterFieldFromHead
// it returns every I/O failure.
func readFrontmatterStrict(abs string, buf []byte) (string, error) {
	if noteScanReadHook != nil {
		noteScanReadHook(abs)
	}
	f, err := os.Open(abs)
	if err != nil {
		return "", err
	}
	defer f.Close()
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	head := string(buf[:n])
	if !strings.HasPrefix(head, "---\n") {
		return "", nil
	}
	front := head[4:]
	if end := strings.Index(front, "\n---\n"); end >= 0 {
		return front[:end], nil
	}
	if n == len(buf) {
		// The window filled without reaching the closing delimiter: a mention
		// beyond it could be missed, so fail closed rather than guess.
		return "", fmt.Errorf("frontmatter is larger than the %d-byte scan window", len(buf))
	}
	return front, nil
}

// ErrArchiveRelinkConflict is RelinkArchive's compare-and-set refusal: the note's
// archive: field is neither the value being replaced nor the replacement.
var ErrArchiveRelinkConflict = errors.New("storage: note archive link changed since it was planned")

// RelinkArchive re-points one session note's archive: field from fromArchiveRel
// to toArchiveRel, with a compare-and-set on the CURRENT value: a note that no
// longer names fromArchiveRel is refused (ErrArchiveRelinkConflict), except that
// a note already on toArchiveRel is success with changed == false, which makes a
// re-run idempotent.
//
// BackfillArchiveLink deliberately never re-points a linked note, so it cannot be
// used for this. The lock order is the sanctioned one (ADR-003): the note's
// project's sessions-directory lock, then the note-path lock inside
// RewriteSession. The note is a direct path or the call refuses.
func (v *Vault) RelinkArchive(project, noteRel, fromArchiveRel, toArchiveRel string) (changed bool, err error) {
	if fromArchiveRel == "" || toArchiveRel == "" || fromArchiveRel == toArchiveRel {
		return false, fmt.Errorf("relink needs two distinct archive paths, got %q -> %q", fromArchiveRel, toArchiveRel)
	}
	dir, err := v.SessionDir(project)
	if err != nil {
		return false, err
	}
	prefix := "Projects/" + project + "/sessions/"
	if !strings.HasPrefix(noteRel, prefix) || !strings.HasSuffix(noteRel, ".md") || strings.Contains(noteRel[len(prefix):], "/") {
		return false, fmt.Errorf("%s is not a session note of project %q", noteRel, project)
	}
	stem := strings.TrimSuffix(noteRel[len(prefix):], ".md")
	date, fp, iteration, ok := parseSessionStem(stem)
	if !ok {
		return false, fmt.Errorf("%s is not a session note filename", noteRel)
	}
	if cerr := vaultfs.CheckDirectPath(v.Root, noteRel); cerr != nil {
		return false, fmt.Errorf("%w: %s: %v", ErrIndirectNote, noteRel, cerr)
	}

	release, err := vaultlock.Acquire(v.Root, dir)
	if err != nil {
		return false, fmt.Errorf("storage: lock sessions dir: %w", err)
	}
	defer func() { _ = release() }()

	meta, body, err := v.ReadSession(project, date, fp, iteration)
	if err != nil {
		return false, fmt.Errorf("read session %s: %w", stem, err)
	}
	switch meta.Archive {
	case toArchiveRel:
		return false, nil
	case fromArchiveRel:
	default:
		return false, fmt.Errorf("%w: %s now names %q, not %q", ErrArchiveRelinkConflict, noteRel, meta.Archive, fromArchiveRel)
	}
	meta.Archive = toArchiveRel
	// Refuses a normalizing note BEFORE writing it, so a refused note is left
	// byte-for-byte unchanged (and the caller has nothing to restore).
	if _, err := v.writeSingleFieldSession(project, date, fp, iteration, meta, body); err != nil {
		return false, fmt.Errorf("relink session %s: %w", stem, err)
	}
	return true, nil
}
