// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The identity digest binds where the commit is PUBLISHED, not only what each
// remote holds: every remote's effective fetch and push destination. These tests
// are hermetic (TestMain + RunHermetic): fixture vaults, local bare remotes, and
// nothing under the developer's home.

// destSnap is everything a refused real run must leave alone.
type destSnap struct {
	refs     map[string]string
	manifest string
	stamp    bool
	marker   bool
}

func takeDestSnap(t *testing.T, v *lcVault) destSnap {
	t.Helper()
	s := destSnap{refs: map[string]string{"HEAD": v.head(t)}}
	for r, bare := range v.Bares {
		s.refs[r] = gitRun(t, bare, "rev-parse", "main")
	}
	b, _ := os.ReadFile(filepath.Join(v.Dir, ".vibe-palace", "vault.toml"))
	s.manifest = string(b)
	_, err := os.Stat(filepath.Join(v.Dir, identityStampRel))
	s.stamp = err == nil
	s.marker = markerFound(t, v.Dir)
	return s
}

func (s destSnap) same(o destSnap) bool {
	return mapsEqual(s.refs, o.refs) && s.manifest == o.manifest && s.stamp == o.stamp && s.marker == o.marker
}

// dryRun is the dry run's plan, which must have no refusal.
func dryRun(t *testing.T, root string) *VaultIdentityPlan {
	t.Helper()
	plan, err := PlanVaultIdentity(root, VaultIdentityRequest{Name: "personal", DryRun: true})
	if err != nil || len(plan.Refusals) != 0 {
		t.Fatalf("dry run: %v %v", err, plan.Refusals)
	}
	return plan
}

// refusedRun runs the real run bound to digest and requires a refusal that
// changed nothing, and returns the error text.
func refusedRun(t *testing.T, v *lcVault, digest string) string {
	t.Helper()
	before := takeDestSnap(t, v)
	_, err := BackfillVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", Expect: digest})
	if err == nil {
		t.Fatal("the real run went through after a destination change with an unchanged tip")
	}
	if after := takeDestSnap(t, v); !before.same(after) {
		t.Errorf("a refused run changed the vault or a remote: before %+v after %+v", before, after)
	}
	return err.Error()
}

// sameTipSecondBare is a second bare repo holding the same tip as the vault.
func sameTipSecondBare(t *testing.T, v *lcVault) string {
	t.Helper()
	bare := initBareRemote(t)
	gitRun(t, v.Dir, "push", "-q", fileURL(bare), "main")
	return bare
}

func TestIdentityDest_RepointedRemoteSameTipRefused(t *testing.T) {
	v := identityVault(t, "origin")
	plan := dryRun(t, v.Dir)
	second := sameTipSecondBare(t, v)
	gitRun(t, v.Dir, "remote", "set-url", "origin", fileURL(second))
	msg := refusedRun(t, v, plan.Digest)
	for _, want := range []string{"Destinations now:", "origin", fileURL(second), `"Destinations:" lines your dry run printed`} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal lacks %q: %s", want, msg)
		}
	}
	if gitRun(t, second, "rev-parse", "main") != v.head(t) {
		t.Error("the second repo moved")
	}
}

func TestIdentityDest_PushURLEditRefused(t *testing.T) {
	v := identityVault(t, "origin")
	plan := dryRun(t, v.Dir)
	second := sameTipSecondBare(t, v)
	gitRun(t, v.Dir, "config", "remote.origin.pushurl", fileURL(second))
	msg := refusedRun(t, v, plan.Digest)
	if !strings.Contains(msg, "push "+fileURL(second)) {
		t.Errorf("refusal does not name the current push destination: %s", msg)
	}
}

func TestIdentityDest_InsteadOfRefused(t *testing.T) {
	v := identityVault(t, "origin")
	plan := dryRun(t, v.Dir)
	second := sameTipSecondBare(t, v)
	gitRun(t, v.Dir, "config", "url."+fileURL(second)+".insteadOf", fileURL(v.Bares["origin"]))
	refusedRun(t, v, plan.Digest)
}

