// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package templates

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
)

var hexSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)

func TestWalkEmbedded_MinimumCount(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	if len(resources) < 3 {
		t.Fatalf("expected >= 3 embedded resources, got %d", len(resources))
	}
}

func TestWalkEmbedded_ResourceInvariants(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	seen := make(map[string]bool)
	for _, r := range resources {
		if len(r.Bytes) == 0 {
			t.Errorf("resource %q has empty Bytes", r.RelPath)
		}
		if !hexSHA.MatchString(r.SHA256) {
			t.Errorf("resource %q SHA256 %q is not 64 hex chars", r.RelPath, r.SHA256)
		}
		sum := sha256.Sum256(r.Bytes)
		want := hex.EncodeToString(sum[:])
		if r.SHA256 != want {
			t.Errorf("resource %q SHA256 mismatch: got %s want %s", r.RelPath, r.SHA256, want)
		}
		if strings.HasPrefix(r.RelPath, "/") {
			t.Errorf("resource %q has leading slash", r.RelPath)
		}
		if strings.HasPrefix(r.RelPath, "templates/") {
			t.Errorf("resource %q still has templates/ prefix", r.RelPath)
		}
		if strings.Contains(r.RelPath, "..") {
			t.Errorf("resource %q contains ..", r.RelPath)
		}
		if !strings.HasSuffix(r.RelPath, ".md") {
			t.Errorf("resource %q does not end in .md", r.RelPath)
		}
		if seen[r.RelPath] {
			t.Errorf("resource %q appears more than once", r.RelPath)
		}
		seen[r.RelPath] = true
	}
}

// TestRestartTemplate_NeverRefreshesIndexAfterPull pins the wording fix for
// restart-must-not-block-on-refresh-index: a routine vault pull must never
// leave the restart template instructing an agent to call vp_refresh_index,
// which loads a cold ONNX model and can run for minutes over a real corpus
// (measured 2026-08-24: a ~20-minute hang after an ordinary pull, cancelled
// twice by the operator). No test harness beyond a string check is needed —
// the whole fix IS the template wording.
func TestRestartTemplate_NeverRefreshesIndexAfterPull(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	var body string
	for _, r := range resources {
		if r.RelPath == "commands/restart.md" {
			body = string(r.Bytes)
			break
		}
	}
	if body == "" {
		t.Fatal("commands/restart.md not found among embedded resources")
	}

	if strings.Contains(body, "rebuild the semantic search index with") {
		t.Error("restart template still instructs rebuilding the index after a pull merges changes")
	}
	if !strings.Contains(body, "Restart never waits on the embedder") {
		t.Error("restart template no longer states the never-block-on-refresh rule")
	}
}

func TestEmbeddedSHA_KnownAndUnknown(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	if len(resources) == 0 {
		t.Fatal("no embedded resources to pivot from")
	}
	known := resources[0]
	got, ok := EmbeddedSHA(known.RelPath)
	if !ok {
		t.Fatalf("EmbeddedSHA(%q) returned not-found for a known resource", known.RelPath)
	}
	if got != known.SHA256 {
		t.Errorf("EmbeddedSHA(%q) = %s, want %s", known.RelPath, got, known.SHA256)
	}

	got, ok = EmbeddedSHA("definitely/not/a/real/resource.md")
	if ok {
		t.Errorf("EmbeddedSHA for unknown path returned ok=true, got sha=%q", got)
	}
	if got != "" {
		t.Errorf("EmbeddedSHA for unknown path returned non-empty sha %q", got)
	}
}

// lookupThroughHook calls EmbeddedSHA indirectly so we exercise the
// package-level function-variable seam — an override installed by a
// test must be visible to arbitrary callers in the same process.
func lookupThroughHook(relPath string) (string, bool) {
	return EmbeddedSHA(relPath)
}

func TestEmbeddedSHA_OverrideHook(t *testing.T) {
	original := EmbeddedSHA
	defer func() { EmbeddedSHA = original }()

	const sentinel = "deadbeef"
	EmbeddedSHA = func(relPath string) (string, bool) {
		if relPath == "virtual/resource.md" {
			return sentinel, true
		}
		return "", false
	}

	got, ok := lookupThroughHook("virtual/resource.md")
	if !ok || got != sentinel {
		t.Fatalf("override not honored: got (%q, %v) want (%q, true)", got, ok, sentinel)
	}
	if _, ok := lookupThroughHook("commands/wrap.md"); ok {
		t.Fatalf("override should have hidden real resources")
	}

	// Restore via defer and confirm real lookups work again via a
	// secondary assertion inside this test (defer fires after).
	EmbeddedSHA = original
	if _, ok := lookupThroughHook("commands/wrap.md"); !ok {
		t.Fatalf("restored EmbeddedSHA failed to resolve a known resource")
	}
}

