// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/agentfile"
	"github.com/suykerbuyk/vibe-palace/internal/embedder"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/projectignore"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// Status represents the outcome of a diagnostic check.
type Status int

const (
	Pass Status = iota
	Fail
	Skip
	Info
)

// Result holds the outcome of a single diagnostic check.
type Result struct {
	Name    string
	Status  Status
	Summary string
	Details []string
	Err     error
}

// Run executes all diagnostic checks and returns ordered results.
// The embedder check may block for minutes on first run (model download).
func Run() []Result {
	var results []Result

	_, vaultPath, r := CheckConfig()
	results = append(results, r)

	if r.Status == Fail {
		results = append(results,
			Result{Name: "Vault", Status: Skip},
			Result{Name: "Settings", Status: Skip},
			Result{Name: "Embedder", Status: Skip},
		)
		results = append(results, CheckProject())
		return results
	}

	r = CheckVault(vaultPath)
	results = append(results, r)
	if r.Status == Fail {
		results = append(results,
			Result{Name: "Settings", Status: Skip},
			Result{Name: "Embedder", Status: Skip},
		)
		results = append(results, CheckProject())
		return results
	}

	v := storage.NewVault(vaultPath)

	cfg, r := CheckSettings(v)
	results = append(results, r)
	if r.Status == Fail {
		results = append(results, Result{Name: "Embedder", Status: Skip})
		results = append(results, CheckProject())
		return results
	}

	// The same construction as cmd/vp's newVaultEmbedder, inline because this
	// package cannot import package main. It returns a nil interface on error,
	// never a typed-nil *ONNXEmbedder inside it.
	results = append(results, CheckEmbedder(func() (embedder.Embedder, error) {
		e, err := embedder.NewONNX(
			cfg.EmbedderModel, v.VaultLocalDir()+"/models",
			cfg.EmbedderMaxSeqLen, cfg.EmbedderBatchSize,
		)
		if err != nil {
			return nil, err
		}
		return e, nil
	}))
	results = append(results, CheckProject())
	return results
}

// CheckConfig verifies the config file can be found and parsed.
// Returns the global config file path, the resolved vault path (honoring
// any cwd-local .vibe-palace.toml override), and the check result.
//
// Uses os.Getwd() to resolve any cwd-local override. For explicit-root
// callers (reconcilers, tests), use CheckConfigAt.
func CheckConfig() (configPath, vaultPath string, r Result) {
	cwd, _ := os.Getwd()
	return CheckConfigAt(cwd)
}

// CheckConfigAt is the explicit-root variant of CheckConfig. The root
// argument is used in place of os.Getwd() when resolving any cwd-local
// .vibe-palace.toml vault_path override.
func CheckConfigAt(root string) (configPath, vaultPath string, r Result) {
	r.Name = "Config"

	configPath, err := storage.VaultConfigFilePath()
	if err != nil {
		r.Status = Fail
		r.Summary = fmt.Sprintf("cannot resolve config dir: %v", err)
		r.Err = err
		return
	}

	// ResolveVaultBinding, not ResolveVaultPath: the latter drops
	// Resolution.Warnings, and ADR-012 points the operator at `vp check` to see
	// the resolved vault — so the tier-1 deprecation nudge (ADR-012 Amendment
	// 2026-10-25, Option (b)) must surface here too, not only in `vp status`.
	res, err := storage.ResolveVaultBinding(root)
	if err != nil {
		r.Status = Fail
		r.Err = err
		// Details, not Err — see PrintRows for why Err reaches nobody.
		//
		// "not found / run vp init" is the right remedy ONLY when resolution
		// failed for want of a config. A cwd .vibe-palace.toml that PARSED but
		// was rejected has a config; telling that operator to run `vp init`
		// sends them at the wrong file entirely.
		if errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err) {
			r.Summary = fmt.Sprintf("not found at %s", configPath)
			r.Details = []string{"Run 'vp init' to create config and vault."}
			return
		}
		r.Summary = "vault_path could not be resolved"
		r.Details = []string{err.Error()}
		return
	}
	vaultPath = res.Path

	r.Status = Pass
	r.Summary = configPath
	r.Details = []string{
		fmt.Sprintf("vault_path = %s", res.Path),
		fmt.Sprintf("vault_path source = %s", res.Source),
	}
	// The same prefix `vp status` prints (cmd_status.go), so operators see one
	// vocabulary across both commands.
	for _, w := range res.Warnings {
		r.Details = append(r.Details, "vault binding warning: "+w)
	}
	return
}

