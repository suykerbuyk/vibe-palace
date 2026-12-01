// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// stampedIdentityVault is identityVault (a format-2 manifest, no id) already
// stamped at the identity floor surface and published: the vault `vp init` may
// back-fill.
func stampedIdentityVault(t *testing.T, surf int, remotes ...string) *lcVault {
	t.Helper()
	v := identityVault(t, remotes...)
	if surf > 0 {
		writeFile(t, v.Dir, "Audits/.surface", "surface = "+strconv.Itoa(surf)+"\n")
		gitRun(t, v.Dir, "add", "-f", "Audits/.surface")
		gitRun(t, v.Dir, "commit", "-q", "-m", "stamp")
		for _, r := range remotes {
			gitRun(t, v.Dir, "push", "-q", r, "main")
		}
	}
	return v
}

// vaultTreeState is everything a no-write step must leave alone: HEAD and the
// dirt (lock sidecars excluded).
func vaultTreeState(t *testing.T, dir string) string {
	t.Helper()
	dirt, err := VaultDirtExcludingLocks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return gitRun(t, dir, "rev-parse", "HEAD") + "|" + strings.Join(dirt, ",")
}

// The preflight's state table. Each arm writes nothing.
func TestPreflightVaultIdentity_States(t *testing.T) {
	t.Run("no vault", func(t *testing.T) {
		initEnv(t)
		p, err := PreflightVaultIdentity(filepath.Join(t.TempDir(), "new"), "")
		if err != nil || p.State != IdentityNoVault {
			t.Fatalf("%+v, %v", p, err)
		}
	})
	t.Run("below the floor is not eligible, not refused", func(t *testing.T) {
		for _, surf := range []int{0, 11} {
			v := stampedIdentityVault(t, surf, "origin")
			before := vaultTreeState(t, v.Dir)
			p, err := PreflightVaultIdentity(v.Dir, "personal")
			if err != nil || p.State != IdentityNotEligible || p.Blocked() {
				t.Fatalf("surface %d: %+v, %v", surf, p, err)
			}
			if !strings.Contains(p.Note, "vp vault id --backfill") {
				t.Errorf("the manual procedure is not named: %q", p.Note)
			}
			if vaultTreeState(t, v.Dir) != before {
				t.Errorf("surface %d: the preflight wrote", surf)
			}
		}
	})
	t.Run("eligible without --vault-name needs the name", func(t *testing.T) {
		v := stampedIdentityVault(t, 12, "origin")
		p, _ := PreflightVaultIdentity(v.Dir, "")
		if p.State != IdentityNeedsName || !p.Blocked() {
			t.Fatalf("%+v", p)
		}
	})
	t.Run("a name already in the manifest is NOT the answer", func(t *testing.T) {
		v := stampedIdentityVault(t, 12, "origin")
		writeFile(t, v.Dir, ".vibe-palace/vault.toml", "format = 2\nname = \"personal\"\n")
		gitRun(t, v.Dir, "add", "-f", ".vibe-palace/vault.toml")
		gitRun(t, v.Dir, "commit", "-q", "-m", "name, no id")
		gitRun(t, v.Dir, "push", "-q", "origin", "main")
		p, _ := PreflightVaultIdentity(v.Dir, "")
		if p.State != IdentityNeedsName {
			t.Fatalf("state %s, want needs-name even though the manifest holds a name", p.State)
		}
		if q, _ := PreflightVaultIdentity(v.Dir, "other"); q.State != IdentityRefused {
			t.Errorf("a different --vault-name must refuse, got %s", q.State)
		}
		if q, _ := PreflightVaultIdentity(v.Dir, "personal"); q.State != IdentityBackfill {
			t.Errorf("an equal --vault-name proceeds, got %s %v", q.State, q.Refusals)
		}
	})
	t.Run("backfill plan, no write", func(t *testing.T) {
		v := stampedIdentityVault(t, 12, "origin", "github")
		before := vaultTreeState(t, v.Dir)
		p, err := PreflightVaultIdentity(v.Dir, "personal")
		if err != nil || p.State != IdentityBackfill || p.Plan == nil || p.Plan.Digest == "" {
			t.Fatalf("%+v, %v", p, err)
		}
		if vaultTreeState(t, v.Dir) != before || markerFound(t, v.Dir) {
			t.Error("the preflight wrote")
		}
	})
	t.Run("a foreign marker refuses", func(t *testing.T) {
		v := stampedIdentityVault(t, 12, "origin")
		h := v.lock(t)
		if err := writeLifecycleMarker(h, lifecycleMarker{Command: "vault copy", RunID: "r1", Parent: v.head(t), Rerun: "x"}); err != nil {
			t.Fatal(err)
		}
		_ = h.Release()
		if p, _ := PreflightVaultIdentity(v.Dir, "personal"); p.State != IdentityRefused {
			t.Fatalf("%+v", p)
		}
	})
	t.Run("a refusal in the plan is a refusal", func(t *testing.T) {
		v := stampedIdentityVault(t, 12, "origin")
		writeFile(t, v.Dir, "Projects/p/note.md", "dirty\n")
		p, _ := PreflightVaultIdentity(v.Dir, "personal")
		if p.State != IdentityRefused || !strings.Contains(strings.Join(p.Refusals, ";"), "uncommitted") {
			t.Fatalf("%+v", p)
		}
	})
}

