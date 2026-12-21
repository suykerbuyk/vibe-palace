// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// RemoteStatus reports the sync state of the local vault branch relative to one
// configured git remote. It is a read-only snapshot: producing it never commits,
// pushes, or mutates the working tree (a fetch, when requested, only updates the
// .git tracking refs).
type RemoteStatus struct {
	Remote string // remote name (e.g. "origin")
	Ahead  int    // local commits not present on the remote branch (unpushed signal)
	// AheadKnown reports whether Ahead was derived from the LIVE remote — a fetch
	// in this call, or the ls-remote tip — rather than from the cached
	// remote-tracking ref.
	//
	// A remote-tracking ref is a CACHE, not the remote. `git rev-list --count
	// <remote>/<branch>..HEAD` counts against whatever that cache last saw, so a
	// push that did not update it (pushed by URL, by another clone, or by a
	// different remote name) leaves every already-published commit counted as
	// unpushed. That is not hypothetical: it is reproducible in four git commands,
	// and it is regression-pinned in internal/integration.
	//
	// Ahead is still reported when this is false, deliberately: a possibly-stale
	// "you may have unpushed work" errs toward the safe side, while a confident
	// "in sync" derived from a cache is the failure that loses commits. Callers
	// must not render an unknown count as fact.
	AheadKnown bool
	Behind     int // commits on the remote branch not present locally; meaningful only when BehindKnown
	// BehindKnown is false when no fetch was performed (cached / stale tracking
	// ref), so a stale 0 is never mistaken for a real "behind 0". It is true only
	// after a successful fetch in this call.
	BehindKnown bool
	// Diverged is true only when both sides have advanced AND BOTH counts are
	// real: Ahead > 0 && AheadKnown && Behind > 0 && BehindKnown.
	Diverged bool
	// Reachable reports whether the remote answered: a successful fetch (fetch=true)
	// or a successful ls-remote probe (fetch=false). False on network failure.
	Reachable bool
	// RemoteEmpty is true only when the remote answered and advertises no refs at
	// all (see remoteHasNoRefs): it is waiting for its first publication. Ahead
	// is then the vault branch's whole commit count, known, and Behind is a known
	// 0. A remote that holds some other branch is never reported empty.
	RemoteEmpty bool
	// LastFetched is the mtime of the remote-tracking ref (or FETCH_HEAD) — the age
	// of the cached behind data. Zero when it cannot be determined; never fails the call.
	LastFetched time.Time
}

// currentBranch returns the vault's current branch via
// `git symbolic-ref --short HEAD`, falling back to "main" when that fails
// (a detached HEAD, or any other git error) or returns empty.
//
// symbolic-ref, not rev-parse --abbrev-ref: HEAD is a valid symbolic ref
// (refs/heads/<branch>) whether or not that branch has any commits yet, so
// this resolves correctly even on an unborn HEAD (a freshly `git init`-ed
// vault with nothing committed) — exactly the case rev-parse --abbrev-ref
// HEAD fails on, with a multi-line fatal message on stderr that gitCmd's
// CombinedOutput folds into its "success" return value once the error is
// discarded. The error is checked here, not discarded, so that failure mode
// falls through to the "main" default instead of returning git's own error
// text as if it were a branch name.
//
// On a genuinely DETACHED (not unborn) HEAD, symbolic-ref fails too (HEAD
// names a commit directly, not a branch), and so does any HEAD git cannot
// resolve. Both return an ERROR, never a branch name. This used to fall back
// to "main" internally, which let a caller read the wrong remote ref without
// knowing it had been guessed for. The callers that want that default now
// apply it themselves, at the call site, where it is visible; a caller that
// must not guess (the project-config retirement's "HEAD is on a named branch"
// precondition) refuses on the error instead.
func currentBranch(vaultPath string) (string, error) {
	b, err := gitCmd(vaultPath, 10*time.Second, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("HEAD is not on a named branch (detached or unresolvable): %w", err)
	}
	if b == "" {
		return "", fmt.Errorf("HEAD is not on a named branch: symbolic-ref printed nothing")
	}
	return b, nil
}

