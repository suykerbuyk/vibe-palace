// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
	"github.com/suykerbuyk/vibe-palace/internal/gitproc"
	slugpkg "github.com/suykerbuyk/vibe-palace/internal/slug"
)

// ConfigFileName is the name of the per-project configuration file: the TRACKED
// identity marker. Under ADR-012 Amendment (2026-10-25, Option (b) structural
// split) it carries identity + version ONLY; the host vault override lives in
// LocalOverrideName instead.
const ConfigFileName = ".vibe-palace.toml"

// LocalOverrideName is the per-directory, gitignored tier-1 vault override,
// relative to the directory it sits in. ADR-012 Amendment (2026-10-25) moved the
// Tier-1 `vault_path` lever OUT of the tracked identity marker and into this
// file, so a committed marker never carries a host path. It is scoped to
// throwaway/rehearsal trees; the normal per-host binding is the global
// [project_vaults] tier keyed on the marker's identity.
const LocalOverrideName = ".vibe-palace/local.toml"

// manifestFiles are ecosystem manifest files that mark a directory as a
// project even without a `.git` directory. Order is stable/alphabetical;
// detection picks the first one found.
var manifestFiles = []string{
	"Cargo.toml",
	"go.mod",
	"package.json",
	"pom.xml",
	"pyproject.toml",
}

// ProjectSignal identifies which evidence marked a directory as a project.
// Empty string means "no signal"; forceSkip callers should test that first.
type ProjectSignal string

const (
	SignalNone          ProjectSignal = ""
	SignalVibeConfig    ProjectSignal = ".vibe-palace.toml"
	SignalGit           ProjectSignal = ".git"
	SignalCargoToml     ProjectSignal = "Cargo.toml"
	SignalGoMod         ProjectSignal = "go.mod"
	SignalPackageJSON   ProjectSignal = "package.json"
	SignalPomXML        ProjectSignal = "pom.xml"
	SignalPyprojectToml ProjectSignal = "pyproject.toml"
)

// DetectSignal returns the first project signal found in dir (non-recursive
// for manifest files; walking upward for .vibe-palace.toml). If dir resolves
// to $HOME or the filesystem root, returns SignalNone regardless — those
// directories are force-skipped because running project-init there would
// pollute unrelated state.
//
// Precedence (first match wins):
//  1. .vibe-palace.toml (cwd or any parent — re-init case)
//  2. .git/ in cwd
//  3. Manifest files in cwd, in the order given by manifestFiles
func DetectSignal(dir string) ProjectSignal {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return SignalNone
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		resolved = abs
	}
	resolved = filepath.Clean(resolved)

	if isForceSkipDir(resolved) {
		return SignalNone
	}

	homeBoundary, _ := resolvedHome()
	if _, err := findMarkerUpward(resolved, homeBoundary); err == nil {
		return SignalVibeConfig
	}

	if _, err := os.Stat(filepath.Join(resolved, ".git")); err == nil {
		return SignalGit
	}

	for _, name := range manifestFiles {
		if _, err := os.Stat(filepath.Join(resolved, name)); err == nil {
			return ProjectSignal(name)
		}
	}

	return SignalNone
}

// resolvedHome returns the symlink-resolved, cleaned absolute path of the
// user's home directory, and whether it could be determined. It is both the
// force-skip target (isForceSkipDir) and the boundary at which the
// .vibe-palace.toml marker walk stops (findMarkerUpward): a marker located
// exactly at $HOME is ignored and the walk never climbs above it. Resolving
// symlinks here keeps the boundary comparison exact even when $HOME itself is
// a symlink (as it was for the dotfile-manager case that motivated this).
func resolvedHome() (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		resolved = home
	}
	return filepath.Clean(resolved), true
}

// isForceSkipDir reports whether dir is a directory where project-init
// must never run regardless of signals present (user's $HOME or fs root).
func isForceSkipDir(dir string) bool {
	if dir == "/" {
		return true
	}
	if home, ok := resolvedHome(); ok && home == dir {
		return true
	}
	return false
}

