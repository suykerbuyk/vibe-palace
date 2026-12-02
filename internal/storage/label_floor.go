// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

// LabelFloorRelease is the first release that resolves labels (ADR-018 Decision 12):
// a MAJOR.MINOR.PATCH string. It is set when the epic's releases are sequenced (R6's
// own surface bump may ship first and take the next number), so it is EMPTY until then
// and the commands that need it refuse with "unset floor" rather than guess. It is
// spelled in this one place; a sourceaudit pin keeps it that way.
const LabelFloorRelease = ""
