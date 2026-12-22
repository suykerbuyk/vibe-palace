// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

const (
	asHelper    = "VP_TEST_AS_GATETMP"
	noRaceSleep = "GORACE=atexit_sleep_ms=0" // else each helper takes 1s to exit under -race
)

// The tests run this test binary as the helper, so signals and SIGKILL hit a
// real process.
func TestMain(m *testing.M) {
	if os.Getenv(asHelper) == "1" {
		main()
	}
	os.Exit(testutil.RunHermetic(m))
}

type box struct {
	t          *testing.T
	base, work string // the helper's TMPDIR, and a directory for markers
}

func newBox(t *testing.T) *box {
	t.Helper()
	b := &box{t: t, work: t.TempDir()}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b.base = base
	return b
}

// start runs `sh -c script` under the helper. $W is the marker directory.
func (b *box) start(script string) (*exec.Cmd, func() (int, string)) {
	b.t.Helper()
	out, err := os.CreateTemp(b.work, "out-")
	if err != nil {
		b.t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "sh", "-c", script)
	cmd.Env = append(os.Environ(), asHelper+"=1", noRaceSleep, "TMPDIR="+b.base, "W="+b.work)
	cmd.Stdout, cmd.Stderr = out, out // a file: a surviving grandchild must not stall Wait
	cmd.Dir = b.work
	if err := cmd.Start(); err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = out.Close() })
	return cmd, func() (int, string) {
		b.t.Helper()
		timer := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
		defer timer.Stop()
		_ = cmd.Wait()
		data, err := os.ReadFile(out.Name())
		if err != nil {
			b.t.Fatal(err)
		}
		return cmd.ProcessState.ExitCode(), string(data)
	}
}

func (b *box) run(script string) (int, string) {
	b.t.Helper()
	_, wait := b.start(script)
	return wait()
}

// marker waits for a command to write a line into $W/name.
func (b *box) marker(name string) string {
	b.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if data, err := os.ReadFile(filepath.Join(b.work, name)); err == nil && strings.HasSuffix(string(data), "\n") {
			return strings.TrimSpace(string(data))
		}
	}
	b.t.Fatalf("no marker %s", name)
	return ""
}

