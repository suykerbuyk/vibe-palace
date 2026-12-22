// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

// Exact publish: how a lifecycle command publishes the one commit it verified,
// and nothing else. It never calls CommitAndPushPaths, whose reconcile merges
// and converges; it never rebases at all. The outcome of every push is decided
// by reading the live remote (does its tip contain the commit?), never by
// git's exit code. A re-run with a pending marker is a redo — push the same
// commit, or reset and ask for a fresh dry run — never a rebase.
//
// Design: task lifecycle-commands-design-plan, § Command surface › Exact
// publish, rules 1–6. Every function that writes or decides takes the caller's
// *vaultlock.Held root-lock token and derives the vault from it, so it cannot
// run without the lock or against another vault; this file takes no lock.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/suykerbuyk/vibe-palace/internal/giterr"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// PublishErrorKind names why an exact publish stopped.
type PublishErrorKind string

const (
	// PublishRemoteMoved: the first remote does not contain the commit and no
	// remote does. The commit was reset and the command rolled back; a fresh
	// dry run is needed.
	PublishRemoteMoved PublishErrorKind = "remote-moved"
	// PublishTransport: a later remote is still at the commit's parent. The
	// marker is kept; re-running the same command pushes the same commit.
	PublishTransport PublishErrorKind = "transport"
	// PublishMirrorDiverged: a remote holds something that is neither the
	// parent nor contains the commit, while another remote holds the commit.
	// An operator matter; the marker is kept.
	PublishMirrorDiverged PublishErrorKind = "mirror-diverged"
	// PublishNotAttempted: a pre-push guard stopped the publish at a later
	// remote (or on a redo) before any push to it: its destination changed after
	// the plan, or could not be re-read. Nothing is claimed about that remote's
	// tip. The marker is kept.
	PublishNotAttempted PublishErrorKind = "not-attempted"
	// PublishStateUnknown: a remote could not be read, or HEAD is not where
	// the marker says. Nothing was reset; the marker is kept.
	PublishStateUnknown PublishErrorKind = "state-unknown"
)

// PublishError is an exact publish that stopped.
type PublishError struct {
	Kind   PublishErrorKind
	Vault  string
	Remote string
	Commit string
	Detail string
	Rerun  string
}

func (e *PublishError) Error() string {
	switch e.Kind {
	case PublishRemoteMoved:
		return fmt.Sprintf("remote %s moved: it does not contain %s, so nothing was published; the commit was reset and the run rolled back. Re-run the dry run%s",
			e.Remote, shortSHA(e.Commit), e.detail())
	case PublishTransport:
		return fmt.Sprintf("remote %s did not take %s (it is still at the commit's parent); %s is published elsewhere and is kept. Re-run the same command: %s%s",
			e.Remote, shortSHA(e.Commit), shortSHA(e.Commit), e.Rerun, e.detail())
	case PublishNotAttempted:
		return fmt.Sprintf("remote %s was not pushed to; %s is published elsewhere and is kept. Re-run the same command: %s%s",
			e.Remote, shortSHA(e.Commit), e.Rerun, e.detail())
	case PublishMirrorDiverged:
		return fmt.Sprintf("mirror %s has diverged: its tip neither is the parent of %s nor contains it. Nothing was reset; this is an operator matter (the mirror should have vp as its only writer)%s",
			e.Remote, shortSHA(e.Commit), e.detail())
	default:
		return fmt.Sprintf("publish state unknown at remote %s for %s; nothing was reset. Re-run the same command: %s%s",
			e.Remote, shortSHA(e.Commit), e.Rerun, e.detail())
	}
}

func (e *PublishError) detail() string {
	if e.Detail == "" {
		return ""
	}
	return " (" + e.Detail + ")"
}

// ErrRemoteUnreachable and ErrRemoteNotAtHead are the refusals of the
// before-commit check (rule 1).
var (
	ErrRemoteUnreachable = errors.New("remote unreachable")
	ErrRemoteNotAtHead   = errors.New("remote tip is not this vault's HEAD")
)

// lifecyclePush pushes sha to remote's branch within limit: no force, no
// rebase, no autostash. It is a variable only so tests can simulate a push
// whose acknowledgement was lost; the outcome never trusts its error anyway.
var lifecyclePush = func(vaultPath, remote, sha, branch string, limit time.Duration) error {
	_, err := lifecycleGit(vaultPath, limit, "push", "--quiet", remote, sha+":refs/heads/"+branch)
	return err
}

