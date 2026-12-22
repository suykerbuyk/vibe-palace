// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/departure"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// No URL credential may appear in what the CLI prints. Secrets are fakes holding
// "FAKE"; network URLs are 127.0.0.1:1 or .invalid hosts.

func captureBoth(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	stdout = captureStdout(t, func() { stderr = captureStderr(t, fn) })
	return stdout, stderr
}

func TestVaultPushPullPrintNoURLCredential(t *testing.T) {
	t.Setenv("no_proxy", "127.0.0.1")
	t.Setenv("NO_PROXY", "127.0.0.1")
	dir := idVault(t)
	bare := filepath.Join(t.TempDir(), "bare?token=FAKEQUERY.git")
	copyGit(t, dir, "init", "-q", "--bare", "-b", "main", bare)
	copyGit(t, dir, "remote", "add", "origin", "file://"+bare)

	var code int
	out, errOut := captureBoth(t, func() { code = cmdVaultPush().Run(nil) })
	all := out + errOut
	if code != cli.ExitOK || strings.Contains(all, "FAKE") || !strings.Contains(all, "git output withheld") || !strings.Contains(all, "file://") {
		t.Errorf("successful push: exit %d\n%s", code, all)
	}
	if got, want := copyGit(t, bare, "rev-parse", "main"), copyGit(t, dir, "rev-parse", "HEAD"); got != want {
		t.Errorf("the push did not land under the raw URL: %s, want %s", got, want)
	}

	copyGit(t, dir, "remote", "set-url", "origin", "https://127.0.0.1:1/r.git?token=FAKEQUERY")
	for name, run := range map[string]func() int{
		"push": func() int { return cmdVaultPush().Run(nil) },
		"pull": func() int { return cmdVaultPull().Run(nil) },
	} {
		out, errOut := captureBoth(t, func() { code = run() })
		all := out + errOut
		if code == cli.ExitOK || strings.Contains(all, "FAKE") || !strings.Contains(all, "https://127.0.0.1:1/r.git") {
			t.Errorf("failing %s: exit %d\n%s", name, code, all)
		}
	}
}

// `vault id --backfill --dry-run --json` with an unreachable remote.
func TestVaultIDDryRunJSONUnreachableRemoteIsRedacted(t *testing.T) {
	t.Setenv("no_proxy", "127.0.0.1")
	t.Setenv("NO_PROXY", "127.0.0.1")
	dir := idVault(t)
	copyGit(t, dir, "remote", "add", "origin", "https://127.0.0.1:1/r.git?token=FAKEQUERY")
	out, errOut := captureBoth(t, func() {
		cmdVaultID().Run([]string{"--backfill", "--name", "personal", "--dry-run", "--json"})
	})
	if strings.Contains(out+errOut, "FAKE") || !strings.Contains(out, "https://127.0.0.1:1/r.git") {
		t.Errorf("out %s\nerr %s", out, errOut)
	}
}

// `vault id --backfill --dry-run --json` with a remote that answers ls-remote
// but not the snapshot fetch: the refusal quotes both vp's and git's URL.
func TestVaultIDDryRunJSONSnapshotRefusalIsRedacted(t *testing.T) {
	dir := idVault(t)
	bare := filepath.Join(t.TempDir(), "bare?token=FAKEQUERY.git")
	copyGit(t, dir, "init", "-q", "--bare", "-b", "main", bare)
	copyGit(t, dir, "remote", "add", "origin", "file://"+bare)
	copyGit(t, dir, "push", "-q", "origin", "main")

	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	stub := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *--filter=blob:none*) echo \"fatal: unable to access 'file://%s'\" >&2; exit 128;; esac\nexec '%s' \"$@\"\n", bare, real)
	if err := os.WriteFile(filepath.Join(stub, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stub+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, errOut := captureBoth(t, func() {
		cmdVaultID().Run([]string{"--backfill", "--name", "personal", "--dry-run", "--json"})
	})
	var plan struct {
		Refusals []string `json:"refusals"`
	}
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatalf("--json: %v\n%s\n%s", err, out, errOut)
	}
	joined := strings.Join(plan.Refusals, "\n")
	if strings.Contains(out+errOut, "FAKE") || !strings.Contains(joined, "cannot read its manifest") || !strings.Contains(joined, "fetch file://") {
		t.Errorf("out %s\nerr %s", out, errOut)
	}
}

