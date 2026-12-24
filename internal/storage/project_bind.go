// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/suykerbuyk/vibe-palace/internal/departure"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// BindMode says why a project is being bound to a vault other than the host
// default (ADR-012).
type BindMode string

const (
	// BindMoved binds a project that was split out of the host's default
	// vault: the default vault must hold a moved-to-vault departure record for
	// it, and the target must hold it.
	BindMoved BindMode = "moved"
	// BindNew binds a project born in another vault: the default vault must
	// never have held it. The target need not hold it yet (`vp init` follows).
	BindNew BindMode = "new"
	// BindRenamed re-points an existing binding from an old slug to a new one in
	// the SAME vault, after `vp vault rename`. It is NOT a BindProjectVaults mode
	// (that writer only ADDs and refuses to re-point): the rekey has its own
	// entry point, RenameProjectVaultBinding, so the add-only/no-re-point rule
	// for moved/new is never loosened.
	BindRenamed BindMode = "renamed"
)

// BindRequest is one `vp config bind` / `vp_config_bind` call.
type BindRequest struct {
	Slug string
	// VaultPath is written into [project_vaults] exactly as given; it must be
	// absolute after ~ expansion (boundVaultRoot).
	VaultPath string
	Mode      BindMode
	// Checkouts are checkout roots whose resolution the bind must change; each
	// is verified after the write, and a failure restores the config.
	Checkouts []string
	// AllowUnlabelled accepts a moved-to-vault record that names no
	// destination, which otherwise refuses (nothing to match the target
	// against).
	AllowUnlabelled bool
	DryRun          bool
}

// BindCheckout is how one checkout resolves after the bind.
type BindCheckout struct {
	Checkout string `json:"checkout"`
	Resolved string `json:"resolved,omitempty"`
	Source   string `json:"source,omitempty"`
}

// BindReport is everything a bind did or would do.
type BindReport struct {
	ConfigPath string          `json:"config_path"`
	Change     string          `json:"change"`
	BackupPath string          `json:"backup_path,omitempty"`
	Vault      string          `json:"vault"`
	Checkouts  []BindCheckout  `json:"checkouts,omitempty"`
	GrepHits   []RebindGrepHit `json:"grep_hits,omitempty"`
	GrepTotal  int             `json:"grep_total"`
	Warnings   []string        `json:"warnings,omitempty"`
	DryRun     bool            `json:"dry_run"`
	// Registry is the [vaults] change made in the same write (the target vault
	// registered, and on the first registration the host default too); empty when
	// the target was already registered or nothing was owed.
	Registry []string `json:"registry,omitempty"`
}

// bindBeforeWrite runs between computing the new config and the
// compare-and-set re-read; a test replaces it to change the file under the
// writer.
var bindBeforeWrite = func() {}

// bindBeforeVerify runs between the write and its verification; a test
// replaces it to change the file after the bind wrote it.
var bindBeforeVerify = func() {}

// BindVaultsRequest binds several projects to ONE vault in one host-config
// write (§ Clone › Bind core). BindRequest is its one-slug form.
type BindVaultsRequest struct {
	Slugs []string
	// VaultPath is written into [project_vaults] exactly as given, for every
	// slug; it must be absolute after ~ expansion.
	VaultPath string
	// CheckRoot is the tree every check inspects. Empty means VaultPath. A
	// caller that has not yet put the vault at VaultPath (a clone's dry run
	// over its scratch directory) names the scratch here; a real bind must
	// check the vault it writes, so CheckRoot then has to be VaultPath.
	CheckRoot       string
	Mode            BindMode
	Checkouts       []string
	AllowUnlabelled bool
	DryRun          bool
}

// BindProjectVault binds one project; it is BindProjectVaults with one slug.
func BindProjectVault(req BindRequest) (BindReport, error) {
	return BindProjectVaults(BindVaultsRequest{
		Slugs: []string{req.Slug}, VaultPath: req.VaultPath, Mode: req.Mode, Checkouts: req.Checkouts,
		AllowUnlabelled: req.AllowUnlabelled, DryRun: req.DryRun,
	})
}

