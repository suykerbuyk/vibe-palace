// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// R3b: `vp vault register --adopt-id`, the storage half. Every test builds its own
// HOME, host config and git vaults under t.TempDir (initEnv, initTestRepo): nothing
// reads or writes the developer's host, and the only commits are in fixture repos.

type adoptOpts struct {
	// stamp publishes Audits/.surface at the current surface before the id is
	// dropped: the realistic lost-id vault, whose adopt commit is the manifest alone.
	stamp bool
	// noName also drops the name when the id is dropped.
	noName bool
}

// adoptFx is a vault that HAD an id (published, with its history), lost it in a
// later published commit, and is registered on the host as the default vault with
// the id cached.
type adoptFx struct {
	*lcVault
	id  string
	cfg string
}

func newAdoptFx(t *testing.T, o adoptOpts, remotes ...string) *adoptFx {
	t.Helper()
	v := identityVault(t, remotes...)
	id := surface.NewVaultID()
	publish := func(msg string) {
		gitRun(t, v.Dir, "add", "-f", "-A")
		gitRun(t, v.Dir, "commit", "-q", "-m", msg)
		for _, r := range remotes {
			gitRun(t, v.Dir, "push", "-q", r, "main")
		}
	}
	if o.stamp {
		if err := surface.WriteStamp(filepath.Join(v.Dir, "Audits"), surface.MCPSurfaceVersion, ""); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, v.Dir, ".vibe-palace/vault.toml", "format = 2\nid = \""+id+"\"\nname = \"personal\"\n")
	publish("the vault gets its id")
	dropped := "format = 2\nname = \"personal\"\n"
	if o.noName {
		dropped = "format = 2\n"
	}
	writeFile(t, v.Dir, ".vibe-palace/vault.toml", dropped)
	publish("an older writer drops the id")

	cfg, err := VaultConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	f := &adoptFx{lcVault: v, id: id, cfg: cfg}
	f.writeRegistry(id)
	return f
}

// writeRegistry writes the host config: the vault as the default entry caching id.
func (f *adoptFx) writeRegistry(cached string) {
	if err := os.MkdirAll(filepath.Dir(f.cfg), 0o755); err != nil {
		panic(err)
	}
	body := "vault_path = \"" + f.Dir + "\"\n\n" + regEntry("personal", f.Dir, cached, "default")
	if err := os.WriteFile(f.cfg, []byte(body), 0o644); err != nil {
		panic(err)
	}
}

// adopt plans, then runs the adopt bound to the plan's digest, as the CLI requires.
func (f *adoptFx) adopt(t *testing.T, req VaultIdentityRequest) (*VaultIdentityResult, error) {
	t.Helper()
	areq, err := ResolveVaultAdopt(f.Dir, req)
	if err != nil {
		return nil, err
	}
	pr := areq
	pr.DryRun, pr.Expect = true, ""
	plan, err := PlanVaultIdentity(f.Dir, pr)
	if err != nil {
		return nil, err
	}
	if len(plan.Refusals) == 0 {
		areq.Expect = plan.Digest
	}
	return BackfillVaultIdentity(f.Dir, areq)
}

// plan is the adopt dry run.
func (f *adoptFx) plan(t *testing.T, req VaultIdentityRequest) *VaultIdentityPlan {
	t.Helper()
	areq, err := ResolveVaultAdopt(f.Dir, req)
	if err != nil {
		t.Fatalf("ResolveVaultAdopt: %v", err)
	}
	areq.DryRun = true
	plan, err := PlanVaultIdentity(f.Dir, areq)
	if err != nil {
		t.Fatalf("PlanVaultIdentity: %v", err)
	}
	return plan
}

func (f *adoptFx) refs(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{"HEAD": f.head(t)}
	for r, bare := range f.Bares {
		out[r] = gitRun(t, bare, "rev-parse", "main")
	}
	return out
}