func (b *box) pid(name string) int {
	b.t.Helper()
	pid, err := strconv.Atoi(b.marker(name))
	if err != nil || pid <= 1 {
		b.t.Fatalf("marker %s is no pid: %v", name, err)
	}
	b.t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func dead(pid int) bool {
	for range 200 {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func (b *box) clean() {
	b.t.Helper()
	var left []string
	_ = filepath.WalkDir(b.base, func(p string, _ fs.DirEntry, _ error) error {
		if p != b.base {
			left = append(left, strings.TrimPrefix(p, b.base))
		}
		return nil
	})
	if len(left) != 0 {
		b.t.Errorf("base not empty: %v", left)
	}
}

func (b *box) parent() string { return filepath.Join(b.base, fmt.Sprintf("vp-gate-%d", os.Getuid())) }

const (
	leak  = `echo x >"$TMPDIR/leak"; `
	where = `echo "$TMPDIR"`
)

func (b *box) stable() string {
	b.t.Helper()
	code, out := b.run(where)
	dir := strings.TrimSpace(out)
	if code != 0 || filepath.Dir(dir) != b.parent() {
		b.t.Fatalf("code=%d out=%q, want a run directory under %s", code, out, b.parent())
	}
	return dir
}

func TestRunsUnderAStablePrivateDirectoryAndKeepsTheStatus(t *testing.T) {
	b := newBox(t)
	first := b.stable()
	if again := b.stable(); again != first {
		t.Errorf("run directory moved from %s to %s, so results would not be cached", first, again)
	}
	if code, out := b.run(leak + `[ "$GOTMPDIR" = "$TMPDIR" ] || exit 9; exit 7`); code != 7 {
		t.Errorf("code=%d out=%q, want 7", code, out)
	}
	if code, out := b.run(`kill -KILL $$`); code != 137 {
		t.Errorf("code=%d out=%q, want 128+9", code, out)
	}
	b.clean()
}

func TestCleansUpAfterAPanickingGoTest(t *testing.T) {
	b := newBox(t)
	for name, body := range map[string]string{
		"go.mod": "module m\n\ngo 1.25\n",
		"a_test.go": "package m\nimport (\"os\"; \"testing\")\nfunc TestX(t *testing.T) {\n" +
			"\tos.MkdirTemp(\"\", \"leak\")\n\tt.TempDir()\n\tgo panic(\"boom\")\n\tselect {}\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(b.work, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	code, out := b.run(`GOWORK=off GOFLAGS= go test .`)
	if code != 1 || !strings.Contains(out, "panic: boom") {
		t.Errorf("code=%d out=%q", code, out)
	}
	b.clean()
}

func TestForwardsSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		b := newBox(t)
		cmd, wait := b.start(leak + `echo $$ >"$W/pid"; exec sleep 20`)
		pid := b.pid("pid")
		_ = cmd.Process.Signal(sig)
		if code, out := wait(); code != 128+int(sig) || !dead(pid) {
			t.Errorf("%v: code=%d out=%q", sig, code, out)
		}
		b.clean()
	}
}

// The second ^C ends a command that ignores the first, and does not cut the
// removal of a large tree short.
func TestSecondInterruptKillsTheCommandNotTheCleanup(t *testing.T) {
	b := newBox(t)
	cmd, wait := b.start(`trap '' INT; cd "$TMPDIR"; for i in $(seq 20); do mkdir $i; (cd $i && seq 500 | xargs touch); done; echo $$ >"$W/pid"; exec sleep 20`)
	pid := b.pid("pid")
	_ = cmd.Process.Signal(syscall.SIGINT)
	time.Sleep(100 * time.Millisecond)
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the command did not get to ignore the first INT")
	}
	for range 3 { // and more while the tree is being removed
		_ = cmd.Process.Signal(syscall.SIGINT)
		time.Sleep(5 * time.Millisecond)
	}
	if code, out := wait(); code != 137 || !dead(pid) {
		t.Errorf("code=%d out=%q, want 137", code, out)
	}
	b.clean()
}

// A signal that is already waiting when setup finishes stops the command from
// starting, and setup is still undone.
func TestSignalDuringSetupRunsNothingAndLeavesNothing(t *testing.T) {
	b := newBox(t)
	t.Setenv("TMPDIR", b.base)
	sigs := make(chan os.Signal, 1)
	sigs <- syscall.SIGTERM
	ran := filepath.Join(b.work, "ran")
	var log bytes.Buffer
	if code := gate(sigs, []string{"touch", ran}, &log); code != 143 {
		t.Errorf("code=%d log=%q, want 143", code, log.String())
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the command ran")
	}
	b.clean()
}

func TestSignalsAtAnyMomentLeaveNothing(t *testing.T) {
	b := newBox(t)
	for i := range 40 {
		cmd, wait := b.start(leak + `sleep 0.02`)
		if i%2 == 0 {
			time.Sleep(time.Duration(i) * 700 * time.Microsecond)
		} else { // the moment there is something to leave behind
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
				if _, err := os.Lstat(b.parent()); err == nil {
					break
				}
			}
		}
		_ = cmd.Process.Signal(syscall.SIGTERM)
		// -1: the signal landed before the helper had asked to catch it,
		// which is before it had made anything.
		if code, out := wait(); code != 0 && code != 143 && code != -1 {
			t.Errorf("run %d: code=%d out=%q", i, code, out)
		}
	}
	b.clean()
}