func TestIdentityDest_PushInsteadOfRefused(t *testing.T) {
	v := identityVault(t, "origin")
	plan := dryRun(t, v.Dir)
	before, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatal(err)
	}
	second := sameTipSecondBare(t, v)
	gitRun(t, v.Dir, "config", "url."+fileURL(second)+".pushInsteadOf", fileURL(v.Bares["origin"]))
	after, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(before[0].Fetch, after[0].Fetch) || slices.Equal(before[0].Push, after[0].Push) {
		t.Fatalf("pushInsteadOf must change the push value only: before %+v after %+v", before[0], after[0])
	}
	refusedRun(t, v, plan.Digest)
}

func TestIdentityDest_SecondPushURLRefused(t *testing.T) {
	v := identityVault(t, "origin")
	plan := dryRun(t, v.Dir)
	second := sameTipSecondBare(t, v)
	// An explicit pushurl is added next to the fetch URL: git push now reaches
	// BOTH.
	gitRun(t, v.Dir, "remote", "set-url", "--add", "--push", "origin", fileURL(v.Bares["origin"]))
	gitRun(t, v.Dir, "remote", "set-url", "--add", "--push", "origin", fileURL(second))
	d, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil || len(d[0].Push) != 2 {
		t.Fatalf("want two push URLs, got %+v, %v", d, err)
	}
	refusedRun(t, v, plan.Digest)
}

func TestIdentityDest_ExplicitPushURLSuppressesPushInsteadOf(t *testing.T) {
	v := identityVault(t, "origin")
	gitRun(t, v.Dir, "config", "remote.origin.pushurl", fileURL(v.Bares["origin"]))
	before, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatal(err)
	}
	other := sameTipSecondBare(t, v)
	gitRun(t, v.Dir, "config", "url."+fileURL(other)+".pushInsteadOf", fileURL(v.Bares["origin"]))
	after, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatal(err)
	}
	if !sameDestination(before[0], after[0]) {
		t.Errorf("git applies no pushInsteadOf to an explicit pushurl, but the collector saw a change: %+v -> %+v", before[0], after[0])
	}
}

// Blocker 1: a destination that differs only by a control character must never
// hash like the one without it (TrimSpace, or a delimiter collision).
func TestIdentityDest_ControlCharacterURLRefused(t *testing.T) {
	cases := map[string]struct{ key, suffix string }{
		"trailing LF": {"remote.origin.url", "\n"},
		"embedded LF": {"remote.origin.url", "\nx"},
		"pushurl CR":  {"remote.origin.pushurl", "\r"},
		"tab":         {"remote.origin.url", "\t"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			v := identityVault(t, "origin")
			plan := dryRun(t, v.Dir)
			bare := fileURL(v.Bares["origin"])
			// `git config` accepts a value with a real newline and stores it quoted.
			gitRun(t, v.Dir, "config", c.key, bare+c.suffix)
			// The same tip: only the destination moved.
			msg := refusedRun(t, v, plan.Digest)
			for _, want := range []string{"control character", c.key, "literal bytes"} {
				if !strings.Contains(msg, want) {
					t.Errorf("refusal lacks %q: %s", want, msg)
				}
			}
			// Our own refusal text carries no raw control byte (git's own stderr, quoted
			// earlier in the same message by an earlier probe, is not ours to escape).
			if i := strings.Index(msg, "holds a control character"); i < 0 {
				t.Errorf("no control-character refusal in: %s", msg)
			} else if strings.ContainsAny(msg[i:], "\r\t\n") {
				t.Errorf("the refusal text holds a raw control byte: %q", msg[i:])
			}
			// The dry run refuses too and prints no digest.
			p2, err := PlanVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
			if err != nil || len(p2.Refusals) == 0 || !strings.Contains(strings.Join(p2.Refusals, " "), "control character") {
				t.Errorf("the dry run did not refuse: %v %v", err, p2.Refusals)
			}
		})
	}
}

