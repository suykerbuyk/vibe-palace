// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/departure"
)

// wantCredentialRefusal: err is the credential refusal and repeats no fake
// secret.
func wantCredentialRefusal(t *testing.T, what string, err, sentinel error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: accepted", what)
		return
	}
	// The whole reason: git's withheld-output notice also says "may carry a
	// credential".
	if !strings.Contains(err.Error(), credentialURLReason) || strings.Contains(err.Error(), "FAKE") {
		t.Errorf("%s: want the credential refusal without the secret, got: %v", what, err)
	}
	if sentinel != nil && !errors.Is(err, sentinel) {
		t.Errorf("%s: error does not wrap %v: %v", what, sentinel, err)
	}
}

// gitSpy puts a git on PATH that records every invocation.
func gitSpy(t *testing.T) (calls func() string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "git.log")
	stubGit(t, `echo "$*" >> '`+log+`'
exec REALGIT "$@"`)
	return func() string {
		data, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return string(data)
	}
}

// Which forms each command refuses. publish is copy --from and delete
// --moved-to; vault is init and clone's recorded entries; typed is clone <url>.
func TestCredentialURLRefusalTable(t *testing.T) {
	type row struct {
		url                   string
		publish, init, cloned bool // refused
	}
	const no, yes = false, true
	for _, r := range []row{
		{"git@host:path", no, no, no},
		{"git@host:dir@x", no, no, no},
		{"john@host:path", no, no, no},
		{"ssh://john@host/r", no, no, no},
		{"ssh://git@host/r", no, no, no},
		// A token used as the whole ssh username is not detected.
		{"TOKEN@host:path", no, no, no},
		{"ssh://TOKEN@host/r", no, no, no},
		{"https://host/r", no, no, no},
		{"/home/x/a@b", no, no, no},
		{"./dir@x", no, no, no},
		{"file:///C:/work/a@b", no, no, no},

		{"john:FAKE@host:path", yes, yes, yes},
		{"ssh://john:FAKE@host/r", yes, yes, yes},
		{"https://FAKE@host/r", yes, yes, yes},
		{"https://git@host/r", yes, yes, yes},
		{"https:///u:FAKE@host/r", yes, yes, yes},
		{"ssh://john%40corp@host/r", yes, yes, yes},
		{"first+last@host:path", yes, yes, yes},
		{"ssh://first+last@host/r", yes, yes, yes},
		{"host:dir@x", yes, yes, yes},
		{"https://host/a@b", yes, yes, yes},
		{`C:\work\a@b`, yes, yes, yes},
		{"C:/work/a@b", yes, yes, yes},

		{"https://host/r?token=FAKE", yes, yes, no},
		{"file:///srv/a?b", yes, yes, no},
		{"https://host/r?ref=a@b", yes, yes, yes},
		{"https://host?x", yes, yes, yes},
		{"https://u:12/FAKE?z@host/r", yes, yes, yes},
	} {
		rs := []RecordedRemote{{Name: "origin", URL: r.url}}
		got := row{
			url:     r.url,
			publish: RefuseCredentialCopySource(r.url) != nil,
			init:    initCheckRemotes(rs, refuseCredentialInitRemote) != nil,
			cloned:  cloneURLMayCarry(r.url),
		}
		if got != r {
			t.Errorf("%s: refused publish=%v init=%v clone=%v; want %v %v %v",
				r.url, got.publish, got.init, got.cloned, r.publish, r.init, r.cloned)
		}
		if recorded := initCheckRemotes(rs, refuseCredentialRecordedRemote) != nil; recorded != r.cloned {
			t.Errorf("%s: recorded entry refused=%v, want %v", r.url, recorded, r.cloned)
		}
		del := DeleteRequest{Projects: []string{"p"}, MovedTo: r.url}.validate()
		if refused := del != nil && strings.Contains(del.Error(), credentialURLReason); refused != r.publish {
			t.Errorf("%s: delete refused=%v, want %v (%v)", r.url, refused, r.publish, del)
		}
	}
}

func TestCopyRefusesACredentialFrom(t *testing.T) {
	noProxy(t)
	f := newCopyFix(t)
	head := gitRun(t, f.V, "rev-parse", "HEAD")
	calls := gitSpy(t)
	for _, from := range []string{
		"https://h.invalid/r.git?token=FAKEQ",
		"john:FAKEPW@h.invalid:r.git",
		// Not a remote URL: that refusal would print it.
		"https:///u:FAKEPW@",
	} {
		req := f.req("p")
		req.From = from
		_, err := PlanCopy(req)
		wantCredentialRefusal(t, "plan "+from, err, ErrCopyRefused)
		_, err = ApplyCopy(req)
		wantCredentialRefusal(t, "apply "+from, err, ErrCopyRefused)
	}
	if got := calls(); got != "" {
		t.Errorf("git ran before the refusal:\n%s", got)
	}
	if got := gitRun(t, f.V, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved: %s", got)
	}
	if got := gitRun(t, f.V, "status", "--porcelain", "-uall"); got != "" {
		t.Errorf("the vault changed:\n%s", got)
	}
	if _, found, _ := readLifecycleMarker(f.V); found {
		t.Error("a marker was left")
	}
}

