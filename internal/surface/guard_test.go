// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package surface

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// We are, by construction, running under `go test` here, so
// runningUnderGoTest() is true for every case below.

func TestGuardTestVaultWrite_PanicsOnNonTempVault(t *testing.T) {
	// A vault path well outside os.TempDir() must panic.
	nonTemp := filepath.Join(string(filepath.Separator), "home", "someone", "obsidian", "real-vault")
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic on non-temp vault write under test, got none")
		}
	}()
	GuardTestVaultWrite(nonTemp, filepath.Join(nonTemp, "Projects", "p", ".surface"))
}

func TestGuardTestVaultWrite_AllowsTempVault(t *testing.T) {
	// t.TempDir() lives under os.TempDir(); the guard must not fire.
	vault := t.TempDir()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("unexpected panic on temp vault write: %v", r)
		}
	}()
	GuardTestVaultWrite(vault, filepath.Join(vault, "Projects", "demo", ".surface"))
}

func TestGuardTestVaultWrite_OverrideBypasses(t *testing.T) {
	t.Setenv(allowNonTempVaultEnv, "1")
	nonTemp := filepath.Join(string(filepath.Separator), "home", "someone", "obsidian", "real-vault")
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("override should suppress panic, got: %v", r)
		}
	}()
	GuardTestVaultWrite(nonTemp, filepath.Join(nonTemp, "Projects", "p", ".surface"))
}

func TestGuardTestVaultWrite_EmptyVaultNoPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("empty vault path should be a no-op, got: %v", r)
		}
	}()
	GuardTestVaultWrite("", "")
}

// TestStampForPath_GuardsNonTempVaultUnderTest used to live here. The guard no
// longer runs from StampForPath — it is seated at the first statement of
// atomicfile.writeAtomic and storage.appendUnderLock — so an end-to-end arm
// cannot live in package surface, which is BELOW both of them. Its job is done
// by TestWriteAtomicRefusesAmbientVaultUnderTest (internal/atomicfile),
// TestAppendUnderLockRefusesAmbientVault (internal/storage) and
// TestVaultfsWriteRefusesAmbientVault_NoStorageLink (internal/templates).

// mustPanic runs f and fails unless it panics, returning the recovered value so
// the caller can assert on the message.
func mustPanic(t *testing.T, what string, f func()) (recovered any) {
	t.Helper()
	defer func() {
		recovered = recover()
		if recovered == nil {
			t.Fatalf("%s: expected a panic, got none", what)
		}
	}()
	f()
	return nil
}

// mustNotPanic runs f and fails if it panics.
func mustNotPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s: unexpected panic: %v", what, r)
		}
	}()
	f()
}

// TestGuardTestVaultWrite_RefusesAmbientRootEvenUnderTempDir is arm A. The
// ambient root is injected as a TEMP directory on purpose: arm B cannot fire on
// a temp path, so a panic here can only have come from arm A.
//
// The different_root sub-test is the non-vacuity control and must stay in the
// same package run: without it, this test passes against a guard that panics
// unconditionally.
func TestGuardTestVaultWrite_RefusesAmbientRootEvenUnderTempDir(t *testing.T) {
	t.Run("equal_root", func(t *testing.T) {
		root := t.TempDir()
		restore := SetAmbientVaultRoot(root)
		defer restore()
		if !pathUnderTempDir(root) {
			t.Fatalf("fixture invariant broken: ambient root %q is not under os.TempDir(), so arm B could fire", root)
		}
		r := mustPanic(t, "write for the ambient vault root", func() {
			GuardTestVaultWrite(root, filepath.Join(root, "Projects", "p", ".surface"))
		})
		// ARM A's OWN text. The path arm (A') also refuses a target inside the
		// ambient root, with different text ("a write inside ..."); asserting only
		// the generic phrase would let this row stay green with arm A deleted.
		if msg, _ := r.(string); !strings.Contains(msg, "a write to the CONFIGURED vault") {
			t.Errorf("panic did not come from arm A: %v", r)
		}
	})

	t.Run("different_root", func(t *testing.T) {
		ambient := t.TempDir()
		target := t.TempDir()
		restore := SetAmbientVaultRoot(ambient)
		defer restore()
		if ambient == target {
			t.Fatal("fixture invariant broken: ambient and target are the same directory")
		}
		mustNotPanic(t, "write for a root that is not the ambient one", func() {
			GuardTestVaultWrite(target, filepath.Join(target, "Projects", "p", ".surface"))
		})
	})
}

