// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package check

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/suykerbuyk/vibe-palace/internal/codexhook"
)

// CheckCodexHost reports the Codex configuration Vibe-Palace can inspect.
//
// Codex does not expose effective hook trust through a stable CLI API, and vp
// cannot reproduce its trust hash, so this check NEVER reports trust. A Pass
// means "configured correctly", not "the hooks will run".
//
// Verdicts (one row, "Codex host"):
//   - Fail only when the vibe-palace MCP entry is ours (a vp executable, mcp
//     transport, not disabled) AND the hook half is broken: an owned row
//     missing, duplicated, or wrong in command, matcher, type, timeout or
//     additionalContextLimit. The remedy is `vp mcp install --codex`.
//   - Pass when the entry is ours and both hooks are correct.
//   - Info for everything vp cannot qualify: not configured, a disabled or
//     foreign entry, features.hooks=false (the operator's own setting), an
//     unreadable or malformed file, and a legacy-but-working command form.
func CheckCodexHost() []Result {
	home, err := os.UserHomeDir()
	if err != nil {
		return []Result{{Name: "Codex host", Status: Info, Summary: "home directory unavailable: " + err.Error()}}
	}
	codexHome := os.Getenv("CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	return checkCodexHostAt(filepath.Join(codexHome, "config.toml"), filepath.Join(codexHome, "hooks.json"), filepath.Join(home, ".agents", "skills"), "")
}

// codexTrustCaveat is the conditional re-trust sentence every remedy carries.
// It mirrors internal/mcphost's codexHookTrustAdvisory: vp cannot read Codex's
// trust state, so it never promises that a rewrite will (or will not) ask.
const codexTrustCaveat = "Reinstalling rewrites hooks.json and may require reviewing/trusting the hooks in Codex; vp cannot observe whether it will."

func checkCodexHostAt(configPath, hooksPath, skillsPath, projectConfigPath string) []Result {
	return checkCodexHostAtOn(configPath, hooksPath, skillsPath, projectConfigPath, runtime.GOOS)
}

// checkCodexHostAtOn is checkCodexHostAt with the platform named, so a test can
// pin Windows-only behaviour (commandWindows, executable-name case) on any OS.
func checkCodexHostAtOn(configPath, hooksPath, skillsPath, projectConfigPath, goos string) []Result {
	r := Result{Name: "Codex host", Status: Info}

	// MCP entry: the status-relevant facts are cfgState and ours; the detail
	// lines are kept as they always were.
	const (
		cfgUnreadable = iota
		cfgMalformed
		cfgNoEntry
		cfgForeign // present but disabled, not a vp executable, or not mcp transport
		cfgOurs
	)
	cfgState := cfgUnreadable
	raw, err := os.ReadFile(configPath)
	if err == nil {
		var doc map[string]any
		if _, err := toml.Decode(string(raw), &doc); err != nil {
			cfgState = cfgMalformed
			r.Details = append(r.Details, "MCP config: malformed TOML")
		} else if servers, ok := doc["mcp_servers"].(map[string]any); !ok || servers["vibe-palace"] == nil {
			cfgState = cfgNoEntry
			r.Details = append(r.Details, "MCP config: vibe-palace not configured")
		} else if server, ok := servers["vibe-palace"].(map[string]any); ok {
			cfgState = cfgForeign
			command, _ := server["command"].(string)
			args, _ := server["args"].([]any)
			if filepath.Base(command) != "vp" && filepath.Base(command) != "vp.exe" {
				r.Details = append(r.Details, "MCP config: command conflict (not a recognized vp executable)")
			} else if len(args) == 0 || args[0] != "mcp" {
				r.Details = append(r.Details, "MCP config: transport conflict (expected vp mcp)")
			} else if enabled, exists := server["enabled"].(bool); exists && !enabled {
				r.Details = append(r.Details, "MCP config: vibe-palace disabled")
			} else {
				cfgState = cfgOurs
				r.Details = append(r.Details, "MCP config: vibe-palace enabled/configured")
			}
		}
	}

	hooksDisabled := false
	for _, path := range []string{configPath, projectConfigPath} {
		var doc map[string]any
		if _, err := toml.DecodeFile(path, &doc); err == nil {
			if features, ok := doc["features"].(map[string]any); ok {
				if enabled, ok := features["hooks"].(bool); ok && !enabled {
					hooksDisabled = true
				}
			}
		}
	}

	ev := evaluateCodexHooksOn(hooksPath, goos)
	switch {
	case hooksDisabled:
		r.Details = append(r.Details, "hooks: disabled by visible features.hooks=false")
	case ev.unqualifiable != "":
		r.Details = append(r.Details, "hooks: hooks.json cannot be evaluated ("+ev.unqualifiable+"); trust state unobservable")
	case ev.allConfigured():
		r.Details = append(r.Details, "hooks: Vibe-Palace SessionStart/SessionEnd entries configured; trust pending/unobservable")
	default:
		r.Details = append(r.Details, "hooks: Vibe-Palace user hooks entry missing; trust state unobservable")
	}
	if ev.unqualifiable == "" {
		for _, e := range ev.events {
			r.Details = append(r.Details, e.details...)
		}
	}

	if entries, err := os.ReadDir(skillsPath); err == nil {
		owned := 0
		for _, entry := range entries {
			if entry.IsDir() {
				raw, _ := os.ReadFile(filepath.Join(skillsPath, entry.Name(), "agents", "openai.yaml"))
				if strings.Contains(string(raw), "allow_implicit_invocation: false") {
					owned++
				}
			}
		}
		r.Details = append(r.Details, fmt.Sprintf("global Codex skills: %d marked Vibe-Palace skills", owned))
	} else {
		r.Details = append(r.Details, "global Codex skills: directory unavailable")
	}

	// The verdict, in the order of the plan's table: rows 1-6 stop, then 9, 8, 7.
	switch {
	case cfgState == cfgUnreadable:
		r.Summary = "Codex not configured for Vibe-Palace (no readable config.toml)"
	case cfgState == cfgMalformed:
		r.Summary = "Codex config.toml is not valid TOML; hooks not evaluated"
	case cfgState == cfgNoEntry:
		r.Summary = "Vibe-Palace is not registered with Codex (vp mcp install --codex registers it)"
	case cfgState == cfgForeign:
		r.Summary = "Codex has a vibe-palace entry that is disabled or not a vp mcp entry; hooks not evaluated"
	case hooksDisabled:
		r.Summary = "Codex hooks are disabled by features.hooks=false (your setting)"
	case ev.unqualifiable != "":
		r.Summary = "Codex hooks.json cannot be evaluated: " + ev.unqualifiable
	default:
		if findings := ev.brokenFindings(); len(findings) > 0 {
			r.Status = Fail
			r.Summary = "Codex hooks for Vibe-Palace are broken: " + strings.Join(findings, "; ") +
				". Fix: vp mcp install --codex. " + codexTrustCaveat + " Hook trust itself is not observable."
		} else if ev.anyLegacy() {
			r.Summary = "Codex hooks use a legacy vp command form that should still run; vp mcp install --codex would normalize it, and that rewrite may require reviewing/trusting the hooks in Codex (vp cannot observe whether it will)"
		} else {
			r.Status = Pass
			r.Summary = "Codex configuration is correct; hook trust is not observable, so a pass means configured, not that the hooks will run"
		}
	}
	return []Result{r}
}

// hookState is the verdict on one event's Vibe-Palace hook row.
type hookState int

const (
	hookOK         hookState = iota // exactly one owned row, every field correct
	hookLegacy                      // correct, but written as a legacy vp command form
	hookMissing                     // no owned row
	hookDuplicated                  // two or more owned rows
	hookWrong                       // one owned row with a wrong field
)

type eventEval struct {
	state    hookState
	findings []string // why the state is missing/duplicated/wrong
	details  []string // Info lines: position, foreign handlers
}

type hooksEval struct {
	// unqualifiable is non-empty when the file, or a PRESENT structure in it,
	// cannot be read. It is Info, never Fail: the row cannot qualify its data.
	unqualifiable string
	events        []eventEval
}

func (h hooksEval) allConfigured() bool {
	if len(h.events) == 0 {
		return false
	}
	for _, e := range h.events {
		if e.state != hookOK && e.state != hookLegacy {
			return false
		}
	}
	return true
}

func (h hooksEval) anyLegacy() bool {
	for _, e := range h.events {
		if e.state == hookLegacy {
			return true
		}
	}
	return false
}

// brokenFindings lists every missing, duplicated or wrong event, in event order.
func (h hooksEval) brokenFindings() []string {
	var out []string
	for _, e := range h.events {
		if e.state == hookMissing || e.state == hookDuplicated || e.state == hookWrong {
			out = append(out, e.findings...)
		}
	}
	return out
}

// evaluateCodexHooksOn checks hooks.json structurally against the descriptor
// the installer writes from (codexhook.OwnedHookSpecs). goos names the platform
// so Windows-only behaviour is testable anywhere.
func evaluateCodexHooksOn(path, goos string) hooksEval {
	specs := codexhook.OwnedHookSpecs()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return allMissing(specs, "hooks.json is absent")
		}
		return hooksEval{unqualifiable: "unreadable: " + err.Error()}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var top any
	if err := dec.Decode(&top); err != nil {
		return hooksEval{unqualifiable: "not valid JSON"}
	}
	if _, err := dec.Token(); err != io.EOF {
		return hooksEval{unqualifiable: "not valid JSON (trailing data)"}
	}
	doc, ok := top.(map[string]any)
	if !ok {
		return hooksEval{unqualifiable: "top level is not an object"}
	}
	hooksVal, present := doc["hooks"]
	if !present {
		return allMissing(specs, "hooks.json has no hooks key")
	}
	hooks, ok := hooksVal.(map[string]any)
	if !ok {
		return hooksEval{unqualifiable: "the hooks key is not an object"}
	}
	var out hooksEval
	for _, spec := range specs {
		val, present := hooks[spec.Event]
		if !present {
			out.events = append(out.events, eventEval{state: hookMissing, findings: []string{spec.Event + ": no " + spec.Event + " entry"}})
			continue
		}
		groups, ok := val.([]any)
		if !ok {
			return hooksEval{unqualifiable: spec.Event + " is present but not a list"}
		}
		out.events = append(out.events, evaluateEvent(spec, groups, goos))
	}
	return out
}

