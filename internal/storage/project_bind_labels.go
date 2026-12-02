// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/suykerbuyk/vibe-palace/internal/project"
)

// This file is the forward and reverse migration of ADR-018 Decisions 12 and 13:
// `vp config convert-bindings` rewrites path-valued [project_vaults] entries (and,
// for the checkouts it is handed, the gitignored local.toml selector) to registry
// LABELS, and `vp config revert-labels` undoes it.
//
// 🔴 BOTH ARE TRANSACTIONS OVER SEVERAL FILES (the host config and one local.toml per
// checkout), so neither may leave the shared host config converted after a later
// file or the verification fails:
//
//	Phase A, no writes: read the host bytes H0 once, compute H1, read every
//	  checkout's local.toml L0_i, compute L1_i, and compute the root every binding and
//	  checkout resolves to today. Every refusal is raised here. --dry-run stops here.
//	Phase B, in order: (1) the host config by compare-then-replace; (2) each
//	  checkout's local.toml, re-reading it first and aborting if it is not L0_i;
//	  (3) verification through the resolver: every converted slug and every checkout
//	  must resolve to the root computed in Phase A (the SAME root as before).
//	Rollback, on a failure at any step of Phase B, LAST WRITTEN FIRST: each checkout
//	  already written is put back to L0_i only if it still holds this command's L1_i
//	  (a file another writer changed is left alone and named); then the host config is
//	  put back to H0 only if it still holds H1.
//
// .BAK SEMANTICS. Every file written here goes through WriteHostLocalWithBackup, which
// writes <file>.bak with the file's PRE-TRANSACTION bytes BEFORE it replaces the file.
// So after a rollback each touched .bak equals the pre-transaction contents of its
// file, which equals the restored file: the original state stays recoverable. What
// is lost is the PREVIOUS generation of that .bak, which every successful or failed
// `vp config bind` and `vp config upgrade` already overwrites too (restoreHostLocalCAS
// leaves .bak alone on purpose). A .bak is vp's own rotating backup artifact, not
// bytes that belong to anyone else.

// Label-migration test seams. Each runs at the named point of Phase B and may return
// an error to fail the transaction there, or change a file to play another writer.
var (
	labelsBeforeHostWrite     = func() {}
	labelsAfterHostWrite      = func() error { return nil }
	labelsBeforeCheckoutWrite = func(i int) error { return nil }
	labelsBeforeVerify        = func() error { return nil }
)

// Binding / checkout states in a LabelMigrationReport.
const (
	LabelWouldChange = "would convert"
	LabelChanged     = "converted"
	LabelAlready     = "already label"
	LabelAlreadyPath = "already path"
	LabelRefused     = "refused"
)

// LabelBindingLine is one [project_vaults] entry in a migration's inventory.
type LabelBindingLine struct {
	Slug  string `json:"slug"`
	From  string `json:"from"`
	To    string `json:"to,omitempty"`
	State string `json:"state"`
	Why   string `json:"why,omitempty"`
}

// LabelCheckoutLine is one --checkout's local.toml in a migration's inventory.
type LabelCheckoutLine struct {
	Checkout string `json:"checkout"`
	File     string `json:"file,omitempty"`
	State    string `json:"state"`
	Why      string `json:"why,omitempty"`
}

// LabelMigrationReport is everything a convert or a revert did or would do. It lists
// EVERY binding and every named checkout, so the inventory is complete even when a
// refusal stops the run.
type LabelMigrationReport struct {
	Op         string              `json:"op"`
	ConfigPath string              `json:"config_path"`
	DryRun     bool                `json:"dry_run"`
	Changed    bool                `json:"changed"`
	BackupPath string              `json:"backup_path,omitempty"`
	Bindings   []LabelBindingLine  `json:"bindings"`
	Checkouts  []LabelCheckoutLine `json:"checkouts,omitempty"`
	Warnings   []string            `json:"warnings,omitempty"`
}

