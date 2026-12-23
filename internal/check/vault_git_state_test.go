// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// gitStateVault is a repository with main and side conflicting on c.md.
func gitStateVault(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(content string) {
		if err := os.WriteFile(filepath.Join(dir, "c.md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, dir, "init", "-q", "-b", "main")
	write("base\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "base")
	gitT(t, dir, "checkout", "-q", "-b", "side")
	write("side\n")
	gitT(t, dir, "commit", "-q", "-am", "side")
	gitT(t, dir, "checkout", "-q", "main")
	write("main\n")
	gitT(t, dir, "commit", "-q", "-am", "main")
	return dir
}

func lockAt(t *testing.T, dir string, age time.Duration) string {
	t.Helper()
	lock := filepath.Join(dir, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ageFile(t, lock, age)
	return lock
}

func ageFile(t *testing.T, path string, age time.Duration) {
	t.Helper()
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

func TestCheckVaultGitState_Statuses(t *testing.T) {
	dir := gitStateVault(t)
	if r := CheckVaultGitState(dir); r.Status != Pass || len(r.Details) != 0 {
		t.Errorf("healthy: %+v", r)
	}
	lock := lockAt(t, dir, 0)
	if r := CheckVaultGitState(dir); r.Status != Pass || !strings.Contains(r.Summary, "a git command may be running") {
		t.Errorf("young lock: %+v", r)
	}
	lockAt(t, dir, time.Hour)
	r := CheckVaultGitState(dir)
	if r.Status != Info || !strings.Contains(r.Summary, "cannot tell whether a git process still holds it") ||
		!strings.Contains(strings.Join(r.Details, "\n"), "vp never removes it") {
		t.Errorf("aged lock: %+v", r)
	}
	if strings.Contains(r.Summary+strings.Join(r.Details, ""), "stale") {
		t.Errorf("a lock is never called stale: %+v", r)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	merge := exec.Command("git", "-C", dir, "merge", "side")
	_ = merge.Run() // conflicts, by design
	r = CheckVaultGitState(dir)
	if r.Status != Info || !strings.HasPrefix(r.Summary, "a merge started ") || len(r.Details) != 0 ||
		!strings.Contains(r.Summary, "a vp pull may still be running it: do not abort it, run this check again in a few minutes") {
		t.Errorf("a merge just started: %+v", r)
	}
	ageFile(t, filepath.Join(dir, ".git", "MERGE_HEAD"), 4*time.Minute+30*time.Second)
	if r = CheckVaultGitState(dir); r.Status != Info {
		t.Errorf("a merge inside the margin: %+v", r)
	}
	lockAt(t, dir, time.Hour)
	if r = CheckVaultGitState(dir); r.Status != Fail {
		t.Errorf("a young merge with an old lock is not only a merge: %+v", r)
	}
	if err := os.Remove(filepath.Join(dir, ".git", "index.lock")); err != nil {
		t.Fatal(err)
	}
	ageFile(t, filepath.Join(dir, ".git", "MERGE_HEAD"), 6*time.Minute)
	r = CheckVaultGitState(dir)
	text := strings.Join(r.Details, "\n")
	if r.Status != Fail || !strings.HasPrefix(r.Summary, "a merge (MERGE_HEAD) is unfinished: ") ||
		!strings.Contains(text, "Make no vault write") || !strings.Contains(text, "merge --abort") ||
		!strings.Contains(text, "If a vp pull or sync is still running, wait for it to end first.") {
		t.Errorf("mid-merge: %+v", r)
	}
	lockAt(t, dir, time.Hour)
	r = CheckVaultGitState(dir)
	text = strings.Join(r.Details, "\n")
	if i, j := strings.Index(text, "First the lock"), strings.Index(text, "merge --abort"); r.Status != Fail || i < 0 || i > j {
		t.Errorf("mid-merge with an old lock names the lock first: %+v", r)
	}
	lockAt(t, dir, 0)
	if r = CheckVaultGitState(dir); !strings.Contains(strings.Join(r.Details, "\n"), "wait and run this check again") {
		t.Errorf("mid-merge with a young lock says to wait: %+v", r)
	}
}

func TestCheckVaultGitState_NonGitAndNestedSkip(t *testing.T) {
	for name, root := range map[string]string{"none": "", "non-git": t.TempDir()} {
		if r := CheckVaultGitState(root); r.Status != Skip {
			t.Errorf("%s: %+v", name, r)
		}
	}
	sub := filepath.Join(gitStateVault(t), "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := CheckVaultGitState(sub); r.Status != Skip {
		t.Errorf("nested: %+v", r)
	}
}

func TestCheckVaultGitState_ProbeErrorWarns(t *testing.T) {
	dir := gitStateVault(t)
	if err := os.WriteFile(filepath.Join(dir, ".git", "index"), []byte("not an index"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := CheckVaultGitState(dir); r.Status != Info || !strings.HasPrefix(r.Summary, "cannot tell") {
		t.Errorf("a failed probe must never pass: %+v", r)
	}
}

func TestCheckVaultGitState_RescueNameCarriesTheTime(t *testing.T) {
	dir := gitStateVault(t)
	_ = exec.Command("git", "-C", dir, "cherry-pick", "side").Run() // conflicts, by design
	text := strings.Join(CheckVaultGitState(dir).Details, "\n")
	if !regexp.MustCompile(`branch vp-rescue-\d{8}-\d{6} HEAD`).MatchString(text) {
		t.Errorf("no timestamped rescue branch:\n%s", text)
	}
}
