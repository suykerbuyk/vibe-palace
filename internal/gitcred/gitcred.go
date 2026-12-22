// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package gitcred decides whether git's own text may be shown after a command
// that talks to a remote. git percent-decodes, truncates and re-reads URLs in
// its messages, so no rule over that text can be complete: when any URL the
// command could use may carry a credential, the text is not shown at all.
package gitcred

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
	"github.com/suykerbuyk/vibe-palace/internal/giterr"
	"github.com/suykerbuyk/vibe-palace/internal/gitproc"
)

// lookupBudget is the one limit on both lookup calls together.
var lookupBudget = 5 * time.Second

var (
	helperRE  = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9+.\-]*::)+`)
	schemeRE  = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9+.\-]*)://`)
	escapeRE  = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)
	safeUser  = regexp.MustCompile(`^[A-Za-z0-9._~\-]*$`)
	safeSCP   = regexp.MustCompile(`^[A-Za-z0-9._~@\-]*$`)
	refspecRE = regexp.MustCompile(`^\+?[^:@]*:refs/`)
	// refLineRE and symrefRE are the ls-remote lines callers parse.
	refLineRE = regexp.MustCompile(`^[0-9a-f]{40,64}\t\S+$`)
	symrefRE  = regexp.MustCompile(`^ref: \S+\tHEAD$`)
)

// MayCarry reports whether a remote URL may hold a password, a query value or
// http(s) userinfo, read as written or percent-decoded once. It over-flags:
// false means there is none.
func MayCarry(u string) bool {
	// A helper::address URL is read both whole and as its address.
	if inner := helperRE.ReplaceAllString(u, ""); inner != u && mayCarryEither(inner) {
		return true
	}
	return mayCarryEither(u)
}

func mayCarryEither(u string) bool {
	decoded := escapeRE.ReplaceAllStringFunc(u, func(e string) string {
		var b byte
		_, _ = fmt.Sscanf(e[1:], "%x", &b)
		return string([]byte{b})
	})
	return mayCarry(u) || mayCarry(decoded)
}

func mayCarry(u string) bool {
	if m := schemeRE.FindStringSubmatch(u); m != nil {
		scheme, rest := strings.ToLower(m[1]), u[len(m[0]):]
		if strings.Contains(rest, "?") {
			return true
		}
		authority, path, _ := strings.Cut(rest, "/")
		if scheme == "file" && authority == "" {
			return false
		}
		// An '@' past the authority is where an unencoded '/' in a password
		// leaves the rest of it.
		if strings.Contains(path, "@") {
			return true
		}
		at := strings.LastIndex(authority, "@")
		if at < 0 {
			return false
		}
		return scheme == "http" || scheme == "https" || !safeUser.MatchString(authority[:at])
	}
	// scp-like only with a ':' before the first '/'; anything else is a path.
	if head, _, _ := strings.Cut(u, "/"); !strings.Contains(head, ":") {
		return false
	}
	user, tail, _ := strings.Cut(u, ":")
	if strings.Contains(user, "@") { // user@host:path
		return !safeSCP.MatchString(user)
	}
	return strings.Contains(tail, "@") // user:secret@host
}

// Display is u as it may be printed: unchanged when it cannot carry a
// credential, otherwise redacted, and masked whole when redaction would leave
// it as it was.
func Display(u string) string {
	if !MayCarry(u) {
		return u
	}
	if r := giterr.RedactRemoteURL(u); r != u {
		return r
	}
	if m := schemeRE.FindString(u); m != "" {
		return m + "***"
	}
	return "***"
}

// Verdict is Look's answer for one command. The zero Verdict shows git's text.
type Verdict struct {
	// notice replaces git's text when set.
	notice     string
	subcommand string
}

