// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package archive

// dayNamedTestAdapter is claude-code's source and inspection behind a name that
// does NOT implement SessionKeyed. claude-code itself is session-keyed since the
// 2026-12-21 ADR-001 amendment, so the tests of the original day-named layout
// (a later day is a separate archive; a changed source preserves the prior
// manifest as <hash12>.bak) drive this adapter instead. The wrapper delegates by
// explicit method, never by embedding, so SessionKeyedArchive is not promoted.
const dayNamedTestAdapterName = "day-named-test"

type dayNamedTestAdapter struct{ inner claudeAdapter }

func (dayNamedTestAdapter) Name() string    { return dayNamedTestAdapterName }
func (dayNamedTestAdapter) Version() string { return "test" }
func (d dayNamedTestAdapter) ResolveSource(o CreateOptions) (string, func(), error) {
	return d.inner.ResolveSource(o)
}
func (d dayNamedTestAdapter) Inspect(p string) (int, string, error) { return d.inner.Inspect(p) }

func init() { RegisterAdapter(dayNamedTestAdapter{}) }