// The collector must return an error, never the trimmed value, for a URL with a
// trailing LF.
func TestRemoteDestinations_TrailingLFIsNotTrimmed(t *testing.T) {
	v := identityVault(t, "origin")
	gitRun(t, v.Dir, "config", "remote.origin.url", fileURL(v.Bares["origin"])+"\n")
	d, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err == nil {
		t.Fatalf("collector accepted a trailing-LF URL as %+v", d)
	}
	var ce *DestinationControlError
	if !asControl(err, &ce) {
		t.Fatalf("want a DestinationControlError, got %T: %v", err, err)
	}
}

func asControl(err error, target **DestinationControlError) bool {
	for err != nil {
		if c, ok := err.(*DestinationControlError); ok {
			*target = c
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestLifecycleGitRaw_DoesNotTrim(t *testing.T) {
	v := identityVault(t, "origin")
	out, err := lifecycleGitRaw(v.Dir, lifecycleNetTimeout, "-c", "x.y=1", "config", "--get", "x.y")
	if err != nil || string(out) != "1\n" {
		t.Fatalf("raw output %q, %v: want the trailing LF kept", out, err)
	}
	// And it is stdout only: a failing command's stderr is not mixed in.
	out, err = lifecycleGitRaw(v.Dir, lifecycleNetTimeout, "rev-parse", "--verify", "no-such-ref")
	if err == nil || len(out) != 0 {
		t.Fatalf("want an error and empty stdout, got %q, %v", out, err)
	}
}

// Parity (delta ruling 2): the raw reader and the push are built by the one
// builder, so they carry the same environment and the same `-c` prefix.
func TestLifecycleGitRaw_ParityWithThePushCommand(t *testing.T) {
	v := identityVault(t, "origin")
	t.Setenv("GIT_SSH_COMMAND", "ssh -i /nonexistent")
	extra, pre := lifecycleGitExtra(v.Dir)
	raw := newLifecycleGitCmd(context.Background(), v.Dir, extra, pre, nil, "config", "-z", "--get-all", "remote.origin.url")
	push := newLifecycleGitCmd(context.Background(), v.Dir, extra, pre, nil, "push", "--quiet", "origin", "abc:refs/heads/main")
	if !slices.Equal(raw.Env, push.Env) {
		t.Errorf("env differs:\n raw  %v\n push %v", raw.Env, push.Env)
	}
	prefix := func(args []string, verb string) []string { return args[1:slices.Index(args, verb)] }
	if !slices.Equal(prefix(raw.Args, "config"), prefix(push.Args, "push")) {
		t.Errorf("-c prefix differs: %v vs %v", raw.Args, push.Args)
	}
	if raw.Dir != push.Dir {
		t.Errorf("dir differs: %s vs %s", raw.Dir, push.Dir)
	}
	// The default publish push is the lifecycleGit path (the same builder).
	if len(extra) == 0 {
		t.Error("lifecycleGitExtra returned no environment")
	}
	if !slices.Equal(prefix(push.Args, "push"), pre) {
		t.Errorf("push prefix %v is not lifecycleGitExtra's %v", prefix(push.Args, "push"), pre)
	}
}

// Delta ruling 3: no rewrite rules at all is `git config --get-regexp` exit 1
// with empty output, which means zero rules, not a failure.
func TestRemoteDestinations_NoRewriteRules(t *testing.T) {
	v := identityVault(t, "origin")
	recs, err := gitConfigZ(v.Dir, "--get-regexp", `^url\..*\.(insteadof|pushinsteadof)$`)
	if err != nil || len(recs) != 0 {
		t.Fatalf("no rules: want (nil, nil), got %v, %v", recs, err)
	}
	d, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatalf("a vault with no rewrite rule must plan: %v", err)
	}
	if len(d) != 1 || len(d[0].Fetch) != 1 || len(d[0].Push) != 1 || d[0].Fetch[0] != d[0].Push[0] {
		t.Errorf("unexpected destinations: %+v", d)
	}
	// Any other git error still refuses: not a repository.
	if _, err := gitConfigZ(t.TempDir(), "--local", "--get-all", "remote.origin.url"); err == nil {
		t.Error("a git config failure other than exit 1 was read as zero values")
	}
}

// Delta ruling 4: the rewrite-rule scan is deliberately global. A rule that does
// not apply to this remote, holding a LF, still refuses.
func TestIdentityDest_UnrelatedRewriteRuleWithControlRefused(t *testing.T) {
	v := identityVault(t, "origin")
	gitRun(t, v.Dir, "config", "url.https://example.invalid/other/.insteadOf", "gh:\nunrelated")
	_, err := RemoteDestinations(v.Dir, []string{"origin"})
	var ce *DestinationControlError
	if err == nil || !asControl(err, &ce) {
		t.Fatalf("an unrelated rule holding a LF must refuse, got %v", err)
	}
	if !strings.Contains(err.Error(), "insteadof") && !strings.Contains(strings.ToLower(err.Error()), "insteadof") {
		t.Errorf("the refusal must name the key: %v", err)
	}
	if !strings.Contains(err.Error(), "does not apply to this remote") {
		t.Errorf("the refusal must say the scan is global: %v", err)
	}
	// It is a defect for the dry run too.
	p, perr := PlanVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", DryRun: true})
	if perr != nil || len(p.Refusals) == 0 {
		t.Errorf("the dry run did not refuse: %v %v", perr, p.Refusals)
	}
}

func TestIdentityDigest_StableAcrossTwoDryRuns(t *testing.T) {
	v := identityVault(t, "origin", "github")
	a, b := dryRun(t, v.Dir), dryRun(t, v.Dir)
	if a.Digest != b.Digest {
		t.Errorf("the digest moved between two dry runs: %s %s", a.Digest, b.Digest)
	}
	if len(a.Destinations) != 2 {
		t.Errorf("want two destinations in the plan, got %+v", a.Destinations)
	}
}

func TestIdentityDigest_RehearsalKeepsV1Bytes(t *testing.T) {
	base := &VaultIdentityPlan{Head: "h", Name: "n", Branch: "b"}
	v1 := identityDigest(base, []byte("m"), nil, nil, true)
	// Pinned from the v1 layout.
	if v1 != identityDigestV1ForTest(base, []byte("m"), nil, true) {
		t.Errorf("a no-destination digest is not the vault-id/1 layout: %s", v1)
	}
	with := identityDigest(base, []byte("m"), nil, []RemoteDestination{{Remote: "origin", Fetch: []string{"u"}, Push: []string{"u"}}}, true)
	if with == v1 {
		t.Error("destinations did not change the digest")
	}
}

func TestRemoteDestinations_Resolves(t *testing.T) {
	v := identityVault(t, "origin", "github")
	second := initBareRemote(t)
	third := initBareRemote(t)
	gitRun(t, v.Dir, "config", "remote.github.pushurl", fileURL(second))
	gitRun(t, v.Dir, "config", "--add", "remote.github.pushurl", fileURL(third))
	gitRun(t, v.Dir, "config", "url.file:///rewritten/.insteadOf", "file:///nowhere/")
	d, err := RemoteDestinations(v.Dir, []string{"origin", "github"})
	if err != nil {
		t.Fatal(err)
	}
	if d[0].Remote != "origin" || d[1].Remote != "github" {
		t.Fatalf("order: %+v", d)
	}
	if !slices.Equal(d[1].Fetch, []string{fileURL(v.Bares["github"])}) || !slices.Equal(d[1].Push, []string{fileURL(second), fileURL(third)}) {
		t.Errorf("github: %+v", d[1])
	}
	// insteadOf is applied to a remote it matches.
	gitRun(t, v.Dir, "remote", "set-url", "origin", "file:///nowhere/x")
	d, err = RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil || d[0].Fetch[0] != "file:///rewritten/x" || d[0].Push[0] != "file:///rewritten/x" {
		t.Errorf("insteadOf not applied: %+v %v", d, err)
	}
}

// Finding 2: the JSON holds only the redacted form; the unexported raw field
// holds the real value.
func TestIdentityPlan_JSONHoldsOnlyRedactedDestinations(t *testing.T) {
	v := identityVault(t, "origin")
	gitRun(t, v.Dir, "remote", "set-url", "origin", "https://user:secret@example.invalid/x.git")
	// The URL is not reachable, so build the plan's destinations directly through
	// the same code the planner uses.
	dests, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatal(err)
	}
	plan := &VaultIdentityPlan{dests: dests}
	plan.Destinations = append(plan.Destinations, dests[0].View())
	b, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "secret") || strings.Contains(string(b), "user:") {
		t.Errorf("the JSON holds a credential: %s", b)
	}
	if !strings.Contains(string(b), "https://***@example.invalid/x.git") {
		t.Errorf("the JSON does not hold the redacted URL: %s", b)
	}
	if plan.dests[0].Fetch[0] != "https://user:secret@example.invalid/x.git" {
		t.Errorf("the raw destination was lost: %+v", plan.dests)
	}
	// No exported field of the plan can carry a RemoteDestination.
	rt := reflect.TypeOf(*plan)
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if f.IsExported() && strings.Contains(f.Type.String(), "RemoteDestination") {
			t.Errorf("exported field %s carries a raw destination", f.Name)
		}
	}
	if f, ok := rt.FieldByName("dests"); !ok || f.IsExported() || f.Tag.Get("json") != "" {
		t.Error("dests must stay unexported and untagged")
	}
}