// TestEmbeddedCommands_BootstrapNamesProject is the delivery pin for the
// restart template's vp_bootstrap_context invocation: the template must name
// the project parameter with a non-empty example, not merely mention the tool.
// The example MUST NOT use {{PROJECT}} inside the JSON fence — expandScoped
// turns an omitted vp_cmd project into {"project":""}, which teaches a wrong
// call (ADR-006). Use a literal placeholder the agent replaces.
func TestEmbeddedCommands_BootstrapNamesProject(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	var restart string
	for _, r := range resources {
		if r.RelPath == "commands/restart.md" {
			restart = string(r.Bytes)
			break
		}
	}
	if restart == "" {
		t.Fatal("embedded resource commands/restart.md missing")
	}
	// Full call literal — mention of the tool alone is not enough.
	// Deliberately NOT {{PROJECT}}: empty expand must not produce a blank call.
	const bootstrapCall = `{"project": "<slug>"}`
	if !strings.Contains(restart, "vp_bootstrap_context") {
		t.Error("commands/restart.md never names vp_bootstrap_context")
	}
	if !strings.Contains(restart, bootstrapCall) {
		t.Errorf("commands/restart.md must invoke vp_bootstrap_context with %s — a bare call omits required project", bootstrapCall)
	}
	if strings.Contains(restart, `{"project": "{{PROJECT}}"}`) {
		t.Error("commands/restart.md must not put {{PROJECT}} inside the JSON call fence — expandScoped empties it when vp_cmd omits project")
	}
	// Doctrine fetch in the same step must also name project for consistency.
	if !strings.Contains(restart, "vp_get_doctrine") {
		t.Error("commands/restart.md never names vp_get_doctrine")
	}
	// Count bootstrapCall occurrences: bootstrap + doctrine both use it.
	if n := strings.Count(restart, bootstrapCall); n < 2 {
		t.Errorf("commands/restart.md: want >=2 occurrences of %s (bootstrap + doctrine), got %d", bootstrapCall, n)
	}
}

// TestEmbeddedCommands_SurfacePreflight is the regression guard for the
// mcp-surface-handshake Phase 4 preflight: both the restart and wrap command
// templates must instruct the executor to run the read-only surface preflight
// via the `vp_surface_check` MCP tool, and halt on a `"fail"` verdict before
// touching the vault. The preflight is now a host-agnostic MCP call (no Bash),
// so the remediation text — the upgrade command and the VP_SURFACE_GATE=warn
// override — lives in the tool's `details` output rather than the template
// prose; the templates only instruct the executor to surface those details. If
// a future template edit drops the preflight or reorders it after Step 2, this
// test catches it.
func TestEmbeddedCommands_SurfacePreflight(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	body := make(map[string]string)
	for _, r := range resources {
		body[r.RelPath] = string(r.Bytes)
	}

	// Phrases every gated command template must carry. Kept loose enough to
	// survive copy edits but strict enough to fail if the preflight vanishes.
	// VP_SURFACE_GATE=warn is intentionally absent: the tool now supplies the
	// remediation via its `details` output, so it is no longer template prose.
	wantPhrases := []string{
		"vp_surface_check", // the read-only MCP preflight tool
		"Surface",          // the preflight subsection heading
		`"fail"`,           // the status it must halt on
	}
	for _, rel := range []string{"commands/restart.md", "commands/wrap.md"} {
		content, ok := body[rel]
		if !ok {
			t.Fatalf("embedded resource %q missing", rel)
		}
		for _, phrase := range wantPhrases {
			if !strings.Contains(content, phrase) {
				t.Errorf("%s: missing surface-preflight phrase %q", rel, phrase)
			}
		}
		// The preflight must precede any vault write. Assert the tool call runs
		// before the first numbered step that mutates the vault: in restart
		// that is "## Step 2" (Bootstrap), in wrap "## Step 2" (Capture).
		preflightIdx := strings.Index(content, "vp_surface_check")
		step2Idx := strings.Index(content, "## Step 2")
		if preflightIdx < 0 || step2Idx < 0 || preflightIdx > step2Idx {
			t.Errorf("%s: surface preflight must appear before '## Step 2' "+
				"(preflightIdx=%d step2Idx=%d)", rel, preflightIdx, step2Idx)
		}
	}
}