// CheckVault verifies the vault directory exists.
func CheckVault(vaultPath string) Result {
	r := Result{Name: "Vault"}

	info, err := os.Stat(vaultPath)
	if err != nil {
		r.Status = Fail
		r.Summary = fmt.Sprintf("%s does not exist", vaultPath)
		r.Details = []string{"Run 'vp init' to create vault."}
		r.Err = err
		return r
	}
	if !info.IsDir() {
		r.Status = Fail
		r.Summary = fmt.Sprintf("%s is not a directory", vaultPath)
		r.Err = fmt.Errorf("%s is not a directory", vaultPath)
		return r
	}

	r.Status = Pass
	r.Summary = fmt.Sprintf("%s (exists)", vaultPath)
	return r
}

// CheckSettings verifies that configuration loads successfully.
// Returns the loaded config and the check result.
func CheckSettings(v *storage.Vault) (storage.Config, Result) {
	r := Result{Name: "Settings"}

	cfg, err := v.LoadConfig("")
	if err != nil {
		r.Status = Fail
		r.Summary = fmt.Sprintf("load config: %v", err)
		r.Err = err
		return cfg, r
	}

	r.Status = Pass
	r.Summary = fmt.Sprintf("model=%s  search_limit=%d", cfg.EmbedderModel, cfg.SearchDefaultLimit)
	return cfg, r
}

// CheckEmbedder verifies that the embedder newEmb constructs can be loaded and
// reports its dimensions. The caller decides what gets constructed: `vp check`
// passes a closure over cmd/vp's newVaultEmbedder seam (the configured ONNX
// model under the vault's machine-local models directory, which on a cold
// cache is a ~90 MB download), so the cmd/vp tests can substitute a stub there
// and never load the model; the internal/check model test passes the real
// ONNX constructor.
//
// A construction error or a Dimensions error is a Fail; the embedder is always
// closed once constructed.
func CheckEmbedder(newEmb func() (embedder.Embedder, error)) Result {
	r := Result{Name: "Embedder"}

	emb, err := newEmb()
	if err != nil {
		r.Status = Fail
		r.Summary = fmt.Sprintf("load model: %v", err)
		r.Err = err
		return r
	}
	if emb == nil {
		r.Status = Fail
		r.Summary = "load model: constructor returned no embedder and no error"
		return r
	}
	defer emb.Close()

	dims, err := emb.Dimensions()
	if err != nil {
		r.Status = Fail
		r.Summary = fmt.Sprintf("embedder dimensions: %v", err)
		r.Err = err
		return r
	}

	r.Status = Pass
	r.Summary = fmt.Sprintf("ONNX loaded, %d dimensions", dims)
	return r
}