// Finding 2: the guard compares RAW values. Two URLs that differ only in a
// credential redact to the same display, and are still refused.
func TestExactPublishGuard_ComparesRawValues(t *testing.T) {
	v := identityVault(t, "origin")
	gitRun(t, v.Dir, "remote", "set-url", "origin", "https://user:pwAAA9z@example.invalid/x.git")
	planned, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatal(err)
	}
	guard := identityPushGuard(v.Dir, planned)
	if err := guard("origin"); err != nil {
		t.Fatalf("an unchanged destination was refused: %v", err)
	}
	gitRun(t, v.Dir, "remote", "set-url", "origin", "https://user:pwBBB9z@example.invalid/x.git")
	now, _ := RemoteDestinations(v.Dir, []string{"origin"})
	if !reflect.DeepEqual(planned[0].View(), now[0].View()) {
		t.Fatal("the two destinations were meant to redact identically")
	}
	err = guard("origin")
	if err == nil {
		t.Fatal("the guard accepted a destination that differs only in a credential")
	}
	if strings.Contains(err.Error(), "pwAAA9z") || strings.Contains(err.Error(), "pwBBB9z") {
		t.Errorf("the refusal leaks a password: %v", err)
	}
}

func TestExactPublishGuard_RefusesAndRollsBack(t *testing.T) {
	// A change at the first remote: rolled back, nothing published, marker cleared.
	v := newLCVault(t, "origin", "github")
	h := v.lock(t)
	m := v.lifecycleCommit(t, h, "run-g0")
	planned, err := RemoteDestinations(v.Dir, v.Remotes)
	if err != nil {
		t.Fatal(err)
	}
	other := initBareRemote(t)
	gitRun(t, v.Dir, "config", "remote.origin.pushurl", fileURL(other))
	rolledBack := false
	err = exactPublishGuarded(h, "main", v.Remotes, m, func() error { rolledBack = true; return nil }, false, identityPushGuard(v.Dir, planned))
	if err == nil || !rolledBack {
		t.Fatalf("remote 0: err %v rolledBack %v", err, rolledBack)
	}
	for _, want := range []string{"remote origin", "planned:", "now:", fileURL(other)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("guard refusal lacks %q: %v", want, err)
		}
	}
	for r, bare := range v.Bares {
		if remoteHas(t, bare, "Audits/departures/p.json") {
			t.Errorf("%s was published to", r)
		}
	}
	if refs := gitRun(t, other, "for-each-ref"); refs != "" {
		t.Errorf("the repointed destination was published to: %s", refs)
	}

	// A change at the SECOND remote: the first is published, the marker is kept,
	// and the error is a PublishError carrying the re-run line.
	v2 := newLCVault(t, "origin", "github")
	h2 := v2.lock(t)
	m2 := v2.lifecycleCommit(t, h2, "run-g1")
	planned2, _ := RemoteDestinations(v2.Dir, v2.Remotes)
	other2 := initBareRemote(t)
	gitRun(t, v2.Dir, "config", "remote.github.pushurl", fileURL(other2))
	err = exactPublishGuarded(h2, "main", v2.Remotes, m2, func() error { t.Fatal("rollback ran"); return nil }, false, identityPushGuard(v2.Dir, planned2))
	pe, ok := err.(*PublishError)
	if !ok || pe.Remote != "github" || pe.Kind != PublishNotAttempted || !strings.Contains(pe.Detail, "planned:") {
		t.Fatalf("remote 1: err %#v", err)
	}
	// The guard's own reason, with no claim about the remote's tip, and the
	// re-run guidance kept.
	msg := pe.Error()
	for _, want := range []string{"remote github was not pushed to", "is published elsewhere and is kept", "Re-run the same command: " + m2.Rerun,
		"its destination changed after the plan"} {
		if !strings.Contains(msg, want) {
			t.Errorf("guard wording lacks %q: %s", want, msg)
		}
	}
	for _, bad := range []string{"did not take", "still at the commit's parent"} {
		if strings.Contains(msg, bad) {
			t.Errorf("guard refusal uses the transport wording %q: %s", bad, msg)
		}
	}
	if !markerFound(t, v2.Dir) {
		t.Error("the marker must be kept after a partial publish")
	}
	if refs := gitRun(t, other2, "for-each-ref"); refs != "" {
		t.Errorf("the repointed destination was published to: %s", refs)
	}

	// A nil guard is exactPublish.
	v3 := newLCVault(t, "origin")
	h3 := v3.lock(t)
	m3 := v3.lifecycleCommit(t, h3, "run-g2")
	if err := exactPublishGuarded(h3, "main", v3.Remotes, m3, nil, false, nil); err != nil {
		t.Fatal(err)
	}
}

