// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/departure"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// No URL credential may appear in text derived from git's output, and the raw
// URL must still be what git is given. Every secret here is a fake holding
// "FAKE"; every network URL is 127.0.0.1:1 or a .invalid host.

const (
	tokenURL = "https://127.0.0.1:1/r.git?token=FAKEQUERY"
	sshURL   = "ssh://user:FAKEPW@h.invalid/x"
)

// standInSSH makes git's ssh a shell function that echoes its arguments the way
// ssh's own "Permission denied" line names the user.
func standInSSH(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_SSH_COMMAND", `f(){ echo "$*: Permission denied" >&2; exit 255; }; f`)
}

func noProxy(t *testing.T) {
	t.Helper()
	t.Setenv("no_proxy", "127.0.0.1")
	t.Setenv("NO_PROXY", "127.0.0.1")
}

// clean fails if text holds a fake secret or has lost the host.
func clean(t *testing.T, what, text, host string) {
	t.Helper()
	if strings.Contains(text, "FAKE") {
		t.Errorf("%s leaks a credential: %s", what, text)
	}
	if !strings.Contains(text, host) {
		t.Errorf("%s no longer names %s: %s", what, host, text)
	}
}

// stubGit puts a shell script named git first on PATH. REALGIT in body is the
// real git.
func stubGit(t *testing.T, body string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\n" + strings.ReplaceAll(body, "REALGIT", "'"+real+"'") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

const stubFailure = `echo "fatal: unable to access 'https://u:FAKE@h.invalid/r?token=FAKE/'" >&2; exit 128`

func TestGitRunnersRedactFailureOutput(t *testing.T) {
	noProxy(t)
	standInSSH(t)
	dir := initTestRepo(t)
	runners := map[string]func(url string) (string, error){
		"gitCmd":    func(u string) (string, error) { return gitCmd(dir, time.Minute, "ls-remote", u) },
		"lifecycle": func(u string) (string, error) { return lifecycleGit(dir, time.Minute, "ls-remote", u) },
		"gitCmdStdin": func(u string) (string, error) {
			o, _, err := gitCmdStdin(dir, time.Minute, "", "ls-remote", u)
			return o, err
		},
		"lifecycleRaw": func(u string) (string, error) {
			o, err := lifecycleGitRaw(dir, time.Minute, "ls-remote", u)
			return string(o), err
		},
	}
	for name, run := range runners {
		t.Run(name+"/query", func(t *testing.T) {
			out, err := run(tokenURL)
			if err == nil {
				t.Fatal("ls-remote of a closed port succeeded")
			}
			clean(t, "error", err.Error(), "127.0.0.1:1")
			if strings.Contains(out, "FAKE") {
				t.Errorf("output leaks: %s", out)
			}
		})
		t.Run(name+"/ssh", func(t *testing.T) {
			out, err := run(sshURL)
			if err == nil {
				t.Fatal("the stand-in ssh succeeded")
			}
			if strings.Contains(err.Error(), "FAKE") || strings.Contains(out, "FAKE") {
				t.Errorf("leak: out %q err %v", out, err)
			}
			if (name == "gitCmd" || name == "lifecycle") && !strings.Contains(out, "h.invalid") {
				t.Errorf("fixture: the ssh line is not in the output: %q", out)
			}
		})
	}
}

// Successful network output is redacted, and code parses it: the sha, ref and
// symref fields must come through byte for byte.
func TestGitRunnersKeepParsedSuccessOutput(t *testing.T) {
	dir := initTestRepo(t)
	bare := initBareRemote(t)
	gitRun(t, dir, "branch", "a@b")
	gitRun(t, dir, "push", "-q", fileURL(bare), "main", "a@b")
	gitRun(t, bare, "symbolic-ref", "HEAD", "refs/heads/a@b")
	for _, args := range [][]string{
		{"ls-remote", fileURL(bare)},
		{"ls-remote", "--symref", "--", fileURL(bare), "HEAD"},
	} {
		want := gitRun(t, dir, args...)
		if !strings.Contains(want, "a@b") {
			t.Fatalf("fixture: %q lacks the ref", want)
		}
		for name, run := range map[string]func() (string, error){
			"gitCmd":    func() (string, error) { return gitCmd(dir, time.Minute, args...) },
			"lifecycle": func() (string, error) { return lifecycleGit(dir, time.Minute, args...) },
		} {
			got, err := run()
			if err != nil || got != strings.TrimSpace(want) {
				t.Errorf("%s %v = %q, %v; want %q", name, args, got, err, want)
			}
		}
	}
	h, err := lsRemoteHead(fileURL(bare))
	if err != nil || h.Branch != "a@b" || h.Tip != gitRun(t, dir, "rev-parse", "main") {
		t.Errorf("lsRemoteHead = %+v, %v", h, err)
	}
}

func TestCheckoutFootprintErrorIsRedacted(t *testing.T) {
	stubGit(t, `case "$*" in *checkout*) `+stubFailure+`;; *ls-tree*) echo Projects/p;; *) exit 1;; esac`)
	s := &remoteSnapshot{Dir: t.TempDir(), root: t.TempDir()}
	_, err := s.checkoutFootprint("HEAD", []string{"p"})
	if err == nil {
		t.Fatal("the stub checkout succeeded")
	}
	clean(t, "checkoutFootprint", err.Error(), "h.invalid")
}

func TestFootprintHashErrorIsRedacted(t *testing.T) {
	stubGit(t, stubFailure)
	_, _, err := footprintHash(t.TempDir(), "HEAD", "p")
	if err == nil {
		t.Fatal("the stub ls-tree succeeded")
	}
	clean(t, "footprintHash", err.Error(), "h.invalid")
}

func TestRemoteReadErrorsNameARedactedURL(t *testing.T) {
	noProxy(t)
	_, err := lsRemoteHead(tokenURL)
	clean(t, "lsRemoteHead", fmt.Sprint(err), "read https://127.0.0.1:1/r.git:")
	_, err = fetchDestination(tokenURL)
	clean(t, "fetchDestination", fmt.Sprint(err), "destination https://127.0.0.1:1/r.git:")
	_, err = newRemoteSnapshot(tokenURL, "main")
	clean(t, "newRemoteSnapshot", fmt.Sprint(err), "fetch https://127.0.0.1:1/r.git main:")

	q := filepath.Join(t.TempDir(), "empty?token=FAKEHEAD.git")
	gitRun(t, t.TempDir(), "init", "-q", "--bare", q)
	_, err = lsRemoteHead(fileURL(q))
	clean(t, "lsRemoteHead of an empty remote", fmt.Sprint(err), "not a vault yet")
}

func TestSnapshotErrorsNameARedactedURL(t *testing.T) {
	noProxy(t)
	f := newCopyFix(t)
	s, err := newRemoteSnapshot(fileURL(f.SrcBare), "main")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.URL = tokenURL
	_, _, err = s.readFile(s.Tip, "Projects/p/resume.md")
	clean(t, "readFile", fmt.Sprint(err), "snapshot of https://127.0.0.1:1/r.git:")
	err = s.requireComplete(s.Tip, []string{"Projects/p"})
	clean(t, "requireComplete", fmt.Sprint(err), "snapshot of https://127.0.0.1:1/r.git lacks")
	err = s.fetchBlobs(s.Tip, []string{"Projects/p"})
	clean(t, "fetchBlobs", fmt.Sprint(err), "from https://127.0.0.1:1/r.git:")
}

func TestCloneErrorsNameARedactedURL(t *testing.T) {
	noProxy(t)
	parent := t.TempDir()
	_, err := CloneVault(context.Background(), CloneRequest{URL: tokenURL, Path: filepath.Join(parent, "v")})
	clean(t, "clone probe", fmt.Sprint(err), "https://127.0.0.1:1/r.git")

	// An existing directory that is no unfinished clone.
	_, err = CloneVault(context.Background(), CloneRequest{URL: tokenURL, Path: parent})
	clean(t, "resume refusal", fmt.Sprint(err), "unfinished clone of https://127.0.0.1:1/r.git")

	repo := initTestRepo(t)
	writeFile(t, repo, ".vibe-palace/vault.toml", formatManifest())
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "vault")
	gitRun(t, repo, "remote", "add", "origin", "https://127.0.0.1:1/other.git?token=FAKEOTHER")
	mark := func(url string, remotes ...CloneRemote) {
		t.Helper()
		_ = os.Remove(cloneMarkerPath(repo))
		if _, err := writeCloneMarker(repo, url, "", remotes); err != nil {
			t.Fatal(err)
		}
	}
	resume := func() string {
		_, err := resumeClone(CloneRequest{URL: tokenURL, Path: repo, DryRun: true}, repo)
		return fmt.Sprint(err)
	}
	mark("https://127.0.0.1:1/third.git?token=FAKETHIRD")
	clean(t, "another clone's marker", resume(), "clone of https://127.0.0.1:1/third.git)")
	mark(tokenURL, CloneRemote{Name: "x", URL: "https://127.0.0.1:1/x.git?token=FAKEX"})
	clean(t, "marker remotes", resume(), "x=https://127.0.0.1:1/x.git")
	mark(tokenURL, CloneRemote{Name: "origin", URL: tokenURL})
	clean(t, "live remote", resume(), "https://127.0.0.1:1/other.git")
	gitRun(t, repo, "remote", "set-url", "origin", tokenURL)
	clean(t, "unreadable remote", resume(), "cannot be read to confirm it")

	_, _, err = checkCloneMirror(repo, RecordedRemote{Name: "origin", URL: tokenURL}, "main", "")
	clean(t, "mirror", fmt.Sprint(err), "origin (https://127.0.0.1:1/r.git)")

	_, err = readRecordedRemotesFrom(t, "https://FAKEUSER@h.invalid/r?token=FAKEREC")
	clean(t, "recorded remote", fmt.Sprint(err), "h.invalid/r")
}