// CheckGit checks git availability and vault repo status. gitEnabled and
// readErr are storage.HostGitEnabled's result. Git itself is optional, so a
// disabled or missing git is Info, never Fail. An unreadable git_enabled IS
// Fail: every vault git operation refuses on it, and the row must say the file
// is broken rather than claim the operator disabled git.
func CheckGit(vaultPath string, gitEnabled bool, readErr error) Result {
	r := Result{Name: "Git"}

	if readErr != nil {
		r.Status = Fail
		r.Summary = "git_enabled is unreadable — every vault git operation refuses until the host config is readable"
		r.Details = []string{readErr.Error()}
		r.Err = readErr
		return r
	}

	if !gitEnabled {
		// The rule, not a list of callers: a list of what honours or ignores
		// the setting rotted every time a caller was added (it omitted split,
		// merge and freshness by the time the rule moved into storage).
		r.Status = Info
		r.Summary = "disabled (git_enabled = false) — vp commits, pushes, pulls and fetches nothing in this vault"
		r.Details = []string{
			"git_enabled = false stops vp committing, pushing, pulling or fetching this vault on both CLI and MCP; " +
				"post-write commits are skipped, template reset refuses, config prune is skipped; " +
				"local read-only probes still run.",
			"Exception: the project-repo freshness check (vp_repo_freshness, and vp_bootstrap_context's " +
				"project_repo_path) fetches whatever path it is given, including this vault's if a caller passes it.",
		}
		return r
	}

	if !storage.GitAvailable() {
		r.Status = Info
		r.Summary = "git not found in PATH"
		return r
	}

	if !storage.GitIsRepo(vaultPath) {
		r.Status = Info
		r.Summary = "vault is not a git repository"
		return r
	}

	// Check for configured remotes.
	cmd := exec.Command("git", "-C", vaultPath, "remote")
	cmd.Env = storage.SafeGitEnv()
	out, err := cmd.Output()
	if err != nil {
		r.Status = Info
		r.Summary = "no remotes configured"
		return r
	}

	var remotes []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			remotes = append(remotes, line)
		}
	}
	if len(remotes) == 0 {
		r.Status = Info
		r.Summary = "no remotes configured"
		return r
	}

	r.Status = Pass
	r.Summary = fmt.Sprintf("remotes: %s", strings.Join(remotes, ", "))
	return r
}

// CheckConfigStaleness checks whether the user's config is missing keys
// present in the canonical defaults. Returns Info with a list of missing
// settings, or Skip if the config is up to date.
func CheckConfigStaleness(configPath string) Result {
	r := Result{Name: "Config Staleness"}

	missing, err := storage.DetectMissingKeys(configPath)
	if err != nil {
		r.Status = Skip
		r.Summary = fmt.Sprintf("cannot check: %v", err)
		return r
	}

	if len(missing) == 0 {
		r.Status = Pass
		r.Summary = "config is up to date"
		return r
	}

	r.Status = Info
	r.Summary = fmt.Sprintf("%d new setting(s) available", len(missing))
	r.Details = append(r.Details, "Run 'vp config upgrade' to add them.")
	for _, k := range missing {
		r.Details = append(r.Details, "  "+k)
	}
	return r
}

// CheckConfigDocs reports the optional/documented tier — keys shipped COMMENTED
// in the template (storage.OptionalDocKeys) that the user's config does not yet
// carry. They are inert (commented → resolve to their defaults), so this is NOT a
// nag and is kept textually and structurally distinct from CheckConfigStaleness:
// a separate row that never enters the "new setting(s) available" count.
// `vp config upgrade` copies them in as documentation. Info when any are absent,
// Skip when the config already documents them all (or on a read error).
func CheckConfigDocs(configPath string) Result {
	r := Result{Name: "Config Docs"}

	defaults, err := storage.DefaultsTomlContent()
	if err != nil {
		r.Status = Skip
		r.Summary = fmt.Sprintf("cannot check: %v", err)
		return r
	}
	missing, err := storage.DetectOptionalDocKeys(configPath, storage.TemplateTomlContent(), defaults)
	if err != nil {
		r.Status = Skip
		r.Summary = fmt.Sprintf("cannot check: %v", err)
		return r
	}
	if len(missing) == 0 {
		r.Status = Skip
		r.Summary = "optional settings already documented"
		return r
	}

	r.Status = Info
	r.Summary = fmt.Sprintf("%d optional setting(s) documented", len(missing))
	r.Details = append(r.Details,
		"Inert commented examples — they resolve to defaults and need no action. Run 'vp config upgrade' to copy them into your config as documentation.")
	for _, k := range missing {
		r.Details = append(r.Details, "  "+k)
	}
	return r
}

