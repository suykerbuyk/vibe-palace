// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// Hermetic fixtures for the host vault registry (R2). Every test builds its own
// HOME and config dir under t.TempDir and its own git vaults; nothing reads or
// writes the developer's host.

type regHost struct {
	t      *testing.T
	home   string
	cfg    string
	vaults string
}

func newRegHost(t *testing.T) *regHost {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	cfg, err := VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	return &regHost{t: t, home: home, cfg: cfg, vaults: filepath.Join(home, "vaults")}
}

func (h *regHost) writeConfig(body string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.cfg), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.cfg, []byte(body), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// vault makes a git vault under the host with the given projects. name "" and
// id false give a vault with a bare manifest ("id unknown").
func (h *regHost) vault(dirName, name string, withID bool, projects ...string) string {
	h.t.Helper()
	root := filepath.Join(h.vaults, dirName)
	if err := os.MkdirAll(filepath.Join(root, ".vibe-palace"), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".vibe-palace", "vault.toml"), []byte("format = 2\n"), 0o644); err != nil {
		h.t.Fatal(err)
	}
	if withID {
		if _, err := surface.EnsureVaultIdentity(root, name); err != nil {
			h.t.Fatal(err)
		}
	}
	testutil.InitProject(h.t, root, projects...)
	gitRun(h.t, root, "init", "-q", "-b", "main")
	h.commit(root, "seed")
	return root
}

func (h *regHost) commit(root, msg string) string {
	h.t.Helper()
	gitRun(h.t, root, "add", "-A")
	gitRun(h.t, root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "--allow-empty", "-q", "-m", msg)
	return gitRun(h.t, root, "rev-parse", "HEAD")
}

func (h *regHost) clone(src, dstName string) string {
	h.t.Helper()
	dst := filepath.Join(h.vaults, dstName)
	gitRun(h.t, h.vaults, "clone", "-q", src, dst)
	return dst
}

func derive(t *testing.T) HostRegistry {
	t.Helper()
	reg, err := DeriveHostRegistry()
	if err != nil {
		t.Fatalf("DeriveHostRegistry: %v", err)
	}
	return reg
}

func (r HostRegistry) byPath(t *testing.T, path string) RegistryVault {
	t.Helper()
	for _, v := range r.Vaults {
		if sameVaultRoot(v.Path, path) {
			return v
		}
	}
	t.Fatalf("no registry entry for %s in %+v", path, r.Vaults)
	return RegistryVault{}
}

func (r HostRegistry) finding(code string) []RegistryFinding {
	var out []RegistryFinding
	for _, f := range r.Findings {
		if f.Code == code {
			out = append(out, f)
		}
	}
	return out
}

func TestRegistry_TwoVaultHost(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "alpha", "beta")
	b := h.vault("b", "quantum", true, "gamma")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\ngamma = \"" + b + "\"\n")

	reg := derive(t)
	if len(reg.Vaults) != 2 {
		t.Fatalf("want 2 vaults, got %d: %+v", len(reg.Vaults), reg.Vaults)
	}
	va, vb := reg.byPath(t, a), reg.byPath(t, b)
	if !va.Default || vb.Default {
		t.Errorf("default flags: a=%v b=%v", va.Default, vb.Default)
	}
	if va.Label != "personal" || vb.Label != "quantum" {
		t.Errorf("labels = %q, %q", va.Label, vb.Label)
	}
	if va.Role != RolePrimary || vb.Role != RolePrimary {
		t.Errorf("roles = %v, %v", va.Role, vb.Role)
	}
	if va.Projects == nil || *va.Projects != 2 || vb.Projects == nil || *vb.Projects != 1 {
		t.Errorf("project counts wrong: %v %v", va.Projects, vb.Projects)
	}
	if len(vb.BoundProjects) != 1 || vb.BoundProjects[0] != "gamma" {
		t.Errorf("bound = %v", vb.BoundProjects)
	}
	if va.ID == "" || va.ID == vb.ID {
		t.Errorf("ids should be distinct and set: %q %q", va.ID, vb.ID)
	}
	if reg.Vaults[0].Path != a {
		t.Errorf("the default must be listed first, got %s", reg.Vaults[0].Path)
	}
	if va.Head == "" || va.Branch != "main" {
		t.Errorf("head/branch not read: %q %q", va.Head, va.Branch)
	}
	if len(reg.Findings) != 0 {
		t.Errorf("a healthy two-vault host has no findings, got %+v", reg.Findings)
	}
}

