// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !unix

package gitproc

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

// Without process groups the wrappers are the plain os/exec calls: output is
// returned, an exit status is an *exec.ExitError, and KillAll is harmless.
func TestPlainFallback(t *testing.T) {
	out, err := Output(exec.CommandContext(context.Background(), "git", "--version"))
	if err != nil || !strings.HasPrefix(string(out), "git version") {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	_, err = CombinedOutput(exec.CommandContext(context.Background(), "git", "no-such-subcommand-xyz"))
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want an ExitError", err)
	}
	KillAll()
	KillLive()
	if LiveGroups() != 0 {
		t.Fatal("LiveGroups must be 0 without process groups")
	}
}
