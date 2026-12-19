// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package codexhook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// The matchers and timeout Vibe-Palace writes for its two Codex hooks. They are
// exported, together with OwnedHookSpecs, so internal/check validates a
// hooks.json against the SAME values the installer writes instead of keeping a
// second copy of them.
const (
	// SessionStartMatcher covers every SessionStart source Codex defines: its
	// embedded schema declares `source` as exactly these five values.
	SessionStartMatcher = "^(startup|resume|clear|compact|fork)$"
	// SessionEndMatcher is the only SessionEnd reason Codex has: its schema
	// declares `reason` as `const: "other"`.
	SessionEndMatcher = "other"
	// SessionEndTimeout is the SessionEnd hook's timeout in seconds.
	SessionEndTimeout = 3
)

// vpHookCommand is the executable name Codex runs for both Vibe-Palace hooks.
//
// It is written BARE rather than as a resolved absolute path, because Codex
// keys hook trust to the hook's command: a path that moves — a different
// PREFIX, a PATH reorder, another machine — rewrites that string and silently
// untrusts the hook, with no diagnostic from either side. A bare name is
// host- and install-independent, and matches what the Codex MCP server entry
// already uses. It is UNQUOTED because a bare name needs no quoting and the
// unquoted form is the one measured to execute under Codex.
//
// internal/mcphost.CodexHost pins, before writing anything, that this name
// resolves to the executable performing the install; nothing here re-checks it.
const vpHookCommand = "vp"

// sessionStartSuffix and sessionEndSuffix identify a Vibe-Palace hook row.
//
// Identity is the command's SUFFIX, deliberately: it holds for the legacy
// quoted-absolute command, for the bare one, and for any path a past vp wrote,
// so an install replaces whichever form it finds instead of appending a second
// row beside it. The identity TEST is OwnsHandler (shared by the installer, both
// removers and internal/check): the suffix alone is not enough, because a
// foreign command can end in the same words.
const (
	sessionStartSuffix = " codex hook session-start"
	sessionEndSuffix   = " codex hook session-end"
)

// CommandKind says how a hook command relates to Vibe-Palace's own command.
type CommandKind int

const (
	// CommandCanonical is exactly HookSpec.Command (after the ASCII trim).
	CommandCanonical CommandKind = iota
	// CommandLegacy runs vp with exactly HookSpec.Args but is spelled otherwise:
	// an absolute path, a double-quoted path, or a vp.exe basename.
	CommandLegacy
	// CommandForeign does not run vp as spec requires.
	CommandForeign
)

// isShellDelimiter is the command-line delimiter set: ASCII space, tab, CR, LF.
// It is deliberately NOT unicode.IsSpace: to a shell U+00A0 is part of a token,
// so a command ending in one is not the command it looks like.
func isShellDelimiter(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }

// ClassifyCommand is THE parser for a hook command, shared by the installer,
// both removers and internal/check. It trims the ASCII delimiters, then reports
// CommandCanonical for spec.Command itself, CommandLegacy for a vp executable
// (basename vp or vp.exe, bare or a double-quoted path) followed by exactly
// spec.Args, and CommandForeign for anything else, including an empty string,
// an unterminated quote and any other executable. The basename comparison
// ignores case when goos is "windows" and is exact elsewhere.
func ClassifyCommand(cmd string, spec HookSpec, goos string) CommandKind {
	cmd = strings.Trim(cmd, " \t\r\n")
	if cmd == spec.Command {
		return CommandCanonical
	}
	if cmd == "" {
		return CommandForeign
	}
	var exe, rest string
	if cmd[0] == '"' {
		end := strings.IndexByte(cmd[1:], '"')
		if end < 0 {
			return CommandForeign
		}
		exe, rest = cmd[1:1+end], cmd[2+end:]
		if rest != "" && !isShellDelimiter(rune(rest[0])) {
			return CommandForeign
		}
	} else if i := strings.IndexFunc(cmd, isShellDelimiter); i >= 0 {
		exe, rest = cmd[:i], cmd[i:]
	} else {
		exe = cmd
	}
	base := exe
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	isVP := base == "vp" || base == "vp.exe"
	if goos == "windows" {
		isVP = strings.EqualFold(base, "vp") || strings.EqualFold(base, "vp.exe")
	}
	if !isVP {
		return CommandForeign
	}
	if strings.Join(strings.FieldsFunc(rest, isShellDelimiter), " ") != strings.Join(spec.Args, " ") {
		return CommandForeign
	}
	return CommandLegacy
}

// EffectiveCommand is the command Codex runs for handler on goos: commandWindows
// when goos is "windows" and the key is present, otherwise command. ok is false
// when that value is not a string.
func EffectiveCommand(handler map[string]any, goos string) (cmd string, ok bool) {
	val := handler["command"]
	if goos == "windows" {
		if cw, has := handler["commandWindows"]; has {
			val = cw
		}
	}
	cmd, ok = val.(string)
	return cmd, ok
}

