// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ADR-012 Amendment 2026-11-28: an unbound slug is the tier-3 default, but only
// for a session whose startup vault came from a tier-2 binding.

// originHost is a two-vault host: f.global is the host default (tier 3), qvault
// is bound to the slug "qproj" in [project_vaults]; "personal" is unbound.
func originHost(t *testing.T) (f *bindFixture, qvault string) {
	t.Helper()
	f = newBindFixture(t)
	qvault = makeTestVault(t, filepath.Join(f.home, "quantum-vault"))
	f.writeConfig(t, "\n[project_vaults]\nqproj = \""+qvault+"\"\n")
	return f, qvault
}

// TestRouteSlug_StartupOriginDecidesUnbound: ONE snapshot table, ONE unbound
// slug, startup vault = the bound vault; only the recorded origin differs.
func TestRouteSlug_StartupOriginDecidesUnbound(t *testing.T) {
	f, qvault := originHost(t)
	for _, tc := range []struct {
		name string
		opts []SnapshotOption
		want string
	}{
		{"binding origin routes to the host default", []SnapshotOption{WithStartupSource("binding:/cfg/config.toml#qproj")}, f.global},
		{"global origin stays on the startup vault", []SnapshotOption{WithStartupSource("global:/cfg/config.toml")}, qvault},
		{"tier-1 origin stays on the startup vault", []SnapshotOption{WithStartupSource("cwd-local:/x/.vibe-palace/local.toml")}, qvault},
		{"unknown origin stays on the startup vault", nil, qvault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := BuildProjectVaultSnapshot(context.Background(), tc.opts...)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			got, err := RouteSlug("personal", qvault, snap)
			if err != nil {
				t.Fatalf("RouteSlug: %v", err)
			}
			if got != tc.want {
				t.Fatalf("unbound slug routed to %q, want %q", got, tc.want)
			}
			// A bound slug is authoritative whatever the origin.
			if b, err := RouteSlug("qproj", qvault, snap); err != nil || b != qvault {
				t.Fatalf("bound slug = (%q, %v), want (%q, nil)", b, err, qvault)
			}
		})
	}
}

// A binding-started session whose startup vault IS the default has nothing to
// reroute; an empty binding table never reroutes.
func TestRouteSlug_NoRerouteWhenNothingDiffers(t *testing.T) {
	f, _ := originHost(t)
	binding := WithStartupSource("binding:/cfg/config.toml#qproj")

	snap, err := BuildProjectVaultSnapshot(context.Background(), binding)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := RouteSlug("personal", f.global, snap); err != nil || got != f.global {
		t.Fatalf("startup == default: got (%q, %v), want (%q, nil)", got, err, f.global)
	}

	f.writeConfig(t, "") // no [project_vaults]: a built, empty snapshot
	other := makeTestVault(t, filepath.Join(f.home, "other"))
	snap, err = BuildProjectVaultSnapshot(context.Background(), binding)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := RouteSlug("personal", other, snap); err != nil || got != other {
		t.Fatalf("empty table: got (%q, %v), want the startup root (%q, nil)", got, err, other)
	}
}

// RouteForRequest uses the same rule: the request path and the CLI cannot
// disagree.
func TestRouteForRequest_UnboundFollowsOrigin(t *testing.T) {
	f, qvault := originHost(t)
	snap, err := BuildProjectVaultSnapshot(context.Background(), WithStartupSource("binding:/c#qproj"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := RouteForRequest([]byte(`{"project":"personal"}`), qvault, snap)
	if err != nil || got != f.global {
		t.Fatalf("RouteForRequest = (%q, %v), want (%q, nil)", got, err, f.global)
	}
	// A bound and an unbound project from a binding-started session sit in two
	// vaults: a move across them refuses, it does not guess.
	_, err = RouteForRequest([]byte(`{"project":"qproj","to_project":"personal"}`), qvault, snap)
	var re *CrossVaultRouteError
	if !errors.As(err, &re) || re.Kind != RouteTwoRoots {
		t.Fatalf("bound+unbound move = %v, want RouteTwoRoots", err)
	}
}

// An unresolvable default on a host that binds something is an UNBUILT snapshot
// that keeps its cause, and the refusal names the slug and that cause.
func TestRouteSlug_UnbuiltSnapshotNamesSlugAndCause(t *testing.T) {
	f := newBindFixture(t)
	real := makeTestVault(t, filepath.Join(f.home, "real"))
	// Bindings but no vault_path: readProjectVaults succeeds, the default does not.
	if err := os.WriteFile(f.cfg, []byte("[project_vaults]\nqa = \""+real+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := BuildProjectVaultSnapshot(context.Background(), WithStartupSource("binding:/c#qa"))
	if err == nil || snap.built {
		t.Fatalf("want an unbuilt snapshot and an error, got built=%v err=%v", snap.built, err)
	}
	_, rerr := RouteSlug("personal", real, snap)
	var re *CrossVaultRouteError
	if !errors.As(rerr, &re) || re.Kind != RouteBrokenOrUnbuilt {
		t.Fatalf("RouteSlug on an unbuilt snapshot = %v, want RouteBrokenOrUnbuilt", rerr)
	}
	msg := rerr.Error()
	for _, want := range []string{`"personal"`, "resolve global vault", "fail-closed"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "mutating") {
		t.Errorf("refusal %q still says mutating; it now covers reads", msg)
	}
	// A no-slug request never consults the snapshot (FLAG2): repair stays possible.
	if root, err := RouteForRequest([]byte(`{}`), real, snap); err != nil || root != real {
		t.Fatalf("no-slug request = (%q, %v), want (%q, nil)", root, err, real)
	}
}