// DetectProject determines the project name for the given working directory.
// Detection priority:
//  1. .vibe-palace.toml in cwd or any parent directory
//  2. Git remote URL heuristics (origin remote)
//  3. Directory basename of cwd
//
// The returned name is validated as a slug. Callers that must not invent a
// slug on a weak signal should use DetectProjectHighConfidence instead.
func DetectProject(cwd string) (string, error) {
	if slug, err := DetectProjectHighConfidence(cwd); err == nil {
		return slug, nil
	} else if !strings.Contains(err.Error(), "no high-confidence project signal") {
		// Invalid config name etc. — preserve DetectProject's historical
		// fail-loud behavior rather than falling through to basename.
		// err is non-nil here because the == nil branch returned.
		return "", err
	}

	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return "", fmt.Errorf("resolve cwd: %w", err)
	}
	// Strategy 3: directory basename.
	slug := slugify(filepath.Base(cwd))
	if slug == "" {
		return "", fmt.Errorf("cannot detect project name from directory %q", cwd)
	}
	if err := slugpkg.Validate(slug); err != nil {
		return "", fmt.Errorf("directory basename: %w", err)
	}
	return slug, nil
}

// DetectProjectHighConfidence determines the project name for cwd using only
// high-confidence signals — never the directory-basename fallback that
// DetectProject uses as strategy 3. Priority:
//  1. .vibe-palace.toml [project].name in cwd or any parent (bounded at $HOME)
//  2. Git origin remote repository name
//
// Callers that would poison a whole session on a wrong default (e.g.
// vp_bootstrap_context) must use this, not DetectProject. A basename guess
// almost never errors and invents phantom slugs for worktrees whose folder
// name differs from the vault project (ADR-006: absence is not a value).
//
// Strategies 1–2 live only here; DetectProject calls this then adds basename.
func DetectProjectHighConfidence(cwd string) (string, error) {
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return "", fmt.Errorf("resolve cwd: %w", err)
	}

	// Strategy 1: the marker, found and read by the SAME walk and reader the
	// vault resolver uses (LocateMarker), so the project label and the vault
	// binding keyed on it can never come from different files or disagree on
	// the name (ADR-012). The walk is bounded at $HOME so a stray
	// ~/.vibe-palace.toml does not name every directory under the home tree;
	// the git strategy below keeps using the unresolved cwd.
	if m, err := LocateMarker(cwd); err == nil && m.Name != "" {
		if m.NameErr != nil {
			return "", fmt.Errorf("project name from config: %w", m.NameErr)
		}
		return m.Name, nil
	}
	// No marker, one that cannot be read, or one with no usable name — fall
	// through to git.

	// Strategy 2: git remote heuristics.
	if slug := GitRemoteSlug(cwd); slug != "" {
		return slug, nil
	}

	return "", fmt.Errorf("no high-confidence project signal at %q (need %s [project].name or a git origin remote); pass project explicitly or call vp_list_projects", cwd, ConfigFileName)
}

// resolveDir returns the symlink-resolved, cleaned absolute form of dir — the
// same normalization DetectSignal applies — so a force-skip or boundary
// comparison against it is exact.
func resolveDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

