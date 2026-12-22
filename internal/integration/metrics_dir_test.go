// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package integration

import (
	"os"
	"path/filepath"
	"testing"
)

// The metrics directory outlives its test only when VP_E2E_KEEP_DIR asks for
// it, whatever CI says.
func TestWorkflowsMetricsDirIsKeptOnlyUnderTheKeepDir(t *testing.T) {
	t.Setenv("CI", "true")
	dirUnder := func(keep string) (dir string) {
		t.Setenv("VP_E2E_KEEP_DIR", keep)
		t.Run("inner", func(t *testing.T) { dir = workflowsMetricsDir(t) })
		return dir
	}
	if dir := dirUnder(""); dir == "" {
		t.Fatal("no directory")
	} else if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("without VP_E2E_KEEP_DIR %s outlived its test", dir)
		_ = os.RemoveAll(dir)
	}
	keep := filepath.Join(t.TempDir(), "keep")
	dir := dirUnder(keep)
	if _, err := os.Stat(dir); err != nil || filepath.Dir(dir) != keep {
		t.Errorf("dir %q not kept under %q: %v", dir, keep, err)
	}
}