// BindProjectVaults binds projects to a vault on THIS host: one
// `[project_vaults].<slug>` line per slug in the global config (ADR-012, tier
// 2), all written by ONE write, so config.toml.bak is the true pre-image and the
// bind is all-or-nothing. It is the one writer of that table, behind `vp config
// bind`, the MCP tool vp_config_bind, `vp vault clone --bind`, `vp vault
// migrate-to`, `vp init`'s tier-2 bind and the split kind of RebindCheckout.
//
// It also REGISTERS the vault it binds to in [vaults] (ADR-018 Decision 7), in
// that same write, when that is unambiguous, through the one registry splice
// (implicitRegistration, vault_registry_edit.go). It REFUSES, writing nothing,
// when the target is a registered mirror, its cached id does not match the vault,
// or it holds an id that another path this host knows also holds (a clone of a
// known vault: a bind cannot choose the primary). The first registration on a host
// also writes the default entry for vault_path.
//
// The write is compare-then-replace, not an atomic compare-and-set: see
// casWriteHostConfig for the lost-update window it shares with every host-config
// writer.
//
// Every precondition, for every slug, is checked before the first write. It
// never creates the global config, never writes a checkout, never re-points an
// existing binding (a mistaken bind is corrected by hand), and never takes a
// vaultlock: host-local writes take none (WriteHostLocalWithBackup), and `vp
// config upgrade` does not lock either, so a lock here would exclude nothing.
// The write is a compare-and-set on the file's bytes instead, and it is
// verified through ResolveVaultBinding from every named checkout — any failure
// restores the file byte-for-byte.
//
// Rule 1 (§ Clone › Primary): the target holds NO departure record for the
// slug, of any kind, whatever its directory holds — a record in a vault means
// "not primary here". It is read with departure.Read, not departure.Find, whose
// "the directory wins" would pass a record standing over real content.
func BindProjectVaults(req BindVaultsRequest) (BindReport, error) {
	rep := BindReport{DryRun: req.DryRun}
	refuseAll := func(format string, a ...any) (BindReport, error) {
		return rep, fmt.Errorf("refusing to bind %s: %s", bindSubject(req.Slugs), fmt.Sprintf(format, a...))
	}
	if len(req.Slugs) == 0 {
		return refuseAll("no project was named")
	}
	for i, s := range req.Slugs {
		if err := slug.Validate(s); err != nil {
			return rep, fmt.Errorf("refusing to bind project %q: %v", s, err)
		}
		if slices.Contains(req.Slugs[:i], s) {
			return rep, fmt.Errorf("refusing to bind project %q: it is named twice", s)
		}
	}
	if req.Mode != BindMoved && req.Mode != BindNew {
		return refuseAll("mode %q is neither %q nor %q", req.Mode, BindMoved, BindNew)
	}

	// ONE read: the bindings the checks below use are parsed from exactly the
	// bytes the splice edits and the compare-and-set compares against, so a
	// concurrent writer cannot slip a binding in between the check and the
	// write.
	bindings, cfgPath, old, err := readProjectVaultsBytes()
	if err != nil {
		return refuseAll("the host config cannot be used: %v", err)
	}
	rep.ConfigPath = cfgPath
	if cfgPath == "" {
		return refuseAll("the host config directory cannot be resolved")
	}
	if old == nil {
		return refuseAll("there is no global config at %s; run `vp init` first — a bind never creates it", cfgPath)
	}

	// The state the target and every later check are computed from: parsed from the
	// SAME bytes the splice edits and the compare-and-set compares against.
	st, err := hostStateFromBytes(cfgPath, bindings, old)
	if err != nil {
		return refuseAll("the host config cannot be used: %v", err)
	}

	// The target: the written value, and the tree the checks inspect.
	//
	// ADR-018 Decision 12: req.VaultPath may be a registry LABEL. It is resolved
	// through the registry in st BEFORE any target validation (a bare label is
	// refused by the path-only boundVaultRoot), and every vault check below uses the
	// resolved root. The label is kept only for the config splice (req.VaultPath).
	label := ""
	var target string
	if isBindingLabel(req.VaultPath) {
		if req.CheckRoot != "" {
			return refuseAll("a label names a registered vault; CheckRoot is for an unregistered scratch path")
		}
		target, err = boundVaultRootSt(st, bindSubject(req.Slugs), req.VaultPath)
		if err != nil {
			return refuseAll("%v", err)
		}
		label = req.VaultPath
	} else if req.CheckRoot == "" {
		target, err = boundVaultRoot(cfgPath, bindSubject(req.Slugs), req.VaultPath)
		if err != nil {
			return refuseAll("%v", err)
		}
	} else {
		written, xerr := expandTilde(req.VaultPath)
		if xerr != nil || !filepath.IsAbs(written) {
			return refuseAll("vault path %q is not absolute after ~ expansion", req.VaultPath)
		}
		target, err = boundVaultRoot(cfgPath, bindSubject(req.Slugs), req.CheckRoot)
		if err != nil {
			return refuseAll("%v", err)
		}
		if !req.DryRun && !sameVaultRoot(target, filepath.Clean(written)) {
			return refuseAll("a real bind checks the vault it writes: check root %s is not %s", req.CheckRoot, req.VaultPath)
		}
	}
	rep.Vault = target
	// Before any other check of the target, so a mirror is refused as a mirror.
	if err := verifyAgainstRegistry(st, target); err != nil {
		return rep, fmt.Errorf("refusing to bind %s: %w", bindSubject(req.Slugs), err)
	}
	if format, ferr := surface.ReadFormat(target); ferr != nil {
		return refuseAll("%s is not a readable vault: %v", target, ferr)
	} else if format != surface.RequiredDataFormat {
		return refuseAll("%s is at data format %d; this binary requires %d", target, format, surface.RequiredDataFormat)
	}
	global, _, err := ResolveGlobalVaultPath()
	if err != nil {
		return refuseAll("the host default vault cannot be resolved: %v", err)
	}
	if sameVaultRoot(global, target) {
		return refuseAll("%s is this host's default vault (vault_path); a binding names a DIFFERENT vault", target)
	}

	var toWrite []string
	var changes []string
	for _, s := range req.Slugs {
		already, err := checkBindSlug(&rep, req, s, st, target, global)
		if err != nil {
			return rep, err
		}
		if already {
			changes = append(changes, s+": already bound")
		} else {
			toWrite = append(toWrite, s)
		}
	}

	for _, c := range req.Checkouts {
		if !filepath.IsAbs(c) {
			return refuseAll("checkout %q is not an absolute path", c)
		}
		m, merr := project.LocateMarker(c)
		switch {
		case merr != nil:
			return refuseAll("checkout %s: its marker cannot be read: %v", c, merr)
		case m.Path == "":
			return refuseAll("checkout %s has no .vibe-palace.toml", c)
		case !slices.Contains(req.Slugs, m.Name):
			return refuseAll("checkout %s names project %q (%s), which this bind does not name", c, m.Name, m.Path)
		}
		hits, total, warns := rebindGrep(CheckoutRebind{Kind: RebindSplit, Checkout: c, FromSlug: m.Name}, global)
		rep.GrepHits = append(rep.GrepHits, hits...)
		rep.GrepTotal += total
		rep.Warnings = append(rep.Warnings, warns...)
	}

	// Registration (ADR-018 Decision 7): decided now, against the SAME bytes, so a
	// refusal happens before anything is written and the plan is applied to the
	// same text as the bindings.
	// A label names an entry that is already registered and was verified above, so
	// there is nothing to register.
	var regPlan registryPlan
	if label != "" {
		regPlan = registryPlan{Noop: true}
	} else {
		var rerr error
		regPlan, rerr = implicitRegistration(st, req.VaultPath, req.CheckRoot)
		if rerr != nil {
			return rep, fmt.Errorf("refusing to bind %s: %w", bindSubject(req.Slugs), rerr)
		}
	}
	if !regPlan.Noop {
		rep.Registry = regPlan.Lines
		rep.Warnings = append(rep.Warnings, regPlan.Warnings...)
	}

	if len(toWrite) == 0 && regPlan.Noop {
		rep.Change = strings.Join(changes, "\n")
		if len(req.Slugs) == 1 {
			rep.Change = "already bound"
		}
		if !req.DryRun {
			if err := verifyBind(&rep, cfgPath, req, target, regPlan, hostWant{}); err != nil {
				return rep, err
			}
		}
		return rep, nil
	}

	next := string(old)
	want := map[string]string{}
	for _, s := range toWrite {
		var change string
		next, change, err = spliceProjectVault(next, s, req.VaultPath)
		if err != nil {
			return rep, fmt.Errorf("refusing to bind project %q: %v", s, err)
		}
		changes = append(changes, change)
		want[s] = req.VaultPath
	}
	var regWant hostWant
	if regPlan.Noop {
		if err := projectVaultsPostcondition(string(old), next, want); err != nil {
			return refuseAll("%v", err)
		}
	} else {
		next, err = spliceRegistryPlan(next, regPlan)
		if err != nil {
			return refuseAll("%v", err)
		}
		regWant = hostWant{ProjectVaults: want, Registry: regPlan.entries(st.Registry), VaultPath: regPlan.vaultPathAfter(st.VaultPathRaw)}
		if err := hostConfigPostcondition(string(old), next, regWant); err != nil {
			return refuseAll("%v", err)
		}
		changes = append(changes, regPlan.Lines...)
	}
	rep.Change = strings.Join(changes, "\n")
	if req.DryRun {
		return rep, nil
	}

	bindBeforeWrite()
	if err := casWriteHostConfig(cfgPath, old, []byte(next), &rep.BackupPath); err != nil {
		return refuseAll("%v", err)
	}
	bindBeforeVerify()
	if err := verifyBind(&rep, cfgPath, req, target, regPlan, regWant); err != nil {
		if rerr := restoreHostLocalCAS(cfgPath, []byte(next), old); rerr != nil {
			return rep, fmt.Errorf("%w; RESTORING %s ALSO FAILED: %v — its pre-image is %s", err, cfgPath, rerr, rep.BackupPath)
		}
		return rep, fmt.Errorf("%w; %s was restored to its previous bytes", err, cfgPath)
	}
	rep.Warnings = append(rep.Warnings, "a running MCP server resolved its vault at startup and will refuse writes "+
		"(StaleBindingError) until your AI host reloads it")
	return rep, nil
}

