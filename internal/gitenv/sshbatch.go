// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package gitenv

import (
	"regexp"
	"strings"
)

// batchModeOpt is the ssh option that makes ssh fail instead of prompting for
// a passphrase, a password or a host key. GIT_TERMINAL_PROMPT=0 stops git's own
// credential prompt but not ssh's, so a network call without it can hang on a
// terminal nobody is watching.
const batchModeOpt = "-o BatchMode=yes"

// keepaliveOpts make ssh notice a dead link: ServerAliveInterval seconds of
// silence, ServerAliveCountMax unanswered probes (about a minute in all), and a
// bound on the TCP connect. A slow live link is not touched. They are APPENDED
// unconditionally, with no detection of the operator's own: ssh takes the FIRST
// value of a repeated -o on its command line, so an operator's own
// `-o ServerAliveInterval=60` already in the command comes first and wins, and
// the command line beats ssh_config. What an operator loses is the ssh_config
// value of these three keys; that is the accepted stance.
const keepaliveOpts = "-o ServerAliveInterval=15 -o ServerAliveCountMax=4 -o ConnectTimeout=20"

// SSHBatchModeOverride composes ssh BatchMode for a git subprocess WITHOUT
// replacing the operator's own ssh command. env is the environment the
// subprocess would otherwise get (os.Environ()); the result is the variables
// to append after it — os/exec keeps the last value of a duplicated key — and
// any `-c` arguments to put before the git subcommand.
//
//  1. GIT_SSH_COMMAND is set: BatchMode is appended to it, so an operator's
//     `ssh -i <key> -o IdentitiesOnly=yes -o IdentityAgent=none` survives.
//  2. Else core.sshCommand (the caller looks it up and passes it) is set: it
//     is passed back as `-c core.sshCommand=<that> -o BatchMode=yes`.
//  3. Else GIT_SSH is set: nothing changes. GIT_SSH names a program, not a
//     command line (it may be plink), so there is no safe place to add an ssh
//     option, and setting GIT_SSH_COMMAND would silently override it.
//  4. Else GIT_SSH_COMMAND='ssh -o BatchMode=yes'.
//
// In cases 1, 2 and 4 the keepalive options (keepaliveOpts) follow BatchMode.
// A command that already passes a BatchMode option keeps it as it is.
func SSHBatchModeOverride(env []string, coreSSHCommand string) (override []string, configArgs []string) {
	var sshCommand, gitSSH string
	for _, kv := range env {
		name, val, _ := strings.Cut(kv, "=")
		switch name {
		case "GIT_SSH_COMMAND":
			sshCommand = val
		case "GIT_SSH":
			gitSSH = val
		}
	}
	switch {
	case strings.TrimSpace(sshCommand) != "":
		return []string{"GIT_SSH_COMMAND=" + appendBatchMode(sshCommand)}, nil
	case strings.TrimSpace(coreSSHCommand) != "":
		return nil, []string{"-c", "core.sshCommand=" + appendBatchMode(coreSSHCommand)}
	case gitSSH != "":
		return nil, nil
	default:
		return []string{"GIT_SSH_COMMAND=ssh " + batchModeOpt + " " + keepaliveOpts}, nil
	}
}

// hasBatchModeOpt matches an ssh BatchMode OPTION (`-o BatchMode=yes`,
// `-oBatchMode no`; ssh keywords are case-insensitive), never the word inside
// a path: a key or a directory named "...BatchMode..." must not suppress it.
var hasBatchModeOpt = regexp.MustCompile(`(?i)(^|\s)-o\s*batchmode(\s*=|\s)`)

func appendBatchMode(cmd string) string {
	if !hasBatchModeOpt.MatchString(cmd) {
		cmd = strings.TrimRight(cmd, " ") + " " + batchModeOpt
	}
	return strings.TrimRight(cmd, " ") + " " + keepaliveOpts
}