// ConvertBindingsRequest asks for the forward migration. The floor attestation and
// the local preflight are the caller's (cmd/vp); this function never runs from a hook.
type ConvertBindingsRequest struct {
	// Checkouts are checkout roots whose local.toml is rewritten to the dual-key form.
	Checkouts []string
	DryRun    bool
}

// RevertLabelsRequest asks for the reverse migration.
type RevertLabelsRequest struct {
	// Checkouts are checkout roots whose local.toml loses its `vault` label key.
	Checkouts []string
	// CheckoutsComplete attests that Checkouts (possibly empty) is EVERY checkout on
	// this host whose local.toml carries a label. vp cannot enumerate checkouts, so
	// without it the revert refuses.
	CheckoutsComplete bool
	DryRun            bool
}

// labelFile is one local.toml in a transaction.
type labelFile struct {
	checkout string
	path     string
	l0, l1   []byte
}

// labelTxn is a prepared migration: every byte it will write, and the roots it must
// leave every binding and checkout resolving to.
type labelTxn struct {
	cfgPath string
	h0, h1  []byte
	files   []labelFile
	// slugRoot is the root each rewritten slug must resolve to afterwards.
	slugRoot map[string]string
	// slugWant is the value each rewritten slug must hold afterwards.
	slugWant map[string]string
	// checkoutRoot is the root each named checkout must resolve to afterwards.
	checkoutRoot map[string]string
}

func (t labelTxn) hostChanged() bool { return !bytes.Equal(t.h0, t.h1) }

func (t labelTxn) anyChange() bool {
	if t.hostChanged() {
		return true
	}
	for _, f := range t.files {
		if !bytes.Equal(f.l0, f.l1) {
			return true
		}
	}
	return false
}

// ConvertBindings rewrites every path-valued [project_vaults] entry to the label of
// the registry entry that names the same vault, and each --checkout's local.toml to
// the dual-key form (ADR-018 Decisions 5 and 12). It is all or nothing: ANY refusal
// refuses the whole run with nothing written, and the report still lists every entry.
// It is idempotent: with everything already a label it writes nothing and makes no .bak.
func ConvertBindings(req ConvertBindingsRequest) (LabelMigrationReport, error) {
	rep := LabelMigrationReport{Op: "convert", DryRun: req.DryRun}
	st, err := readHostState()
	if err != nil {
		return rep, fmt.Errorf("refusing to convert: the host config cannot be used: %w", err)
	}
	rep.ConfigPath = st.CfgPath
	if st.CfgPath == "" || st.Bytes == nil {
		return rep, errors.New("refusing to convert: there is no global config; run `vp init` first")
	}
	if len(st.Registry) == 0 {
		return rep, fmt.Errorf("refusing to convert: %s has no [%s] registry, so there is no label to convert to. Register your vaults first: `vp vault register <path>`", st.CfgPath, vaultsKey)
	}
	if err := checkRegistryInvariant(st); err != nil {
		return rep, fmt.Errorf("refusing to convert: %w", err)
	}

	t := labelTxn{cfgPath: st.CfgPath, h0: st.Bytes, slugRoot: map[string]string{}, slugWant: map[string]string{}, checkoutRoot: map[string]string{}}
	refused := 0
	next := string(st.Bytes)
	for _, slug := range sortedStringMapKeys(st.Bindings) {
		v := st.Bindings[slug]
		line := LabelBindingLine{Slug: slug, From: v}
		if isBindingLabel(v) {
			if _, rerr := boundVaultRootSt(st, slug, v); rerr != nil {
				line.State, line.Why = LabelRefused, rerr.Error()
				refused++
			} else {
				line.State, line.To = LabelAlready, v
			}
			rep.Bindings = append(rep.Bindings, line)
			continue
		}
		label, root, why := labelForPathBinding(st, slug, v)
		if why != "" {
			line.State, line.Why = LabelRefused, why
			refused++
			rep.Bindings = append(rep.Bindings, line)
			continue
		}
		spliced, serr := setSectionKey(next, projectVaultsKey, slug, rebindQuote(label))
		if serr != nil {
			line.State, line.Why = LabelRefused, serr.Error()
			refused++
			rep.Bindings = append(rep.Bindings, line)
			continue
		}
		next = spliced
		line.State, line.To = LabelWouldChange, label
		t.slugRoot[slug], t.slugWant[slug] = root, label
		rep.Bindings = append(rep.Bindings, line)
	}
	t.h1 = []byte(next)

	for _, c := range cleanCheckouts(req.Checkouts) {
		line, f, root, ok := prepareConvertCheckout(st, c)
		if !ok {
			refused++
		} else if f != nil {
			t.files = append(t.files, *f)
			t.checkoutRoot[c] = root
		} else if root != "" {
			t.checkoutRoot[c] = root
		}
		rep.Checkouts = append(rep.Checkouts, line)
	}
	if refused > 0 {
		return rep, fmt.Errorf("refusing to convert: %d item(s) refused, nothing was written (see the inventory)", refused)
	}
	if t.hostChanged() {
		want := hostWant{ProjectVaults: t.slugWant, Registry: st.Registry, VaultPath: st.VaultPathRaw}
		if err := hostConfigPostcondition(string(t.h0), string(t.h1), want); err != nil {
			return rep, fmt.Errorf("refusing to convert: %w", err)
		}
	}
	return finishLabelTxn(&rep, t, req.DryRun, true)
}

