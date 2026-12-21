// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"bytes"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// The first sync to an EMPTY remote used to strand: the pull's fetch of the
// vault branch failed exactly as an unreachable remote does, and the push was
// gated on the pull. "Empty" is decided by the remote advertising NO refs at
// all, never by the branch being absent: a remote holding another branch
// (local main, remote master) may be the same vault under another name, and
// publishing into it would create a second, unrelated history.

// emptyRemoteRefs returns the bare repository's refs, one per line.
func emptyRemoteRefs(t *testing.T, bare string) string {
	t.Helper()
	return gitRun(t, bare, "for-each-ref", "--format=%(refname)")
}

// bareWithBranch returns a bare remote holding one unrelated commit on branch.
func bareWithBranch(t *testing.T, branch string) string {
	t.Helper()
	bare := initBareRemote(t)
	src := t.TempDir()
	gitRun(t, src, "init", "-b", branch)
	gitRun(t, src, "config", "user.email", "other@example.com")
	gitRun(t, src, "config", "user.name", "Other")
	if err := os.WriteFile(filepath.Join(src, "other.md"), []byte("unrelated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, src, "add", "-A")
	gitRun(t, src, "commit", "-m", "unrelated history")
	gitRun(t, src, "push", bare, branch)
	return bare
}

// syncVaultNoRemote is syncSeedRemote without the remote: a clean vault on
// main with a seed commit.
func syncVaultNoRemote(t *testing.T) string {
	t.Helper()
	dir := initTestRepo(t)
	if err := ReconcileVaultGitignore(dir); err != nil {
		t.Fatalf("reconcile vault gitignore: %v", err)
	}
	gitRun(t, dir, "add", ".gitignore")
	gitRun(t, dir, "commit", "-m", "seed vault .gitignore")
	return dir
}

func TestPull_EmptyRemoteIsNothingToPull(t *testing.T) {
	dir := syncVaultNoRemote(t)
	bare := initBareRemote(t)
	gitRun(t, dir, "remote", "add", "origin", bare)

	res, err := Pull(dir, []string{"origin"})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if res.RemoteResults["origin"] != nil {
		t.Errorf("an empty remote has nothing to pull, got failure: %v", res.RemoteResults["origin"])
	}
	if res.Stranded() {
		t.Errorf("an empty remote must not strand: %#v", res.RemoteResults)
	}
	if got := res.RemoteOutput["origin"]; !strings.Contains(got, "empty") || strings.Contains(got, "fatal") {
		t.Errorf("RemoteOutput should be the one-line empty note, got %q", got)
	}
}

func TestSyncVault_FirstSyncToEmptyRemotePublishes(t *testing.T) {
	dir := syncVaultNoRemote(t)
	bare := initBareRemote(t)
	gitRun(t, dir, "remote", "add", "origin", bare)

	if _, err := SyncVault(dir, []string{"origin"}); err != nil {
		t.Fatalf("first sync to an empty remote must succeed: %v", err)
	}
	if got, want := gitRun(t, bare, "rev-parse", "refs/heads/main"), gitRun(t, dir, "rev-parse", "HEAD"); got != want {
		t.Errorf("remote main = %s, want local HEAD %s", got, want)
	}
}

func TestSyncVault_EmptyAndPopulatedRemotes(t *testing.T) {
	dir, populated := syncSeedRemote(t)
	empty := initBareRemote(t)
	gitRun(t, dir, "remote", "add", "fresh", empty)
	writeFile(t, dir, "Projects/foo/sessions/x.md", "session body\n")

	if _, err := SyncVault(dir, []string{"origin", "fresh"}); err != nil {
		t.Fatalf("SyncVault: %v", err)
	}
	head := gitRun(t, dir, "rev-parse", "HEAD")
	for name, bare := range map[string]string{"populated": populated, "empty": empty} {
		if got := gitRun(t, bare, "rev-parse", "refs/heads/main"); got != head {
			t.Errorf("%s remote main = %s, want %s", name, got, head)
		}
	}
}

// A remote holding ANOTHER branch is not empty: the fetch failure stands, the
// vault strands, and nothing is created on the remote.
func TestSyncVault_OtherBranchRemoteStrandsAndIsNotPublishedTo(t *testing.T) {
	dir := syncVaultNoRemote(t)
	bare := bareWithBranch(t, "master")
	gitRun(t, dir, "remote", "add", "origin", bare)
	before := emptyRemoteRefs(t, bare)

	_, err := SyncVault(dir, []string{"origin"})
	if err == nil || !strings.Contains(err.Error(), "STRANDED") {
		t.Fatalf("a remote with only another branch must strand, got %v", err)
	}
	if got := emptyRemoteRefs(t, bare); got != before || strings.Contains(got, "refs/heads/main") {
		t.Errorf("remote refs changed: before %q, after %q", before, got)
	}
}

// Tags-only is the conservative policy: not empty, so it strands.
func TestSyncVault_TagsOnlyRemoteStrands(t *testing.T) {
	dir := syncVaultNoRemote(t)
	bare := initBareRemote(t)
	// Both kinds: `ls-remote --heads` would omit them, so the emptiness test is
	// the full advertisement.
	gitRun(t, dir, "tag", "light")
	gitRun(t, dir, "tag", "-a", "annotated", "-m", "annotated tag")
	gitRun(t, dir, "push", bare, "refs/tags/light", "refs/tags/annotated")
	gitRun(t, dir, "tag", "-d", "light", "annotated")
	gitRun(t, dir, "remote", "add", "origin", bare)

	_, err := SyncVault(dir, []string{"origin"})
	if err == nil || !strings.Contains(err.Error(), "STRANDED") {
		t.Fatalf("a tags-only remote must strand, got %v", err)
	}
	if got := emptyRemoteRefs(t, bare); got != "refs/tags/annotated\nrefs/tags/light" {
		t.Errorf("remote refs = %q, want only the two tags", got)
	}
}

// An unreachable remote still strands and creates no ref.
func TestSyncVault_UnreachableRemoteStrands(t *testing.T) {
	dir := syncVaultNoRemote(t)
	gitRun(t, dir, "remote", "add", "origin", filepath.Join(dir, "does-not-exist.git"))

	res, err := SyncVault(dir, []string{"origin"})
	if err == nil || !strings.Contains(err.Error(), "STRANDED") {
		t.Fatalf("an unreachable remote must strand, got %v", err)
	}
	if res.Push != nil && len(res.Push.RemoteResults) != 0 {
		t.Errorf("nothing may be pushed to an unreachable remote: %#v", res.Push.RemoteResults)
	}
}

// The emptiness probe's output is a fail-closed decision only. A controlled
// failing probe (a git wrapper that answers ls-remote with a unique sentinel on
// stderr) proves the sentinel reaches neither the error, RemoteOutput nor the
// log, while the sync still strands and publishes nothing.
func TestSyncVault_FailingProbeOutputNeverSurfaces(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell git wrapper")
	}
	dir := syncVaultNoRemote(t)
	bare := initBareRemote(t)
	gitRun(t, dir, "remote", "add", "origin", bare)

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not in PATH")
	}
	const sentinel = "PROBE-SENTINEL-7f3a91c2"
	bin := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = ls-remote ]; then echo " + sentinel + " >&2; exit 128; fi\ndone\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	res, serr := SyncVault(dir, []string{"origin"})
	if serr == nil || !strings.Contains(serr.Error(), "STRANDED") {
		t.Fatalf("a remote whose probe fails must fail closed and strand, got %v", serr)
	}
	pullErr := res.Pull.RemoteResults["origin"]
	if pullErr == nil {
		t.Fatal("expected the fetch failure to be recorded")
	}
	surfaces := map[string]string{
		"sync error":   serr.Error(),
		"pull error":   pullErr.Error(),
		"RemoteOutput": res.Pull.RemoteOutput["origin"],
		"log":          logs.String(),
	}
	for name, s := range surfaces {
		if strings.Contains(s, sentinel) {
			t.Errorf("probe stderr leaked into the %s: %q", name, s)
		}
	}
	if got := emptyRemoteRefs(t, bare); got != "" {
		t.Errorf("nothing may be published when the probe fails, remote refs = %q", got)
	}
}