// CheckProject checks whether a project is detected in the current directory.
// This always returns Info status — it never causes a failure.
//
// Uses os.Getwd() as the project root. For explicit-root callers
// (reconcilers, tests), use CheckProjectAt.
func CheckProject() Result {
	cwd, _ := os.Getwd()
	return CheckProjectAt(cwd)
}

// CheckProjectAt is the explicit-root variant of CheckProject. The root
// argument is used in place of os.Getwd() when detecting the project and
// deciding which detection strategy surfaced it.
func CheckProjectAt(root string) Result {
	r := Result{Name: "Project"}
	r.Status = Info

	slug, err := project.DetectProject(root)
	if err != nil {
		r.Summary = "no project detected (not in a project directory)"
		return r
	}

	if _, cfgErr := findProjectConfig(root); cfgErr == nil {
		r.Summary = fmt.Sprintf("%s (from %s)", slug, project.ConfigFileName)
	} else {
		r.Summary = fmt.Sprintf("%s (from directory name)", slug)
	}
	return r
}

// CheckAgentDrift reports whether any detected agent-context file in
// projectRoot contains non-whitespace content outside the managed
// vibe-palace block. This is a warning-only check (Status: Info) — the
// user can migrate via `vp absorb`, or suppress per-file with a
// `<!-- vibe-palace:allow-local -->` marker.
func CheckAgentDrift(projectRoot string) Result {
	r := Result{Name: "Agent-file drift"}
	r.Status = Pass

	targets, _ := agentfile.Detect(projectRoot)
	if len(targets) == 0 {
		r.Status = Skip
		r.Summary = "no agent-context files detected"
		return r
	}

	const allowMarker = "vibe-palace:allow-local"
	var dirty, dirtyTracked []string
	for _, t := range targets {
		data, err := os.ReadFile(t.Path)
		if err != nil {
			continue
		}
		if bytes.Contains(data, []byte(allowMarker)) {
			continue
		}
		start, end := agentfile.FindBlock(data)
		var outside []byte
		if start < 0 {
			outside = data
		} else {
			outside = append([]byte{}, data[:start]...)
			if end <= len(data) {
				outside = append(outside, data[end:]...)
			}
		}
		if hasNonWhitespace(outside) {
			// A file git tracks is the team's: absorb refuses it, so the remedy
			// for it is different (internal/absorb/writer.go). Unknown ownership
			// is treated as tracked: never point at a command that may refuse.
			if tr, terr := agentfile.IsTracked(projectRoot, t); terr != nil || tr {
				dirtyTracked = append(dirtyTracked, t.DisplayName)
			} else {
				dirty = append(dirty, t.DisplayName)
			}
		}
	}
	if len(dirty) == 0 && len(dirtyTracked) == 0 {
		r.Summary = "all agent-context files are clean"
		return r
	}
	r.Status = Info
	r.Summary = fmt.Sprintf("%d file(s) hold content outside the managed block", len(dirty)+len(dirtyTracked))
	for _, d := range dirty {
		r.Details = append(r.Details, "  "+d)
	}
	for _, d := range dirtyTracked {
		r.Details = append(r.Details, "  "+d+" (tracked by git, or ownership unknown: not the operator's to migrate, vp leaves it alone)")
	}
	if len(dirty) > 0 {
		r.Details = append(r.Details,
			"Run `vp absorb` to migrate into the vault, or add `<!-- vibe-palace:allow-local -->` to suppress.")
	}
	if len(dirtyTracked) > 0 {
		r.Details = append(r.Details,
			"A tracked file is not migrated by `vp absorb` (it refuses it); its content stays with the team. Nothing to run.")
	}
	return r
}

