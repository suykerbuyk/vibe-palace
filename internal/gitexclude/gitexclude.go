// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package gitexclude is the one writer of a repository's SHARED info/exclude.
//
// vp hides its own host-local artifacts (the .vp/ scratch tree, and later the
// agent shims it writes into a project) without editing a tracked .gitignore.
// info/exclude is the right home: it lives in the git COMMON directory, so it is
// the same file from the main checkout and from every linked worktree, and it is
// never committed. Several vp processes can write it at once, so every writer
// goes through this package: one named advisory lock in the common directory,
// an exact-line check, an O_APPEND write (never a whole-file rewrite, so a line
// an operator adds meanwhile survives), and an effective-ignore check afterwards
// (a later negation can defeat a line that is present).
//
// Two shapes of use:
//
//   - Open returns a Tx that HOLDS the lock until Commit or Rollback. A caller
//     that wraps the append in a larger transaction (worktree create) keeps the
//     lock across the whole thing and can take back exactly the bytes it added.
//   - EnsureLines is the one-shot: one lock acquisition, append the missing
//     lines, verify, release. It is append-only: a verification failure is
//     REPORTED, never rolled back, because nothing is coupled to the append
//     that a rollback would have to undo.
package gitexclude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/gitenv"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// LockName is the advisory lock, in the git COMMON dir, that serializes every vp
// writer of info/exclude. It uses the project's named-file lock idiom
// (vaultlock.AcquireFileWithTimeout, ADR-003).
const LockName = "vp-ignore.lock"

// LockBudget bounds the wait for that lock. A holder keeps it for one append or
// one `git worktree add`, so contention is brief; the budget only stops a stuck
// holder from hanging a caller forever. A variable so a test can shorten it.
var LockBudget = 10 * time.Second

// Seams a test replaces to inject the two failures a real repository cannot
// produce on demand.
var (
	// openAppend opens the exclude file for appending.
	openAppend = func(path string) (appendFile, error) {
		return os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	}
	// betweenCheckAndAppend runs in EnsureLines after the present-lines read and
	// before the append: the window a missing lock would leave open. A test
	// widens it so a dropped lock is caught on a single run, not only under -count.
	betweenCheckAndAppend = func() {}
	// verdicts is storage.GitPathIgnoreVerdicts, the one git check-ignore.
	verdicts = storage.GitPathIgnoreVerdicts
)

// appendFile is the part of *os.File Append uses; a test substitutes one that
// fails a write part-way or fails the close after a good write.
type appendFile interface {
	WriteString(s string) (int, error)
	Close() error
}

// Tx is an open transaction on the shared info/exclude. It HOLDS the lock until
// Commit or Rollback, so a failed caller can take back exactly the bytes it added
// without un-ignoring something another vp process relied on in the meantime.
type Tx struct {
	root    string
	exclude string // absolute path of the shared info/exclude
	release func() error
	added   string // what Append appended ("<line>\n..."); "" when nothing was added
	sep     string // the newline Append put before it because the file lacked a final one
	existed bool   // info/exclude existed before Append
	done    bool
}

// Open resolves the shared info/exclude of the repository at root (the
// main-worktree path or any linked worktree's: --git-path answers the same shared
// file) and acquires the exclude lock. The caller must Commit or Rollback.
func Open(root string) (*Tx, error) {
	common, err := gitAbsPath(root, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, fmt.Errorf("locate the git directory of %s: %w", root, err)
	}
	exclude, err := gitAbsPath(root, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return nil, fmt.Errorf("locate info/exclude of %s: %w", root, err)
	}
	release, err := vaultlock.AcquireFileWithTimeout(context.Background(),
		filepath.Join(common, LockName), LockBudget)
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", filepath.Join(common, LockName), err)
	}
	return &Tx{root: root, exclude: exclude, release: release}, nil
}

// Path is the absolute path of the shared info/exclude.
func (t *Tx) Path() string { return t.exclude }

// Added reports whether this transaction changed the exclude file.
func (t *Tx) Added() bool { return t != nil && t.added != "" }

// Lines returns the exclude file's lines as git reads them (see Normalize). An
// absent file has none.
func (t *Tx) Lines() ([]string, error) {
	data, err := os.ReadFile(t.exclude)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", t.exclude, err)
	}
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		out = append(out, Normalize(l))
	}
	return out, nil
}

