// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	vpctx "github.com/suykerbuyk/vibe-palace/internal/context"
	"github.com/suykerbuyk/vibe-palace/internal/ingest"
	"github.com/suykerbuyk/vibe-palace/internal/mcp"
	"github.com/suykerbuyk/vibe-palace/internal/search"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
)

// plentyFreeSpace reports free space far above any reserve, independent of the
// host (the same figures as internal/ingest's plentyFree and cmd/vp's
// plentyFreeSpace). Every vp_refresh_index dry run in this package injects it
// through dryRunTool, so no test reads the host's statfs.
type plentyFreeSpace struct{}

func (plentyFreeSpace) Free(string) (ingest.FreeSpace, error) {
	return ingest.FreeSpace{Bytes: 100 << 30, Inodes: 100_000_000, HasInodes: true}, nil
}

// countingFreeSpace reports a fixed figure and counts its reads, so a test can
// prove the dry run consulted the seam at all, whatever the host has free.
type countingFreeSpace struct {
	mu    sync.Mutex
	free  ingest.FreeSpace
	calls int
}

func (r *countingFreeSpace) Free(string) (ingest.FreeSpace, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.free, nil
}

func (r *countingFreeSpace) Calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// lowInodes is far below the 500k-inode reserve with plenty of bytes, so only
// the inode branch can refuse. HasInodes is REQUIRED: without it the watchdog
// skips the inode check and the reader could never refuse.
func lowInodes() *countingFreeSpace {
	return &countingFreeSpace{free: ingest.FreeSpace{Bytes: 100 << 30, Inodes: 10, HasInodes: true}}
}

// dryRunTool builds vp_refresh_index with the plenty reader ALWAYS injected:
// the helper every in-package dry-run test goes through, so none reads the
// host's free space.
func dryRunTool(t *testing.T, eng *search.Engine, vault *storage.Vault, rec *recLauncher, project string) map[string]any {
	t.Helper()
	tool := RefreshIndexTool(eng, vault, rec.launch, WithFreeSpace(plentyFreeSpace{}))
	return callDryRun(t, tool.Handler, project)
}

func callDryRun(t *testing.T, h mcp.HandlerFunc, project string) map[string]any {
	t.Helper()
	params, _ := json.Marshal(refreshIndexParams{Project: project, DryRun: true})
	res, err := h(context.Background(), params)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok || m["dry_run"] != true {
		t.Fatalf("result = %v, want a dry-run report", res)
	}
	return m
}

// assertLowSpaceRefusal checks a dry run read the low-inode reader and
// reported the reserve refusal it implies, launching nothing.
func assertLowSpaceRefusal(t *testing.T, m map[string]any, fake *countingFreeSpace, rec *recLauncher) {
	t.Helper()
	if fake.Calls() == 0 {
		t.Fatal("the dry run never read the injected free-space reader (it read the host's)")
	}
	ref, _ := m["refusal"].(string)
	if !strings.Contains(ref, "free-space reserve would be crossed") {
		t.Fatalf("refusal = %v, want the reserve refusal", m["refusal"])
	}
	if got := m["free_inodes"]; got != uint64(10) {
		t.Fatalf("free_inodes = %v (%T), want uint64(10) from the injected reader", got, got)
	}
	if rec.count() != 0 {
		t.Fatalf("dry run launched %d rebuilds, want 0", rec.count())
	}
}

// TestRefreshIndexDryRunRefusesThroughTheFreeSpaceSeam: a reader reporting 10
// free inodes makes the dry run report the reserve refusal with that figure,
// on any host.
//
// Mutation (M1): drop FreeSpace from the RebuildOptions literal in
// refreshIndexHandler — Calls() == 0.
func TestRefreshIndexDryRunRefusesThroughTheFreeSpaceSeam(t *testing.T) {
	const project = "fs-proj"
	vault, eng := archivedProjectFixture(t, project, `{"type":"user","text":"z"}`+"\n")
	rec := &recLauncher{}
	fake := lowInodes()
	tool := RefreshIndexTool(eng, vault, rec.launch, WithFreeSpace(fake))
	assertLowSpaceRefusal(t, callDryRun(t, tool.Handler, project), fake, rec)
}

