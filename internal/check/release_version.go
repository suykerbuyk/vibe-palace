// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// BuildVersion is the running binary's version string, set once in main()
// from the same ldflags-stamped var main.version uses — before any subcommand
// dispatches, so it is safe for the long-lived `vp mcp` / `vp mcp serve`
// server too. Left empty (the zero value, matching an un-stamped test or `go
// run` binary) it is simply not a release build, and CheckReleaseVersion
// treats that as nothing to check rather than a failure.
var BuildVersion string

// CheckReleaseVersion reports whether the running binary's release
// major.minor agrees with surface.MCPSurfaceVersion.RequiredDataFormat. It is
// the check-time half of the versioning task filed 2026-09-12, extended by
// ADR-011 Decision 5 to the minor component: `.github/workflows/release.yml`
// guards a pushed TAG against both constants, but nothing previously checked
// a binary already built and running.
//
// Two version forms carry a tag, and both are checked (releaseMajorMinor):
//
//   - An exact MAJOR.MINOR.PATCH release build. Agreeing is Pass; disagreeing
//     is Fail, because the tag itself is wrong or the binary predates a bump.
//   - A git-describe build off a tag — MAJOR.MINOR.PATCH-<count>-g<sha>, or
//     MAJOR.MINOR.PATCH-dirty at the tag itself, either with an optional
//     -dirty — which is what the Makefile stamps (`git describe --tags
//     --always --dirty`, leading v stripped). Its base tag is compared:
//   - equal is Pass;
//   - BEHIND the constants is Info, not Fail: an unreleased dev build is
//     legitimate, but a base tag left behind by a bump is how v5.0.0
//     stayed the newest tag for 198 commits after the constants moved to
//     6.2 with no signal. The row names the tag to cut.
//   - AHEAD of the constants is Fail. The base tag is an ancestor of this
//     build, release.yml refused it unless it matched the constants at its
//     own commit, and both constants only ever rise — so constants below
//     an ancestor release mean a bump was reverted, and this binary would
//     write vaults that a released binary already stamped at a higher
//     surface or format. That is never a legitimate dev state.
//
// Anything else — empty (un-stamped), "dev", a bare SHA from a tagless repo,
// a pre-release tag such as 7.2.0-rc1, a goreleaser snapshot — carries no
// base tag to compare and passes as nothing to check.
func CheckReleaseVersion() Result {
	r := Result{Name: "Release version"}
	wantMajor, wantMinor := surface.MCPSurfaceVersion, surface.RequiredDataFormat

	major, minor, exact, ok := releaseMajorMinor(BuildVersion)
	if !ok {
		r.Status = Pass
		r.Summary = "no release tag in the build version (" + displayVersion(BuildVersion) + ") — nothing to check"
		return r
	}

	if !exact {
		// The tag itself: everything before the describe suffix, which
		// releaseMajorMinor has just proved starts at the first '-'.
		base := "v" + strings.SplitN(BuildVersion, "-", 2)[0]
		switch {
		case major == wantMajor && minor == wantMinor:
			r.Status = Pass
			r.Summary = fmt.Sprintf("dev build %s, base tag %s matches MCPSurfaceVersion.RequiredDataFormat %d.%d", BuildVersion, base, wantMajor, wantMinor)
		case major < wantMajor || (major == wantMajor && minor < wantMinor):
			r.Status = Info
			r.Summary = fmt.Sprintf("dev build %s: base tag %s is behind MCPSurfaceVersion.RequiredDataFormat %d.%d — no release carries these constants yet", BuildVersion, base, wantMajor, wantMinor)
			r.Details = []string{
				fmt.Sprintf("  the newest tag reachable from this build is %s, but the source it was built from is at %d.%d", base, wantMajor, wantMinor),
				fmt.Sprintf("  cut v%d.%d.0 when this work is released", wantMajor, wantMinor),
			}
		default:
			r.Status = Fail
			r.Summary = fmt.Sprintf("dev build %s: base tag %s is AHEAD of MCPSurfaceVersion.RequiredDataFormat %d.%d", BuildVersion, base, wantMajor, wantMinor)
			r.Details = []string{
				fmt.Sprintf("  %s is an ancestor of this build, so it was released with constants of at least %d.%d; this source has %d.%d", base, major, minor, wantMajor, wantMinor),
				"  both constants only rise: a bump was reverted, and this binary would write vaults a released binary already stamped higher. Restore the constants.",
			}
		}
		return r
	}

	if major == wantMajor && minor == wantMinor {
		r.Status = Pass
		r.Summary = fmt.Sprintf("v%d.%d matches MCPSurfaceVersion.RequiredDataFormat %d.%d", major, minor, wantMajor, wantMinor)
		return r
	}

	r.Status = Fail
	r.Summary = fmt.Sprintf("v%d.%d disagrees with MCPSurfaceVersion.RequiredDataFormat %d.%d", major, minor, wantMajor, wantMinor)
	r.Details = []string{
		fmt.Sprintf("  running binary version %q, but MCPSurfaceVersion.RequiredDataFormat is %d.%d", BuildVersion, wantMajor, wantMinor),
		"  cut vN.M.y matching MCPSurfaceVersion.RequiredDataFormat, or this binary predates a bump — restart the AI host after `make install`.",
	}
	return r
}