// RevertLabels rewrites every label-valued [project_vaults] entry to the registry
// entry's CURRENT path, and removes the `vault` key from each --checkout's local.toml
// (its vault_path stays), in one transaction (ADR-018 Decision 13).
//
// The promise is same-root resolution: after the revert every binding and every named
// checkout resolves to the root it resolved to before, and a restored value is the
// registry's current spelling of the path, NOT the text the binding had before it was
// converted (a path and an entry can name one root in different spellings). It never
// removes a registry entry; that is `vp vault unregister`, which sees only
// [project_vaults] values, not checkout local.toml files.
func RevertLabels(req RevertLabelsRequest) (LabelMigrationReport, error) {
	rep := LabelMigrationReport{Op: "revert", DryRun: req.DryRun}
	if !req.CheckoutsComplete {
		return rep, errors.New("refusing to revert: vp cannot enumerate checkouts, so a checkout whose local.toml still names a label would be " +
			"left behind and stop resolving once the registry entry goes. Pass every checkout of this host with --checkout and attest the list " +
			"is complete with --checkouts-complete (an unlisted selector is NOT reverted)")
	}
	st, err := readHostState()
	if err != nil {
		return rep, fmt.Errorf("refusing to revert: the host config cannot be used: %w", err)
	}
	rep.ConfigPath = st.CfgPath
	if st.CfgPath == "" || st.Bytes == nil {
		return rep, errors.New("refusing to revert: there is no global config")
	}
	if len(st.Registry) > 0 {
		if err := checkRegistryInvariant(st); err != nil {
			return rep, fmt.Errorf("refusing to revert: %w", err)
		}
	}

	t := labelTxn{cfgPath: st.CfgPath, h0: st.Bytes, slugRoot: map[string]string{}, slugWant: map[string]string{}, checkoutRoot: map[string]string{}}
	refused := 0
	next := string(st.Bytes)
	for _, slug := range sortedStringMapKeys(st.Bindings) {
		v := st.Bindings[slug]
		line := LabelBindingLine{Slug: slug, From: v}
		if !isBindingLabel(v) {
			line.State, line.To = LabelAlreadyPath, v
			rep.Bindings = append(rep.Bindings, line)
			continue
		}
		entry, ok := entryByLabel(st, v)
		switch {
		case !ok:
			line.State, line.Why = LabelRefused, fmt.Sprintf("the label %q is not in the registry, so its path cannot be restored; write the path by hand", v)
		case entry.Mirror:
			line.State, line.Why = LabelRefused, fmt.Sprintf("the label %q is a registered mirror; a mirror is never a binding target", v)
		default:
			// allowDefault=false, as convert: a binding naming the default vault resolves to
			// nothing (ErrVaultBindingRejected), so reverting it to a path would silently change
			// what the host does with it. Refuse and write nothing.
			root, rerr := boundVaultRootOpt(st, slug, v, false)
			if rerr != nil {
				line.State, line.Why = LabelRefused, rerr.Error()
				break
			}
			spliced, serr := setSectionKey(next, projectVaultsKey, slug, rebindQuote(entry.Path))
			if serr != nil {
				line.State, line.Why = LabelRefused, serr.Error()
				break
			}
			next = spliced
			line.State, line.To = LabelWouldChange, entry.Path
			t.slugRoot[slug], t.slugWant[slug] = root, entry.Path
		}
		if line.State == LabelRefused {
			refused++
		}
		rep.Bindings = append(rep.Bindings, line)
	}
	t.h1 = []byte(next)

	for _, c := range cleanCheckouts(req.Checkouts) {
		line, f, root, ok := prepareRevertCheckout(c)
		if !ok {
			refused++
		} else if f != nil {
			t.files = append(t.files, *f)
		}
		if ok && root != "" {
			t.checkoutRoot[c] = root
		}
		rep.Checkouts = append(rep.Checkouts, line)
	}
	if refused > 0 {
		return rep, fmt.Errorf("refusing to revert: %d item(s) refused, nothing was written (see the inventory)", refused)
	}
	if t.hostChanged() {
		want := hostWant{ProjectVaults: t.slugWant, Registry: st.Registry, VaultPath: st.VaultPathRaw}
		if err := hostConfigPostcondition(string(t.h0), string(t.h1), want); err != nil {
			return rep, fmt.Errorf("refusing to revert: %w", err)
		}
	}
	return finishLabelTxn(&rep, t, req.DryRun, false)
}