// lifecyclePushLimit is the limit on the publish push of command's commit. A
// copy's commit carries a whole project, so it gets the bulk limit; the run
// holds the receiving vault's lock meanwhile, and a committer there waits. An
// init's commit is three small files and a delete's is deletions and two
// records: they keep the short limit, and the delete holds the lock of the
// vault every session on the host writes. It is keyed on the marker's command,
// so a redo publishes under the same limit as the run it finishes.
func lifecyclePushLimit(command string) time.Duration {
	if command == copyCommand {
		return lifecycleBulkTimeout
	}
	return lifecycleNetTimeout
}

// remotesFile is the vault's tracked record of its own remotes (§ Clone ›
// Secondary remotes), written by `vp vault init --remote`.
const remotesFile = ".vibe-palace/remotes.toml"

type recordedRemotes struct {
	Remote []struct {
		Name string `toml:"name"`
		URL  string `toml:"url"`
	} `toml:"remote"`
}

// lifecycleRemoteOrder is the push order: the remotes.toml order if the vault
// records one, then any configured remote it does not list; otherwise origin
// first, then the rest in `git remote` order. Every configured remote is in
// the result: exact publish reaches all of them.
func lifecycleRemoteOrder(vaultPath string) ([]string, error) {
	configured, err := ListRemotes(vaultPath)
	if err != nil {
		return nil, fmt.Errorf("list remotes: %w", err)
	}
	var order []string
	data, err := os.ReadFile(filepath.Join(vaultPath, filepath.FromSlash(remotesFile)))
	switch {
	case err == nil:
		var rec recordedRemotes
		if _, derr := toml.Decode(string(data), &rec); derr != nil {
			return nil, fmt.Errorf("parse %s: %w", remotesFile, derr)
		}
		for _, r := range rec.Remote {
			if slices.Contains(configured, r.Name) && !slices.Contains(order, r.Name) {
				order = append(order, r.Name)
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("read %s: %w", remotesFile, err)
	default:
		if slices.Contains(configured, "origin") {
			order = append(order, "origin")
		}
	}
	for _, r := range configured {
		if !slices.Contains(order, r) {
			order = append(order, r)
		}
	}
	return order, nil
}

// liveTip reads remote's branch tip from the live remote (ls-remote), and
// fetches it if the object is not local, so containment can be tested. An
// absent branch is tip "" with no error; an unreadable remote is an error.
func liveTip(vaultPath, remote, branch string) (string, error) {
	out, err := lifecycleGit(vaultPath, lifecycleNetTimeout, "ls-remote", remote, "refs/heads/"+branch)
	if err != nil {
		return "", withCredentialHint(fmt.Errorf("%w: %s: %v", ErrRemoteUnreachable, remote, err), lifecycleNetTimeout)
	}
	tip := ""
	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == "refs/heads/"+branch {
			tip = f[0]
		}
	}
	if tip == "" {
		return "", nil
	}
	if _, err := gitCmd(vaultPath, 10*time.Second, "cat-file", "-e", tip+"^{commit}"); err != nil {
		if _, ferr := lifecycleGit(vaultPath, lifecycleNetTimeout, "fetch", "--no-tags", "--quiet", remote,
			"+refs/heads/"+branch+":refs/remotes/"+remote+"/"+branch); ferr != nil {
			return "", fmt.Errorf("%w: %s: fetch %s: %v", ErrRemoteUnreachable, remote, shortSHA(tip), ferr)
		}
	}
	return tip, nil
}

// remoteHasNoRefs reports whether remote answered and advertises no refs at
// all: no branch, no tag, nothing. Only that is a first publication; a remote
// holding ANY ref (another branch such as master under a local main, or just a
// tag) may be the same vault under another name, and publishing into it would
// create a second, unrelated history.
//
// It is a fail-closed decision and nothing else. Any error (unreachable,
// auth, protocol, timeout) answers false, and the error text is dropped on
// purpose: ls-remote's output can carry the remote's URL, and neither this
// function nor its callers put it in RemoteOutput or any message. It runs the
// same ls-remote as liveTip, through lifecycleGit's environment and deadline.
func remoteHasNoRefs(vaultPath, remote string) bool {
	answered, noRefs := probeRemoteRefs(vaultPath, remote)
	return answered && noRefs
}

// probeRemoteRefs is remoteHasNoRefs's one ls-remote, split into the two facts
// a caller may need: whether the remote answered, and (only if it did) whether
// it advertised nothing. The same rule holds: any error is "did not answer",
// and its text is dropped.
func probeRemoteRefs(vaultPath, remote string) (answered, noRefs bool) {
	out, err := lifecycleGit(vaultPath, lifecycleNetTimeout, "ls-remote", remote)
	if err != nil {
		return false, false
	}
	return true, out == ""
}

// tipContains reports whether tip is sha or has sha as an ancestor.
func tipContains(vaultPath, sha, tip string) (bool, error) {
	if tip == "" {
		return false, nil
	}
	if tip == sha {
		return true, nil
	}
	_, err := gitCmd(vaultPath, 30*time.Second, "merge-base", "--is-ancestor", sha, tip)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// requireHeadAtEveryRemote is rule 1's check before a lifecycle command
// commits: every remote of the vault is reachable and its live tip equals
// HEAD. It returns HEAD.
func requireHeadAtEveryRemote(held *vaultlock.Held, branch string, remotes []string) (string, error) {
	if err := held.RequireRoot(); err != nil {
		return "", err
	}
	vaultPath := held.Root()
	head, err := gitCmd(vaultPath, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("read HEAD: %w", err)
	}
	if len(remotes) == 0 {
		return "", fmt.Errorf("%s has no remote: a lifecycle command publishes its commit, so it needs one", vaultPath)
	}
	for _, r := range remotes {
		tip, err := liveTip(vaultPath, r, branch)
		if err != nil {
			return "", err
		}
		if tip != head {
			return "", fmt.Errorf("%w: %s/%s is %s, HEAD is %s — pull or push first, so that nothing unseen or unpushed exists",
				ErrRemoteNotAtHead, r, branch, shortSHA(tip), shortSHA(head))
		}
	}
	return head, nil
}

// resetToParent is the only history rewrite exact publish performs: it drops
// the command's own, unpublished commit. It refuses unless HEAD is exactly the
// marker's commit (or its parent when there is none), so it can never discard
// anyone else's commit, and it resets with --keep, so it never discards anyone
// else's uncommitted edit either.
func resetToParent(held *vaultlock.Held, m lifecycleMarker) error {
	vaultPath := held.Root()
	head, err := gitCmd(vaultPath, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("read HEAD: %w", err)
	}
	want := m.Commit
	if want == "" {
		want = m.Parent
	}
	if head != want {
		return &PublishError{Kind: PublishStateUnknown, Vault: vaultPath, Commit: m.Commit, Rerun: m.Rerun,
			Detail: fmt.Sprintf("HEAD is %s, not the run's %s; refusing to reset", shortSHA(head), shortSHA(want))}
	}
	if m.Parent == "" {
		// A root commit (vault init) has no parent to reset to; its caller
		// rolls back by removing the new vault.
		return nil
	}
	// --keep, never --hard: V holds other projects' uncommitted edits (tidy
	// leaves dirt by design), and --hard would revert them. --keep moves HEAD,
	// updates only the paths that differ between the commit and its parent,
	// and aborts if one of those is locally modified.
	if _, err := gitCmd(vaultPath, 60*time.Second, "reset", "--keep", "-q", m.Parent); err != nil {
		return fmt.Errorf("reset to %s: %w", shortSHA(m.Parent), err)
	}
	return nil
}

// rollBackRun resets the run's commit (if any), runs the command's rollback
// and clears the marker, in that order.
func rollBackRun(held *vaultlock.Held, m lifecycleMarker, rollback func() error) error {
	if err := held.RequireRoot(); err != nil {
		return err
	}
	if err := resetToParent(held, m); err != nil {
		return err
	}
	if rollback != nil {
		if err := rollback(); err != nil {
			return fmt.Errorf("roll back %s: %w (the marker is kept)", m.Command, err)
		}
	}
	return clearLifecycleMarker(held, m.RunID)
}

// exactPublish publishes m.Commit to every remote in order (rules 3–5).
// publishedElsewhere says some remote already holds the commit (a redo), so a
// first remote that refuses it must not reset what another remote has.
func exactPublish(held *vaultlock.Held, branch string, remotes []string, m lifecycleMarker, rollback func() error, publishedElsewhere bool) error {
	return exactPublishGuarded(held, branch, remotes, m, rollback, publishedElsewhere, nil)
}

// exactPublishGuarded is exactPublish with a pre-push check: guard(remote) runs
// immediately before each push, and a non-nil error stops the publish before
// that push. It is how a command that bound a remote's destinations to a plan
// proves they are still the ones it planned, as late as a push by NAME allows.
// A refusal at the first remote of a fresh publish rolls the run back (nothing
// is published); at a later remote, or on a redo, the marker is kept and the
// error is a PublishError so the operator gets the re-run line. A nil guard is
// exactPublish.
func exactPublishGuarded(held *vaultlock.Held, branch string, remotes []string, m lifecycleMarker, rollback func() error, publishedElsewhere bool, guard func(remote string) error) error {
	if err := held.RequireRoot(); err != nil {
		return err
	}
	vaultPath := held.Root()
	if m.Commit == "" {
		return fmt.Errorf("exact publish needs the marker's commit")
	}
	for i, r := range remotes {
		if guard != nil {
			if gerr := guard(r); gerr != nil {
				if i == 0 && !publishedElsewhere {
					if err := rollBackRun(held, m, rollback); err != nil {
						return fmt.Errorf("%w; and the rollback failed: %v", gerr, err)
					}
					return gerr
				}
				return &PublishError{Kind: PublishNotAttempted, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun, Detail: gerr.Error()}
			}
		}
		pushErr := lifecyclePush(vaultPath, r, m.Commit, branch, lifecyclePushLimit(m.Command))
		tip, err := liveTip(vaultPath, r, branch)
		if err != nil {
			return &PublishError{Kind: PublishStateUnknown, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun, Detail: err.Error()}
		}
		ok, err := tipContains(vaultPath, m.Commit, tip)
		if err != nil {
			return &PublishError{Kind: PublishStateUnknown, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun, Detail: err.Error()}
		}
		if ok {
			continue
		}
		detail := ""
		if pushErr != nil {
			detail = pushErr.Error()
		}
		if i == 0 && !publishedElsewhere {
			if err := rollBackRun(held, m, rollback); err != nil {
				var rpe *PublishError
				if errors.As(err, &rpe) && rpe.Remote == "" {
					rpe.Remote = r
				}
				return err
			}
			return &PublishError{Kind: PublishRemoteMoved, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun, Detail: detail}
		}
		if tip == m.Parent {
			return &PublishError{Kind: PublishTransport, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun, Detail: detail}
		}
		return &PublishError{Kind: PublishMirrorDiverged, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun, Detail: detail}
	}
	// Rule 5: confirm every remote from the live remote, then clear.
	for _, r := range remotes {
		tip, err := liveTip(vaultPath, r, branch)
		if err != nil {
			return &PublishError{Kind: PublishStateUnknown, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun, Detail: err.Error()}
		}
		if ok, err := tipContains(vaultPath, m.Commit, tip); err != nil || !ok {
			return &PublishError{Kind: PublishStateUnknown, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun,
				Detail: "the confirming read does not show the commit"}
		}
	}
	return clearLifecycleMarker(held, m.RunID)
}

// RedoOutcome is what a re-run found and did.
type RedoOutcome string

const (
	// RedoNone: no marker; the command runs normally.
	RedoNone RedoOutcome = "none"
	// RedoRolledBack: the marker had no commit; the run's writes were rolled
	// back and the marker cleared. The command then runs normally, afresh.
	RedoRolledBack RedoOutcome = "rolled-back"
	// RedoPublished: the same commit was published and the marker cleared.
	// The command continues with its post-publish steps.
	RedoPublished RedoOutcome = "published"
)

// lifecycleRunTrailer is the trailer every lifecycle commit carries with its
// run id (the marker's RunID). A redo adopts an unrecorded commit only when it
// carries this run's trailer.
const lifecycleRunTrailer = "Vp-Run"

// lifecycleRunTrailerLine is the trailer line a lifecycle command puts in its
// commit message.
func lifecycleRunTrailerLine(runID string) string { return lifecycleRunTrailer + ": " + runID }

// commitRunTrailer reads commit's Vp-Run trailer ("" if none).
func commitRunTrailer(vaultPath, commit string) (string, error) {
	out, err := gitCmd(vaultPath, 10*time.Second, "-c", "log.showSignature=false", "log", "-1", "--no-color",
		"--format=%(trailers:key="+lifecycleRunTrailer+",valueonly,unfold)", commit)
	if err != nil {
		return "", err
	}
	lines := strings.Fields(out)
	if len(lines) != 1 {
		return "", nil
	}
	return lines[0], nil
}

// ErrRedoRemoteMoved is the redo's refusal when no remote holds the commit and
// some remote has moved on: the commit was reset, the run rolled back and the
// marker cleared; the admin re-runs the dry run and pastes the new line.
var ErrRedoRemoteMoved = errors.New("a remote moved since the unfinished run and none holds its commit: the run was rolled back; re-run the dry run")

// redoLifecycle is rule 6: what a re-run does with a pending marker. It never
// rebases. command is the re-running command; a marker from another command
// refuses.
func redoLifecycle(held *vaultlock.Held, command, branch string, remotes []string, rollback func() error) (RedoOutcome, lifecycleMarker, error) {
	if err := held.RequireRoot(); err != nil {
		return RedoNone, lifecycleMarker{}, err
	}
	vaultPath := held.Root()
	m, found, err := readLifecycleMarker(vaultPath)
	if !found {
		return RedoNone, m, err
	}
	if err != nil {
		return RedoNone, m, &LifecyclePendingError{Vault: vaultPath, Marker: m, Malformed: err.Error()}
	}
	if m.Command != command {
		return RedoNone, m, &LifecyclePendingError{Vault: vaultPath, Marker: m}
	}
	if m.Commit == "" {
		// The run died before it recorded a commit. If it had committed (the
		// window between commit and marker update), HEAD's parent is the
		// marker's parent: no other committer could have committed while the
		// marker stood.
		head, err := gitCmd(vaultPath, 10*time.Second, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return RedoNone, m, fmt.Errorf("read HEAD: %w", err)
		}
		if head != m.Parent {
			parent, perr := gitCmd(vaultPath, 10*time.Second, "rev-parse", "--verify", "HEAD~1^{commit}")
			if perr != nil || parent != m.Parent {
				return RedoNone, m, &PublishError{Kind: PublishStateUnknown, Vault: vaultPath, Rerun: m.Rerun,
					Detail: fmt.Sprintf("HEAD %s is neither the run's parent %s nor one commit past it", shortSHA(head), shortSHA(m.Parent))}
			}
			// One commit past the parent is the run's own commit ONLY if it
			// carries the run's Vp-Run trailer. The marker blocks vp's
			// committers, not raw git, an editor plugin or a human, so a
			// commit without the trailer is somebody else's: never adopted,
			// never published, and never reset away either.
			if run, terr := commitRunTrailer(vaultPath, head); terr != nil || run != m.RunID {
				return RedoNone, m, &PublishError{Kind: PublishStateUnknown, Vault: vaultPath, Commit: head, Rerun: m.Rerun,
					Detail: fmt.Sprintf("HEAD %s is one commit past the run's parent but does not carry %s: %s; it is not this run's commit, so it is neither published nor reset — inspect it by hand",
						shortSHA(head), lifecycleRunTrailer, m.RunID)}
			}
			if err := setLifecycleMarkerCommit(held, m.RunID, head); err != nil {
				return RedoNone, m, err
			}
			m.Commit = head
		} else {
			if err := rollBackRun(held, m, rollback); err != nil {
				return RedoNone, m, err
			}
			return RedoRolledBack, m, nil
		}
	}
	anyHas, allOK := false, true
	for _, r := range remotes {
		tip, err := liveTip(vaultPath, r, branch)
		if err != nil {
			return RedoNone, m, &PublishError{Kind: PublishStateUnknown, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun, Detail: err.Error()}
		}
		has, err := tipContains(vaultPath, m.Commit, tip)
		if err != nil {
			return RedoNone, m, &PublishError{Kind: PublishStateUnknown, Vault: vaultPath, Remote: r, Commit: m.Commit, Rerun: m.Rerun, Detail: err.Error()}
		}
		anyHas = anyHas || has
		if !has && tip != m.Parent {
			allOK = false
		}
	}
	switch {
	case allOK:
		if err := exactPublish(held, branch, remotes, m, rollback, anyHas); err != nil {
			return RedoNone, m, err
		}
		return RedoPublished, m, nil
	case !anyHas:
		if err := rollBackRun(held, m, rollback); err != nil {
			return RedoNone, m, err
		}
		return RedoNone, m, ErrRedoRemoteMoved
	default:
		return RedoNone, m, &PublishError{Kind: PublishMirrorDiverged, Vault: vaultPath, Commit: m.Commit, Rerun: m.Rerun,
			Detail: "some remote holds the commit while another holds neither it nor its parent"}
	}
}

// --- publish destinations -------------------------------------------------

// RemoteDestination is one remote's effective destinations, RAW: the exact
// values git resolves for `git fetch <remote>` and `git push <remote>`, after
// url, pushurl, insteadOf and pushInsteadOf. They are hashed and compared, never
// printed or marshalled: a display goes through DestinationView, which redacts.
type RemoteDestination struct {
	Remote string
	// Fetch is the effective fetch URL(s), in git's order.
	Fetch []string
	// Push is the effective push URL(s). `git push <remote>` pushes to EVERY one.
	Push []string
}

// DestinationView is a RemoteDestination safe to print and to put in JSON:
// every URL is redacted with RedactRemoteURL.
type DestinationView struct {
	Remote string   `json:"remote"`
	Fetch  []string `json:"fetch"`
	Push   []string `json:"push"`
}

// View returns the redacted display form.
func (d RemoteDestination) View() DestinationView {
	v := DestinationView{Remote: d.Remote}
	for _, u := range d.Fetch {
		v.Fetch = append(v.Fetch, RedactRemoteURL(u))
	}
	for _, u := range d.Push {
		v.Push = append(v.Push, RedactRemoteURL(u))
	}
	return v
}

// String is the one-line display form: `fetch <u>  push <u>  push <u>`, with
// `push (same)` when the only push URL is the fetch URL.
func (v DestinationView) String() string {
	var b strings.Builder
	for _, u := range v.Fetch {
		b.WriteString("fetch " + u + "  ")
	}
	if len(v.Push) == 1 && len(v.Fetch) == 1 && v.Push[0] == v.Fetch[0] {
		b.WriteString("push (same)")
		return b.String()
	}
	for i, u := range v.Push {
		if i > 0 {
			b.WriteString("  ")
		}
		b.WriteString("push " + u)
	}
	return b.String()
}

// sameDestination reports whether two destinations are byte-identical.
func sameDestination(a, b RemoteDestination) bool {
	return a.Remote == b.Remote && slices.Equal(a.Fetch, b.Fetch) && slices.Equal(a.Push, b.Push)
}

// DestinationControlError is the refusal of a destination input that holds a
// control character. Such a value cannot be bound by a digest unambiguously (a
// trimmed or delimited line would collide with a different destination), so
// nothing is hashed from it. It claims LITERAL bytes only: a percent escape such
// as %0A is three ordinary bytes, hashed as they are.
type DestinationControlError struct {
	Remote string // "" for a rewrite rule, which applies to every remote
	Key    string
	Value  string // already redacted, then quoted
}

func (e *DestinationControlError) Error() string {
	// A url.<base>.insteadOf key holds a URL.
	key, note := giterr.RedactText(e.Key), ""
	if key != e.Key {
		note = " (the key is shown redacted: find it with `git config --get-regexp '^url\\.'`)"
	}
	who := "git config " + key
	if e.Remote != "" {
		who = "remote " + e.Remote + ": " + key
	}
	return fmt.Sprintf("%s holds a control character (value %s): a destination containing a literal newline, carriage return, NUL, tab "+
		"or any other control byte cannot be bound by the digest, so nothing is written (this checks the literal bytes only; a percent escape is not decoded). Fix the git configuration "+
		"(`git config --unset %s`, then set a clean value). Every url.*.insteadOf and pushInsteadOf rule is checked, "+
		"including one that does not apply to this remote%s", who, e.Value, key, note)
}

// hasControlByte reports whether v holds a C0 control byte (below 0x20) or DEL.
func hasControlByte(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return true
		}
	}
	return false
}