func TestAKilledRunsDirectoryIsReusedAndOthersAreSwept(t *testing.T) {
	b := newBox(t)
	stable := b.stable()
	cmd, wait := b.start(leak + `echo $$ >"$W/pid"; exec sleep 20`)
	pid := b.pid("pid")
	_ = cmd.Process.Kill()
	wait()
	_ = syscall.Kill(pid, syscall.SIGKILL)
	// A dead random run directory, of this checkout or another.
	stray := filepath.Join(b.parent(), "run-dead")
	for _, err := range []error{os.Mkdir(stray, 0o700), os.WriteFile(stray+".lock", nil, 0o600)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(stable, "leak")); err != nil {
		t.Fatalf("SIGKILL should have left the directory: %v", err)
	}
	code, out := b.run(`echo "$TMPDIR"; ls "$TMPDIR" | wc -l`)
	if code != 0 || out != stable+"\n0\n" {
		t.Errorf("code=%d out=%q, want %s emptied and reused", code, out, stable)
	}
	b.clean()
}

// Loops of starting and finishing runs: none may see another's file, lose its
// own, or fail to start. Half of them run a command that ends at once, so a
// parent vanishes, or a sweep takes a new lock, under a starting run.
func TestLiveRunsNeverShareADirectory(t *testing.T) {
	b := newBox(t)
	const script = `[ -e "$TMPDIR/tok" ] && echo SHARED; echo $$ >"$TMPDIR/tok"; sleep 0.0$(($$%4)); ` +
		`[ "$(cat "$TMPDIR/tok")" = $$ ] || echo LOST; exit 0`
	var wg sync.WaitGroup
	deadline := time.Now().Add(15 * time.Second)
	for i := range 12 {
		wg.Add(1)
		command := []string{script, "exit 0", "exit 0"}[i%3]
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) && !t.Failed() {
				cmd := exec.Command(os.Args[0], "sh", "-c", command)
				cmd.Env = append(os.Environ(), asHelper+"=1", noRaceSleep, "TMPDIR="+b.base)
				cmd.Dir = b.work
				out, err := cmd.CombinedOutput()
				if err != nil || bytes.Contains(out, []byte("SHARED")) || bytes.Contains(out, []byte("LOST")) {
					t.Errorf("err=%v out=%q", err, out)
				}
			}
		}()
	}
	wg.Wait()
	b.clean()
}

