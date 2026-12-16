// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package vaultaudit

import "time"

type timeT = time.Time

func parseRFC3339(s string) (time.Time, error) { return time.Parse(time.RFC3339, s) }