// TestEmbeddedCommands_CheckSuiteDelivery is the delivery pin for the vp_check
// diagnostic suite: without it a later template edit can silently drop the
// call, the suite stops reaching any agent, and every unit test still passes —
// which is exactly how vp_check_resume_refs shipped host-agnostic, correct, and
// dead for months. A tool nobody calls is as dead as a check nobody runs, so
// the invocation itself is pinned here, not just the tool's existence.
//
// Three properties, all load-bearing: the call is PRESENT in both gated
// templates; it runs BEFORE the first vault-mutating step (a hygiene report
// that arrives after the vault is written is a post-mortem); and it does NOT
// halt on "info". That last one is the live hazard — the surface preflight's
// contract is halt-on-"fail", and the selectable hygiene checks are Info-or-
// Pass by design, so a template that copies the halt pattern stops the restart
// on every vault carrying a pin-coverage finding.
func TestEmbeddedCommands_CheckSuiteDelivery(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	body := make(map[string]string)
	for _, r := range resources {
		body[r.RelPath] = string(r.Bytes)
	}

	// The whole call, pinned as one literal — not just the eight names, and not
	// a set-equality check that would accept any ordering. It carries both
	// halves of the selector decision: the hygiene checks are named explicitly
	// (never the default, which is the whole registry), and `surface` is
	// deliberately ABSENT — vp_surface_check has already run in this same
	// step, so selecting `surface` here would duplicate a scan for no new
	// information. Pinning the exact argument is what makes that omission
	// enforceable: a looser per-name substring still matches a list that has
	// quietly grown a `surface` entry.
	//
	// The literal must stay BYTE-IDENTICAL in all three templates. It is one
	// contract with three delivery sites, and one literal is what lets a
	// single constant here pin all of them — three near-identical spellings
	// would need three pins and would drift apart at the first edit.
	const selectors = `{"checks": ["vault-filesystem", "vault-git-state", "stray-scaffolds", "surface-merge-driver", "resume-caps", "resume-refs", "vault-abs-paths", "template-drift", "writer-identity", "stale-mcp", "release-version"]}`

	for _, rel := range []string{"commands/restart.md", "commands/wrap.md"} {
		content, ok := body[rel]
		if !ok {
			t.Fatalf("embedded resource %q missing", rel)
		}

		// 1. Present at all — and present as an INVOCATION. The anchor is the
		// full call literal, never a bare "vp_check" occurrence: this whole
		// task exists because a MENTION of a capability reads exactly like a
		// use of one, and an anchor that accepts prose would let the ordering
		// and no-halt assertions below key off a sentence that merely names
		// the tool while the real call sits somewhere else, or nowhere.
		if !strings.Contains(content, "vp_check") {
			t.Errorf("%s: never names vp_check — the diagnostic suite reaches "+
				"no agent from this template", rel)
			continue
		}
		callIdx := strings.Index(content, selectors)
		if callIdx < 0 {
			t.Errorf("%s: names vp_check but never invokes it with the explicit "+
				"selector list %s — a mention is not a call", rel, selectors)
			continue
		}
		if strings.Contains(content, "vp_check_resume_refs") {
			t.Errorf("%s: names vp_check_resume_refs, the per-check wrapper "+
				"vp_check subsumed — that tool no longer exists", rel)
		}

		// 2. Before the first vault-mutating step. In both templates that is
		// "## Step 2" (restart: Bootstrap; wrap: Capture), the same boundary
		// TestEmbeddedCommands_SurfacePreflight uses.
		step2Idx := strings.Index(content, "## Step 2")
		if step2Idx < 0 || callIdx > step2Idx {
			t.Errorf("%s: vp_check must appear before '## Step 2' "+
				"(callIdx=%d step2Idx=%d)", rel, callIdx, step2Idx)
		}

		// 3. The block itself: info is reported rather than halted on. Scope
		// to the invocation's own section so a nearby halt-on-"fail" preflight
		// cannot pass or fail it by accident.
		block := content[callIdx:]
		if end := strings.Index(block, "\n#"); end >= 0 {
			block = block[:end]
		}
		for _, want := range []string{
			`"info"`,   // the verdict the block must address by name
			"continue", // ...and the instruction to keep going anyway
		} {
			if !strings.Contains(block, want) {
				t.Errorf("%s: vp_check block must say %q — an info verdict is "+
					"reported and the command continues", rel, want)
			}
		}
		if strings.Contains(strings.ToLower(block), "halt") {
			t.Errorf("%s: vp_check block instructs a halt — these checks are "+
				"Info-never-Fail, and halting on info stops every vault with a "+
				"pin-coverage finding", rel)
		}
	}

	// The epic-orchestrator skill's rollout list is the third delivery site,
	// and it is pinned here for the same reason as the two above: an unpinned
	// delivery site is how vp_check_resume_refs died. It is NOT folded into
	// the loop, because the ordering property does not exist here — a rollout
	// checklist has no first-vault-mutating-step boundary to sit before, and
	// asserting one would either be meaningless or force the shared contract
	// to weaken for the two templates where it IS meaningful. Presence,
	// selector list and no-halt-on-info are the properties that survive the
	// move from a gated command to a checklist, so those are what is pinned.
	const skill = "skills/epic-orchestrator/SKILL.md"
	content, ok := body[skill]
	if !ok {
		t.Fatalf("embedded resource %q missing", skill)
	}
	if !strings.Contains(content, "vp_check") {
		t.Fatalf("%s: rollout step 2 never names vp_check — it hands the agent "+
			"a shell command instead, which no Grok or Zed host can run", skill)
	}
	// Anchored on the call, not on the tool name: this file also DISCUSSES
	// vp_check in prose (the "do not port the CLI drift row to it" warning),
	// and prose that names a tool is exactly what this pin must not accept as
	// delivery.
	callIdx := strings.Index(content, selectors)
	if callIdx < 0 {
		t.Fatalf("%s: rollout step 2 mentions vp_check but never calls it with "+
			"the explicit selector list %s", skill, selectors)
	}
	block := content[callIdx:]
	if end := strings.Index(block, "\n#"); end >= 0 {
		block = block[:end]
	}
	if !strings.Contains(block, `"info"`) || !strings.Contains(block, "continue") {
		t.Errorf("%s: vp_check step must say an \"info\" verdict is reported and "+
			"the rollout continues", skill)
	}
	if strings.Contains(strings.ToLower(block), "halt") {
		t.Errorf("%s: vp_check step instructs a halt on an Info-never-Fail check", skill)
	}
	// Template drift is no longer CLI-only. It used to be: the row came from a
	// reconciler cmd/vp ran directly and was absent from check.Producers, so
	// this step had to prescribe a shell `vp check` that no Grok or Zed host
	// can run, and this test pinned that shell call in place. The
	// classification now lives in check.TemplateDriftRows with the reconciler
	// delegating to it, and `template-drift` aggregates it into the registry —
	// so the selector list above IS the drift verification.
	//
	// What is pinned here is the ORDERING that made drift verification
	// meaningful: the sync must come before the check, or the check reports the
	// pre-sync tree and passes for the wrong reason. Presence of the selector
	// list is already asserted above; that the list names live producers is
	// asserted in TestSelectorLiteralNamesLiveProducers, which compares it
	// against check.Producers rather than against another literal.
	syncIdx := strings.Index(content, "vp config sync")
	if syncIdx < 0 {
		t.Errorf("%s: rollout step 2 must roll templates with `vp config sync` "+
			"before verifying drift", skill)
	} else if syncIdx > callIdx {
		t.Errorf("%s: `vp config sync` (idx=%d) must precede the vp_check call "+
			"(idx=%d) — checking first reports the pre-sync tree and passes for "+
			"the wrong reason", skill, syncIdx, callIdx)
	}
}