// bindSubject names the projects of a bind in a refusal.
func bindSubject(slugs []string) string {
	if len(slugs) == 1 {
		return fmt.Sprintf("project %q", slugs[0])
	}
	return fmt.Sprintf("projects %q", slugs)
}

// checkBindSlug runs every per-slug precondition. already reports that the
// host already binds s to target, so it needs no line.
func checkBindSlug(rep *BindReport, req BindVaultsRequest, s string, st hostState, target, global string) (already bool, err error) {
	cfgPath, bindings := st.CfgPath, st.Bindings
	refuse := func(format string, a ...any) (bool, error) {
		return false, fmt.Errorf("refusing to bind project %q: %s", s, fmt.Sprintf(format, a...))
	}
	// Rule 1: any record in the target refuses, whatever its directory holds.
	if rec, recorded := departure.Read(target, s); recorded {
		why := string(rec.Kind)
		if rec.Malformed != "" {
			why = "unreadable (" + rec.Malformed + ")"
		}
		return refuse("%s holds a departure record for it (%s, %s): a vault that records a project as departed is "+
			"not its primary, whatever its directory still holds; bind the project where it lives now",
			target, departure.RelPath(s), why)
	}

	switch req.Mode {
	case BindMoved:
		rec, departed := departure.Find(global, s)
		switch {
		case !departed:
			return refuse("the default vault %s holds no departure record for it: the split has not landed there "+
				"(pull first), or the project never left (use mode %q for a project born elsewhere)", global, BindNew)
		case rec.Malformed != "":
			return refuse("its departure record in %s cannot be read (%s)", global, rec.Malformed)
		case rec.Kind != departure.MovedToVault:
			return refuse("it was %s in %s, not moved to another vault", rec.Kind, global)
		}
		if !vaultHoldsProject(target, s) {
			return refuse("%s holds neither palace/%s nor Projects/%s", target, s, s)
		}
		if rec.To == "" {
			if !req.AllowUnlabelled {
				return refuse("its departure record names no destination, so nothing proves %s is where it went; "+
					"pass allow_unlabelled to bind anyway", target)
			}
			rep.Warnings = append(rep.Warnings, s+": the departure record names no destination; bound without checking")
		} else {
			want, ok := normaliseRemoteURL(rec.To)
			if !ok {
				return refuse("its departure record names %q, which is not a git URL, so no remote of %s can be matched "+
					"against it; bind it by hand-editing [%s] in %s", rec.To, target, projectVaultsKey, cfgPath)
			}
			urls, uerr := VaultRemoteURLs(target)
			if uerr != nil {
				return refuse("%v", uerr)
			}
			if !slices.ContainsFunc(urls, func(u string) bool { n, ok := normaliseRemoteURL(u); return ok && n == want }) {
				return refuse("it moved to %q, and no remote of %s is that repository (remotes: %v)", rec.To, target, urls)
			}
		}
	case BindNew:
		for _, tree := range ProjectTrees(s) {
			if _, lerr := os.Lstat(filepath.Join(global, filepath.FromSlash(tree))); lerr == nil {
				return refuse("the default vault %s has %s: it is not a project born elsewhere", global, tree)
			}
		}
		if _, recorded := departure.Read(global, s); recorded {
			return refuse("the default vault %s records a departure for it; use mode %q", global, BindMoved)
		}
	}

	if cur, ok := bindings[s]; ok {
		curRoot, cerr := boundVaultRootSt(st, s, cur)
		if cerr != nil || !sameVaultRoot(curRoot, target) {
			return refuse("%s already binds it to %q; re-pointing a binding is refused — edit the config by hand "+
				"if the old binding is wrong", cfgPath, cur)
		}
		return true, nil
	}
	return false, nil
}