func allMissing(specs []codexhook.HookSpec, why string) hooksEval {
	var out hooksEval
	for _, spec := range specs {
		out.events = append(out.events, eventEval{state: hookMissing, findings: []string{spec.Event + ": " + why}})
	}
	return out
}

// ownedRef is one command entry that belongs to Vibe-Palace, with its position.
type ownedRef struct {
	group, hook, groupCount, hookCount int
	groupObj, handler                  map[string]any
}

func evaluateEvent(spec codexhook.HookSpec, groups []any, goos string) eventEval {
	var owned []ownedRef
	foreign := 0
	for gi, g := range groups {
		group, ok := g.(map[string]any)
		if !ok {
			foreign++
			continue
		}
		handlers, ok := group["hooks"].([]any)
		if !ok {
			foreign++
			continue
		}
		for hi, h := range handlers {
			handler, ok := h.(map[string]any)
			if !ok {
				foreign++
				continue
			}
			// Row identity is the installer's own rule, shared by call
			// (OwnsHandler): the command Codex runs on goos must parse as vp
			// with exactly spec.Args. A command that merely ends in the same
			// words is foreign: vp never replaces, removes or fixes it.
			if codexhook.OwnsHandler(handler, spec, goos) {
				owned = append(owned, ownedRef{gi, hi, len(groups), len(handlers), group, handler})
			} else {
				foreign++
			}
		}
	}
	e := eventEval{}
	if foreign > 0 {
		e.details = append(e.details, fmt.Sprintf("%s: %d foreign handler(s)", spec.Event, foreign))
	}
	switch len(owned) {
	case 0:
		e.state = hookMissing
		e.findings = []string{spec.Event + ": no Vibe-Palace row (a command ending in \"" + strings.TrimSpace(spec.Suffix) + "\")"}
		return e
	case 1:
	default:
		e.state = hookDuplicated
		e.findings = []string{fmt.Sprintf("%s: Vibe-Palace row present %d times", spec.Event, len(owned))}
		return e
	}
	o := owned[0]
	e.details = append(e.details, fmt.Sprintf("%s: owned row at group index %d of %d, hook index %d of %d", spec.Event, o.group, o.groupCount, o.hook, o.hookCount))

	var wrong []string
	state := hookOK
	note := func(s hookState, why string) {
		if s == hookWrong {
			wrong = append(wrong, spec.Event+": "+why)
		} else if s == hookLegacy && state == hookOK {
			state = hookLegacy
		}
	}

	// Ownership already established that the effective command (commandWindows
	// on Windows when present, otherwise command; commandWindows elsewhere is
	// ignored with no verdict) parses as vp, so it is canonical or legacy.
	cmd, _ := codexhook.EffectiveCommand(o.handler, goos)
	if s, why := classifyCommand(cmd, spec, goos); s == hookWrong {
		note(hookWrong, why)
	} else if s == hookLegacy {
		note(hookLegacy, "")
	}

	if t, _ := o.handler["type"].(string); t != "command" {
		note(hookWrong, fmt.Sprintf("type is %s, want \"command\"", jsonText(o.handler["type"])))
	}

	if m, has := o.groupObj["matcher"]; has {
		if ms, ok := m.(string); !ok || ms != spec.Matcher {
			note(hookWrong, fmt.Sprintf("matcher is %s, want %q", jsonText(m), spec.Matcher))
		}
	} else if !spec.MatcherMayBeOmitted {
		note(hookWrong, fmt.Sprintf("matcher is absent, want %q", spec.Matcher))
	}

	for _, f := range []struct {
		key  string
		want int
	}{{"timeout", spec.Timeout}, {"additionalContextLimit", spec.AdditionalContextLimit}} {
		if why := checkIntegerField(o.handler, f.key, f.want); why != "" {
			note(hookWrong, why)
		}
	}

	if len(wrong) > 0 {
		e.state, e.findings = hookWrong, wrong
		return e
	}
	e.state = state
	return e
}

