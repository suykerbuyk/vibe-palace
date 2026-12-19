// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/suykerbuyk/vibe-palace/internal/codexhook"
)

func codexCheckFixture(t *testing.T, config, hooks string) ([]Result, string) {
	t.Helper()
	root := t.TempDir()
	configPath, hooksPath := filepath.Join(root, "config.toml"), filepath.Join(root, "hooks.json")
	if config != "" {
		if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if hooks != "" {
		if err := os.WriteFile(hooksPath, []byte(hooks), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	skills := filepath.Join(root, "skills")
	if err := os.MkdirAll(skills, 0o700); err != nil {
		t.Fatal(err)
	}
	rows := checkCodexHostAt(configPath, hooksPath, skills, filepath.Join(root, "project-config.toml"))
	return rows, skills
}

func TestCheckCodexHostReportsEnabledDisabledAndConflictSeparately(t *testing.T) {
	rows, _ := codexCheckFixture(t, "[mcp_servers.vibe-palace]\ncommand = \"vp\"\nargs = [\"mcp\"]\nenabled = true\n", "")
	if !strings.Contains(strings.Join(rows[0].Details, " "), "enabled/configured") {
		t.Fatalf("enabled details: %+v", rows[0])
	}
	// Our entry and NO hooks.json at all: the hook half is absent, so Fail.
	if rows[0].Status != Fail {
		t.Fatalf("our entry with no hooks.json: status = %v, want Fail", rows[0].Status)
	}
	rows, _ = codexCheckFixture(t, "[mcp_servers.vibe-palace]\ncommand = \"vp\"\nargs = [\"mcp\"]\nenabled = false\n", "")
	if !strings.Contains(strings.Join(rows[0].Details, " "), "disabled") || rows[0].Status != Info {
		t.Fatalf("disabled details/status: %+v", rows[0])
	}
	rows, _ = codexCheckFixture(t, "[mcp_servers.vibe-palace]\ncommand = \"other\"\nargs = [\"mcp\"]\n", "")
	if !strings.Contains(strings.Join(rows[0].Details, " "), "command conflict") || rows[0].Status != Info {
		t.Fatalf("conflict details/status: %+v", rows[0])
	}
}

func TestCheckCodexHostReportsHooksDisabledAndTrustPending(t *testing.T) {
	rows, _ := codexCheckFixture(t, "[mcp_servers.vibe-palace]\ncommand = \"vp\"\nargs=[\"mcp\"]\n", hooksBoth(okStartRow, okEndRow))
	joined := strings.Join(rows[0].Details, " ")
	if !strings.Contains(joined, "trust pending/unobservable") {
		t.Fatalf("trust uncertainty not reported: %+v", rows[0])
	}
	if rows[0].Status != Pass {
		t.Fatalf("correct configuration: status = %v, want Pass: %+v", rows[0].Status, rows[0])
	}
	root := t.TempDir()
	projectCfg := filepath.Join(root, "project-config.toml")
	if err := os.WriteFile(projectCfg, []byte("[features]\nhooks=false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rows = checkCodexHostAt(filepath.Join(root, "config.toml"), filepath.Join(root, "hooks.json"), filepath.Join(root, "skills"), projectCfg)
	if !strings.Contains(strings.Join(rows[0].Details, " "), "disabled by visible features.hooks=false") {
		t.Fatalf("hooks disabled not reported: %+v", rows[0])
	}
}

func TestCheckCodexHostDoesNotClaimOtherHookLayers(t *testing.T) {
	rows, _ := codexCheckFixture(t, "[mcp_servers.vibe-palace]\nenabled=true\n", `{"hooks":{"SessionStart":[{"hooks":[{"command":"echo project-layer"}]}]}}`)
	joined := strings.Join(rows[0].Details, " ")
	if strings.Contains(joined, "Vibe-Palace SessionStart/SessionEnd entries configured") {
		t.Fatalf("foreign hook layer claimed as owned: %+v", rows[0])
	}
}

func TestCheckCodexHostIgnoresUnmarkedGlobalSkills(t *testing.T) {
	rows, skills := codexCheckFixture(t, "", "")
	if err := os.MkdirAll(filepath.Join(skills, "vpc-custom"), 0o700); err != nil {
		t.Fatal(err)
	}
	rows = checkCodexHostAt(filepath.Join(t.TempDir(), "missing"), filepath.Join(t.TempDir(), "hooks.json"), skills, "")
	if !strings.Contains(strings.Join(rows[0].Details, " "), "0 marked Vibe-Palace skills") {
		t.Fatalf("unmarked custom skill counted as owned: %+v", rows[0])
	}
}

func TestCodexHostSelectorWiring(t *testing.T) {
	if _, ok := Producers["codex-host"]; !ok {
		t.Fatal("codex-host selector missing")
	}
	for _, name := range ProducerOrder {
		if name == "codex-host" {
			return
		}
	}
	t.Fatal("codex-host omitted from ProducerOrder")
}

// ---------------------------------------------------------------------------
// Structural hook checks. EVERY fixture below is a hand-written literal. None
// is generated from internal/codexhook: a fixture built from the descriptor it
// checks moves with that descriptor and reddens nothing. The single generated
// exception is TestCodexHostAgreesWithTheInstaller, which exists to catch a
// second copy of a value drifting away from the installer.
// ---------------------------------------------------------------------------

const (
	okConfig = "[mcp_servers.vibe-palace]\ncommand = \"vp\"\nargs = [\"mcp\"]\n"

	okStartRow = `{"matcher":"^(startup|resume|clear|compact|fork)$","hooks":[{"type":"command","command":"vp codex hook session-start","additionalContextLimit":1200}]}`
	okEndRow   = `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end","timeout":3}]}`
)

// hooksBoth wraps one SessionStart group and one SessionEnd group.
func hooksBoth(start, end string) string {
	return `{"hooks":{"SessionStart":[` + start + `],"SessionEnd":[` + end + `]}}`
}

// rowFor runs the check on a correct vibe-palace MCP entry and the given hooks.json.
func rowFor(t *testing.T, hooks string) Result {
	t.Helper()
	rows, _ := codexCheckFixture(t, okConfig, hooks)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	return rows[0]
}

func rowForOn(t *testing.T, hooks, goos string) Result {
	t.Helper()
	root := t.TempDir()
	cfg, hk := filepath.Join(root, "config.toml"), filepath.Join(root, "hooks.json")
	if err := os.WriteFile(cfg, []byte(okConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hk, []byte(hooks), 0o600); err != nil {
		t.Fatal(err)
	}
	rows := checkCodexHostAtOn(cfg, hk, filepath.Join(root, "skills"), "", goos)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	return rows[0]
}

func wantStatus(t *testing.T, name string, r Result, want Status) {
	t.Helper()
	if r.Status != want {
		t.Errorf("%s: status = %v, want %v\nsummary: %s\ndetails: %q", name, r.Status, want, r.Summary, r.Details)
	}
}

func TestCodexHostPassesOnCorrectConfig(t *testing.T) {
	r := rowFor(t, hooksBoth(okStartRow, okEndRow))
	wantStatus(t, "correct", r, Pass)
	if !strings.Contains(r.Summary, "hook trust is not observable") {
		t.Errorf("a pass must say trust is not observable: %q", r.Summary)
	}
	joined := strings.Join(r.Details, "\n")
	for _, want := range []string{
		"SessionStart: owned row at group index 0 of 1, hook index 0 of 1",
		"SessionEnd: owned row at group index 0 of 1, hook index 0 of 1",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing detail %q in:\n%s", want, joined)
		}
	}
}

func TestCodexHostPassesWithSessionEndMatcherOmitted(t *testing.T) {
	noMatcher := `{"hooks":[{"type":"command","command":"vp codex hook session-end","timeout":3}]}`
	wantStatus(t, "SessionEnd matcher omitted", rowFor(t, hooksBoth(okStartRow, noMatcher)), Pass)
}

func TestCodexHostFailsOnWrongSessionEndMatcher(t *testing.T) {
	for name, end := range map[string]string{
		"matcher end":   `{"matcher":"end","hooks":[{"type":"command","command":"vp codex hook session-end","timeout":3}]}`,
		"empty matcher": `{"matcher":"","hooks":[{"type":"command","command":"vp codex hook session-end","timeout":3}]}`,
		"number":        `{"matcher":7,"hooks":[{"type":"command","command":"vp codex hook session-end","timeout":3}]}`,
	} {
		wantStatus(t, name, rowFor(t, hooksBoth(okStartRow, end)), Fail)
	}
	noStartMatcher := `{"hooks":[{"type":"command","command":"vp codex hook session-start","additionalContextLimit":1200}]}`
	wantStatus(t, "SessionStart matcher omitted", rowFor(t, hooksBoth(noStartMatcher, okEndRow)), Fail)
}

func TestCodexHostFailsOnAbsentEventAndHooksShapes(t *testing.T) {
	for name, hooks := range map[string]string{
		"hooks empty object":   `{"hooks":{}}`,
		"no hooks key":         `{}`,
		"SessionEnd omitted":   `{"hooks":{"SessionStart":[` + okStartRow + `]}}`,
		"SessionStart omitted": `{"hooks":{"SessionEnd":[` + okEndRow + `]}}`,
		"SessionEnd empty":     `{"hooks":{"SessionStart":[` + okStartRow + `],"SessionEnd":[]}}`,
	} {
		r := rowFor(t, hooks)
		wantStatus(t, name, r, Fail)
		if !strings.Contains(r.Summary, "vp mcp install --codex") {
			t.Errorf("%s: summary must name the remedy: %q", name, r.Summary)
		}
	}
	// The file itself absent: codexCheckFixture writes no file for "".
	wantStatus(t, "hooks.json absent", rowFor(t, ""), Fail)
}

func TestCodexHostInfoOnPresentButMalformedStructure(t *testing.T) {
	for name, hooks := range map[string]string{
		"hooks is a list":     `{"hooks":[]}`,
		"hooks is null":       `{"hooks":null}`,
		"event is a string":   `{"hooks":{"SessionStart":"x","SessionEnd":[` + okEndRow + `]}}`,
		"event is null":       `{"hooks":{"SessionStart":[` + okStartRow + `],"SessionEnd":null}}`,
		"invalid JSON":        `{"hooks":`,
		"top level is a list": `[]`,
		"trailing garbage":    `{"hooks":{}} x`,
	} {
		wantStatus(t, name, rowFor(t, hooks), Info)
	}
}

func TestCodexHostFailsOnNonIntegerNumbers(t *testing.T) {
	end := func(timeout string) string {
		return `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end","timeout":` + timeout + `}]}`
	}
	start := func(limit string) string {
		return `{"matcher":"^(startup|resume|clear|compact|fork)$","hooks":[{"type":"command","command":"vp codex hook session-start","additionalContextLimit":` + limit + `}]}`
	}
	for _, timeout := range []string{`3.0`, `3e0`, `"3"`, `3.5`, `true`, `-3`, `99999999999999999999`} {
		wantStatus(t, "timeout "+timeout, rowFor(t, hooksBoth(okStartRow, end(timeout))), Fail)
	}
	for _, limit := range []string{`1200.0`, `1.2e3`, `"1200"`, `99999999999999999999`, `0`} {
		wantStatus(t, "limit "+limit, rowFor(t, hooksBoth(start(limit), okEndRow)), Fail)
	}
	// The correct integers still pass, so the cases above fail for their form.
	wantStatus(t, "control", rowFor(t, hooksBoth(start(`1200`), end(`3`))), Pass)
}

func TestCodexHostFailsOnWrongOrMissingValues(t *testing.T) {
	cases := map[string]string{
		"SessionEnd row missing":     `{"hooks":{"SessionStart":[` + okStartRow + `],"SessionEnd":[{"matcher":"other","hooks":[{"type":"command","command":"echo end"}]}]}}`,
		"SessionStart row missing":   `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo start"}]}],"SessionEnd":[` + okEndRow + `]}}`,
		"owned row twice":            `{"hooks":{"SessionStart":[` + okStartRow + `,` + okStartRow + `],"SessionEnd":[` + okEndRow + `]}}`,
		"wrong SessionStart matcher": hooksBoth(`{"matcher":"startup","hooks":[{"type":"command","command":"vp codex hook session-start","additionalContextLimit":1200}]}`, okEndRow),
		"timeout 5":                  hooksBoth(okStartRow, `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end","timeout":5}]}`),
		"limit 100":                  hooksBoth(`{"matcher":"^(startup|resume|clear|compact|fork)$","hooks":[{"type":"command","command":"vp codex hook session-start","additionalContextLimit":100}]}`, okEndRow),
		"timeout on SessionStart":    hooksBoth(`{"matcher":"^(startup|resume|clear|compact|fork)$","hooks":[{"type":"command","command":"vp codex hook session-start","additionalContextLimit":1200,"timeout":3}]}`, okEndRow),
		"no timeout on SessionEnd":   hooksBoth(okStartRow, `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end"}]}`),
		"type is not command":        hooksBoth(okStartRow, `{"matcher":"other","hooks":[{"type":"prompt","command":"vp codex hook session-end","timeout":3}]}`),
	}
	for name, hooks := range cases {
		r := rowFor(t, hooks)
		wantStatus(t, name, r, Fail)
		// The re-trust cost is stated conditionally: vp cannot observe trust.
		for _, want := range []string{"vp mcp install --codex", "may require reviewing/trusting the hooks in Codex", "vp cannot observe whether it will"} {
			if !strings.Contains(r.Summary, want) {
				t.Errorf("%s: summary lacks %q: %s", name, want, r.Summary)
			}
		}
		if strings.Contains(r.Summary, "will ask you to re-trust") || strings.Contains(r.Summary, "will require") {
			t.Errorf("%s: re-trust must not be stated as certain: %s", name, r.Summary)
		}
	}
}

func TestCodexHostSubstringInForeignRowIsNotOwned(t *testing.T) {
	// The two strings appear only inside a foreign row's unrelated field. The
	// old substring test reported this as configured.
	foreign := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo hi","note":"codex hook session-start codex hook session-end"}]}]}}`
	wantStatus(t, "substring in a foreign field", rowFor(t, foreign), Fail)
}

func TestCodexHostLegacyVPFormIsInfo(t *testing.T) {
	quotedStart := `{"matcher":"^(startup|resume|clear|compact|fork)$","hooks":[{"type":"command","command":"\"/home/someone/.local/bin/vp\" codex hook session-start","additionalContextLimit":1200}]}`
	quotedEnd := `{"matcher":"other","hooks":[{"type":"command","command":"\"/home/someone/.local/bin/vp\" codex hook session-end","timeout":3}]}`
	r := rowFor(t, hooksBoth(quotedStart, quotedEnd))
	wantStatus(t, "quoted absolute specimen", r, Info)
	if !strings.Contains(r.Summary, "legacy") {
		t.Errorf("summary should name the legacy form: %q", r.Summary)
	}
	for name, end := range map[string]string{
		"unquoted absolute": `{"matcher":"other","hooks":[{"type":"command","command":"/usr/local/bin/vp codex hook session-end","timeout":3}]}`,
		"vp.exe":            `{"matcher":"other","hooks":[{"type":"command","command":"vp.exe codex hook session-end","timeout":3}]}`,
	} {
		wantStatus(t, name, rowFor(t, hooksBoth(okStartRow, end)), Info)
	}
	// A legacy commandWindows beside a canonical command, evaluated on Windows.
	winLegacy := `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end","commandWindows":"\"C:\\Users\\x\\vp.exe\" codex hook session-end","timeout":3}]}`
	wantStatus(t, "legacy commandWindows on windows", rowForOn(t, hooksBoth(okStartRow, winLegacy), "windows"), Info)
}

func TestCodexHostNonVPSuffixCommandIsForeignSoTheEventIsMissing(t *testing.T) {
	for name, cmd := range map[string]string{
		"echo":           `echo codex hook session-end`,
		"echo trailing":  `echo codex hook session-end  `,
		"quoted echo":    `\"/bin/echo\" codex hook session-end`,
		"extra argument": `vp codex hook session-end --extra`,
		"unterminated":   `\"/usr/bin/vp codex hook session-end`,
	} {
		end := `{"matcher":"other","hooks":[{"type":"command","command":"` + cmd + `","timeout":3}]}`
		r := rowFor(t, hooksBoth(okStartRow, end))
		wantStatus(t, name, r, Fail)
		// Such a command does not run vp, so it is a FOREIGN row (vp would
		// neither replace nor remove it) and the event has no Vibe-Palace row.
		if !strings.Contains(r.Summary, "no Vibe-Palace row") {
			t.Errorf("%s: want a missing-row finding, got: %s", name, r.Summary)
		}
		if !strings.Contains(strings.Join(r.Details, "\n"), "SessionEnd: 1 foreign handler(s)") {
			t.Errorf("%s: the command should be counted as a foreign handler: %q", name, r.Details)
		}
	}
}

func TestCodexHostCommandWindowsOnlyCountsOnWindows(t *testing.T) {
	nonVP := `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end","commandWindows":"echo codex hook session-end","timeout":3}]}`
	bothOK := `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end","commandWindows":"vp codex hook session-end","timeout":3}]}`
	nonString := `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end","commandWindows":7,"timeout":3}]}`
	// effective command on Windows is commandWindows, even if command is not vp
	windowsOnlyOK := `{"matcher":"other","hooks":[{"type":"command","command":"echo codex hook session-end","commandWindows":"vp codex hook session-end","timeout":3}]}`

	r := rowForOn(t, hooksBoth(okStartRow, nonVP), "windows")
	wantStatus(t, "windows + non-vp override", r, Fail)
	// The command Codex runs on Windows is the override, which does not run vp,
	// so the row is foreign and the event has no Vibe-Palace row.
	if !strings.Contains(r.Summary, "no Vibe-Palace row") {
		t.Errorf("finding should be a missing row: %s", r.Summary)
	}
	wantStatus(t, "windows + canonical both", rowForOn(t, hooksBoth(okStartRow, bothOK), "windows"), Pass)
	wantStatus(t, "windows + non-string override", rowForOn(t, hooksBoth(okStartRow, nonString), "windows"), Fail)
	wantStatus(t, "windows + vp override of a non-vp command", rowForOn(t, hooksBoth(okStartRow, windowsOnlyOK), "windows"), Pass)

	// Elsewhere commandWindows is ignored: no verdict, no note.
	for _, goos := range []string{"linux", "darwin"} {
		r := rowForOn(t, hooksBoth(okStartRow, nonVP), goos)
		wantStatus(t, goos+" + non-vp override", r, Pass)
		if strings.Contains(strings.Join(r.Details, " ")+r.Summary, "commandWindows") {
			t.Errorf("%s must not mention commandWindows: %+v", goos, r)
		}
		wantStatus(t, goos+" + non-string override", rowForOn(t, hooksBoth(okStartRow, nonString), goos), Pass)
	}
}

func TestCodexHostOtherUnknownFieldsAreTolerated(t *testing.T) {
	end := `{"matcher":"other","extra":1,"hooks":[{"type":"command","command":"vp codex hook session-end","timeout":3,"statusMessage":"x","async":true}]}`
	wantStatus(t, "extra unknown fields", rowFor(t, hooksBoth(okStartRow, end)), Pass)
}

func TestClassifyCommandTrimsShellDelimitersOnly(t *testing.T) {
	spec := codexhook.OwnedHookSpecs()[1]
	for cmd, want := range map[string]hookState{
		"  vp codex hook session-end":           hookOK,
		"vp codex hook session-end  ":           hookOK,
		"\tvp codex hook session-end\r\n":       hookOK,
		"  /usr/bin/vp codex hook session-end ": hookLegacy,
		"":                                      hookWrong,
		"   \t\r\n":                             hookWrong,
		// U+00A0 is not a shell delimiter: it stays part of the token.
		"vp codex hook session-end\u00a0": hookWrong,
		"\u00a0vp codex hook session-end": hookWrong,
	} {
		if got, _ := classifyCommand(cmd, spec, "linux"); got != want {
			t.Errorf("classifyCommand(%q) = %v, want %v", cmd, got, want)
		}
	}
}

func TestClassifyCommandBasenameCase(t *testing.T) {
	spec := codexhook.OwnedHookSpecs()[1]
	for _, cmd := range []string{
		`VP.EXE codex hook session-end`,
		`"C:\Tools\Vp.Exe" codex hook session-end`,
		`Vp codex hook session-end`,
	} {
		if got, _ := classifyCommand(cmd, spec, "windows"); got != hookLegacy {
			t.Errorf("windows: classifyCommand(%q) = %v, want legacy", cmd, got)
		}
		for _, goos := range []string{"linux", "darwin"} {
			if got, _ := classifyCommand(cmd, spec, goos); got != hookWrong {
				t.Errorf("%s: classifyCommand(%q) = %v, want wrong", goos, cmd, got)
			}
		}
	}
	for _, cmd := range []string{`vpx codex hook session-end`, `echo codex hook session-end`, `vp codex hook session-start`, `vp codex hook`} {
		for _, goos := range []string{"windows", "linux", "darwin"} {
			if got, _ := classifyCommand(cmd, spec, goos); got == hookOK || got == hookLegacy {
				t.Errorf("%s: classifyCommand(%q) = %v, want wrong", goos, cmd, got)
			}
		}
	}
}

func TestCodexHostForeignRowsAreCountedNeverFailed(t *testing.T) {
	foreignStart := `{"hooks":[{"type":"command","command":"some-other-tool on-start"}]}`
	foreignEnd := `{"hooks":[{"type":"command","command":"some-other-tool on-end"}]}`
	hooks := `{"hooks":{"SessionStart":[` + foreignStart + `,` + foreignStart + `,` + okStartRow + `],"SessionEnd":[` + foreignEnd + `,` + okEndRow + `]}}`
	r := rowFor(t, hooks)
	wantStatus(t, "foreign rows ahead", r, Pass)
	joined := strings.Join(r.Details, "\n")
	for _, want := range []string{
		"SessionStart: owned row at group index 2 of 3, hook index 0 of 1",
		"SessionEnd: owned row at group index 1 of 2, hook index 0 of 1",
		"SessionStart: 2 foreign handler(s)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing detail %q in:\n%s", want, joined)
		}
	}
}

func TestCodexHostReportsHookIndexWithinAGroup(t *testing.T) {
	// A foreign handler BEFORE ours inside the same group shifts the hook index
	// but not the group index; Codex's positional trust key carries both.
	start := `{"matcher":"^(startup|resume|clear|compact|fork)$","hooks":[{"type":"command","command":"some-other-tool on-start"},{"type":"command","command":"vp codex hook session-start","additionalContextLimit":1200}]}`
	r := rowFor(t, hooksBoth(start, okEndRow))
	wantStatus(t, "foreign handler first in group", r, Pass)
	if !strings.Contains(strings.Join(r.Details, "\n"), "SessionStart: owned row at group index 0 of 1, hook index 1 of 2") {
		t.Errorf("hook index not reported: %q", r.Details)
	}
}

func TestCodexHostInfoArms(t *testing.T) {
	good := hooksBoth(okStartRow, okEndRow)
	write := func(root, name, body string) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	type tc struct {
		name, config, hooks, summary string
	}
	for _, c := range []tc{
		{"no config", "", good, "Codex not configured for Vibe-Palace"},
		{"malformed TOML", "[mcp_servers", good, "not valid TOML"},
		{"no entry", "[other]\nx = 1\n", good, "not registered with Codex"},
		{"disabled", "[mcp_servers.vibe-palace]\ncommand = \"vp\"\nargs = [\"mcp\"]\nenabled = false\n", "", "disabled or not a vp mcp entry"},
		{"foreign command", "[mcp_servers.vibe-palace]\ncommand = \"other\"\nargs = [\"mcp\"]\n", "", "disabled or not a vp mcp entry"},
		{"wrong transport", "[mcp_servers.vibe-palace]\ncommand = \"vp\"\nargs = [\"serve\"]\n", "", "disabled or not a vp mcp entry"},
		{"hooks feature off", okConfig + "[features]\nhooks = false\n", "", "features.hooks=false"},
		{"hooks.json malformed", okConfig, `{"hooks":`, "cannot be evaluated"},
	} {
		root := t.TempDir()
		cfg := filepath.Join(root, "config.toml")
		if c.config != "" {
			write(root, "config.toml", c.config)
		}
		hk := filepath.Join(root, "hooks.json")
		if c.hooks != "" {
			write(root, "hooks.json", c.hooks)
		}
		rows := checkCodexHostAt(cfg, hk, filepath.Join(root, "skills"), "")
		wantStatus(t, c.name, rows[0], Info)
		if !strings.Contains(rows[0].Summary, c.summary) {
			t.Errorf("%s: summary %q lacks %q", c.name, rows[0].Summary, c.summary)
		}
	}
}

func TestCodexHostNeverFailsWithoutOurMCPEntry(t *testing.T) {
	broken := `{"hooks":{}}`
	for name, config := range map[string]string{
		"no entry":          "[other]\nx = 1\n",
		"disabled":          "[mcp_servers.vibe-palace]\ncommand = \"vp\"\nargs = [\"mcp\"]\nenabled = false\n",
		"foreign command":   "[mcp_servers.vibe-palace]\ncommand = \"other\"\nargs = [\"mcp\"]\n",
		"hooks feature off": okConfig + "[features]\nhooks = false\n",
	} {
		rows, _ := codexCheckFixture(t, config, broken)
		if rows[0].Status == Fail {
			t.Errorf("%s: must never Fail: %+v", name, rows[0])
		}
	}
}

func TestCodexHostAgreesWithTheInstaller(t *testing.T) {
	// The one GENERATED fixture: what the installer writes must pass. A value
	// re-spelled in this package instead of read from the descriptor reddens it.
	hooks := filepath.Join(t.TempDir(), "hooks.json")
	if _, err := codexhook.InstallHooks(hooks); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(hooks)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, "installer output", rowFor(t, string(raw)), Pass)
}

// codexFixtureHomes points every home variable the check can consult at
// distinct temp directories, so a test that calls the real CheckCodexHost can
// reach neither the developer's ~/.codex nor, on Windows, their profile.
func codexFixtureHomes(t *testing.T) (home, codexHome string) {
	t.Helper()
	root := t.TempDir()
	home, codexHome = filepath.Join(root, "home"), filepath.Join(root, "codexhome")
	for _, d := range []string{home, codexHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	setFixtureHome(t, home)
	t.Setenv("CODEX_HOME", codexHome)
	return home, codexHome
}

// setFixtureHome re-points HOME and USERPROFILE (os.UserHomeDir reads HOME on
// Unix and USERPROFILE on Windows) at dir.
func setFixtureHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func writeFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCodexHostFixtureHomesSetsEveryHomeVariable(t *testing.T) {
	home, codexHome := codexFixtureHomes(t)
	got, err := os.UserHomeDir()
	if err != nil || got != home {
		t.Fatalf("os.UserHomeDir() = %q, %v; want the fixture %q", got, err, home)
	}
	if os.Getenv("HOME") != home || os.Getenv("USERPROFILE") != home || os.Getenv("CODEX_HOME") != codexHome {
		t.Fatalf("HOME=%q USERPROFILE=%q CODEX_HOME=%q", os.Getenv("HOME"), os.Getenv("USERPROFILE"), os.Getenv("CODEX_HOME"))
	}
}

func TestCodexHostRealEntryPointUsesCodexHome(t *testing.T) {
	home, codexHome := codexFixtureHomes(t)
	// Read through HOME this would be a Fail: the SessionEnd row is missing.
	writeFixture(t, filepath.Join(home, ".codex", "config.toml"), okConfig)
	writeFixture(t, filepath.Join(home, ".codex", "hooks.json"), `{"hooks":{"SessionStart":[`+okStartRow+`]}}`)
	// Read through CODEX_HOME it is correct.
	writeFixture(t, filepath.Join(codexHome, "config.toml"), okConfig)
	writeFixture(t, filepath.Join(codexHome, "hooks.json"), hooksBoth(okStartRow, okEndRow))
	rows := CheckCodexHost()
	wantStatus(t, "CODEX_HOME fixture", rows[0], Pass)
}

func TestCodexHostRealEntryPointHomeSelectsSkills(t *testing.T) {
	_, codexHome := codexFixtureHomes(t)
	writeFixture(t, filepath.Join(codexHome, "config.toml"), okConfig)
	writeFixture(t, filepath.Join(codexHome, "hooks.json"), hooksBoth(okStartRow, okEndRow))

	root := t.TempDir()
	homeWith, homeWithout := filepath.Join(root, "with"), filepath.Join(root, "without")
	writeFixture(t, filepath.Join(homeWith, ".agents", "skills", "vp-marker", "agents", "openai.yaml"), "policy:\n  allow_implicit_invocation: false\n")
	if err := os.MkdirAll(homeWithout, 0o700); err != nil {
		t.Fatal(err)
	}
	skillsLine := func(home string) string {
		setFixtureHome(t, home)
		for _, d := range CheckCodexHost()[0].Details {
			if strings.HasPrefix(d, "global Codex skills:") {
				return d
			}
		}
		t.Fatalf("no skills detail for %s", home)
		return ""
	}
	with, without := skillsLine(homeWith), skillsLine(homeWithout)
	if with != "global Codex skills: 1 marked Vibe-Palace skills" {
		t.Errorf("with marker: %q", with)
	}
	if without != "global Codex skills: directory unavailable" {
		t.Errorf("without marker: %q", without)
	}
	if with == without {
		t.Fatal("the skills detail did not change with HOME: HOME is not being read")
	}
}

func TestCodexHostRealEntryPointFallsBackToHome(t *testing.T) {
	home, _ := codexFixtureHomes(t)
	t.Setenv("CODEX_HOME", "")
	writeFixture(t, filepath.Join(home, ".codex", "config.toml"), okConfig)
	writeFixture(t, filepath.Join(home, ".codex", "hooks.json"), hooksBoth(okStartRow, okEndRow))
	wantStatus(t, "CODEX_HOME unset", CheckCodexHost()[0], Pass)
}

// TestCodexHostProductionPassesTheRealPlatform pins that checkCodexHostAt (what
// CheckCodexHost calls) passes runtime.GOOS through: a VP.EXE spelling is a
// working legacy command on Windows and a wrong command everywhere else.
func TestCodexHostProductionPassesTheRealPlatform(t *testing.T) {
	end := `{"matcher":"other","hooks":[{"type":"command","command":"VP.EXE codex hook session-end","timeout":3}]}`
	root := t.TempDir()
	cfg, hk := filepath.Join(root, "config.toml"), filepath.Join(root, "hooks.json")
	writeFixture(t, cfg, okConfig)
	writeFixture(t, hk, hooksBoth(okStartRow, end))
	got := checkCodexHostAt(cfg, hk, filepath.Join(root, "skills"), "")[0]
	want := Fail
	if runtime.GOOS == "windows" {
		want = Info
	}
	wantStatus(t, "VP.EXE on "+runtime.GOOS, got, want)
}

// A trailing-delimiter command is OURS (the shared ownership rule trims ASCII
// space, tab, CR and LF) and it runs: classifyCommand trims the same set, so
// the canonical command with trailing spaces is hookOK, not legacy. The row is
// therefore a Pass, never "missing". A trailing U+00A0 is not a delimiter, so
// that row is not ours and the event stays missing.
func TestCodexHostTrailingDelimiterOwnedRowPasses(t *testing.T) {
	for name, tail := range map[string]string{"spaces": "  ", "tab": "\\t", "crlf": "\\r\\n"} {
		end := `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end` + tail + `","timeout":3}]}`
		start := `{"matcher":"^(startup|resume|clear|compact|fork)$","hooks":[{"type":"command","command":"vp codex hook session-start` + tail + `","additionalContextLimit":1200}]}`
		r := rowFor(t, hooksBoth(start, end))
		wantStatus(t, "trailing "+name, r, Pass)
		if strings.Contains(r.Summary, "no Vibe-Palace row") {
			t.Errorf("trailing %s reported missing: %s", name, r.Summary)
		}
	}
	nbsp := `{"matcher":"other","hooks":[{"type":"command","command":"vp codex hook session-end\u00a0","timeout":3}]}`
	r := rowFor(t, hooksBoth(okStartRow, nbsp))
	wantStatus(t, "trailing NBSP", r, Fail)
	if !strings.Contains(r.Summary, "no Vibe-Palace row") {
		t.Errorf("a trailing NBSP row is not ours and must read as missing: %s", r.Summary)
	}
}