// The guard is wired into the real backfill: a destination that changes after
// the plan is recomputed is caught before the push (the plan's recompute is
// bypassed by calling the guard the way BackfillVaultIdentity wires it).
func TestAdoptDest_RepointRefused(t *testing.T) {
	f := newAdoptFx(t, adoptOpts{stamp: true}, "origin")
	plan := f.plan(t, VaultIdentityRequest{})
	if len(plan.Refusals) != 0 {
		t.Fatalf("refusals: %v", plan.Refusals)
	}
	second := sameTipSecondBare(t, f.lcVault)
	gitRun(t, f.Dir, "remote", "set-url", "origin", fileURL(second))
	before := f.refs(t)
	areq, err := ResolveVaultAdopt(f.Dir, VaultIdentityRequest{Expect: plan.Digest})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BackfillVaultIdentity(f.Dir, areq); err == nil || !strings.Contains(err.Error(), "Destinations now:") {
		t.Fatalf("adopt went through after a repoint, or the refusal omits the destinations: %v", err)
	}
	if after := f.refs(t); !mapsEqual(before, after) || manifestOf(t, f.Dir).ID != "" {
		t.Error("the vault changed")
	}
}

func TestIdentityRefusal_RedactsCredentials(t *testing.T) {
	v := identityVault(t, "origin")
	plan := dryRun(t, v.Dir)
	// Repoint at a credentialed URL that is a local bare repo's file path with a
	// userinfo: use a file:// URL (no network) with user:secret.
	bare := v.Bares["origin"]
	gitRun(t, v.Dir, "config", "remote.origin.pushurl", "file://user:secret@localhost"+filepath.ToSlash(bare))
	msg := refusedRun(t, v, plan.Digest)
	if strings.Contains(msg, "secret") {
		t.Errorf("the refusal leaks the credential: %s", msg)
	}
}