func (f *adoptFx) cfgBytes(t *testing.T) ([]byte, int64) {
	t.Helper()
	b, err := os.ReadFile(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b, st.ModTime().UnixNano()
}

// The core: a vault that lost its id gets the CACHED id back in ONE commit,
// published to every remote; the host config is not written; the verifying opener
// accepts the vault afterwards.
func TestAdopt_LostIDIsReadoptedInOnePublishedCommit(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin", "github")
	if _, _, err := ResolveGlobalVaultPath(); err == nil || !errors.Is(err, ErrVaultBindingRejected) {
		t.Fatalf("precondition: the lost-id default vault must be refused at open, got %v", err)
	}
	headBefore := f.head(t)
	cfgBefore, mtimeBefore := f.cfgBytes(t)

	res, err := f.adopt(t, VaultIdentityRequest{})
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res.ID != f.id || manifestOf(t, f.Dir).ID != f.id {
		t.Fatalf("adopted id %q, manifest %q, want the cached %q", res.ID, manifestOf(t, f.Dir).ID, f.id)
	}
	if m := manifestOf(t, f.Dir); m.Name != "personal" {
		t.Errorf("the name was not kept: %+v", m)
	}
	if got := gitRun(t, f.Dir, "rev-parse", "HEAD~1"); got != headBefore {
		t.Errorf("the adopt is not exactly one commit past the old HEAD: parent %s, want %s", got, headBefore)
	}
	// The stamp was already published at this surface, so the commit is the manifest alone.
	if files := commitFiles(t, f.Dir, res.Commit); !slices.Equal(files, []string{".vibe-palace/vault.toml"}) {
		t.Errorf("commit files = %v, want the manifest alone", files)
	}
	if msg := gitRun(t, f.Dir, "log", "-1", "--format=%s"); !strings.Contains(msg, "adopt the registry's vault id") {
		t.Errorf("commit subject %q", msg)
	}
	for r, bare := range f.Bares {
		if got := gitRun(t, bare, "rev-parse", "main"); got != res.Commit {
			t.Errorf("remote %s is at %s, want the adopt commit %s", r, got, res.Commit)
		}
	}
	if markerFound(t, f.Dir) {
		t.Error("a marker was left after a published adopt")
	}
	if _, _, err := ResolveGlobalVaultPath(); err != nil {
		t.Errorf("the verifying opener still refuses the vault after the adopt: %v", err)
	}
	cfgAfter, mtimeAfter := f.cfgBytes(t)
	if string(cfgAfter) != string(cfgBefore) || mtimeAfter != mtimeBefore {
		t.Error("the host config was written: an adopt writes the vault only")
	}
}

// A vault with no published stamp gets stamp and manifest in the one commit, stamp
// written first (StampThenIdentify).
func TestAdopt_NoStampInTheParentCommitsStampAndManifest(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{}, "origin")
	res, err := f.adopt(t, VaultIdentityRequest{})
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	want := []string{".vibe-palace/vault.toml", "Audits/.surface"}
	slices.Sort(want)
	if files := commitFiles(t, f.Dir, res.Commit); !slices.Equal(files, want) {
		t.Errorf("commit files = %v, want %v", files, want)
	}
	if manifestOf(t, f.Dir).ID != f.id {
		t.Error("the cached id was not written")
	}
}

// An adopt never changes an id: a different one is refused (the done-definition),
// and so is the one the registry caches (nothing to adopt). The vault is untouched.
func TestAdopt_AVaultCarryingAnIDIsRefused(t *testing.T) {
	other := surface.NewVaultID()
	for _, tc := range []struct{ name, id, want string }{
		{"a different id", other, "never changes one"},
		{"the cached id", "", "nothing to adopt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
			id := tc.id
			if id == "" {
				id = f.id
			}
			writeFile(t, f.Dir, ".vibe-palace/vault.toml", "format = 2\nid = \""+id+"\"\nname = \"personal\"\n")
			gitRun(t, f.Dir, "add", "-f", "-A")
			gitRun(t, f.Dir, "commit", "-q", "-m", "the vault carries an id")
			gitRun(t, f.Dir, "push", "-q", "origin", "main")
			before := f.refs(t)

			plan := f.plan(t, VaultIdentityRequest{})
			if len(plan.Refusals) == 0 || !strings.Contains(strings.Join(plan.Refusals, ";"), tc.want) {
				t.Fatalf("refusals = %v, want one containing %q", plan.Refusals, tc.want)
			}
			areq, _ := ResolveVaultAdopt(f.Dir, VaultIdentityRequest{})
			areq.Expect = "v1:0000000000000000"
			if _, err := BackfillVaultIdentity(f.Dir, areq); err == nil {
				t.Fatal("a real adopt over an existing id succeeded")
			}
			if after := f.refs(t); !mapsEqual(before, after) || manifestOf(t, f.Dir).ID != id || markerFound(t, f.Dir) {
				t.Errorf("a refused adopt changed something: refs %v -> %v", before, after)
			}
		})
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// An unsynced vault is refused by the backfill's own shared proof: dirty, ahead of
// a remote, behind a remote. Nothing is committed and no marker is left.
func TestAdopt_UnsyncedVaultIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *adoptFx)
		want  string
	}{
		{"dirty", func(t *testing.T, f *adoptFx) { writeFile(t, f.Dir, "stray.md", "x\n") }, "uncommitted changes"},
		{"ahead of the remote", func(t *testing.T, f *adoptFx) {
			writeFile(t, f.Dir, "Projects/p/local.md", "local\n")
			gitRun(t, f.Dir, "add", "-A")
			gitRun(t, f.Dir, "commit", "-q", "-m", "local only")
		}, "pull or push first"},
		{"behind the remote", func(t *testing.T, f *adoptFx) {
			pushFromOtherHost(t, f.Bares["origin"], "Projects/p/other.md", "ahead\n")
		}, "pull or push first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
			tc.setup(t, f)
			before := f.refs(t)
			_, err := f.adopt(t, VaultIdentityRequest{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if after := f.refs(t); !mapsEqual(before, after) {
				t.Errorf("refs moved: %v -> %v", before, after)
			}
			if markerFound(t, f.Dir) || manifestOf(t, f.Dir).ID != "" {
				t.Error("a marker or an id was left by a refused adopt")
			}
		})
	}
}