// branchOrMain is currentBranch with the historical "main" default for a
// detached or unresolvable HEAD. Each caller that wants that default names it
// by calling this, rather than inheriting it silently from currentBranch.
func branchOrMain(vaultPath string) string {
	if b, err := currentBranch(vaultPath); err == nil {
		return b
	}
	return "main"
}

// aheadCount is the tiny shared primitive: the network-free count of local
// commits on HEAD that are not on the remote-tracking ref <remote>/<branch>,
// via `git rev-list --count <remote>/<branch>..HEAD`. It never fetches, so it
// counts against the (possibly stale) cached tracking ref. Returns a non-nil
// error if the ref does not resolve (e.g. the remote was never fetched) or the
// count cannot be parsed.
func aheadCount(vaultPath, remote, branch string) (int, error) {
	ref := remote + "/" + branch
	out, err := gitCmd(vaultPath, 10*time.Second, "rev-list", "--count", ref+"..HEAD")
	if err != nil {
		return 0, fmt.Errorf("rev-list %s..HEAD: %w", ref, err)
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		return 0, fmt.Errorf("parsing ahead count %q: %w", out, err)
	}
	return n, nil
}

// remoteTipSHA extracts the object id from one `git ls-remote` line, whose shape
// is "<sha>\t<ref>". Returns "" for anything that does not look like one, so a
// surprise in the output degrades to "ahead unknown" rather than to a wrong count.
func remoteTipSHA(out string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	sha, _, found := strings.Cut(strings.TrimSpace(line), "\t")
	if !found || len(sha) < 7 {
		return ""
	}
	for _, r := range sha {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return ""
		}
	}
	return sha
}

// aheadFromTip counts commits on HEAD that are not reachable from the LIVE remote
// tip. It reports ok=false when the tip object is not held locally — the remote
// has advanced somewhere we have never fetched, and the honest answer is "unknown"
// rather than a number computed against a cache.
//
// No ancestry test is needed: `rev-list --count <tip>..HEAD` is the correct
// unpushed count whether the tip is an ancestor of HEAD or the two have diverged.
func aheadFromTip(vaultPath, tip string) (int, bool) {
	if _, err := gitCmd(vaultPath, 10*time.Second, "cat-file", "-e", tip+"^{commit}"); err != nil {
		return 0, false
	}
	out, err := gitCmd(vaultPath, 10*time.Second, "rev-list", "--count", tip+"..HEAD")
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		return 0, false
	}
	return n, true
}