// RequireKnownProject reports whether vault artifacts may be written for slug on
// behalf of the project rooted at repoRoot. It authorizes on EITHER signal of
// legitimacy — a .vibe-palace.toml marker at/above repoRoot whose
// [project].name IS slug, or an already-existing Projects/<slug>/ directory in
// the vault — and refuses only when BOTH are absent. It is the
// write-authorization gate the commit/archive tools and `vp absorb` /
// `vp memory harvest` lacked: those tools derive a slug by cwd basename and
// then lazily scaffold Projects/<slug>/ on first write, so running one in any
// unmanaged directory silently materializes a phantom vault project.
//
// 🔴 The marker arm turns on the NAME, never on presence. A marker is evidence
// for exactly the project it names: standing in a correctly-marked repo for
// project "real" and passing slug "typo" is the phantom-scaffold class this
// gate exists to close, and presence alone would authorize it. A marker whose
// [project].name is empty, unreadable, or not a valid slug names no project, so
// it is not evidence either — those cases fall through to the exists check
// rather than authorizing.
//
// 🔴 A MATCHING MARKER DOES NOT RESURRECT A REMOVED SLUG. When the marker names
// slug but Projects/<slug>/ is absent AND the vault's history shows it existed
// (Departed), the checkout is stale — its project was renamed or removed —
// and the write is refused instead of re-scaffolding the old tree. This
// narrows ruling "1A" of tasks/done/requireknownproject-marker-arm-ignores-the-slug.md
// ("marker name == slug authorizes, including first-ever write / marker-only
// init") in exactly that one case. 1A's rejected alternative (exists-only)
// was rejected because it "breaks wrap/absorb/harvest after marker-only
// `vp init`", and that premise went stale at 8049dfc: `vp init` now always
// scaffolds Projects/<slug>/. Every case 1A protects has no history for the
// slug, so it still authorizes.
//
// A name MISMATCH falls through, it does not refuse: Projects/<slug>/ existing
// is independent evidence, so a rename in progress (marker edited before the
// vault directory is moved) and a deliberate cross-project write from inside a
// marked repo both keep working. What no longer passes is a slug that is
// neither the marker's project nor an existing one.
//
// The name check deliberately does NOT go through DetectProjectHighConfidence:
// that falls back to the git origin basename, which would re-authorize on a
// signal nobody wrote to name a vault project — the junk-project class again,
// one strategy over.
//
// "marker OR exists" is deliberately weaker than the hook's marker-only gate:
// the hook is opportunistic (a false negative is a harmless skipped capture),
// whereas these tools run during a wrap where a false negative BREAKS it — and
// legitimate projects exist in Projects/<slug>/ without a repo-side marker
// (created on another host, or before the project had a checkout here).
//
// The $HOME / filesystem-root force-skip takes precedence over the exists
// branch: a stray Projects/<home-basename>/ left by an earlier mis-scaffold must
// never re-authorize a write rooted at the home tree (the residue this gate
// exists to stop). Pass the resolved repo ROOT, not a subdirectory, so the
// marker walk keys on the right directory.
//
// 🔴 An EMPTY repoRoot means "no repo context", and only the exists branch is
// consulted. It does NOT mean "use the current directory". Callers like
// vp_manage_task take an explicit project SLUG and no path at all, so there is
// no repo to authorize against — and the process cwd is the wrong answer
// twice over: `vp mcp` is long-lived and its cwd is the AI host's launch
// directory rather than any project, and if that happens to be $HOME the
// force-skip above would refuse every write, including for projects that
// plainly exist. Deriving a directory from an absent one is the wrong-vault
// class the bound-vault pattern already rules out; this makes the absence
// explicit instead of letting filepath.Abs("") answer it.
func RequireKnownProject(slug, vaultRoot, repoRoot string) error {
	if strings.TrimSpace(repoRoot) == "" {
		if fi, err := os.Stat(filepath.Join(vaultRoot, "Projects", slug)); err == nil && fi.IsDir() {
			// A directory is not proof the project is here: a departed one's
			// survives a pull holding ignored residue (Departed).
			if d, departed := Departed(vaultRoot, slug); departed {
				return departureRefusal(d, "")
			}
			return nil
		}
		return fmt.Errorf(
			"refusing to write vault artifacts for project %q: no Projects/%s/ in the vault.\n"+
				"This write named the project by slug and carries no repo path, so the slug is "+
				"the only evidence there is — and an unknown one is far more likely a typo or a "+
				"hallucination than a new project.\n"+
				"If the project is real, run `vp init` in its directory first; otherwise check "+
				"the spelling against `vp_list_projects`.",
			slug, slug)
	}
	resolved := resolveDir(repoRoot)
	if isForceSkipDir(resolved) {
		return fmt.Errorf("refusing to write vault artifacts for %q: it is the home directory or filesystem root, not a project — run `vp init` in a project directory", repoRoot)
	}
	// A marker authorizes the project it NAMES and no other. An empty,
	// unreadable or invalid-slug name names nothing, so markerName stays empty
	// and the arm contributes no evidence. Found and read by the one walk and
	// reader (LocateMarker) the resolver and detection share.
	markerPath, _ := FindMarker(resolved)
	var markerErr error
	if markerPath == "" {
		markerErr = fmt.Errorf("%s not found", ConfigFileName)
	}
	markerName := ""
	if markerErr == nil {
		if m, err := ReadMarker(markerPath); err == nil && m.Name != "" && m.NameErr == nil {
			markerName = m.Name
		}
	}
	if markerName != "" && markerName == slug {
		if d, departed := Departed(vaultRoot, slug); departed {
			return departureRefusal(d, markerPath)
		}
		return nil
	}
	if fi, err := os.Stat(filepath.Join(vaultRoot, "Projects", slug)); err == nil && fi.IsDir() {
		// The same rule as the slug-only arm above: a departed project's
		// directory can survive holding residue alone.
		if d, departed := Departed(vaultRoot, slug); departed {
			return departureRefusal(d, "")
		}
		return nil
	}
	switch {
	case markerErr != nil:
		return fmt.Errorf("refusing to write vault artifacts for %q: no %s marker and no Projects/%s/ in the vault — run `vp init` first", repoRoot, ConfigFileName, slug)
	case markerName == "":
		return fmt.Errorf(
			"refusing to write vault artifacts for project %q: the marker %s names no usable project "+
				"(its [project].name is empty or not a valid slug), and there is no Projects/%s/ in the vault.\n"+
				"A marker that names no project is not evidence for this slug — set [project].name, or check "+
				"the spelling against `vp_list_projects`.",
			slug, markerPath, slug)
	default:
		return fmt.Errorf(
			"refusing to write vault artifacts for project %q: the marker %s names project %q, not %q, "+
				"and there is no Projects/%s/ in the vault.\n"+
				"A marker authorizes only the project it names. If %q is real, run `vp init` in its "+
				"directory first; otherwise check the spelling against `vp_list_projects`.",
			slug, markerPath, markerName, slug, slug, slug)
	}
}

