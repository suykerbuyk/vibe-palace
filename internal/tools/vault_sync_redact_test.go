// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// vp_vault_sync's result text, success or failure, names no URL credential.
func TestVaultSyncToolPrintsNoURLCredential(t *testing.T) {
	t.Setenv("no_proxy", "127.0.0.1")
	t.Setenv("NO_PROXY", "127.0.0.1")
	for _, action := range []string{"push", "pull", "sync"} {
		t.Run(action, func(t *testing.T) {
			sandboxHostEnv(t)
			root := initVaultRepo(t)
			bare := filepath.Join(t.TempDir(), "bare?token=FAKEQUERY.git")
			gitT(t, root, "init", "-q", "--bare", "-b", "main", bare)
			gitT(t, root, "remote", "add", "origin", "file://"+bare)
			if action == "pull" {
				gitT(t, root, "push", "-q", "origin", "main")
				// A commit the vault lacks, so the pull's fetch names the URL.
				other := t.TempDir()
				gitT(t, other, "clone", "-q", "-b", "main", "file://"+bare, ".")
				gitT(t, other, "config", "user.email", "other@example.com")
				gitT(t, other, "config", "user.name", "Other")
				gitT(t, other, "commit", "-q", "--allow-empty", "-m", "elsewhere")
				gitT(t, other, "push", "-q", "origin", "main")
			}
			params, _ := json.Marshal(vaultSyncParams{Action: action})
			call := func() string {
				res, err := VaultSyncTool(storage.NewVault(root)).Handler(context.Background(), params)
				b, _ := json.Marshal(res)
				return string(b) + fmt.Sprint(err)
			}
			if got := call(); strings.Contains(got, "FAKE") || !strings.Contains(got, `"status":"ok"`) {
				t.Errorf("successful %s: %s", action, got)
			} else if action != "pull" && !strings.Contains(got, "git output withheld") {
				t.Errorf("%s did not say it withheld git's text: %s", action, got)
			}
			gitT(t, root, "remote", "set-url", "origin", "https://127.0.0.1:1/r.git?token=FAKEQUERY")
			// A failing push returns only the verdict; a failing pull or sync
			// carries git's message too.
			want := "origin"
			if action != "push" {
				want = "https://127.0.0.1:1/r.git"
			}
			if got := call(); strings.Contains(got, "FAKE") || !strings.Contains(got, want) {
				t.Errorf("failing %s: %s", action, got)
			}
		})
	}
}
