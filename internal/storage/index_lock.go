// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

// A git killed while writing the index leaves .git/index.lock, and every later
// index write fails on it. vp names the lock, says how to check that no git
// process holds it and how to clear it, and never removes it: another process
// may own it.

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
)

const indexLockName = "index.lock"

// indexLockPath is the absolute path of root's index.lock, through
// `rev-parse --git-path` so a linked worktree's own git dir is the one read.
func indexLockPath(root string) (string, error) {
	p, err := gitCmd(root, gitPathTimeout, "rev-parse", "--git-path", indexLockName)
	if err != nil {
		return "", fmt.Errorf("locate %s: %w", indexLockName, err)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	return filepath.Abs(p)
}

// indexLockGuidance is what a person is told about the lock at path: how old it
// is, why the step stopped, how to check for a holder and how to clear it, in
// goos's own commands.
func indexLockGuidance(path string, age time.Duration, goos string) string {
	check, remove := "pgrep -fl git", "rm "+shellQuote(path)
	switch goos {
	case "linux":
		check = "pgrep -af git"
	case "windows":
		check = "Get-Process git*"
		remove = "Remove-Item -LiteralPath '" + strings.ReplaceAll(path, "'", "''") + "'"
	}
	return fmt.Sprintf("%s exists (%s old). Git cannot write the index while this file exists, so this step cannot continue. "+
		"Another git process may hold it: check with `%s`, and check editors and IDE git integrations, "+
		"and any other machine that shares this directory. Only when no git process is using this repository, remove it: `%s`. "+
		"vp never removes it. Then follow this command's own recovery steps, or re-run it if it gives none.",
		path, max(age, 0).Round(time.Second), check, remove)
}

// indexLockPresent returns the guidance for root's index.lock, or "" when there
// is none.
func indexLockPresent(root string) (string, error) {
	path, err := indexLockPath(root)
	if err != nil {
		return "", err
	}
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", path, err)
	}
	return indexLockGuidance(path, time.Since(fi.ModTime()), runtime.GOOS), nil
}

// indexLockNote is the one annotation of a FAILED git command in root: when
// git's own text (said) names index.lock and the lock is still there, it
// returns "; " and the guidance, otherwise "". The file name is matched because
// git translates the message around it. A probe that fails adds nothing: the
// git error it would have annotated stands on its own.
func indexLockNote(root, said string) string {
	if !strings.Contains(said, indexLockName) {
		return ""
	}
	msg, err := indexLockPresent(root)
	if err != nil || msg == "" {
		return ""
	}
	return "; " + msg
}

// indexWritingSubcommands are the git subcommands that take index.lock to
// write: the ones a deadline kill can leave it behind from. Reads take no lock
// (gitenv.SafeGitEnv sets GIT_OPTIONAL_LOCKS=0). "stash" is absent because vp
// runs only `stash list` and `stash show`; a stash that writes would have to be
// told apart by its mode.
var indexWritingSubcommands = map[string]bool{
	"add": true, "rm": true, "mv": true, "reset": true, "checkout": true,
	"restore": true, "switch": true, "commit": true, "merge": true,
	"update-index": true, "read-tree": true, "cherry-pick": true,
	"revert": true, "rebase": true, "apply": true,
}

// indexLockAfterKill is the guidance to attach when an index-writing git command
// in root is killed at its deadline and an index.lock is present, or "". A killed
// git's text need not name the lock, so the subcommand decides.
func indexLockAfterKill(root string, args []string) string {
	if !indexWritingSubcommands[gitenv.Subcommand(args)] {
		return ""
	}
	msg, err := indexLockPresent(root)
	if err != nil {
		return ""
	}
	return msg
}