// registryCachedID, over a hostState and a stub for the other vaults' manifests.
func TestRegistryCachedID_Selection(t *testing.T) {
	idA, idB := surface.NewVaultID(), surface.NewVaultID()
	facts := func(byRoot map[string]string) factsFunc {
		return func(root string) vaultFacts { return vaultFacts{Reachable: true, ID: byRoot[root]} }
	}
	entry := func(label, path, id string, mirror bool) RegistryConfigEntry {
		return RegistryConfigEntry{Label: label, Path: path, ID: id, Mirror: mirror, Default: label == "main"}
	}
	for _, tc := range []struct {
		name     string
		st       hostState
		facts    map[string]string
		wantID   string
		wantErr  string
		wantWarn string
	}{
		{"selected by path", hostState{Registry: []RegistryConfigEntry{entry("main", "/v/a", idA, false), entry("other", "/v/b", idB, false)}}, nil, idA, "", ""},
		{"no entry at the path", hostState{Registry: []RegistryConfigEntry{entry("other", "/v/b", idB, false)}}, nil, "", "no entry for this path", ""},
		{"two entries on one path", hostState{Registry: []RegistryConfigEntry{entry("main", "/v/a", idA, false), entry("again", "/v/a", idA, false)}}, nil, "", "ambiguous", ""},
		{"a mirror is never a write target", hostState{Registry: []RegistryConfigEntry{entry("prim", "/v/b", idA, false), entry("main", "/v/a", idA, true)}}, nil, "", "mirror", ""},
		{"an entry that caches no id", hostState{Registry: []RegistryConfigEntry{entry("main", "/v/a", "", false)}}, nil, "", "caches no id", ""},
		{"another primary entry holds the id", hostState{Registry: []RegistryConfigEntry{entry("main", "/v/a", idA, false), entry("dup", "/v/b", idA, false)}}, nil, "", "two primaries", ""},
		{"a binding target holds the id", hostState{Registry: []RegistryConfigEntry{entry("main", "/v/a", idA, false)}, Bindings: map[string]string{"proj": "/v/c"}},
			map[string]string{"/v/c": idA}, "", "two primaries", ""},
		{"a mirror holding the id is only a warning", hostState{Registry: []RegistryConfigEntry{entry("main", "/v/a", idA, false), entry("mir", "/v/m", idA, true)}}, nil, idA, "", "mirror"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, label, warns, err := registryCachedID(tc.st, "/v/a", facts(tc.facts))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || id != tc.wantID || label == "" {
				t.Fatalf("got (%q, %q, %v), want id %q", id, label, err, tc.wantID)
			}
			if tc.wantWarn == "" && len(warns) != 0 || tc.wantWarn != "" && !strings.Contains(strings.Join(warns, ";"), tc.wantWarn) {
				t.Errorf("warnings = %v, want one containing %q", warns, tc.wantWarn)
			}
		})
	}
}

