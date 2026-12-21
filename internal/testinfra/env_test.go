// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testinfra

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/detachlaunch"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// TestMain runs this package hermetically: XDG_CONFIG_HOME points at the
// checked-in host-config fixture, never the developer's real host config.
func TestMain(m *testing.M) { os.Exit(testutil.RunHermetic(m)) }

// leaksRealHome reports whether s names a path that is the real home or inside
// it but is NOT the isolated fixture or inside it. The fixture may sit under the
// real home when TMPDIR does, so a fixture path is not a leak.
//
// It judges PATHS, not substrings: every absolute-path-like token in s is
// extracted, cleaned (so "..", "." and doubled separators cannot hide where it
// points), and tested for containment component by component. A string
// comparison is evadable by a sibling that shares a prefix ("<fixture>-evil",
// "<fixture>\u00e9vil") or a traversal that cleans to the real home.
func leaksRealHome(s, realHome, fixtureHome string) bool {
	for _, p := range pathTokens(s, fixtureHome) {
		if leaksRealHomePath(p, realHome, fixtureHome) {
			return true
		}
	}
	return false
}

// leaksRealHomePath is the same judgement for a string that IS one path (the
// VaultConfigFilePath call site): the whole string is cleaned as a single path,
// never tokenized, so a TMPDIR containing a space or a delimiter is not split.
// leaksRealHome calls it per token, so the containment rule lives in one place.
func leaksRealHomePath(p, realHome, fixtureHome string) bool {
	p = filepath.Clean(p)
	return pathWithin(p, realHome) && !pathWithin(p, fixtureHome)
}

// pathTokens extracts the absolute-path-like tokens of s: each starts at a '/'
// at the start of s or right after a delimiter, and runs to whitespace, a quote
// or one of the delimiters error text puts around paths. A trailing sentence
// '.' or ',' is not part of the path.
//
// The fixture path is known, so a token that starts with it (ending at a path
// boundary) is read as that whole path even when it contains a delimiter such as
// a space in TMPDIR; only the rest of the token is delimited.
func pathTokens(s, fixtureHome string) []string {
	const delims = " \t\r\n\"'`,;:()[]{}<>|"
	var out []string
	for i := 0; i < len(s); i++ {
		if s[i] != '/' || (i > 0 && !strings.ContainsRune(delims, rune(s[i-1]))) {
			continue
		}
		j := i
		if fixtureHome != "" && strings.HasPrefix(s[i:], fixtureHome) {
			if end := i + len(fixtureHome); end == len(s) || s[end] == '/' || strings.ContainsRune(delims, rune(s[end])) {
				j = end
			}
		}
		for j < len(s) && !strings.ContainsRune(delims, rune(s[j])) {
			j++
		}
		tok := s[i:j]
		if n := len(tok); n > 1 && (tok[n-1] == '.' || tok[n-1] == ',') && tok[n-2] != '.' && tok[n-2] != '/' {
			tok = tok[:n-1]
		}
		out = append(out, tok)
		i = j
	}
	return out
}

// pathWithin reports whether the cleaned absolute path p is dir or inside it,
// compared by path component.
func pathWithin(p, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// TestIsolateEnvCannotResolveOutsideFixture is the negative control the
// task's Verification section asks for: a test that sets no environment of
// its own beyond calling IsolateEnv must not be able to resolve anything
// under the real host HOME/XDG_CONFIG_HOME — proving the fixture actually
// isolates rather than merely appearing to.
//
// os/user.Current().HomeDir reads the passwd/NSS database directly, ignoring
// $HOME, so it is independent ground truth that t.Setenv cannot taint. This
// assumes a cgo-backed build, true for this repo's actual test job today
// per .github/workflows/ci.yml's `go test -short -race -cover ./...` (no
// CGO_ENABLED=0), unlike the separate binary-build job.
func TestIsolateEnvCannotResolveOutsideFixture(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skip("cannot determine the real host home via os/user; this negative control needs independent ground truth")
	}
	realHome := u.HomeDir

	env := IsolateEnv(t)

	if env.Home == realHome {
		t.Fatalf("IsolateEnv's Home %q collided with the real host home", env.Home)
	}

	if got, herr := os.UserHomeDir(); herr != nil || got != env.Home {
		t.Fatalf("os.UserHomeDir() = %q, %v; want %q (the isolated Home, not the real host home)", got, herr, env.Home)
	}

	// The global config file path is where every un-isolated caller would
	// look; it must be rooted under the isolated XDG_CONFIG_HOME and must
	// never mention the real host home.
	cfgPath, cerr := storage.VaultConfigFilePath()
	if cerr != nil {
		t.Fatalf("VaultConfigFilePath: %v", cerr)
	}
	if !strings.HasPrefix(cfgPath, env.XDGConfigHome) {
		t.Fatalf("VaultConfigFilePath = %q, want a path under the isolated XDG_CONFIG_HOME %q", cfgPath, env.XDGConfigHome)
	}
	// The fixture itself may legitimately sit under the real home (TMPDIR under
	// /home is the project's rule), so what counts as a leak is the real home
	// appearing OUTSIDE the isolated fixture's own paths.
	if leaksRealHomePath(cfgPath, realHome, env.Home) {
		t.Fatalf("VaultConfigFilePath leaked the real host home: %q", cfgPath)
	}

	// No global config was written, so resolving from a fresh cwd under the
	// isolated Home must fail (or, if it ever resolves, resolve strictly
	// inside the isolated tree) — never fall through to anything under the
	// real host home.
	cwd := filepath.Join(env.Home, "work")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	path, source, rerr := storage.ResolveVaultPath(cwd)
	switch {
	case rerr != nil:
		if leaksRealHome(rerr.Error(), realHome, env.Home) {
			t.Fatalf("ResolveVaultPath error leaked the real host home: %v", rerr)
		}
	default:
		if !strings.HasPrefix(path, env.Home) {
			t.Fatalf("ResolveVaultPath resolved %q (source %q) outside the isolated fixture", path, source)
		}
	}
}

