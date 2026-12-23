// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/apperr"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
	"github.com/suykerbuyk/vibe-palace/internal/testutil/gitstate"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// gateVault is a committed vault holding a task for every action that needs
// one, and a second project to move into.
func gateVault(t *testing.T) *storage.Vault {
	t.Helper()
	vault := newGitBackedTestVault(t)
	testutil.InitProject(t, vault.Root, "other-proj")
	for _, slug := range []string{"t-edit", "t-retire", "t-cancel", "t-move"} {
		if err := vault.CreateTask("test-proj", storage.TaskSpec{Slug: slug, Title: slug, Content: unitTaskBody(), Priority: "low"}); err != nil {
			t.Fatal(err)
		}
	}
	gitVaultRun(t, vault.Root, "add", "-A")
	gitVaultRun(t, vault.Root, "commit", "-m", "tasks")
	return vault
}

// everyTaskAction is one call of each vp_manage_task action that would succeed
// against gateVault.
func everyTaskAction(t *testing.T, vault *storage.Vault) []manageTaskParams {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(vault.Root, "Projects", "test-proj", "tasks", "t-edit.md"))
	if err != nil {
		t.Fatal(err)
	}
	parent, depends := "an-epic", []string{}
	out := []manageTaskParams{
		{Action: "create", Task: "t-new", Title: "New", Content: unitTaskBody(), Priority: "low"},
		{Action: "overwrite", Task: "t-edit", Content: string(body) + "\nMore.\n"},
		{Action: "amend", Task: "t-edit", Section: "Decision", Content: "Recorded.\n"},
		{Action: "set_meta", Task: "t-edit", Title: "Renamed"},
		{Action: "update_status", Task: "t-edit", Status: "in_progress"},
		{Action: "set_relations", Task: "t-edit", Parent: &parent, DependsOn: &depends},
		{Action: "retire", Task: "t-retire", ApprovedByHuman: true},
		{Action: "cancel", Task: "t-cancel"},
		{Action: "move", Task: "t-move", ToProject: "other-proj"},
	}
	for i := range out {
		out[i].Project = "test-proj"
	}
	return out
}

