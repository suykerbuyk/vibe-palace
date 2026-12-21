// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package gitproc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

var (
	mu     sync.Mutex
	groups = map[int]struct{}{}
	closed bool
)

// prepare puts cmd in its own group and makes its deadline kill the group.
func prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return killGroup(cmd.Process.Pid)
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = waitDelay
	}
}

// killGroup SIGKILLs the group led by pid. A group that is already gone is
// os.ErrProcessDone, which exec treats as "nothing to cancel".
func killGroup(pid int) error {
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// register records a live group. It reports false once KillAll has run, in
// which case the caller kills the group at once (F2: a command started but not
// yet registered when KillAll ran must not survive).
func register(pid int) bool {
	mu.Lock()
	defer mu.Unlock()
	if closed {
		return false
	}
	groups[pid] = struct{}{}
	return true
}

func deregister(pid int) {
	mu.Lock()
	delete(groups, pid)
	mu.Unlock()
}

// KillAll ends every live group and refuses new ones: a group registered
// afterwards is killed immediately. It is TERMINAL for the process: nothing
// reopens the registry, so it is only for the shutdown path of a process that is
// about to exit (the CLI signal handler, and the MCP servers' return, which is
// the end of the process). A process that kept running git after calling it
// would have every later command killed at once. Tests that must stay running
// use KillLive.
func KillAll() {
	mu.Lock()
	closed = true
	mu.Unlock()
	KillLive()
}

// KillLive SIGKILLs every currently registered group without closing the
// registry. KillAll is KillLive plus the close; tests use KillLive so the
// registry stays open.
func KillLive() {
	mu.Lock()
	pids := make([]int, 0, len(groups))
	for pid := range groups {
		pids = append(pids, pid)
	}
	mu.Unlock()
	for _, pid := range pids {
		_ = killGroup(pid)
	}
}

// LiveGroups is the number of registered groups (for tests that must wait
// until a command is running before they interrupt it).
func LiveGroups() int {
	mu.Lock()
	defer mu.Unlock()
	return len(groups)
}

// pipeCopy is one of cmd's output streams, run through a pipe this package owns
// so that cmd.Wait returns when the LEADER exits and does not wait on a child
// that still holds the pipe (os/exec would, for any writer that is not an
// *os.File). The group is killed between the two, which is what frees the pipe.
type pipeCopy struct {
	r, w *os.File
	dst  io.Writer
}

// Run starts cmd in its own group, waits for it and cleans its group up.
//
// Order matters: the leader is waited for first; its group is then killed (a
// child of an exited git must not keep the pipe, and a deadline has already
// killed it); only then is the output drained, for at most cmd.WaitDelay (a
// holder that left the group by setsid is out of reach of the kill).
func Run(cmd *exec.Cmd) error {
	prepare(cmd)
	var copies []*pipeCopy
	own := func(field *io.Writer, shared *pipeCopy) *pipeCopy {
		w := *field
		if w == nil {
			return nil
		}
		if _, isFile := w.(*os.File); isFile {
			return nil
		}
		if shared != nil && shared.dst == w {
			*field = shared.w
			return shared
		}
		r, pw, err := os.Pipe()
		if err != nil {
			return nil
		}
		pc := &pipeCopy{r: r, w: pw, dst: w}
		copies = append(copies, pc)
		*field = pw
		return pc
	}
	pc := own(&cmd.Stdout, nil)
	own(&cmd.Stderr, pc)
	closePipes := func() {
		for _, c := range copies {
			c.r.Close()
			c.w.Close()
		}
	}
	if err := cmd.Start(); err != nil {
		closePipes()
		return err
	}
	for _, c := range copies {
		c.w.Close() // the child holds the write end now
	}
	var wg sync.WaitGroup
	for _, c := range copies {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = io.Copy(c.dst, c.r) }()
	}
	pid := cmd.Process.Pid
	if !register(pid) {
		_ = killGroup(pid)
	}
	waitErr := cmd.Wait()
	_ = killGroup(pid)
	deregister(pid)

	drained := make(chan struct{})
	go func() { wg.Wait(); close(drained) }()
	held := false
	select {
	case <-drained:
	case <-time.After(cmd.WaitDelay):
		// A process outside the group still holds the pipe. Stop waiting; what
		// was read so far is kept.
		held = true
		for _, c := range copies {
			c.r.Close()
		}
		<-drained
	}
	for _, c := range copies {
		c.r.Close()
	}
	if held && waitErr == nil {
		OnWarn(fmt.Sprintf("%s exited successfully but a process outside its group held its output open past %s; stopped waiting for it", cmd.Path, cmd.WaitDelay))
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		OnWarn(fmt.Sprintf("%s exited successfully but a child process held its standard input open past %s", cmd.Path, cmd.WaitDelay))
		return nil
	}
	return waitErr
}

// Output is cmd.Output() under Run's process-group handling: standard output
// is returned, and an *exec.ExitError carries the captured standard error when
// cmd.Stderr was not set.
func Output(cmd *exec.Cmd) ([]byte, error) {
	if cmd.Stdout != nil {
		return nil, errors.New("gitproc: Stdout already set")
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	var errBuf bytes.Buffer
	captured := cmd.Stderr == nil
	if captured {
		cmd.Stderr = &errBuf
	}
	err := Run(cmd)
	var ee *exec.ExitError
	if captured && errors.As(err, &ee) {
		ee.Stderr = errBuf.Bytes()
	}
	return out.Bytes(), err
}

// CombinedOutput is cmd.CombinedOutput() under Run's handling.
func CombinedOutput(cmd *exec.Cmd) ([]byte, error) {
	if cmd.Stdout != nil {
		return nil, errors.New("gitproc: Stdout already set")
	}
	if cmd.Stderr != nil {
		return nil, errors.New("gitproc: Stderr already set")
	}
	var b bytes.Buffer
	cmd.Stdout = &b
	cmd.Stderr = &b
	err := Run(cmd)
	return b.Bytes(), err
}

var sigStop chan struct{}

// InstallSignalHandlers makes SIGINT, SIGTERM, SIGHUP and SIGQUIT end every
// live git group, then die by that same signal as vp does today (so a shell sees
// the signal, not an exit code). A signal that was already ignored when vp
// started (nohup, a background job) is left ignored: installing a handler would
// un-ignore it. Call RemoveSignalHandlers where something else owns shutdown.
func InstallSignalHandlers() {
	mu.Lock()
	defer mu.Unlock()
	if sigStop != nil {
		return
	}
	var active []os.Signal
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		if !signal.Ignored(s) {
			active = append(active, s)
		}
	}
	if len(active) == 0 {
		return
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, active...)
	stop := make(chan struct{})
	sigStop = stop
	go func() {
		select {
		case s := <-ch:
			KillAll()
			signal.Reset(s)
			_ = syscall.Kill(os.Getpid(), s.(syscall.Signal))
			// The signal is delivered asynchronously; do not run on meanwhile.
			select {}
		case <-stop:
			signal.Stop(ch)
		}
	}()
}

// RemoveSignalHandlers undoes InstallSignalHandlers (for the MCP servers,
// which own their shutdown and call KillAll from it).
func RemoveSignalHandlers() {
	mu.Lock()
	defer mu.Unlock()
	if sigStop != nil {
		close(sigStop)
		sigStop = nil
	}
}
