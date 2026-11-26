// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/embedder"
	"github.com/suykerbuyk/vibe-palace/internal/ingest"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// setupTestVaultEnv creates a temp vault and configures the global-config
// lookup so that storage.OpenVaultGlobal (and OpenVaultFromCwd, absent any
// cwd override) find a valid config pointing to the temp vault.
//
// It sandboxes the same four vars as initTestEnv, for the same per-GOOS
// reasons documented there: HOME/USERPROFILE for os.UserHomeDir (a command
// reaching hook.Install() would otherwise rewrite the developer's real
// ~/.claude/settings.json), and XDG_CONFIG_HOME/APPDATA for
// os.UserConfigDir, which honors XDG on Linux and %AppData% on Windows.
//
// XDG_CACHE_HOME goes under the sandboxed home too (<home>/.cache), and the
// embedder seam is forbidden (forbidVaultEmbedder): a test that needs an
// embedder substitutes one with stubVaultEmbedder. Together they mean no test
// built on this helper can reach the ~90 MB ONNX model download — whose
// go-huggingface downloader has a data race that `go test -race` reports as a
// failure in OUR tests — through any seam-routed site: setupEmbedder (both
// migrate subcommands), `vp search`, bootstrap(), and `vp check`'s Embedder
// row (gatherCheckResults hands check.CheckEmbedder a closure over
// newVaultEmbedder). A test that drives runCheck against this helper's valid
// temp vault therefore fails loudly instead of cold-downloading; the full-suite
// check tests use healthyCheckEnv, which stubs the seam. Do not route a new
// construction site around the seam, and do not re-pin XDG_CACHE_HOME to the
// host cache.
//
// Returns the vault root path; the env is restored by t.Setenv's cleanup.
func setupTestVaultEnv(t *testing.T) string {
	t.Helper()
	return setupTestVaultEnvAt(t, t.TempDir())
}

// setupTestVaultEnvAt is setupTestVaultEnv, parametrized on the vault
// directory instead of creating its own t.TempDir(). Use this when the test
// needs the vault to already sit somewhere specific — e.g. nested inside a
// pre-built enclosing repository — rather than at a fresh, standalone temp
// directory.
//
// Returns vaultDir unchanged, for symmetry with setupTestVaultEnv.
func setupTestVaultEnvAt(t *testing.T, vaultDir string) string {
	t.Helper()

	configDir := t.TempDir()
	homeDir := t.TempDir()

	// Create the config directory structure.
	vpConfigDir := filepath.Join(configDir, "vibe-palace")
	os.MkdirAll(vpConfigDir, 0o755)

	// Write config.toml pointing to our temp vault.
	configContent := `vault_path = "` + vaultDir + `"` + "\n"
	os.WriteFile(filepath.Join(vpConfigDir, "config.toml"), []byte(configContent), 0o644)

	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("APPDATA", configDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(homeDir, ".cache"))
	forbidVaultEmbedder(t)

	return vaultDir
}

// embedderSeamEnv is set by both seam helpers. Its value records which one ran
// last ("forbid" or "stub"), and setting it at all is what makes the helpers
// parallel-safe: t.Setenv panics in a test that has called t.Parallel, so a
// parallel test cannot race another on the newVaultEmbedder package variable.
const embedderSeamEnv = "VP_TEST_EMBEDDER_SEAM"

// embedderSeamRecorder is the slice of testing.TB the seam helpers use. It is
// narrow so a test can hand in a recorder and observe the forbid path failing
// without failing itself.
type embedderSeamRecorder interface {
	Helper()
	Errorf(format string, args ...any)
	Cleanup(func())
	Setenv(key, value string)
}

// errEmbedderForbidden is what a forbidden newVaultEmbedder returns.
var errEmbedderForbidden = errors.New("embedder construction forbidden by forbidVaultEmbedder")