// MUTATION: dropping the destination lines from the digest must turn the repoint
// check red. The same input is hashed with and without them.
func TestIdentityDigest_MutationDroppingDestinationsGoesRed(t *testing.T) {
	v := identityVault(t, "origin")
	plan := dryRun(t, v.Dir)
	first, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatal(err)
	}
	second := sameTipSecondBare(t, v)
	gitRun(t, v.Dir, "remote", "set-url", "origin", fileURL(second))
	moved, err := RemoteDestinations(v.Dir, []string{"origin"})
	if err != nil {
		t.Fatal(err)
	}
	tips := []string{"origin=" + v.head(t)}
	m, _ := os.ReadFile(filepath.Join(v.Dir, ".vibe-palace", "vault.toml"))
	p := &VaultIdentityPlan{Head: plan.Head, Name: "personal", Branch: plan.Branch}
	if identityDigest(p, m, tips, first, false) == identityDigest(p, m, tips, moved, false) {
		t.Fatal("a repointed remote with the same tip hashes the same: the destinations are not in the digest")
	}
}

// identityDigestV1ForTest is the vault-id/1 layout written out independently of
// identityDigest, so a rehearsal digest is pinned to the old bytes.
func identityDigestV1ForTest(plan *VaultIdentityPlan, manifest []byte, tips []string, rehearsal bool) string {
	h := sha256.New()
	fmt.Fprintf(h, "vault-id/1\nhead=%s\nname=%s\nbranch=%s\nrehearsal=%t\nmanifest=%x\n", plan.Head, plan.Name, plan.Branch, rehearsal, manifest)
	for _, t := range tips {
		fmt.Fprintf(h, "tip=%s\n", t)
	}
	return "v1:" + hex.EncodeToString(h.Sum(nil))[:16]
}