// The amended done-definition, first bullet: a same-id group that contains the
// default shows the default as primary and the others as mirrors.
func TestRegistry_SameIDWithDefaultIsPrimaryAndMirror(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "alpha")
	a2 := h.clone(a, "a2")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nalpha = \"" + a2 + "\"\n")

	// Bound to a mirror: reported.
	reg := derive(t)
	if len(reg.Vaults) != 2 {
		t.Fatalf("two clones of one vault are two entries under one id, got %d", len(reg.Vaults))
	}
	va, vm := reg.byPath(t, a), reg.byPath(t, a2)
	if va.Role != RolePrimary || vm.Role != RoleMirror || vm.MirrorOf != a {
		t.Fatalf("roles: default=%v mirror=%v of %q", va.Role, vm.Role, vm.MirrorOf)
	}
	if va.ID != vm.ID || va.ID == "" {
		t.Fatalf("one id expected, got %q and %q", va.ID, vm.ID)
	}
	if vm.Divergence == nil || vm.Divergence.Relation != DivergenceSame {
		t.Fatalf("equal heads: %+v", vm.Divergence)
	}
	if len(reg.finding(FindingMirrorDivergence)) != 0 {
		t.Errorf("equal heads must not be a divergence finding")
	}
	if f := reg.finding(FindingMirrorBinding); len(f) != 1 || !strings.Contains(f[0].Message, "alpha") {
		t.Errorf("a binding that targets a mirror must be a finding: %+v", reg.Findings)
	}
	if reg.Vaults[1].Path != a2 {
		t.Errorf("a mirror is listed directly after its primary: %+v", reg.Vaults)
	}

	// The mirror gets ahead; both clones hold both commits, so the relation is known.
	h.commit(a2, "mirror ahead")
	reg = derive(t)
	vm = reg.byPath(t, a2)
	if vm.Divergence == nil || vm.Divergence.Relation != DivergenceMirrorAhead {
		t.Fatalf("mirror ahead: %+v", vm.Divergence)
	}
	if f := reg.finding(FindingMirrorDivergence); len(f) != 1 || len(f[0].Paths) != 2 {
		t.Errorf("a mirror at another head sharing a slug is a divergence finding: %+v", f)
	}

	// The primary moves on instead: the mirror is behind it.
	gitRun(t, a2, "reset", "-q", "--hard", "HEAD~1")
	h.commit(a, "primary ahead")
	vm = derive(t).byPath(t, a2)
	if vm.Divergence == nil || vm.Divergence.Relation != DivergenceMirrorBehind {
		t.Fatalf("mirror behind: %+v", vm.Divergence)
	}

	// Both moved: diverged, answerable only where both commits exist, so a
	// fetch made by the fixture (not by vp) lets the answer be known.
	h.commit(a2, "mirror own")
	gitRun(t, a2, "fetch", "-q", "origin")
	vm = derive(t).byPath(t, a2)
	if vm.Divergence == nil || vm.Divergence.Relation != DivergenceDiverged {
		t.Fatalf("diverged: %+v", vm.Divergence)
	}
}

// Divergence is a finding only when a slug is present in both clones.
func TestRegistry_DivergenceWithNoSharedSlugIsNotAFinding(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	a2 := h.clone(a, "a2")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nzed = \"" + a2 + "\"\n")
	h.commit(a2, "mirror ahead")
	reg := derive(t)
	if vm := reg.byPath(t, a2); vm.Divergence == nil || vm.Divergence.Relation == DivergenceSame {
		t.Fatalf("the difference is still shown on the entry: %+v", vm.Divergence)
	}
	if len(reg.finding(FindingMirrorDivergence)) != 0 {
		t.Errorf("no shared slug, so no divergence finding: %+v", reg.Findings)
	}
}

