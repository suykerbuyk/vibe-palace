// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// branch.<b>.remote may hold a URL; neither tool may return it raw.
func TestFreshnessToolsRedactAURLUpstream(t *testing.T) {
	t.Setenv("no_proxy", "127.0.0.1")
	t.Setenv("NO_PROXY", "127.0.0.1")
	for url, want := range map[string]string{
		"https://u:FAKEPW@127.0.0.1:1/r.git?token=FAKEQ": "https://***@127.0.0.1:1/r.git",
		"u:FA/KE@h.invalid:r":                            "***",
	} {
		sandboxHostEnv(t)
		repo := initVaultRepo(t)
		gitT(t, repo, "config", "branch.main.remote", url)
		check := func(tool string, res any, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", tool, err)
			}
			b, _ := json.Marshal(res)
			if s := string(b); strings.Contains(s, "FAKE") || strings.Contains(s, "FA/KE") ||
				!strings.Contains(s, `"upstream_remote":"`+want+`"`) {
				t.Errorf("%s: %s", tool, s)
			}
		}
		params, _ := json.Marshal(map[string]any{"project_path": repo})
		res, err := RepoFreshnessTool().Handler(context.Background(), params)
		check("vp_repo_freshness", res, err)

		vault, resolver := testSetup(t)
		params, _ = json.Marshal(map[string]any{"project": "test-proj", "project_repo_path": repo})
		boot, err := BootstrapContextTool(resolver, vault, nil).Handler(context.Background(), params)
		if err != nil {
			t.Fatal(err)
		}
		check("vp_bootstrap_context", boot.(BootstrapResult).ProjectRepoFreshness, nil)
	}
}
