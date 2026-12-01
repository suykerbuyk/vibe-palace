// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// R4b: `vp vault where <slug>` reports the placement routing makes, because it IS the same
// decision (storage.PlaceProject). The tests drive it on the same two-vault host the
// routing tests use, and compare it with the CLI's own routing.

func runWhere(t *testing.T, cwd, slug string, asJSON bool) (code int, out, errOut string) {
	t.Helper()
	t.Chdir(cwd)
	var o, e bytes.Buffer
	code = runVaultWhere(slug, asJSON, &o, &e)
	return code, o.String(), e.String()
}

func TestVaultWhere_ReportsTheSamePlacementRoutingMakes(t *testing.T) {
	h := newXvHost(t, true) // "personal" live in A and B
	h.writeRegistryConfig(t, "")
	beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)
	for _, tc := range []struct {
		slug, cwd string
		wantExit  int
		wantRoot  string
		wantWord  string
	}{
		{"qproj", h.cwdA, cli.ExitOK, h.vaultB, "held"},    // one holder, no binding
		{"brand-new", h.cwdA, cli.ExitOK, h.vaultA, "new"}, // nobody holds it: the default
		{"personal", h.cwdA, cli.ExitUser, "", "refused"},  // in two vaults
	} {
		t.Run(tc.slug, func(t *testing.T) {
			code, out, errOut := runWhere(t, tc.cwd, tc.slug, true) // the JSON report
			var rep storage.Placement
			if err := json.Unmarshal([]byte(out), &rep); err != nil {
				t.Fatalf("not JSON: %v\n%s", err, out)
			}
			if code != tc.wantExit || rep.Version != storage.WhereVersion || string(rep.Verdict) != tc.wantWord {
				t.Fatalf("exit %d, report %+v", code, rep)
			}
			_, human, _ := runWhere(t, tc.cwd, tc.slug, false) // the human report names the same vaults
			out = human
			// The CLI's own routing agrees.
			v, err := openVaultForProjectAt(tc.cwd, tc.slug, true)
			if tc.wantRoot == "" {
				if v != nil || err == nil || errOut == "" || !strings.Contains(errOut, "vp config bind") {
					t.Fatalf("refusal: routing = (%v, %v); where stderr %q must name the remedy", v, err, errOut)
				}
				for _, p := range []string{h.vaultA, h.vaultB} {
					if !strings.Contains(out, p) {
						t.Errorf("a refusal lists the holders: %q lacks %s", out, p)
					}
				}
			} else {
				if err != nil || v.Root != tc.wantRoot || rep.Root != tc.wantRoot || !strings.Contains(out, tc.wantRoot) {
					t.Fatalf("routing = (%v, %v), where root = %q, want %s\n%s", v, err, rep.Root, tc.wantRoot, out)
				}
			}
		})
	}
	// A stored binding is authoritative and shown.
	h.writeRegistryConfig(t, "personal = \""+h.vaultB+"\"\n")
	code, out, _ := runWhere(t, h.cwdA, "personal", false)
	if code != cli.ExitOK || !strings.Contains(out, "bound") || !strings.Contains(out, h.vaultB) {
		t.Fatalf("a bound project: exit %d\n%s", code, out)
	}
	if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
		t.Fatal("vp vault where changed a vault")
	}
}

func TestVaultWhere_JSONReportIsVersionedAndCarriesTheDecision(t *testing.T) {
	h := newXvHost(t, true)
	h.writeRegistryConfig(t, "")
	code, out, _ := runWhere(t, h.cwdA, "personal", true)
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if code != cli.ExitUser || m["version"] != float64(1) || m["verdict"] != "refused" || m["refusal"] != "ambiguous-slug" || m["slug"] != "personal" {
		t.Fatalf("exit %d report: %s", code, out)
	}
	if vs, _ := m["vaults"].([]any); len(vs) != 2 {
		t.Fatalf("every vault is listed: %s", out)
	}
}

func TestVaultWhere_BadSlugAndNoArgs(t *testing.T) {
	h := newXvHost(t, false)
	h.writeRegistryConfig(t, "")
	t.Chdir(h.cwdA)
	var o, e bytes.Buffer
	if code := runVaultWhere("../Bad Slug", false, &o, &e); code != cli.ExitUser || e.Len() == 0 {
		t.Fatalf("a bad slug is a user error: %d %q", code, e.String())
	}
	if code := cmdVaultWhere().Run(nil); code != cli.ExitUser {
		t.Fatalf("no slug: %d", code)
	}
}

// `where` must not implement placement: it reports storage.PlaceProject, the function
// RouteSlug wraps. Guard the wiring lexically so a private copy cannot appear.
func TestVaultWhere_ReusesPlaceProject(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "cmd_vault_where.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "PlaceProject" {
			calls++
		}
		return true
	})
	if calls != 1 {
		t.Fatalf("cmd_vault_where.go must call storage.PlaceProject exactly once, found %d", calls)
	}
}

// B1 (permanent): a checkout whose local.toml vault_path (A) disagrees with the host binding
// of its project (B) has a REFUSED vault resolution. Routing refuses it, and so must
// `vp vault where`: it may not answer from the host default instead.
func TestVaultWhere_RefusesWhenTheCheckoutsOwnResolutionIsRefused(t *testing.T) {
	h := newXvHost(t, false)
	h.writeRegistryConfig(t, "qproj = \""+h.vaultB+"\"\n")
	cwd := h.tier1Cwd(t, h.vaultA) // marker tier1proj, local.toml -> A
	snapWrite(t, cwd+"/.vibe-palace.toml", "[project]\nname = \"qproj\"\n")
	beforeA, beforeB := treeSig(t, h.vaultA), treeSig(t, h.vaultB)

	if _, err := storage.ResolveVaultBinding(cwd); !errors.Is(err, storage.ErrVaultBindingRejected) {
		t.Fatalf("fixture: the resolution must be refused, got %v", err)
	}
	if v, err := openVaultForProjectAt(cwd, "brand-new", true); v != nil || !errors.Is(err, storage.ErrVaultBindingRejected) {
		t.Fatalf("routing must refuse: (%v, %v)", v, err)
	}
	for _, asJSON := range []bool{false, true} {
		code, out, errOut := runWhere(t, cwd, "brand-new", asJSON)
		if code != cli.ExitUser || !strings.Contains(errOut, "vault binding rejected") || !strings.Contains(errOut, "sets vault_path") {
			t.Fatalf("json=%v: want a refusal with the resolver's text, got exit %d stderr %q", asJSON, code, errOut)
		}
		if strings.Contains(out, "verdict") {
			t.Fatalf("json=%v: a refused resolution must not print a placement:\n%s", asJSON, out)
		}
	}
	if treeSig(t, h.vaultA) != beforeA || treeSig(t, h.vaultB) != beforeB {
		t.Fatal("a refusal changed a vault")
	}
}