// Normalize returns a line the way git's ignore matching reads it: a trailing
// carriage return and trailing UNESCAPED spaces are insignificant, and leading
// whitespace is significant (a line "  /b/" is a different pattern from "/b/" and
// does not ignore b/). Presence checks compare normalized lines.
func Normalize(l string) string {
	l = strings.TrimSuffix(l, "\r")
	for strings.HasSuffix(l, " ") && !strings.HasSuffix(l, "\\ ") {
		l = l[:len(l)-1]
	}
	return l
}

// Append writes lines to the end of the exclude file in ONE O_APPEND write, with
// a newline first when the file lacked a final one. It is raw: it does not look
// for duplicates (EnsureLines does) and it may be called once per Tx, so Rollback
// has exactly one block of bytes to take back. A short write is truncated away.
func (t *Tx) Append(lines ...string) error {
	if t.added != "" {
		return errors.New("gitexclude: Append called twice on one transaction")
	}
	if len(lines) == 0 {
		return errors.New("gitexclude: Append of no lines")
	}
	var add strings.Builder
	for _, l := range lines {
		if l == "" || strings.ContainsAny(l, "\r\n") {
			return fmt.Errorf("gitexclude: %q is not a single exclude line", l)
		}
		add.WriteString(l + "\n")
	}

	existing, rerr := os.ReadFile(t.exclude)
	switch {
	case rerr == nil:
		t.existed = true
	case os.IsNotExist(rerr):
	default:
		return fmt.Errorf("read %s: %w", t.exclude, rerr)
	}
	sep := ""
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		sep = "\n"
	}
	if err := os.MkdirAll(filepath.Dir(t.exclude), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(t.exclude), err)
	}
	// O_APPEND, never a whole-file rewrite: an operator editing the file at the
	// same moment (who does not take our lock) keeps their line, and an existing
	// file keeps its mode.
	f, err := openAppend(t.exclude)
	if err != nil {
		return fmt.Errorf("open %s: %w", t.exclude, err)
	}
	payload := sep + add.String()
	n, werr := f.WriteString(payload)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		err := fmt.Errorf("append to %s: %w", t.exclude, errors.Join(werr, cerr))
		if werr != nil && n > 0 {
			// A short write left a torn line. Cut it back ONLY when the file is
			// exactly what we saw plus what we wrote: any other size means an
			// operator wrote meanwhile (they do not take our lock), and their
			// bytes are not ours to cut.
			err = errors.Join(err, t.cutTornWrite(len(existing), n))
		} else if werr != nil && !t.existed {
			// Nothing was written, but O_CREATE made an empty file: remove it
			// only if it is still empty.
			if fi, serr := os.Stat(t.exclude); serr == nil && fi.Size() == 0 {
				_ = os.Remove(t.exclude)
			}
		}
		// Report what actually landed, not less: after a good write whose close
		// failed, or a cut that was refused, the block may be in the file.
		if data, rerr := os.ReadFile(t.exclude); rerr == nil && bytes.Contains(data, []byte(add.String())) &&
			(werr == nil || n == len(payload)) {
			t.added, t.sep = add.String(), sep
		}
		return err
	}
	t.added, t.sep = add.String(), sep
	return nil
}

// cutTornWrite removes a partial append, only when the file's size is exactly the
// pre-write size plus the bytes this call wrote. It returns nil when it cut and
// an error naming the file when it left it alone.
func (t *Tx) cutTornWrite(before, wrote int) error {
	fi, err := os.Stat(t.exclude)
	if err != nil {
		return nil
	}
	if fi.Size() != int64(before+wrote) {
		return fmt.Errorf("left %s as it is: its size is %d, not the %d this call expected, "+
			"so another writer changed it and a torn line may remain", t.exclude, fi.Size(), before+wrote)
	}
	if t.existed {
		if err := os.Truncate(t.exclude, int64(before)); err != nil {
			return fmt.Errorf("cut the torn write from %s: %w", t.exclude, err)
		}
		return nil
	}
	if err := os.Remove(t.exclude); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove the torn %s: %w", t.exclude, err)
	}
	return nil
}

// Effective asks git, by the ignore rules alone (a tracked path is judged by
// pattern), whether each path is ignored, and which rule decided. A line that is
// present but overridden by a later negation shows as not ignored here.
func (t *Tx) Effective(paths ...string) (map[string]storage.IgnoreVerdict, error) {
	return verdicts(t.root, paths)
}

// Commit keeps whatever the transaction added and releases the lock. It is
// idempotent.
func (t *Tx) Commit() error {
	if t == nil || t.done {
		return nil
	}
	t.done = true
	return t.release()
}