// The amended done-definition, second bullet: a same-id group WITHOUT the default
// is ambiguous: no primary, a finding naming both paths.
func TestRegistry_SameIDWithoutDefaultIsAmbiguous(t *testing.T) {
	h := newRegHost(t)
	d := h.vault("default", "personal", true, "p")
	q1 := h.vault("quantum-github", "quantum", true, "qa")
	q2 := h.clone(q1, "quantum-gitlab")
	h.writeConfig("vault_path = \"" + d + "\"\n\n[project_vaults]\nqa = \"" + q1 + "\"\nqb = \"" + q2 + "\"\n")

	reg := derive(t)
	for _, p := range []string{q1, q2} {
		if v := reg.byPath(t, p); v.Role != RoleAmbiguous || v.MirrorOf != "" {
			t.Errorf("%s: role %v mirror_of %q, want ambiguous and none", p, v.Role, v.MirrorOf)
		}
	}
	for _, v := range reg.Vaults {
		if v.Role == RoleMirror || (v.Role == RolePrimary && !v.Default) {
			t.Errorf("no primary may be chosen for the group: %+v", v)
		}
	}
	f := reg.finding(FindingDuplicateID)
	if len(f) != 1 || !strings.Contains(f[0].Message, q1) || !strings.Contains(f[0].Message, q2) {
		t.Fatalf("one finding naming both paths expected: %+v", f)
	}
	if len(reg.finding(FindingMirrorDivergence)) != 0 {
		t.Errorf("divergence is only judged against a primary")
	}
}

func TestRegistry_DifferentIDIsNotAMirror(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "one", true)
	b := h.vault("b", "two", true)
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nx = \"" + b + "\"\n")
	reg := derive(t)
	if reg.byPath(t, b).Role != RolePrimary || reg.byPath(t, a).Role != RolePrimary {
		t.Errorf("two ids are two primaries: %+v", reg.Vaults)
	}
}

func TestRegistry_IDUnknownEverythingStillWorks(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "", false, "alpha")
	b := h.vault("legacy-b", "", false, "beta")
	bad := h.vault("c", "", false)
	if err := os.WriteFile(filepath.Join(bad, ".vibe-palace", "vault.toml"), []byte("format = [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nbeta = \"" + b + "\"\nzed = \"" + bad + "\"\n")
	reg := derive(t)
	if len(reg.Vaults) != 3 {
		t.Fatalf("all three vaults listed: %+v", reg.Vaults)
	}
	for _, v := range reg.Vaults {
		if v.ID != "" || v.Role != RoleUnidentified || !v.Reachable {
			t.Errorf("%s: id %q role %v reachable %v", v.Path, v.ID, v.Role, v.Reachable)
		}
	}
	if got := reg.byPath(t, b).Label; got != "legacy-b" {
		t.Errorf("an unnamed vault is labelled by its directory: %q", got)
	}
	if got := reg.byPath(t, a).Label; got != "default" {
		t.Errorf("an unnamed default is labelled default: %q", got)
	}
	if n := len(reg.finding(FindingManifest)); n != 1 {
		t.Errorf("only the unreadable manifest is a finding, got %d: %+v", n, reg.Findings)
	}
}

func TestRegistry_UnreachableBindingIsListedNotRefused(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	gone := filepath.Join(h.vaults, "gone")
	empty := filepath.Join(h.vaults, "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nx = \"" + gone + "\"\ny = \"" + empty + "\"\nz = \"relative/vault\"\n")
	reg := derive(t)
	if len(reg.Vaults) != 3 {
		t.Fatalf("default + two unreachable: %+v", reg.Vaults)
	}
	for _, p := range []string{gone, empty} {
		v := reg.byPath(t, p)
		if v.Reachable || v.ReachableReason == "" || v.Projects != nil || v.Head != "" {
			t.Errorf("%s should be unreachable with a reason: %+v", p, v)
		}
	}
	if n := len(reg.finding(FindingUnreachable)); n != 2 {
		t.Errorf("want 2 unreachable findings, got %d", n)
	}
	if f := reg.finding(FindingBindingInvalid); len(f) != 1 || f[0].Subject != "z" {
		t.Errorf("a relative target is a finding, not a refusal or an entry: %+v", reg.Findings)
	}
}

