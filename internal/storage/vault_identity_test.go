// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// ADR-018 Decisions 1 and 2, the storage half: the backfill orchestration
// (`vp vault id --backfill`), the regenerate rule, the born-vault predicate and
// the identity `vp vault init` mints. The surface-before-id ordering itself is
// proved in package surface (it needs the unexported checkCompatibleAs).

// identityVault is a vault-shaped repo with a format-2 manifest and no id,
// published to the named remotes.
func identityVault(t *testing.T, remotes ...string) *lcVault {
	t.Helper()
	initEnv(t)
	v := newLCVault(t, remotes...)
	// The canonical .gitignore, as every real vault has: it ignores the advisory
	// lock sidecars the backfill's own lock creates.
	if err := ReconcileVaultGitignore(v.Dir); err != nil {
		t.Fatal(err)
	}
	writeFile(t, v.Dir, ".vibe-palace/vault.toml", "format = 2\n")
	gitRun(t, v.Dir, "add", "-f", ".gitignore", ".vibe-palace/vault.toml")
	gitRun(t, v.Dir, "commit", "-q", "-m", "manifest, no id yet")
	for _, r := range remotes {
		gitRun(t, v.Dir, "push", "-q", r, "main")
	}
	return v
}

// backfill plans, then runs the backfill bound to the plan's digest, as the CLI
// requires of a real run (a refusal in the plan surfaces from the run itself).
func backfill(t *testing.T, root string, req VaultIdentityRequest) (*VaultIdentityResult, error) {
	t.Helper()
	pr := req
	pr.DryRun, pr.Expect = true, ""
	plan, err := PlanVaultIdentity(root, pr)
	if err != nil {
		return nil, err
	}
	if len(plan.Refusals) == 0 {
		req.Expect = plan.Digest
	}
	return BackfillVaultIdentity(root, req)
}

func commitFiles(t *testing.T, dir, sha string) []string {
	t.Helper()
	out := gitRun(t, dir, "diff-tree", "--no-commit-id", "--name-only", "-r", sha)
	files := strings.Fields(out)
	slices.Sort(files)
	return files
}

