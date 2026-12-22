// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package gitproctest

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// aliveIn over a fake procfs. The pid is this process (so kill(pid, 0) succeeds):
// the verdict must come from the procfs. Mutation: fall back to kill(pid, 0) on a
// missing entry and the "entry gone" row reports alive, which is the flap that
// failed the survivor checks under load.
func TestAliveInReadsTheProcfsVerdict(t *testing.T) {
	self := os.Getpid()
	mk := func(withSelf bool, stat string) string {
		root := t.TempDir()
		if withSelf {
			_ = os.Mkdir(filepath.Join(root, "self"), 0o755)
		}
		if stat != "" {
			d := filepath.Join(root, strconv.Itoa(self))
			_ = os.Mkdir(d, 0o755)
			_ = os.WriteFile(filepath.Join(d, "stat"), []byte(stat), 0o644)
		}
		return root
	}
	rows := []struct {
		name string
		root string
		want bool
	}{
		{"running", mk(true, "1 (sleep) S 0 0\n"), true},
		{"zombie", mk(true, "1 (sleep) Z 0 0\n"), false},
		{"comm with a paren and a space", mk(true, "1 (a) b) Z 0 0\n"), false},
		{"entry gone, procfs present", mk(true, ""), false},
		{"no procfs at all falls back to kill", mk(false, ""), true},
	}
	for _, r := range rows {
		if got := aliveIn(r.root, self); got != r.want {
			t.Errorf("%s: aliveIn = %v, want %v", r.name, got, r.want)
		}
	}
	if aliveIn("/proc", 0) || aliveIn("/proc", -5) {
		t.Error("a non-positive pid is never alive")
	}
}
