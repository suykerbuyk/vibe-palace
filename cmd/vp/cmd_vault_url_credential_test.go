// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

const cliCredentialURL = "https://u:FAKEPW@h.invalid/r.git?token=FAKEQ"

func wantCLIRefusal(t *testing.T, what, stdout, stderr string, code int, says string) {
	t.Helper()
	if code != cli.ExitUser || !strings.Contains(stderr, says) || strings.Contains(stdout+stderr, "FAKE") {
		t.Errorf("%s: exit %d\nstdout: %s\nstderr: %s", what, code, stdout, stderr)
	}
}

func TestVaultInitCLIDoesNotEchoASpecWithoutAName(t *testing.T) {
	vaultInitEnv(t)
	// Without '=' the whole value is the malformed spec.
	var code int
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			code = cmdVaultInit().Run([]string{filepath.Join(t.TempDir(), "v"), "--remote", "https://u:FAKEPW@h.invalid/r.git"})
		})
	})
	wantCLIRefusal(t, "init", stdout, stderr, code, "--remote number 1 has no '='")
}

func TestVaultCopyAndDeleteCLIRefuseACredentialURL(t *testing.T) {
	setupVaultWithOrigin(t)
	dir, _ := newRepoWithOrigin(t)
	mkfile(t, dir, "Projects/p/resume.md", "p\n")
	// The current data format, so an unguarded --as really renames.
	if err := surface.WriteFormat(dir, surface.RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "p")
	gitRun(t, dir, "push", "origin", "main")
	head := gitHead(t, dir)

	for _, extra := range [][]string{{}, {"--dry-run"}, {"--json"}, {"--as", "newp"}, {"--as", "newp", "--json"}} {
		var out, errOut bytes.Buffer
		// p is already here, so --as would rename it without copying.
		args := append([]string{"p", "--from", cliCredentialURL, "--vault", dir}, extra...)
		code := runVaultCopy(cmdVaultCopy(), args, &out, &errOut)
		wantCLIRefusal(t, "copy "+strings.Join(extra, " "), out.String(), errOut.String(), code, "--from may carry a credential")
	}
	for _, extra := range [][]string{{}, {"--dry-run"}, {"--json"}} {
		var out, errOut bytes.Buffer
		args := append([]string{"p", "--moved-to", cliCredentialURL, "--vault", dir}, extra...)
		code := runVaultProjectDelete(cmdVaultProject(), args, &out, &errOut)
		wantCLIRefusal(t, "delete "+strings.Join(extra, " "), out.String(), errOut.String(), code, "--moved-to may carry a credential")
	}
	if got := gitHead(t, dir); got != head {
		t.Errorf("a refused command committed: HEAD %s -> %s", head, got)
	}
	if _, err := os.Lstat(filepath.Join(dir, "Projects", "newp")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused command renamed p: Projects/newp exists (%v)", err)
	}
}