func manifestOf(t *testing.T, root string) surface.VaultManifest {
	t.Helper()
	m, err := surface.ReadVaultManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The backfill writes the stamp and the id in ONE commit of exactly those two
// files and publishes it to every remote.
func TestBackfillVaultIdentity_StampThenIDInOnePublishedCommit(t *testing.T) {
	v := identityVault(t, "origin", "github")
	parent := v.head(t)

	res, err := backfill(t, v.Dir, VaultIdentityRequest{Name: "personal"})
	if err != nil {
		t.Fatalf("BackfillVaultIdentity: %v", err)
	}
	if res.Commit == "" || res.Commit != v.head(t) {
		t.Fatalf("commit %q, HEAD %q", res.Commit, v.head(t))
	}
	if got := gitRun(t, v.Dir, "rev-parse", res.Commit+"^"); got != parent {
		t.Errorf("the backfill is not ONE commit on %s: parent %s", parent, got)
	}
	want := []string{".vibe-palace/vault.toml", "Audits/.surface"}
	if got := commitFiles(t, v.Dir, res.Commit); !slices.Equal(got, want) {
		t.Errorf("commit holds %q, want exactly %q", got, want)
	}
	m := manifestOf(t, v.Dir)
	if surface.ValidateVaultID(m.ID) != nil || m.Name != "personal" || m.Format != 2 || m.ID != res.ID {
		t.Errorf("manifest after the backfill: %+v (result id %s)", m, res.ID)
	}
	st, err := surface.ReadStamp(filepath.Join(v.Dir, "Audits"))
	if err != nil || st.Surface != surface.MCPSurfaceVersion {
		t.Errorf("Audits/.surface = %+v, %v; want surface %d", st, err, surface.MCPSurfaceVersion)
	}
	for _, r := range v.Remotes {
		if got := gitRun(t, v.Bares[r], "rev-parse", "main"); got != res.Commit {
			t.Errorf("remote %s is at %s, want the backfill commit %s", r, got, res.Commit)
		}
	}
	if markerFound(t, v.Dir) {
		t.Error("the lifecycle marker was left behind")
	}
	if len(res.Undo) == 0 {
		t.Error("no undo lines printed")
	}
	if dirty := gitRun(t, v.Dir, "status", "--porcelain"); dirty != "" {
		t.Errorf("the vault is dirty after the backfill:\n%s", dirty)
	}
}

func TestBackfillVaultIdentity_Refusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, v *lcVault)
		req   VaultIdentityRequest
		want  string
	}{
		{"no name", nil, VaultIdentityRequest{}, "--name is required"},
		{"invalid name", nil, VaultIdentityRequest{Name: "Not A Slug"}, "vault name"},
		{"dirty vault", func(t *testing.T, v *lcVault) { writeFile(t, v.Dir, "stray.md", "x\n") },
			VaultIdentityRequest{Name: "personal"}, "uncommitted changes"},
		{"HEAD behind the remote", func(t *testing.T, v *lcVault) {
			pushFromOtherHost(t, v.Bares["origin"], "Projects/p/other.md", "ahead\n")
		}, VaultIdentityRequest{Name: "personal"}, "pull or push first"},
		{"already has an id", func(t *testing.T, v *lcVault) {
			writeFile(t, v.Dir, ".vibe-palace/vault.toml", "format = 2\nid = \""+surface.NewVaultID()+"\"\n")
			gitRun(t, v.Dir, "add", "-f", ".vibe-palace/vault.toml")
			gitRun(t, v.Dir, "commit", "-q", "-m", "has an id")
			gitRun(t, v.Dir, "push", "-q", "origin", "main")
		}, VaultIdentityRequest{Name: "personal"}, "already carries the vault id"},
		{"another run's marker is pending", func(t *testing.T, v *lcVault) {
			h := v.lock(t)
			_ = v.lifecycleCommit(t, h, "run-other")
			gitRun(t, v.Dir, "push", "-q", "origin", "main")
			_ = h.Release()
		}, VaultIdentityRequest{Name: "personal"}, "stopped after commit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := identityVault(t, "origin")
			if tc.setup != nil {
				tc.setup(t, v)
			}
			headBefore, manifestBefore := v.head(t), manifestOf(t, v.Dir)
			_, err := BackfillVaultIdentity(v.Dir, tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if v.head(t) != headBefore {
				t.Error("a refused backfill committed")
			}
			if _, serr := os.Stat(filepath.Join(v.Dir, "Audits", ".surface")); serr == nil {
				t.Error("a refused backfill wrote the stamp")
			}
			if m := manifestOf(t, v.Dir); m.ID != manifestBefore.ID {
				t.Errorf("a refused backfill changed the id: %q -> %q", manifestBefore.ID, m.ID)
			}
		})
	}
}

// A dry run writes nothing, prints a digest, and the real run binds to it.
func TestPlanVaultIdentity_DigestBindsTheRun(t *testing.T) {
	v := identityVault(t, "origin")
	headBefore := v.head(t)
	plan, err := PlanVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if err != nil || len(plan.Refusals) != 0 {
		t.Fatalf("plan: %v, refusals %v", err, plan.Refusals)
	}
	if !strings.HasPrefix(plan.Digest, "v1:") || !strings.Contains(plan.Command, "--expect "+plan.Digest) {
		t.Errorf("digest %q, command %q", plan.Digest, plan.Command)
	}
	if v.head(t) != headBefore || gitRun(t, v.Dir, "status", "--porcelain") != "" {
		t.Error("a dry run wrote to the vault")
	}
	if _, err := BackfillVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", Expect: "v1:0000000000000000"}); err == nil ||
		!strings.Contains(err.Error(), "digest") {
		t.Errorf("a wrong --expect was accepted: %v", err)
	}
	if v.head(t) != headBefore {
		t.Error("a wrong --expect still committed")
	}
	if _, err := BackfillVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", Expect: plan.Digest}); err != nil {
		t.Errorf("the dry run's digest was refused: %v", err)
	}
}