func readRecordedRemotesFrom(t *testing.T, url string) ([]RecordedRemote, error) {
	t.Helper()
	root := t.TempDir()
	writeFile(t, root, remotesFile, fmt.Sprintf("[[remote]]\nname = \"origin\"\nurl = %q\n", url))
	return readRecordedRemotes(root)
}

func TestLifecycleRefusalsNameARedactedURL(t *testing.T) {
	f := newCopyFix(t)
	from := "https://h.invalid/r.git?token=FAKEFROM"
	repo := initTestRepo(t)
	gitRun(t, repo, "remote", "add", "origin", from)
	err := refuseSelfDestination(repo, from)
	clean(t, "refuseSelfDestination", fmt.Sprint(err), "h.invalid/r.git")
	refusals, err := copyDestinationRefusals(repo, nil, from)
	if err != nil {
		t.Fatal(err)
	}
	clean(t, "copyDestinationRefusals", strings.Join(refusals, "\n"), "h.invalid/r.git")

	snap, err := newRemoteSnapshot(fileURL(f.SrcBare), "main")
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	dest := &destination{URL: from, snap: snap}
	_, err = findVerifiedCopy(repo, dest, "p", "none")
	clean(t, "no copy commit", fmt.Sprint(err), "no commit on https://h.invalid/r.git carries")

	gitRun(t, f.Src, "commit", "-q", "--allow-empty", "-m",
		"copy\n\n"+trailerCopyProject+": p\n"+trailerCopySource+": "+from)
	gitRun(t, f.Src, "push", "-q", "origin", "main")
	snap2, err := newRemoteSnapshot(fileURL(f.SrcBare), "main")
	if err != nil {
		t.Fatal(err)
	}
	defer snap2.Close()
	dest.snap = snap2
	_, err = findVerifiedCopy(repo, dest, "p", "none")
	clean(t, "mismatched copy", fmt.Sprint(err), "of \"p\" on https://h.invalid/r.git matches")
}