// cleanCheckouts sorts and de-duplicates the checkout list.
func cleanCheckouts(in []string) []string {
	out := slices.Clone(in)
	sort.Strings(out)
	return slices.Compact(out)
}

// labelForPathBinding finds the registry label for a path-valued binding: the ONE
// non-mirror entry that names the same root, which must cache an id the vault still
// holds, must not be the default vault, and must pass the resolver's stale-binding
// check. why is the refusal, "" on success.
func labelForPathBinding(st hostState, slug, value string) (label, root, why string) {
	root, err := boundVaultRoot(st.CfgPath, slug, value)
	if err != nil {
		return "", "", err.Error()
	}
	var primaries, mirrors []RegistryConfigEntry
	for _, e := range st.Registry {
		er, eerr := bindingTargetPath(e.Path)
		if eerr != nil || !sameVaultRoot(er, root) {
			continue
		}
		if e.Mirror {
			mirrors = append(mirrors, e)
		} else {
			primaries = append(primaries, e)
		}
	}
	switch {
	case len(primaries) == 0 && len(mirrors) > 0:
		return "", "", fmt.Sprintf("%s is registered as the mirror %q, and a mirror is never a binding target; bind the project to its primary first", root, mirrors[0].Label)
	case len(primaries) == 0:
		return "", "", fmt.Sprintf("%s is not a registered vault; register it first (`vp vault register %s`)", root, value)
	case len(primaries) > 1:
		return "", "", fmt.Sprintf("%s is named by %d registry entries (%s, %s...); the registry is ambiguous", root, len(primaries), primaries[0].Label, primaries[1].Label)
	}
	e := primaries[0]
	if e.Default {
		return "", "", fmt.Sprintf("%s is the host's default vault (%q); a binding names a DIFFERENT vault, so remove the [%s] entry", root, e.Label, projectVaultsKey)
	}
	if e.ID == "" {
		return "", "", fmt.Sprintf("the entry %q caches no vault id, so nothing proves what a label would name", e.Label)
	}
	if verr := verifyAgainstRegistry(st, root); verr != nil {
		return "", "", verr.Error()
	}
	if serr := staleProjectBinding(st.CfgPath, slug, root); serr != nil {
		return "", "", serr.Error()
	}
	return e.Label, root, ""
}