// findMarkerUpward walks from dir toward the filesystem root looking for a
// .vibe-palace.toml marker, but STOPS at the home boundary: it never inspects
// or climbs above $HOME. This honors the marker-file template's promise that a
// file at $HOME/.vibe-palace.toml is ignored — so a single stray marker in the
// home directory (e.g. linked there by a dotfile manager) does not enroll the
// entire home tree into auto-capture.
//
// dir must already be symlink-resolved by the caller so the boundary comparison
// is exact. Each non-empty boundary stops the walk; with none (the home
// directory cannot be determined) it degrades to findFileUpward's walk-to-root.
// This bound applies to the marker walk ONLY; the .git walk in gitRemoteName
// still climbs to the filesystem root, since a project legitimately lives above
// $HOME on some hosts.
func findMarkerUpward(dir string, homeBoundaries ...string) (string, error) {
	for {
		for _, b := range homeBoundaries {
			if b != "" && dir == b {
				return "", fmt.Errorf("%s not found (stopped at home boundary)", ConfigFileName)
			}
		}
		candidate := filepath.Join(dir, ConfigFileName)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached filesystem root.
			return "", fmt.Errorf("%s not found", ConfigFileName)
		}
		dir = parent
	}
}

// findLocalOverrideUpward is findMarkerUpward for LocalOverrideName: the SAME
// $HOME-bounded walk. Separate from findMarkerUpward only because it looks for a
// two-segment path (.vibe-palace/local.toml) rather than ConfigFileName.
//
// It is used ONLY for a throwaway tree that has no identity marker. When an
// identity marker exists, the resolver reads the override co-located with it
// (ReadLocalOverrideInDir), NOT via this walk — so a parent override can never
// bind a child checkout that has its own marker (ADR-012 rule 4a).
func findLocalOverrideUpward(dir string, homeBoundaries ...string) (string, error) {
	for {
		for _, b := range homeBoundaries {
			if b != "" && dir == b {
				return "", fmt.Errorf("%s not found (stopped at home boundary)", LocalOverrideName)
			}
		}
		candidate := filepath.Join(dir, LocalOverrideName)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("%s not found", LocalOverrideName)
		}
		dir = parent
	}
}