// ResolveVaultAdopt runs the FULL open-time gate first: an entry set that is fine
// alone is refused when vault_path disagrees with the default entry, and so is an
// invalid entry set. An id is never taken from a registry the resolver would refuse.
func TestResolveVaultAdopt_RunsTheFullRegistryGate(t *testing.T) {
	h := newRegHost(t)
	a := h.vault("a", "a", true)
	b := h.vault("b", "b", true)
	idA := vaultID(t, a)
	dropID(t, a)

	good := "vault_path = \"" + a + "\"\n\n" + regEntry("a", a, idA, "default") + regEntry("b", b, vaultID(t, b))
	h.writeConfig(good)
	if _, err := ResolveVaultAdopt(a, VaultIdentityRequest{}); err != nil {
		t.Fatalf("a valid registry was refused: %v", err)
	}

	// vault_path names ANOTHER vault than the default entry: every entry is valid on its own.
	h.writeConfig("vault_path = \"" + b + "\"\n\n" + regEntry("a", a, idA, "default") + regEntry("b", b, vaultID(t, b)))
	if _, err := ResolveVaultAdopt(a, VaultIdentityRequest{}); err == nil || !strings.Contains(err.Error(), "vault_path") {
		t.Errorf("a vault_path that disagrees with the default entry was not refused: %v", err)
	}
	// Two default entries: an invalid entry set.
	h.writeConfig("vault_path = \"" + a + "\"\n\n" + regEntry("a", a, idA, "default") + regEntry("b", b, vaultID(t, b), "default"))
	if _, err := ResolveVaultAdopt(a, VaultIdentityRequest{}); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Errorf("an invalid registry was not refused: %v", err)
	}
	// No [vaults] table at all.
	h.writeConfig("vault_path = \"" + a + "\"\n")
	if _, err := ResolveVaultAdopt(a, VaultIdentityRequest{}); err == nil || !strings.Contains(err.Error(), "no [vaults] entries") {
		t.Errorf("a host with no registry was not refused: %v", err)
	}
}

// The name: taken from the manifest when it has one, required when it has none,
// never renamed.
func TestAdopt_NamePolicy(t *testing.T) {
	t.Run("inherited", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		req, err := ResolveVaultAdopt(f.Dir, VaultIdentityRequest{})
		if err != nil || req.Name != "personal" {
			t.Fatalf("name %q, err %v, want the manifest's name", req.Name, err)
		}
	})
	t.Run("required when the manifest has none", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true, noName: true}, "origin")
		if plan := f.plan(t, VaultIdentityRequest{}); !strings.Contains(strings.Join(plan.Refusals, ";"), "--name is required") {
			t.Errorf("refusals = %v", plan.Refusals)
		}
		res, err := f.adopt(t, VaultIdentityRequest{Name: "quantum"})
		if err != nil || manifestOf(t, f.Dir).Name != "quantum" || res.ID != f.id {
			t.Fatalf("adopt with --name: %v, manifest %+v", err, manifestOf(t, f.Dir))
		}
	})
	t.Run("never renamed", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		plan := f.plan(t, VaultIdentityRequest{Name: "other-name"})
		if !strings.Contains(strings.Join(plan.Refusals, ";"), "never renames") {
			t.Errorf("refusals = %v", plan.Refusals)
		}
	})
}

// The digest binds the id the registry caches, and a backfill digest does not move.
func TestAdopt_DigestBindsTheCacheAndBackfillDigestsAreUnchanged(t *testing.T) {
	base := func() *VaultIdentityPlan { return &VaultIdentityPlan{Head: "h", Name: "n", Branch: "b"} }
	tips := []string{"origin=t"}
	// Pinned: the byte layout every backfill digest has had since R1.
	if got := identityDigest(base(), []byte("m"), tips, nil, false); got != "v1:836bcdbebf22540f" {
		t.Errorf("a backfill digest moved: %s", got)
	}
	a, b := base(), base()
	a.AdoptID, b.AdoptID = surface.NewVaultID(), surface.NewVaultID()
	da, db := identityDigest(a, []byte("m"), tips, nil, false), identityDigest(b, []byte("m"), tips, nil, false)
	if da == db || da == identityDigest(base(), []byte("m"), tips, nil, false) {
		t.Errorf("the adopt id is not bound by the digest: %s %s", da, db)
	}
}