// GetRemoteStatus reports sync state for one remote. When fetch is true it runs a
// bounded `git fetch <remote>` first so Behind/BehindKnown are real; when false it
// uses cached tracking refs and leaves BehindKnown=false. Read-only: never commits,
// pushes, or mutates the working tree. A fetch only updates .git tracking refs.
//
// An empty branch is resolved to the vault's current branch. An unreachable remote
// (network down, bad URL) is NOT a fatal error: the call returns a zero-ish
// RemoteStatus with Reachable=false and a nil error so the caller can still report
// other remotes. A non-nil error is returned only for unexpected failures — e.g. a
// fetch that succeeded yet whose tracking ref still will not resolve.
func GetRemoteStatus(vaultPath, remote, branch string, fetch bool) (RemoteStatus, error) {
	if branch == "" {
		branch = branchOrMain(vaultPath)
	}
	st := RemoteStatus{Remote: remote}
	ref := remote + "/" + branch

	if fetch {
		// Bounded fetch: updates .git tracking refs only, never the working tree.
		// A failure here means the remote is unreachable — report it cleanly rather
		// than crashing the whole status sweep.
		if _, err := gitCmd(vaultPath, 60*time.Second, "fetch", remote); err != nil {
			st.LastFetched = lastFetched(vaultPath, remote, branch)
			return st, nil // Reachable stays false; nil error by contract.
		}
		st.Reachable = true
		// The fetch just refreshed <remote>/<branch>, so the count below is
		// against the live remote, not a cache.
		st.AheadKnown = true
	} else {
		// Cheap reachability probe: returns the tip SHA only, transfers no objects
		// and computes no count. NEVER use ls-remote to derive a behind count.
		//
		// That prohibition is INHERITED AND NOT RELITIGATED HERE. Whether a
		// locally-held tip could support a correct behind count is an open
		// question this code deliberately does not answer: Behind and BehindKnown
		// are set ONLY on the fetch path, exactly as before, and
		// TestNoFetchPathLeavesBehindUnknown pins that.
		//
		// What changed is AHEAD only. The commits on HEAD but not on the live tip
		// are exactly the unpushed ones, this probe already pays for the round
		// trip, and deriving ahead from its answer is the difference between
		// reporting the remote and reporting a cache of it.
		if tip, err := gitCmd(vaultPath, 30*time.Second, "ls-remote", "--exit-code", remote, "refs/heads/"+branch); err == nil {
			st.Reachable = true
			if sha := remoteTipSHA(tip); sha != "" {
				if n, ok := aheadFromTip(vaultPath, sha); ok {
					st.Ahead = n
					st.AheadKnown = true
				}
			}
		} else if answered, noRefs := probeRemoteRefs(vaultPath, remote); answered {
			// The branch probe failed but the remote answered a full ref
			// advertisement, so it is reachable and lacks this branch. (HEAD is
			// no help here: an unborn remote HEAD fails its own probe.)
			st.Reachable = true
			if noRefs {
				// Empty (no refs at all) is a state to report, not unreachable.
				markRemoteEmpty(vaultPath, &st)
				st.LastFetched = lastFetched(vaultPath, remote, branch)
				return st, nil
			}
			// Holding other refs is a branch mismatch, said as on the fetch path.
			return st, errRemoteLacksBranch(remote, branch)
		}
	}

	if fetch && st.Reachable {
		// The fetch succeeded, so a missing <remote>/<branch> means the remote has
		// no such branch. Empty (no refs at all) is a state to report; a remote
		// holding other refs is a branch mismatch and stays an error that says so.
		if _, err := gitCmd(vaultPath, 10*time.Second, "rev-parse", "--verify", "--quiet", "refs/remotes/"+ref); err != nil {
			if remoteHasNoRefs(vaultPath, remote) {
				markRemoteEmpty(vaultPath, &st)
				st.LastFetched = lastFetched(vaultPath, remote, branch)
				return st, nil
			}
			return st, errRemoteLacksBranch(remote, branch)
		}
	}

	if !st.AheadKnown {
		// Fall back to the cached tracking ref. The number may be a phantom; it is
		// reported anyway (erring toward "you may have unpushed work") but flagged
		// by AheadKnown=false so nobody renders it as fact.
		ahead, aerr := aheadCount(vaultPath, remote, branch)
		if aerr != nil {
			if fetch {
				// Fetch succeeded yet <remote>/<branch> will not resolve — unexpected.
				return st, fmt.Errorf("counting ahead for %s: %w", ref, aerr)
			}
			// fetch=false: the tracking ref may simply not exist yet (never fetched).
			// Best-effort — leave Ahead=0 and keep reporting reachability.
			ahead = 0
		}
		st.Ahead = ahead
	} else if fetch {
		// Fetch path: the ref is fresh, so the cached-ref count IS the live count.
		ahead, aerr := aheadCount(vaultPath, remote, branch)
		if aerr != nil {
			return st, fmt.Errorf("counting ahead for %s: %w", ref, aerr)
		}
		st.Ahead = ahead
	}

	if fetch {
		// Behind is real only after a fetch refreshed the tracking ref.
		if out, err := gitCmd(vaultPath, 10*time.Second, "rev-list", "--count", "HEAD.."+ref); err == nil {
			if n, perr := strconv.Atoi(out); perr == nil {
				st.Behind = n
				st.BehindKnown = true
			}
		}
	}

	// Diverged asserts both sides advanced, so BOTH counts must be real. An ahead
	// count from a stale cache is exactly the phantom that made 191 report a
	// divergence that did not exist.
	st.Diverged = st.Ahead > 0 && st.AheadKnown && st.Behind > 0 && st.BehindKnown
	st.LastFetched = lastFetched(vaultPath, remote, branch)
	return st, nil
}