// CheckTrackedMarkerVaultPath reports a .vibe-palace.toml that is committed to
// its repository AND sets vault_path (ADR-012: a tracked marker is identity
// only). A path is a fact about one host, so a committed one is false on every
// other host that shares the repo; the per-host binding belongs in the global
// config's [project_vaults].
//
// This row is a FRIENDLY PRE-FLIGHT, not the enforcement point. Under ADR-012
// Option (b) the resolver REFUSES a git-tracked marker that carries vault_path
// (fail-closed, in CLI + MCP startup + vp hook): such a checkout will not
// resolve its vault at all until the key is removed. This row names the fix
// before the caller hits that refusal.
//
// Info, never Fail, like CheckProjectGitignore, and for the same reason it is
// CLI-only: it inspects the caller's checkout, which the MCP vp_check (bound to
// the server's vault) cannot see. The marker is found by the resolver's own
// walk (storage.CwdMarker), so the file reported is the file that binds the
// vault.
func CheckTrackedMarkerVaultPath(cwd string) Result {
	r := Result{Name: "Tracked marker vault_path", Status: Pass}
	marker, vaultPath, err := storage.CwdMarker(cwd)
	switch {
	case err != nil:
		r.Status = Info
		r.Summary = "could not read the marker: " + err.Error()
		return r
	case marker == "":
		r.Status = Skip
		r.Summary = "no .vibe-palace.toml above this directory"
		return r
	}
	tracked, err := gitTracksFile(marker)
	switch {
	case err != nil:
		r.Status = Skip
		r.Summary = "not in a git work tree: " + marker
		return r
	case !tracked:
		r.Summary = "marker is not committed: " + marker
		return r
	case vaultPath == "":
		r.Summary = "committed marker names no vault_path: " + marker
		return r
	}
	r.Status = Info
	r.Summary = "a committed .vibe-palace.toml sets vault_path"
	r.Details = []string{
		fmt.Sprintf("  %s: vault_path = %q", marker, vaultPath),
		"A committed marker is identity only (ADR-012): the path is true on this host and false on every other " +
			"host that shares the repository. The resolver now REFUSES a git-tracked marker that carries vault_path " +
			"(fail-closed) — this checkout will not resolve its vault until you remove the key. Remove it and bind " +
			"the project on each host in the global config instead:",
		"  [project_vaults]",
		"  <project> = \"<this host's vault path>\"",
		"For a throwaway/rehearsal tree, put vault_path in the gitignored .vibe-palace/local.toml instead (tier 1).",
	}
	return r
}

// gitTracksFile reports whether path is tracked by the git repository that
// contains it. An error means there is no work tree to ask (or git failed).
func gitTracksFile(path string) (bool, error) {
	cmd := exec.Command("git", "-C", filepath.Dir(path), "ls-files", "-z", "--", filepath.Base(path))
	cmd.Env = storage.SafeGitEnv("GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return false, err
	}
	return len(out) > 0, nil
}

