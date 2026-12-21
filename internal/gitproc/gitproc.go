// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package gitproc runs a git subprocess so that its deadline, and a vp
// shutdown, end the WHOLE process tree and not only the git process.
//
// # Why
//
// exec.CommandContext kills only the process it started. Git's children (ssh,
// pack-objects, a clean/smudge filter, a credential helper) keep the output
// pipe open, so CombinedOutput waits for the last of them: a push over a
// stalled link was not cut at its limit, and the vault lock was held for as
// long as the orphaned ssh lived.
//
// # What it does (unix)
//
// The command runs in its own process group; the deadline's Cancel is SIGKILL
// to the whole group; WaitDelay bounds the wait on a pipe held by a process
// that left the group (setsid); the group is killed once more after Wait
// returns, so a child that outlived an exited git does not keep the pipe. Every
// live group is registered, so KillAll can end them when vp is interrupted or
// shut down. A git that exited 0 and then hit WaitDelay is reported as success
// (plus a warning through OnWarn), never as a failure: a push that landed must
// not be rolled back.
//
// The command must be built with exec.CommandContext (every site that has a
// deadline already is; internal/sourceaudit enforces it): the group kill is
// installed as the command's Cancel, which os/exec refuses on any other command.
//
// # Honest limits
//
//   - If vp itself is SIGKILLed, or something kills vp's whole process group,
//     the children are in another group and can orphan until ssh's keepalive
//     expires. They hold no vp lock: the vault lock file is opened by
//     os.OpenFile, which sets O_CLOEXEC.
//   - On a platform without process groups (Windows, anything !unix) every
//     function here is exactly the plain os/exec call: no group, no WaitDelay,
//     no registry. Git for Windows' launcher spawns the real git, so a
//     WaitDelay could release the vault lock under a live writer. A job object
//     is deferred.
package gitproc

import (
	"log/slog"
	"time"
)

// waitDelay is the backstop on the wait for a pipe held by a process that is
// not in the command's group.
const waitDelay = 5 * time.Second

// OnWarn receives the one-line warning for a git that succeeded but left a
// pipe held (see the package comment). The default logs it; a test replaces it.
var OnWarn = func(msg string) { slog.Warn(msg) }