func TestRegistry_ConfigShapes(t *testing.T) {
	t.Run("absent config is an empty registry", func(t *testing.T) {
		newRegHost(t)
		reg := derive(t)
		if len(reg.Vaults) != 0 {
			t.Errorf("want none, got %+v", reg.Vaults)
		}
		if len(reg.finding(FindingNoDefault)) != 1 {
			t.Errorf("no default is an info finding: %+v", reg.Findings)
		}
	})
	t.Run("vault_path only", func(t *testing.T) {
		h := newRegHost(t)
		a := h.vault("a", "solo", true)
		h.writeConfig("vault_path = \"" + a + "\"\n")
		reg := derive(t)
		if len(reg.Vaults) != 1 || !reg.Vaults[0].Default || reg.Vaults[0].Label != "solo" {
			t.Errorf("%+v", reg.Vaults)
		}
	})
	t.Run("bindings without a vault_path have no default", func(t *testing.T) {
		h := newRegHost(t)
		b := h.vault("b", "bound", true)
		h.writeConfig("[project_vaults]\nx = \"" + b + "\"\n")
		reg := derive(t)
		if len(reg.Vaults) != 1 || reg.Vaults[0].Default {
			t.Errorf("%+v", reg.Vaults)
		}
		if len(reg.finding(FindingNoDefault)) != 1 {
			t.Errorf("%+v", reg.Findings)
		}
	})
	t.Run("a config that does not parse is unreadable", func(t *testing.T) {
		h := newRegHost(t)
		h.writeConfig("vault_path = [\n")
		if _, err := DeriveHostRegistry(); !errors.Is(err, ErrHostConfigUnreadable) {
			t.Errorf("want ErrHostConfigUnreadable, got %v", err)
		}
	})
	t.Run("a malformed project_vaults table is rejected", func(t *testing.T) {
		h := newRegHost(t)
		h.writeConfig("[project_vaults]\nx = 3\n")
		if _, err := DeriveHostRegistry(); !errors.Is(err, ErrVaultBindingRejected) {
			t.Errorf("want ErrVaultBindingRejected, got %v", err)
		}
	})
}

func TestRegistry_SymlinkedDuplicatePathIsOneEntry(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "alpha")
	link := filepath.Join(h.home, "link-to-a")
	if err := os.Symlink(a, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nalpha = \"" + link + "\"\n")
	reg := derive(t)
	if len(reg.Vaults) != 1 || len(reg.Vaults[0].BoundProjects) != 1 {
		t.Fatalf("a symlink to the default is the same entry: %+v", reg.Vaults)
	}
}

func TestRegistry_Labels(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "shared", true)
	b := h.vault("b", "shared", true) // a different vault, same name
	b2 := h.clone(b, "b-clone")       // a mirror of b: same name, same id
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nx = \"" + b + "\"\ny = \"" + b2 + "\"\n")
	reg := derive(t)
	va, vb, vm := reg.byPath(t, a), reg.byPath(t, b), reg.byPath(t, b2)
	if va.Label != "shared" || vb.Label == va.Label || vm.Label == vb.Label || vm.Label == va.Label {
		t.Errorf("labels must be distinct: %q %q %q", va.Label, vb.Label, vm.Label)
	}
	if !va.LabelCollided || !vb.LabelCollided {
		t.Errorf("two different vaults sharing a name collide")
	}
	if f := reg.finding(FindingLabelCollision); len(f) != 1 {
		t.Errorf("one collision finding, got %+v", f)
	}
}

func TestRegistry_ProjectCountSkipsDepartedAndNonSlugs(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "live", "gone", "Not_A_Slug")
	if err := os.MkdirAll(filepath.Join(a, "Audits", "departures"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a, "Audits", "departures", "gone.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.writeConfig("vault_path = \"" + a + "\"\n")
	v := derive(t).byPath(t, a)
	if v.Projects == nil || *v.Projects != 1 {
		t.Errorf("only the live slug counts, got %v", v.Projects)
	}
}

func TestRegistry_BindingTargetWithoutProjectDirectory(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	b := h.vault("b", "other", true, "real")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nreal = \"" + b + "\"\nmissing = \"" + b + "\"\n")
	f := derive(t).finding(FindingBindingNoProject)
	if len(f) != 1 || f[0].Subject != "missing" {
		t.Fatalf("only the binding without a directory is flagged: %+v", f)
	}
	if !strings.Contains(f[0].Message, "not the project's content") {
		t.Errorf("the message must say it is a directory-presence check: %s", f[0].Message)
	}
}