// vaultState is everything a refused call must leave as it was: every file
// outside .git and .vp-locks, the index bytes and HEAD.
func vaultState(t *testing.T, root string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == ".vp-locks" {
				return fs.SkipDir
			}
			h.Write([]byte(p + "/\x00"))
			return nil
		}
		data, err := os.ReadFile(p)
		h.Write([]byte(p + "\x00" + string(data) + "\x00"))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	index, err := os.ReadFile(filepath.Join(root, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	h.Write(index)
	return string(h.Sum(nil)) + gitVaultRun(t, root, "rev-parse", "HEAD")
}

// gateLine is the whole refusal for state.
func gateLine(root, state string) string {
	const abort = " — --abort discards changes to tracked files, so copy them out first"
	words := map[string]string{
		"merge":       "a merge is unfinished",
		"cherry-pick": "a cherry-pick is unfinished",
		"revert":      "a revert is unfinished",
		"rebase":      "a rebase is unfinished",
		"sequencer":   "a multi-commit cherry-pick or revert (sequencer) is unfinished",
		"unmerged":    "conflicted entries are unresolved (conflicted)",
	}
	fix := "finish or abort it" + abort
	if state == "unmerged" {
		fix = "resolve or reset them — a reset discards changes to tracked files, so copy them out first"
	}
	return "refusing to write the task: " + words[state] + " in " + root +
		"; nothing was written; keep the content and retry; " + fix + " (vp check --check vault-git-state)"
}

func TestManageTask_RefusedWhole(t *testing.T) {
	for _, state := range gitstate.States {
		t.Run(state, func(t *testing.T) {
			vault := gateVault(t)
			end := gitstate.Enter(t, vault.Root, state)
			for _, p := range everyTaskAction(t, vault) {
				before := vaultState(t, vault.Root)
				_, err := callManageTask(t, vault, p)
				if err == nil {
					t.Fatalf("%s: not refused", p.Action)
				}
				if !errors.Is(err, storage.ErrVaultUnfinished) || !apperr.IsCaller(err) {
					t.Errorf("%s: err = %v, want a caller-class ErrVaultUnfinished", p.Action, err)
				}
				if want := gateLine(vault.Root, state); err.Error() != want {
					t.Errorf("%s:\n got %s\nwant %s", p.Action, err, want)
				}
				if vaultState(t, vault.Root) != before {
					t.Errorf("%s: a refused call changed the vault", p.Action)
				}
			}
			end()
			for _, p := range everyTaskAction(t, vault) {
				if _, err := callManageTask(t, vault, p); err != nil {
					t.Errorf("%s after the operation ended: %v", p.Action, err)
				}
			}
		})
	}
}

func createProbe(t *testing.T, vault *storage.Vault, slug string) error {
	t.Helper()
	_, err := callManageTask(t, vault, manageTaskParams{
		Project: "test-proj", Action: "create", Task: slug, Title: slug, Content: unitTaskBody(), Priority: "low",
	})
	return err
}

func TestManageTask_NotRefused(t *testing.T) {
	cases := map[string]func(t *testing.T) *storage.Vault{
		"healthy": newGitBackedTestVault,
		"no repository": func(t *testing.T) *storage.Vault {
			vault := bornCurrentTestVault(t, t.TempDir())
			testutil.InitProject(t, vault.Root, "test-proj")
			return vault
		},
		"nested": func(t *testing.T) *storage.Vault {
			outer := t.TempDir()
			gitVaultRun(t, outer, "init", "-b", "main")
			vault := bornCurrentTestVault(t, filepath.Join(outer, "vault"))
			testutil.InitProject(t, vault.Root, "test-proj")
			return vault
		},
		"git disabled, mid-rebase": func(t *testing.T) *storage.Vault {
			vault := newGitBackedTestVault(t)
			gitstate.Enter(t, vault.Root, "rebase")
			hostGitConfig(t, "git_enabled = false\n")
			return vault
		},
		"linked worktree": func(t *testing.T) *storage.Vault {
			main := newGitBackedTestVault(t)
			wt := filepath.Join(t.TempDir(), "wt")
			gitVaultRun(t, main.Root, "worktree", "add", "-b", "linked", wt)
			return storage.NewVault(wt)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			if err := createProbe(t, setup(t), "t-probe"); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}
}

// A linked worktree is probed like any other: its markers live elsewhere.
func TestManageTask_RefusedInAnUnfinishedLinkedWorktree(t *testing.T) {
	main := newGitBackedTestVault(t)
	gitVaultRun(t, main.Root, "checkout", "-q", "-b", "parked")
	wt := filepath.Join(t.TempDir(), "wt")
	gitVaultRun(t, main.Root, "worktree", "add", wt, "main")
	gitstate.Enter(t, wt, "rebase")
	if err := createProbe(t, storage.NewVault(wt), "t-probe"); !errors.Is(err, storage.ErrVaultUnfinished) {
		t.Errorf("err = %v, want ErrVaultUnfinished", err)
	}
}

func TestManageTask_CannotTellRefuses(t *testing.T) {
	cases := map[string]struct {
		setup func(t *testing.T, vault *storage.Vault)
		want  []string
	}{
		"broken repository": {func(t *testing.T, v *storage.Vault) {
			if err := os.RemoveAll(filepath.Join(v.Root, ".git")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(v.Root, ".git"), []byte("gitdir: /nonexistent\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, []string{"(git cannot use the repository: ", "; repair the repository (vp check"}},
		"git unavailable": {func(t *testing.T, v *storage.Vault) {
			if runtime.GOOS == "windows" {
				t.Skip("PATH stripping")
			}
			t.Setenv("PATH", t.TempDir())
		}, []string{"(git is not available) in ", "; make git available (vp check"}},
		"probe failure": {func(t *testing.T, v *storage.Vault) {
			if err := os.WriteFile(filepath.Join(v.Root, ".git", "index"), []byte("not an index"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, []string{"cannot tell whether a git operation is unfinished (", "; repair the repository (vp check"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			vault := newGitBackedTestVault(t)
			c.setup(t, vault)
			err := createProbe(t, vault, "t-probe")
			if !errors.Is(err, storage.ErrVaultUnfinished) {
				t.Fatalf("err = %v, want ErrVaultUnfinished", err)
			}
			for _, w := range append(c.want, "refusing to write the task: ", "nothing was written") {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%q does not contain %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "abort") {
				t.Errorf("%q advises an abort for a state it could not read", err)
			}
			if _, serr := os.Stat(filepath.Join(vault.Root, "Projects", "test-proj", "tasks", "t-probe.md")); serr == nil {
				t.Error("the task was written")
			}
		})
	}
}

// A vp merge holds the vault commit lock while it is unfinished: the gate waits
// for it instead of refusing, and then every action goes through, move's pair
// of locks included.
func TestManageTask_WaitsForRunningVaultMerge(t *testing.T) {
	vault := gateVault(t)
	end := gitstate.Enter(t, vault.Root, "merge")
	release, err := vaultlock.Acquire(vault.Root, vault.Root)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- createProbe(t, vault, "t-probe") }()
	select {
	case err := <-done:
		t.Fatalf("returned while the merge held the lock: %v", err)
	case <-time.After(time.Second):
	}
	end()
	if err := release(); err != nil {
		t.Fatal(err)
	}
	bounded := func(what string, f func() error) {
		t.Helper()
		ch := make(chan error, 1)
		go func() { ch <- f() }()
		select {
		case err := <-ch:
			if err != nil {
				t.Errorf("%s: %v", what, err)
			}
		case <-time.After(time.Minute):
			t.Fatalf("%s: hung", what)
		}
	}
	bounded("the waiting create", func() error { return <-done })
	for _, p := range everyTaskAction(t, vault) {
		bounded(p.Action, func() error { _, err := callManageTask(t, vault, p); return err })
	}
}

// A clean probe takes no lock: the gate returns while another holds it.
func TestManageTaskGate_HealthyVaultNeverWaits(t *testing.T) {
	vault := newGitBackedTestVault(t)
	release, err := vaultlock.Acquire(vault.Root, vault.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	done := make(chan error, 1)
	go func() {
		done <- storage.RefuseWriteToUnfinishedVault(vault.Root, "write the task", "nothing was written")
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the gate waited for the vault lock on a healthy vault")
	}
}

// An operation that starts after the gate passed: the write is on disk and the
// commit guard refuses it, move's two halves included. The held lock stops the
// commit until the operation is there.
func TestManageTask_LateRefusalSaysWrittenNotCommitted(t *testing.T) {
	for _, tc := range []struct {
		action, wrote string
		state, line   string // move leaves a tracked deletion, which stops a rebase starting
		keys          []string
	}{
		{"create", "test-proj/tasks/t-new.md", "rebase", "a rebase", []string{"commit_error"}},
		{"move", "other-proj/tasks/t-move.md", "cherry-pick", "a cherry-pick", []string{"destination_commit_error", "commit_error"}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			vault := gateVault(t)
			var params manageTaskParams
			for _, p := range everyTaskAction(t, vault) {
				if p.Action == tc.action {
					params = p
				}
			}
			release, err := vaultlock.Acquire(vault.Root, vault.Root)
			if err != nil {
				t.Fatal(err)
			}
			type out struct {
				res map[string]any
				err error
			}
			done := make(chan out, 1)
			go func() {
				res, err := callManageTask(t, vault, params)
				m, _ := res.(map[string]any)
				done <- out{m, err}
			}()
			wrote := filepath.Join(vault.Root, "Projects", filepath.FromSlash(tc.wrote))
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(wrote); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the task was never written")
				}
			}
			gitstate.Enter(t, vault.Root, tc.state)
			if err := release(); err != nil {
				t.Fatal(err)
			}
			var got out
			select {
			case got = <-done:
			case <-time.After(time.Minute):
				t.Fatal("hung")
			}
			if got.err != nil {
				t.Fatal(got.err)
			}
			for _, key := range tc.keys {
				line, _ := got.res[key].(string)
				if !strings.Contains(line, "refusing to commit the task: "+tc.line+" is unfinished") ||
					!strings.Contains(line, "the task file is written but not committed") {
					t.Errorf("%s = %q", key, line)
				}
			}
			if got.res["commit"] != "failed" {
				t.Errorf("commit = %v", got.res["commit"])
			}
		})
	}
}
