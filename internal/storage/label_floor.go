// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

// LabelFloorRelease is the first release that resolves labels (ADR-018 Decision 12):
// a MAJOR.MINOR.PATCH string. v12.2.2 is the first tag that reads a label in
// [project_vaults] and the `vault` key of local.toml; v12.2.1 refuses the former and
// ignores the latter. It does not move with later releases. It is spelled in this one
// place; a sourceaudit pin keeps it that way.
const LabelFloorRelease = "12.2.2"