// OwnsHandler is THE ownership rule for a hook handler: it is Vibe-Palace's when
// the command Codex runs on goos parses, through ClassifyCommand, as vp with
// exactly spec.Args (canonical or legacy form). The installer, both removers
// and internal/check all call it. A command that merely ENDS in the identity
// suffix (echo codex hook session-end) is foreign: vp never replaces or removes
// a row that does not run vp.
func OwnsHandler(handler map[string]any, spec HookSpec, goos string) bool {
	cmd, ok := EffectiveCommand(handler, goos)
	return ok && ClassifyCommand(cmd, spec, goos) != CommandForeign
}

// HookSpec is Vibe-Palace's own hook row for one Codex event, exactly as
// InstallHooks writes it. OwnedHookSpecs is its only source: the installer
// builds each owned row from it, and internal/check validates a hooks.json
// against it, so the two cannot drift.
type HookSpec struct {
	// Event is the Codex event name: "SessionStart" or "SessionEnd".
	Event string
	// Matcher is the matcher InstallHooks writes.
	Matcher string
	// MatcherMayBeOmitted reports that a row with NO matcher is equivalent to
	// Matcher. It is true for SessionEnd only: Codex's SessionEnd reason is the
	// single constant "other", so an omitted matcher runs on every SessionEnd
	// exactly as "other" does. The installer always writes the matcher; only a
	// checker accepts its absence.
	MatcherMayBeOmitted bool
	// Command is the exact command string InstallHooks writes.
	Command string
	// Suffix names the row; ownership additionally requires the command to run vp (OwnsHandler).
	Suffix string
	// Args are the arguments a vp command must carry after the executable.
	Args []string
	// Timeout is the row's timeout in seconds; 0 means the row carries none.
	Timeout int
	// AdditionalContextLimit is the row's additionalContextLimit; 0 means none.
	AdditionalContextLimit int
}

// OwnedHookSpecs returns the specs for both events, SessionStart first.
func OwnedHookSpecs() []HookSpec {
	return []HookSpec{
		{
			Event: "SessionStart", Matcher: SessionStartMatcher,
			Command: vpHookCommand + sessionStartSuffix, Suffix: sessionStartSuffix,
			Args:                   []string{"codex", "hook", "session-start"},
			AdditionalContextLimit: AdditionalContextLimit,
		},
		{
			Event: "SessionEnd", Matcher: SessionEndMatcher, MatcherMayBeOmitted: true,
			Command: vpHookCommand + sessionEndSuffix, Suffix: sessionEndSuffix,
			Args:    []string{"codex", "hook", "session-end"},
			Timeout: SessionEndTimeout,
		},
	}
}

// ownedRow builds the row InstallHooks writes for spec.
func ownedRow(spec HookSpec) map[string]any {
	handler := map[string]any{"type": "command", "command": spec.Command}
	if spec.Timeout != 0 {
		handler["timeout"] = spec.Timeout
	}
	if spec.AdditionalContextLimit != 0 {
		handler["additionalContextLimit"] = spec.AdditionalContextLimit
	}
	return map[string]any{"matcher": spec.Matcher, "hooks": []any{handler}}
}

// InstallHooks writes both Vibe-Palace Codex hooks in ONE update, retaining
// every other hook event, entry, and unknown JSON field.
//
// Both events are applied to a single in-memory document and committed with a
// single writeHooks call, which renames a temp file into place. Installing them
// as two sequential writes — which this package used to do — makes two
// observable mistakes. A failure of the second leaves the first's rewritten
// command on disk, so that hook's trust is invalidated and no caller is in a
// position to say so. And the second write backs up the FIRST write's output,
// so a first install leaves a .vp.bak holding a half-configured document that
// never existed, while the real prior file is gone. One write has neither
// failure mode, and TestInstallHooksFirstWriteDoesNotBackupAPartialDocument
// fails if the single write is ever split again.
//
// changed reports whether the file was actually rewritten, so a caller can warn
// about hook trust only when the string Codex keys on really moved.
func InstallHooks(path string) (changed bool, err error) {
	doc, err := readHooks(path)
	if err != nil {
		return false, err
	}
	hooks := object(doc["hooks"])
	hooks["SessionStart"] = sessionStartRows(hooks["SessionStart"])
	hooks["SessionEnd"] = sessionEndRows(hooks["SessionEnd"])
	doc["hooks"] = hooks
	return writeHooks(path, doc)
}

// sessionStartRows returns the SessionStart rows with Vibe-Palace's handler
// replaced. Pure: it mutates nothing on disk and cannot fail.
func sessionStartRows(existing any) []any {
	spec := OwnedHookSpecs()[0]
	return replaceOwnedRows(existing, spec, ownedRow(spec))
}

// sessionEndRows returns the SessionEnd rows with Vibe-Palace's handler
// replaced. Pure: it mutates nothing on disk and cannot fail.
func sessionEndRows(existing any) []any {
	spec := OwnedHookSpecs()[1]
	return replaceOwnedRows(existing, spec, ownedRow(spec))
}