// A failed stamp write leaves the manifest untouched, restores the vault and
// clears the marker.
func TestBackfillVaultIdentity_FailedStampRollsBack(t *testing.T) {
	initEnv(t)
	v := newLCVault(t, "origin")
	if err := ReconcileVaultGitignore(v.Dir); err != nil {
		t.Fatal(err)
	}
	writeFile(t, v.Dir, ".vibe-palace/vault.toml", "format = 2\n")
	// Audits is a tracked regular file, so the stamp directory cannot be made.
	writeFile(t, v.Dir, "Audits", "not a directory\n")
	gitRun(t, v.Dir, "add", "-f", ".gitignore", ".vibe-palace/vault.toml", "Audits")
	gitRun(t, v.Dir, "commit", "-q", "-m", "manifest and a blocking Audits file")
	gitRun(t, v.Dir, "push", "-q", "origin", "main")
	headBefore := v.head(t)

	_, err := backfill(t, v.Dir, VaultIdentityRequest{Name: "personal"})
	if err == nil || !strings.Contains(err.Error(), "id was not written") {
		t.Fatalf("err = %v, want the stamp failure", err)
	}
	if m := manifestOf(t, v.Dir); m.ID != "" || m.Name != "" {
		t.Errorf("the manifest changed after a failed stamp: %+v", m)
	}
	if v.head(t) != headBefore || markerFound(t, v.Dir) {
		t.Error("HEAD moved or the marker was left after a failed stamp")
	}
	if dirty := gitRun(t, v.Dir, "status", "--porcelain"); dirty != "" {
		t.Errorf("the vault is dirty after the rollback:\n%s", dirty)
	}
}

// A vault with no remote gets the commit locally, so the backfill can be
// rehearsed on a remote-stripped copy.
func TestBackfillVaultIdentity_NoRemoteCommitsLocally(t *testing.T) {
	v := identityVault(t)
	res, err := backfill(t, v.Dir, VaultIdentityRequest{Name: "rehearsal", Rehearsal: true})
	if err != nil {
		t.Fatalf("BackfillVaultIdentity: %v", err)
	}
	if res.Commit != v.head(t) || manifestOf(t, v.Dir).Name != "rehearsal" || markerFound(t, v.Dir) {
		t.Errorf("result %+v, head %s", res, v.head(t))
	}
}

// When the first remote refuses the commit, the run is rolled back: both files
// are restored and the marker cleared.
func TestBackfillVaultIdentity_FirstRemoteRefusesRollsBack(t *testing.T) {
	v := identityVault(t, "origin")
	headBefore := v.head(t)
	withPush(t, func(string, string, string, string) error { return errors.New("remote: rejected") })

	_, err := backfill(t, v.Dir, VaultIdentityRequest{Name: "personal"})
	if err == nil {
		t.Fatal("a refused publish succeeded")
	}
	if v.head(t) != headBefore || markerFound(t, v.Dir) {
		t.Errorf("HEAD %s (want %s) or marker left after a refused publish", v.head(t), headBefore)
	}
	if m := manifestOf(t, v.Dir); m.ID != "" {
		t.Errorf("the id survived a rolled-back backfill: %+v", m)
	}
	if _, serr := os.Stat(filepath.Join(v.Dir, "Audits", ".surface")); serr == nil {
		t.Error("the stamp survived a rolled-back backfill")
	}
}

// A later remote that fails on transport leaves the commit and the marker; the
// same command then finishes the publish and does not mint a second id.
func TestBackfillVaultIdentity_ResumesAfterALaterRemoteFails(t *testing.T) {
	v := identityVault(t, "origin", "github")
	withPush(t, func(vp, r, sha, b string) error {
		if r == "github" {
			return errors.New("ssh: connect to host github.com port 22: Connection timed out")
		}
		return realPush(vp, r, sha, b)
	})
	_, err := backfill(t, v.Dir, VaultIdentityRequest{Name: "personal"})
	var pe *PublishError
	if !errors.As(err, &pe) || pe.Kind != PublishTransport {
		t.Fatalf("err = %v, want a transport PublishError", err)
	}
	first := manifestOf(t, v.Dir).ID
	if first == "" || !markerFound(t, v.Dir) {
		t.Fatalf("after the transport failure: id %q, marker %v", first, markerFound(t, v.Dir))
	}

	withPush(t, realPush)
	res, err := BackfillVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal"})
	if err != nil || res.Redo != RedoPublished {
		t.Fatalf("redo: %+v, %v", res, err)
	}
	if got := manifestOf(t, v.Dir).ID; got != first {
		t.Errorf("a second id was minted on the redo: %q then %q", first, got)
	}
	if gitRun(t, v.Bares["github"], "rev-parse", "main") != v.head(t) || markerFound(t, v.Dir) {
		t.Error("the redo did not publish the same commit to github")
	}
}

