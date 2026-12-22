// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testinfra

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const retainHelperEnv = "VP_TEST_RETAIN_HELPER"

// TestRetainOnFailureHelper is the failing test TestRetainOnFailureKeepsOnly…
// runs in a subprocess.
func TestRetainOnFailureHelper(t *testing.T) {
	mode := os.Getenv(retainHelperEnv)
	if mode == "" {
		return
	}
	dir := RetainOnFailure(t, "helper")
	t.Logf("fixture=%s", dir)
	if mode == "fail" {
		t.Error("failing on purpose")
	}
}

// runRetainHelper returns the helper's output and the fixture it was given.
func runRetainHelper(t *testing.T, mode, keep string) (string, string) {
	t.Helper()
	t.Setenv(retainHelperEnv, mode)
	t.Setenv("VP_E2E_KEEP_DIR", keep)
	out, err := exec.Command(os.Args[0], "-test.run=^TestRetainOnFailureHelper$", "-test.v").CombinedOutput()
	if (err != nil) != (mode == "fail") {
		t.Fatalf("helper %s: err=%v\n%s", mode, err, out)
	}
	_, rest, ok := strings.Cut(string(out), "fixture=")
	if !ok {
		t.Fatalf("helper printed no fixture:\n%s", out)
	}
	dir, _, _ := strings.Cut(rest, "\n")
	return string(out), strings.TrimSpace(dir)
}

func TestRetainOnFailureKeepsOnlyUnderTheKeepDir(t *testing.T) {
	gone := func(dir string) bool { _, err := os.Stat(dir); return os.IsNotExist(err) }

	out, dir := runRetainHelper(t, "fail", "")
	if !gone(dir) {
		t.Errorf("without VP_E2E_KEEP_DIR a failed test left %s", dir)
	}
	if !strings.Contains(out, "set VP_E2E_KEEP_DIR") {
		t.Errorf("the failure does not say how to keep the tree:\n%s", out)
	}

	keep := filepath.Join(t.TempDir(), "not", "yet")
	_, dir = runRetainHelper(t, "fail", keep)
	if filepath.Dir(dir) != keep || gone(dir) {
		t.Errorf("a failed test's tree %s was not kept under %s", dir, keep)
	}
	if !strings.HasPrefix(filepath.Base(dir), "vp-e2e-helper.") {
		t.Errorf("name %q does not match ci.yml's upload glob", filepath.Base(dir))
	}
	if _, dir = runRetainHelper(t, "pass", keep); !gone(dir) {
		t.Errorf("a passing test left %s", dir)
	}
}