// pushPlainCore names the vault's own branch, as the pull does.
func TestSyncVault_MasterBornVaultPublishesItsOwnBranch(t *testing.T) {
	dir := syncVaultNoRemote(t)
	gitRun(t, dir, "branch", "-m", "main", "master")
	bare := initBareRemote(t)
	gitRun(t, dir, "remote", "add", "origin", bare)

	if _, err := SyncVault(dir, []string{"origin"}); err != nil {
		t.Fatalf("SyncVault: %v", err)
	}
	if got := emptyRemoteRefs(t, bare); got != "refs/heads/master" {
		t.Errorf("remote refs = %q, want only refs/heads/master (main must not be created)", got)
	}
}

func TestGetRemoteStatus_EmptyRemoteReportsCommitsToPublish(t *testing.T) {
	dir := syncVaultNoRemote(t)
	bare := initBareRemote(t)
	gitRun(t, dir, "remote", "add", "origin", bare)
	commits := gitRun(t, dir, "rev-list", "--count", "HEAD")

	for _, fetch := range []bool{true, false} {
		st, err := GetRemoteStatus(dir, "origin", "main", fetch)
		if err != nil {
			t.Fatalf("fetch=%v: an empty remote must not error status: %v", fetch, err)
		}
		if !st.Reachable || !st.RemoteEmpty {
			t.Errorf("fetch=%v: want Reachable and RemoteEmpty, got %#v", fetch, st)
		}
		if !st.AheadKnown || strconv.Itoa(st.Ahead) != commits {
			t.Errorf("fetch=%v: Ahead = %d known=%v, want %s known", fetch, st.Ahead, st.AheadKnown, commits)
		}
		if fetch && (!st.BehindKnown || st.Behind != 0) {
			t.Errorf("fetch=true: want Behind 0 known, got %d known=%v", st.Behind, st.BehindKnown)
		}
	}
}