// forbidVaultEmbedder replaces newVaultEmbedder, for the rest of the test, with
// one that fails the test and returns errEmbedderForbidden. It uses Errorf,
// not Fatal, because the MCP stack's lazy embedder can construct off the test
// goroutine, where Fatal is not allowed.
func forbidVaultEmbedder(t embedderSeamRecorder) {
	t.Helper()
	// Setenv FIRST: under t.Parallel it panics before the variable is touched.
	t.Setenv(embedderSeamEnv, "forbid")
	prev := newVaultEmbedder
	t.Cleanup(func() { newVaultEmbedder = prev })
	newVaultEmbedder = func(*storage.Vault, storage.Config) (embedder.Embedder, error) {
		t.Errorf("forbidVaultEmbedder: this test constructed the ONNX embedder, which downloads ~90 MB on a cold cache; " +
			"setupTestVaultEnv forbids that — substitute one with stubVaultEmbedder, or stop the code path reaching it")
		return nil, errEmbedderForbidden
	}
}

// stubVaultEmbedder replaces newVaultEmbedder, for the rest of the test, with
// one that returns emb, and returns a pointer to its construction count.
func stubVaultEmbedder(t embedderSeamRecorder, emb embedder.Embedder) *int {
	t.Helper()
	// Setenv FIRST: under t.Parallel it panics before the variable is touched.
	t.Setenv(embedderSeamEnv, "stub")
	var constructed int
	prev := newVaultEmbedder
	t.Cleanup(func() { newVaultEmbedder = prev })
	newVaultEmbedder = func(*storage.Vault, storage.Config) (embedder.Embedder, error) {
		constructed++
		return emb, nil
	}
	return &constructed
}

// seamRecorder is an embedderSeamRecorder that records instead of failing.
type seamRecorder struct {
	errors   []string
	cleanups []func()
	env      map[string]string
}

func (r *seamRecorder) Helper() {}
func (r *seamRecorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}
func (r *seamRecorder) Cleanup(f func()) { r.cleanups = append(r.cleanups, f) }
func (r *seamRecorder) Setenv(k, v string) {
	if r.env == nil {
		r.env = map[string]string{}
	}
	r.env[k] = v
}

// runCleanups runs the recorded cleanups last-registered first, as testing does.
func (r *seamRecorder) runCleanups() {
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		r.cleanups[i]()
	}
}

// seamFunc identifies the function newVaultEmbedder currently holds.
func seamFunc() uintptr { return reflect.ValueOf(newVaultEmbedder).Pointer() }

// TestForbidVaultEmbedderRecordsAndRestores drives forbidVaultEmbedder through
// a recorder, so the forbidden construction can be observed failing without
// failing this test.
func TestForbidVaultEmbedderRecordsAndRestores(t *testing.T) {
	before := seamFunc()
	rec := &seamRecorder{}
	forbidVaultEmbedder(rec)
	if rec.env[embedderSeamEnv] != "forbid" {
		t.Errorf("%s = %q, want \"forbid\"", embedderSeamEnv, rec.env[embedderSeamEnv])
	}

	emb, err := newVaultEmbedder(nil, storage.Config{})
	if !errors.Is(err, errEmbedderForbidden) || emb != nil {
		t.Errorf("forbidden seam returned (%v, %v), want (nil, errEmbedderForbidden)", emb, err)
	}
	if len(rec.errors) != 1 || !strings.Contains(rec.errors[0], "stubVaultEmbedder") {
		t.Errorf("recorded errors = %q, want one naming stubVaultEmbedder", rec.errors)
	}

	rec.runCleanups()
	if seamFunc() != before {
		t.Error("newVaultEmbedder was not restored by the helper's cleanup")
	}
}

// TestSetupTestVaultEnvInstallsEmbedderForbid locks the guard INTO the harness:
// only forbidVaultEmbedder sets the seam variable to "forbid", so dropping the
// call from setupTestVaultEnv turns this red.
func TestSetupTestVaultEnvInstallsEmbedderForbid(t *testing.T) {
	setupTestVaultEnv(t)
	if got := os.Getenv(embedderSeamEnv); got != "forbid" {
		t.Errorf("%s = %q after setupTestVaultEnv, want \"forbid\"", embedderSeamEnv, got)
	}
}

