// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import "testing"

// SpyDiscoveryForTest replaces the two discovery seams (discoverProbe and
// discoverInventoryFn) with wrappers that call onProbe / onInventory with the path
// first and then run the real implementation. It returns a restore func.
//
// It exists only because the seams are unexported and the hook tests that must prove
// "a hook never enumerates vaults" live in package main (cmd/vp), which cannot reach
// them. It is a test hook: production code never calls it (a call outside a go test
// binary panics, testing.Testing(), like surface.GuardTestVaultWrite), and a test that wants "never
// called" passes callbacks that fail the test. Not safe for parallel tests (it swaps
// package-level vars, like the in-package observeSeams helper).
func SpyDiscoveryForTest(onProbe, onInventory func(path string)) (restore func()) {
	if !testing.Testing() {
		panic("storage.SpyDiscoveryForTest is a test hook and may only be called from a go test binary")
	}
	oldP, oldI := discoverProbe, discoverInventoryFn
	discoverProbe = func(path string) registryProbe {
		if onProbe != nil {
			onProbe(path)
		}
		return oldP(path)
	}
	discoverInventoryFn = func(root string) (map[string]struct{}, map[string]struct{}, error) {
		if onInventory != nil {
			onInventory(root)
		}
		return oldI(root)
	}
	return func() { discoverProbe, discoverInventoryFn = oldP, oldI }
}