func displayVersion(v string) string {
	if v == "" {
		return "unstamped"
	}
	return v
}

// ReleaseVersion is the tag a version string names: its full MAJOR.MINOR.PATCH, and
// whether the string is that release exactly (Exact) or a git-describe build off it.
type ReleaseVersion struct {
	Major, Minor, Patch int
	// Exact is true for a release build, MAJOR.MINOR.PATCH and nothing more.
	Exact bool
}

// ParseReleaseVersion parses a release version string: MAJOR.MINOR.PATCH, with an
// optional leading "v" (a release tag spelling; BuildVersion has it stripped), or a
// git-describe build off such a tag: PATCH followed by -<count>-g<hex sha>, by
// -dirty, or by both in that order. Anything else (empty, "dev", a bare SHA, a
// pre-release or snapshot suffix) is !ok.
func ParseReleaseVersion(v string) (ReleaseVersion, bool) {
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return ReleaseVersion{}, false
	}
	parts := strings.SplitN(v, ".", 3)
	if len(parts) != 3 {
		return ReleaseVersion{}, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return ReleaseVersion{}, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return ReleaseVersion{}, false
	}
	patchStr, suffix, hasSuffix := strings.Cut(parts[2], "-")
	patch, err := strconv.Atoi(patchStr)
	if err != nil {
		return ReleaseVersion{}, false
	}
	if hasSuffix && !isDescribeSuffix(suffix) {
		return ReleaseVersion{}, false
	}
	return ReleaseVersion{Major: major, Minor: minor, Patch: patch, Exact: !hasSuffix}, true
}

// Compare orders two versions by MAJOR, MINOR, PATCH only: -1, 0 or 1. Exact is
// not part of the order; a describe build compares by its base tag.
func (a ReleaseVersion) Compare(b ReleaseVersion) int {
	for _, d := range [3]int{a.Major - b.Major, a.Minor - b.Minor, a.Patch - b.Patch} {
		switch {
		case d < 0:
			return -1
		case d > 0:
			return 1
		}
	}
	return 0
}

// AtOrPastFloor reports whether the running binary is at or past a release floor
// (ADR-018 Decision 12: the first release that resolves labels), and says why not.
//
//   - A release build passes iff its full MAJOR.MINOR.PATCH is at or above the floor.
//   - A git-describe build compares its BASE TAG. A base tag at or above the floor
//     passes (the build contains that tag, dirty or not). A base tag BELOW the floor
//     refuses: a build past an older tag may or may not carry the floor's code, and
//     nothing here can prove it.
//   - An unparseable running version (empty, "dev", a bare SHA, a pre-release, a
//     snapshot) refuses, quoting it. A malformed floor refuses and says so: that is a
//     release-engineering defect, not an operator one.
func AtOrPastFloor(running, floor string) (ok bool, why string) {
	f, fok := ParseReleaseVersion(floor)
	if !fok || !f.Exact {
		return false, fmt.Sprintf("the label floor %q is not a MAJOR.MINOR.PATCH release (a release-engineering defect: the floor constant is unset or malformed)", floor)
	}
	r, rok := ParseReleaseVersion(running)
	if !rok {
		return false, fmt.Sprintf("this binary's version %q names no release tag, so nothing proves it resolves labels; install release %s or later", displayVersion(running), floor)
	}
	if r.Compare(f) < 0 {
		if r.Exact {
			return false, fmt.Sprintf("this binary is release %s, older than the label floor %s", running, floor)
		}
		return false, fmt.Sprintf("this build (%s) is past the older tag %d.%d.%d, below the label floor %s, and nothing proves it carries label resolution; install release %s or later", running, r.Major, r.Minor, r.Patch, floor, floor)
	}
	return true, ""
}

// releaseMajorMinor parses the MAJOR.MINOR of the tag a version string names, over
// ParseReleaseVersion. exact is true for a release build and false for a
// git-describe build off that tag. Anything else is !ok.
func releaseMajorMinor(v string) (major, minor int, exact, ok bool) {
	if strings.HasPrefix(v, "v") { // BuildVersion has its v stripped; keep this check's old strictness
		return 0, 0, false, false
	}
	r, ok := ParseReleaseVersion(v)
	if !ok {
		return 0, 0, false, false
	}
	return r.Major, r.Minor, r.Exact, true
}

// isDescribeSuffix reports whether s is what `git describe --tags --always
// --dirty` appends after a tag's PATCH: "<count>-g<sha>", "dirty", or
// "<count>-g<sha>-dirty". A pre-release tag's own suffix ("rc1", or
// "rc1-3-gabc" when described) does not match.
func isDescribeSuffix(s string) bool {
	s, dirty := strings.CutSuffix(s, "-dirty")
	if s == "dirty" && !dirty {
		return true
	}
	count, sha, found := strings.Cut(s, "-g")
	if !found || count == "" || sha == "" {
		return false
	}
	for _, c := range count {
		if c < '0' || c > '9' {
			return false
		}
	}
	for _, c := range sha {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}