// TestGuardTestVaultWrite_RefusesAmbientRootThroughASymlink is arm A's symlink
// arm. The fixture is the case that matters: an ALIAS of the configured vault
// and the real vault BOTH under the temp root, so arm B allows the write and
// only a symlink-resolving arm A can refuse it.
func TestGuardTestVaultWrite_RefusesAmbientRootThroughASymlink(t *testing.T) {
	real := filepath.Join(t.TempDir(), "real-vault")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatalf("mkdir real vault: %v", err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	restore := SetAmbientVaultRoot(real)
	defer restore()

	// Non-vacuity, asserted rather than assumed: the two spellings differ, and
	// arm B would have allowed this write, so a pass cannot come from arm B.
	if alias == real {
		t.Fatal("fixture invariant broken: alias and real are the same string")
	}
	if !pathUnderTempDir(alias) {
		t.Fatalf("fixture invariant broken: alias %q is not under os.TempDir(), so arm B could fire", alias)
	}

	r := mustPanic(t, fmt.Sprintf("alias %q of ambient root %q", alias, real), func() {
		GuardTestVaultWrite(alias, filepath.Join(alias, "Projects", "p", "x.md"))
	})
	// ARM A's OWN text (see equal_root): the path arm would also refuse this.
	if msg, _ := r.(string); !strings.Contains(msg, "a write to the CONFIGURED vault") {
		t.Errorf("panic did not come from arm A: %v", r)
	}
}

// TestGuardTestVaultWrite_AmbientRootIgnoresOverrideEnv pins that arm A is NOT
// waivable.
//
// 🔴 FIXTURE INVARIANT: the target MUST equal the injected ambient root. With
// any other path arm A never fires, so moving the override above arm A changes
// nothing and this test would pass under its own mutation. A temp root is also
// required so arm B cannot fire and mask the result.
func TestGuardTestVaultWrite_AmbientRootIgnoresOverrideEnv(t *testing.T) {
	root := t.TempDir()
	t.Setenv(allowNonTempVaultEnv, "1")
	restore := SetAmbientVaultRoot(root)
	defer restore()
	if !pathUnderTempDir(root) {
		t.Fatalf("fixture invariant broken: root %q is not under os.TempDir()", root)
	}

	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s must not waive the ambient-root refusal, but no panic occurred (A=%s T=%s)",
				allowNonTempVaultEnv, root, root)
		}
	}()
	GuardTestVaultWrite(root, filepath.Join(root, "Projects", "p", ".surface"))
}

// TestGuardTestVaultWrite_AmbientRootEmptyDoesNotFire pins the no-vault-
// configured case, and with it the clause ordering: sameRoot must never be
// handed an empty root.
//
// 🔴 The vaultPath MUST be non-empty. With both sides empty the guard returns
// at clause (1) and the mutation is invisible.
func TestGuardTestVaultWrite_AmbientRootEmptyDoesNotFire(t *testing.T) {
	restore := SetAmbientVaultRoot("")
	defer restore()
	vault := t.TempDir()
	t.Logf("fixture: vaultPath=%q ambient=%q", vault, "")
	if vault == "" {
		t.Fatal("fixture invariant broken: vaultPath must be non-empty")
	}
	mustNotPanic(t, "write with no ambient root configured", func() {
		GuardTestVaultWrite(vault, filepath.Join(vault, "Projects", "p", ".surface"))
	})
}