// replaceOwnedRows drops every command row OwnsHandler claims for spec, keeps
// every foreign row and unknown field, and appends owned as Vibe-Palace's row.
//
// Row identity is "runs vp as spec requires", never a path or a bare suffix.
// That is what lets the absolute-to-bare rewrite — and its rollback — replace
// the previous row instead of duplicating it, with no migration code anywhere,
// while a foreign command that merely ends in the same words is left alone.
func replaceOwnedRows(existing any, spec HookSpec, owned map[string]any) []any {
	existingRows := rows(existing)
	filtered := make([]any, 0, len(existingRows)+1)
	for _, raw := range existingRows {
		entry := object(raw)
		commands := rows(entry["hooks"])
		kept := make([]any, 0, len(commands))
		for _, rawCommand := range commands {
			cmd := object(rawCommand)
			if OwnsHandler(cmd, spec, runtime.GOOS) {
				continue
			}
			kept = append(kept, rawCommand)
		}
		if len(commands) == 0 || len(kept) > 0 {
			if len(commands) > 0 {
				entry["hooks"] = kept
			}
			filtered = append(filtered, entry)
		}
	}
	return append(filtered, owned)
}

// RemoveSessionStartHook removes only entries whose command names the
// Vibe-Palace SessionStart handler; other hooks and unknown fields survive.
func RemoveSessionStartHook(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat Codex hooks %s: %w", path, err)
	}
	doc, err := readHooks(path)
	if err != nil {
		return err
	}
	hooks := object(doc["hooks"])
	sessionRows := rows(hooks["SessionStart"])
	filtered := make([]any, 0, len(sessionRows))
	for _, raw := range sessionRows {
		entry := object(raw)
		commands := rows(entry["hooks"])
		kept := make([]any, 0, len(commands))
		for _, rawCommand := range commands {
			cmd := object(rawCommand)
			if OwnsHandler(cmd, OwnedHookSpecs()[0], runtime.GOOS) {
				continue
			}
			kept = append(kept, rawCommand)
		}
		if len(commands) == 0 || len(kept) > 0 {
			if len(commands) > 0 {
				entry["hooks"] = kept
			}
			filtered = append(filtered, entry)
		}
	}
	if len(filtered) == 0 {
		delete(hooks, "SessionStart")
	} else {
		hooks["SessionStart"] = filtered
	}
	if len(hooks) == 0 {
		delete(doc, "hooks")
	} else {
		doc["hooks"] = hooks
	}
	_, err = writeHooks(path, doc)
	return err
}

// RemoveSessionEndHook removes only Vibe-Palace's SessionEnd handler.
func RemoveSessionEndHook(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	doc, err := readHooks(path)
	if err != nil {
		return err
	}
	hooks := object(doc["hooks"])
	filtered := make([]any, 0)
	for _, raw := range rows(hooks["SessionEnd"]) {
		entry := object(raw)
		commands := rows(entry["hooks"])
		kept := make([]any, 0, len(commands))
		for _, rawCommand := range commands {
			cmd := object(rawCommand)
			if OwnsHandler(cmd, OwnedHookSpecs()[1], runtime.GOOS) {
				continue
			}
			kept = append(kept, rawCommand)
		}
		if len(commands) == 0 || len(kept) > 0 {
			if len(commands) > 0 {
				entry["hooks"] = kept
			}
			filtered = append(filtered, entry)
		}
	}
	if len(filtered) == 0 {
		delete(hooks, "SessionEnd")
	} else {
		hooks["SessionEnd"] = filtered
	}
	if len(hooks) == 0 {
		delete(doc, "hooks")
	} else {
		doc["hooks"] = hooks
	}
	_, err = writeHooks(path, doc)
	return err
}

func readHooks(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read Codex hooks %s: %w", path, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse Codex hooks %s: %w", path, err)
	}
	if doc == nil {
		return nil, fmt.Errorf("Codex hooks %s must contain a JSON object", path)
	}
	return doc, nil
}

// writeHooks commits doc atomically and reports whether the file changed.
//
// A byte-identical document is a no-op: no backup, no write, changed=false.
// That is what keeps a repeat install from churning the file, and what lets
// the caller stay silent instead of crying wolf about hook trust.
func writeHooks(path string, doc map[string]any) (bool, error) {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return false, err
	}
	raw = append(raw, '\n')
	old, err := os.ReadFile(path)
	if err == nil && bytes.Equal(old, raw) {
		return false, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read Codex hooks before write %s: %w", path, err)
	}
	if err == nil {
		if err := os.WriteFile(path+".vp.bak", old, 0o600); err != nil {
			return false, fmt.Errorf("backup Codex hooks %s: %w", path, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("create Codex hooks directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".vp-hooks-*")
	if err != nil {
		return false, err
	}
	name := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return false, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return false, err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		return false, err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return false, err
	}
	return true, nil
}

func object(value any) map[string]any {
	if result, ok := value.(map[string]any); ok && result != nil {
		return result
	}
	return map[string]any{}
}

func rows(value any) []any {
	if result, ok := value.([]any); ok {
		return result
	}
	return nil
}