func TestRegistry_GitDisabledRunsNoGit(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	h.writeConfig("vault_path = \"" + a + "\"\ngit_enabled = false\n")
	trace := traceGit(t)
	v := derive(t).byPath(t, a)
	if v.Head != "" || v.GitNote == "" || len(v.Remotes) != 0 {
		t.Errorf("git disabled: %+v", v)
	}
	if subs := gitSubcommands(t, trace); len(subs) != 0 {
		t.Errorf("git must not run when it is disabled, ran %v", subs)
	}
}

func TestRegistry_UnreachableVaultsRunNoGit(t *testing.T) {
	h := newRegHost(t)
	h.writeConfig("vault_path = \"" + filepath.Join(h.vaults, "nope") + "\"\n")
	trace := traceGit(t)
	if reg := derive(t); len(reg.Vaults) != 1 || reg.Vaults[0].Reachable {
		t.Fatalf("%+v", reg.Vaults)
	}
	if subs := gitSubcommands(t, trace); len(subs) != 0 {
		t.Errorf("no git for an unreachable vault, ran %v", subs)
	}
}

// Remotes: URLs are redacted in the struct and in the JSON; counts are cached.
func TestRegistry_RemotesAreRedactedAndCountsCached(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true)
	gitRun(t, a, "remote", "add", "origin", "https://user:s3cr3t@example.invalid/team/vault.git?token=tok3n#frag")
	h.writeConfig("vault_path = \"" + a + "\"\n")
	reg := derive(t)
	v := reg.byPath(t, a)
	if len(v.Remotes) != 1 || v.Remotes[0].Name != "origin" {
		t.Fatalf("remotes: %+v", v.Remotes)
	}
	if v.Remotes[0].Ahead != nil || v.Remotes[0].Behind != nil || !v.Remotes[0].CountsCached {
		t.Errorf("no tracking ref: counts unknown and marked cached: %+v", v.Remotes[0])
	}
	raw, _ := json.Marshal(reg)
	for _, leak := range []string{"s3cr3t", "tok3n", "frag", "user:"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("JSON leaks %q: %s", leak, raw)
		}
	}

	// The scp-style form with a password is redacted too, in the struct and the JSON.
	gitRun(t, a, "remote", "set-url", "origin", "deploy:s3cr3t@example.invalid:team/vault.git")
	reg = derive(t)
	if got := reg.byPath(t, a).Remotes[0].URL; got != "***@example.invalid:team/vault.git" {
		t.Errorf("scp-style user:password@ must be redacted, got %q", got)
	}
	raw, _ = json.Marshal(reg)
	if strings.Contains(string(raw), "s3cr3t") || strings.Contains(string(raw), "deploy") {
		t.Errorf("JSON leaks the scp-style credential: %s", raw)
	}

	// A real tracking ref: a clone is level with its origin, then one commit ahead.
	a2 := h.clone(a, "a2")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nx = \"" + a2 + "\"\n")
	h.commit(a2, "local only")
	r := derive(t).byPath(t, a2).Remotes
	if len(r) != 1 || r[0].Ahead == nil || r[0].Behind == nil || *r[0].Ahead != 1 || *r[0].Behind != 0 {
		t.Errorf("want ahead 1 behind 0 from the cached ref, got %+v", r)
	}
}

func TestRedactRemoteURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"git@github.com:team/vault.git", "git@github.com:team/vault.git"},
		{"user@host:team/vault.git", "***@host:team/vault.git"},
		{"tok3n@host:team/vault.git", "***@host:team/vault.git"},
		{"user:s3cr3t@host:team/vault.git", "***@host:team/vault.git"},
		{"git:pw@host:team/vault.git", "***@host:team/vault.git"},
		{"user:p@ss@host:team/vault.git", "***@host:team/vault.git"},
		{"ssh://git@host/team/vault.git", "ssh://git@host/team/vault.git"},
		{"ssh://host/team/vault.git", "ssh://host/team/vault.git"},
		{"ssh://user@host:2222/team/vault.git", "ssh://***@host:2222/team/vault.git"},
		{"ssh://user:pw@host/team/vault.git", "ssh://***@host/team/vault.git"},
		{"https://user:tok3n@host/team/vault.git", "https://***@host/team/vault.git"},
		{"https://tok3n@host/team/vault.git", "https://***@host/team/vault.git"},
		{"https://git:pw@host/team/vault.git", "https://***@host/team/vault.git"},
		{"https://u:p#w@host/team/vault.git", "https://***@host/team/vault.git"},
		{"https://host/team/vault.git?token=tok3n", "https://host/team/vault.git"},
		{"https://host/team/vault.git#frag", "https://host/team/vault.git"},
		{"https://user:pw@host/team/vault.git?a=b#c", "https://***@host/team/vault.git"},
		{"https://tok3n@host?x=1", "https://***@host"},
		{"/srv/git/vault.git", "/srv/git/vault.git"},
		{"file:///srv/git/vault.git", "file:///srv/git/vault.git"},
	}
	for _, c := range cases {
		got := RedactRemoteURL(c.in)
		if got != c.want {
			t.Errorf("RedactRemoteURL(%q) = %q, want %q", c.in, got, c.want)
		}
		for _, secret := range []string{"tok3n", "pw", "s3cr3t"} {
			if strings.Contains(c.in, secret) && strings.Contains(got, secret) {
				t.Errorf("RedactRemoteURL(%q) still carries %q", c.in, secret)
			}
		}
	}
}