func TestAdopt_RegistryEditBetweenDryRunAndRunIsRefused(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
	plan := f.plan(t, VaultIdentityRequest{})
	if len(plan.Refusals) != 0 {
		t.Fatalf("refusals: %v", plan.Refusals)
	}
	f.writeRegistry(surface.NewVaultID()) // the cache changed after the dry run
	before := f.refs(t)
	areq, err := ResolveVaultAdopt(f.Dir, VaultIdentityRequest{Expect: plan.Digest})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BackfillVaultIdentity(f.Dir, areq); err == nil {
		t.Fatal("the run went through with the dry run's digest after the cache changed")
	}
	if after := f.refs(t); !mapsEqual(before, after) || manifestOf(t, f.Dir).ID != "" {
		t.Error("the vault changed")
	}
}

// F3: the history evidence, with accurate semantics and fail-closed incomplete history.
func TestVaultIDHistory(t *testing.T) {
	t.Run("complete history names the introduction and the drop", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		intro, dropped, err := vaultIDHistory(f.Dir, f.id)
		if err != nil {
			t.Fatal(err)
		}
		if want := gitRun(t, f.Dir, "rev-parse", "HEAD"); dropped != want {
			t.Errorf("dropped = %s, want the drop commit %s (the newest -S hit is the DELETION)", dropped, want)
		}
		if want := gitRun(t, f.Dir, "rev-parse", "HEAD~1"); intro != want {
			t.Errorf("introduced = %s, want %s", intro, want)
		}
		if plan := f.plan(t, VaultIdentityRequest{}); !strings.Contains(plan.AdoptSeen, "introduced in") || !strings.Contains(plan.AdoptSeen, "dropped by") {
			t.Errorf("the plan does not show the evidence: %q", plan.AdoptSeen)
		}
	})
	t.Run("an id that never lived here is refused", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		f.writeRegistry(surface.NewVaultID()) // cached for another vault entirely
		plan := f.plan(t, VaultIdentityRequest{})
		if !strings.Contains(strings.Join(plan.Refusals, ";"), "never appears") {
			t.Errorf("refusals = %v", plan.Refusals)
		}
		if _, err := f.adopt(t, VaultIdentityRequest{}); err == nil {
			t.Error("an id with no history in this vault was adopted")
		}
	})
	t.Run("a shallow clone that cannot show the id is refused with the remedy", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		clone := filepath.Join(t.TempDir(), "shallow")
		gitRun(t, filepath.Dir(clone), "clone", "-q", "--depth", "1", "-b", "main", fileURL(f.Bares["origin"]), clone)
		_, _, err := vaultIDHistory(clone, f.id)
		if err == nil || !strings.Contains(err.Error(), "shallow") || !strings.Contains(err.Error(), "--unshallow") {
			t.Fatalf("err = %v, want the shallow refusal naming --unshallow", err)
		}
	})
	t.Run("a shallow clone that DOES show the id is accepted", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		clone := filepath.Join(t.TempDir(), "shallow2")
		gitRun(t, filepath.Dir(clone), "clone", "-q", "--depth", "2", "-b", "main", fileURL(f.Bares["origin"]), clone)
		if _, _, err := vaultIDHistory(clone, f.id); err != nil {
			t.Fatalf("an occurrence inside the shallow window is affirmative evidence, got %v", err)
		}
	})
	t.Run("a promisor clone is refused and fetches nothing", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		gitRun(t, f.Bares["origin"], "config", "uploadpack.allowFilter", "true")
		gitRun(t, f.Bares["origin"], "config", "uploadpack.allowAnySHA1InWant", "true")
		clone := filepath.Join(t.TempDir(), "partial")
		gitRun(t, filepath.Dir(clone), "clone", "-q", "--filter=blob:none", "-b", "main", fileURL(f.Bares["origin"]), clone)
		if partial, err := vaultIsPartialClone(clone); err != nil || !partial {
			t.Fatalf("the fixture is not a partial clone: %v, %v", partial, err)
		}
		before := gitRun(t, clone, "count-objects", "-v")
		_, _, err := vaultIDHistory(clone, f.id)
		if err == nil {
			t.Fatal("an incomplete (partial-clone) history was accepted as proof")
		}
		if after := gitRun(t, clone, "count-objects", "-v"); after != before {
			t.Errorf("the history walk fetched objects into the vault:\n%s\n->\n%s", before, after)
		}
		if _, serr := os.Stat(filepath.Join(clone, ".git", "FETCH_HEAD")); serr == nil {
			// A clone may leave FETCH_HEAD; what matters is that the walk did not change it.
			t.Log("FETCH_HEAD exists from the clone itself")
		}
	})
}

