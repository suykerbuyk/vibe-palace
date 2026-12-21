// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !unix

package gitproc

import "os/exec"

// Without process groups every function is the plain os/exec call: the
// behaviour vp had before this package, exactly (no group, no WaitDelay).

// Run is cmd.Run().
func Run(cmd *exec.Cmd) error { return cmd.Run() }

// Output is cmd.Output().
func Output(cmd *exec.Cmd) ([]byte, error) { return cmd.Output() }

// CombinedOutput is cmd.CombinedOutput().
func CombinedOutput(cmd *exec.Cmd) ([]byte, error) { return cmd.CombinedOutput() }

// KillAll is a no-op here.
func KillAll() {}

// KillLive is a no-op here.
func KillLive() {}

// LiveGroups is always 0 here.
func LiveGroups() int { return 0 }

// InstallSignalHandlers is a no-op here.
func InstallSignalHandlers() {}

// RemoveSignalHandlers is a no-op here.
func RemoveSignalHandlers() {}