// migrateState is everything a refused migrate-to must leave alone.
func migrateState(t *testing.T, h *migrateHost) string {
	t.Helper()
	var b strings.Builder
	for _, v := range []string{h.source, h.dest} {
		b.WriteString(copyGit(t, v, "rev-parse", "HEAD") + "\n" + copyGit(t, v, "status", "--porcelain", "--untracked-files=all") + "\n")
		marker := copyGit(t, v, "rev-parse", "--git-path", "vp-lifecycle-pending")
		if !filepath.IsAbs(marker) {
			marker = filepath.Join(v, marker)
		}
		_, err := os.Stat(marker)
		fmt.Fprintf(&b, "marker %v\n", err == nil)
	}
	for _, bare := range []string{h.srcBare, h.destBare} {
		b.WriteString(copyGit(t, bare, "rev-parse", "main") + "\n")
	}
	cfg, err := os.ReadFile(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, departed := departure.Read(h.source, h.slug)
	fmt.Fprintf(&b, "%s\ndeparted %v\n", cfg, departed)
	return b.String()
}

func recordRemote(t *testing.T, vault, url string) {
	t.Helper()
	copyWrite(t, vault, ".vibe-palace/remotes.toml", fmt.Sprintf("[[remote]]\nname = \"origin\"\nurl = %q\n", url))
}

func TestMigrateTo_CredentialedRemoteRefusedBeforeAnyWrite(t *testing.T) {
	for _, tc := range []struct{ name, url, shown string }{
		{"scp password", "u:FAKEPW@h.invalid:repo", "***@h.invalid:repo"},
		{"ssh password", "ssh://u:FAKEPW@h.invalid/r", "ssh://***@h.invalid/r"},
		{"encoded password", "ssh://u%3AFAKEPW@h.invalid/r", "ssh://***@h.invalid/r"},
		{"http userinfo", "https://FAKETOKEN@h.invalid/r", "https://***@h.invalid/r"},
		{"query token", "https://h.invalid/r?token=FAKEQUERY", "https://h.invalid/r"},
		{"at in query, no path", "ssh://john@host.invalid?token=FAKE@tail", "ssh://***"},
	} {
		for _, side := range []string{"source", "destination"} {
			// recorded: the remotes.toml spelling. live: `git remote get-url`.
			for _, from := range []string{"recorded", "live"} {
				t.Run(tc.name+"/"+side+"/"+from, func(t *testing.T) {
					h := newMigrateHost(t)
					vault := h.source
					if side == "destination" {
						vault = h.dest
					}
					if from == "recorded" {
						recordRemote(t, vault, tc.url)
					} else {
						if err := os.Remove(filepath.Join(vault, ".vibe-palace", "remotes.toml")); err != nil {
							t.Fatal(err)
						}
						copyGit(t, vault, "remote", "set-url", "origin", tc.url)
					}
					want := fmt.Sprintf("vp vault migrate-to: choose the %s remote: remote \"origin\"'s URL %s may carry a credential "+
						"(a password, http(s) userinfo or a query string), which migrate-to would print and record in published history; "+
						"use an ssh key or a credential helper instead, or, if the '@' is only path text, write the URL as git@host:path\n", side, tc.shown)
					before := migrateState(t, h)
					for _, args := range [][]string{{h.dest}, {h.dest, "--json"}, {h.dest, "--delete"}} {
						code, out, errOut := runMigrate(t, args...)
						if code != cli.ExitUser || out != "" || errOut != want {
							t.Errorf("%v: exit %d\nstdout %q\nstderr %q\nwant   %q", args, code, out, errOut, want)
						}
					}
					if after := migrateState(t, h); after != before {
						t.Errorf("a refused run wrote something:\n%s\n---\n%s", before, after)
					}
				})
			}
		}
	}
}

// An ssh username is not a credential: the plan runs and prints it.
func TestMigrateTo_SSHUsernamePasses(t *testing.T) {
	h := newMigrateHost(t)
	// Stand-in ssh: run the remote command (the last argument) here.
	t.Setenv("GIT_SSH_COMMAND", `f(){ for a; do c=$a; done; eval "$c"; }; f`)
	t.Setenv("GIT_SSH_VARIANT", "simple")
	src, dst := "ssh://john@h.invalid"+h.srcBare, "ssh://john@h.invalid"+h.destBare
	for vault, url := range map[string]string{h.source: src, h.dest: dst} {
		recordRemote(t, vault, url)
		copyGit(t, vault, "add", "-A")
		copyGit(t, vault, "commit", "-q", "-m", "record the ssh remote")
		copyGit(t, vault, "remote", "set-url", "origin", url)
		copyGit(t, vault, "push", "-q", "origin", "main")
	}
	code, out, errOut := runMigrate(t, h.dest)
	if code != cli.ExitOK || !strings.Contains(out, "copy --from: "+src) {
		t.Fatalf("plan exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, errOut = runMigrate(t, h.dest, "--json")
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != cli.ExitOK {
		t.Fatalf("--json exit %d: %v\n%s\n%s", code, err, out, errOut)
	}
	if got["copy_from"] != src || got["moved_to"] != dst {
		t.Errorf("copy_from %v moved_to %v", got["copy_from"], got["moved_to"])
	}
}

// The preflight refusals that print more than the picked URL.
func TestMigrateDeletePreflightRefusalsAreRedacted(t *testing.T) {
	h := newMigrateHost(t)
	copyWrite(t, h.dest, "Projects/qa/resume.md", "# qa\n") // past the "holds neither" check
	// Every live destination URL is listed when the departure 'To' matches none.
	copyGit(t, h.dest, "remote", "add", "extra", "https://u:FAKELIVE@h.invalid/r?token=FAKELIVE")
	other := testutil.FileURLTempRoot(t, departure.MaxLabelLen)
	m := &migrateContext{source: h.source, slug: "qa", dest: h.dest, checkout: h.checkout, destRemoteURL: "file://" + other}
	var errOut strings.Builder
	if code := migrateDeletePreflight("vp vault migrate-to", m, &errOut); code != cli.ExitUser {
		t.Fatalf("preflight exit %d\n%s", code, errOut.String())
	}
	if s := errOut.String(); strings.Contains(s, "FAKE") || !strings.Contains(s, "matches no live remote") || !strings.Contains(s, "h.invalid/r") {
		t.Errorf("live URL list: %s", s)
	}

	// A departure record left by an earlier run names another destination.
	rec, err := departure.Record{Slug: "qa", Kind: departure.MovedToVault, To: "https://u:FAKEREC@h.invalid/old?token=FAKEREC", Date: "2026-12-22"}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	copyWrite(t, h.source, departure.RelPath("qa"), string(rec))
	errOut.Reset()
	if code := migrateDeletePreflight("vp vault migrate-to", m, &errOut); code != cli.ExitUser {
		t.Fatalf("preflight exit %d\n%s", code, errOut.String())
	}
	if s := errOut.String(); strings.Contains(s, "FAKE") || !strings.Contains(s, "already departed") || !strings.Contains(s, "h.invalid/old") {
		t.Errorf("recorded To: %s", s)
	}
}

// The check also runs on a remote picked by name, and a refusal does not fall
// through to another remote.
func TestMigrateTo_RefusalHoldsForANamedAndAFirstRemote(t *testing.T) {
	for _, tc := range []struct {
		name, side string
		args       []string
	}{
		{"--from-remote", "source", []string{"--from-remote", "origin"}},
		{"--to-remote", "destination", []string{"--to-remote", "origin"}},
		{"first of two", "source", nil},
		{"first of two", "destination", nil},
	} {
		t.Run(tc.name+"/"+tc.side, func(t *testing.T) {
			h := newMigrateHost(t)
			vault, bare := h.source, h.srcBare
			if tc.side == "destination" {
				vault, bare = h.dest, h.destBare
			}
			recorded := "[[remote]]\nname = \"origin\"\nurl = \"https://u:FAKEPW@h.invalid/r\"\n"
			if tc.args == nil {
				recorded += fmt.Sprintf("\n[[remote]]\nname = \"spare\"\nurl = %q\n", "file://"+bare)
				copyGit(t, vault, "remote", "add", "spare", "file://"+bare)
			}
			copyWrite(t, vault, ".vibe-palace/remotes.toml", recorded)
			code, out, errOut := runMigrate(t, append([]string{h.dest}, tc.args...)...)
			if code != cli.ExitUser || out != "" || strings.Contains(errOut, "FAKE") ||
				!strings.Contains(errOut, "choose the "+tc.side+" remote: remote \"origin\"'s URL https://***@h.invalid/r may carry") {
				t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errOut)
			}
		})
	}
}

// git percent-decodes a git:// URL before naming it: nothing of its text is
// shown.
func TestVaultCommandsWithholdADecodedCredential(t *testing.T) {
	dir := idVault(t)
	copyGit(t, dir, "remote", "add", "origin", "git://user%40corp.invalid:FAKEPW@h.invalid/x")
	for name, run := range map[string]func(){
		"push": func() { cmdVaultPush().Run(nil) },
		"pull": func() { cmdVaultPull().Run(nil) },
		"id":   func() { cmdVaultID().Run([]string{"--backfill", "--name", "personal", "--dry-run", "--json"}) },
	} {
		out, errOut := captureBoth(t, run)
		if all := out + errOut; strings.Contains(all, "FAKE") || !strings.Contains(all, "git output withheld") || !strings.Contains(all, "origin") {
			t.Errorf("%s: %s", name, all)
		}
	}
}

// A third slash leaves the authority empty; git still reads the userinfo.
func TestVaultIDAndListMaskAThreeSlashURL(t *testing.T) {
	t.Setenv("no_proxy", "127.0.0.1")
	t.Setenv("NO_PROXY", "127.0.0.1")
	dir := idVault(t)
	copyGit(t, dir, "remote", "add", "origin", "https:///u:FAKEPW@127.0.0.1:1/r")
	for name, run := range map[string]func(){
		"id":   func() { cmdVaultID().Run([]string{"--backfill", "--name", "personal", "--dry-run", "--json"}) },
		"list": func() { cmdVaultList().Run([]string{"--json"}) },
	} {
		out, errOut := captureBoth(t, run)
		if all := out + errOut; strings.Contains(all, "FAKE") || !strings.Contains(all, `"https://***"`) {
			t.Errorf("vault %s: %s", name, all)
		}
	}
}