// The registry shares the resolver's inputs: every snapshot entry names a path
// the registry lists, and the registry's default is the resolver's.
func TestRegistry_SharesTheResolversInputs(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "p")
	b := h.vault("b", "quantum", true, "q1", "q2")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nq1 = \"" + b + "\"\nq2 = \"" + b + "\"\n")
	reg := derive(t)

	snap, err := BuildProjectVaultSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.entries) != 2 {
		t.Fatalf("snapshot entries: %+v", snap.entries)
	}
	for slug, e := range snap.entries {
		if e.broken {
			t.Fatalf("%s broken: %s", slug, e.reason)
		}
		found := false
		for _, v := range reg.Vaults {
			found = found || sameVaultRoot(v.Path, e.root)
		}
		if !found {
			t.Errorf("snapshot routes %s to %s, which the registry does not list", slug, e.root)
		}
	}
	def, _, err := ResolveGlobalVaultPath()
	if err != nil {
		t.Fatal(err)
	}
	if !sameVaultRoot(reg.Vaults[0].Path, def) || !reg.Vaults[0].Default {
		t.Errorf("registry default %s != resolver default %s", reg.Vaults[0].Path, def)
	}
	if len(reg.Vaults) != 2 {
		t.Errorf("two bindings to one vault are one entry: %+v", reg.Vaults)
	}
}

// --- writes nothing -------------------------------------------------------

// hashEveryFile hashes the path, mode and content of every file, directory and
// symlink under root, INCLUDING .git/. `git status` is not a substitute: it
// ignores .git/ and refreshes the index.
func hashEveryFile(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		info, ierr := os.Lstat(p)
		if ierr != nil {
			return ierr
		}
		h := sha256.New()
		h.Write([]byte(info.Mode().String()))
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			l, _ := os.Readlink(p)
			h.Write([]byte(l))
		case info.Mode().IsRegular():
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			h.Write(b)
		}
		out[rel] = string(h.Sum(nil))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func diffHashes(before, after map[string]string) []string {
	var d []string
	for k, v := range after {
		if bv, ok := before[k]; !ok {
			d = append(d, "added "+k)
		} else if bv != v {
			d = append(d, "changed "+k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			d = append(d, "removed "+k)
		}
	}
	sort.Strings(d)
	return d
}

// A derivation writes no host config and no vault file, .git included, even when
// a remote has advanced since the clones last fetched.
func TestRegistry_WritesNothing(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "alpha")
	a2 := h.clone(a, "a2")
	b := h.vault("b", "quantum", true, "gamma")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nalpha = \"" + a2 + "\"\ngamma = \"" + b + "\"\n")
	h.commit(a, "origin advances after the clone fetched") // a2's origin has moved on

	roots := []string{a, a2, b}
	before := map[string]map[string]string{}
	for _, r := range roots {
		before[r] = hashEveryFile(t, r)
	}
	cfgBefore, err := os.ReadFile(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	homeBefore := hashEveryFile(t, h.home)

	for i := 0; i < 2; i++ {
		derive(t)
	}

	for _, r := range roots {
		if d := diffHashes(before[r], hashEveryFile(t, r)); len(d) != 0 {
			t.Errorf("%s was written: %v", r, d)
		}
	}
	cfgAfter, _ := os.ReadFile(h.cfg)
	if string(cfgAfter) != string(cfgBefore) {
		t.Errorf("the host config changed:\n%s\n--\n%s", cfgBefore, cfgAfter)
	}
	if d := diffHashes(homeBefore, hashEveryFile(t, h.home)); len(d) != 0 {
		t.Errorf("the host tree changed: %v", d)
	}
}