// Look reads the URLs the git command argv (without "git") could use, in the
// command's own directory and environment, and decides whether its text may be
// shown. A command that opens no connection is not looked at. Call it BEFORE
// the command, outside the command's own deadline; if the lookup fails, the
// command still runs and its text is withheld.
func Look(dir string, env []string, argv []string) Verdict {
	if !gitenv.IsNetworkSubcommand(argv) {
		return Verdict{}
	}
	i := gitenv.SubcommandIndex(argv)
	sub, globals, args := argv[i], argv[:i], argv[i+1:]
	where := dir
	for j := 0; j+1 < len(globals); j++ {
		if globals[j] == "-C" {
			if filepath.IsAbs(globals[j+1]) {
				where = globals[j+1]
			} else {
				where = filepath.Join(where, globals[j+1])
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), lookupBudget)
	defer cancel()
	name, bad, err := credentialed(ctx, dir, where, env, globals, args)
	switch {
	case err != nil:
		reason := err.Error()
		if ctx.Err() != nil {
			reason = "timed out"
		}
		return Verdict{notice: lookupNotice(reason, sub, where), subcommand: sub}
	case bad != "":
		return Verdict{notice: carriesNotice(name, Display(bad), sub, where), subcommand: sub}
	}
	return Verdict{}
}

// Apply returns what is shown of a command's output and error detail. Empty
// output stays empty, and a successful ls-remote keeps the lines callers parse.
func (v Verdict) Apply(raw, output, detail string, failed bool) (string, string) {
	if v.notice == "" {
		return output, detail
	}
	if !failed && v.subcommand == "ls-remote" {
		var keep []string
		for _, line := range strings.Split(raw, "\n") {
			if refLineRE.MatchString(line) || symrefRE.MatchString(line) {
				keep = append(keep, line)
			}
		}
		return strings.Join(keep, "\n"), ""
	}
	if strings.TrimSpace(raw) == "" {
		return "", ""
	}
	return v.notice, v.notice
}

func carriesNotice(which, shown, sub, dir string) string {
	return fmt.Sprintf("git output withheld: a URL this repository can use may carry a credential (%s: %s). "+
		"For a real credential use an ssh key or a credential helper; if the '@' is only path text, write the URL as git@host:path. "+
		"%s", which, shown, seeIt(sub, dir))
}

func lookupNotice(reason, sub, dir string) string {
	return fmt.Sprintf("git output withheld: vp could not read this repository's remote URLs to check them for credentials (%s). %s",
		reason, seeIt(sub, dir))
}

func seeIt(sub, dir string) string {
	if dir == "" {
		return "Run git " + sub + " yourself to see it."
	}
	return "Run git " + sub + " yourself in " + dir + " to see it."
}

// credentialed returns the first URL the command could use that may carry a
// credential, and what names it. It takes a superset of git's choice: every
// configured URL, the legacy remotes files, the URL arguments, and each of
// those rewritten by every insteadOf rule that prefixes it.
func credentialed(ctx context.Context, dir, where string, env, globals, args []string) (name, url string, err error) {
	config, err := lookup(ctx, dir, env, globals, "config", "--null", "--list")
	if err != nil {
		return "", "", fmt.Errorf("git config: %w", err)
	}
	type candidate struct{ name, url string }
	var cands []candidate
	rules := map[string][]string{} // prefix -> bases
	for _, entry := range strings.Split(config, "\x00") {
		key, value, ok := strings.Cut(entry, "\n")
		if !ok {
			continue
		}
		section, rest, _ := strings.Cut(key, ".")
		last := strings.LastIndex(rest, ".")
		sub, variable := "", rest
		if last >= 0 {
			sub, variable = rest[:last], rest[last+1:]
		}
		switch {
		case section == "remote" && (variable == "url" || variable == "pushurl"):
			cands = append(cands, candidate{fmt.Sprintf("remote %q", sub), value})
		case section == "remote" && variable == "pushdefault",
			section == "branch" && (variable == "remote" || variable == "pushremote"),
			section == "submodule" && variable == "url":
			cands = append(cands, candidate{"a configured URL", value})
		case section == "url" && (variable == "insteadof" || variable == "pushinsteadof"):
			rules[value] = append(rules[value], sub)
		}
	}

	// Legacy .git/remotes and .git/branches files resolve as remotes but show
	// in neither the config nor `git remote`.
	common, err := lookup(ctx, dir, env, globals, "rev-parse", "--git-common-dir")
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return "", "", ctx.Err()
	case errors.As(err, &exit): // not in a repository
	case err != nil:
		return "", "", fmt.Errorf("git rev-parse: %w", err)
	default:
		common = strings.TrimSuffix(common, "\n")
		if !filepath.IsAbs(common) {
			common = filepath.Join(where, common)
		}
		for _, kind := range []string{"remotes", "branches"} {
			entries, err := os.ReadDir(filepath.Join(common, kind))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", "", err
			}
			for _, e := range entries {
				data, err := os.ReadFile(filepath.Join(common, kind, e.Name()))
				if err != nil {
					return "", "", err
				}
				for _, line := range strings.Split(string(data), "\n") {
					for _, prefix := range []string{"URL:", "Push:", "Pull:"} {
						line = strings.TrimPrefix(line, prefix)
					}
					if line = strings.TrimSpace(line); line != "" && !refspecRE.MatchString(line) {
						cands = append(cands, candidate{fmt.Sprintf("remote %q", e.Name()), line})
					}
				}
			}
		}
	}

	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			_, a, _ = strings.Cut(a, "=")
		}
		if a != "" && !refspecRE.MatchString(a) {
			cands = append(cands, candidate{"the URL given", a})
		}
	}

	for _, c := range cands {
		all := []string{c.url}
		for prefix, bases := range rules {
			if rest, ok := strings.CutPrefix(c.url, prefix); ok {
				for _, base := range bases {
					all = append(all, base+rest)
				}
			}
		}
		for _, u := range all {
			if MayCarry(u) {
				return c.name, u, nil
			}
		}
	}
	return "", "", nil
}

// lookup runs one local git command as the looked-at command will run.
func lookup(ctx context.Context, dir string, env, globals []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append(append([]string{}, globals...), args...)...)
	cmd.Dir = dir
	// env is the command's own, already built through SafeGitEnv.
	cmd.Env = append(gitenv.SafeGitEnv(), env...)
	out, err := gitproc.Output(cmd)
	return string(out), err
}