// localOverrideFile reads checkout's local.toml: the identity marker's own directory
// (the only place the resolver reads it), and its bytes.
func localOverrideFile(checkout string) (path string, data []byte, why string) {
	if !filepath.IsAbs(checkout) {
		return "", nil, "the checkout is not an absolute path"
	}
	m, err := project.LocateMarker(checkout)
	switch {
	case err != nil:
		return "", nil, "its marker cannot be read: " + err.Error()
	case m.Path == "":
		return "", nil, "it has no .vibe-palace.toml"
	}
	path = filepath.Join(filepath.Dir(m.Path), project.LocalOverrideName)
	data, err = os.ReadFile(path)
	if err != nil {
		return path, nil, "its " + project.LocalOverrideName + " cannot be read: " + err.Error()
	}
	return path, data, ""
}

// localOverrideKeys decodes a local.toml's top-level vault_path and vault.
func localOverrideKeys(data []byte) (vaultPath, vault string, err error) {
	var top struct {
		VaultPath string `toml:"vault_path"`
		Vault     string `toml:"vault"`
	}
	if _, err := toml.Decode(string(data), &top); err != nil {
		return "", "", err
	}
	return top.VaultPath, top.Vault, nil
}

// removeTopLevelKey deletes a TOP-LEVEL key's active line; a missing key is already
// what the caller wants.
func removeTopLevelKey(text, key string) string {
	lines := strings.Split(text, "\n")
	top := len(lines)
	if rs := FindSectionRanges(text); len(rs) > 1 {
		top = rs[1].StartLine
	}
	for i := 0; i < top && i < len(lines); i++ {
		if k, ok := parseKeyAssignment(trimLeftSpace(lines[i]), false); ok && k == key {
			return strings.Join(slices.Delete(lines, i, i+1), "\n")
		}
	}
	return text
}

// localOverridePostcondition proves a rewritten local.toml still parses and differs
// from the original in exactly the one key it set or removed.
func localOverridePostcondition(l0, l1 []byte, key string, wantValue string, removed bool) error {
	var a, b map[string]any
	if _, err := toml.Decode(string(l0), &a); err != nil {
		return fmt.Errorf("parse the current file: %w", err)
	}
	if _, err := toml.Decode(string(l1), &b); err != nil {
		return fmt.Errorf("the edit would not parse: %w", err)
	}
	got, present := b[key]
	switch {
	case removed && present:
		return fmt.Errorf("the edit would leave %s", key)
	case !removed && got != wantValue:
		return fmt.Errorf("the edit would set %s to %v, not %q", key, got, wantValue)
	}
	delete(a, key)
	delete(b, key)
	if len(a) != len(b) {
		return errors.New("the edit would change more than one key")
	}
	for k, v := range a {
		if fmt.Sprint(v) != fmt.Sprint(b[k]) {
			return errors.New("the edit would change more than one key")
		}
	}
	return nil
}

