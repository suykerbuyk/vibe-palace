// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package archive

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// ADR-001 amendment 2026-12-21: claude-code joins the session-keyed layout. The
// core behaviours are the codex-raw ones, driven here against the real claude-code
// adapter; the in-place superset staging and the same-day cross-adapter refusal
// apply to both.

var claudePrior = []byte("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"one\"}}\n" +
	"{\"type\":\"assistant\",\"message\":{\"role\":\"assistant\",\"content\":\"two\"}}\n")

func claudeGrown() []byte {
	return append(append([]byte{}, claudePrior...), []byte("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"three\"}}\n")...)
}

func newClaudeEnv(t *testing.T) *kenv {
	e := newKenv(t)
	e.adapter = ClaudeCodeAdapterName
	return e
}

func TestClaudeCodeSessionKeyedAcrossDays(t *testing.T) {
	e := newClaudeEnv(t)
	first := e.mustCreate("c1", claudePrior, dayAt(0))
	again := e.mustCreate("c1", claudePrior, dayAt(3))
	if !again.Skipped || again.ManifestPath != first.ManifestPath {
		t.Fatalf("later-day unchanged: skipped=%v path=%s, want a Skip at %s", again.Skipped, again.ManifestPath, first.ManifestPath)
	}
	grown := e.mustCreate("c1", claudeGrown(), dayAt(5))
	if grown.ManifestPath != first.ManifestPath {
		t.Fatalf("grown replaced %s, want the first-day %s", grown.ManifestPath, first.ManifestPath)
	}
	if got := e.manifests(); len(got) != 1 {
		t.Fatalf("manifests = %v, want one", got)
	}
	if baks := e.withSuffix(".bak"); len(baks) != 0 {
		t.Fatalf("a proven superset left backups: %v", baks)
	}
	e.verify(grown)
	if got := decompressed(t, grown.ArchivePath); !bytes.Equal(got, claudeGrown()) {
		t.Fatal("the replaced archive does not hold the grown source")
	}
	entry, err := ResolveEntry(e.vault, "demo", "c1")
	if err != nil || entry.ManifestPath != first.ManifestPath {
		t.Fatalf("ResolveEntry = %v, %v", entry, err)
	}
}

func TestClaudeCodeNonSupersetKeepsThePriorBytes(t *testing.T) {
	e := newClaudeEnv(t)
	first := e.mustCreate("c1", claudeGrown(), dayAt(0))
	priorBlob, err := os.ReadFile(first.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	// A compaction-style rewrite: shorter, and not a prefix-extension.
	rewritten := []byte("{\"type\":\"summary\",\"summary\":\"compacted\"}\n")
	r := e.mustCreate("c1", rewritten, dayAt(2))
	if r.ManifestPath != first.ManifestPath {
		t.Fatalf("rewrite went to %s, want %s", r.ManifestPath, first.ManifestPath)
	}
	baks := e.withSuffix(".jsonl.zst." + sha12(priorBlob) + ".bak")
	if len(baks) != 1 {
		t.Fatalf("blob backups = %v, want the content-named backup of the prior blob", e.withSuffix(".bak"))
	}
	e.verify(r)
}

// Chair ruling 1: the proven-superset arm stages the new blob and checks source
// stability BEFORE touching the live pair. A source that changes during
// compression must leave the prior blob and manifest byte-for-byte unchanged.
// It must fail on code that compresses onto the live blob first.
func TestSupersetReplaceRefusalLeavesTheLivePairUntouched(t *testing.T) {
	for _, adapter := range []string{CodexRawAdapterName, ClaudeCodeAdapterName} {
		t.Run(adapter, func(t *testing.T) {
			e := newKenv(t)
			e.adapter = adapter
			e.mustCreate("s1", prior, dayAt(0))
			before := e.snapshot()
			setSeam(t, &afterStageStableHook, func() {
				afterStageStableHook = nil
				f, err := os.OpenFile(e.src, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Error(err)
					return
				}
				f.WriteString("late\n")
				f.Close()
			})
			if _, err := e.create("s1", grown(), dayAt(0)); err == nil || !strings.Contains(err.Error(), "source changed") {
				t.Fatalf("err = %v, want the source-changed refusal", err)
			}
			e.wantSnapshot(before)
			// Clarification: a successful superset replace keeps no prior-blob backup.
			r := e.mustCreate("s1", grown(), dayAt(0))
			if baks := e.withSuffix(".bak"); len(baks) != 0 {
				t.Fatalf("a successful superset replace left backups: %v", baks)
			}
			e.verify(r)
		})
	}
}

// Chair ruling 2: archive filenames carry no adapter, so a same-day capture by
// another adapter of the same session id lands on the same path. It is refused
// before anything is written, in both directions.
func TestSameDayCrossAdapterCollisionRefusesAndWritesNothing(t *testing.T) {
	for _, tc := range []struct{ first, second string }{
		{InlineAdapterName, ClaudeCodeAdapterName},
		{ClaudeCodeAdapterName, InlineAdapterName},
		{CodexRawAdapterName, ClaudeCodeAdapterName},
	} {
		t.Run(tc.first+"-then-"+tc.second, func(t *testing.T) {
			e := newKenv(t)
			inline := func(o *CreateOptions) {
				if o.Adapter == InlineAdapterName {
					o.SourcePath, o.SourceContent = "", claudePrior
				}
			}
			e.adapter = tc.first
			if err := os.WriteFile(e.src, claudePrior, 0o600); err != nil {
				t.Fatal(err)
			}
			e.mustCreate("shared", claudePrior, dayAt(0), inline)
			before := e.snapshot()
			e.adapter = tc.second
			_, err := e.create("shared", claudeGrown(), dayAt(0), inline)
			if err == nil || !strings.Contains(err.Error(), "refusing to replace another adapter's archive") {
				t.Fatalf("err = %v, want the cross-adapter refusal", err)
			}
			e.wantSnapshot(before)
		})
	}
}

// Chair ruling 3: the hook takes the manifest lock non-blocking. A capture that
// finds the lock held refuses WITHOUT mutating anything, and the next capture
// succeeds. Best-effort under contention: a loser is not retried here.
func TestNonBlockingContentionLoserRefusesWithoutMutating(t *testing.T) {
	e := newClaudeEnv(t)
	first := e.mustCreate("c1", claudePrior, dayAt(0))
	before := e.snapshot()
	release, err := lockManifest(e.vault, first.ManifestPath, LockNonBlocking)
	if err != nil {
		t.Fatal(err)
	}
	_, cerr := e.create("c1", claudeGrown(), dayAt(1))
	if cerr == nil {
		release()
		t.Fatal("a capture under a held lock succeeded; want a refusal")
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	e.wantSnapshot(before)
	r := e.mustCreate("c1", claudeGrown(), dayAt(1))
	if r.ManifestPath != first.ManifestPath || len(e.manifests()) != 1 {
		t.Fatalf("the follow-up capture wrote %s (manifests %v)", r.ManifestPath, e.manifests())
	}
	e.verify(r)
}