// findGitTreeFailClosed reports whether a `.git` exists at or above dir, failing
// CLOSED. Unlike the shared findFileUpward — whose "any stat error = keep
// climbing" leniency gitRemoteName depends on — a `.git` candidate whose os.Stat
// fails with anything other than fs.ErrNotExist (EACCES on a parent the process
// cannot traverse, etc.) is returned as (false, error), so IsTrackedMarker
// refuses rather than honor a tracked marker's vault_path in a tree it cannot
// inspect. (true, nil) on the first `.git` found; (false, nil) ONLY when the walk
// reaches the filesystem root with every candidate cleanly absent.
func findGitTreeFailClosed(dir string) (found bool, err error) {
	for {
		candidate := filepath.Join(dir, ".git")
		if _, serr := os.Stat(candidate); serr == nil {
			return true, nil
		} else if !errors.Is(serr, fs.ErrNotExist) {
			return false, fmt.Errorf("stat %s: %w", candidate, serr)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, nil // reached the filesystem root; genuinely no .git
		}
		dir = parent
	}
}

// findFileUpward walks from dir toward the filesystem root looking for a file
// with the given name. Returns the full path if found, or an error.
func findFileUpward(dir, filename string) (string, error) {
	for {
		candidate := filepath.Join(dir, filename)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached filesystem root.
			return "", fmt.Errorf("%s not found", filename)
		}
		dir = parent
	}
}