// TestEmbeddedWrap_PlanHygiene guards the plan-hygiene additions to the wrap
// command template: a narrow "Sweep Orphaned Plans" reconcile step that prefers
// the read-only vp_scan_plans reporter (with a glob fallback for older
// binaries) and only deletes a scratch plan promoted THIS session, plus the
// resume guardrail bullet that forbids committing a host-local plan/commit.msg
// path into the synced resume.md. If a future edit drops either, this catches
// it. (Prose enforcement — ADR-006: the template asks the executor to honor
// these; the test pins that the ask is still present.)
func TestEmbeddedWrap_PlanHygiene(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	var wrap string
	for _, r := range resources {
		if r.RelPath == "commands/wrap.md" {
			wrap = string(r.Bytes)
			break
		}
	}
	if wrap == "" {
		t.Fatal("embedded resource commands/wrap.md missing or empty")
	}

	// Edit A — the Sweep Orphaned Plans step.
	sweepPhrases := []string{
		"Sweep Orphaned Plans",  // the step heading
		"vp_scan_plans",         // the preferred read-only reporter
		"~/.claude/plans/*.md",  // the glob fallback for an older binary
		"Promoted this session", // the narrow promote-and-delete rule
		"/restart",              // strays are restart's job, not wrap's
	}
	for _, phrase := range sweepPhrases {
		if !strings.Contains(wrap, phrase) {
			t.Errorf("wrap.md: missing sweep-step phrase %q", phrase)
		}
	}

	// Edit B — the resume guardrail bullet. This once pinned the literal
	// string `vp check --check resume-refs`, which was a MENTION of a CLI
	// command no agent on any host runs. That mention is now folded into the
	// Step 1 `vp_check` invocation, so the pin follows it: the bullet must
	// still point at the check, by MCP tool name and selector. The assertion
	// is scoped to the bullet's own text so the Step 1 call cannot satisfy it
	// from a distance — otherwise the guardrail could vanish while the file
	// still "contains vp_check" somewhere else entirely.
	if !strings.Contains(wrap, "dangling by") {
		// committed/synced resume can't point at host scratch
		t.Fatal(`wrap.md: missing resume-guardrail phrase "dangling by"`)
	}
	guard := wrap[strings.Index(wrap, "dangling by"):]
	if end := strings.Index(guard, "\n#"); end >= 0 {
		guard = guard[:end]
	}
	guardPhrases := []string{
		"vp_check",    // the MCP tool that now carries the verdict
		"resume-refs", // the selector that flags .claude/plans refs
	}
	for _, phrase := range guardPhrases {
		if !strings.Contains(guard, phrase) {
			t.Errorf("wrap.md: resume-guardrail bullet must name %q — the "+
				"guardrail has to point at the check that enforces it", phrase)
		}
	}

	// The sweep step must land after Step 6 (Retire) and before Step 7
	// (commit.msg) so it reads as a late reconcile pass, not a session-start
	// promote-everything sweep.
	sweepIdx := strings.Index(wrap, "## Step 6b: Sweep Orphaned Plans")
	step6Idx := strings.Index(wrap, "## Step 6: Retire Tasks")
	step7Idx := strings.Index(wrap, "## Step 7: Update commit.msg")
	if sweepIdx < 0 || step6Idx < 0 || step7Idx < 0 ||
		!(step6Idx < sweepIdx && sweepIdx < step7Idx) {
		t.Errorf("wrap.md: sweep step must sit between Step 6 and Step 7 "+
			"(step6=%d sweep=%d step7=%d)", step6Idx, sweepIdx, step7Idx)
	}
}