// TestEmbedderSeamHelpersRefuseParallel pins that both helpers panic in a
// parallel test (through t.Setenv) BEFORE touching the package variable, so
// two parallel tests can never race on it.
func TestEmbedderSeamHelpersRefuseParallel(t *testing.T) {
	helpers := map[string]func(*testing.T){
		"forbid": func(t *testing.T) { forbidVaultEmbedder(t) },
		"stub":   func(t *testing.T) { stubVaultEmbedder(t, embedder.NewMock(8)) },
	}
	t.Run("parallel", func(t *testing.T) {
		t.Parallel()
		for name, helper := range helpers {
			before := seamFunc()
			panicked := func() (msg string) {
				defer func() {
					if r := recover(); r != nil {
						msg = fmt.Sprint(r)
					}
				}()
				helper(t)
				return ""
			}()
			if !strings.Contains(panicked, "Setenv") {
				t.Errorf("%s: helper did not panic through t.Setenv under t.Parallel (recovered %q)", name, panicked)
			}
			if seamFunc() != before {
				t.Errorf("%s: helper swapped newVaultEmbedder before panicking", name)
			}
		}
	})
}

// setHostGlobalTranscripts rewrites the host GLOBAL config
// (~/.config/vibe-palace/config.toml, which setupTestVaultEnvAt placed under
// XDG_CONFIG_HOME) so [index] transcripts has the given value.
//
// It exists because the host default is now transcripts = false: a test that
// asserts an archive IS ingested must opt the host in, or it passes
// vacuously over a run that admitted nothing. Guards of the exclusion itself
// use the value true deliberately — the one OPPOSITE the default — so that
// breaking the config layering flips what they observe.
func setHostGlobalTranscripts(t *testing.T, vaultDir string, on bool) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "vibe-palace", "config.toml")
	body := `vault_path = "` + vaultDir + "\"\n\n[index]\ntranscripts = " +
		map[bool]string{true: "true", false: "false"}[on] + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// productionIngestFreeSpace is ingestFreeSpace as the package initialised it,
// captured by TestMain before it installs plentyFreeSpace.
var productionIngestFreeSpace ingest.FreeSpaceReader

// plentyFreeSpace is the free-space reader TestMain installs for every test:
// far above any reserve, independent of the host (the same figures as
// internal/ingest's plentyFree).
type plentyFreeSpace struct{}

func (plentyFreeSpace) Free(string) (ingest.FreeSpace, error) {
	return ingest.FreeSpace{Bytes: 100 << 30, Inodes: 100_000_000, HasInodes: true}, nil
}

// countingFreeSpace reports a fixed figure and counts its reads, so a test can
// prove a site consulted the seam at all, whatever the host has free.
type countingFreeSpace struct {
	mu    sync.Mutex
	free  ingest.FreeSpace
	calls int
}

func (r *countingFreeSpace) Free(string) (ingest.FreeSpace, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.free, nil
}

func (r *countingFreeSpace) Calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// freeSpaceSeamEnv is set by stubIngestFreeSpace only so that t.Setenv panics
// in a t.Parallel test, which therefore cannot race another on the
// ingestFreeSpace package variable (the embedderSeamEnv trick). Production
// never reads it.
const freeSpaceSeamEnv = "VP_TEST_FREESPACE_SEAM"

// stubIngestFreeSpace replaces ingestFreeSpace with r for the rest of the test.
func stubIngestFreeSpace(t *testing.T, r ingest.FreeSpaceReader) {
	t.Helper()
	// Setenv FIRST: under t.Parallel it panics before the variable is touched.
	t.Setenv(freeSpaceSeamEnv, "stub")
	prev := ingestFreeSpace
	t.Cleanup(func() { ingestFreeSpace = prev })
	ingestFreeSpace = r
}
