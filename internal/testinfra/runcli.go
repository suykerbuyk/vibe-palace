// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testinfra

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// Binary build is cached across the whole test process — `go build` is the
// expensive step, not the invocations. Promoted verbatim from
// internal/integration/template_reconcile_test.go's buildVPBinary.
var (
	vpBinaryOnce sync.Once
	vpBinaryPath string
	vpBinaryErr  error
)

// realEnviron is captured at package init -- before any test in this binary
// can have called t.Setenv (Go guarantees every package's init() completes
// before any test function runs). BuildVPBinary's own `go build` subprocess
// must use THIS, not a live os.Environ(), so it can never inherit a calling
// test's isolated HOME/GOPATH/GOMODCACHE -- see
// buildvpbinary-leaks-isolated-home-poisoning-tempdir-cleanup for what
// happens when it does: go build defaults GOMODCACHE under the poisoned
// HOME, downloads modules into that test's own TempDir, and Go's own
// read-only module-cache permissions then make t.TempDir()'s cleanup fail
// with "permission denied".
var realEnviron = os.Environ()

// BuildVPBinary compiles cmd/vp once per test process (sync.Once-cached) and
// returns the resulting binary path. Promoted verbatim from
// internal/integration/template_reconcile_test.go's buildVPBinary, including
// the Windows .exe-suffix requirement.
//
// 🔴 THE .exe SUFFIX IS LOAD-BEARING ON WINDOWS, NOT COSMETIC. os/exec
// resolves an extension-less path against PATHEXT, so a binary built as plain
// "vp" cannot be launched at all — it fails with the misleading "executable
// file not found in %PATH%" even though the file is right there. That
// defeated the ENTIRE windows-lock job for 11+ consecutive pushes
// (2026-07-21 → 2026-07-26): all 16 children of
// TestIntegration_VaultLockCrossProcess failed to exec, and the resulting
// "lost update" / "an edit was clobbered" assertions read as a
// lock-correctness bug when nothing had ever run.
func BuildVPBinary(t *testing.T) string {
	t.Helper()
	vpBinaryOnce.Do(func() {
		dir, err := testutil.ProcessTempDir("vp-integration-bin-")
		if err != nil {
			vpBinaryErr = err
			return
		}
		bin := filepath.Join(dir, "vp")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", bin,
			"github.com/suykerbuyk/vibe-palace/cmd/vp")
		cmd.Env = realEnviron
		cmd.Stderr = os.Stderr
		cmd.Stdout = os.Stderr
		if err := cmd.Run(); err != nil {
			vpBinaryErr = err
			return
		}
		vpBinaryPath = bin
	})
	if vpBinaryErr != nil {
		t.Fatalf("build vp binary: %v", vpBinaryErr)
	}
	return vpBinaryPath
}

// CLIResult captures one exec of the built vp binary. RunCLI never fails the
// test itself — callers assert ExitCode/Stdout/Stderr directly, or call Must
// for the old runVP-style fatal-on-nonzero convenience.
type CLIResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// RunCLI execs BuildVPBinary(t) with args in dir, using env as cmd.Env after
// prepending the built binary's directory to PATH. This makes child `vp`
// invocations resolve to the same test-built binary even when env puts
// testinfra.SentinelPATH first; all other host CLI sentinels remain after it.
// The rest of env is kept isolated and unchanged. Build it via
// (*Env).Environ(extra...), or by hand for cases that need something Environ
// doesn't produce — e.g. a dead HTTPS_PROXY. stdin may be nil. RunCLI never
// falls back to os.Environ() implicitly: callers own isolation, and a
// nil/empty env gets only the built vp directory in PATH.
//
// A non-zero exit is not a Go test failure by itself — cases that expect a
// non-zero exit (e.g. ExitUser on bad input) need CLIResult.ExitCode to stay
// inspectable rather than aborting the test. An exec failure that never
// produced an exit code (binary missing, permission denied, …) IS a hard
// t.Fatalf: no CLIResult is meaningful in that case.
func RunCLI(t *testing.T, env []string, dir string, stdin []byte, args ...string) CLIResult {
	t.Helper()
	bin := BuildVPBinary(t)

	cmd := exec.Command(bin, args...)
	cmd.Env = withBuiltVPOnPath(env, bin)
	cmd.Dir = dir
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("RunCLI: exec %s %v: %v", bin, args, err)
		}
	}
	return CLIResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: exitCode}
}

func withBuiltVPOnPath(env []string, bin string) []string {
	updated := append([]string(nil), env...)
	for i := len(updated) - 1; i >= 0; i-- {
		key, value, ok := strings.Cut(updated[i], "=")
		if !ok || !isPathEnvKey(key) {
			continue
		}
		updated[i] = key + "=" + filepath.Dir(bin) + string(os.PathListSeparator) + value
		return updated
	}
	return append(updated, "PATH="+filepath.Dir(bin))
}

func isPathEnvKey(key string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(key, "PATH")
	}
	return key == "PATH"
}

// Must fails the test if ExitCode != 0, echoing stdout+stderr, and returns r
// for chaining (e.g. testinfra.RunCLI(...).Must(t).Stdout).
func (r CLIResult) Must(t *testing.T) CLIResult {
	t.Helper()
	if r.ExitCode != 0 {
		t.Fatalf("vp exited %d\n--- stdout ---\n%s\n--- stderr ---\n%s", r.ExitCode, r.Stdout, r.Stderr)
	}
	return r
}

// keepDirEnv names the directory e2e trees are retained in. Unset, nothing
// outlives its test.
const keepDirEnv = "VP_E2E_KEEP_DIR"

// KeepDir returns the VP_E2E_KEEP_DIR directory, creating it, or "" when the
// variable is unset. It fails the test if the directory is inside a git work
// tree, where a vault fixture cannot be initialised.
func KeepDir(t *testing.T) string {
	t.Helper()
	keep := os.Getenv(keepDirEnv)
	if keep == "" {
		return ""
	}
	if err := os.MkdirAll(keep, 0o755); err != nil {
		t.Fatalf("%s: %v", keepDirEnv, err)
	}
	if !testutil.NoGitAncestor(keep) {
		t.Fatalf("%s=%s is inside a git work tree", keepDirEnv, keep)
	}
	return keep
}

// RetainOnFailure returns a fresh directory named "vp-e2e-<tag>.<random>" that
// is removed on cleanup. With VP_E2E_KEEP_DIR set it is made under that
// directory and kept when the test failed, so ci.yml can upload it; without
// the variable it is removed pass or fail, like t.TempDir(), and a failure
// says how to keep it.
func RetainOnFailure(t *testing.T, tag string) string {
	t.Helper()
	keep := KeepDir(t)
	dir, err := os.MkdirTemp(keep, "vp-e2e-"+tag+".")
	if err != nil {
		t.Fatalf("RetainOnFailure: mkdtemp: %v", err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			if keep != "" {
				t.Logf("retained tmpdir: %s", dir)
				return
			}
			t.Logf("set %s=<dir> to keep this tree", keepDirEnv)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Logf("RetainOnFailure: cleanup %s: %v", dir, err)
		}
	})
	return dir
}