func TestRegistry_AbsentConfigIsNotCreated(t *testing.T) {
	h := newRegHost(t)
	derive(t)
	if _, err := os.Lstat(h.cfg); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("deriving the registry created the config: %v", err)
	}
}

// --- lazy fetch ----------------------------------------------------------

var gitSubRe = regexp.MustCompile(`(?:built-in|run_command): (?:\S+/)?git (?:-[^ ]+ (?:[^ ]+ )?)*([a-z-]+)`)

// traceGit points GIT_TRACE at a file and returns it. SafeGitEnv inherits the
// process environment, so every git the code under test runs is recorded.
func traceGit(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "git.trace")
	t.Setenv("GIT_TRACE", p)
	return p
}

func gitSubcommands(t *testing.T, trace string) []string {
	t.Helper()
	raw, err := os.ReadFile(trace)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if m := gitSubRe.FindStringSubmatch(line); m != nil && !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	sort.Strings(out)
	return out
}

// Every git subcommand the registry runs is a local read.
func TestRegistry_GitSubcommandsAreAReadOnlyAllowlist(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "alpha")
	a2 := h.clone(a, "a2")
	h.commit(a2, "ahead")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nalpha = \"" + a2 + "\"\n")
	trace := traceGit(t)
	derive(t)
	allowed := map[string]bool{"rev-parse": true, "symbolic-ref": true, "config": true, "rev-list": true, "cat-file": true, "merge-base": true}
	subs := gitSubcommands(t, trace)
	if len(subs) == 0 {
		t.Fatal("the trace recorded no git command, so the allowlist proves nothing")
	}
	for _, s := range subs {
		if !allowed[s] {
			t.Errorf("the registry ran `git %s`, which is not in the read-only allowlist %v", s, allowed)
		}
	}
}

// gitEnvSpy puts a `git` wrapper first on PATH that records, for EVERY git
// process started afterwards, whether GIT_NO_LAZY_FETCH=1 is in its environment,
// then runs the real git. GIT_TRACE shows commands, not environments, so this is
// the only way to assert the guard on each process. It returns the log path.
func gitEnvSpy(t *testing.T) string {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "env.log")
	script := "#!/bin/sh\n" +
		"if [ \"$GIT_NO_LAZY_FETCH\" = 1 ]; then echo \"GUARDED $*\" >> '" + log + "'; " +
		"else echo \"UNGUARDED $*\" >> '" + log + "'; fi\n" +
		"exec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// Every git process DeriveHostRegistry starts runs with lazy fetching forbidden,
// not just the ones that look object-reading today: a future `git rev-parse` on
// a promisor clone is as able to fetch as `cat-file`. The fixture exercises each
// probe: toplevel, head, branch, remotes, counts, and the mirror comparison.
func TestRegistry_EveryGitProcessHasTheNoLazyFetchGuard(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "personal", true, "alpha")
	a2 := h.clone(a, "a2")
	h.commit(a2, "mirror ahead")
	h.writeConfig("vault_path = \"" + a + "\"\n\n[project_vaults]\nalpha = \"" + a2 + "\"\n")
	log := gitEnvSpy(t)
	derive(t)
	raw, err := os.ReadFile(log)
	if err != nil || len(raw) == 0 {
		t.Fatalf("the spy recorded no git process (err %v), so the guard assertion proves nothing", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for _, l := range lines {
		if strings.HasPrefix(l, "UNGUARDED ") {
			t.Errorf("a git process ran without GIT_NO_LAZY_FETCH=1: %s", strings.TrimPrefix(l, "UNGUARDED "))
		}
	}
	for _, sub := range []string{"rev-parse", "symbolic-ref", "config", "rev-list", "merge-base", "cat-file"} {
		found := false
		for _, l := range lines {
			found = found || strings.Contains(l, " "+sub+" ")
		}
		if !found {
			t.Errorf("the fixture never ran git %s, so its guard is unchecked", sub)
		}
	}
}

func requireNoLazyFetch(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	// Spelled out: the probe asks what git does and must not follow the constant.
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "-b", "main")
	cmd := exec.Command("git", "-C", dir, "cat-file", "-e", strings.Repeat("a", 40))
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
	if cmd.Run() == nil {
		t.Skip("unexpected: a missing object exists")
	}
}