func controlRefusal(remote, key, value string) error {
	return &DestinationControlError{Remote: remote, Key: key, Value: fmt.Sprintf("%q", RedactRemoteURL(value))}
}

// gitConfigZ runs `git config -z <args>` and returns its NUL-terminated records
// exactly. Exit 1 with empty output is git's "no such key": zero records. Any
// other failure, or output that is not NUL-terminated, is an error.
func gitConfigZ(root string, args ...string) ([]string, error) {
	out, err := lifecycleGitRaw(root, 10*time.Second, append([]string{"config", "-z"}, args...)...)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 && len(out) == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("git config %s: %w", strings.Join(args, " "), err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	if out[len(out)-1] != 0 {
		return nil, fmt.Errorf("git config %s: output is not NUL-terminated", strings.Join(args, " "))
	}
	return strings.Split(string(out[:len(out)-1]), "\x00"), nil
}

// gitURLList runs `git remote get-url` (with args) and parses its output
// exactly: non-empty, LF-terminated, one URL per line, no trimming anywhere.
func gitURLList(root string, args ...string) ([]string, error) {
	out, err := lifecycleGitRaw(root, 10*time.Second, append([]string{"remote", "get-url"}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("git remote get-url %s: %w", strings.Join(args, " "), err)
	}
	if len(out) == 0 || out[len(out)-1] != '\n' {
		return nil, fmt.Errorf("git remote get-url %s: output is empty or not LF-terminated", strings.Join(args, " "))
	}
	return strings.Split(string(out[:len(out)-1]), "\n"), nil
}

// RemoteDestinations reads every named remote's effective fetch and push
// destinations EXACTLY, in the order given. Git's own `remote get-url` does the
// url / pushurl / insteadOf / pushInsteadOf resolution (so it is the resolution
// `git push <remote>` performs); this adds exactness. Before that, every raw
// input that can reach a destination (the remote's url and pushurl values and
// every url.*.insteadOf / pushInsteadOf rule, in every scope) is read through
// `git config -z` and refused if it holds a control character; the resolved
// values are then read untrimmed and scanned again. Any error is a refusal,
// never "no destination".
func RemoteDestinations(root string, remotes []string) ([]RemoteDestination, error) {
	var out []RemoteDestination
	for _, r := range remotes {
		d, err := remoteDestination(root, r)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

func remoteDestination(root, r string) (RemoteDestination, error) {
	d := RemoteDestination{Remote: r}
	// Raw inputs.
	for _, key := range []string{"url", "pushurl"} {
		full := "remote." + r + "." + key
		vals, err := gitConfigZ(root, "--get-all", full)
		if err != nil {
			return d, fmt.Errorf("remote %s: %w", r, err)
		}
		for _, v := range vals {
			if hasControlByte(v) {
				return d, controlRefusal(r, full, v)
			}
		}
	}
	// A rewrite rule applies to every remote; a control byte in ANY of them
	// refuses (git's rule selection is not reimplemented here).
	recs, err := gitConfigZ(root, "--get-regexp", `^url\..*\.(insteadof|pushinsteadof)$`)
	if err != nil {
		return d, fmt.Errorf("remote %s: read the rewrite rules: %w", r, err)
	}
	for _, rec := range recs {
		key, val, ok := strings.Cut(rec, "\n")
		if !ok {
			return d, fmt.Errorf("remote %s: malformed rewrite rule record %q", r, giterr.RedactText(rec))
		}
		if hasControlByte(key) || hasControlByte(val) {
			return d, controlRefusal("", key, val)
		}
	}
	// Effective values.
	if d.Fetch, err = gitURLList(root, "--all", r); err != nil {
		return d, fmt.Errorf("remote %s: %w", r, err)
	}
	if d.Push, err = gitURLList(root, "--push", "--all", r); err != nil {
		return d, fmt.Errorf("remote %s: %w", r, err)
	}
	for _, list := range [][]string{d.Fetch, d.Push} {
		for _, u := range list {
			if hasControlByte(u) {
				return d, controlRefusal(r, "the resolved destination", u)
			}
		}
	}
	return d, nil
}
