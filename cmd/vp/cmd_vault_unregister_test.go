// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// runUnregisterCaptured runs the real `vp vault unregister` command, whose Run
// writes to the process's stdout and stderr, and returns the exit code and both.
func runUnregisterCaptured(t *testing.T, args []string) (code int, stdout, stderr string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	ro, wo, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	re, we, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = wo, we
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()
	code = cmdVaultUnregister().Run(args)
	wo.Close()
	we.Close()
	o, _ := io.ReadAll(ro)
	e, _ := io.ReadAll(re)
	return code, string(o), string(e)
}

// MUTATION CONTRACT: read only one --checkout (Get instead of GetAll) in
// cmdVaultUnregister and the selecting SECOND checkout is never seen: this goes RED.
func TestVaultUnregisterReadsEveryCheckoutAndRefusesWritingNothing(t *testing.T) {
	// The selecting checkout is listed second (the ruled case) and first: a flag
	// reader that kept only the LAST value would see the selecting one in the first
	// ordering, so the second ordering is what proves every value is read.
	for _, c := range []struct {
		dry           bool
		selectingLast bool
	}{{true, true}, {false, true}, {true, false}, {false, false}} {
		dry := c.dry
		name := "real run"
		if dry {
			name = "dry run"
		}
		if !c.selectingLast {
			name += ", selecting first"
		}
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("APPDATA", filepath.Join(home, ".config"))
			global, quantum := filepath.Join(home, "global-vault"), filepath.Join(home, "quantum-vault")
			for _, d := range []string{global, quantum} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := storage.VaultConfigFilePath()
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, cfg, "vault_path = \""+global+"\"\n\n"+
				"[vaults.personal]\npath = \""+global+"\"\ndefault = true\n\n"+
				"[vaults.quantum]\npath = \""+quantum+"\"\n")
			for name, local := range map[string]string{"clear": "vault = \"other\"\n", "selecting": "vault_path = \"" + quantum + "\"\nvault = \"quantum\"\n"} {
				co := filepath.Join(home, "code", name)
				writeTestFile(t, filepath.Join(co, ".vibe-palace.toml"), "[project]\nname = \"qa\"\n")
				writeTestFile(t, filepath.Join(co, ".vibe-palace", "local.toml"), local)
			}
			clear, selecting := filepath.Join(home, "code", "clear"), filepath.Join(home, "code", "selecting")
			before, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			first, second := clear, selecting
			if !c.selectingLast {
				first, second = selecting, clear
			}
			args := []string{"quantum", "--checkout", first, "--checkout", second, "--checkouts-complete", "--json"}
			if dry {
				args = append(args, "--dry-run")
			}
			code, stdout, stderr := runUnregisterCaptured(t, args)
			if code != cli.ExitUser {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, cli.ExitUser, stdout, stderr)
			}
			if !strings.Contains(stderr, "scope:") {
				t.Errorf("no scope line: %s", stderr)
			}
			if !strings.Contains(stderr, filepath.Join(selecting, ".vibe-palace", "local.toml")) {
				t.Errorf("the second checkout's local.toml is not named: %s", stderr)
			}
			if after, _ := os.ReadFile(cfg); string(after) != string(before) {
				t.Errorf("the host config changed")
			}
			if _, err := os.Stat(cfg + ".bak"); err == nil {
				t.Errorf("a .bak was written")
			}
		})
	}
}