// promisorFix is a PRIMARY (the default vault) and a MIRROR that is a blobless
// partial clone of it with the primary still reachable as its promisor remote.
// Afterwards primary and mirror each hold a commit the other lacks, so only a
// fetch could say how they relate.
func promisorFix(t *testing.T) (h *regHost, primary, mirror string) {
	t.Helper()
	h = newRegHost(t)
	primary = h.vault("primary", "personal", true, "alpha")
	gitRun(t, primary, "config", "uploadpack.allowFilter", "true")
	mirror = filepath.Join(h.vaults, "mirror")
	gitRun(t, h.vaults, "clone", "-q", "--filter=blob:none", "file://"+primary, mirror)
	if gitRun(t, mirror, "config", "--get", "remote.origin.promisor") != "true" {
		t.Skip("this git did not make a promisor clone")
	}
	h.commit(primary, "primary only")
	h.commit(mirror, "mirror only")
	h.writeConfig("vault_path = \"" + primary + "\"\n\n[project_vaults]\nalpha = \"" + mirror + "\"\n")
	return h, primary, mirror
}

// ADR-018 plan pass 2: a promisor clone whose remote IS reachable must not be
// fetched from. cat-file on a commit the mirror lacks would otherwise fetch it,
// writing objects into the vault; the registry runs git with lazy fetching
// forbidden, so the ancestry is UNKNOWN and nothing is written.
func TestRegistry_PromisorMirrorIsNeverFetchedFrom(t *testing.T) {
	requireNoLazyFetch(t)
	_, primary, mirror := promisorFix(t)

	// The fixture is meaningful only if the guard is what stands in the way:
	// without it git fetches the missing commit into a COPY of the mirror.
	probe := filepath.Join(t.TempDir(), "mirror-copy")
	if out, err := exec.Command("cp", "-a", mirror, probe).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	missing := gitRun(t, primary, "rev-parse", "HEAD")
	cmd := exec.Command("git", "-C", probe, "cat-file", "-e", missing+"^{commit}")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if cmd.Run() != nil {
		t.Skip("this git does not lazy-fetch a missing commit here, so the fixture cannot show the guard")
	}

	before := map[string]map[string]string{primary: hashEveryFile(t, primary), mirror: hashEveryFile(t, mirror)}
	trace := traceGit(t)
	reg := derive(t)

	vm := reg.byPath(t, mirror)
	if vm.Role != RoleMirror || vm.Divergence == nil {
		t.Fatalf("fixture: %+v", vm)
	}
	if vm.Divergence.Relation != DivergenceUnknown {
		t.Errorf("ancestry that needs a fetch must be reported unknown (%s), got %q", DivergenceUnknown, vm.Divergence.Relation)
	}
	for root, b := range before {
		if d := diffHashes(b, hashEveryFile(t, root)); len(d) != 0 {
			t.Errorf("%s was written (a fetch?): %v", root, d)
		}
	}
	if _, err := os.Lstat(filepath.Join(mirror, ".git", "FETCH_HEAD")); err == nil {
		t.Errorf("FETCH_HEAD exists in the mirror")
	}
	raw, _ := os.ReadFile(trace)
	if strings.Contains(string(raw), "fetch") && strings.Contains(string(raw), "negotiationAlgorithm") {
		t.Errorf("a lazy-fetch ran:\n%s", raw)
	}
	for _, s := range gitSubcommands(t, trace) {
		if s == "fetch" || s == "fetch-pack" || s == "ls-remote" {
			t.Errorf("git %s ran", s)
		}
	}
}

// --- scope ---------------------------------------------------------------

// The registry builder opens no stack and loads no embedder: it does not import
// either.
func TestRegistry_BuilderImportsNoStackOrEmbedder(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "vault_registry.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range f.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		for _, bad := range []string{"vaultstack", "embedder", "indexstore", "search"} {
			if strings.Contains(p, "/internal/"+bad) {
				t.Errorf("vault_registry.go imports %s", p)
			}
		}
	}
}
