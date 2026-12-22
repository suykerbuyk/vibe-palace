// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package gitenv

import "strings"

// globalOptsWithValue are git's global options whose value is the NEXT
// argument when not written `--opt=value`. `-c` and `-C` always take a
// separate argument.
var globalOptsWithValue = map[string]bool{
	"-c": true, "-C": true,
	"--git-dir": true, "--work-tree": true, "--namespace": true,
	"--super-prefix": true, "--config-env": true,
}

// Subcommand returns the git subcommand in args, skipping git's global
// options (`-c k=v`, `-C dir`, `--git-dir <d>`, `--literal-pathspecs`,
// `--no-pager`, ...). It returns "" when args holds no subcommand. Anything
// before the first non-option argument is a global option.
func Subcommand(args []string) string {
	if i := SubcommandIndex(args); i >= 0 {
		return args[i]
	}
	return ""
}

// SubcommandIndex is the position of the subcommand in args, or -1 when args
// holds none. An option's value spelled like a subcommand is not one.
func SubcommandIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			return i
		}
		if globalOptsWithValue[a] {
			i++ // the option's own value
		}
	}
	return -1
}

// networkSubcommands are the git subcommands that open an ssh connection to a
// remote: the ones that can hang on a stalled link or on an ssh prompt.
var networkSubcommands = map[string]bool{
	"fetch": true, "push": true, "pull": true, "clone": true, "ls-remote": true,
}

// IsNetworkSubcommand reports whether the git subcommand in args talks to a
// remote, and so needs ssh BatchMode and keepalives.
func IsNetworkSubcommand(args []string) bool { return networkSubcommands[Subcommand(args)] }