// verifyBind proves every binding took, through the resolver itself: each
// slug's entry resolves to target, and each named checkout resolves target
// through its own slug's binding.
func verifyBind(rep *BindReport, cfgPath string, req BindVaultsRequest, target string, regPlan registryPlan, regWant hostWant) error {
	st, err := readHostState()
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	for _, s := range req.Slugs {
		got, ok := st.Bindings[s]
		if !ok {
			return fmt.Errorf("verify: %s has no [project_vaults] entry for %q after the write", cfgPath, s)
		}
		if root, err := boundVaultRootSt(st, s, got); err != nil || !sameVaultRoot(root, target) {
			return fmt.Errorf("verify: the written entry for %q does not resolve to %s (err %v)", s, target, err)
		}
	}
	if !regPlan.Noop && regWant.Registry != nil {
		if err := verifyRegistryWrite(cfgPath, regWant, registryPlan{}); err != nil {
			return err
		}
	}
	rep.Checkouts = rep.Checkouts[:0]
	for _, c := range req.Checkouts {
		m, merr := project.LocateMarker(c)
		if merr != nil {
			return fmt.Errorf("verify: checkout %s: %w", c, merr)
		}
		wantSource := "binding:" + cfgPath + "#" + m.Name
		res, err := ResolveVaultBinding(c)
		if err != nil {
			return fmt.Errorf("verify: checkout %s does not resolve after the bind: %w", c, err)
		}
		rep.Checkouts = append(rep.Checkouts, BindCheckout{Checkout: c, Resolved: res.Path, Source: res.Source})
		if res.Source != wantSource || !sameVaultRoot(res.Path, target) {
			return fmt.Errorf("verify: checkout %s resolves %s (source %s), not %s through the binding", c, res.Path, res.Source, target)
		}
	}
	return nil
}