var integerSyntax = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

// checkIntegerField requires key to be absent when want is 0, and otherwise a
// JSON integer (integer syntax, int64 range) equal to want. Codex declares both
// fields as integers, so 3.0, 3e0 and "3" are not the value the installer wrote.
func checkIntegerField(handler map[string]any, key string, want int) string {
	val, has := handler[key]
	if want == 0 {
		if has {
			return fmt.Sprintf("%s is %s, want it absent", key, jsonText(val))
		}
		return ""
	}
	if !has {
		return fmt.Sprintf("%s is absent, want %d", key, want)
	}
	num, ok := val.(json.Number)
	if !ok || !integerSyntax.MatchString(num.String()) {
		return fmt.Sprintf("%s is %s, want the integer %d", key, jsonText(val), want)
	}
	got, err := strconv.ParseInt(num.String(), 10, 64)
	if err != nil || got != int64(want) {
		return fmt.Sprintf("%s is %s, want %d", key, jsonText(val), want)
	}
	return ""
}

func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// classifyCommand maps the shared parser's verdict (codexhook.ClassifyCommand,
// the one parser the installer also uses) onto a row state: the canonical
// command is hookOK, a vp executable with exactly spec.Args in another spelling
// is hookLegacy, anything else is hookWrong.
func classifyCommand(cmd string, spec codexhook.HookSpec, goos string) (hookState, string) {
	switch codexhook.ClassifyCommand(cmd, spec, goos) {
	case codexhook.CommandCanonical:
		return hookOK, ""
	case codexhook.CommandLegacy:
		return hookLegacy, ""
	}
	return hookWrong, "does not invoke vp"
}