// prepareConvertCheckout prepares one checkout's local.toml for the dual-key form.
//
// A checkout whose vault_path is the host DEFAULT vault converts too, to
// vault = "<default label>": tier 1 is a selector, not a binding, and may name any
// registered primary including the default (plan §3.3; boundVaultRootOpt allowDefault
// true). Only [project_vaults] values refuse the default.
// ok is false when it is refused; f is nil when nothing needs writing; root is the
// root the checkout resolves to today (and must afterwards).
func prepareConvertCheckout(st hostState, checkout string) (line LabelCheckoutLine, f *labelFile, root string, ok bool) {
	line = LabelCheckoutLine{Checkout: checkout}
	refuse := func(format string, a ...any) (LabelCheckoutLine, *labelFile, string, bool) {
		line.State, line.Why = LabelRefused, fmt.Sprintf(format, a...)
		return line, nil, "", false
	}
	path, data, why := localOverrideFile(checkout)
	line.File = path
	if why != "" {
		return refuse("%s", why)
	}
	vaultPath, label, err := localOverrideKeys(data)
	if err != nil {
		return refuse("its %s does not parse: %v", project.LocalOverrideName, err)
	}
	res, rerr := ResolveVaultBinding(checkout)
	if rerr != nil {
		return refuse("it does not resolve today (%v); fix that first", rerr)
	}
	if label != "" {
		if _, lerr := boundVaultRootOpt(st, path, label, true); lerr != nil {
			return refuse("%v", lerr)
		}
		line.State = LabelAlready
		return line, nil, res.Path, true
	}
	if vaultPath == "" {
		return refuse("its %s sets no vault_path, so there is no selector to convert", project.LocalOverrideName)
	}
	abs, aerr := expandAbsVaultPath(vaultPath)
	if aerr != nil {
		return refuse("%v", aerr)
	}
	var primaries []RegistryConfigEntry
	for _, e := range st.Registry {
		if er, eerr := bindingTargetPath(e.Path); eerr == nil && sameVaultRoot(er, abs) {
			if e.Mirror {
				return refuse("%s is registered as the mirror %q; a mirror is never a selector target", abs, e.Label)
			}
			primaries = append(primaries, e)
		}
	}
	switch {
	case len(primaries) == 0:
		return refuse("%s is not a registered vault; register it first", abs)
	case len(primaries) > 1:
		return refuse("%s is named by %d registry entries; the registry is ambiguous", abs, len(primaries))
	case primaries[0].ID == "":
		return refuse("the entry %q caches no vault id, so nothing proves what a label would name", primaries[0].Label)
	}
	e := primaries[0]
	if verr := verifyAgainstRegistry(st, abs); verr != nil {
		return refuse("%v", verr)
	}
	next, serr := setTopLevelKey(string(data), "vault", rebindQuote(e.Label))
	if serr != nil {
		return refuse("%v", serr)
	}
	if perr := localOverridePostcondition(data, []byte(next), "vault", e.Label, false); perr != nil {
		return refuse("%v", perr)
	}
	line.State = LabelWouldChange
	return line, &labelFile{checkout: checkout, path: path, l0: data, l1: []byte(next)}, res.Path, true
}

// prepareRevertCheckout prepares one checkout's local.toml for the removal of its
// `vault` label key. vault_path must remain, or the file would name no vault.
func prepareRevertCheckout(checkout string) (line LabelCheckoutLine, f *labelFile, root string, ok bool) {
	line = LabelCheckoutLine{Checkout: checkout}
	refuse := func(format string, a ...any) (LabelCheckoutLine, *labelFile, string, bool) {
		line.State, line.Why = LabelRefused, fmt.Sprintf(format, a...)
		return line, nil, "", false
	}
	path, data, why := localOverrideFile(checkout)
	line.File = path
	if why != "" {
		return refuse("%s", why)
	}
	vaultPath, label, err := localOverrideKeys(data)
	if err != nil {
		return refuse("its %s does not parse: %v", project.LocalOverrideName, err)
	}
	if label == "" {
		line.State = LabelAlreadyPath
		return line, nil, "", true
	}
	if vaultPath == "" {
		return refuse("its %s carries the label %q and no vault_path, so removing the label would leave it naming no vault; write vault_path by hand first", project.LocalOverrideName, label)
	}
	res, rerr := ResolveVaultBinding(checkout)
	if rerr != nil {
		return refuse("it does not resolve today (%v); fix that first", rerr)
	}
	next := removeTopLevelKey(string(data), "vault")
	if perr := localOverridePostcondition(data, []byte(next), "vault", "", true); perr != nil {
		return refuse("%v", perr)
	}
	line.State = LabelWouldChange
	return line, &labelFile{checkout: checkout, path: path, l0: data, l1: []byte(next)}, res.Path, true
}

