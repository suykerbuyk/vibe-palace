// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package memory implements the one-way harvest of Claude Code's host-local
// auto-memory into the synced vault. Claude writes typed memory files (with a
// metadata.type frontmatter) under ~/.claude/projects/<encoded-cwd>/memory/.
// Harvest drains that directory: it routes each typed file into the vault at
// Projects/<slug>/memory/, commits, and DELETES the host-local original only
// once the vault's branch holds it (see originals.go) — so the vault becomes
// the single source of truth and recall happens via bootstrap, not via
// host-local re-injection. Grok/Zed (which have no native memory dir) are a
// clean skip, never an error.
package memory

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// memoryIndexFile is Claude's native memory index. It is an index of memories,
// not a memory itself: it is skipped from routing and deleted host-local once
// no drained file is kept (an orphaned index would re-inject a stale, dangling pointer set next
// session).
const memoryIndexFile = "MEMORY.md"

// defaultType is the fallback memory type for native files whose frontmatter
// declares no type, or an unknown one. Such files are never silently dropped:
// they are routed under this type and recorded in Result.Unclassified.
const defaultType = "project"

// validTypes mirrors storage's accepted MemoryMeta.Type set.
var validTypes = map[string]bool{
	"user":      true,
	"feedback":  true,
	"project":   true,
	"reference": true,
}

// Options configures a Harvest run.
type Options struct {
	VaultRoot string // vault root
	Project   string // destination project slug
	NativeDir string // the native memory dir to drain (resolved by the caller)
	DryRun    bool   // classify + report only; ZERO filesystem/git mutation
	Push      bool   // after a non-dry harvest, push the memory commit to remotes
}

// Result reports the outcome of a Harvest run. Rels are filenames relative to
// the project's memory dir (the native basename, except Conflicted which are
// the suffixed names actually written).
type Result struct {
	NativeDir        string   `json:"native_dir"`
	NativeDirMissing bool     `json:"native_dir_missing"` // true → caller treats as a clean Skip
	Routed           []string `json:"routed"`             // rels written into the vault
	Conflicted       []string `json:"conflicted"`         // rels written with a .harvested-<ts> suffix
	DedupSkipped     []string `json:"dedup_skipped"`      // identical content already in vault → dropped
	IndexSkipped     []string `json:"index_skipped"`      // MEMORY.md / non-typed index files skipped
	Unclassified     []string `json:"unclassified"`       // missing/unknown type → default-routed (logged)
	NameRejected     []string `json:"name_rejected"`      // unportable/colliding NAME → skipped, left host-local for human
	DeletedHostLocal []string `json:"deleted_host_local"` // host-local originals removed (incl. MEMORY.md)
	// KeptHostLocal lists drained originals (and MEMORY.md) left in place
	// because the vault could not be shown to hold them; KeptReason says why.
	// A later harvest dedups them against the vault copy and tries again.
	KeptHostLocal  []string `json:"kept_host_local,omitempty"`
	KeptReason     string   `json:"kept_reason,omitempty"`
	Committed      bool     `json:"committed"`
	CommitSHA      string   `json:"commit_sha"`
	PushDowngraded bool     `json:"push_downgraded"`
	// RemoteResults reports the per-remote push outcome ("ok" or the error
	// string). Empty when nothing was pushed (local-only commit, downgrade, or
	// no commit). Surfacing it prevents a failed push from being reported as a
	// silent success.
	RemoteResults map[string]string `json:"remote_results,omitempty"`
	// CommitState is set when the commit was not attempted: "skipped"
	// (git_enabled = false, an operator setting; the memory files are routed
	// and nothing is committed or pushed), "config_unreadable" (git_enabled
	// could not be read; fail closed) or "deferred" (an unfinished git
	// operation; nothing read, copied or deleted). CommitDetail carries the
	// reason.
	CommitState  string `json:"commit_state,omitempty"`
	CommitDetail string `json:"commit_detail,omitempty"`
}

// NativeDirFromTranscript returns the native memory dir adjacent to a Claude
// transcript: filepath.Dir(transcriptPath)/memory. This is the authoritative
// resolution (the transcript already lives in the encoded project dir, so no
// re-encoding is needed) and is preferred whenever a transcript path is known.
func NativeDirFromTranscript(transcriptPath string) string {
	return filepath.Join(filepath.Dir(transcriptPath), "memory")
}