// CheckProjectGitignore reports whether the project repo-root .gitignore
// is missing any of the canonical vp-owned host-local artifact patterns —
// storage.CanonicalProjectGitignorePatterns is the specification, and this
// comment deliberately does not restate it: the omission this check was blind
// to (the Codex /.agents/ shim dir) was first mis-read from a prose census
// just like this one. The set is both the thing reconciled and the oracle
// this check reports from, so a missing member is invisible here until it is
// added there; TestCheckProjectGitignore_MissingAgents pins one member
// against exactly that.
//
// This is an advisory check (Status: Info) — never Fail — pointing the user at
// `vp commands upgrade --overwrite` (or `vp init`) to self-heal. A clean file
// is Pass. The remedy names --overwrite because a non-TTY run without it
// reconciles nothing, and it is safe to name: since
// upgrade-overwrite-resets-vault-template-overrides, --overwrite accepts only
// vp-owned changes and never resets a vault Templates/ override.
func CheckProjectGitignore(projectRoot string) Result {
	r := Result{Name: "Project .gitignore", Status: Pass}
	plan, perr := projectignore.BuildPlan(projectRoot)
	if perr != nil {
		r.Status = Info
		r.Summary = "could not tell what git tracks: " + perr.Error()
		return r
	}
	var missing []string
	var err error
	if plan.Repo && (plan.GitignoreTracked || len(plan.Skipped) > 0) {
		// The team owns something vp would otherwise ignore: judge by what git
		// effectively ignores (.gitignore AND the shared info/exclude, negations
		// honoured), not by whether a line is present in one file.
		missing, err = missingEffective(projectRoot, plan.Lines)
	} else {
		missing, err = storage.MissingProjectGitignorePatterns(projectRoot)
	}
	if err != nil {
		r.Status = Info
		r.Summary = "could not read .gitignore: " + err.Error()
		return r
	}
	var hides []string
	if plan.Repo {
		hides = hiddenTrackedDetails(projectRoot)
	}
	if plan.Repo {
		if m := localClaudeVisible(projectRoot); m != "" {
			missing = append(missing, m)
		}
	}
	if len(missing) == 0 && len(hides) == 0 {
		r.Summary = "host-local vp artifacts ignored"
		for _, s := range plan.Skipped {
			r.Details = append(r.Details, fmt.Sprintf("broad pattern %s not written: %s", s.Pattern, s.Why))
		}
		return r
	}
	r.Status = Info
	if len(hides) > 0 {
		r.Summary = "an ignore rule hides new files under a tracked directory"
		r.Details = append(r.Details, hides...)
	}
	if len(missing) > 0 {
		if len(hides) == 0 {
			r.Summary = fmt.Sprintf("%d canonical entry(ies) missing", len(missing))
		}
		for _, m := range missing {
			r.Details = append(r.Details, "  missing: "+m)
		}
		// Only when nothing hides tracked paths: that command cannot fix a hiding
		// rule, and the advice would read as if it could.
		if len(hides) == 0 {
			r.Details = append(r.Details,
				"Run `vp commands upgrade --overwrite` (or `vp init`) to reconcile the project ignore lines.")
		}
	}
	return r
}

// localClaudeVisible reports a CLAUDE.local.md that vp's block lives in (the team
// tracks CLAUDE.md) but that git would show as untracked: the personal file must
// be excluded for this clone. "" when there is nothing to report.
func localClaudeVisible(root string) string {
	own, err := storage.ProjectOwnership(root, "CLAUDE.md", agentfile.LocalClaudeFile)
	if err != nil || !own.IsTracked("CLAUDE.md") || own.IsTracked(agentfile.LocalClaudeFile) {
		return ""
	}
	if _, err := os.Lstat(filepath.Join(root, agentfile.LocalClaudeFile)); err != nil {
		return ""
	}
	v, err := storage.GitPathIgnoreVerdicts(root, []string{agentfile.LocalClaudeFile})
	if err != nil || v[agentfile.LocalClaudeFile].Ignored {
		return ""
	}
	return "/" + agentfile.LocalClaudeFile + " (personal file holding vp's block; belongs in this clone's .git/info/exclude)"
}

// missingEffective returns the lines whose probe path git does not effectively
// ignore, by any source.
func missingEffective(root string, lines []string) ([]string, error) {
	if len(lines) == 0 {
		return nil, nil
	}
	probes := make([]string, len(lines))
	for i, l := range lines {
		probes[i] = projectignore.Probe(l)
	}
	v, err := storage.GitPathIgnoreVerdicts(root, probes)
	if err != nil {
		return nil, err
	}
	var missing []string
	for i, l := range lines {
		if !v[probes[i]].Ignored {
			missing = append(missing, l)
		}
	}
	return missing, nil
}