// TestGuardTestVaultCommit_RefusesAmbientRoot is the commit guard's one arm.
//
// The ambient root is injected as a TEMP directory deliberately: this guard has
// no non-temp arm, so a temp root proves the refusal came from the ambient
// comparison and from nothing else.
func TestGuardTestVaultCommit_RefusesAmbientRoot(t *testing.T) {
	t.Run("equal_root", func(t *testing.T) {
		root := t.TempDir()
		restore := SetAmbientVaultRoot(root)
		defer restore()
		r := mustPanic(t, "commit to the ambient vault root", func() {
			GuardTestVaultCommit(root, "testSeat")
		})
		msg, _ := r.(string)
		if !strings.Contains(msg, "COMMIT") {
			t.Errorf("panic is not the commit refusal: %v", r)
		}
		if !strings.Contains(msg, "testSeat") {
			t.Errorf("panic does not name the seat: %v", r)
		}
	})

	// Non-vacuity control: without it this test passes against a guard that
	// panics unconditionally.
	t.Run("different_root", func(t *testing.T) {
		ambient := t.TempDir()
		target := t.TempDir()
		restore := SetAmbientVaultRoot(ambient)
		defer restore()
		if ambient == target {
			t.Fatal("fixture invariant broken: ambient and target are the same directory")
		}
		mustNotPanic(t, "commit to a root that is not the ambient one", func() {
			GuardTestVaultCommit(target, "testSeat")
		})
	})
}

// TestGuardTestVaultCommit_HasNoWaivableArm pins that this guard ignores
// VP_ALLOW_NONTEMP_VAULT. That variable is the escape hatch for a vault outside
// the OS temp dir, which is the WRITE guard's arm B; nothing legitimately
// commits the configured vault under test, so there is nothing to waive.
//
// 🔴 FIXTURE INVARIANT: the target MUST equal the injected ambient root, or the
// guard never fires and this row would pass under its own mutation.
func TestGuardTestVaultCommit_HasNoWaivableArm(t *testing.T) {
	root := t.TempDir()
	t.Setenv(allowNonTempVaultEnv, "1")
	restore := SetAmbientVaultRoot(root)
	defer restore()

	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s must not waive the commit refusal, but no panic occurred (A=%s T=%s)",
				allowNonTempVaultEnv, root, root)
		}
	}()
	GuardTestVaultCommit(root, "testSeat")
}

// TestAmbientVaultRootUnderTest_EmptyRootIsNotAMatch pins the clause that keeps
// sameRoot off an empty string. filepath.Abs("") is the process cwd, and
// sameRoot panics on an empty argument rather than comparing it.
func TestAmbientVaultRootUnderTest_EmptyRootIsNotAMatch(t *testing.T) {
	restore := SetAmbientVaultRoot(t.TempDir())
	defer restore()
	mustNotPanic(t, "empty root", func() {
		if AmbientVaultRootUnderTest("") {
			t.Error("an empty root matched the ambient root")
		}
	})
}

// TestAmbientVaultRootUnderTest_NoAmbientRootIsNotAMatch pins the other guard
// clause: with no configured vault there is nothing to compare, and sameRoot
// must not be reached.
func TestAmbientVaultRootUnderTest_NoAmbientRootIsNotAMatch(t *testing.T) {
	restore := SetAmbientVaultRoot("")
	defer restore()
	vault := t.TempDir()
	mustNotPanic(t, "no ambient root configured", func() {
		if AmbientVaultRootUnderTest(vault) {
			t.Error("matched with no ambient root configured")
		}
	})
}

// ---- empty-vaultPath: the path-based arm A --------------------------------
//
// Callers that write host-local, git-ignored files inside the vault (the derived
// index, the embed cache, the rename-pending record) pass vaultPath == "" so no
// .surface stamp is written. The vault-root arm cannot see those, so with an
// empty vaultPath arm A judges the write PATH against the ambient root.
//
// Every ambient root below is a t.TempDir(): nothing here reads the operator's
// configuration or touches the real vault.

func TestGuardTestVaultWrite_EmptyVault_RefusesPathInsideAmbient(t *testing.T) { // S1
	root := t.TempDir()
	restore := SetAmbientVaultRoot(root)
	defer restore()
	r := mustPanic(t, "empty-vaultPath write inside the ambient root", func() {
		GuardTestVaultWrite("", filepath.Join(root, "palace", ".local", "index", "p", "chunks.jsonl"))
	})
	if msg, _ := r.(string); !strings.Contains(msg, "CONFIGURED vault") {
		t.Errorf("panic came from the wrong arm: %v", r)
	}
}