// NativeDirFromCwd returns the native memory dir for a working directory:
// ClaudeHome()/projects/<EncodeProjectDir(cwd)>/memory. This is the CLI/MCP
// fallback used when no transcript path is available. The cwd is made absolute
// before encoding so the encoded segment matches Claude's real dir (which keeps
// the leading dash). The encoding is lossy; this never reverse-decodes.
func NativeDirFromCwd(cwd string) (string, error) {
	home, err := archive.ClaudeHome()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", fmt.Errorf("absolute path: %w", err)
	}
	encoded := archive.EncodeProjectDir(abs)
	return filepath.Join(home, "projects", encoded, "memory"), nil
}

// Harvest drains the native memory dir into the vault, commits the routed
// memory files, and (non-dry) deletes the host-local originals the vault's
// branch holds. The order is copy, commit, confirm, delete: a commit that is
// refused, fails or lands on a detached HEAD leaves the originals. See the
// package doc and Result fields for the full contract.
func Harvest(opts Options) (*Result, error) {
	res := &Result{NativeDir: opts.NativeDir}

	vault := storage.NewVault(opts.VaultRoot)
	ts := time.Now().Unix()

	// Nothing is read, copied or deleted while the vault has an unfinished git
	// operation; the next harvest does the work.
	if !opts.DryRun {
		if err := storage.DeferForUnfinishedVault(opts.VaultRoot, "harvest memory",
			"no native memory file was read, copied or deleted"); err != nil && somethingToHarvest(opts) {
			res.CommitState, res.CommitDetail = "deferred", err.Error()
			slog.Warn("memory harvest deferred", "why", res.CommitDetail)
			return res, nil
		}
	}

	// Drained originals, deleted only after the commit is confirmed (non-dry).
	// Index files are tracked separately: they are not routed, and go only when
	// no drained original stays.
	var toDelete []original
	var indexToDelete []original

	// Stat the native dir. A missing or non-dir native dir (Grok/Zed/never-used
	// host) is NOT an early return: drained stays false (no files to route or
	// delete), but we still fall through to the commit-if-dirty step so memories
	// written directly to the vault via vp_memory_write get committed. Only a
	// hard stat error aborts.
	drained := false
	info, statErr := os.Stat(opts.NativeDir)
	switch {
	case statErr == nil && info.IsDir():
		drained = true
	case statErr == nil, os.IsNotExist(statErr):
		res.NativeDirMissing = true
	default:
		return nil, fmt.Errorf("stat native dir %s: %w", opts.NativeDir, statErr)
	}

	if drained {
		matches, err := filepath.Glob(filepath.Join(opts.NativeDir, "*.md"))
		if err != nil {
			return nil, fmt.Errorf("glob native memory: %w", err)
		}
		sort.Strings(matches)

		for _, m := range matches {
			base := filepath.Base(m)

			// MEMORY.md (and any case variant) is an index, never a memory. Skip
			// from routing; removeOriginals decides whether it goes.
			if strings.EqualFold(base, memoryIndexFile) {
				res.IndexSkipped = append(res.IndexSkipped, base)
				data, _ := os.ReadFile(m) // unreadable: the pre-delete compare keeps it
				indexToDelete = append(indexToDelete, original{path: m, read: data})
				continue
			}

			data, rerr := os.ReadFile(m)
			if rerr != nil {
				slog.Warn("harvest: skip unreadable native memory", "file", base, "err", rerr)
				continue
			}

			meta, body, perr := storage.ParseMemoryFile(data)
			if perr != nil {
				// Non-typed / unparseable index-like file: skip from routing and
				// leave host-local for human eyes rather than silently dropping it.
				slog.Warn("harvest: skip unparseable native memory (not routed, not deleted)",
					"file", base, "err", perr)
				res.IndexSkipped = append(res.IndexSkipped, base)
				continue
			}

			rel := base
			meta.Rel = rel
			declaredType := meta.Type
			unclassified := !validTypes[meta.Type]
			if unclassified {
				meta.Type = defaultType
				res.Unclassified = append(res.Unclassified, rel)
			}

			// Reject an unportable/illegal native NAME up front. A name the vault's
			// portable contract cannot represent must not abort the whole hook — and
			// must not be misread below as an "unreadable existing vault file" (a bad
			// name makes ReadMemory itself error before it ever touches disk). Leave
			// the host-local original for human eyes rather than dropping it.
			if _, nerr := vault.MemoryFile(opts.Project, rel); nerr != nil {
				slog.Warn("harvest: native memory name is unportable; left host-local for human",
					"file", base, "err", nerr)
				res.NameRejected = append(res.NameRejected, rel)
				continue
			}

			// Hold the dest rel's per-path lock across the whole
			// read-decide-write. The "never clobber" conflict mechanism is only
			// sound under a lock: unlocked, two harvests (or a harvest racing
			// vp_memory_write) can both read "not exist" and both write rel, and
			// the loser's bytes vanish with no conflict file. WriteMemory takes
			// the lock itself, so we use WriteMemoryUnlocked under the lock we
			// already hold — routing through WriteMemory here would re-acquire
			// the same key and hang (blocking LOCK_EX, no timeout).
			if err := func() error {
				release, lerr := vault.LockMemory(opts.Project, rel)
				if lerr != nil {
					// An unportable name was already filtered above, so this is a
					// real lock-acquisition failure — fatal to the run.
					return fmt.Errorf("lock memory %s: %w", rel, lerr)
				}
				defer release()

				// take records that the vault's dest now stands for this
				// original; a fresh write of an unclassified one is logged once.
				take := func(dest string, wrote bool) {
					if wrote && unclassified {
						slog.Warn("harvest: unclassified memory, defaulted to project",
							"file", base, "declared_type", declaredType)
					}
					toDelete = append(toDelete, original{path: m, dest: dest, read: data, meta: meta, body: body})
				}

				// Compare against any existing vault file at the same rel.
				existMeta, existBody, readErr := vault.ReadMemory(opts.Project, rel)
				// An earlier run that kept its original may already have written
				// this content under a conflict name: reuse it, or every retry
				// adds one more copy.
				same := readErr == nil && memoryEqual(existMeta, existBody, meta, body)
				if !same && !errors.Is(readErr, os.ErrNotExist) {
					if copyRel, ok := conflictCopyHolding(vault, opts.Project, rel, meta, body); ok {
						res.DedupSkipped = append(res.DedupSkipped, copyRel)
						take(copyRel, false)
						return nil
					}
				}
				switch {
				case readErr == nil:
					if same {
						// Identical content already in the vault → drop, drain host-local.
						res.DedupSkipped = append(res.DedupSkipped, rel)
						take(rel, false)
						return nil
					}
					// Same rel, different content → write to a suffixed name so the
					// existing vault file is never clobbered.
					conflictRel := conflictName(rel, ts)
					if !opts.DryRun {
						if werr := vault.WriteMemoryUnlocked(opts.Project, conflictRel, meta, body); werr != nil {
							if errors.Is(werr, storage.ErrMemoryNameRejected) {
								slog.Warn("harvest: memory name rejected on write; left host-local for human",
									"rel", conflictRel, "err", werr)
								res.NameRejected = append(res.NameRejected, conflictRel)
								return nil
							}
							return fmt.Errorf("write conflict memory %s: %w", conflictRel, werr)
						}
					}
					res.Conflicted = append(res.Conflicted, conflictRel)
					take(conflictRel, true)
					return nil
				case !errors.Is(readErr, os.ErrNotExist):
					// An existing vault file is present but unreadable/unparseable (e.g.
					// hand-corrupted frontmatter — the vault is user-editable). Routing
					// normally would blind-overwrite it, so instead write to a conflict
					// name and leave the original for the human to reconcile. Never clobber.
					slog.Warn("harvest: existing vault memory unreadable; routing to conflict name to avoid clobber",
						"rel", rel, "err", readErr)
					conflictRel := conflictName(rel, ts)
					if !opts.DryRun {
						if werr := vault.WriteMemoryUnlocked(opts.Project, conflictRel, meta, body); werr != nil {
							if errors.Is(werr, storage.ErrMemoryNameRejected) {
								slog.Warn("harvest: memory name rejected on write; left host-local for human",
									"rel", conflictRel, "err", werr)
								res.NameRejected = append(res.NameRejected, conflictRel)
								return nil
							}
							return fmt.Errorf("write conflict memory %s: %w", conflictRel, werr)
						}
					}
					res.Conflicted = append(res.Conflicted, conflictRel)
					take(conflictRel, true)
					return nil
				}
				// readErr is os.ErrNotExist → no existing file; route normally.
				if !opts.DryRun {
					if werr := vault.WriteMemoryUnlocked(opts.Project, rel, meta, body); werr != nil {
						if errors.Is(werr, storage.ErrMemoryNameRejected) {
							slog.Warn("harvest: memory name rejected on write; left host-local for human",
								"rel", rel, "err", werr)
							res.NameRejected = append(res.NameRejected, rel)
							return nil
						}
						return fmt.Errorf("write memory %s: %w", rel, werr)
					}
				}
				res.Routed = append(res.Routed, rel)
				take(rel, true)
				return nil
			}(); err != nil {
				return nil, err
			}
		}
	}

	// DryRun: ZERO mutation. Report what WOULD be deleted and return.
	if opts.DryRun {
		rule := originalsRuleFor(opts.VaultRoot)
		for _, o := range append(toDelete, indexToDelete...) {
			if rule.keep != "" && len(toDelete) > 0 {
				res.KeptHostLocal = append(res.KeptHostLocal, filepath.Base(o.path))
				res.KeptReason = rule.keep
				continue
			}
			res.DeletedHostLocal = append(res.DeletedHostLocal, filepath.Base(o.path))
		}
		return res, nil
	}

	// Commit BEFORE any delete. A commit error returns here with every original
	// still in place.
	res, err := commitHarvest(opts, res)
	if res == nil {
		return nil, err
	}
	// err can be non-nil beside a Result (git_enabled unreadable): the rule
	// below then keeps the originals.
	if drained {
		if derr := removeOriginals(opts, res, toDelete, indexToDelete); derr != nil {
			return nil, derr
		}
	}
	return res, err
}