// IsTrackedMarker reports whether the .vibe-palace.toml at markerPath is tracked
// by the git repository that contains it.
//
// 🔴 FAIL CLOSED. This is the predicate behind ADR-012 Option (b)'s hard refusal
// of a tracked marker that carries vault_path, and the fallback if the resolver
// guesses wrong is the LIVE vault. So:
//   - no git repository above the marker (no .git) → (false, nil): a genuinely
//     non-git tree (a rehearsal fixture, a cp -r scratch) is honored, not refused.
//   - `git ls-files --error-unmatch` exit 0 → (true, nil): tracked. It is the
//     INDEX view, so a force-added gitignored marker counts as tracked — the right
//     call; check-ignore would miss it.
//   - exit 1 → (false, nil): in a repo but not in the index — genuinely untracked.
//   - ANY other outcome (git missing/failed/timed out/disabled, a non-0/non-1
//     exit) → (false, error): the caller REFUSES. This is deliberately NOT the
//     GitPathIsTracked shape (internal/storage/vaultsync.go), which collapses a
//     git fault to (false, nil) and fails open. It mirrors UntrackedAmong's split.
func IsTrackedMarker(markerPath string) (bool, error) {
	dir := filepath.Dir(markerPath)
	base := filepath.Base(markerPath)
	// Establish a git tree at all, FAIL CLOSED. A .git found at or above the
	// marker (a dir for a normal repo, a file for a linked worktree / submodule)
	// means proceed to the index check. The walk honors (false, nil) ONLY when it
	// reaches the filesystem root with every candidate cleanly absent — a
	// genuinely non-git tree. A candidate the process cannot stat (EACCES on a
	// parent it cannot traverse) is NOT "absent": it is (false, error), the same
	// fail-closed branch as a git fault below, so a tracked marker is never honored
	// in a tree we cannot inspect. This is why the shared, LENIENT findFileUpward
	// (any stat error = keep climbing — gitRemoteName relies on that) must NOT be
	// used here.
	found, gerr := findGitTreeFailClosed(dir)
	if gerr != nil {
		return false, gerr
	}
	if !found {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitRemoteTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--literal-pathspecs", "ls-files", "--error-unmatch", "--", base)
	cmd.Dir = dir
	cmd.Env = gitenv.SafeGitEnv("GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := gitproc.Run(cmd)
	if err == nil {
		return true, nil // exit 0: tracked
	}
	if ctx.Err() != nil {
		return false, fmt.Errorf("git ls-files --error-unmatch -- %s in %s: timed out after %s", base, dir, gitRemoteTimeout)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil // exit 1: in a repo, not in the index — untracked
	}
	// git missing from PATH, a disabled/failed exec, or any other exit (e.g. 128
	// "dubious ownership"): fail closed.
	return false, fmt.Errorf("git ls-files --error-unmatch -- %s in %s: %w: %s", base, dir, err, strings.TrimSpace(stderr.String()))
}

// GitRemoteSlug is the slug the origin remote of the git repository containing
// dir names, or "" when there is none, it cannot be read, or it does not
// slugify to a valid slug. It is DetectProjectHighConfidence's second strategy
// on its own; a caller that must not mistake "could not tell" for "none"
// uses GitRemoteSlugChecked.
func GitRemoteSlug(dir string) string {
	slug, _ := GitRemoteSlugChecked(dir)
	return slug
}

// GitRemoteSlugChecked is GitRemoteSlug that says when it could not tell.
//
// ("", nil) means there is definitely no origin slug: dir is in no git
// repository, the repository has no origin remote, or the origin's name does
// not slugify. Any other failure — git missing from PATH, a failed or timed-out
// exec, a repository git refuses to read — is an error, because the vault
// resolver keys a refusal on the answer and must not read "could not run git"
// as "no binding applies" (ADR-012).
func GitRemoteSlugChecked(dir string) (string, error) {
	name, found, err := gitRemoteName(dir)
	if err != nil || !found {
		return "", err
	}
	slug := slugify(name)
	if slug == "" || slugpkg.Validate(slug) != nil {
		return "", nil
	}
	return slug, nil
}

// gitRemoteTimeout bounds the one git exec behind the origin lookup: it runs
// on every vault resolution in a checkout whose host binds a project, and a
// hung git (a stale lock on a network mount) must not hang the hook.
const gitRemoteTimeout = 5 * time.Second

// gitNoSuchRemoteExit is `git remote get-url`'s exit status for a remote that
// does not exist ("error: No such remote 'origin'").
const gitNoSuchRemoteExit = 2

// gitRemoteName extracts the repository name from the origin remote URL of
// the git repository containing dir. It walks upward to find .git first.
// found is false, with no error, when there is no repository or no origin.
func gitRemoteName(dir string) (name string, found bool, err error) {
	// Find the git root by walking upward for .git.
	gitDir, ferr := findFileUpward(dir, ".git")
	if ferr != nil {
		return "", false, nil
	}
	repoRoot := filepath.Dir(gitDir)

	ctx, cancel := context.WithTimeout(context.Background(), gitRemoteTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "remote", "get-url", "origin")
	cmd.Dir = repoRoot
	cmd.Env = gitenv.SafeGitEnv()
	out, err := gitproc.Output(cmd)
	if err != nil {
		var ee *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &ee) && ee.ExitCode() == gitNoSuchRemoteExit {
			return "", false, nil
		}
		if ctx.Err() != nil {
			return "", false, fmt.Errorf("git remote get-url origin in %s: timed out after %s", repoRoot, gitRemoteTimeout)
		}
		return "", false, fmt.Errorf("git remote get-url origin in %s: %w", repoRoot, err)
	}
	return extractRepoName(strings.TrimSpace(string(out))), true, nil
}

// extractRepoName extracts the repository name from a git remote URL.
// Handles SSH (git@host:user/repo.git) and HTTPS (https://host/user/repo.git).
func extractRepoName(url string) string {
	// Strip trailing .git suffix.
	url = strings.TrimSuffix(url, ".git")

	// SSH format: git@github.com:user/repo
	if idx := strings.LastIndex(url, ":"); idx != -1 && !strings.Contains(url, "://") {
		url = url[idx+1:]
	}

	// Take the last path segment.
	if idx := strings.LastIndex(url, "/"); idx != -1 {
		return url[idx+1:]
	}
	return url
}

// nonAlphanumeric matches sequences of characters that are not lowercase
// alphanumeric.
var nonAlphanumeric = regexp.MustCompile(`[^a-z0-9]+`)

// slugify converts a name to a valid slug: lowercase, non-alphanumeric runs
// replaced with single hyphens, leading/trailing hyphens trimmed.
func slugify(name string) string {
	s := strings.ToLower(name)
	s = nonAlphanumeric.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	return s
}