func TestDeleteRefusesACredentialMovedTo(t *testing.T) {
	noProxy(t)
	v := initTestRepo(t)
	calls := gitSpy(t)
	for _, to := range []string{
		"https://h.invalid/r.git?token=FAKEQ",
		"john:FAKEPW@h.invalid:r.git",
		// Each of these is refused by a later check that would print it, or
		// that would say something else.
		"https://u:FAKEPW@h.invalid/<",
		"https://u:FAKEPW@h.invalid/" + strings.Repeat("a", departure.MaxLabelLen),
		"https:///u:FAKEPW@",
	} {
		req := DeleteRequest{Projects: []string{"p"}, MovedTo: to}
		_, err := PlanDelete(v, req)
		wantCredentialRefusal(t, "plan", err, nil)
		_, err = ApplyDelete(v, req)
		wantCredentialRefusal(t, "apply", err, nil)
	}
	if got := calls(); got != "" {
		t.Errorf("git ran before the refusal:\n%s", got)
	}
}

func TestInitRefusesACredentialRemote(t *testing.T) {
	initEnv(t)
	noProxy(t)
	calls := gitSpy(t)
	for what, r := range map[string]RecordedRemote{
		"query":         {Name: "origin", URL: "https://h.invalid/r.git?token=FAKEQ"},
		"scp password":  {Name: "origin", URL: "john:FAKEPW@h.invalid:r.git"},
		"three slashes": {Name: "origin", URL: "https:///u:FAKEPW@h.invalid/r"},
		// --remote <url> without name= splits at the query's '='.
		"no name": {Name: "https://u:FAKEPW@h.invalid/r?token", URL: "FAKEQ"},
	} {
		for _, dry := range []bool{true, false} {
			path := filepath.Join(t.TempDir(), "v")
			_, err := InitVault(context.Background(), InitVaultRequest{
				Path: path, Remotes: []RecordedRemote{r}, Scaffold: testScaffold, DryRun: dry,
			})
			wantCredentialRefusal(t, what, err, ErrInitRemoteBad)
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: %s was created", what, path)
			}
		}
	}
	if got := calls(); got != "" {
		t.Errorf("git ran before the refusal:\n%s", got)
	}
}

// An init that an older vp left unfinished, over a URL now refused: the
// refusal touches nothing, with and without a recorded commit.
func TestInitRefusalLeavesAPendingMarker(t *testing.T) {
	for name, seam := range map[string]*func() error{"before the commit": &initAfterMarker, "after the commit": &initAfterCommit} {
		t.Run(name, func(t *testing.T) {
			initEnv(t)
			origin, github := twoEmptyRemotes(t)
			path := filepath.Join(t.TempDir(), "v")
			req := initReq(path, origin, github)
			seamInit(t, seam, func() error { return errKilledInit })
			if _, err := InitVault(context.Background(), req); !errors.Is(err, errKilledInit) {
				t.Fatalf("the killed run: %v", err)
			}
			// Rewrite the marker as the older vp would have written it.
			req.Remotes[0].URL += "?token=FAKEQ"
			markerPath, err := lifecycleMarkerPath(path)
			if err != nil {
				t.Fatal(err)
			}
			m, found, err := readLifecycleMarker(path)
			if !found || err != nil {
				t.Fatal(found, err)
			}
			m.Remotes[0] = req.Remotes[0].spec()
			data, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(markerPath, data, 0o644); err != nil {
				t.Fatal(err)
			}
			state := func() string {
				data, err := os.ReadFile(markerPath)
				if err != nil {
					return "no marker: " + err.Error()
				}
				head, _ := gitCmd(path, lifecycleNetTimeout, "rev-parse", "--verify", "-q", "HEAD")
				tree, _ := gitCmd(path, lifecycleNetTimeout, "status", "--porcelain", "-uall")
				return fmt.Sprintf("%s\n%s\n%s", data, head, tree)
			}
			before := state()
			*seam = func() error { return nil }
			_, err = InitVault(context.Background(), req)
			wantCredentialRefusal(t, "re-run", err, ErrInitRemoteBad)
			if after := state(); after != before {
				t.Errorf("the vault changed:\n--- before\n%s\n--- after\n%s", before, after)
			}
		})
	}
}

// sshToDir makes git's ssh serve the repositories under dir: a relative scp
// path resolves there, and no URL is rewritten.
func sshToDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("GIT_SSH_COMMAND", `f(){ for a; do c=$a; done; cd '`+dir+`' && eval "$c"; }; f`)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
}

