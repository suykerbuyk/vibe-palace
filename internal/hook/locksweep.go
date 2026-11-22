// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package hook

import (
	"log/slog"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultlock"
)

// lockSweepImpl runs the throttled, bounded lock-sidecar sweep for the hook's
// vault. A var so the hook invocation and its test can substitute it. The common
// path (Stop fires once per assistant turn) costs one os.Stat of the rate-limit
// marker; a pass that actually runs works to a SOFT ~250 ms budget on a local
// filesystem.
var lockSweepImpl = func(vaultRoot string) (vaultlock.SweepReport, bool, error) {
	return storage.NewVault(vaultRoot).AutoGCLocks(storage.AutoProfileHook)
}

// sweepLocksBestEffort runs the opportunistic lock-sidecar sweep and swallows
// EVERY failure — Quiescent=false, Partial, error or panic — at debug level. It
// must never fail or fail-stop a hook. The one panic it does NOT swallow is the
// under-test tripwire (surface.GuardTestPathWrite): swallowing it would make the
// hermetic protection vacuous for this path. In production the tripwire is a
// no-op, so nothing that should be swallowed is re-raised.
func sweepLocksBestEffort(vaultRoot string) {
	defer func() {
		if r := recover(); r != nil {
			if isTripwirePanic(r) {
				panic(r)
			}
			slog.Debug("hook: lock sweep panicked (non-fatal)", "recover", r)
		}
	}()
	rep, ran, err := lockSweepImpl(vaultRoot)
	if err != nil {
		slog.Debug("hook: lock sweep failed (non-fatal)", "err", err)
		return
	}
	if ran {
		slog.Debug("hook: lock sweep", "removed", len(rep.Removed()), "quiescent", rep.Quiescent, "partial", rep.Partial)
	}
}

func isTripwirePanic(r any) bool {
	s, ok := r.(string)
	return ok && strings.HasPrefix(s, "vp: refusing")
}
