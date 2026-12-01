// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// R4a: routing discovery (ADR-018 Decision 6; task route-through-the-registry).
// Every test builds its own HOME, config and vaults (newVFHost / newRegHost).

// discSnap builds the snapshot the way startupRoutingSnapshot does: with discovery,
// recording the startup root, and the origin when the session started from a binding.
func discSnap(t *testing.T, startupRoot string, fromBinding bool) ProjectVaultSnapshot {
	t.Helper()
	opts := []SnapshotOption{WithDiscovery(startupRoot)}
	if fromBinding {
		opts = append(opts, WithStartupSource("binding:cfg#slug"))
	}
	snap, err := BuildProjectVaultSnapshot(context.Background(), opts...)
	if err != nil {
		t.Fatalf("BuildProjectVaultSnapshot: %v", err)
	}
	if !snap.disc.built {
		t.Fatal("WithDiscovery built no discovery")
	}
	return snap
}

func wantRoute(t *testing.T, snap ProjectVaultSnapshot, startup, slug, want string) {
	t.Helper()
	got, err := RouteSlug(slug, startup, snap)
	if err != nil || !sameVaultRoot(got, want) {
		t.Fatalf("RouteSlug(%q) = (%q, %v), want %q", slug, got, err, want)
	}
}

// wantRefusal asserts a typed discovery refusal that wraps ErrVaultBindingRejected and
// names every one of holders in its message.
func wantRefusal(t *testing.T, snap ProjectVaultSnapshot, startup, slug string, kind CrossVaultRouteKind, holders ...string) *CrossVaultRouteError {
	t.Helper()
	root, err := RouteSlug(slug, startup, snap)
	var re *CrossVaultRouteError
	if !errors.As(err, &re) || re.Kind != kind {
		t.Fatalf("RouteSlug(%q) = (%q, %v), want a kind-%d routing refusal", slug, root, err, kind)
	}
	if root != "" {
		t.Fatalf("a refusal must return no root, got %q", root)
	}
	if !errors.Is(err, ErrVaultBindingRejected) {
		t.Errorf("the refusal must wrap ErrVaultBindingRejected: %v", err)
	}
	// Every refusal kind names the remedy command.
	if !strings.Contains(err.Error(), "vp config bind") {
		t.Errorf("the refusal does not name `vp config bind`: %v", err)
	}
	for _, h := range holders {
		if !strings.Contains(err.Error(), h) {
			t.Errorf("the refusal does not name %q: %v", h, err)
		}
	}
	return re
}

func addProject(t *testing.T, root string, slugs ...string) {
	t.Helper()
	testutil.InitProject(t, root, slugs...)
}