// Rollback removes exactly the bytes this transaction appended (nothing else, so
// a line an operator added meanwhile survives) and releases the lock. When this
// transaction created info/exclude and the file is empty afterwards, the file is
// removed so the pre-call state is restored byte for byte. It is idempotent.
func (t *Tx) Rollback() error {
	if t == nil || t.done {
		return nil
	}
	t.done = true
	defer func() { _ = t.release() }()
	if t.added == "" {
		return nil
	}
	data, err := os.ReadFile(t.exclude)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("roll back %s: %w", t.exclude, err)
	}
	i := bytes.LastIndex(data, []byte(t.added))
	if i < 0 {
		return nil // someone else already removed it
	}
	// Remove the appended block. The separator newline we may have put before it
	// is removed only when nothing follows the block: if an operator appended
	// after us, that newline is the boundary between THEIR bytes and the line
	// before it, and taking it would fuse the two ("# mine" + "their-line").
	start, end := i, i+len(t.added)
	if t.sep != "" && end == len(data) && start > 0 && data[start-1] == '\n' {
		start--
	}
	out := append(append([]byte{}, data[:start]...), data[end:]...)
	if len(out) == 0 && !t.existed {
		if err := os.Remove(t.exclude); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("roll back %s: %w", t.exclude, err)
		}
		return nil
	}
	// WriteFile truncates in place, so an existing file keeps its mode.
	if err := os.WriteFile(t.exclude, out, 0o644); err != nil {
		return fmt.Errorf("roll back %s: %w", t.exclude, err)
	}
	return nil
}

// Report is what EnsureLines did.
type Report struct {
	// Added are the lines this call appended, in order; Present were already
	// there (exact match after trimming).
	Added, Present []string
	// Overridden are probe paths git still does not ignore after the lines are
	// in place, each with the deciding rule (a later pattern or a negation).
	Overridden []Override
}

// Override is a probe path that stayed visible.
type Override struct {
	Path    string
	Verdict storage.IgnoreVerdict
}

// EnsureLines makes sure every line is present in the repository's shared
// info/exclude, under ONE acquisition of the exclude lock, then asks git whether
// each probe path is now effectively ignored.
//
// Lines are matched exactly (after Normalize: git's own reading) and appended in one O_APPEND write;
// a line already present is left where it is. It is append-only: a probe that is
// still not ignored (a later negation, a deeper rule) is REPORTED in
// Report.Overridden with the rule that decided it, and the lines stay. A failed
// append leaves nothing behind and returns an error; an error after the append
// (git could not answer) returns the Report so the caller can say what landed.
func EnsureLines(root string, lines, probes []string) (Report, error) {
	var rep Report
	var want []string
	seen := map[string]bool{}
	for _, l := range lines {
		t := Normalize(l)
		if t == "" || strings.ContainsAny(t, "\r\n") || t[0] == ' ' || t[0] == '\t' {
			return rep, fmt.Errorf("gitexclude: %q is not a single exclude line", l)
		}
		if !seen[t] {
			seen[t] = true
			want = append(want, t)
		}
	}

	tx, err := Open(root)
	if err != nil {
		return rep, err
	}
	defer func() { _ = tx.Commit() }()

	have, err := tx.Lines()
	if err != nil {
		return rep, err
	}
	present := map[string]bool{}
	for _, l := range have {
		present[l] = true
	}
	var missing []string
	for _, l := range want {
		if present[l] {
			rep.Present = append(rep.Present, l)
		} else {
			missing = append(missing, l)
		}
	}
	if len(missing) > 0 {
		betweenCheckAndAppend()
		err := tx.Append(missing...)
		if tx.Added() {
			rep.Added = missing // report what landed, even when the call errored
		}
		if err != nil {
			return rep, err
		}
	}

	if len(probes) == 0 {
		return rep, nil
	}
	got, err := tx.Effective(probes...)
	if err != nil {
		return rep, fmt.Errorf("verify the exclude lines took effect: %w", err)
	}
	for _, p := range probes {
		if v := got[p]; !v.Ignored {
			rep.Overridden = append(rep.Overridden, Override{Path: p, Verdict: v})
		}
	}
	return rep, nil
}

// gitAbsPath runs a git rev-parse path query in dir and returns the answer as an
// absolute path (git prints a relative one for the primary checkout).
func gitAbsPath(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitenv.SafeGitEnv("GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	raw, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(raw))
		if msg != "" {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, msg)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	p := strings.TrimSpace(string(raw))
	if p == "" {
		return "", fmt.Errorf("git %s printed nothing", args[0])
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return filepath.Clean(p), nil
}