// The remote-tip decision, driven through its two inputs. A read error or a
// failed fetch REFUSES; it is never read as "no id".
func TestCheckSnapshotHasNoIdentity(t *testing.T) {
	id := surface.NewVaultID()
	fetchOK := func(string, []string) error { return nil }
	read := func(content string, found bool, err error) func(string, string) (string, bool, error) {
		return func(string, string) (string, bool, error) { return content, found, err }
	}
	cases := []struct {
		name    string
		fetch   func(string, []string) error
		read    func(string, string) (string, bool, error)
		wantErr string // "" means it admits
	}{
		{"manifest without an id", fetchOK, read("format = 2\n", true, nil), ""},
		{"no manifest at the tip", fetchOK, read("", false, nil), ""},
		{"manifest with an id", fetchOK, read("format = 2\nid = \""+id+"\"\n", true, nil), "already carries the vault id"},
		{"read error (found, blob missing)", fetchOK, read("", true, errors.New("is not in the snapshot")), "cannot read its manifest"},
		{"fetch error", func(string, []string) error { return errors.New("network down") }, read("format = 2\n", true, nil), "cannot fetch its manifest"},
		{"unparsable manifest", fetchOK, read("format = = =\n", true, nil), "cannot be parsed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSnapshotHasNoIdentity(tc.fetch, tc.read, "0123456789abcdef", "origin")
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("admitted case refused: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("err = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

// The blobless case, on a real snapshot: reading the manifest WITHOUT the blob
// fetch is an error that names the file, and the decision refuses on it. A
// dropped fetchBlobs therefore can never read as success.
func TestCheckSnapshotHasNoIdentity_BloblessWithoutFetchRefuses(t *testing.T) {
	f, _ := newBulkCopyFix(t, 1)
	requireNoLazyFetchSupport(t, f)
	s := bloblessSnapshot(t, f)

	noFetch := func(string, []string) error { return nil } // the fetch a regression would drop
	err := checkSnapshotHasNoIdentity(noFetch, s.readFile, s.Tip, "origin")
	if err == nil || !strings.Contains(err.Error(), "cannot read its manifest") || !strings.Contains(err.Error(), vaultManifestRel) {
		t.Fatalf("a blobless read without fetchBlobs must refuse, naming the manifest; got %v", err)
	}
	// With the real fetch the same snapshot is readable, and the fixture's
	// manifest has no id, so it admits.
	if err := checkSnapshotHasNoIdentity(s.fetchBlobs, s.readFile, s.Tip, "origin"); err != nil {
		t.Errorf("with fetchBlobs the manifest is readable and has no id, got %v", err)
	}
}

func TestRegenerateVaultIdentity(t *testing.T) {
	// With a remote: refused, nothing changes.
	v := identityVault(t, "origin")
	id := surface.NewVaultID()
	if err := surface.WriteVaultManifest(v.Dir, surface.VaultManifest{Format: 2, ID: id, Name: "personal"}); err != nil {
		t.Fatal(err)
	}
	if _, err := RegenerateVaultIdentity(v.Dir); err == nil || !strings.Contains(err.Error(), "with a remote") {
		t.Fatalf("regenerate with a remote: err = %v, want a refusal", err)
	}
	if manifestOf(t, v.Dir).ID != id {
		t.Error("a refused regenerate changed the id")
	}
	// A remote-stripped copy: allowed, the id changes, the name stays.
	gitRun(t, v.Dir, "remote", "remove", "origin")
	fresh, err := RegenerateVaultIdentity(v.Dir)
	if err != nil || fresh == id || surface.ValidateVaultID(fresh) != nil {
		t.Fatalf("regenerate on a stripped copy = %q, %v (old %q)", fresh, err, id)
	}
	if m := manifestOf(t, v.Dir); m.ID != fresh || m.Name != "personal" {
		t.Errorf("manifest after regenerate: %+v", m)
	}
}

// F6: the single born-current predicate, one row per clause.
func TestBornCurrentManifest(t *testing.T) {
	good := func() string {
		return "format = 2\nid = \"" + surface.NewVaultID() + "\"\nname = \"personal\"\n"
	}
	v1, _ := uuid.NewUUID()
	v7, _ := uuid.NewV7()
	rows := []struct {
		name string
		text string
		want bool
	}{
		{"born with an identity", good(), true},
		{"wrong format", strings.Replace(good(), "format = 2", "format = 1", 1), false},
		{"authored_only set", good() + "authored_only = \"2026-10-02\"\n", false},
		{"no id", "format = 2\nname = \"personal\"\n", false},
		{"id is a v1 UUID", "format = 2\nid = \"" + v1.String() + "\"\nname = \"personal\"\n", false},
		{"id is a v7 UUID", "format = 2\nid = \"" + v7.String() + "\"\nname = \"personal\"\n", false},
		{"id is not a UUID", "format = 2\nid = \"abc\"\nname = \"personal\"\n", false},
		{"no name", "format = 2\nid = \"" + surface.NewVaultID() + "\"\n", false},
		{"invalid name", "format = 2\nid = \"" + surface.NewVaultID() + "\"\nname = \"Not A Slug\"\n", false},
		{"the old no-identity stamp", "format = 2\n", false},
		{"not TOML", "format = = =\n", false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			if got := bornCurrentManifest([]byte(r.text)); got != r.want {
				t.Errorf("bornCurrentManifest(%q) = %v, want %v", r.text, got, r.want)
			}
		})
	}
}

// isBornCurrentStamp's other two clauses: the file must be untracked, and the
// vault must have been created by this run.
func TestIsBornCurrentStamp_UntrackedAndCreatedHere(t *testing.T) {
	dir := initUnbornTestRepo(t)
	layBornVault(t, dir)
	if got, err := isBornCurrentStamp(dir, true); err != nil || !got {
		t.Fatalf("a born vault's stamp: got %v, %v; want true", got, err)
	}
	if got, err := isBornCurrentStamp(dir, false); err != nil || got {
		t.Errorf("createdVault=false: got %v, %v; want false", got, err)
	}
	gitRun(t, dir, "add", "-f", ".vibe-palace/vault.toml")
	if got, err := isBornCurrentStamp(dir, true); err != nil || got {
		t.Errorf("a tracked manifest: got %v, %v; want false", got, err)
	}
}

// `vp vault init` mints an id and a name; the name is the request's, else the
// directory's, and an invalid one is refused before anything is created.
func TestInitVault_MintsIdentity(t *testing.T) {
	initEnv(t)
	origin, github := twoEmptyRemotes(t)

	req := initReq(filepath.Join(t.TempDir(), "My Quantum Vault"), origin, github)
	rep, err := InitVault(context.Background(), req)
	if err != nil {
		t.Fatalf("InitVault: %v", err)
	}
	m := manifestOf(t, req.Path)
	if surface.ValidateVaultID(m.ID) != nil || m.Name != "my-quantum-vault" || m.Format != surface.RequiredDataFormat || m.AuthoredOnly == "" {
		t.Errorf("default name: manifest %+v", m)
	}
	if rep.ID != m.ID || rep.Name != m.Name {
		t.Errorf("report id/name %q/%q, manifest %q/%q", rep.ID, rep.Name, m.ID, m.Name)
	}

	origin2, github2 := twoEmptyRemotes(t)
	named := initReq(filepath.Join(t.TempDir(), "whatever"), origin2, github2)
	named.Name = "quantum"
	if _, err := InitVault(context.Background(), named); err != nil {
		t.Fatalf("InitVault with a name: %v", err)
	}
	if m := manifestOf(t, named.Path); m.Name != "quantum" || surface.ValidateVaultID(m.ID) != nil {
		t.Errorf("explicit name: manifest %+v", m)
	}

	origin3, github3 := twoEmptyRemotes(t)
	bad := initReq(filepath.Join(t.TempDir(), "never"), origin3, github3)
	bad.Name = "Not A Slug"
	if _, err := InitVault(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "vault name") {
		t.Errorf("an invalid name: err = %v", err)
	}
	if _, serr := os.Stat(bad.Path); serr == nil {
		t.Error("an invalid name still created the vault")
	}
	if got := initNameFlag("quantum"); got != " --vault-name quantum" {
		t.Errorf("initNameFlag = %q", got)
	}
}