func TestASecondRunGetsItsOwnDirectory(t *testing.T) {
	b := newBox(t)
	stable := b.stable()
	_, wait := b.start(leak + `echo up >"$W/up"; while [ ! -e "$W/go" ]; do sleep 0.02; done; [ -e "$TMPDIR/leak" ]`)
	b.marker("up")
	if code, out := b.run(where); code != 0 || !strings.Contains(out, "is live") || !strings.Contains(out, "/run-") {
		t.Errorf("code=%d out=%q, want a directory of its own beside %s", code, out, stable)
	}
	if err := os.WriteFile(filepath.Join(b.work, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := wait(); code != 0 {
		t.Errorf("the first run lost its file: %d %q", code, out)
	}
	b.clean()
}

func TestRemovesWhatTheCommandMadeHardToRemove(t *testing.T) {
	b := newBox(t)
	outside := filepath.Join(b.work, "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0o444); err != nil {
		t.Fatal(err)
	}
	code, out := b.run(`mkdir -p "$TMPDIR/a/zero" && touch "$TMPDIR/a/zero/f" && chmod 000 "$TMPDIR/a/zero" && ln "$W/outside" "$TMPDIR/a/hard" && chmod 500 "$TMPDIR/a"`)
	if code != 0 {
		t.Errorf("code=%d out=%q", code, out)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o444 {
		t.Errorf("a hard link changed the mode outside: %v %v", info.Mode(), err)
	}
	b.clean()
}

func TestAReplacedRunDirectoryIsOnlyUnlinked(t *testing.T) {
	b := newBox(t)
	target := filepath.Join(b.work, "target")
	if err := os.Mkdir(target, 0o500); err != nil {
		t.Fatal(err)
	}
	code, out := b.run(`rmdir "$TMPDIR" && ln -s "$W/target" "$TMPDIR"`)
	if code != 1 || !strings.Contains(out, "symlink") {
		t.Errorf("code=%d out=%q, want 1 and the link reported", code, out)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o500 {
		t.Errorf("the target changed: %v %v", info, err)
	}
	// The lock is kept while the removal failed; the next run sweeps it up.
	if locks, _ := filepath.Glob(filepath.Join(b.parent(), "*.lock")); len(locks) != 1 {
		t.Errorf("want the lock file kept: %v", locks)
	}
	b.stable()
	b.clean()
}

func TestEndsAStoppedCommandOnTERM(t *testing.T) {
	b := newBox(t)
	cmd, wait := b.start(`echo $$ >"$W/pid"; kill -STOP $$; sleep 20`)
	pid := b.pid("pid")
	for range 500 {
		if out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output(); strings.HasPrefix(string(out), "T") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if code, out := wait(); code != 143 || !dead(pid) {
		t.Errorf("code=%d out=%q, want 143", code, out)
	}
	b.clean()
}

// A '*' in TMPDIR is a name, not a pattern: the sweep stays in its own base.
func TestSweepsOnlyItsOwnBase(t *testing.T) {
	b := newBox(t)
	other := filepath.Join(b.base, "kabc", filepath.Base(b.parent()))
	b.base = filepath.Join(b.base, "ka*c")
	for _, err := range []error{
		os.MkdirAll(filepath.Join(other, "data"), 0o755),
		os.WriteFile(filepath.Join(other, "data.lock"), nil, 0o600),
		os.MkdirAll(filepath.Join(b.parent(), "run-dead"), 0o700),
		os.WriteFile(filepath.Join(b.parent(), "run-dead.lock"), nil, 0o600),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	b.stable()
	b.clean()
	if _, err := os.Stat(filepath.Join(other, "data")); err != nil {
		t.Errorf("another base was swept: %v", err)
	}
}

func TestEndsWhatTheCommandLeftRunning(t *testing.T) {
	for _, start := range []string{
		`sh -c 'trap "echo >$W/termed; exit" TERM; echo $$ >$W/pid; while :; do sleep 0.02; done' & sleep 0.3`,
		`(trap '' TERM; exec sleep 20) & echo $! >"$W/pid"; sleep 0.3`,
	} {
		b := newBox(t)
		code, out := b.run(start + `; exit 3`)
		if pid := b.pid("pid"); code != 3 || !strings.Contains(out, "still running") || !dead(pid) {
			t.Errorf("%s: code=%d out=%q", start, code, out)
		}
		if _, err := os.Stat(filepath.Join(b.work, "termed")); err != nil && !strings.Contains(start, "trap ''") {
			t.Errorf("%s: it got no TERM before KILL", start)
		}
		b.clean()
	}
}

func TestRefusesAParentThatIsNotPrivatelyOurs(t *testing.T) {
	for _, mode := range []fs.FileMode{0o755, fs.ModeSymlink} {
		b := newBox(t)
		victim := b.parent()
		if mode == fs.ModeSymlink {
			victim = filepath.Join(b.work, "victim")
		}
		if err := os.Mkdir(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		if mode == fs.ModeSymlink {
			if err := os.Symlink(victim, b.parent()); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Chmod(victim, mode); err != nil {
			t.Fatal(err)
		}
		code, out := b.run(where)
		if code != 0 || !strings.Contains(out, "vp-gate-run-") {
			t.Errorf("%v: code=%d out=%q, want a private directory", mode, code, out)
		}
		if es, _ := os.ReadDir(victim); len(es) != 0 {
			t.Errorf("%v: the planted directory was used: %v", mode, es)
		}
		if left, _ := filepath.Glob(filepath.Join(b.base, "vp-gate-run-*")); len(left) != 0 {
			t.Errorf("%v: the private directory was left: %v", mode, left)
		}
	}
}

func TestAcceptsASetgidBaseAndLeavesAGitTree(t *testing.T) {
	b := newBox(t)
	if err := os.Chmod(b.base, 0o700|fs.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	b.stable() // the new parent is drwx--S---
	if err := os.Mkdir(filepath.Join(b.base, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out := b.run(where)
	if dir := strings.TrimSpace(out); code != 0 || strings.HasPrefix(dir, b.base) || !testutil.NoGitAncestor(filepath.Dir(dir)) {
		t.Errorf("code=%d out=%q, want a directory outside the git tree", code, out)
	}
}