// hiddenTrackedDetails reports, for each vp-covered directory that holds tracked
// files, an ignore rule that would hide a NEW file there. Matching is effective:
// .gitignore and the shared info/exclude are both read by git, negations are
// honoured. It names the deciding rule and whether it is committed (in HEAD),
// uncommitted (worktree only) or local to this clone (info/exclude). Read-only,
// and its remedy never suggests the commands that create such a rule.
func hiddenTrackedDetails(root string) []string {
	dirs := []string{".claude", ".grok", ".agents"}
	own, err := storage.ProjectOwnership(root, dirs...)
	if err != nil || !own.Repo {
		return nil
	}
	var tracked, probes []string
	for _, d := range dirs {
		if own.IsTracked(d) {
			tracked = append(tracked, d)
			probes = append(probes, d+"/vp-probe-x")
		}
	}
	if len(tracked) == 0 {
		return nil
	}
	v, err := storage.GitPathIgnoreVerdicts(root, probes)
	if err != nil {
		return nil
	}
	var out []string
	for i, d := range tracked {
		vd := v[probes[i]]
		if !vd.Ignored {
			continue
		}
		where := ruleOrigin(root, vd)
		out = append(out, fmt.Sprintf("  %s/ holds tracked files, but %s:%d `%s` (%s) would hide a new file there",
			d, vd.Source, vd.Line, vd.Pattern, where))
	}
	if len(out) > 0 {
		out = append(out, "Remove the rule, narrow it, or add a `!` exception; vp does not edit a rule it did not write.")
	}
	return out
}

// isGlobalExclude reports whether source is git's global excludes file
// (core.excludesFile, else git's own default $XDG_CONFIG_HOME/git/ignore or
// ~/.config/git/ignore), compared by resolved path. Such a rule belongs to this
// host, not to the repository, so it is never "committed" or "uncommitted".
func isGlobalExclude(root, source string) bool {
	global := ""
	cmd := exec.Command("git", "-C", root, "config", "--get", "core.excludesFile")
	cmd.Env = storage.SafeGitEnv("GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.Output(); err == nil {
		global = strings.TrimSpace(string(out))
	}
	home, _ := os.UserHomeDir()
	switch {
	case strings.HasPrefix(global, "~/") && home != "":
		global = filepath.Join(home, global[2:])
	case global == "":
		if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
			global = filepath.Join(x, "git", "ignore")
		} else if home != "" {
			global = filepath.Join(home, ".config", "git", "ignore")
		}
	}
	if global == "" || source == "" {
		return false
	}
	resolve := func(p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	return resolve(global) == resolve(source)
}

// ruleOrigin says whether the deciding rule is local to this clone, committed, or
// only in the work tree.
func ruleOrigin(root string, v storage.IgnoreVerdict) string {
	if strings.HasSuffix(filepath.ToSlash(v.Source), "info/exclude") {
		return "local exclude, this clone only"
	}
	if isGlobalExclude(root, v.Source) {
		return "global git excludes, this host only"
	}
	rel := v.Source
	if filepath.IsAbs(rel) {
		if r, err := filepath.Rel(root, rel); err == nil {
			rel = r
		}
	}
	cmd := exec.Command("git", "-C", root, "show", "HEAD:"+filepath.ToSlash(rel))
	cmd.Env = storage.SafeGitEnv("GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			if l == v.Pattern {
				return "committed"
			}
		}
	}
	return "uncommitted"
}

// CheckGitPostCommitHook reports whether the project repo carries the
// vibe-palace post-commit hook that reaps a consumed commit.msg. It is the
// REPORT half of the pair — `vp init` and `vp commands upgrade` are the repair
// halves, exactly as CheckProjectGitignore above reports what those two
// reconcile. An existing clone never re-runs `vp init`, so without this row a
// missing hook is invisible: git emits no diagnostic for a hook that is not
// there.
//
// Advisory (Info), never Fail. A repo without the hook is not damaged — it is
// the pre-hook status quo, where the operator must remember `&& rm commit.msg`.
// That is the distinction from CheckSurfaceMergeDriver, the one hard Fail in
// this file: that check reports LEFTOVER DAMAGE from a deleted feature, where
// git silently text-merges a file it was told to merge specially. Absence of an
// improvement and presence of a silent breakage are not the same severity.
//
// A refusal (foreign hook, shared core.hooksPath) is reported as Info too, with
// the reason: those are states a human decides about, and neither `vp init` nor
// this check will ever write through them.
func CheckGitPostCommitHook(projectRoot string) Result {
	r := Result{Name: "Git commit.msg hook"}
	rep := storage.InspectPostCommitHook(projectRoot)
	switch rep.Status {
	case storage.HookCurrent:
		r.Status = Pass
		r.Summary = rep.Detail
	case storage.HookNoRepo:
		r.Status = Skip
		r.Summary = rep.Detail
	case storage.HookMissing, storage.HookStale:
		r.Status = Info
		r.Summary = rep.Detail
		r.Details = append(r.Details,
			"  a leftover commit.msg relands its message on the NEXT `git commit -F`",
			"Run `vp commands upgrade --overwrite` (or `vp init`) to install it; `/wrap` installs it too.")
	default:
		r.Status = Info
		r.Summary = rep.Detail
	}
	return r
}

