// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package agentfile

import (
	"path/filepath"
)

// EnsureManaged guarantees the agent file at path (relative to root, or
// absolute) exists and carries the managed vibe-palace block, creating an empty
// file first when missing (Wire requires the file to exist). displayName is used
// in the wired block.
//
// The ownership check runs BEFORE the empty-file create: a path git tracks is
// never created or written, including a tracked path absent from the work tree
// (sparse checkout), which is reported as SkippedTracked with no file made.
func EnsureManaged(root, path, displayName string) (Result, error) {
	rt, tracked, err := guard(root, Target{Path: path, DisplayName: displayName})
	if err != nil {
		return Result{}, err
	}
	if tracked {
		return Result{Kind: SkippedTracked}, nil
	}
	path = rt.Path // the resolved path the lookup used
	if _, err := createExclusive(root, path); err != nil {
		return Result{}, err
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		canonical = path
	}
	return wire(Target{Path: canonical, DisplayName: displayName})
}