// errRemoteLacksBranch is the one wording for a non-empty remote that does not
// carry the vault branch, shared by the fetch and no-fetch paths.
func errRemoteLacksBranch(remote, branch string) error {
	return fmt.Errorf("remote %s has no branch %s but holds other refs: the vault branch may be named differently there", remote, branch)
}

// markRemoteEmpty fills st for a remote that advertises no refs: reachable,
// nothing behind, and every commit on the vault branch waiting to be published.
// An unborn HEAD has none, so the count stays 0.
func markRemoteEmpty(vaultPath string, st *RemoteStatus) {
	st.Reachable = true
	st.RemoteEmpty = true
	st.Behind = 0
	st.BehindKnown = true
	st.AheadKnown = true
	st.Ahead = 0
	if out, err := gitCmd(vaultPath, 10*time.Second, "rev-list", "--count", "HEAD"); err == nil {
		if n, perr := strconv.Atoi(out); perr == nil {
			st.Ahead = n
		}
	}
}

// StatusReport is the versioned, read-only vault status payload shared by the
// `vp vault status` CLI and the vp_vault_status MCP tool — one schema.
// Bump Version when adding or removing fields.
type StatusReport struct {
	Version   int    `json:"version"`
	Branch    string `json:"branch"`
	VaultPath string `json:"vault_path"`
	// ID and Name are the vault's identity from .vibe-palace/vault.toml (ADR-018
	// Decision 1). Both are omitted for a vault that has none yet ("id unknown"),
	// or whose manifest could not be read: identity is information, never a gate.
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	// ConfiguredVaultPath and Drift surface the mid-session config-change split
	// documented in tasks/mcp-server-startup-cached-vault-root.md: a long-lived
	// `vp mcp` server keeps writing to the root it resolved at STARTUP (VaultPath),
	// while a fresh resolution from the config file may now point elsewhere. The
	// running server cannot re-resolve, but it CAN report the divergence so the
	// split stops being silent. ConfiguredVaultPath is omitted (and Drift stays
	// false) whenever the freshly-resolved path equals VaultPath — the common case
	// — and always in a fresh CLI process, which resolves both from the same call
	// and therefore cannot drift.
	ConfiguredVaultPath string             `json:"configured_vault_path,omitempty"`
	Drift               bool               `json:"drift"`
	Remotes             []RemoteStatusJSON `json:"remotes"`
	Dirt                DirtJSON           `json:"dirt"`
}

// DetectVaultPathDrift compares a frozen vault root (resolved once — e.g. at MCP
// server startup and cached for the life of the process) against what a fresh
// resolution from the current working directory yields NOW. It exists because a
// running `vp mcp` server never re-resolves vault_path: if the operator edits the
// config mid-session, the server keeps writing to frozenRoot while every fresh
// `vp` process (and the SessionEnd hook) picks up the new path, splitting one
// session's writes across two vaults. The server cannot fix the split, but this
// lets a read-only status call REPORT it.
//
// configured is the freshly-resolved path; drift is true only when configured is
// non-empty AND differs from frozenRoot. A resolution failure (unreadable config,
// no cwd) returns ("", false): an unreadable config is not evidence of a swap, so
// it is reported as "no drift" rather than a false alarm.
func DetectVaultPathDrift(frozenRoot string) (configured string, drift bool) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", false
	}
	resolved, _, err := ResolveVaultPath(cwd)
	if err != nil || resolved == "" {
		return "", false
	}
	return resolved, resolved != frozenRoot
}