func writeDeparture(t *testing.T, root, slug string) {
	t.Helper()
	p := filepath.Join(root, "Audits", "departures", slug+".json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`{"slug":"`+slug+`","kind":"deleted"}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

// bareVault is a vault with a manifest, no id and no git: a tier-1 vault_path target.
func bareVault(t *testing.T, root string, projects ...string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".vibe-palace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".vibe-palace", "vault.toml"), []byte("format = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	addProject(t, root, projects...)
	return root
}

func snapshotAllVaults(t *testing.T, roots ...string) map[string]map[string]string {
	t.Helper()
	out := map[string]map[string]string{}
	for _, r := range roots {
		out[r] = hashEveryFile(t, r)
	}
	return out
}

func assertVaultsUnchanged(t *testing.T, before map[string]map[string]string) {
	t.Helper()
	for r, b := range before {
		if d := diffHashes(b, hashEveryFile(t, r)); len(d) > 0 {
			t.Fatalf("routing changed vault %s: %v", r, d)
		}
	}
}

// --- placement (done-definition: the A<->B matrix without a stored binding) -------

func TestDiscovery_OneHolderRoutesThereWithNoBinding(t *testing.T) {
	h := newVFHost(t)
	h.writeConfig(h.registry(h.personal, ""))
	for _, startup := range []string{h.personal, h.quantum} {
		snap := discSnap(t, startup, false)
		wantRoute(t, snap, startup, "gamma", h.quantum)  // A -> B
		wantRoute(t, snap, startup, "alpha", h.personal) // B -> A
	}
}

// ADR-018 Decision 6, F1: a slug nobody holds goes to the DEFAULT vault for every
// startup tier: global, an unregistered tier-1 root, a registered tier-1 root and a
// session started by a binding.
func TestDiscovery_NewProjectGoesToTheDefaultOnEveryStartupTier(t *testing.T) {
	h := newVFHost(t)
	tier1 := bareVault(t, filepath.Join(h.home, "tier1-vault"))
	h.writeConfig(h.registry(h.personal, "alpha = \""+h.personal+"\"\n"))
	for _, c := range []struct {
		name, startup string
		binding       bool
	}{
		{"global-started", h.personal, false},
		{"tier-1 unregistered root", tier1, false},
		{"tier-1 registered root", h.quantum, false},
		{"binding-started", h.quantum, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			snap := discSnap(t, c.startup, c.binding)
			wantRoute(t, snap, c.startup, "brand-new", h.personal)
		})
	}
}

func TestDiscovery_SlugInTwoPrimariesRefusesAndABindingDisambiguates(t *testing.T) {
	h := newVFHost(t)
	addProject(t, h.personal, "chimera")
	addProject(t, h.quantum, "chimera")
	before := snapshotAllVaults(t, h.personal, h.quantum, h.other)

	h.writeConfig(h.registry(h.personal, ""))
	snap := discSnap(t, h.personal, false)
	re := wantRefusal(t, snap, h.personal, "chimera", RouteAmbiguousSlug, h.personal, h.quantum)
	if len(re.Holders) != 2 {
		t.Errorf("holders = %v, want both vaults", re.Holders)
	}

	// A stored binding is authoritative and is the disambiguator.
	h.writeConfig(h.registry(h.personal, "chimera = \""+h.quantum+"\"\n"))
	wantRoute(t, discSnap(t, h.personal, false), h.personal, "chimera", h.quantum)
	assertVaultsUnchanged(t, before)
}

func TestDiscovery_ThreePrimariesSlugInTwoNamesExactlyThose(t *testing.T) {
	h := newVFHost(t)
	addProject(t, h.personal, "pair")
	addProject(t, h.other, "pair")
	h.writeConfig(h.registry(h.personal, ""))
	re := wantRefusal(t, discSnap(t, h.personal, false), h.personal, "pair", RouteAmbiguousSlug, h.personal, h.other)
	if strings.Contains(re.Error(), h.quantum) {
		t.Errorf("the vault that does not hold the slug must not be named: %v", re)
	}
}

func TestDiscovery_ADepartureRecordMakesAVaultNotAHolder(t *testing.T) {
	h := newVFHost(t)
	addProject(t, h.personal, "moved")
	addProject(t, h.quantum, "moved") // a stray directory left behind
	writeDeparture(t, h.quantum, "moved")
	h.writeConfig(h.registry(h.personal, ""))
	wantRoute(t, discSnap(t, h.personal, false), h.quantum, "moved", h.personal)
}

// --- mirrors ----------------------------------------------------------------------

func mirrorHost(t *testing.T) (h *vfHost, mirror string) {
	t.Helper()
	h = newVFHost(t)
	mirror = h.clone(h.quantum, "quantum-mirror")
	return h, mirror
}

func (h *vfHost) registryWithMirror(mirror string) string {
	return h.registry(h.personal, "") + regEntry("quantum-mirror", mirror, h.qid, "mirror")
}

func TestDiscovery_SlugInPrimaryAndMirrorRoutesToThePrimary(t *testing.T) {
	h, mirror := mirrorHost(t)
	h.writeConfig(h.registryWithMirror(mirror))
	snap := discSnap(t, h.personal, false)
	wantRoute(t, snap, h.personal, "gamma", h.quantum) // in both clones; the mirror is not counted
}

func TestDiscovery_MirrorOnlyHolderRefusesAndNeverTheDefault(t *testing.T) {
	h, mirror := mirrorHost(t)
	addProject(t, mirror, "only-in-mirror")
	h.writeConfig(h.registryWithMirror(mirror))
	before := snapshotAllVaults(t, h.personal, h.quantum, mirror)
	wantRefusal(t, discSnap(t, h.personal, false), h.personal, "only-in-mirror", RouteMirrorOnly, mirror)
	assertVaultsUnchanged(t, before)
}

// D2: an unknown MIRROR inventory blocks the new-project fallback (the mirror could be
// the only holder). The mirror's directory is gone; the other vaults are fine.
func TestDiscovery_UnavailableMirrorBlocksTheNewProjectFallback(t *testing.T) {
	h, mirror := mirrorHost(t)
	h.writeConfig(h.registryWithMirror(mirror))
	if err := os.RemoveAll(mirror); err != nil {
		t.Fatal(err)
	}
	snap := discSnap(t, h.personal, false) // startup is not fatal
	wantRefusal(t, snap, h.personal, "brand-new", RouteVaultUnavailable, "quantum-mirror")
	wantRefusal(t, snap, h.personal, "gamma", RouteVaultUnavailable, "quantum-mirror") // even a known holder
	// A bound slug does not depend on discovery.
	h.writeConfig(h.registryWithMirror(mirror) + "[project_vaults]\ngamma = \"" + h.quantum + "\"\n")
	wantRoute(t, discSnap(t, h.personal, false), h.personal, "gamma", h.quantum)
}

// --- unknown inventory (F3) -------------------------------------------------------

func TestDiscovery_OneHolderPlusAnUnavailablePrimaryRefuses(t *testing.T) {
	h := newVFHost(t)
	h.writeConfig(h.registry(h.personal, ""))
	if err := os.RemoveAll(h.other); err != nil {
		t.Fatal(err)
	}
	before := snapshotAllVaults(t, h.personal, h.quantum)
	snap := discSnap(t, h.personal, false) // the build does not fail
	re := wantRefusal(t, snap, h.personal, "gamma", RouteVaultUnavailable, h.other)
	if re.Info == "" {
		t.Error("the refusal must carry the cause")
	}
	wantRefusal(t, snap, h.personal, "brand-new", RouteVaultUnavailable, h.other)
	assertVaultsUnchanged(t, before)
}

// A reachable vault whose Projects/ cannot be listed has an UNKNOWN inventory; it is
// not an empty one (liveProjectSlugs would have said empty).
func TestDiscovery_ReachableVaultWithUnreadableProjectsRefuses(t *testing.T) {
	h := newVFHost(t)
	h.writeConfig(h.registry(h.personal, ""))
	proj := filepath.Join(h.other, "Projects")
	if err := os.RemoveAll(proj); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proj, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := discSnap(t, h.personal, false)
	wantRefusal(t, snap, h.personal, "gamma", RouteVaultUnavailable, h.other)
	wantRefusal(t, snap, h.personal, "brand-new", RouteVaultUnavailable, h.other)

	// And a vault with no Projects/ directory at all IS a known empty inventory.
	if err := os.Remove(proj); err != nil {
		t.Fatal(err)
	}
	wantRoute(t, discSnap(t, h.personal, false), h.personal, "brand-new", h.personal)
}

func TestDiscovery_InventoryDriftWithLiveProjectSlugs(t *testing.T) {
	root := bareVault(t, filepath.Join(t.TempDir(), "v"), "alpha", "beta", "gone")
	writeDeparture(t, root, "gone")
	if err := os.MkdirAll(filepath.Join(root, "Projects", "Bad Name"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Projects", "a-file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	live, departed, err := discoverInventory(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for s := range live {
		got = append(got, s)
	}
	sort.Strings(got)
	if want := liveProjectSlugs(root); !reflect.DeepEqual(got, want) {
		t.Fatalf("discoverInventory live = %v, liveProjectSlugs = %v: the two rules drifted", got, want)
	}
	if _, ok := departed["gone"]; !ok || len(departed) != 1 {
		t.Fatalf("departed = %v", departed)
	}
}

// --- roles: ambiguous refuses (F2); an unidentified vault is a counted holder -----

func TestDiscovery_AmbiguousRoleHolderRefuses(t *testing.T) {
	h := newRegHost(t)
	def := h.vault("def", "def", true)
	a := h.vault("a", "twin", true, "twin-slug")
	a2 := h.clone(a, "a2") // same id, no [vaults], not the default: ambiguous
	h.writeConfig("vault_path = \"" + def + "\"\n\n[project_vaults]\npa = \"" + a + "\"\npb = \"" + a2 + "\"\n")
	before := snapshotAllVaults(t, def, a, a2)
	snap := discSnap(t, def, false)
	for _, v := range snap.disc.vaults {
		if sameVaultRoot(v.Root, a) && v.Role != RoleAmbiguous {
			t.Fatalf("fixture: %s role = %v, want ambiguous", a, v.Role)
		}
	}
	wantRefusal(t, snap, def, "twin-slug", RouteAmbiguousSlug, a)
	assertVaultsUnchanged(t, before)
}

// An unidentified vault (no id yet) has a known inventory and no duplicate to
// confuse it with, so it is an ordinary holder: alone it routes, with another holder
// it refuses. (Everything works while a vault has no id, ADR-018 Decision 7.)
func TestDiscovery_UnidentifiedVaultIsACountedHolder(t *testing.T) {
	h := newRegHost(t)
	def := h.vault("def", "def", true)
	u := h.vault("u", "", false, "u-slug", "shared")
	h.writeConfig("vault_path = \"" + def + "\"\n\n[project_vaults]\nup = \"" + u + "\"\n")
	before := snapshotAllVaults(t, def, u)
	snap := discSnap(t, def, false)
	wantRoute(t, snap, def, "u-slug", u)
	addProject(t, def, "shared")
	snap = discSnap(t, def, false)
	wantRefusal(t, snap, def, "shared", RouteAmbiguousSlug, def, u)
	// restore the fixture state for the unchanged-check: only the added project differs.
	if d := diffHashes(before[u], hashEveryFile(t, u)); len(d) > 0 {
		t.Fatalf("routing changed the unidentified vault: %v", d)
	}
}

// --- the startup root (F6, D1) ----------------------------------------------------

// D1: vault_path only, no [vaults], no [project_vaults], plus an unregistered tier-1
// startup root. Discovery must still run (the effective registry is the default).
func TestDiscovery_VaultPathOnlyHostWithAnUnregisteredTierOneRoot(t *testing.T) {
	h := newRegHost(t)
	d := h.vault("default", "default", true, "in-default", "in-both")
	v := bareVault(t, filepath.Join(h.home, "tier1"), "in-tier1", "in-both")
	h.writeConfig("vault_path = \"" + d + "\"\n")
	before := snapshotAllVaults(t, d, v)
	snap := discSnap(t, v, false)

	wantRefusal(t, snap, v, "in-both", RouteAmbiguousSlug, d, v) // held by the default AND the startup root
	wantRoute(t, snap, v, "in-default", d)
	wantRoute(t, snap, v, "brand-new", d) // never the startup root
	assertVaultsUnchanged(t, before)
}

// E1 (operator ruling, 2026-12-01): a slug held ONLY by an unregistered tier-1 startup
// root REFUSES, wrapping ErrVaultBindingRejected and naming both remedies. The branch is
// placeStartupOnlyHolder. No vault changes.
func TestDiscovery_E1_SlugHeldOnlyByTheUnregisteredStartupRootRefuses(t *testing.T) {
	h := newRegHost(t)
	d := h.vault("default", "default", true, "in-default")
	v := bareVault(t, filepath.Join(h.home, "tier1"), "only-in-tier1")
	h.writeConfig("vault_path = \"" + d + "\"\n")
	before := snapshotAllVaults(t, d, v)
	snap := discSnap(t, v, false)
	re := wantRefusal(t, snap, v, "only-in-tier1", RouteUnregisteredHolder, v, "vp vault register", "vp config bind")
	if len(re.Holders) != 1 {
		t.Errorf("holders = %v", re.Holders)
	}
	// Unchanged: the default's own slug routes there and a new slug goes to the default.
	wantRoute(t, snap, v, "in-default", d)
	wantRoute(t, snap, v, "brand-new", d)
	assertVaultsUnchanged(t, before)
}

// One known vault: nothing to tell apart, so even an unreadable inventory does not
// refuse (the slug can only go there). A manifest-less legacy vault with a Projects/
// directory is usable; an empty directory (an unmounted mount point) is not.
func TestDiscovery_SingleVaultHostAndLegacyVaults(t *testing.T) {
	h := newRegHost(t)
	legacy := filepath.Join(h.home, "legacy")
	addProject(t, legacy, "old-proj") // Projects/ but no .vibe-palace/vault.toml
	h.writeConfig("vault_path = \"" + legacy + "\"\n")
	snap := discSnap(t, legacy, false)
	wantRoute(t, snap, legacy, "old-proj", legacy)
	wantRoute(t, snap, legacy, "brand-new", legacy)

	// An unreadable Projects/ on a ONE-vault host still routes there.
	one := h.vault("one", "one", true)
	proj := filepath.Join(one, "Projects")
	if err := os.RemoveAll(proj); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proj, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.writeConfig("vault_path = \"" + one + "\"\n")
	wantRoute(t, discSnap(t, one, false), one, "anything", one)

	// Two vaults, one of them an empty directory: it is unavailable, so it refuses.
	empty := filepath.Join(h.home, "unmounted")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	h.writeConfig("vault_path = \"" + legacy + "\"\n\n[project_vaults]\nx = \"" + empty + "\"\n")
	wantRefusal(t, discSnap(t, legacy, false), legacy, "brand-new", RouteVaultUnavailable, empty)
}

// A host with no config at all (a pure tier-1 checkout) keeps today's answer: its own
// vault. Discovery must not turn a missing default into a refusal there.
func TestDiscovery_NoConfigHostKeepsTheStartupRoot(t *testing.T) {
	h := newRegHost(t)
	v := bareVault(t, filepath.Join(h.home, "tier1"), "mine")
	snap := discSnap(t, v, false)
	wantRoute(t, snap, v, "mine", v)
	wantRoute(t, snap, v, "brand-new", v)
}

func TestDiscovery_BrokenRegistryStillBuildsNothingWithoutBindings(t *testing.T) {
	h := newVFHost(t)
	// vault_path is not the default entry: ADR-018 Decision 3 refuses everything.
	h.writeConfig(h.registry(h.quantum, ""))
	_, err := BuildProjectVaultSnapshot(context.Background(), WithDiscovery(h.personal))
	if err == nil || !errors.Is(err, ErrVaultBindingRejected) {
		t.Fatalf("a broken registry must fail closed even with no bindings: %v", err)
	}
}

// --- the hook/guard path never enumerates; one pass per vault, zero per request ----

type seamCounts struct {
	mu                sync.Mutex
	probes, inventory map[string]int
}

func observeSeams(t *testing.T) *seamCounts {
	t.Helper()
	c := &seamCounts{probes: map[string]int{}, inventory: map[string]int{}}
	oldP, oldI := discoverProbe, discoverInventoryFn
	discoverProbe = func(path string) registryProbe {
		c.mu.Lock()
		c.probes[path]++
		c.mu.Unlock()
		return oldP(path)
	}
	discoverInventoryFn = func(root string) (map[string]struct{}, map[string]struct{}, error) {
		c.mu.Lock()
		c.inventory[root]++
		c.mu.Unlock()
		return oldI(root)
	}
	t.Cleanup(func() { discoverProbe, discoverInventoryFn = oldP, oldI })
	return c
}

func (c *seamCounts) total() (p, i int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.probes {
		p += n
	}
	for _, n := range c.inventory {
		i += n
	}
	return p, i
}

func TestDiscovery_TheDefaultBuildNeverEnumeratesVaults(t *testing.T) {
	h := newVFHost(t)
	h.writeConfig(h.registry(h.personal, "gamma = \""+h.quantum+"\"\n"))
	c := observeSeams(t)
	snap, err := BuildProjectVaultSnapshot(context.Background(), WithStartupSource("binding:x#y"))
	if err != nil || snap.disc.built {
		t.Fatalf("the hook/guard build must not run discovery: built=%v err=%v", snap.disc.built, err)
	}
	if p, i := c.total(); p != 0 || i != 0 {
		t.Fatalf("the default build probed %d paths and listed %d inventories", p, i)
	}
	// With no bindings the early return is unchanged: no default is resolved either.
	h.writeConfig("")
	snap, err = BuildProjectVaultSnapshot(context.Background())
	if err != nil || !snap.built || snap.defaultRoot != "" {
		t.Fatalf("early return changed: built=%v default=%q err=%v", snap.built, snap.defaultRoot, err)
	}
}

func TestDiscovery_OnePassPerVaultAtBuildAndZeroPerRequest(t *testing.T) {
	h := newVFHost(t)
	tier1 := bareVault(t, filepath.Join(h.home, "tier1"))
	h.writeConfig(h.registry(h.personal, "gamma = \""+h.quantum+"\"\n"))
	c := observeSeams(t)
	snap := discSnap(t, tier1, false)
	wantPaths := 4 // personal, quantum, other, and the unregistered startup root
	if len(c.probes) != wantPaths || len(c.inventory) != wantPaths {
		t.Fatalf("probed %v, listed %v; want each of %d vaults once", c.probes, c.inventory, wantPaths)
	}
	for _, m := range []map[string]int{c.probes, c.inventory} {
		for path, n := range m {
			if n != 1 {
				t.Errorf("%s was visited %d times at build, want exactly one pass", path, n)
			}
		}
	}
	p0, i0 := c.total()
	for _, slug := range []string{"gamma", "alpha", "brand-new", "nobody"} {
		for range 5 {
			_, _ = RouteSlug(slug, tier1, snap)
		}
	}
	if p, i := c.total(); p != p0 || i != i0 {
		t.Fatalf("routing read the filesystem: probes %d -> %d, inventories %d -> %d", p0, p, i0, i)
	}
}

// A hung vault must not brick startup: a probe that outlives the deadline marks the
// vault unavailable.
func TestDiscovery_AHungProbeMarksTheVaultUnavailable(t *testing.T) {
	h := newVFHost(t)
	h.writeConfig(h.registry(h.personal, ""))
	oldP, oldD := discoverProbe, discoverDeadline
	release := make(chan struct{})
	t.Cleanup(func() { close(release); discoverProbe, discoverDeadline = oldP, oldD })
	discoverDeadline = 50 * time.Millisecond
	discoverProbe = func(path string) registryProbe {
		if sameVaultRoot(path, h.other) {
			<-release
		}
		return oldP(path)
	}
	snap := discSnap(t, h.personal, false)
	wantRefusal(t, snap, h.personal, "brand-new", RouteVaultUnavailable, h.other)
}

// --- structure: discovery opens no stack and runs no git --------------------------

// The discovery code must not reach a stack, an engine, git or an opener. internal/
// storage cannot import vaultstack (it imports storage), so the guard is lexical: no
// forbidden import and no forbidden identifier in project_vault_discovery.go.
func TestDiscovery_SourceOpensNoStackAndRunsNoGit(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "project_vault_discovery.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		for _, bad := range []string{"vaultstack", "os/exec", "internal/search", "internal/embedder", "internal/gitutil"} {
			if strings.Contains(path, bad) {
				t.Errorf("discovery imports %s", path)
			}
		}
	}
	forbidden := map[string]bool{"StackFor": true, "registryGit": true, "OpenVault": true, "OpenVaultGlobal": true, "OpenVaultFromCwd": true,
		"OpenVaultGlobalVerified": true, "NewVault": true, "NewEngine": true, "probeRegistryVault": true, "Command": true}
	ast.Inspect(f, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && forbidden[id.Name] {
			t.Errorf("discovery references %s at %s", id.Name, fset.Position(id.Pos()))
		}
		return true
	})
}

// The discovery probe is the identity-only probe: it is not given a git switch at all.
// With git removed from PATH every outcome is unchanged.
func TestDiscovery_RunsNoGit(t *testing.T) {
	h := newVFHost(t)
	h.writeConfig(h.registry(h.personal, ""))
	t.Setenv("PATH", t.TempDir())
	snap := discSnap(t, h.personal, false)
	wantRoute(t, snap, h.personal, "gamma", h.quantum)
	wantRoute(t, snap, h.personal, "brand-new", h.personal)
}
