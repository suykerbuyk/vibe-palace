// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build !unix

// Command gatetmp only runs its command where it is not on unix; see
// main_unix.go. The per-package guard in internal/testutil still applies.
package main

import (
	"fmt"
	"os"
	"os/exec"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "gatetmp: usage: gatetmp command [argument...]")
		os.Exit(2)
	}
	cmd := exec.Command(os.Args[1], os.Args[2:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "gatetmp:", err)
		os.Exit(127)
	}
	_ = cmd.Wait()
	os.Exit(cmd.ProcessState.ExitCode())
}