// commitHarvest commits the memory dir and fills the Result's commit fields. It
// returns a nil Result only with a fatal error.
func commitHarvest(opts Options, res *Result) (*Result, error) {
	// Commit the memory dir (plus the .surface stamp it produces), staged
	// recursively. Nothing else commits memory (it is outside tidy's sweep
	// rules), so harvest owns the commit — and it must catch files written
	// directly to the vault via vp_memory_write, not just files it routed.
	//
	// Scope the commit to paths that ACTUALLY EXIST: `git add` aborts (exit 128)
	// when any pathspec matches nothing, so a bare `git add Projects/<p>/memory`
	// would fail whenever the memory dir is absent. If the memory dir does not
	// exist there are no memory changes for harvest to own — the .surface stamp
	// may still be dirty from unrelated vault writes, but those belong to /wrap,
	// not to harvest, so we leave them. Only commit when the surviving paths are
	// actually dirty: a no-writes session (or an all-dedup drain over
	// already-committed content) must be a no-op, never an empty commit or error.
	relMemDir := path.Join("Projects", opts.Project, "memory")
	if _, statErr := os.Stat(filepath.Join(opts.VaultRoot, relMemDir)); statErr != nil {
		return res, nil
	}
	// git_enabled = false means "do not run git", not "do not route memory". The
	// gate runs before the dirty probe, so a disabled host spawns no git at all.
	if err := storage.RefuseIfGitDisabled(opts.VaultRoot, "commit harvested memory"); err != nil {
		return harvestGitRefusal(res, err)
	}
	commitPaths := []string{relMemDir}
	relSurface := path.Join("Projects", opts.Project, ".surface")
	if _, e := os.Stat(filepath.Join(opts.VaultRoot, relSurface)); e == nil {
		commitPaths = append(commitPaths, relSurface)
	}
	dirty, err := storage.HasUncommittedChanges(opts.VaultRoot, commitPaths...)
	if err != nil {
		return nil, fmt.Errorf("memory dirty check: %w", err)
	}
	if !dirty {
		return res, nil
	}

	msg := harvestCommitMessage(len(res.Routed), len(res.Conflicted))
	pushRes, downgraded, cerr := storage.CommitAndPushPathsWithDowngrade(opts.VaultRoot, msg, commitPaths, opts.Push)
	if errors.Is(cerr, storage.ErrGitDisabled) || errors.Is(cerr, storage.ErrGitConfigUnreadable) {
		// The entry point's own gate is the backstop: the setting changed
		// between the preflight above and the commit.
		return harvestGitRefusal(res, cerr)
	}
	if errors.Is(cerr, storage.ErrVaultUnfinished) {
		// The operation started after the gate passed. The originals stay.
		res.CommitState = "deferred"
		res.CommitDetail = storage.RewordUnfinished(cerr, "commit harvested memory",
			"the copies are written but not committed and the native files are kept").Error()
		slog.Warn("memory harvest deferred", "why", res.CommitDetail)
		return res, nil
	}
	if cerr != nil {
		return nil, fmt.Errorf("commit harvested memory: %w", cerr)
	}
	res.PushDowngraded = downgraded
	if pushRes.CommitSHA != "" {
		res.Committed = true
		res.CommitSHA = pushRes.CommitSHA
	}
	if len(pushRes.RemoteResults) > 0 {
		res.RemoteResults = make(map[string]string, len(pushRes.RemoteResults))
		for remote, e := range pushRes.RemoteResults {
			if e != nil {
				res.RemoteResults[remote] = e.Error()
			} else {
				res.RemoteResults[remote] = "ok"
			}
		}
	}
	return res, nil
}

