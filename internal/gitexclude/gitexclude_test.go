// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package gitexclude

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// isolate pins git to a hermetic configuration for this test.
func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.email=t@example.com", "-c", "user.name=t"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo makes a repository with one commit and no default info/exclude.
func repo(t *testing.T) string {
	t.Helper()
	isolate(t)
	root := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "f")
	git(t, root, "commit", "-q", "-m", "base")
	_ = os.Remove(excludeOf(root))
	return root
}

func excludeOf(root string) string { return filepath.Join(root, ".git", "info", "exclude") }

func read(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(excludeOf(root))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return string(b)
}

func seed(t *testing.T, root, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(excludeOf(root)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(excludeOf(root), []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(excludeOf(root), mode); err != nil {
		t.Fatal(err)
	}
}

func count(data, line string) int {
	n := 0
	for _, l := range strings.Split(data, "\n") {
		if strings.TrimSpace(l) == line {
			n++
		}
	}
	return n
}

// lockFree proves the lock was released: a fresh Open must succeed at once.
func lockFree(t *testing.T, root string) {
	t.Helper()
	old := LockBudget
	LockBudget = 500 * time.Millisecond
	defer func() { LockBudget = old }()
	tx, err := Open(root)
	if err != nil {
		t.Fatalf("lock leaked: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureLinesAddsOnceAndKeepsExisting(t *testing.T) {
	root := repo(t)
	seed(t, root, "# mine\n*.swp\n", 0o640)

	rep, err := EnsureLines(root, []string{"/a/", "/b", "/a/"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Added) != 2 || rep.Added[0] != "/a/" || rep.Added[1] != "/b" {
		t.Errorf("Added = %v, want [/a/ /b] (deduped, in order)", rep.Added)
	}
	rep, err = EnsureLines(root, []string{"/a/", "/b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Added) != 0 || len(rep.Present) != 2 {
		t.Errorf("second call = %+v, want nothing added, both present", rep)
	}
	if got, want := read(t, root), "# mine\n*.swp\n/a/\n/b\n"; got != want {
		t.Errorf("exclude = %q, want %q", got, want)
	}
	if fi, _ := os.Stat(excludeOf(root)); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want 0640", fi.Mode().Perm())
	}
	lockFree(t, root)
}

func TestEnsureLinesExactLineNotSubstring(t *testing.T) {
	root := repo(t)
	seed(t, root, "/ab\n# /a\n", 0o644)
	rep, err := EnsureLines(root, []string{"/a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Added) != 1 {
		t.Errorf("a longer line and a comment must not count as /a: %+v", rep)
	}
}

func TestEnsureLinesNoFinalNewlineAndAbsentFile(t *testing.T) {
	root := repo(t)
	seed(t, root, "# mine", 0o644)
	if _, err := EnsureLines(root, []string{"/x/"}, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := read(t, root), "# mine\n/x/\n"; got != want {
		t.Errorf("exclude = %q, want %q", got, want)
	}

	root2 := repo(t)
	if _, err := EnsureLines(root2, []string{"/x/"}, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := read(t, root2), "/x/\n"; got != want {
		t.Errorf("absent file: exclude = %q, want %q", got, want)
	}
}

func TestEnsureLinesConcurrentWritesEachLineOnce(t *testing.T) {
	root := repo(t)
	seed(t, root, "# mine\n", 0o644)
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := EnsureLines(root, []string{"/a/", "/b/", "/c/"}, nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := read(t, root)
	for _, l := range []string{"/a/", "/b/", "/c/"} {
		if c := count(got, l); c != 1 {
			t.Errorf("%q appears %d times:\n%s", l, c, got)
		}
	}
	if !strings.HasPrefix(got, "# mine\n") {
		t.Errorf("existing line lost:\n%s", got)
	}
	lockFree(t, root)
}

// A later negation defeats a line that is present: EnsureLines must say so, name
// the deciding rule, keep the lines (append-only) and release the lock.
func TestEnsureLinesLaterNegationIsReportedNotRolledBack(t *testing.T) {
	root := repo(t)
	// Rules are decided last-match-wins. A negation that comes BEFORE the line we
	// append loses to it, so the probe is ignored.
	seed(t, root, "!/dir/keep\n", 0o644)
	rep, err := EnsureLines(root, []string{"/dir/keep"}, []string{"dir/keep"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Overridden) != 0 {
		t.Errorf("rule after the negation should win: %+v", rep.Overridden)
	}

	// Now the real case: the negation is LATER than our line (the line was
	// already present, the negation was added after by the operator).
	root2 := repo(t)
	seed(t, root2, "/dir/keep\n!/dir/keep\n", 0o644)
	rep, err = EnsureLines(root2, []string{"/dir/keep"}, []string{"dir/keep"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Added) != 0 || len(rep.Present) != 1 {
		t.Errorf("present line must not be re-added: %+v", rep)
	}
	if len(rep.Overridden) != 1 {
		t.Fatalf("a later negation must be reported: %+v", rep)
	}
	ov := rep.Overridden[0]
	if ov.Path != "dir/keep" || ov.Verdict.Ignored || ov.Verdict.Pattern != "!/dir/keep" || ov.Verdict.Line != 2 {
		t.Errorf("override = %+v, want the negation at line 2", ov)
	}
	if got, want := read(t, root2), "/dir/keep\n!/dir/keep\n"; got != want {
		t.Errorf("append-only: exclude changed to %q", got)
	}
	lockFree(t, root2)
}

func TestEnsureLinesAppendFailureLeavesNothingAndReleasesLock(t *testing.T) {
	for _, existed := range []bool{true, false} {
		root := repo(t)
		if existed {
			seed(t, root, "# mine", 0o600)
		}
		old := openAppend
		openAppend = func(path string) (appendFile, error) {
			// A read-only handle: the open succeeds, the WRITE fails.
			f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o644)
			return f, err
		}
		_, err := EnsureLines(root, []string{"/a/"}, nil)
		openAppend = old
		if err == nil {
			t.Fatal("a failed append reported success")
		}
		want := ""
		if existed {
			want = "# mine"
		}
		if got := read(t, root); got != want {
			t.Errorf("existed=%v: exclude = %q after a failed append, want %q", existed, got, want)
		}
		if !existed {
			if _, serr := os.Stat(excludeOf(root)); serr == nil {
				t.Error("a failed append left a file this call created")
			}
		}
		lockFree(t, root)
	}

	root := repo(t)
	old := openAppend
	openAppend = func(string) (appendFile, error) { return nil, errors.New("injected open failure") }
	_, err := EnsureLines(root, []string{"/a/"}, nil)
	openAppend = old
	if err == nil || !strings.Contains(err.Error(), "injected open failure") {
		t.Errorf("open failure not surfaced: %v", err)
	}
	lockFree(t, root)
}

func TestEnsureLinesVerifyFailureKeepsLinesReportsAndReleasesLock(t *testing.T) {
	root := repo(t)
	old := verdicts
	verdicts = oldVerdictsFailing
	rep, err := EnsureLines(root, []string{"/a/"}, []string{"a/x"})
	verdicts = old
	if err == nil || !strings.Contains(err.Error(), "injected verify failure") {
		t.Fatalf("verify failure not surfaced: %v", err)
	}
	if len(rep.Added) != 1 {
		t.Errorf("Report must still say what landed: %+v", rep)
	}
	if got := read(t, root); got != "/a/\n" {
		t.Errorf("append-only: exclude = %q, want the line kept", got)
	}
	lockFree(t, root)
}

func TestTxRollbackRestoresByteForByte(t *testing.T) {
	cases := []struct {
		name, content string
		absent        bool
	}{
		{"absent", "", true},
		{"newline", "# mine\n", false},
		{"no trailing newline", "# mine", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := repo(t)
			if !c.absent {
				seed(t, root, c.content, 0o640)
			}
			tx, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Append("/a/", "/b/"); err != nil {
				t.Fatal(err)
			}
			if !tx.Added() {
				t.Fatal("Added() false after Append")
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			if c.absent {
				if _, err := os.Stat(excludeOf(root)); err == nil {
					t.Error("absent file not restored to absent")
				}
			} else if got := read(t, root); got != c.content {
				t.Errorf("exclude = %q, want %q", got, c.content)
			}
			lockFree(t, root)
		})
	}
}

func TestTxAppendTwiceAndBadLinesRefused(t *testing.T) {
	root := repo(t)
	tx, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Commit() }()
	if err := tx.Append("/a/"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Append("/b/"); err == nil {
		t.Error("second Append accepted")
	}
	if _, err := EnsureLines(root, []string{"a\nb"}, nil); err == nil {
		t.Error("a multi-line 'line' accepted")
	}
}

// An inherited GIT_DIR / GIT_INDEX_FILE (a hook, a shell that exported them)
// must not redirect vp at some other repository: the project's own exclude is
// the one written and the project's own rules are the ones probed.
func TestInheritedGitEnvDoesNotRedirect(t *testing.T) {
	root := repo(t)
	other := repo(t)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))
	t.Setenv("GIT_WORK_TREE", other)

	rep, err := EnsureLines(root, []string{"/mine/"}, []string{"mine/x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Added) != 1 || len(rep.Overridden) != 0 {
		t.Errorf("report = %+v", rep)
	}
	if got := read(t, root); got != "/mine/\n" {
		t.Errorf("project exclude = %q, want the line", got)
	}
	if got := read(t, other); got != "" {
		t.Errorf("the repo named by the inherited env was written: %q", got)
	}
}

// Linked worktrees share ONE exclude file, and one lock.
func TestLinkedWorktreeSharesTheExclude(t *testing.T) {
	root := repo(t)
	wt := filepath.Join(filepath.Dir(root), "linked")
	git(t, root, "worktree", "add", "-q", "-b", "b2", wt)

	if _, err := EnsureLines(wt, []string{"/shared/"}, []string{"shared/x"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, root); got != "/shared/\n" {
		t.Errorf("main exclude = %q, want the line written from the linked tree", got)
	}
	rep, err := EnsureLines(root, []string{"/shared/"}, nil)
	if err != nil || len(rep.Added) != 0 {
		t.Errorf("main tree re-added the shared line: %+v %v", rep, err)
	}
}

func TestOpenOutsideARepoFails(t *testing.T) {
	isolate(t)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(t.TempDir()))
	if _, err := EnsureLines(t.TempDir(), []string{"/a/"}, nil); err == nil {
		t.Error("EnsureLines outside a repository reported success")
	}
}

func oldVerdictsFailing(string, []string) (map[string]storage.IgnoreVerdict, error) {
	return nil, errors.New("injected verify failure")
}

// halfFile writes only the first half of a payload to the real file and then
// fails, the torn write F1 is about.
type halfFile struct{ f *os.File }

func (h halfFile) WriteString(s string) (int, error) {
	n, _ := h.f.WriteString(s[:len(s)/2])
	return n, errors.New("injected short write")
}
func (h halfFile) Close() error { return h.f.Close() }

// closeFailFile writes everything, then fails the close.
type closeFailFile struct{ f *os.File }

func (c closeFailFile) WriteString(s string) (int, error) { return c.f.WriteString(s) }
func (c closeFailFile) Close() error {
	_ = c.f.Close()
	return errors.New("injected close failure")
}

func operatorAppend(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(s)
	_ = f.Close()
}

// A torn write is cut back when the file is exactly what we saw plus what we
// wrote; when an operator wrote meanwhile (no lock) their bytes are never cut,
// and the error says the file was left alone.
func TestAppendShortWriteCutsOnlyWhenTheSizeIsOurs(t *testing.T) {
	for _, existed := range []bool{true, false} {
		for _, operator := range []bool{false, true} {
			root := repo(t)
			if existed {
				seed(t, root, "# mine\n", 0o644)
			}
			old := openAppend
			openAppend = func(path string) (appendFile, error) {
				if operator {
					operatorAppend(t, path, "operator-line\n") // after our read, before our write
				}
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
				if err != nil {
					return nil, err
				}
				return halfFile{f}, nil
			}
			_, err := EnsureLines(root, []string{"/a-long-enough-line/"}, nil)
			openAppend = old
			if err == nil {
				t.Fatal("a torn write reported success")
			}
			got := read(t, root)
			switch {
			case !operator && existed:
				if got != "# mine\n" {
					t.Errorf("existed, no operator: exclude = %q, want the torn bytes cut", got)
				}
			case !operator && !existed:
				if _, serr := os.Stat(excludeOf(root)); serr == nil {
					t.Errorf("created, no operator: torn file left behind: %q", got)
				}
			default:
				if !strings.Contains(got, "operator-line\n") {
					t.Errorf("existed=%v: an operator's bytes were cut: %q", existed, got)
				}
				if !strings.Contains(err.Error(), "left") {
					t.Errorf("existed=%v: the refusal to cut is not reported: %v", existed, err)
				}
			}
			lockFree(t, root)
		}
	}
}

// A good write whose close fails still LANDED: the Report says so, the lines are
// in the file, and the error is surfaced.
func TestAppendCloseFailureReportsWhatLanded(t *testing.T) {
	root := repo(t)
	old := openAppend
	openAppend = func(path string) (appendFile, error) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
		if err != nil {
			return nil, err
		}
		return closeFailFile{f}, nil
	}
	rep, err := EnsureLines(root, []string{"/a/", "/b/"}, nil)
	openAppend = old
	if err == nil || !strings.Contains(err.Error(), "injected close failure") {
		t.Fatalf("close failure not surfaced: %v", err)
	}
	if len(rep.Added) != 2 {
		t.Errorf("Report.Added = %v, want both lines that landed", rep.Added)
	}
	if got := read(t, root); got != "/a/\n/b/\n" {
		t.Errorf("exclude = %q", got)
	}
	lockFree(t, root)
}

// The read-check-append window is widened so that a dropped lock duplicates a
// line on a SINGLE run, not only under -count.
func TestEnsureLinesLockClosesTheCheckAppendWindow(t *testing.T) {
	root := repo(t)
	old := betweenCheckAndAppend
	betweenCheckAndAppend = func() { time.Sleep(40 * time.Millisecond) }
	defer func() { betweenCheckAndAppend = old }()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := EnsureLines(root, []string{"/a/"}, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if c := count(read(t, root), "/a/"); c != 1 {
		t.Errorf("/a/ appears %d times: the lock did not serialize check and append", c)
	}
}

// While another holder has the lock, EnsureLines waits out its budget, fails
// naming the lock, and touches nothing.
func TestEnsureLinesFailsWhileTheLockIsHeld(t *testing.T) {
	root := repo(t)
	seed(t, root, "# mine\n", 0o644)
	held, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	oldBudget := LockBudget
	LockBudget = 150 * time.Millisecond
	_, err = EnsureLines(root, []string{"/a/"}, nil)
	LockBudget = oldBudget
	_ = held.Commit()
	if err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("EnsureLines did not fail on a held lock: %v", err)
	}
	if got := read(t, root); got != "# mine\n" {
		t.Errorf("exclude changed while the lock was held: %q", got)
	}
}

// Commit and Rollback are idempotent and mutually exclusive: the lock is
// released exactly once, and a Rollback after a Commit takes back nothing.
func TestTxCommitRollbackIdempotent(t *testing.T) {
	root := repo(t)
	tx, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	releases := 0
	orig := tx.release
	tx.release = func() error { releases++; return orig() }
	if err := tx.Append("/a/"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Errorf("second Commit: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Errorf("Rollback after Commit: %v", err)
	}
	if releases != 1 {
		t.Errorf("lock released %d times, want exactly 1", releases)
	}
	if got := read(t, root); got != "/a/\n" {
		t.Errorf("a Rollback after Commit took back the line: %q", got)
	}
	var nilTx *Tx
	if nilTx.Commit() != nil || nilTx.Rollback() != nil || nilTx.Added() {
		t.Error("a nil Tx must be inert")
	}
}

// Presence follows git's line reading: leading whitespace is significant (so
// "  /b/" is NOT "/b/"), trailing unescaped spaces and a CR are not, and an
// escaped trailing space is part of the pattern.
func TestLinesFollowGitSemantics(t *testing.T) {
	root := repo(t)
	seed(t, root, "  /b/\n/c/  \n/d\\ \n/e/\r\n", 0o644)

	rep, err := EnsureLines(root, []string{"/b/", "/c/", "/d", "/e/"}, []string{"b/x", "c/x", "d/x", "e/x"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(rep.Added, ","), "/b/,/d"; got != want {
		t.Errorf("Added = %q, want %q (leading space is significant; escaped trailing space is not /d)", got, want)
	}
	if got, want := strings.Join(rep.Present, ","), "/c/,/e/"; got != want {
		t.Errorf("Present = %q, want %q (trailing space and CR are insignificant)", got, want)
	}
	if len(rep.Overridden) != 0 {
		t.Errorf("git does not ignore %+v although every line is in place", rep.Overridden)
	}
	if _, err := EnsureLines(root, []string{"  /lead/"}, nil); err == nil {
		t.Error("a line with leading whitespace was accepted")
	}
}