// finishLabelTxn is Phase B for a prepared, validated transaction. A dry run, and a
// transaction that changes nothing, write nothing.
func finishLabelTxn(rep *LabelMigrationReport, t labelTxn, dryRun, forward bool) (LabelMigrationReport, error) {
	if dryRun || !t.anyChange() {
		rep.Changed = t.anyChange()
		return *rep, nil
	}

	wroteHost := false
	var wroteFiles []labelFile
	rollback := func(cause error) error {
		var notes []string
		for i := len(wroteFiles) - 1; i >= 0; i-- {
			f := wroteFiles[i]
			if rerr := restoreHostLocalCAS(f.path, f.l1, f.l0); rerr != nil {
				notes = append(notes, fmt.Sprintf("%s: NOT restored (%v); its pre-image is %s.bak", f.path, rerr, f.path))
			} else {
				notes = append(notes, f.path+": restored")
			}
		}
		if wroteHost {
			if rerr := restoreHostLocalCAS(t.cfgPath, t.h1, t.h0); rerr != nil {
				notes = append(notes, fmt.Sprintf("%s: NOT restored (%v); its pre-image is %s", t.cfgPath, rerr, rep.BackupPath))
			} else {
				notes = append(notes, t.cfgPath+": restored")
			}
		}
		if len(notes) == 0 {
			return cause
		}
		return fmt.Errorf("%w; rolled back: %s", cause, strings.Join(notes, "; "))
	}

	if t.hostChanged() {
		labelsBeforeHostWrite()
		if err := casWriteHostConfig(t.cfgPath, t.h0, t.h1, &rep.BackupPath); err != nil {
			return *rep, fmt.Errorf("refusing to %s: %v", rep.Op, err)
		}
		wroteHost = true
		if err := labelsAfterHostWrite(); err != nil {
			return *rep, rollback(err)
		}
	}
	for i, f := range t.files {
		if bytes.Equal(f.l0, f.l1) {
			continue
		}
		if err := labelsBeforeCheckoutWrite(i); err != nil {
			return *rep, rollback(err)
		}
		cur, rerr := os.ReadFile(f.path)
		if rerr != nil || !bytes.Equal(cur, f.l0) {
			return *rep, rollback(fmt.Errorf("%s changed while the %s was being prepared (another writer); nothing more was written", f.path, rep.Op))
		}
		if _, werr := WriteHostLocalWithBackup(f.path, f.l0, f.l1); werr != nil {
			return *rep, rollback(fmt.Errorf("write %s: %v", f.path, werr))
		}
		wroteFiles = append(wroteFiles, f)
	}
	if err := labelsBeforeVerify(); err != nil {
		return *rep, rollback(err)
	}
	if err := verifyLabelTxn(t, forward); err != nil {
		return *rep, rollback(err)
	}
	rep.Changed = true
	for i := range rep.Bindings {
		if rep.Bindings[i].State == LabelWouldChange {
			rep.Bindings[i].State = LabelChanged
		}
	}
	for i := range rep.Checkouts {
		if rep.Checkouts[i].State == LabelWouldChange {
			rep.Checkouts[i].State = LabelChanged
		}
	}
	rep.Warnings = append(rep.Warnings, "a running MCP server resolved its vault at startup and will refuse writes (StaleBindingError) until your AI host reloads it")
	return *rep, nil
}

// verifyLabelTxn proves the written state through the resolver: every rewritten slug
// holds the intended value and resolves to the SAME root as before, and every named
// checkout resolves to the root it resolved to before.
func verifyLabelTxn(t labelTxn, forward bool) error {
	st, err := readHostState()
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	for slug, want := range t.slugWant {
		if got := st.Bindings[slug]; got != want {
			return fmt.Errorf("verify: [%s].%s is %q after the write, not %q", projectVaultsKey, slug, got, want)
		}
		root, rerr := boundVaultRootOpt(st, slug, want, !forward)
		if rerr != nil || !sameVaultRoot(root, t.slugRoot[slug]) {
			return fmt.Errorf("verify: the written entry for %q does not resolve to %s (err %v)", slug, t.slugRoot[slug], rerr)
		}
	}
	for _, c := range sortedStringMapKeys(t.checkoutRoot) {
		res, rerr := ResolveVaultBinding(c)
		if rerr != nil {
			return fmt.Errorf("verify: checkout %s does not resolve after the %s: %w", c, "write", rerr)
		}
		if !sameVaultRoot(res.Path, t.checkoutRoot[c]) {
			return fmt.Errorf("verify: checkout %s resolves %s, not the %s it resolved before", c, res.Path, t.checkoutRoot[c])
		}
	}
	return nil
}