// TestEmbeddedWrap_WrapStateInvocations is the delivery pin for the wrap-state
// subsystem. All three tools were registered, fully implemented, and pinned in
// tool_surface.golden.json while NO template called any of them — roughly 2,262
// LOC of engine that no agent could reach, and every unit test stayed green
// throughout. That is the failure mode this test exists for, so it anchors on
// the CALL and its required argument, never on a prose mention: a template that
// merely names a tool delivers exactly as much as one that does not.
//
// Ordering is load-bearing too. Collect must run before Step 2 so its record is
// available while the narrative is written, and the stamp must come after
// Step 4, because the iteration number it writes is the one vp_append_iteration
// MINTS — stamping earlier writes a number the server may not agree with.
func TestEmbeddedWrap_WrapStateInvocations(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	var wrap string
	for _, r := range resources {
		if r.RelPath == "commands/wrap.md" {
			wrap = string(r.Bytes)
			break
		}
	}
	if wrap == "" {
		t.Fatal("embedded resource commands/wrap.md missing or empty")
	}

	// Each tool must be CALLED, and each call must carry project_path — the
	// argument that stops the tool resolving the repo from the long-lived
	// server's cwd. A call without it reports on the wrong repository.
	for _, tc := range []struct{ tool, call string }{
		{"vp_preflight_wrap", "Call `vp_preflight_wrap` with `project_path`"},
		{"vp_collect_wrap_state", "call `vp_collect_wrap_state`"},
		{"vp_stamp_iter", "call `vp_stamp_iter` with"},
	} {
		if !strings.Contains(wrap, tc.call) {
			t.Errorf("wrap.md: %s is never invoked — want %q. A registered tool no "+
				"template calls reaches no agent at all", tc.tool, tc.call)
		}
		// project_path is asserted inside the call's own section, so a mention
		// of the argument somewhere else in the file cannot satisfy it.
		block := wrap[strings.Index(wrap, tc.call):]
		if end := strings.Index(block, "\n## "); end >= 0 {
			block = block[:end]
		}
		if !strings.Contains(block, "project_path") {
			t.Errorf("wrap.md: the %s call must pass project_path — without it the "+
				"tool resolves the repo from the server's cwd", tc.tool)
		}
	}

	collectIdx := strings.Index(wrap, "vp_collect_wrap_state")
	step2Idx := strings.Index(wrap, "## Step 2: Capture the Session")
	stampIdx := strings.Index(wrap, "vp_stamp_iter")
	step4Idx := strings.Index(wrap, "## Step 4: Append Iteration Narrative")
	step5Idx := strings.Index(wrap, "## Step 5: Update Stable Docs")
	if collectIdx < 0 || step2Idx < 0 || collectIdx > step2Idx {
		t.Errorf("wrap.md: vp_collect_wrap_state must be called before Step 2 so the "+
			"record is in hand while the narrative is written (collect=%d step2=%d)",
			collectIdx, step2Idx)
	}
	if stampIdx < 0 || step4Idx < 0 || step5Idx < 0 || !(step4Idx < stampIdx && stampIdx < step5Idx) {
		t.Errorf("wrap.md: vp_stamp_iter must be called inside Step 4, after "+
			"vp_append_iteration mints the number (step4=%d stamp=%d step5=%d)",
			step4Idx, stampIdx, step5Idx)
	}

	// The anchors are host-local by operator decision: .vibe-palace/ stays
	// gitignored, so the staging step must say so. Without this the natural
	// next edit is `git add -f`, which is the option that was NOT chosen.
	stageIdx := strings.Index(wrap, "## Step 8: Stage Project Files")
	if stageIdx < 0 {
		t.Fatal("wrap.md: Step 8 (Stage Project Files) missing")
	}
	stage := wrap[stageIdx:]
	if end := strings.Index(stage, "\n## "); end >= 0 {
		stage = stage[:end]
	}
	if !strings.Contains(stage, ".vibe-palace/") {
		t.Error("wrap.md: Step 8 must name .vibe-palace/ as something never staged")
	}
}

// TestEmbeddedDoctrine_GenericAndHostNeutral pins the ADR-008 doctrine split:
// the embedded doctrine.md carries the generic manual (the sections extracted
// from the old fat workflow template) and stays host-agnostic — it names MCP
// tools and capability classes, never a host's context files, config paths, or
// filesystem layout.
func TestEmbeddedDoctrine_GenericAndHostNeutral(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	var doctrine string
	for _, r := range resources {
		if r.RelPath == "doctrine.md" {
			doctrine = string(r.Bytes)
			break
		}
	}
	if doctrine == "" {
		t.Fatal("embedded resource doctrine.md missing or empty")
	}

	// The generic sections the split moved out of workflow.md.
	for _, want := range []string{
		"Pair Programming",
		"Investigation-First",
		"Task Management",
		"Core Principles",
		"air-gapped",
		"vp_manage_task",
	} {
		if !strings.Contains(doctrine, want) {
			t.Errorf("doctrine.md: missing generic-doctrine phrase %q", want)
		}
	}

	// Host-neutrality: no host names, host context files, or host-local
	// config/scratch paths. The leak grep from the ADR-008 plan, pinned.
	lower := strings.ToLower(doctrine)
	for _, leak := range []string{
		"claude", // CLAUDE.md, .claude/, Claude Code
		"grok",
		"zed",
		"agents.md",
		"~/.config",
		"obsidian",
	} {
		if strings.Contains(lower, leak) {
			t.Errorf("doctrine.md: host-specific leak %q — the doctrine must be host-agnostic", leak)
		}
	}
}