func hasNonWhitespace(data []byte) bool {
	for _, b := range data {
		if b != ' ' && b != '\t' && b != '\n' && b != '\r' {
			return true
		}
	}
	return false
}

// CheckStrayScaffolds scans <vault>/Projects/* for scaffold-only orphan
// projects: directories storage.ClassifyProjectDir judges ProjectScaffoldOnly —
// an init-scaffold marker (either README) and no real content:
// no resume.md, no iterations.md, and no files under sessions/ or tasks/.
// These are typically the residue of a stray `vp init` against the wrong vault
// or an un-isolated test (the recurring `Projects/p/`). A directory the
// classifier cannot judge adds a `<slug>: <err>` detail line. Always Info or
// Pass, never Fail — removal is a human decision. The .surface timestamp is
// surfaced as provenance so the operator can judge.
func CheckStrayScaffolds(v *storage.Vault) Result {
	r := Result{Name: "Stray scaffolds"}
	projectsDir := filepath.Join(v.Root, "Projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if os.IsNotExist(err) {
			r.Status = Pass
			r.Summary = "no Projects/ directory"
			return r
		}
		r.Status = Info
		r.Summary = fmt.Sprintf("scan Projects/: %v", err)
		return r
	}

	var stray, unclassified []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		state, cerr := storage.ClassifyProjectDir(v.Root, name)
		if cerr != nil {
			unclassified = append(unclassified, fmt.Sprintf("%s: %v", name, cerr))
			continue
		}
		if state != storage.ProjectScaffoldOnly {
			continue
		}
		dir := filepath.Join(projectsDir, name)
		row := name
		if s, serr := surface.ReadStamp(dir); serr == nil && s.LastWriteAt != "" {
			row = fmt.Sprintf("%s (scaffolded %s)", name, s.LastWriteAt)
		}
		stray = append(stray, row)
	}

	if len(stray) == 0 && len(unclassified) == 0 {
		r.Status = Pass
		r.Summary = "none"
		return r
	}
	sort.Strings(stray)
	sort.Strings(unclassified)
	r.Status = Info
	switch {
	case len(stray) > 0 && len(unclassified) > 0:
		r.Summary = fmt.Sprintf("%d scaffold-only project(s) with no content; %d could not be classified",
			len(stray), len(unclassified))
	case len(stray) > 0:
		r.Summary = fmt.Sprintf("%d scaffold-only project(s) with no content", len(stray))
	default:
		r.Summary = fmt.Sprintf("%d project(s) could not be classified", len(unclassified))
	}
	if len(stray) > 0 {
		r.Details = append([]string{
			"a stray `vp init` or an unused/un-isolated-test project — `rm -rf` from the vault if unwanted:",
		}, stray...)
	}
	r.Details = append(r.Details, unclassified...)
	return r
}

// findProjectConfig walks upward from dir looking for .vibe-palace.toml.
func findProjectConfig(dir string) (string, error) {
	for {
		candidate := dir + "/" + project.ConfigFileName
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("not found")
		}
		dir = parent
	}
}
