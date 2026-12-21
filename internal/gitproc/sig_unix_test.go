// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package gitproc

import (
	"os/signal"
	"syscall"
)

func signalIgnoreHUP() { signal.Ignore(syscall.SIGHUP) }