// A non-empty remote that lacks our branch is a mismatch, never "empty".
func TestGetRemoteStatus_OtherBranchRemoteNamesTheMismatch(t *testing.T) {
	dir := syncVaultNoRemote(t)
	gitRun(t, dir, "remote", "add", "origin", bareWithBranch(t, "master"))

	st, err := GetRemoteStatus(dir, "origin", "main", true)
	if err == nil {
		t.Fatalf("want an error naming the branch mismatch, got %#v", st)
	}
	if !strings.Contains(err.Error(), "main") || !strings.Contains(err.Error(), "no branch") {
		t.Errorf("error should name the missing branch: %v", err)
	}
	if st.RemoteEmpty {
		t.Error("a remote holding another branch must not be reported empty")
	}

	// The no-fetch path classifies the same way: reachable, never "empty", and an
	// error naming the mismatch. Two shapes: the remote's HEAD names a branch it
	// has (master), and its HEAD names one it lacks (an unborn main).
	for _, headBranch := range []string{"master", "main"} {
		bare := bareWithBranch(t, "master")
		gitRun(t, bare, "symbolic-ref", "HEAD", "refs/heads/"+headBranch)
		d := syncVaultNoRemote(t)
		gitRun(t, d, "remote", "add", "origin", bare)
		st, err := GetRemoteStatus(d, "origin", "main", false)
		if err == nil || !strings.Contains(err.Error(), "no branch") || !strings.Contains(err.Error(), "main") {
			t.Errorf("no-fetch, remote HEAD=%s: want a branch-mismatch error, got %v (%#v)", headBranch, err, st)
		}
		if st.RemoteEmpty {
			t.Errorf("no-fetch, remote HEAD=%s: must not be reported empty", headBranch)
		}
	}
}