// RemoteStatusJSON is the JSON projection of RemoteStatus. Unpushed folds Ahead>0
// into a boolean signal; LastFetched is a pointer so an unknown fetch age is
// OMITTED (nil + omitempty) rather than serialized as a zero timestamp, and a
// known age marshals to its RFC3339 string.
type RemoteStatusJSON struct {
	Remote string `json:"remote"`
	Ahead  int    `json:"ahead"`
	// AheadKnown mirrors RemoteStatus.AheadKnown: false means Ahead came from the
	// cached remote-tracking ref and may be a phantom. Consumers writing a sync
	// claim into a document MUST gate on this — that is the exact failure this
	// field exists to stop.
	AheadKnown  bool       `json:"ahead_known"`
	Unpushed    bool       `json:"unpushed"` // Ahead > 0; see AheadKnown before trusting it
	Behind      int        `json:"behind"`
	BehindKnown bool       `json:"behind_known"`
	Diverged    bool       `json:"diverged"`
	Reachable   bool       `json:"reachable"`
	RemoteEmpty bool       `json:"remote_empty"`           // reachable, advertises no refs: awaiting first publication
	LastFetched *time.Time `json:"last_fetched,omitempty"` // nil (omitted) when unknown
}

// DirtJSON mirrors the tidy scan's classification of working-tree dirt. Every
// field is copied from the ONE TidyScan BuildStatusReport runs; nothing here is
// classified a second time.
//
// No field is omitempty: the MCP handler zeroes an unselected section by
// assigning DirtJSON{}, and "present-but-empty" is that contract.
type DirtJSON struct {
	Swept    []string `json:"swept"`
	Reported []string `json:"reported"`
	// ReportedUserContent is a SUBSET of Reported (user memory, expected pending
	// content). Clean() therefore needs no term for it.
	ReportedUserContent []string `json:"reported_user_content"`
	// Deferred are transcript archives whose manifest is not yet on disk and
	// that are younger than the pair grace: in flight, not an error.
	Deferred []string `json:"deferred"`
	// Orphaned are the same shape older than the grace: a capture that died
	// between the two writes and will not complete by itself.
	Orphaned []string `json:"orphaned"`
	// LeftDeparted are artifacts under a departed project's trees: never swept,
	// never committed.
	LeftDeparted []string `json:"left_departed"`
	// OrphanedNotice is OrphanedNotice(Orphaned), the one wording every
	// front-end shares; empty when there are none.
	OrphanedNotice string `json:"orphaned_notice"`
}

// Clean reports whether the working tree holds nothing the scan classified. It
// is the single definition of "clean" for the status report: a tree holding only
// an Orphaned, Deferred or LeftDeparted entry is NOT clean, even though none of
// them is swept or reported as dirt.
func (d DirtJSON) Clean() bool {
	return len(d.Swept) == 0 && len(d.Reported) == 0 &&
		len(d.Deferred) == 0 && len(d.Orphaned) == 0 && len(d.LeftDeparted) == 0
}