// somethingToHarvest reports whether a run could copy, delete or commit
// anything: a native *.md file, or a memory dir that is not clean.
func somethingToHarvest(opts Options) bool {
	if m, _ := filepath.Glob(filepath.Join(opts.NativeDir, "*.md")); len(m) > 0 {
		return true
	}
	dirty, err := storage.HasUncommittedChanges(opts.VaultRoot, path.Join("Projects", opts.Project, "memory"))
	return err != nil || dirty
}

// harvestGitRefusal records a git_enabled refusal on the Result, which is
// never thrown away: a disabled host reports the skip and returns no error,
// and an unreadable setting returns the Result together with the wrapped
// error (the SessionEnd hook logs it without failing exit).
func harvestGitRefusal(res *Result, err error) (*Result, error) {
	res.CommitDetail = err.Error()
	if errors.Is(err, storage.ErrGitConfigUnreadable) {
		res.CommitState = "config_unreadable"
		return res, fmt.Errorf("commit harvested memory: %w", err)
	}
	res.CommitState = "skipped"
	return res, nil
}

// memoryEqual reports whether two parsed memories are content-identical for
// dedup purposes: same routed metadata (name/description/type) and body. Rel is
// ignored (it is the destination filename, equal by construction here).
//
// Bodies are compared with trailing newlines trimmed: WriteMemory's canonical
// render appends a trailing "\n" that the native original may lack, so a raw
// body compare would spuriously treat unchanged content as a conflict on every
// re-harvest and accumulate duplicate .harvested-<ts> files.
func memoryEqual(aMeta storage.MemoryMeta, aBody string, bMeta storage.MemoryMeta, bBody string) bool {
	return aMeta.Name == bMeta.Name &&
		aMeta.Description == bMeta.Description &&
		aMeta.Type == bMeta.Type &&
		strings.TrimRight(aBody, "\n") == strings.TrimRight(bBody, "\n")
}

// conflictName turns "pref-foo.md" into "pref-foo.harvested-<ts>.md", inserting
// the suffix before the extension so the file keeps a .md extension.
func conflictName(rel string, ts int64) string {
	ext := filepath.Ext(rel)
	stem := strings.TrimSuffix(rel, ext)
	if ext == "" {
		ext = ".md"
	}
	return fmt.Sprintf("%s.harvested-%d%s", stem, ts, ext)
}

// harvestCommitMessage builds the terse commit subject. The hostname stamp is
// appended by CommitAndPushPaths.
func harvestCommitMessage(routed, conflicted int) string {
	if conflicted > 0 {
		return fmt.Sprintf("memory harvest: route %d, %d conflict(s)", routed, conflicted)
	}
	if routed == 0 {
		// Nothing routed from the native dir — the commit carries memory written
		// directly to the vault (e.g. via vp_memory_write).
		return "memory harvest: commit pending memory writes"
	}
	return fmt.Sprintf("memory harvest: route %d memory file(s)", routed)
}
