// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package gitenv

import "testing"

func TestSubcommandAndNetwork(t *testing.T) {
	rows := []struct {
		args []string
		sub  string
		net  bool
	}{
		{[]string{"fetch", "origin", "main"}, "fetch", true},
		{[]string{"push", "origin"}, "push", true},
		{[]string{"pull", "--ff-only"}, "pull", true},
		{[]string{"clone", "u", "d"}, "clone", true},
		{[]string{"ls-remote", "--exit-code", "origin"}, "ls-remote", true},
		{[]string{"-c", "core.x=fetch", "status"}, "status", false}, // a -c VALUE that spells a verb
		{[]string{"-c", "a=b", "-c", "c=d", "fetch", "r"}, "fetch", true},
		{[]string{"-C", "push", "status"}, "status", false}, // a -C DIR named like a verb
		{[]string{"-C", "/x", "--literal-pathspecs", "push"}, "push", true},
		{[]string{"--no-pager", "--git-dir", "fetch", "log"}, "log", false},
		{[]string{"--git-dir=/x", "--work-tree", "/y", "pull"}, "pull", true},
		{[]string{"status", "fetch"}, "status", false}, // a later arg that spells a verb
		{[]string{"commit", "-m", "push"}, "commit", false},
		{[]string{"check-ignore", "--stdin"}, "check-ignore", false},
		{[]string{"-c", "k=v"}, "", false},
		{nil, "", false},
	}
	for _, r := range rows {
		if got := Subcommand(r.args); got != r.sub {
			t.Errorf("Subcommand(%q) = %q, want %q", r.args, got, r.sub)
		}
		if got := IsNetworkSubcommand(r.args); got != r.net {
			t.Errorf("IsNetworkSubcommand(%q) = %v, want %v", r.args, got, r.net)
		}
	}
}