// TestRefreshIndexDryRunRefusesThroughRegisterAll: the same, with the reader
// handed to RegisterAll and the call driven through tools/call — the route the
// integration harness (internal/testinfra) takes.
//
// Mutation (M2): have RegisterAll not pass WithFreeSpace(o.freeSpace) to
// RefreshIndexTool — Calls() == 0.
func TestRefreshIndexDryRunRefusesThroughRegisterAll(t *testing.T) {
	const project = "fs-reg-proj"
	vault, eng := archivedProjectFixture(t, project, `{"type":"user","text":"z"}`+"\n")
	if err := surface.WriteFormat(vault.Root, surface.RequiredDataFormat); err != nil {
		t.Fatalf("stamp format: %v", err)
	}
	rec := &recLauncher{}
	fake := lowInodes()
	srv := mcp.NewServer(vault)
	snap, err := storage.BuildProjectVaultSnapshot(context.Background())
	if err != nil {
		t.Fatalf("build project-vault snapshot: %v", err)
	}
	srv.SetProjectVaultSnapshot(snap)
	RegisterAll(srv.Registry(), vpctx.NewResolver(vault.Root), vault, eng,
		WithLaunch(rec.launch), WithFreeSpace(fake))

	text, isErr := callTool(t, srv, "vp_refresh_index", map[string]any{"project": project, "dry_run": true})
	if isErr {
		t.Fatalf("dry run errored: %s", text)
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode %q: %v", text, err)
	}
	if fake.Calls() == 0 {
		t.Fatal("the dry run never read the reader handed to RegisterAll (it read the host's)")
	}
	ref, _ := m["refusal"].(string)
	if !strings.Contains(ref, "free-space reserve would be crossed") {
		t.Fatalf("refusal = %v, want the reserve refusal", m["refusal"])
	}
	if got := m["free_inodes"]; got != json.Number("10") {
		t.Fatalf("free_inodes = %v, want 10 from the injected reader", got)
	}
	if rec.count() != 0 {
		t.Fatalf("dry run launched %d rebuilds, want 0", rec.count())
	}
}

// TestRefreshIndexDryRunIsAdmittedUnderThePlentyReader: through dryRunTool the
// report carries no refusal and exactly the plenty figure — host-independent.
func TestRefreshIndexDryRunIsAdmittedUnderThePlentyReader(t *testing.T) {
	const project = "fs-plenty"
	vault, eng := archivedProjectFixture(t, project, `{"type":"user","text":"z"}`+"\n")
	m := dryRunTool(t, eng, vault, &recLauncher{}, project)
	if _, ok := m["refusal"]; ok {
		t.Fatalf("refusal = %v under the plenty reader", m["refusal"])
	}
	if got := m["free_inodes"]; got != uint64(100_000_000) {
		t.Fatalf("free_inodes = %v (%T), want the plenty figure", got, got)
	}
}

// TestTheProductionFreeSpaceReaderIsThePlatformDefault: options that never
// name WithFreeSpace — what production passes — resolve to a nil reader,
// which ingest turns into its platform statfs reader.
//
// Mutation: give resolveRegisterOptions (or registerOptions' construction) a
// non-nil default reader.
func TestTheProductionFreeSpaceReaderIsThePlatformDefault(t *testing.T) {
	if r := resolveRegisterOptions().freeSpace; r != nil {
		t.Fatalf("zero options resolve freeSpace = %T, want nil (the platform reader)", r)
	}
	if r := resolveRegisterOptions(WithConfig(storage.Config{}), WithLaunch(nil), WithRequireExplicitProject()).freeSpace; r != nil {
		t.Fatalf("options without WithFreeSpace resolve freeSpace = %T, want nil", r)
	}
}