// A plain ssh username is not a credential: init records it unmasked, its
// printed re-run line runs as printed, an interrupted init resumes, and clone
// accepts the vault, its own interrupted run included.
func TestSSHUsernameInitResumeAndClone(t *testing.T) {
	initEnv(t)
	remotes := t.TempDir()
	for _, n := range []string{"a.git", "b.git"} {
		gitRun(t, remotes, "init", "-q", "--bare", "-b", "main", n)
	}
	sshToDir(t, remotes)
	urls := []string{"john@h.invalid:a.git", "ssh://john@h.invalid" + filepath.ToSlash(remotes) + "/b.git"}
	path := filepath.Join(t.TempDir(), "v")
	req := InitVaultRequest{
		Path:     path,
		Remotes:  []RecordedRemote{{Name: "origin", URL: urls[0]}, {Name: "mirror", URL: urls[1]}},
		Scaffold: testScaffold,
	}
	seamInit(t, &initAfterCommit, func() error { return errKilledInit })
	if _, err := InitVault(context.Background(), req); !errors.Is(err, errKilledInit) {
		t.Fatalf("the killed run: %v", err)
	}
	m, _, err := readLifecycleMarker(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range urls {
		if !strings.Contains(m.Rerun, u) {
			t.Errorf("the re-run line does not name %s: %s", u, m.Rerun)
		}
	}
	initAfterCommit = func() error { return nil }
	// Publish to one remote first, so the re-run finishes rather than restarts.
	gitRun(t, path, "push", "-q", "origin", "main")
	rep, err := InitVault(context.Background(), req)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if !rep.Resumed || len(rep.PublishedTo) != 2 {
		t.Fatalf("resume report: %+v", rep)
	}
	recorded, err := ReadRecordedRemotes(path)
	if err != nil {
		t.Fatal(err)
	}
	undo := strings.Join(rep.Undo, "\n")
	for i, u := range urls {
		if !strings.Contains(undo, "("+u+")") {
			t.Errorf("the undo lines do not name %s:\n%s", u, undo)
		}
		if recorded[i].URL != u {
			t.Errorf("remotes.toml holds %q, want %q", recorded[i].URL, u)
		}
	}

	creq := CloneRequest{URL: urls[0], Path: filepath.Join(t.TempDir(), "clone")}
	old := cloneAfterRename
	cloneAfterRename = func() error { return errKilledClone }
	_, err = CloneVault(context.Background(), creq)
	cloneAfterRename = old
	if !errors.Is(err, errKilledClone) {
		t.Fatalf("the stopped clone: %v", err)
	}
	crep, err := CloneVault(context.Background(), creq)
	if err != nil {
		t.Fatalf("clone resume: %v", err)
	}
	if !crep.Resumed || len(crep.Remotes) != 2 {
		t.Errorf("clone report: %+v", crep)
	}
	if got := gitRun(t, creq.Path, "remote", "get-url", "mirror"); got != urls[1] {
		t.Errorf("the clone's mirror is %q", got)
	}
}

func TestCloneRefusesACredentialTypedURL(t *testing.T) {
	noProxy(t)
	calls := gitSpy(t)
	for _, u := range []string{"john:FAKEPW@h.invalid:r.git", "https:///u:FAKEPW@h.invalid/r", "https://git@h.invalid/FAKE"} {
		_, err := CloneVault(context.Background(), CloneRequest{URL: u, Path: filepath.Join(t.TempDir(), "v")})
		wantCredentialRefusal(t, u, err, ErrCloneCredentials)
	}
	if got := calls(); got != "" {
		t.Errorf("git ran before the refusal:\n%s", got)
	}
}

func TestCloneRefusesACredentialRecordedRemote(t *testing.T) {
	noProxy(t)
	f := newCloneFixture(t)
	f.commitB(t, remotesFile, renderRemotesFile([]RecordedRemote{
		{Name: "origin", URL: fileURL(f.origin)},
		{Name: "mirror", URL: "john:FAKEPW@h.invalid:r.git"},
	}))
	rebindGit(t, f.B, "push", "-q", "origin", "main")
	pre := bindRead(t, f.cfg)
	_, err := CloneVault(context.Background(), f.req())
	wantCredentialRefusal(t, "recorded", err, ErrCloneCredentials)
	f.assertNothingWritten(t, pre)
}

// A password holding '/' and '?' puts the '?' where a path's query would be;
// the '@' after it says it is not one.
func TestCloneStripsAQueryOnlyWithoutAnAt(t *testing.T) {
	noProxy(t)
	_, err := CloneVault(context.Background(), CloneRequest{
		URL: "https://u:12/FAKE?z@h.invalid/r", Path: filepath.Join(t.TempDir(), "v"),
	})
	wantCredentialRefusal(t, "clone", err, ErrCloneCredentials)
}

// The refusals are on input only: a value already stored is still read.
func TestStoredCredentialURLStillReads(t *testing.T) {
	const u = "https://h.invalid/r.git?token=FAKEOLD"
	data, err := departure.Record{Slug: "qa", Kind: departure.MovedToVault, To: u, Date: "2026-12-22"}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if rec := departure.Parse("qa", data); rec.Malformed != "" || rec.To != u {
		t.Errorf("departure record: %+v", rec)
	}
	root := t.TempDir()
	writeFile(t, root, remotesFile, renderRemotesFile([]RecordedRemote{{Name: "origin", URL: u}}))
	rs, err := ReadRecordedRemotes(root)
	if err != nil || len(rs) != 1 || rs[0].URL != u {
		t.Errorf("recorded remotes: %v %v", rs, err)
	}
}