// The guard is wired into the real run: a destination that changes AFTER the
// plan is recomputed (here by a post-commit hook, which runs between the commit
// and the push) is caught before anything is pushed, and the run is rolled back.
func TestBackfillVaultIdentity_PrePushGuardCatchesARepointAfterThePlan(t *testing.T) {
	v := identityVault(t, "origin")
	other := initBareRemote(t)
	hook := "#!/bin/sh\ngit config remote.origin.pushurl '" + fileURL(other) + "'\n"
	hookPath := filepath.Join(v.Dir, ".git", "hooks", "post-commit")
	if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath, []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	plan := dryRun(t, v.Dir)
	before := takeDestSnap(t, v)
	_, err := BackfillVaultIdentity(v.Dir, VaultIdentityRequest{Name: "personal", Expect: plan.Digest})
	if err == nil {
		t.Fatal("the run went through although the destination changed after the plan")
	}
	for _, want := range []string{"remote origin", "its destination changed after the plan", "planned:", "now:", fileURL(other)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}
	if refs := gitRun(t, other, "for-each-ref"); refs != "" {
		t.Errorf("the repointed repo was published to: %s", refs)
	}
	after := takeDestSnap(t, v)
	if after.refs["origin"] != before.refs["origin"] || after.refs["HEAD"] != before.refs["HEAD"] || after.marker || after.manifest != before.manifest {
		t.Errorf("the run was not rolled back: before %+v after %+v", before, after)
	}
}

// A real transport failure keeps its own wording.
func TestPublishError_TransportWordingIsUnchanged(t *testing.T) {
	msg := (&PublishError{Kind: PublishTransport, Remote: "github", Commit: "0123456789abcdef", Rerun: "vp x --expect y"}).Error()
	for _, want := range []string{"remote github did not take 0123456", "it is still at the commit's parent", "is published elsewhere and is kept", "Re-run the same command: vp x --expect y"} {
		if !strings.Contains(msg, want) {
			t.Errorf("transport wording lacks %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "was not pushed to") {
		t.Errorf("transport wording picked up the guard's: %s", msg)
	}
}