// TestEmbeddedWorkflow_ThinWithDoctrineContract pins the other half of the
// ADR-008 split: the embedded workflow floor is THIN (project-specific shape
// only) and carries the minimal bootstrap-contract paragraph pointing a fresh
// host at the on-demand doctrine surface. It must stay small enough that the
// bootstrap shed ladder can never excerpt it (bootstrapExcerptCap in
// internal/tools is 4000 bytes) — that size, not prose, is what makes the
// contract paragraph structurally un-sheddable at the embedded floor.
func TestEmbeddedWorkflow_ThinWithDoctrineContract(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	body := make(map[string]string)
	for _, r := range resources {
		body[r.RelPath] = string(r.Bytes)
	}

	wf, ok := body["workflow.md"]
	if !ok || wf == "" {
		t.Fatal("embedded resource workflow.md missing or empty")
	}
	if !strings.Contains(wf, "vp_get_doctrine") {
		t.Error("workflow.md: missing the doctrine-fetch contract paragraph — a fresh host would never learn to fetch the doctrine")
	}
	if !strings.Contains(wf, "vp_read_resource") {
		t.Error("workflow.md: contract paragraph must name vp_read_resource for paging vibe-palace:// URIs")
	}
	if strings.Contains(wf, "Pair Programming") {
		t.Error("workflow.md: still carries generic doctrine — the split moved that to doctrine.md")
	}
	const excerptCap = 4000 // internal/tools bootstrapExcerptCap
	if len(wf) >= excerptCap {
		t.Errorf("workflow.md is %d bytes, must stay under the %d-byte excerpt cap so the contract paragraph cannot be shed", len(wf), excerptCap)
	}

	// Ship-together gate (rollout ordering, iter-179 class): the embedded
	// command templates that open a session or lean on the doctrine must point
	// at the doctrine surface in the same corpus that ships it.
	for _, rel := range []string{
		"commands/restart.md",
		"commands/review-plan.md",
		"commands/cancel-plan.md",
	} {
		content, ok := body[rel]
		if !ok {
			t.Fatalf("embedded resource %q missing", rel)
		}
		if !strings.Contains(content, "vp_get_doctrine") {
			t.Errorf("%s: does not point at the vp_get_doctrine surface", rel)
		}
	}

	reviewPlan, ok := body["commands/review-plan.md"]
	if !ok {
		t.Fatal("embedded resource commands/review-plan.md missing")
	}
	if !strings.Contains(reviewPlan, "action: amend") {
		t.Error("review-plan.md: no record-via-amend step — findings will strand in chat or /tmp")
	}
	if !strings.Contains(reviewPlan, "op: replaced") {
		t.Error("review-plan.md: must tell the agent that a same-name amend replaces")
	}
	if strings.Contains(reviewPlan, "/tmp") && !strings.Contains(reviewPlan, "Never write the review to `/tmp`") {
		t.Error("review-plan.md: mentions /tmp without forbidding it")
	}
}

// TestHerdrChair_NamedSessionOutsideGate: a Zed Agent Panel / Zed-terminal
// Chair must be allowed to drive an operator-named herdr --session. The old
// gate stopped the moment HERDR_ENV was unset, so vpc-herdr/vps-chair could
// not seat the thin bridge. Bare herdr pane list from outside still hits
// default and remains forbidden.
func TestHerdrChair_NamedSessionOutsideGate(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded: %v", err)
	}
	body := make(map[string]string)
	for _, r := range resources {
		body[r.RelPath] = string(r.Bytes)
	}
	herdr, ok := body["commands/herdr.md"]
	if !ok {
		t.Fatal("commands/herdr.md missing")
	}
	if !strings.Contains(herdr, `test "${HERDR_ENV:-}" = 1`) {
		t.Error("herdr.md dropped the HERDR_ENV check")
	}
	if !strings.Contains(herdr, "herdr --session <name>") {
		t.Error("herdr.md: no named-session CLI prefix — outside Chair will grab default")
	}
	if !strings.Contains(herdr, "still a guess") {
		t.Error("herdr.md: must refuse to guess a session name")
	}
	if !strings.Contains(herdr, "herdr pane list --session") {
		t.Error("herdr.md: must show the wrong --session placement so agents do not use it")
	}

	// The chair skill is a thin core plus skills/chair/references/*.md; the
	// rules asserted below may live in either, so read them as one document.
	chair, ok := body["skills/chair/SKILL.md"]
	if !ok {
		t.Fatal("skills/chair/SKILL.md missing")
	}
	for _, r := range resources {
		if strings.HasPrefix(r.RelPath, "skills/chair/references/") {
			chair += "\n" + string(r.Bytes)
		}
	}
	if strings.Contains(chair, "say you cannot drive panes and stop there") {
		t.Error("chair skill still hard-stops outside Herdr — named-session seating is dead")
	}
	if !strings.Contains(chair, "herdr --session <name>") {
		t.Error("chair skill: no --session prefix for outside Chair")
	}
	if !strings.Contains(chair, "no Self pane") && !strings.Contains(chair, "not in the roster") {
		t.Error("chair skill: outside Chair must not treat itself as a Herdr pane")
	}
	if !strings.Contains(chair, "operator Terminal") && !strings.Contains(herdr, "focused pane of that session") {
		t.Error("outside Chair must not treat pane current --current as Self")
	}
	if !strings.Contains(chair, "Seat the subordinate roster") {
		t.Error("chair skill: missing the 'Seat the subordinate roster' procedure")
	}
	// The subordinate specimen must carry no --remote-control (chair-only flag);
	// scan every **Subordinate** row so a renamed spelling cannot slip past.
	for _, line := range strings.Split(chair, "\n") {
		if strings.Contains(line, "**Subordinate**") && strings.Contains(line, "--remote-control") {
			t.Errorf("chair skill: subordinate specimen must not carry --remote-control (chair-only): %s", line)
		}
	}
	// The waker hedge ("appears in ListAgents is unproven") is resolved — the
	// claude born name is one identity across both subsystems, so the uncertainty
	// phrasing must be gone.
	if strings.Contains(chair, "appears in ListAgents is unproven") {
		t.Error("chair skill: the resolved waker hedge ('appears in ListAgents is unproven') must be gone")
	}
	// The measured nuance must be stated without overclaiming: the no-remote-control
	// fire was measured on a raw --name session, NOT on an agent-start pane.
	if !strings.Contains(chair, "measure-notify-when-idle-on-no-remote-control-subordinate") ||
		!strings.Contains(chair, "NOT on an agent-start pane") {
		t.Error("chair skill: step 5 must cite the measure task and keep the 'NOT on an agent-start pane' nuance")
	}
	// The grok mandate (also the claude alternative) must name the herdr wait.
	if !strings.Contains(chair, "herdr agent wait <born-name> --until done --until idle") {
		t.Error("chair skill: step 5 must name 'herdr agent wait <born-name> --until done --until idle' (grok mandate / claude alternative)")
	}
	// The old coherence sentence is replaced by the posture-conditional one.
	if strings.Contains(chair, "A Chair-started pane is mismatched by default") {
		t.Error("chair skill: the old 'mismatched by default' sentence must be replaced")
	}
	// The dangling anchor (a heading that never existed) must be gone everywhere.
	if strings.Contains(chair, "mismatch-withholds-the-notice") {
		t.Error("chair skill: the dangling 'mismatch-withholds-the-notice' anchor must be gone")
	}
}