// D1 (codex delta pass): on a git that cannot be told to leave missing objects
// alone (< 2.45), a partial clone is refused BEFORE the walk; a complete clone is
// not affected by the version.
func TestVaultIDHistory_RefusesAPartialCloneOnAnOldGit(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
	gitRun(t, f.Dir, "config", "remote.origin.promisor", "true") // makes the vault a promisor clone

	probe := func(out string, err error) {
		old := gitVersionProbe
		gitVersionProbe = func(string) (string, error) { return out, err }
		t.Cleanup(func() { gitVersionProbe = old })
	}
	for _, tc := range []struct {
		name string
		out  string
		err  error
	}{
		{"2.44", "git version 2.44.0", nil},
		{"2.39", "git version 2.39.5 (Apple Git-154)", nil},
		{"unreadable version", "", errors.New("exec: git: not found")},
		{"unparsable version", "git version unknown", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe(tc.out, tc.err)
			_, _, err := vaultIDHistory(f.Dir, f.id)
			if err == nil || !strings.Contains(err.Error(), "older than 2.45") {
				t.Fatalf("err = %v, want the unsupported-git refusal", err)
			}
		})
	}
	t.Run("2.45 and later is allowed to walk", func(t *testing.T) {
		probe("git version 2.45.0", nil)
		if _, _, err := vaultIDHistory(f.Dir, f.id); err != nil {
			t.Fatalf("a supported git was refused: %v", err)
		}
	})
	t.Run("a complete clone is never refused for its git version", func(t *testing.T) {
		g := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		probe("git version 2.30.0", nil)
		if _, _, err := vaultIDHistory(g.Dir, g.id); err != nil {
			t.Fatalf("a complete clone was refused on an old git: %v", err)
		}
	})
}

// The wiring of the inherited safeguards (the mechanisms are tested with the backfill).
func TestAdopt_InheritedSafeguards(t *testing.T) {
	t.Run("a symlinked Audits is refused before any write", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{}, "origin")
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(f.Dir, "Audits")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		gitRun(t, f.Dir, "add", "-f", "Audits")
		gitRun(t, f.Dir, "commit", "-q", "-m", "a symlinked Audits")
		gitRun(t, f.Dir, "push", "-q", "origin", "main")
		before, listing := f.refs(t), dirListing(t, outside)
		if _, err := f.adopt(t, VaultIdentityRequest{}); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("err = %v, want the symbolic-link refusal", err)
		}
		if after := f.refs(t); !mapsEqual(before, after) || dirListing(t, outside) != listing || markerFound(t, f.Dir) {
			t.Error("a write, a commit or a marker followed a refused adopt")
		}
	})
	t.Run("the first remote refusing the push rolls the run back", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
		before := f.refs(t)
		withPush(t, func(string, string, string, string) error { return errors.New("remote: rejected") })
		if _, err := f.adopt(t, VaultIdentityRequest{}); err == nil {
			t.Fatal("a refused publish succeeded")
		}
		if after := f.refs(t); !mapsEqual(before, after) || markerFound(t, f.Dir) || manifestOf(t, f.Dir).ID != "" {
			t.Errorf("not rolled back: refs %v -> %v", before, after)
		}
	})
	t.Run("a later remote failing keeps the marker, and the same command resumes", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin", "github")
		withPush(t, func(vp, r, sha, b string) error {
			if r == "github" {
				return errors.New("ssh: connect to host github.com port 22: Connection timed out")
			}
			return realPush(vp, r, sha, b)
		})
		_, err := f.adopt(t, VaultIdentityRequest{})
		var pe *PublishError
		if !errors.As(err, &pe) || !markerFound(t, f.Dir) {
			t.Fatalf("err = %v, marker %v", err, markerFound(t, f.Dir))
		}
		m, _, _ := readLifecycleMarker(f.Dir)
		if m.Command != identityAdoptCommand || !strings.Contains(m.Rerun, "vault register") || !strings.Contains(m.Rerun, "--adopt-id") {
			t.Errorf("marker %+v: want the adopt command and an adopt Rerun line", m)
		}
		withPush(t, realPush)
		areq, rerr := ResolveVaultAdopt(f.Dir, VaultIdentityRequest{})
		if rerr != nil {
			t.Fatal(rerr)
		}
		res, err := BackfillVaultIdentity(f.Dir, areq)
		if err != nil || res.Redo != RedoPublished {
			t.Fatalf("redo: %+v, %v", res, err)
		}
		if got := gitRun(t, f.Bares["github"], "rev-parse", "main"); got != f.head(t) || markerFound(t, f.Dir) {
			t.Error("the redo did not publish the same commit to github")
		}
		if manifestOf(t, f.Dir).ID != f.id {
			t.Error("the redo changed the id")
		}
	})
}