func TestGuardTestVaultWrite_EmptyVault_AllowsPathOutsideAmbient(t *testing.T) { // S2
	ambient, other := t.TempDir(), t.TempDir()
	restore := SetAmbientVaultRoot(ambient)
	defer restore()
	mustNotPanic(t, "empty-vaultPath write outside the ambient root", func() {
		GuardTestVaultWrite("", filepath.Join(other, "x"))
	})
	// A sibling that merely shares a name prefix is not inside the root.
	mustNotPanic(t, "empty-vaultPath write beside the ambient root", func() {
		GuardTestVaultWrite("", ambient+"-sibling/x")
	})
}

func TestGuardTestVaultWrite_EmptyVault_EmptyWritePathNoPanic(t *testing.T) { // S3
	restore := SetAmbientVaultRoot(t.TempDir())
	defer restore()
	mustNotPanic(t, `GuardTestVaultWrite("", "")`, func() { GuardTestVaultWrite("", "") })
}

// S4: an ALIAS of the ambient root, with a leaf that does not exist yet. The
// first write of a store is exactly this case, and filepath.Abs alone would
// compare the alias spelling against the root and miss it.
func TestGuardTestVaultWrite_EmptyVault_RefusesAliasedPathNotYetCreated(t *testing.T) {
	real := filepath.Join(t.TempDir(), "real-vault")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	restore := SetAmbientVaultRoot(real)
	defer restore()
	mustPanic(t, "empty-vaultPath write through an alias, leaf not yet created", func() {
		GuardTestVaultWrite("", filepath.Join(alias, "palace", ".local", "new", "leaf"))
	})
}

func TestGuardTestVaultWrite_EmptyVault_NoAmbientRootRefusesNothing(t *testing.T) { // S5
	restore := SetAmbientVaultRoot("")
	defer restore()
	mustNotPanic(t, "empty-vaultPath write with no ambient root", func() {
		GuardTestVaultWrite("", filepath.Join(t.TempDir(), "x"))
		GuardTestVaultWrite("", "relative/x")
	})
}

func TestGuardTestVaultWrite_EmptyVault_NotWaivedByOverride(t *testing.T) { // S6
	t.Setenv(allowNonTempVaultEnv, "1")
	root := t.TempDir()
	restore := SetAmbientVaultRoot(root)
	defer restore()
	mustPanic(t, "override does not waive the path arm", func() {
		GuardTestVaultWrite("", filepath.Join(root, "x"))
	})
}

// GuardTestPathWrite is the exported form the non-atomicfile seats call.
func TestGuardTestPathWrite(t *testing.T) {
	root := t.TempDir()
	restore := SetAmbientVaultRoot(root)
	defer restore()
	mustPanic(t, "the ambient root itself", func() { GuardTestPathWrite(root) })
	mustPanic(t, "a path beneath it", func() { GuardTestPathWrite(filepath.Join(root, "a", "b")) })
	mustNotPanic(t, "a path elsewhere", func() { GuardTestPathWrite(filepath.Join(t.TempDir(), "a")) })
	mustNotPanic(t, "an empty path", func() { GuardTestPathWrite("") })
}

func TestIsTripwirePanic(t *testing.T) {
	msg := "vp: refusing a write to the CONFIGURED vault under test"
	for _, c := range []struct {
		name string
		v    any
		want bool
	}{
		{"string", msg, true},
		{"error", fmt.Errorf("%s", msg), true},
		{"error wrapping the tripwire", fmt.Errorf("outer: %w", fmt.Errorf("%s", msg)), true},
		{"unrelated string", "sweep kaboom", false},
		{"unrelated error", fmt.Errorf("sweep kaboom"), false},
		{"error that only mentions the prefix", fmt.Errorf("saw %q in a log", msg), false},
		{"int", 42, false},
		{"nil", nil, false},
	} {
		if got := IsTripwirePanic(c.v); got != c.want {
			t.Errorf("%s: IsTripwirePanic = %v, want %v", c.name, got, c.want)
		}
	}
}