func TestDestinationControlErrorRedactsTheKey(t *testing.T) {
	err := controlRefusal("", "url.https://u:FAKEKEY@h.invalid/.insteadof", "a\nb")
	clean(t, "control refusal", err.Error(), "h.invalid")

	repo := initTestRepo(t)
	gitRun(t, repo, "remote", "add", "origin", "https://h.invalid/r.git")
	gitRun(t, repo, "config", "url.https://u:FAKEBASE@h.invalid/.insteadof", "x\ty")
	_, err = RemoteDestinations(repo, []string{"origin"})
	clean(t, "insteadOf refusal", fmt.Sprint(err), "h.invalid")

	stubGit(t, `case "$*" in *insteadof*) printf 'url.https://u:FAKEREC@h.invalid/.insteadof\0';; *) exit 1;; esac`)
	_, err = remoteDestination(t.TempDir(), "origin")
	clean(t, "malformed rule record", fmt.Sprint(err), "h.invalid")
}

// The plan's refusals and printed destinations are redacted, while the digest
// still binds the raw destinations.
func TestIdentityPlanRedactsRefusalsAndKeepsRawDigest(t *testing.T) {
	noProxy(t)
	v := identityVault(t, "origin")
	gitRun(t, v.Dir, "remote", "set-url", "origin", tokenURL)
	plan, err := PlanVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	clean(t, "refusals", strings.Join(plan.Refusals, "\n"), "127.0.0.1:1/r.git")
	raw, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatal(err)
	}
	if raw[0].Fetch[0] != tokenURL {
		t.Fatalf("the raw destination was altered: %q", raw[0].Fetch[0])
	}
	manifest, _ := os.ReadFile(filepath.Join(v.Dir, filepath.FromSlash(vaultManifestRel)))
	if want := identityDigest(plan, manifest, nil, raw, false); plan.Digest != want {
		t.Errorf("digest %s, want %s over the raw destinations", plan.Digest, want)
	}
}

