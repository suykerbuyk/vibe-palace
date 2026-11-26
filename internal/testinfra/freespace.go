// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package testinfra

import "github.com/suykerbuyk/vibe-palace/internal/ingest"

// PlentyFreeSpace is an ingest.FreeSpaceReader reporting free space far above
// any reserve, independent of the host (the same figures as internal/ingest's
// plentyFree and the tools/cmd/vp test readers). RegisterAllTools hands it to
// tools.RegisterAll through tools.WithFreeSpace, so a vp_refresh_index dry run
// driven through the harness never reads the host's statfs: a /tmp below the
// 500k-inode reserve made every such dry run report a refusal, and a statfs
// error would have failed it outright.
type PlentyFreeSpace struct{}

// Free implements ingest.FreeSpaceReader.
func (PlentyFreeSpace) Free(string) (ingest.FreeSpace, error) {
	return ingest.FreeSpace{Bytes: 100 << 30, Inodes: 100_000_000, HasInodes: true}, nil
}
