// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// R3 slice 2: `vp vault clone --bind` registers the clone it binds, in the same
// config write, and refuses a clone of a vault the host already knows BEFORE it
// makes any directory.

// publishB gives vault B an id and publishes it, as a host that backfilled would.
func (f *cloneFixture) publishB(t *testing.T) string {
	t.Helper()
	id := giveID(t, f.B, "quantum")
	rebindGit(t, f.B, "add", "-A")
	rebindGit(t, f.B, "commit", "-qm", "identity")
	for _, r := range []string{"origin", "mirror"} {
		rebindGit(t, f.B, "push", "-q", r, "main")
	}
	return id
}

func TestCloneBindRegistersTheCloneInTheSameWrite(t *testing.T) {
	f := newCloneFixture(t)
	gid := giveID(t, f.global, "personal")
	qid := f.publishB(t)
	pre := bindRead(t, f.cfg)
	if _, err := CloneVault(context.Background(), f.req("qa", "orch")); err != nil {
		t.Fatal(err)
	}
	reg := registryOfConfig(t)
	if len(reg) != 2 {
		t.Fatalf("the clone and the host default are registered: %+v", reg)
	}
	if d := entryByLabelT(t, reg, "personal"); !d.Default || d.ID != gid {
		t.Errorf("default = %+v", d)
	}
	if q := entryByLabelT(t, reg, "quantum"); q.ID != qid || q.Path != f.target || q.Mirror || q.Default {
		t.Errorf("clone = %+v", q)
	}
	if b := bindRead(t, f.cfg+".bak"); b != pre {
		t.Errorf("one write: the .bak is the pre-clone config, got\n%s", b)
	}
	if got := bindRead(t, f.cfg); !strings.Contains(got, `qa = "`+f.target+`"`) || !strings.Contains(got, `orch = "`+f.target+`"`) {
		t.Errorf("both projects are still bound:\n%s", got)
	}
}

func TestCloneBindOfAKnownVaultsCloneRefusesBeforeAnyDirectoryExists(t *testing.T) {
	f := newCloneFixture(t)
	giveID(t, f.global, "personal")
	f.publishB(t)
	// Another path this host already binds a project to holds vault B's id.
	known := copyManifest(t, f.B, rebindVault(t, filepath.Join(f.home, "already-known")))
	rebindWrite(t, f.cfg, bindRead(t, f.cfg)+"\n[project_vaults]\nearlier = \""+known+"\"\n")
	pre := bindRead(t, f.cfg)
	_, err := CloneVault(context.Background(), f.req("qa"))
	if err == nil || !strings.Contains(err.Error(), "clone of a vault this host already knows") {
		t.Fatalf("want the shared-id refusal, got %v", err)
	}
	f.assertNothingWritten(t, pre)
}
