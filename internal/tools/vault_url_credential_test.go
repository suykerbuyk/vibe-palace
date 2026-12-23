// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/apperr"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

const credentialFrom = "https://h.invalid/r.git?token=FAKEQ"

// wantToolRefusal names the flag: git's withheld-output notice also says "may
// carry a credential".
func wantToolRefusal(t *testing.T, what, flag string, out any, err error) {
	t.Helper()
	body, _ := json.Marshal(out)
	if err == nil || !apperr.IsCaller(err) || !strings.Contains(err.Error(), flag+" may carry a credential") {
		t.Errorf("%s: want a caller's credential refusal, got out=%s err=%v", what, body, err)
		return
	}
	if strings.Contains(err.Error()+string(body), "FAKE") {
		t.Errorf("%s leaks: %s %v", what, body, err)
	}
}

// Every vp_vault_copy path refuses, "as" over an already published copy
// included: that path renames and publishes without copying.
func TestVaultCopyToolRefusesCredentialFrom(t *testing.T) {
	dest, srcURL := caFix(t)
	if _, err := storage.ApplyCopy(caReq(dest, srcURL, "p")); err != nil {
		t.Fatalf("seed copy: %v", err)
	}
	head := vcGit(t, dest, "rev-parse", "HEAD")
	tool := VaultCopyTool(storage.NewVault(dest))
	for _, extra := range []string{"", `,"as":"newp"`} {
		for _, action := range []string{"plan", "apply"} {
			params := fmt.Sprintf(`{"action":%q,"slugs":["p"],"from":%q%s}`, action, credentialFrom, extra)
			out, err := tool.Handler(context.Background(), json.RawMessage(params))
			wantToolRefusal(t, action+extra, "--from", out, err)
		}
	}
	if got := vcGit(t, dest, "rev-parse", "HEAD"); got != head {
		t.Errorf("a refused call committed: %s", got)
	}
	_, err := CopyProjectAs(context.Background(), storage.NewVault(dest), caReq(dest, credentialFrom, "p"), "newp")
	if !errors.Is(err, storage.ErrCopyRefused) {
		t.Errorf("copy --as: %v", err)
	}
}

func TestVaultProjectDeleteToolRefusesCredential(t *testing.T) {
	v, _ := vcRepo(t, map[string]string{"Projects/p/resume.md": "p\n"})
	tool := VaultProjectDeleteTool(storage.NewVault(v))
	for _, action := range []string{"plan", "apply"} {
		params := fmt.Sprintf(`{"action":%q,"slugs":["p"],"moved_to":%q}`, action, credentialFrom)
		out, err := tool.Handler(context.Background(), json.RawMessage(params))
		wantToolRefusal(t, action, "--moved-to", out, err)
	}
}