// F1, both directions: a pending marker of the OTHER command is refused before any
// redo or push, so an adopt can never publish a backfill's minted id (and the
// reverse). Every remote ref, HEAD and the marker are unchanged by the refusal.
func TestAdopt_CrossModeMarkerRedoIsRefused(t *testing.T) {
	failGithub := func(t *testing.T) {
		withPush(t, func(vp, r, sha, b string) error {
			if r == "github" {
				return errors.New("ssh: connect to host github.com port 22: Connection timed out")
			}
			return realPush(vp, r, sha, b)
		})
	}
	markerOf := func(t *testing.T, dir string) lifecycleMarker {
		m, found, err := readLifecycleMarker(dir)
		if !found || err != nil {
			t.Fatalf("marker: found %v, err %v", found, err)
		}
		return m
	}

	t.Run("a pending BACKFILL is not redone by an adopt", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin", "github")
		failGithub(t)
		// A backfill of the lost-id vault mints a NEW id Y; the second remote fails.
		// The backfill guard would refuse this over the cached id, so the registry is
		// taken away for the interrupted run and put back for the adopt.
		_ = os.Remove(f.cfg)
		if _, err := backfill(t, f.Dir, VaultIdentityRequest{Name: "personal"}); err == nil {
			t.Fatal("the interrupted backfill reported success")
		}
		minted := manifestOf(t, f.Dir).ID
		if minted == "" || minted == f.id {
			t.Fatalf("the backfill minted %q", minted)
		}
		f.writeRegistry(f.id)
		markerBefore, refsBefore := markerOf(t, f.Dir), f.refs(t)
		withPush(t, realPush) // a redo WOULD succeed: only the provenance check stands in the way

		areq, err := ResolveVaultAdopt(f.Dir, VaultIdentityRequest{Expect: "v1:0000000000000000"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = BackfillVaultIdentity(f.Dir, areq)
		if !errors.Is(err, ErrLifecyclePending) {
			t.Fatalf("err = %v, want the pending-marker refusal", err)
		}
		if after := f.refs(t); !mapsEqual(refsBefore, after) {
			t.Errorf("a remote or HEAD moved: %v -> %v", refsBefore, after)
		}
		if !reflect.DeepEqual(markerOf(t, f.Dir), markerBefore) || manifestOf(t, f.Dir).ID != minted {
			t.Error("the marker or the manifest changed")
		}
	})

	t.Run("a pending ADOPT is not redone by a backfill", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin", "github")
		failGithub(t)
		if _, err := f.adopt(t, VaultIdentityRequest{}); err == nil {
			t.Fatal("the interrupted adopt reported success")
		}
		markerBefore, refsBefore := markerOf(t, f.Dir), f.refs(t)
		withPush(t, realPush)
		_, err := BackfillVaultIdentity(f.Dir, VaultIdentityRequest{Name: "personal", Expect: "v1:0000000000000000"})
		if !errors.Is(err, ErrLifecyclePending) {
			t.Fatalf("err = %v, want the pending-marker refusal", err)
		}
		if after := f.refs(t); !mapsEqual(refsBefore, after) || !reflect.DeepEqual(markerOf(t, f.Dir), markerBefore) {
			t.Errorf("a remote, HEAD or the marker changed: %v -> %v", refsBefore, after)
		}
	})

	t.Run("a pending ADOPT whose id the registry no longer caches is not pushed", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin", "github")
		failGithub(t)
		if _, err := f.adopt(t, VaultIdentityRequest{}); err == nil {
			t.Fatal("the interrupted adopt reported success")
		}
		markerBefore, refsBefore := markerOf(t, f.Dir), f.refs(t)
		withPush(t, realPush)
		f.writeRegistry(surface.NewVaultID()) // the registry changed since the interrupted run
		areq, err := ResolveVaultAdopt(f.Dir, VaultIdentityRequest{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = BackfillVaultIdentity(f.Dir, areq)
		if err == nil || !strings.Contains(err.Error(), "nothing was pushed") {
			t.Fatalf("err = %v, want the id-mismatch refusal before any push", err)
		}
		if after := f.refs(t); !mapsEqual(refsBefore, after) || !reflect.DeepEqual(markerOf(t, f.Dir), markerBefore) {
			t.Errorf("a remote, HEAD or the marker changed: %v -> %v", refsBefore, after)
		}
	})

	t.Run("vp init does not redo a pending adopt", func(t *testing.T) {
		f := newAdoptFx(t, adoptOpts{stamp: true}, "origin", "github")
		failGithub(t)
		if _, err := f.adopt(t, VaultIdentityRequest{}); err == nil {
			t.Fatal("the interrupted adopt reported success")
		}
		refsBefore := f.refs(t)
		withPush(t, realPush)
		p, err := PreflightVaultIdentity(f.Dir, "personal")
		if err != nil {
			t.Fatal(err)
		}
		if p.State == IdentityRecover || !p.Blocked() {
			t.Errorf("init's preflight over a pending adopt: state %q, blocked %v: it must refuse, not redo", p.State, p.Blocked())
		}
		if after := f.refs(t); !mapsEqual(refsBefore, after) {
			t.Error("the preflight moved a ref")
		}
	})
}

// The history evidence must be an ASSIGNMENT of the id. `git log -S` also hits a
// comment, another key's value, or a longer token that contains the id, so each of
// those, as the only occurrence in the manifest's history, is refused; the plan and
// the real run both refuse and nothing is written.
func TestVaultIDHistory_AnOccurrenceThatIsNotTheIDFieldIsNotEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		with func(id string) string // the manifest that holds the occurrence
	}{
		{"a comment", func(id string) string { return "format = 2\nname = \"personal\"\n# note " + id + "\n" }},
		{"a foreign key", func(id string) string { return "format = 2\nname = \"personal\"\nparent = \"" + id + "\"\n" }},
		{"a substring of a longer token", func(id string) string {
			return "format = 2\nname = \"personal\"\nnote = \"x" + id + "y\"\n"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := identityVault(t, "origin")
			id := surface.NewVaultID()
			publish := func(msg string) {
				gitRun(t, v.Dir, "add", "-f", "-A")
				gitRun(t, v.Dir, "commit", "-q", "-m", msg)
				gitRun(t, v.Dir, "push", "-q", "origin", "main")
			}
			if err := surface.WriteStamp(filepath.Join(v.Dir, "Audits"), surface.MCPSurfaceVersion, ""); err != nil {
				t.Fatal(err)
			}
			writeFile(t, v.Dir, ".vibe-palace/vault.toml", tc.with(id))
			publish("the id is mentioned")
			writeFile(t, v.Dir, ".vibe-palace/vault.toml", "format = 2\nname = \"personal\"\n")
			publish("the mention is removed")
			cfg, err := VaultConfigFilePath()
			if err != nil {
				t.Fatal(err)
			}
			f := &adoptFx{lcVault: v, id: id, cfg: cfg}
			f.writeRegistry(id)

			if _, _, err := vaultIDHistory(f.Dir, id); err == nil || !strings.Contains(err.Error(), "not as the manifest's id") {
				t.Fatalf("vaultIDHistory err = %v, want the not-an-assignment refusal", err)
			}
			if plan := f.plan(t, VaultIdentityRequest{}); len(plan.Refusals) == 0 || plan.AdoptSeen != "" {
				t.Errorf("the plan accepted the occurrence: refusals=%v seen=%q", plan.Refusals, plan.AdoptSeen)
			}
			refs := f.refs(t)
			if _, err := f.adopt(t, VaultIdentityRequest{}); err == nil {
				t.Error("the adopt wrote an id that the vault never assigned")
			}
			if got := manifestOf(t, f.Dir).ID; got != "" {
				t.Errorf("the manifest now holds id %q", got)
			}
			for k, v := range f.refs(t) {
				if refs[k] != v {
					t.Errorf("ref %s moved", k)
				}
			}
		})
	}
}