// BuildStatusReport assembles the full read-only status report: branch detection,
// ListRemotes + GetRemoteStatus per remote (fetch controls real-vs-cached behind
// counts), and TidyScan dirt classification. It never commits, pushes, or mutates
// the working tree; a fetch only updates .git tracking refs. A non-nil error from
// any remote probe or the tidy scan is propagated.
//
// A host config with git_enabled = false (or an unreadable one) refuses
// before any git runs, fetch or not: the CLI refused status before this
// moved into storage, and parity forbids narrowing either surface.
func BuildStatusReport(vaultPath string, fetch bool) (StatusReport, error) {
	if err := RefuseIfGitDisabled(vaultPath, "report vault status"); err != nil {
		return StatusReport{}, err
	}
	branch := branchOrMain(vaultPath)

	remotes, err := ListRemotes(vaultPath)
	if err != nil {
		return StatusReport{}, err
	}

	rems := make([]RemoteStatusJSON, 0, len(remotes))
	for _, remote := range remotes {
		st, serr := GetRemoteStatus(vaultPath, remote, branch, fetch)
		if serr != nil {
			return StatusReport{}, fmt.Errorf("%s: %w", remote, serr)
		}
		var last *time.Time
		if !st.LastFetched.IsZero() {
			lf := st.LastFetched
			last = &lf
		}
		rems = append(rems, RemoteStatusJSON{
			Remote:      st.Remote,
			Ahead:       st.Ahead,
			AheadKnown:  st.AheadKnown,
			Unpushed:    st.Ahead > 0,
			Behind:      st.Behind,
			BehindKnown: st.BehindKnown,
			Diverged:    st.Diverged,
			Reachable:   st.Reachable,
			RemoteEmpty: st.RemoteEmpty,
			LastFetched: last,
		})
	}

	tidy, err := TidyScan(vaultPath)
	if err != nil {
		return StatusReport{}, err
	}

	var id, name string
	if m, merr := surface.ReadVaultManifest(vaultPath); merr == nil {
		id, name = m.ID, m.Name
	}

	return StatusReport{
		Version:   5,
		Branch:    branch,
		VaultPath: vaultPath,
		ID:        id,
		Name:      name,
		Remotes:   rems,
		Dirt: DirtJSON{
			Swept:               tidy.Swept,
			Reported:            tidy.Reported,
			ReportedUserContent: tidy.ReportedUserContent,
			Deferred:            tidy.Deferred,
			Orphaned:            tidy.Orphaned,
			LeftDeparted:        tidy.LeftDeparted,
			OrphanedNotice:      OrphanedNotice(tidy.Orphaned),
		},
	}, nil
}

// VaultFetchAge reports how long ago the vault's default remote was last fetched,
// derived ENTIRELY from local git plumbing and os.Stat — it is provably
// network-free and therefore safe on the session-start critical path and on
// hosts that may be offline. It invokes only local commands: `git remote`
// (ListRemotes), `git rev-parse` (currentBranch + lastFetched's --git-path), and
// os.Stat of the tracking ref / FETCH_HEAD mtime. It NEVER runs `git fetch`,
// `git ls-remote`, or any command that touches the network.
//
// The default remote is "origin" when present, else the first configured remote.
// When there is no remote, or the tracking ref / FETCH_HEAD cannot be stat'd
// (e.g. never fetched on this host), known is false and age/lastFetched are zero.
// Otherwise known is true, lastFetched is the ref mtime, and age is
// time.Now().Sub(lastFetched).
func VaultFetchAge(vaultPath string) (age time.Duration, fetchedAt time.Time, known bool) {
	remotes, err := ListRemotes(vaultPath) // local `git remote`; (nil,nil) when none
	if err != nil || len(remotes) == 0 {
		return 0, time.Time{}, false
	}
	remote := remotes[0]
	if slices.Contains(remotes, "origin") {
		remote = "origin"
	}
	branch := branchOrMain(vaultPath) // local `git rev-parse`, no network
	fetchedAt = lastFetched(vaultPath, remote, branch)
	if fetchedAt.IsZero() {
		return 0, time.Time{}, false
	}
	return time.Since(fetchedAt), fetchedAt, true
}

// lastFetched returns the mtime of the loose remote-tracking ref
// refs/remotes/<remote>/<branch>, falling back to FETCH_HEAD (updated by every
// fetch) when the ref is packed or absent. Best-effort: returns the zero time
// when neither path can be stat'd. Never fails the status call.
func lastFetched(vaultPath, remote, branch string) time.Time {
	for _, gitPath := range []string{"refs/remotes/" + remote + "/" + branch, "FETCH_HEAD"} {
		p, err := gitCmd(vaultPath, 5*time.Second, "rev-parse", "--git-path", gitPath)
		if err != nil || p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(vaultPath, p)
		}
		if fi, statErr := os.Stat(p); statErr == nil {
			return fi.ModTime()
		}
	}
	return time.Time{}
}