// Converge back-fills a stamped, named vault in one published commit of exactly
// the two files, and a second converge is a no-op that finds the id.
func TestConvergeVaultIdentity_BackfillsOnce(t *testing.T) {
	v := stampedIdentityVault(t, 12, "origin", "github")
	res, err := ConvergeVaultIdentity(v.Dir, "personal")
	if err != nil || !res.Changed || res.ID == "" {
		t.Fatalf("%+v, %v", res, err)
	}
	m := manifestOf(t, v.Dir)
	if m.ID != res.ID || m.Name != "personal" {
		t.Errorf("manifest %+v", m)
	}
	if files := commitFiles(t, v.Dir, v.head(t)); strings.Join(files, ",") != ".vibe-palace/vault.toml" {
		// the stamp was already published at 12, so the commit holds the manifest alone
		t.Errorf("commit files %v", files)
	}
	for r, bare := range v.Bares {
		if gitRun(t, bare, "rev-parse", "main") != v.head(t) {
			t.Errorf("remote %s does not hold the back-fill commit", r)
		}
	}
	again, err := ConvergeVaultIdentity(v.Dir, "")
	if err != nil || again.Changed || again.State != IdentityHasID {
		t.Errorf("second converge: %+v, %v", again, err)
	}
}

// Every refusal leaves the vault exactly as it was.
func TestConvergeVaultIdentity_RefusalsWriteNothing(t *testing.T) {
	mk := map[string]func(t *testing.T, v *lcVault){
		"dirty": func(t *testing.T, v *lcVault) { writeFile(t, v.Dir, "Projects/p/n.md", "x\n") },
		"ahead of the remote": func(t *testing.T, v *lcVault) {
			writeFile(t, v.Dir, "Projects/p/n.md", "x\n")
			gitRun(t, v.Dir, "add", "-A")
			gitRun(t, v.Dir, "commit", "-q", "-m", "local only")
		},
		"remote moved": func(t *testing.T, v *lcVault) { pushFromOtherHost(t, v.Bares["origin"], "y.md", "y\n") },
		"remote already has an id": func(t *testing.T, v *lcVault) {
			pushFromOtherHost(t, v.Bares["origin"], ".vibe-palace/vault.toml",
				"format = 2\nid = \"0c783c29-f525-4edf-aa92-3e9f1266ebf9\"\nname = \"x\"\n")
		},
		"symlinked Audits": func(t *testing.T, v *lcVault) {
			writeFile(t, v.Dir, "Projects/p/.surface", "surface = 12\n")
			gitRun(t, v.Dir, "add", "-f", "Projects/p/.surface")
			gitRun(t, v.Dir, "rm", "-rq", "Audits")
			gitRun(t, v.Dir, "commit", "-q", "-m", "move the stamp, drop audits")
			gitRun(t, v.Dir, "push", "-q", "origin", "main")
			if err := os.Symlink(t.TempDir(), filepath.Join(v.Dir, "Audits")); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range mk {
		t.Run(name, func(t *testing.T) {
			v := stampedIdentityVault(t, 12, "origin")
			setup(t, v)
			before := vaultTreeState(t, v.Dir)
			manifest, _ := os.ReadFile(filepath.Join(v.Dir, ".vibe-palace/vault.toml"))
			res, err := ConvergeVaultIdentity(v.Dir, "personal")
			if err == nil {
				t.Fatalf("converge succeeded: %+v", res)
			}
			if res != nil && res.Changed {
				t.Errorf("reported a change: %+v", res)
			}
			if vaultTreeState(t, v.Dir) != before || markerFound(t, v.Dir) {
				t.Error("a refusal wrote to the vault")
			}
			if got, _ := os.ReadFile(filepath.Join(v.Dir, ".vibe-palace/vault.toml")); string(got) != string(manifest) {
				t.Error("the manifest changed")
			}
		})
	}
}

// B1: a publication interrupted after remote 1 accepted and remote 2 refused is
// completed by a re-run, with the SAME id, and NO name is needed to finish it.
func TestConvergeVaultIdentity_RecoversAnInterruptedPublication(t *testing.T) {
	v := stampedIdentityVault(t, 12, "origin", "github")
	withPush(t, func(vp, r, sha, b string) error {
		if r == "github" {
			return errors.New("ssh: connect to host github.com port 22: Connection timed out")
		}
		return realPush(vp, r, sha, b)
	})
	_, err := ConvergeVaultIdentity(v.Dir, "personal")
	var pe *PublishError
	if !errors.As(err, &pe) || pe.Kind != PublishTransport {
		t.Fatalf("err = %v, want a transport PublishError", err)
	}
	first := manifestOf(t, v.Dir).ID
	if first == "" || !markerFound(t, v.Dir) {
		t.Fatalf("after the failure: id %q marker %v", first, markerFound(t, v.Dir))
	}
	// The preflight sees a recovery, not a converged vault: the id fast path must
	// not hide the pending marker.
	if p, _ := PreflightVaultIdentity(v.Dir, ""); p.State != IdentityRecover {
		t.Fatalf("preflight state %s, want recover (the id is present but the publication is not complete)", p.State)
	}

	withPush(t, realPush)
	res, err := ConvergeVaultIdentity(v.Dir, "") // no --vault-name
	if err != nil || res.Redo != RedoPublished || !res.Changed {
		t.Fatalf("recovery: %+v, %v", res, err)
	}
	if got := manifestOf(t, v.Dir).ID; got != first {
		t.Errorf("a second id was minted: %q then %q", first, got)
	}
	for r, bare := range v.Bares {
		if gitRun(t, bare, "rev-parse", "main") != v.head(t) {
			t.Errorf("remote %s does not hold the commit", r)
		}
	}
	if markerFound(t, v.Dir) {
		t.Error("the marker was not cleared")
	}
	if p, _ := PreflightVaultIdentity(v.Dir, ""); p.State != IdentityHasID {
		t.Errorf("after recovery: %s", p.State)
	}
}

// A marker with no commit is rolled back by the redo, which then needs the name.
func TestPreflightVaultIdentity_MarkerWithoutCommitNeedsTheName(t *testing.T) {
	v := stampedIdentityVault(t, 12, "origin")
	h := v.lock(t)
	if err := writeLifecycleMarker(h, lifecycleMarker{Command: identityCommand, RunID: "r1", Parent: v.head(t), Rerun: "vp vault id ..."}); err != nil {
		t.Fatal(err)
	}
	_ = h.Release()
	if p, _ := PreflightVaultIdentity(v.Dir, ""); p.State != IdentityNeedsName {
		t.Fatalf("state %s", p.State)
	}
	res, err := ConvergeVaultIdentity(v.Dir, "personal")
	if err != nil || !res.Changed || manifestOf(t, v.Dir).ID == "" {
		t.Fatalf("%+v, %v", res, err)
	}
}

// V2: the lock a plan takes creates .vp-locks/<hash>.lock. A vault whose
// .gitignore predates the .vp-locks/ line must still read clean.
func oldStyleGitignoreVault(t *testing.T, remotes ...string) *lcVault {
	t.Helper()
	v := stampedIdentityVault(t, 12, remotes...)
	writeFile(t, v.Dir, ".gitignore", "palace/.local/\n*.bak\n") // no .vp-locks/ line
	gitRun(t, v.Dir, "add", "-f", ".gitignore")
	gitRun(t, v.Dir, "commit", "-q", "-m", "old-style gitignore")
	for _, r := range remotes {
		gitRun(t, v.Dir, "push", "-q", r, "main")
	}
	return v
}

func TestLockSidecarsDoNotMakeAVaultDirty(t *testing.T) {
	v := oldStyleGitignoreVault(t, "origin")
	p, err := PlanVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Refusals) != 0 {
		t.Fatalf("a clean vault was refused by its own lock sidecar: %v", p.Refusals)
	}
	if out := gitRun(t, v.Dir, "status", "--porcelain", "-uall"); !strings.Contains(out, ".vp-locks/") {
		t.Fatalf("the fixture is not old-style: the lock sidecar is not untracked:\n%s", out)
	}
	if dirt, _ := VaultDirtExcludingLocks(v.Dir); len(dirt) != 0 {
		t.Errorf("dirt = %v", dirt)
	}
	// A real untracked file is still dirt.
	writeFile(t, v.Dir, "Projects/p/real.md", "x\n")
	p, _ = PlanVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if !strings.Contains(strings.Join(p.Refusals, ";"), "real.md") {
		t.Errorf("a real untracked file was not refused: %v", p.Refusals)
	}
}

// The latent R1 bug, end to end: `vp vault id --backfill` itself now accepts the
// old-style vault, and its commit holds exactly the manifest (the stamp is
// already published), never the sidecar.
func TestBackfillAcceptsAnOldStyleGitignoreVault(t *testing.T) {
	v := oldStyleGitignoreVault(t, "origin")
	res, err := backfill(t, v.Dir, VaultIdentityRequest{Name: "personal"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range commitFiles(t, v.Dir, res.Commit) {
		if strings.HasPrefix(f, ".vp-locks/") {
			t.Errorf("the backfill commit holds a lock sidecar: %s", f)
		}
	}
}

// The exclusion is exactly vp's sidecars: other content under .vp-locks/, and a
// lock-looking name elsewhere, is dirt.
func TestLockSidecarExclusionIsNarrow(t *testing.T) {
	v := oldStyleGitignoreVault(t, "origin")
	h := v.lock(t) // creates the real sidecar
	_ = h.Release()
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		rel   string
		dirty bool
	}{
		{".vp-locks/" + hash + ".lock", false},
		{".vp-locks/.gc", false},
		{".vp-locks/notes.md", true},
		{".vp-locks/" + hash + ".locked", true},
		{".vp-locks/short.lock", true},
		{".vp-locks/sub/" + hash + ".lock", true},
		{"Projects/p/" + hash + ".lock", true},
	} {
		writeFile(t, v.Dir, tc.rel, "x\n")
		dirt, err := VaultDirtExcludingLocks(v.Dir)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, d := range dirt {
			if strings.Contains(d, tc.rel) {
				found = true
			}
		}
		if found != tc.dirty {
			t.Errorf("%s: counted as dirt = %v, want %v (dirt %v)", tc.rel, found, tc.dirty, dirt)
		}
		_ = os.RemoveAll(filepath.Join(v.Dir, filepath.FromSlash(tc.rel)))
	}
}

func topUpStep(root string, planWrites bool) (VaultInitStep, *int) {
	applied := 0
	return VaultInitStep{
		Plan: func() (bool, error) { return planWrites, nil },
		Apply: func() (bool, error) {
			applied++
			n, err := TopUpVaultGitignore(root)
			return n > 0, err
		},
	}, &applied
}

// The lock is held from the proof THROUGH the commit: while ApplyVaultInitStep
// sits between its apply and its commit, no other writer can take the vault root
// lock. (Mutation: releasing the lock before CommitVaultInitHeld, as the
// pre-fix code did, makes the acquire below succeed and this test fail.)
func TestApplyVaultInitStep_HoldsTheLockThroughTheCommit(t *testing.T) {
	v := oldStyleGitignoreVault(t, "origin")
	step, _ := topUpStep(v.Dir, true)
	var acquireErr error
	afterVaultInitApply = func(root string) {
		rel, err := vaultlock.AcquireWithTimeout(root, root, 300*time.Millisecond)
		if err == nil {
			_ = rel()
		}
		acquireErr = err
	}
	t.Cleanup(func() { afterVaultInitApply = nil })

	vc, err := ApplyVaultInitStep(v.Dir, step, VaultInitCommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !vc.Committed {
		t.Fatalf("the top-up was not committed: %+v", vc)
	}
	if acquireErr == nil {
		t.Fatal("another writer took the vault root lock between the apply and the commit: the lock was released early")
	}
	// And it is released afterwards.
	rel, err := vaultlock.AcquireWithTimeout(v.Dir, v.Dir, 2*time.Second)
	if err != nil {
		t.Fatalf("the lock was not released after the step: %v", err)
	}
	_ = rel()
}

// A writer that commits between the proof and the commit must be impossible; if
// it is somehow attempted it blocks on the held lock rather than moving HEAD.
func TestApplyVaultInitStep_NoWriterMovesHeadBetweenProofAndCommit(t *testing.T) {
	v := oldStyleGitignoreVault(t, "origin")
	step, _ := topUpStep(v.Dir, true)
	headAtProof := v.head(t)
	done := make(chan error, 1)
	afterVaultInitApply = func(root string) {
		go func() {
			// Another committer, as `vp vault commit` is: it funnels through the
			// vault root lock.
			writeFile(t, root, "Projects/p/other.md", "other\n")
			_, err := CommitAndPushPaths(root, "other writer", []string{"Projects/p/other.md"}, false)
			done <- err
		}()
		time.Sleep(200 * time.Millisecond)
		if got := gitRun(t, root, "rev-parse", "HEAD"); got != headAtProof {
			t.Errorf("HEAD moved to %s while the init step held the lock", got)
		}
	}
	t.Cleanup(func() { afterVaultInitApply = nil })
	if _, err := ApplyVaultInitStep(v.Dir, step, VaultInitCommitOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the other writer, once the lock was free: %v", err)
	}
	// The init commit came first, the other writer's after it.
	log := gitRun(t, v.Dir, "log", "--format=%s", "-3")
	if !strings.Contains(log, "other writer") || !strings.Contains(log, ".gitignore") {
		t.Errorf("log:\n%s", log)
	}
}

// The proof is re-derived at the write: a plan that would write against a vault
// that is not level is refused, nothing is written and nothing is committed; a
// plan that writes nothing runs no proof.
func TestApplyVaultInitStep_ProvesLevelWhenThePlanWrites(t *testing.T) {
	v := oldStyleGitignoreVault(t, "origin")
	pushFromOtherHost(t, v.Bares["origin"], "other.md", "x\n") // the remote moved
	step, applied := topUpStep(v.Dir, true)
	before := gitRun(t, v.Dir, "rev-parse", "HEAD")
	_, err := ApplyVaultInitStep(v.Dir, step, VaultInitCommitOptions{})
	if !IsVaultInitRefusal(err) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if *applied != 0 || gitRun(t, v.Dir, "rev-parse", "HEAD") != before {
		t.Error("the step wrote despite the refusal")
	}

	// A plan that writes nothing needs no proof, so the moved remote does not matter.
	step, applied = topUpStep(v.Dir, false)
	step.Apply = func() (bool, error) { return false, nil }
	if _, err := ApplyVaultInitStep(v.Dir, step, VaultInitCommitOptions{}); err != nil {
		t.Fatalf("an empty plan was refused: %v", err)
	}
	_ = applied
}

func TestMaxStampSurface(t *testing.T) {
	root := t.TempDir()
	if n, err := surface.MaxStampSurface(root); err != nil || n != 0 {
		t.Fatalf("%d, %v", n, err)
	}
	for dir, n := range map[string]string{"Projects/a": "9", "palace/b": "12", "Audits": "11"} {
		writeFile(t, root, dir+"/.surface", "surface = "+n+"\n")
	}
	if n, _ := surface.MaxStampSurface(root); n != 12 {
		t.Errorf("max = %d, want 12 (any directory at the floor counts)", n)
	}
}

// LocalVaultNotes reads LOCAL state only: dirt and the remote-tracking refs from
// the last fetch. It never touches the network, so an unreachable remote does
// not matter.
func TestLocalVaultNotes_DirtyAndBehindFromLocalRefs(t *testing.T) {
	v := stampedIdentityVault(t, 12, "origin")
	if n := LocalVaultNotes(v.Dir); len(n) != 0 {
		t.Fatalf("a clean, level vault has notes: %v", n)
	}
	writeFile(t, v.Dir, "Projects/p/n.md", "x\n")
	pushFromOtherHost(t, v.Bares["origin"], "o.md", "o\n")
	gitRun(t, v.Dir, "fetch", "-q", "origin") // the "last fetch"
	gitRun(t, v.Dir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "unreachable.git"))
	notes := strings.Join(LocalVaultNotes(v.Dir), "\n")
	if !strings.Contains(notes, "uncommitted changes") || !strings.Contains(notes, "1 commit(s) behind origin") {
		t.Errorf("notes:\n%s", notes)
	}
}

// F1: an id-bearing vault never takes a different --vault-name: it is refused
// (no rename) before any later step; the same name, or none, is fine.
func TestPreflightVaultIdentity_DifferingNameOnAnIdBearingVaultRefuses(t *testing.T) {
	v := stampedIdentityVault(t, 12, "origin")
	if _, err := ConvergeVaultIdentity(v.Dir, "personal"); err != nil {
		t.Fatal(err)
	}
	p, _ := PreflightVaultIdentity(v.Dir, "other")
	if p.State != IdentityRefused || !p.Blocked() || !strings.Contains(strings.Join(p.Refusals, ";"), "never renames") {
		t.Fatalf("differing name: %+v", p)
	}
	for _, name := range []string{"personal", ""} {
		if p, _ := PreflightVaultIdentity(v.Dir, name); p.State != IdentityHasID || p.Blocked() {
			t.Errorf("name %q: %+v", name, p)
		}
	}
}