// vaultHoldsProject reports whether vault has either of slug's trees.
func vaultHoldsProject(vault, slug string) bool {
	for _, tree := range ProjectTrees(slug) {
		if st, err := os.Stat(filepath.Join(vault, filepath.FromSlash(tree))); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

// casWriteHostConfig replaces a host-local config only if it still holds the
// bytes the caller computed from, keeping a .bak. It is compare-then-replace, NOT
// an atomic compare-and-set: it re-reads the file and compares, and only THEN
// writes the .bak and renames a temp file over the config, with nothing holding the
// file in between and no lock taken. A concurrent `vp config bind`, `vp config
// upgrade` or hand edit that lands after the compare and before the rename is
// silently overwritten, and the verification that follows checks only this writer's
// own keys, so it does not notice. Every host-local writer shares this window; a
// lock that every one of them takes would close it (task
// host-config-writers-share-one-lock), and a lock only this writer took would
// exclude nothing.
func casWriteHostConfig(path string, old, next []byte, backup *string) error {
	cur, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("re-read %s: %v", path, err)
	}
	if !bytes.Equal(cur, old) {
		return fmt.Errorf("%s changed while the write was being prepared; nothing was written — re-run", path)
	}
	bak, err := WriteHostLocalWithBackup(path, old, next)
	if err != nil {
		return fmt.Errorf("write %s: %v", path, err)
	}
	*backup = bak
	return nil
}

// RenameProjectVaultBinding re-points this host's [project_vaults] binding from
// <old> to <new>, keeping the SAME vault path, in ONE compare-and-set write —
// the per-host step after `vp vault rename` (`vp config bind --renamed <old>
// <new>`). It is the one rekey spliceProjectVault refuses; it has its OWN splice
// (renameSpliceProjectVault) so the add-only/no-re-point rule for moved/new is
// never loosened. It is host-local and lives outside any rename commit.
//
// It is a no-op when <old> is not bound (nothing to move), idempotent (when
// <old> is gone and <new> already binds the vault it reports "already bound"),
// and refuses when <old> is still bound AND <new> is already bound to something
// (an ambiguous re-point a human must resolve). config.toml.bak stays the exact
// pre-image: the delete of <old> and the add of <new> are one write.
func RenameProjectVaultBinding(old, new string, dryRun bool) (BindReport, error) {
	rep := BindReport{DryRun: dryRun}
	refuse := func(format string, a ...any) (BindReport, error) {
		return rep, fmt.Errorf("refusing to re-point the binding of %q to %q: %s", old, new, fmt.Sprintf(format, a...))
	}
	if err := slug.Validate(old); err != nil {
		return rep, fmt.Errorf("refusing to re-point: project %q: %v", old, err)
	}
	if err := slug.Validate(new); err != nil {
		return rep, fmt.Errorf("refusing to re-point: project %q: %v", new, err)
	}
	if old == new {
		return refuse("the old and new slugs are the same")
	}
	bindings, cfgPath, oldBytes, err := readProjectVaultsBytes()
	if err != nil {
		return refuse("the host config cannot be used: %v", err)
	}
	rep.ConfigPath = cfgPath
	if cfgPath == "" {
		return refuse("the host config directory cannot be resolved")
	}
	if oldBytes == nil {
		// No global config, so no bindings: nothing to re-point.
		rep.Change = "not bound"
		return rep, nil
	}
	val, bound := bindings[old]
	newVal, newBound := bindings[new]
	switch {
	case !bound && newBound:
		// Already re-pointed (idempotent): <old> is gone and <new> is bound.
		rep.Vault, rep.Change = newVal, "already bound"
		return rep, nil
	case !bound:
		rep.Change = "not bound"
		return rep, nil
	case newBound:
		return refuse("%q is already bound to %q; remove one binding by hand", new, newVal)
	}
	rep.Vault = val

	next, change, err := renameSpliceProjectVault(string(oldBytes), old, new, val)
	if err != nil {
		return refuse("%v", err)
	}
	// Exactly <old> removed and <new> added with <old>'s value; nothing else.
	if err := projectVaultsPostcondition(string(oldBytes), next, map[string]string{old: "", new: val}); err != nil {
		return refuse("%v", err)
	}
	rep.Change = change
	if dryRun {
		return rep, nil
	}

	bindBeforeWrite()
	if err := casWriteHostConfig(cfgPath, oldBytes, []byte(next), &rep.BackupPath); err != nil {
		return refuse("%v", err)
	}
	bindBeforeVerify()
	after, _, verr := readProjectVaults()
	restore := func(cause error) (BindReport, error) {
		if rerr := restoreHostLocalCAS(cfgPath, []byte(next), oldBytes); rerr != nil {
			return rep, fmt.Errorf("%w; RESTORING %s ALSO FAILED: %v — its pre-image is %s", cause, cfgPath, rerr, rep.BackupPath)
		}
		return rep, fmt.Errorf("%w; %s was restored to its previous bytes", cause, cfgPath)
	}
	if verr != nil {
		return restore(fmt.Errorf("verify: %w", verr))
	}
	if _, still := after[old]; still {
		return restore(fmt.Errorf("verify: %s still binds %q after the re-point", cfgPath, old))
	}
	if got, ok := after[new]; !ok || got != val {
		return restore(fmt.Errorf("verify: %s does not bind %q to %q after the re-point (got %q, present %t)", cfgPath, new, val, got, ok))
	}
	rep.Warnings = append(rep.Warnings, "a running MCP server resolved its vault at startup and will refuse writes "+
		"(StaleBindingError) until your AI host reloads it")
	return rep, nil
}

// renameSpliceProjectVault replaces the [project_vaults].<old> line with a
// <new> line carrying the same value, in one edit, changing no other byte. It
// refuses if <new> already has a line (a re-point of <new>), and errors if
// <old> is absent or there is no [project_vaults] section.
func renameSpliceProjectVault(text, old, new, val string) (string, string, error) {
	lines := strings.Split(text, "\n")
	for _, sr := range FindSectionRanges(text) {
		if sr.Name != projectVaultsKey {
			continue
		}
		oldIdx := -1
		for i := sr.StartLine + 1; i < sr.EndLine && i < len(lines); i++ {
			k, ok := parseKeyAssignment(trimLeftSpace(lines[i]), false)
			if !ok {
				continue
			}
			if k == new {
				return "", "", fmt.Errorf("line %d %q already binds %s; re-pointing %s is refused — edit it by hand", i+1, lines[i], new, new)
			}
			if k == old {
				oldIdx = i
			}
		}
		if oldIdx < 0 {
			return "", "", fmt.Errorf("[%s] holds no binding for %s", projectVaultsKey, old)
		}
		newLine := new + " = " + rebindQuote(val)
		lines[oldIdx] = newLine
		return strings.Join(lines, "\n"), "- " + old + "\n+ " + newLine, nil
	}
	return "", "", fmt.Errorf("the host config has no [%s] section", projectVaultsKey)
}

// spliceProjectVault ADDS [project_vaults].<key> = "<value>" and changes no
// other byte: it inserts the line after the last key of an existing
// [project_vaults] section, else appends the table at the END of the file —
// where its header cannot swallow top-level keys.
//
// It never re-points: a line already naming key refuses, whatever its value,
// so a binding that appeared since the caller's checks cannot be overwritten
// by the splice itself. A table written without a [project_vaults] header (the
// dotted `project_vaults.x = …` form, or an inline table) refuses too:
// appending a header for a table already defined is invalid TOML.
func spliceProjectVault(text, key, value string) (string, string, error) {
	lines := strings.Split(text, "\n")
	newLine := key + " = " + rebindQuote(value)
	for _, sr := range FindSectionRanges(text) {
		if sr.Name != projectVaultsKey {
			continue
		}
		insertAt := sr.StartLine + 1
		for i := sr.StartLine + 1; i < sr.EndLine && i < len(lines); i++ {
			k, ok := parseKeyAssignment(trimLeftSpace(lines[i]), false)
			if !ok {
				continue
			}
			insertAt = i + 1
			if k == key {
				return "", "", fmt.Errorf("line %d %q already binds %s; re-pointing a binding is refused — edit it by hand", i+1, lines[i], key)
			}
		}
		lines = slices.Insert(lines, insertAt, newLine)
		return strings.Join(lines, "\n"), "+ " + newLine, nil
	}
	var top map[string]any
	if _, err := toml.Decode(text, &top); err == nil {
		if _, defined := top[projectVaultsKey]; defined {
			return "", "", fmt.Errorf("[%s] is written without a [%s] header (dotted keys or an inline table); "+
				"a header cannot be added to it — edit it by hand", projectVaultsKey, projectVaultsKey)
		}
	}
	out := text
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	out += "\n[" + projectVaultsKey + "]\n" + newLine + "\n"
	return out, "+ [" + projectVaultsKey + "]\n+ " + newLine, nil
}

// projectVaultsPostcondition refuses, before any write, unless next differs
// from old in exactly the [project_vaults] keys named in want: a key mapped to
// a value must hold it, a key mapped to "" must be absent. Every other key of
// the whole document must decode identically.
func projectVaultsPostcondition(old, next string, want map[string]string) error {
	var a, b map[string]any
	if _, err := toml.Decode(old, &a); err != nil {
		return fmt.Errorf("parse the current config: %w", err)
	}
	if _, err := toml.Decode(next, &b); err != nil {
		return fmt.Errorf("the edit would not parse: %w", err)
	}
	ta, _ := a[projectVaultsKey].(map[string]any)
	tb, _ := b[projectVaultsKey].(map[string]any)
	for k, v := range want {
		got, present := tb[k]
		switch {
		case v == "" && present:
			return fmt.Errorf("the edit would leave [%s].%s", projectVaultsKey, k)
		case v != "" && got != v:
			return fmt.Errorf("the edit would set [%s].%s to %v, not %q", projectVaultsKey, k, got, v)
		}
		delete(ta, k)
		delete(tb, k)
	}
	if len(ta) == 0 {
		delete(a, projectVaultsKey)
	}
	if len(tb) == 0 {
		delete(b, projectVaultsKey)
	}
	if !reflect.DeepEqual(a, b) {
		return errors.New("the edit would change more than the binding it sets")
	}
	return nil
}