func TestLoggedRemoteErrorIsRedacted(t *testing.T) {
	noProxy(t)
	dir := initTestRepo(t)
	gitRun(t, dir, "remote", "add", "origin", tokenURL)
	res, err := Pull(dir, []string{"origin"})
	if err != nil || res.RemoteResults["origin"] == nil {
		t.Fatalf("pull: %v %+v", err, res)
	}
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Warn("pull failed", "err", res.RemoteResults["origin"])
	clean(t, "log record", buf.String(), "127.0.0.1:1")
}

// tokenBare is a bare repo whose file:// URL has a query string: clone and init
// accept it, so their success output carries it unless each display redacts.
func tokenBare(t *testing.T) string {
	t.Helper()
	p := filepath.Join(testutil.FileURLTempRoot(t, departure.MaxLabelLen-30), "r?token=FAKEBARE.git")
	gitRun(t, filepath.Dir(p), "init", "-q", "--bare", "-b", "main", p)
	return p
}

// cloneOutput is what a clone run shows besides the echo of the operator's own
// URL (Report.URL, the command line and the resume note, which stay as typed).
func cloneOutput(rep *CloneReport, err error) string {
	if err != nil {
		return err.Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%+v\n", rep.Remotes)
	for _, w := range rep.Warnings {
		if !strings.Contains(w, "earlier run's clone") {
			b.WriteString(w + "\n")
		}
	}
	return b.String()
}

func TestCloneSuccessOutputIsRedacted(t *testing.T) {
	run := func(f *cloneFixture, req CloneRequest) string {
		return cloneOutput(CloneVault(context.Background(), req))
	}
	want := func(t *testing.T, what, got string, has ...string) {
		t.Helper()
		if strings.Contains(got, "FAKE") {
			t.Errorf("%s leaks: %s", what, got)
		}
		for _, h := range has {
			if !strings.Contains(got, h) {
				t.Errorf("%s: missing %q in: %s", what, h, got)
			}
		}
	}

	t.Run("in sync", func(t *testing.T) {
		f := newCloneFixtureAt(t, tokenBare)
		want(t, "clone", run(f, f.req("qa")), "State:cloned", "State:in sync")
	})
	t.Run("mirror behind", func(t *testing.T) {
		f := newCloneFixtureAt(t, tokenBare)
		f.commitB(t, "Projects/qa/new.md", "n\n")
		rebindGit(t, f.B, "push", "-q", "origin", "main")
		want(t, "clone", run(f, f.req("qa")), "State:behind")
	})
	t.Run("mirror fetch fails", func(t *testing.T) {
		f := newCloneFixtureAt(t, tokenBare)
		stubGit(t, `case "$*" in *"fetch --quiet --no-tags mirror"*) echo "fatal: no" >&2; exit 128;; esac
exec REALGIT "$@"`)
		want(t, "mirror fetch", run(f, f.req("qa")), "fetch mirror (file://")
	})
	t.Run("url not recorded", func(t *testing.T) {
		f := newCloneFixtureAt(t, tokenBare)
		other := tokenBare(t)
		rebindGit(t, f.B, "push", "-q", fileURL(other), "main")
		req := f.req("qa")
		req.URL = fileURL(other)
		want(t, "unrecorded", run(f, req), "is none of", "origin=file://", "mirror=file://")
	})
	t.Run("empty remote", func(t *testing.T) {
		f := newCloneFixtureAt(t, tokenBare)
		req := f.req("qa")
		req.URL = fileURL(tokenBare(t))
		want(t, "empty", run(f, req), "has no HEAD")
	})
	t.Run("credentials", func(t *testing.T) {
		f := newCloneFixtureAt(t, tokenBare)
		req := f.req("qa")
		req.URL = "https://u:FAKEPW@h.invalid/r?token=FAKE"
		want(t, "credentials", run(f, req), "h.invalid/r")
	})
	t.Run("nothing recorded", func(t *testing.T) {
		got, _, err := wireCloneRemotes("", tokenURL, "main", "", nil)
		want(t, "origin only", fmt.Sprint(got, err), "https://127.0.0.1:1/r.git")
	})

	stopped := func(t *testing.T) *cloneFixture {
		f := newCloneFixtureAt(t, tokenBare)
		f.stopAfterRename(t, f.req("qa"))
		return f
	}
	advance := func(t *testing.T, f *cloneFixture) {
		f.commitB(t, "Projects/qa/later.md", "l\n")
		rebindGit(t, f.B, "push", "-q", "origin", "main")
		rebindGit(t, f.B, "push", "-q", "mirror", "main")
	}
	// Resume warnings name the path, which tokenBare does not contain.
	t.Run("resume dry run behind", func(t *testing.T) {
		f := stopped(t)
		advance(t, f)
		req := f.req("qa")
		req.DryRun = true
		want(t, "dry run", run(f, req), "first fast-forwards", "State:cloned")
	})
	t.Run("resume fast-forward", func(t *testing.T) {
		f := stopped(t)
		advance(t, f)
		want(t, "resume", run(f, f.req("qa")), "fast-forwarded", "State:cloned")
	})
	for name, c := range map[string]struct{ fail, says string }{
		"resume fetch fails": {`*"fetch --quiet --no-tags origin"*`, "fetch file://"},
		"resume ff fails":    {`*"merge --ff-only"*`, "does not fast-forward"},
	} {
		t.Run(name, func(t *testing.T) {
			f := stopped(t)
			advance(t, f)
			stubGit(t, `case "$*" in `+c.fail+`) echo "fatal: no" >&2; exit 128;; esac
exec REALGIT "$@"`)
			want(t, name, run(f, f.req("qa")), c.says)
		})
	}
	t.Run("resume HEAD not contained", func(t *testing.T) {
		f := stopped(t)
		rebindGit(t, f.B, "commit", "-q", "--amend", "-m", "rewritten")
		rebindGit(t, f.B, "push", "-qf", "origin", "main")
		want(t, "rewritten", run(f, f.req("qa")), "is not contained in")
	})
}

func TestInitOutputIsRedacted(t *testing.T) {
	initEnv(t)
	want := func(t *testing.T, got, has string) {
		t.Helper()
		if strings.Contains(got, "FAKE") || !strings.Contains(got, has) {
			t.Errorf("want %q and no secret in: %s", has, got)
		}
	}
	t.Run("undo lines", func(t *testing.T) {
		origin, github := tokenBare(t), tokenBare(t)
		rep, err := InitVault(context.Background(), initReq(filepath.Join(t.TempDir(), "v"), origin, github))
		if err != nil {
			t.Fatal(err)
		}
		// Undo[0] is the path; the rest name each remote.
		want(t, strings.Join(rep.Undo[1:], "\n"), "file://")
	})
	t.Run("not empty", func(t *testing.T) {
		origin, github := tokenBare(t), tokenBare(t)
		src := initTestRepo(t)
		writeFile(t, src, "a", "a\n")
		gitRun(t, src, "add", "a")
		gitRun(t, src, "commit", "-qm", "history")
		gitRun(t, src, "push", "-q", fileURL(origin), "HEAD:refs/heads/main")
		_, err := InitVault(context.Background(), initReq(filepath.Join(t.TempDir(), "v"), origin, github))
		want(t, fmt.Sprint(err), "already has refs")
	})
	t.Run("unreachable", func(t *testing.T) {
		noProxy(t)
		err := initCheckRemotesEmpty([]RecordedRemote{{Name: "origin", URL: tokenURL}})
		want(t, fmt.Sprint(err), "(https://127.0.0.1:1/r.git)")
	})
	t.Run("credentials", func(t *testing.T) {
		err := checkRemoteURL(RecordedRemote{Name: "origin", URL: "https://u:FAKEPW@h.invalid/r?token=FAKE"})
		want(t, fmt.Sprint(err), "h.invalid/r")
	})
}

func TestDestinationFetchAndControlValueAreRedacted(t *testing.T) {
	bare := tokenBare(t)
	src := initTestRepo(t)
	writeFile(t, src, "a", "a\n")
	gitRun(t, src, "add", "a")
	gitRun(t, src, "commit", "-qm", "a")
	gitRun(t, src, "push", "-q", fileURL(bare), "HEAD:refs/heads/main")
	stubGit(t, `case "$*" in *--filter=blob:none*) echo "fatal: no" >&2; exit 128;; esac
exec REALGIT "$@"`)
	_, err := fetchDestination(fileURL(bare))
	if s := fmt.Sprint(err); strings.Contains(s, "FAKE") || !strings.Contains(s, "cannot fetch the destination") {
		t.Errorf("fetchDestination: %s", s)
	}
	s := controlRefusal("origin", "remote.origin.url", "https://u:FAKEVAL@h.invalid/r?t=FAKE\nx").Error()
	if strings.Contains(s, "FAKE") || !strings.Contains(s, "h.invalid/r") {
		t.Errorf("control value: %s", s)
	}
}

// A URL whose '?' comes before its last '@' is masked whole in the display
// form; the value git is given stays raw.
func TestDestinationViewMasksAnAmbiguousURL(t *testing.T) {
	const raw = "ssh://john@host.invalid?token=FAKE@tail"
	d := RemoteDestination{Remote: "origin", Fetch: []string{raw}, Push: []string{raw}}
	v := d.View()
	if len(v.Fetch) != 1 || len(v.Push) != 1 || v.Fetch[0] != "ssh://***" || v.Push[0] != "ssh://***" {
		t.Errorf("View() = %+v", v)
	}
	if d.Fetch[0] != raw || d.Push[0] != raw {
		t.Errorf("View changed the raw values: %+v", d)
	}
}

// A failing local command keeps git's text, redacted by the text rules.
func TestGitRunnersRedactLocalFailure(t *testing.T) {
	dir := initTestRepo(t)
	stubGit(t, `case "$*" in *show*) `+stubFailure+`;; esac
exec REALGIT "$@"`)
	for name, run := range map[string]func() (string, error){
		"gitCmd":    func() (string, error) { return gitCmd(dir, time.Minute, "show", "HEAD") },
		"lifecycle": func() (string, error) { return lifecycleGit(dir, time.Minute, "show", "HEAD") },
	} {
		out, err := run()
		if all := out + fmt.Sprint(err); strings.Contains(all, "FAKE") || !strings.Contains(out, "fatal:") {
			t.Errorf("%s: %s / %v", name, out, err)
		}
	}
}