func TestFS_ContainsTemplatesRoot(t *testing.T) {
	fsys := FS()
	// Reading through the exported FS should locate at least one
	// known embedded file under the templates/ root.
	entries, err := fsys.ReadDir("templates")
	if err != nil {
		t.Fatalf("ReadDir(templates): %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("templates/ is empty in exported FS")
	}
}

// TestEmbeddedCommands_InlineArchiveDelivery pins that wrap + capture name the
// hook-less capture path: transcript (content for friction + archive) and
// archive_transcript:true (force flag / model-facing documentation that Claude
// no-ops when derivation works). Without this pin a later edit can drop both
// params, L0 dies, and every unit test still passes — the same delivery failure
// mode CheckSuiteDelivery exists to catch for vp_check.
func TestEmbeddedCommands_InlineArchiveDelivery(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	body := make(map[string]string)
	for _, r := range resources {
		body[r.RelPath] = string(r.Bytes)
	}

	// Pin the param names as invocation-shape anchors inside the capture-session
	// call block — not a prose mention of "archive" somewhere else in the file.
	for _, rel := range []string{"commands/wrap.md", "commands/capture.md"} {
		content, ok := body[rel]
		if !ok {
			t.Fatalf("embedded resource %q missing", rel)
		}
		if !strings.Contains(content, "vp_capture_session") {
			t.Errorf("%s: never names vp_capture_session", rel)
			continue
		}
		// Scope to the capture-session invocation section so a stray prose
		// mention elsewhere cannot satisfy the pin.
		callIdx := strings.Index(content, "vp_capture_session")
		block := content[callIdx:]
		if end := strings.Index(block, "\n## "); end >= 0 {
			block = block[:end]
		}
		for _, want := range []string{
			"**transcript**",
			"**archive_transcript**",
			"true",
			"vp archive threads --adapter zed",
			"Never pass the thread id as `session_key`",
		} {
			if !strings.Contains(block, want) {
				t.Errorf("%s: vp_capture_session block must name %q for hook-less durable capture", rel, want)
			}
		}
	}
}

// commitMsgConsume is the handoff command both commit-preparing templates give
// the human, pinned as ONE literal for the same reason the vp_check selector
// list is: it is one contract with two delivery sites, and two near-identical
// spellings would drift apart at the first edit.
//
// The `&& rm` is the load-bearing half. `<project_root>/commit.msg` is written
// by an agent and read by `git commit -F`, and until this suffix existed
// nothing ever removed it — so the file survived its commit and the NEXT
// `git commit -F` relanded a previous session's message onto different work,
// silently, because a stale message is valid prose about the same project and
// the file is gitignored so `git status` never shows it. The removal gives the
// artifact an end of life: it runs only on a successful commit, and absence is
// then fail-loud by git's own behavior (`fatal: could not read log file`,
// HEAD unchanged).
const commitMsgConsume = "git commit -F commit.msg && rm commit.msg"

// TestEmbeddedCommands_CommitMsgConsume pins the consume half of the commit.msg
// lifecycle into the two templates that hand a commit command to the human.
//
// This is the enforcement that makes the fix a contract rather than advice. The
// control it replaces was prose — wrap.md warned that a stale project-root copy
// "would fall back to a stale version or fail" — and prose failed as a control
// at least three times in one project. ADR-006 is explicit that prose is not a
// tier; a pinned literal is.
func TestEmbeddedCommands_CommitMsgConsume(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	body := make(map[string]string)
	for _, r := range resources {
		body[r.RelPath] = string(r.Bytes)
	}

	for _, rel := range []string{"commands/wrap.md", "commands/stage.md"} {
		content, ok := body[rel]
		if !ok {
			t.Fatalf("embedded resource %q missing", rel)
		}

		// 1. The handoff literal is present at all.
		if !strings.Contains(content, commitMsgConsume) {
			t.Errorf("%s: never hands the human %q — without the `&& rm` the "+
				"message survives its commit and the next `git commit -F` "+
				"relands it on different work", rel, commitMsgConsume)
			continue
		}

		// 2. Every PRESCRIPTION carries it. A prescription is a fenced command
		// block; the bare `git commit -F commit.msg` still appears legitimately
		// in prose that DESCRIBES which file git reads, and asserting the bare
		// form is absent everywhere would forbid those sentences. Scoping to
		// fences is what separates "the command we tell you to run" from "the
		// command we are talking about" — and it is what catches a NEW handoff
		// block added later without the consume.
		for i, block := range shellFences(content) {
			if !strings.Contains(block, "git commit -F") {
				continue
			}
			if !strings.Contains(block, "&& rm commit.msg") {
				t.Errorf("%s: shell block #%d prescribes `git commit -F` without "+
					"`&& rm commit.msg`:\n%s", rel, i, block)
			}
		}
	}
}

// shellFences returns the bodies of every ```sh fenced block in content.
func shellFences(content string) []string {
	var out []string
	rest := content
	for {
		start := strings.Index(rest, "```sh")
		if start < 0 {
			return out
		}
		rest = rest[start+len("```sh"):]
		end := strings.Index(rest, "```")
		if end < 0 {
			// Unterminated fence: the remainder is the block.
			return append(out, rest)
		}
		out = append(out, rest[:end])
		rest = rest[end+len("```"):]
	}
}

// TestEmbeddedCommands_GitDisabledRefusalIsExpected pins one line at each
// restart and wrap step that calls a vault git tool. On a host whose operator
// set git_enabled = false those tools refuse on every session; without the
// line an agent retries, falls back to the Bash `vp vault …` (which refuses
// too), or edits the operator's config to make the refusal go away.
func TestEmbeddedCommands_GitDisabledRefusalIsExpected(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	bodies := map[string]string{}
	for _, r := range resources {
		bodies[r.RelPath] = string(r.Bytes)
	}
	// section returns the text from the heading line up to the next heading of
	// the same or a higher level, whitespace-collapsed so line wrapping and a
	// bullet's continuation indent do not matter.
	section := func(t *testing.T, rel, heading string) string {
		t.Helper()
		body, ok := bodies[rel]
		if !ok {
			t.Fatalf("%s not found among embedded resources", rel)
		}
		start := strings.Index(body, "\n"+heading+"\n")
		if start < 0 {
			t.Fatalf("%s has no heading %q", rel, heading)
		}
		level := strings.Index(heading, " ")
		rest := body[start+len(heading)+2:]
		end := len(rest)
		for _, marker := range []string{"\n## ", "\n### "} {
			if len(marker)-2 > level {
				continue
			}
			if i := strings.Index(rest, marker); i >= 0 && i < end {
				end = i
			}
		}
		return strings.Join(strings.Fields(rest[:end]), " ")
	}
	const want = "A `git is disabled` refusal is expected on a host whose operator set `git_enabled = false`: " +
		"proceed to the next step, do not retry, do not fall back to the Bash `vp vault …` command " +
		"(it refuses too), and do not edit the config."
	for _, step := range []struct{ rel, heading string }{
		{"commands/restart.md", "### Vault sync (pull)"},
		{"commands/restart.md", "### Vault tidy (heal capture residue)"},
		{"commands/wrap.md", "## Step 9: Sync the Vault"},
		{"commands/wrap.md", "## Step 10: Vault Tidy (sweep capture artifacts)"},
	} {
		if got := section(t, step.rel, step.heading); !strings.Contains(got, want) {
			t.Errorf("%s %q lacks the git-disabled line", step.rel, step.heading)
		}
	}
}

// TestEmbeddedCommands_VaultGitStatePreflight pins the one-row preflight that
// stops vault writes over an unfinished git operation. It is a different call
// from the advisory suite above, which reports and continues: this one must run
// before the first command that writes the vault, and only "pass" or "skip"
// lets those writes go on.
func TestEmbeddedCommands_VaultGitStatePreflight(t *testing.T) {
	resources, err := WalkEmbedded()
	if err != nil {
		t.Fatalf("WalkEmbedded returned error: %v", err)
	}
	body := make(map[string]string)
	for _, r := range resources {
		body[r.RelPath] = string(r.Bytes)
	}
	const preflight = `{"checks": ["vault-git-state"]}`

	for _, tc := range []struct {
		rel    string
		before []string // each marks a vault write the preflight must precede
		says   []string // the block after the call must carry these
	}{
		{"commands/restart.md",
			[]string{`action: "pull"`, "Call `vp_vault_tidy`"},
			[]string{"Only `\"pass\"` or `\"skip\"` lets vault writes go on", "On any other verdict (`\"fail\"` or `\"info\"`), a call error, or an unknown selector", "verbatim", "a merge may be running, wait and check again first", "make no vault write", "Skip the vault sync and the tidy", "continue with the reading steps"}},
		{"commands/wrap.md",
			[]string{"## Step 2"},
			[]string{"Only `\"pass\"` or `\"skip\"` lets vault writes go on", "On any other verdict (`\"fail\"` or `\"info\"`), a call error, or an unknown selector", "verbatim", "a merge may be running, wait and check again first", "halt the wrap before its first write", "make no vault write", "Reading context continues"}},
		{"skills/epic-orchestrator/SKILL.md",
			[]string{"`vp config sync`"},
			[]string{"Only `\"pass\"` or `\"skip\"` lets vault writes go on", "On any other verdict (`\"fail\"` or `\"info\"`), a call error, or an unknown selector", "verbatim", "a merge may be running, wait and check again first", "stop this host's rollout", "make no vault write"}},
	} {
		content := body[tc.rel]
		at := strings.Index(content, preflight)
		if at < 0 {
			t.Errorf("%s: no one-row vault-git-state preflight %s", tc.rel, preflight)
			continue
		}
		for _, write := range tc.before {
			if w := strings.Index(content, write); w < 0 || w < at {
				t.Errorf("%s: the preflight (at %d) must come before %q (at %d)", tc.rel, at, write, w)
			}
		}
		block := content[at:]
		end := len(block)
		for _, stop := range []string{"\n#", "Then run `vp config sync`"} {
			if i := strings.Index(block, stop); i >= 0 && i < end {
				end = i
			}
		}
		flat := strings.Join(strings.Fields(block[:end]), " ")
		for _, want := range tc.says {
			if !strings.Contains(flat, want) {
				t.Errorf("%s: the preflight block must say %q:\n%s", tc.rel, want, block[:end])
			}
		}
	}
}