// TestEnvironSetsDetachedLaunchOptOutLast pins the harness invariant behind
// the integration TempDir-leak fix: every subprocess built from Env.Environ
// carries the detached-launch opt-out, and it is the LAST entry for its key, so
// neither the ambient environment nor a caller's extras can re-enable detached
// launches (os/exec resolves duplicate keys last-wins).
func TestEnvironSetsDetachedLaunchOptOutLast(t *testing.T) {
	t.Setenv(detachlaunch.DisableEnv, "0") // ambient value must not leak through
	e := IsolateEnv(t)

	last := func(env []string) string {
		got := ""
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, detachlaunch.DisableEnv+"="); ok {
				got = v
			}
		}
		return got
	}
	if got := last(e.Environ()); got != "1" {
		t.Fatalf("Environ() opt-out = %q, want 1", got)
	}
	if got := last(e.Environ(detachlaunch.DisableEnv + "=0")); got != "1" {
		t.Fatalf("Environ(extra override) opt-out = %q, want 1: extras must not override it", got)
	}
}

func TestLeaksRealHomeIgnoresOnlyTheFixture(t *testing.T) {
	const real, fixture = "/home/u", "/home/u/.cache/x/Test/001"
	if leaksRealHome(fixture+"/.config/vp/config.toml", real, fixture) {
		t.Error("a path inside the fixture is not a leak, even though the fixture sits under the real home")
	}
	if !leaksRealHome("/home/u/.config/vp/config.toml", real, fixture) {
		t.Error("the real home's own config is a leak")
	}
	if !leaksRealHome(fixture+"/a and /home/u/.config", real, fixture) {
		t.Error("a real-home path beside a fixture path is still a leak")
	}
	// Non-ASCII sibling: the byte after the fixture is not an ASCII name byte.
	if !leaksRealHome("/home/u/.cache/x/Test/001\u00e9vil/config.toml", real, fixture) {
		t.Error("a non-ASCII sibling was treated as the fixture")
	}
	// Traversal out of the fixture that cleans to the real home.
	if !leaksRealHome(fixture+"/../../../../.config/vp/config.toml", real, fixture) {
		t.Error("a traversal out of the fixture into the real home was treated as the fixture")
	}
	if leaksRealHome("/var/lib/vp/config.toml", real, fixture) {
		t.Error("a path outside the real home is not a leak")
	}
	if leaksRealHome(fixture, real, fixture) {
		t.Error("the fixture path itself is not a leak")
	}
	if !leaksRealHome(`resolve "/home/u/.config/vp/config.toml": no such file.`, real, fixture) {
		t.Error("a real-home path inside an error sentence is a leak")
	}
	// The bare-path form is one path: a space in it must not split it.
	const spaced = "/home/u/.cache/with space/tmp/Test/001"
	if leaksRealHomePath(spaced+"/.config/vp/config.toml", real, spaced) {
		t.Error("a fixture path containing a space was split and reported as a leak")
	}
	if !leaksRealHomePath("/home/u/my docs/.config/vp/config.toml", real, spaced) {
		t.Error("a real-home path containing a space was not reported as a leak")
	}
	// The free-text form: a spaced fixture path inside an error sentence is one path.
	if leaksRealHome("read config "+spaced+"/.config/x.toml: open "+spaced+"/.config/x.toml: no such file", real, spaced) {
		t.Error("a spaced fixture path in an error sentence was split and reported as a leak")
	}
	if !leaksRealHome("read config "+spaced+"/.config/x.toml: open /home/u/y.toml: no such file", real, spaced) {
		t.Error("a real-home path beside a spaced fixture path was missed")
	}
	// A sibling whose name merely starts with the fixture's is NOT the fixture.
	if !leaksRealHome("/home/u/.cache/x/Test/001-evil/config.toml", real, fixture) {
		t.Error("a sibling-prefix path (001-evil) was erased as if it were the fixture")
	}
}
