// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package archive

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// ADR-001 amendment 2026-12-16: a session-keyed adapter (codex-raw) keeps ONE live
// archive per session across calendar days. These tests drive archive.Create with
// the codex-raw adapter and CreateOptions.Now to place captures on different days.

var errSimulatedCrash = errors.New("simulated crash")

type kenv struct {
	t     *testing.T
	vault string
	src   string
	dir   string // transcripts dir
	// adapter names the adapter create drives; empty means codex-raw.
	adapter string
}

func newKenv(t *testing.T) *kenv {
	t.Helper()
	tmp := t.TempDir()
	vault := filepath.Join(tmp, "vault")
	testutil.InitProject(t, vault, "demo")
	return &kenv{t: t, vault: vault, src: filepath.Join(tmp, "source.jsonl"),
		dir: filepath.Join(vault, "Projects", "demo", "transcripts")}
}

// dayAt returns noon, process-local, n days after a fixed base, so the archive
// stem (storage.CalendarDay) is unambiguous.
func dayAt(n int) time.Time { return time.Date(2026, 12, 10+n, 12, 0, 0, 0, time.Local) }

func (e *kenv) create(session string, content []byte, now time.Time, mods ...func(*CreateOptions)) (*CreateResult, error) {
	e.t.Helper()
	if err := os.WriteFile(e.src, content, 0o600); err != nil {
		e.t.Fatal(err)
	}
	adapter := e.adapter
	if adapter == "" {
		adapter = CodexRawAdapterName
	}
	o := CreateOptions{Adapter: adapter, SessionID: session, SourcePath: e.src,
		VaultRoot: e.vault, ProjectSlug: "demo", LockPosture: LockNonBlocking, Now: now}
	for _, m := range mods {
		m(&o)
	}
	return Create(o)
}

func (e *kenv) mustCreate(session string, content []byte, now time.Time, mods ...func(*CreateOptions)) *CreateResult {
	e.t.Helper()
	r, err := e.create(session, content, now, mods...)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// manifests lists the live *.manifest.json base names for the project.
func (e *kenv) manifests() []string {
	e.t.Helper()
	ents, err := os.ReadDir(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, de := range ents {
		if strings.HasSuffix(de.Name(), ".manifest.json") {
			out = append(out, de.Name())
		}
	}
	return out
}

// withSuffix lists transcripts-dir names ending in suffix.
func (e *kenv) withSuffix(suffix string) []string {
	e.t.Helper()
	ents, err := os.ReadDir(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, de := range ents {
		if strings.HasSuffix(de.Name(), suffix) {
			out = append(out, de.Name())
		}
	}
	return out
}

// snapshot is every path under the vault with its bytes, excluding the
// host-local lock sidecars (.vp-locks/, gitignored and never synced): a refused
// capture may open a lock sidecar that an earlier capture already created.
func (e *kenv) snapshot() map[string]string {
	e.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(e.vault, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(e.vault, p)
		if d.IsDir() {
			if rel == ".vp-locks" {
				return filepath.SkipDir
			}
			out[rel+"/"] = ""
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *kenv) wantSnapshot(before map[string]string) {
	e.t.Helper()
	after := e.snapshot()
	var diffs []string
	for k, v := range before {
		if av, ok := after[k]; !ok {
			diffs = append(diffs, "removed "+k)
		} else if av != v {
			diffs = append(diffs, "changed "+k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			diffs = append(diffs, "added "+k)
		}
	}
	sort.Strings(diffs)
	if len(diffs) > 0 {
		e.t.Fatalf("the vault tree changed: %v", diffs)
	}
}

func decompressed(t *testing.T, archivePath string) []byte {
	t.Helper()
	var b bytes.Buffer
	if _, err := Extract(archivePath, &b); err != nil {
		t.Fatalf("extract %s: %v", archivePath, err)
	}
	return b.Bytes()
}

func sha12(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:])[:12] }
func shaFull(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (e *kenv) verify(r *CreateResult) {
	e.t.Helper()
	m, err := ReadManifest(r.ManifestPath)
	if err != nil {
		e.t.Fatal(err)
	}
	if res := VerifyWithOptions(&Entry{ManifestPath: r.ManifestPath, ArchivePath: r.ArchivePath, Manifest: m}, VerifyOptions{}); !res.OK {
		e.t.Fatalf("Verify: %v", res.Problems)
	}
}

func setSeam[T any](t *testing.T, seam *T, v T) {
	t.Helper()
	old := *seam
	*seam = v
	t.Cleanup(func() { *seam = old })
}

var prior = []byte("{\"codex_record\":\"one\"}\n{\"codex_record\":\"two\"}\n")

func grown() []byte {
	return append(append([]byte{}, prior...), []byte("{\"codex_record\":\"three\"}\n")...)
}

// T1
func TestSessionKeyedSameDayUnchangedSkips(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	second := e.mustCreate("thr_a", prior, dayAt(0))
	if !second.Skipped || second.ManifestPath != first.ManifestPath {
		t.Fatalf("same-day unchanged: skipped=%v path=%s want %s", second.Skipped, second.ManifestPath, first.ManifestPath)
	}
}

// T2
func TestSessionKeyedSameDayGrownSupersetReplacesInPlaceWithNoBak(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	second := e.mustCreate("thr_a", grown(), dayAt(0))
	if second.Skipped || second.ManifestPath != first.ManifestPath {
		t.Fatalf("grown: skipped=%v path=%s", second.Skipped, second.ManifestPath)
	}
	if got := e.withSuffix(".bak"); len(got) != 0 {
		t.Fatalf("a proven superset left backups: %v", got)
	}
	if !bytes.Equal(decompressed(t, second.ArchivePath), grown()) {
		t.Fatal("the blob does not hold the grown bytes")
	}
	e.verify(second)
	if n := len(e.manifests()); n != 1 {
		t.Fatalf("%d manifests, want 1", n)
	}
}

// T3 (failing first on d2421fc: a later day wrote a second archive)
func TestSessionKeyedLaterDayUnchangedSkipsAndKeepsOneArchive(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	later := e.mustCreate("thr_a", prior, dayAt(3))
	if !later.Skipped || later.ManifestPath != first.ManifestPath {
		t.Fatalf("later-day unchanged: skipped=%v path=%s want %s", later.Skipped, later.ManifestPath, first.ManifestPath)
	}
	if got := e.manifests(); len(got) != 1 || !strings.HasPrefix(got[0], "2026-12-10-") {
		t.Fatalf("manifests = %v, want the single first-day archive", got)
	}
	if got := e.withSuffix(".jsonl.zst"); len(got) != 1 {
		t.Fatalf("blobs = %v, want 1", got)
	}
}

// T4
func TestSessionKeyedLaterDayGrownReplacesTheFirstDayArchive(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	later := e.mustCreate("thr_a", grown(), dayAt(3))
	if later.Skipped || later.ManifestPath != first.ManifestPath {
		t.Fatalf("later-day grown: skipped=%v path=%s", later.Skipped, later.ManifestPath)
	}
	m, _ := ReadManifest(later.ManifestPath)
	if m.SourceSHA256 != shaFull(grown()) || m.CapturedAt == first.Manifest.CapturedAt {
		t.Fatalf("manifest sha=%s captured_at=%s (first %s)", m.SourceSHA256, m.CapturedAt, first.Manifest.CapturedAt)
	}
	e.verify(later)
	if got := e.withSuffix(".bak"); len(got) != 0 {
		t.Fatalf("backups: %v", got)
	}
}

// T5
func TestSessionKeyedReadersResolveExactlyOneLiveEntry(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	for _, step := range []struct {
		name    string
		content []byte
		day     int
	}{{"later-day skip", prior, 2}, {"later-day growth", grown(), 4}} {
		r := e.mustCreate("thr_a", step.content, dayAt(step.day))
		entries, err := ListEntries(e.vault, "demo")
		if err != nil || len(entries) != 1 {
			t.Fatalf("%s: %d entries (%v), want 1", step.name, len(entries), err)
		}
		got, err := ResolveEntry(e.vault, "demo", "thr_a")
		if err != nil || got.ManifestPath != first.ManifestPath || got.ManifestPath != r.ManifestPath {
			t.Fatalf("%s: ResolveEntry = %v (%v), want %s", step.name, got, err, first.ManifestPath)
		}
		if _, err := os.Stat(r.ManifestPath); err != nil {
			t.Fatalf("%s: the path a receipt would record does not exist: %v", step.name, err)
		}
	}
}

// seedLegacy writes a day-named pair the way the pre-amendment Create did.
func (e *kenv) seedLegacy(t *testing.T, session string, content []byte, day time.Time) (manifestPath string) {
	t.Helper()
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stem := filepath.Join(e.dir, day.Format("2006-01-02")+"-"+session)
	if err := os.WriteFile(e.src, content, 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := compressFileContext(context.Background(), e.vault, e.src, stem+".jsonl.zst", DefaultMaxArchiveBytes)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{SchemaVersion: ManifestSchemaVersion, Adapter: CodexRawAdapterName, AdapterVersion: CodexRawAdapterVersion,
		SessionID: session, SourceSHA256: shaFull(content), SourceBytes: int64(len(content)), CompressedBytes: n,
		ProjectSlug: "demo", CapturedAt: day.UTC().Format(time.RFC3339)}
	if err := WriteManifest(e.vault, stem+".manifest.json", m); err != nil {
		t.Fatal(err)
	}
	return stem + ".manifest.json"
}

// T6
func TestSessionKeyedLegacyDayNamedArchivesStillRead(t *testing.T) {
	e := newKenv(t)
	older := e.seedLegacy(t, "thr_a", prior, dayAt(0))
	newer := e.seedLegacy(t, "thr_a", prior, dayAt(1)) // same sha: the legacy duplicate
	olderBytes, _ := os.ReadFile(older)
	if got, err := ListEntries(e.vault, "demo"); err != nil || len(got) != 2 {
		t.Fatalf("ListEntries = %d (%v), want both legacy archives", len(got), err)
	}
	if got, err := ResolveEntry(e.vault, "demo", "thr_a"); err != nil || got.ManifestPath != newer {
		t.Fatalf("ResolveEntry = %v (%v), want the newest legacy manifest", got, err)
	}
	skip := e.mustCreate("thr_a", prior, dayAt(5))
	if !skip.Skipped || skip.ManifestPath != newer {
		t.Fatalf("equal sha against the newest legacy: skipped=%v path=%s want %s", skip.Skipped, skip.ManifestPath, newer)
	}
	grow := e.mustCreate("thr_a", grown(), dayAt(5))
	if grow.Skipped || grow.ManifestPath != newer {
		t.Fatalf("growth replaced %s, want the newest legacy %s", grow.ManifestPath, newer)
	}
	if now, _ := os.ReadFile(older); !bytes.Equal(now, olderBytes) {
		t.Fatal("the older legacy manifest was touched")
	}
	if got := e.manifests(); len(got) != 2 {
		t.Fatalf("manifests = %v, want the two legacy names and no third", got)
	}
}

// T7 (amended 2026-12-21): the session-keyed layout covers codex-raw and
// claude-code; inline and zed keep the day-named layout.
func TestSessionKeyedScopeIsCodexRawAndClaudeCodeOnly(t *testing.T) {
	for _, tc := range []struct {
		adapter string
		want    int
	}{
		{CodexRawAdapterName, 1},
		{ClaudeCodeAdapterName, 1},
		{InlineAdapterName, 2},
	} {
		t.Run(tc.adapter, func(t *testing.T) {
			tmp := t.TempDir()
			vault := filepath.Join(tmp, "vault")
			testutil.InitProject(t, vault, "demo")
			src, _, _ := writeSource(t, tmp)
			content, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			for i, day := range []int{0, 3} {
				o := CreateOptions{Adapter: tc.adapter, SessionID: "scope-1", SourcePath: src,
					VaultRoot: vault, ProjectSlug: "demo", Now: dayAt(day), LockPosture: LockNonBlocking}
				if tc.adapter == InlineAdapterName {
					o.SourcePath, o.SourceContent = "", content
				}
				if _, err := Create(o); err != nil {
					t.Fatalf("capture %d: %v", i, err)
				}
			}
			entries, err := ListEntries(vault, "demo")
			if err != nil || len(entries) != tc.want {
				t.Fatalf("%s later-day unchanged wrote %d archives (%v), want %d", tc.adapter, len(entries), err, tc.want)
			}
		})
	}
	// The interface itself, including zed (whose source is synthesised from a thread
	// database, so its behaviour is pinned here rather than by a capture).
	for name, want := range map[string]bool{CodexRawAdapterName: true, ClaudeCodeAdapterName: true, InlineAdapterName: false, ZedAdapterName: false} {
		a, err := LookupAdapter(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := sessionKeyed(a); got != want {
			t.Errorf("sessionKeyed(%s) = %v, want %v", name, got, want)
		}
	}
}

// T8: a signed prior always takes the backup arm.
func TestSessionKeyedSignedPriorKeepsTheBackupArm(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	priorBlob := mustRead(t, first.ArchivePath)
	if err := os.WriteFile(SignaturePath(first.ManifestPath), []byte("sig"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := e.mustCreate("thr_a", grown(), dayAt(0)) // a proven superset, but signed
	if got := e.withSuffix(".sig.bak"); len(got) != 1 {
		t.Fatalf("signature backups = %v, want 1", got)
	}
	if _, err := os.Stat(SignaturePath(r.ManifestPath)); err == nil {
		t.Fatal("a stale signature sits beside the new manifest")
	}
	if got := e.withSuffix(".jsonl.zst." + sha12(priorBlob) + ".bak"); len(got) != 1 {
		t.Fatalf("blob backups = %v, want 1", got)
	}
	if got := e.withSuffix(".manifest.json." + shortHash(first.Manifest.SourceSHA256) + ".bak"); len(got) != 1 {
		t.Fatalf("manifest backups = %v, want 1", got)
	}
	e.verify(r)
}

// T9: the prior back-link is carried forward on both arms; a caller value wins.
func TestSessionKeyedBackLinkCarriedForward(t *testing.T) {
	for _, tc := range []struct {
		name string
		next []byte
	}{{"superset arm", grown()}, {"backup arm", []byte("{\"codex_record\":\"rewritten\"}\n")}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newKenv(t)
			first := e.mustCreate("thr_a", prior, dayAt(0))
			if err := LinkSessionNote(e.vault, first.ManifestPath, "Projects/demo/sessions/n.md"); err != nil {
				t.Fatal(err)
			}
			r := e.mustCreate("thr_a", tc.next, dayAt(2))
			if r.Manifest.VaultRelSessionNote != "Projects/demo/sessions/n.md" {
				t.Fatalf("back-link = %q, want it carried forward", r.Manifest.VaultRelSessionNote)
			}
			r2 := e.mustCreate("thr_a", append(append([]byte{}, tc.next...), []byte("{\"x\":1}\n")...), dayAt(2),
				func(o *CreateOptions) { o.VaultRelSessionNote = "Projects/demo/sessions/other.md" })
			if r2.Manifest.VaultRelSessionNote != "Projects/demo/sessions/other.md" {
				t.Fatalf("a non-empty caller value must win, got %q", r2.Manifest.VaultRelSessionNote)
			}
		})
	}
}

// T10: a competing writer for the OTHER day lands between the lookup and the lock.
func TestSessionKeyedCrossDayRaceConvergesOnOneManifest(t *testing.T) {
	e := newKenv(t)
	setSeam(t, &beforeLockHook, func() {
		beforeLockHook = nil
		// A competing capture of the same brand-new session, a day later.
		if _, err := e.create("thr_race", prior, dayAt(1)); err != nil {
			t.Errorf("competing create: %v", err)
		}
	})
	r := e.mustCreate("thr_race", prior, dayAt(0))
	if got := e.manifests(); len(got) != 1 {
		t.Fatalf("manifests = %v, want one (the re-lookup under the lock must retarget)", got)
	}
	if !r.Skipped {
		t.Fatalf("the loser must find the winner's archive and Skip, got skipped=%v path=%s", r.Skipped, r.ManifestPath)
	}
}

// T11
func TestSessionKeyedSessionIDSuffixIsExact(t *testing.T) {
	e := newKenv(t)
	e.mustCreate("x-abc", prior, dayAt(0))
	r := e.mustCreate("abc", prior, dayAt(2))
	if r.Skipped {
		t.Fatal("session abc matched session x-abc")
	}
	if got := e.manifests(); len(got) != 2 {
		t.Fatalf("manifests = %v, want one per session", got)
	}
	if m, err := findSessionManifest(e.dir, CodexRawAdapterName, "abc"); err != nil || m == nil || m.m.SessionID != "abc" {
		t.Fatalf("lookup for abc returned %v", m)
	}
}

// T12: the crash window of the superset arm (blob replaced, manifest not yet): a
// re-run converges with no backup.
func TestSessionKeyedSupersetCrashWindowSelfHeals(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	// The crashed state: the blob already holds the grown bytes, the manifest still names the prior ones.
	if err := os.WriteFile(e.src, grown(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := compressFileContext(context.Background(), e.vault, e.src, first.ArchivePath, DefaultMaxArchiveBytes); err != nil {
		t.Fatal(err)
	}
	r := e.mustCreate("thr_a", grown(), dayAt(0))
	e.verify(r)
	if got := e.withSuffix(".bak"); len(got) != 0 {
		t.Fatalf("the superset self-heal left backups: %v", got)
	}
}

// the changed-source cases that are NOT a proven superset
var notSuperset = []struct {
	name string
	next []byte
}{
	{"shrunk", prior[:len(prior)-5]},
	{"same-length rewrite", append(append([]byte{}, prior[:len(prior)-2]...), 'X', '\n')},
	{"longer but not a prefix", append(append(append([]byte{}, prior[:len(prior)-2]...), 'X', '\n'), []byte("{\"more\":1}\n")...)},
}

// T14-T16: each non-superset takes the backup arm; every .bak names bytes that exist.
func TestSessionKeyedNonSupersetTakesTheBackupArm(t *testing.T) {
	for _, tc := range notSuperset {
		t.Run(tc.name, func(t *testing.T) {
			e := newKenv(t)
			first := e.mustCreate("thr_a", prior, dayAt(0))
			priorBlob := mustRead(t, first.ArchivePath)
			priorManifest := mustRead(t, first.ManifestPath)
			r := e.mustCreate("thr_a", tc.next, dayAt(0))
			if r.Skipped || r.ManifestPath != first.ManifestPath {
				t.Fatalf("skipped=%v path=%s", r.Skipped, r.ManifestPath)
			}
			blobBak := first.ArchivePath + "." + sha12(priorBlob) + ".bak"
			if got := mustRead(t, blobBak); !bytes.Equal(got, priorBlob) {
				t.Fatal("the blob backup does not hold the prior blob's bytes")
			}
			if !bytes.Equal(decompressed(t, blobBak), prior) {
				t.Fatal("the blob backup does not decompress to the prior transcript")
			}
			manBak := first.ManifestPath + "." + sha12(priorManifest) + ".bak"
			if got := mustRead(t, manBak); !bytes.Equal(got, priorManifest) {
				t.Fatal("the manifest backup does not hold the prior manifest")
			}
			if !bytes.Equal(decompressed(t, r.ArchivePath), tc.next) {
				t.Fatal("the live blob does not hold the new bytes")
			}
			e.verify(r)
			// the restored pair verifies
			restored := &Entry{ManifestPath: manBak, ArchivePath: blobBak}
			pm, _ := ReadManifest(manBak)
			restored.Manifest = pm
			if res := VerifyWithOptions(restored, VerifyOptions{}); !res.OK {
				t.Fatalf("the preserved pair does not verify: %v", res.Problems)
			}
			if got := e.withSuffix(".new"); len(got) != 0 {
				t.Fatalf("disposable files left behind: %v", got)
			}
		})
	}
}

func errHook(err error) func() error { return func() error { return err } }

// T17: crash ordering. After each step the data is intact or recoverable, no
// backup is rewritten with different bytes, and a re-run converges.
func TestSessionKeyedBackupArmCrashOrdering(t *testing.T) {
	next := notSuperset[0].next
	for _, point := range []string{"stage", "blob-preserved", "manifest-copied", "installed"} {
		t.Run(point, func(t *testing.T) {
			e := newKenv(t)
			first := e.mustCreate("thr_a", prior, dayAt(0))
			priorBlob := mustRead(t, first.ArchivePath)
			before := e.snapshot()
			switch point {
			case "stage":
				setSeam(t, &afterStageHook, errHook(errSimulatedCrash))
			case "blob-preserved":
				setSeam(t, &afterBlobPreservedHook, errHook(errSimulatedCrash))
			case "manifest-copied":
				setSeam(t, &afterManifestCopyHook, errHook(errSimulatedCrash))
			case "installed":
				setSeam(t, &afterInstallHook, errHook(errSimulatedCrash))
			}
			if _, err := e.create("thr_a", next, dayAt(0)); !errors.Is(err, errSimulatedCrash) {
				t.Fatalf("err = %v, want the simulated crash", err)
			}
			if got := e.withSuffix(".new"); len(got) != 0 {
				t.Fatalf("disposable files survived the failure: %v", got)
			}
			blobBak := first.ArchivePath + "." + sha12(priorBlob) + ".bak"
			switch point {
			case "stage":
				e.wantSnapshot(before)
			case "blob-preserved", "manifest-copied":
				if !bytes.Equal(mustRead(t, first.ArchivePath), priorBlob) {
					t.Fatal("the live blob changed before the install")
				}
				if !bytes.Equal(mustRead(t, blobBak), priorBlob) {
					t.Fatal("the blob backup is missing or wrong")
				}
				e.verify(first)
			case "installed":
				if !bytes.Equal(mustRead(t, blobBak), priorBlob) {
					t.Fatal("the prior blob is not preserved after the install")
				}
			}
			setSeam(t, &afterStageHook, nil)
			setSeam(t, &afterBlobPreservedHook, nil)
			setSeam(t, &afterManifestCopyHook, nil)
			setSeam(t, &afterInstallHook, nil)
			var bakBefore []byte
			if point != "stage" {
				bakBefore = mustRead(t, blobBak)
			}
			r := e.mustCreate("thr_a", next, dayAt(0))
			e.verify(r)
			if point != "stage" && !bytes.Equal(mustRead(t, blobBak), bakBefore) {
				t.Fatal("a re-run rewrote an existing content-named backup")
			}
			for _, name := range e.withSuffix(".bak") {
				if !strings.Contains(name, ".jsonl.zst.") {
					continue
				}
				digest := strings.TrimSuffix(name[strings.LastIndex(name, ".jsonl.zst.")+len(".jsonl.zst."):], ".bak")
				if got := shaFull(mustRead(t, filepath.Join(e.dir, name))); !strings.HasPrefix(got, digest) {
					t.Fatalf("backup %s does not hold bytes that hash to its name", name)
				}
			}
		})
	}
}

// T18: a live blob that is NOT what its manifest names, with the same size.
func TestSessionKeyedBlobBackupIsNamedByTheFilesOwnBytes(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	other := mustRead(t, first.ArchivePath)
	other[len(other)-1] ^= 0xff // same size, different bytes
	if err := os.WriteFile(first.ArchivePath, other, 0o644); err != nil {
		t.Fatal(err)
	}
	e.mustCreate("thr_a", notSuperset[1].next, dayAt(0))
	want := first.ArchivePath + "." + sha12(other) + ".bak"
	if !bytes.Equal(mustRead(t, want), other) {
		t.Fatalf("the blob backup is not named by the sha256 of the live file's own bytes (%s)", filepath.Base(want))
	}
	manifestName := first.ArchivePath + "." + shortHash(first.Manifest.SourceSHA256) + ".bak"
	if _, err := os.Stat(manifestName); err == nil {
		t.Fatal("a blob backup carries the manifest's claimed sha, which the file does not hold")
	}
}

// T19: the proof comes from the one pass that already hashes the source.
func TestHashSourceProofIsOnePassAndCorrect(t *testing.T) {
	dir := t.TempDir()
	long := bytes.Repeat([]byte("line\n"), 100000) // past one 128 KiB read
	p := filepath.Join(dir, "s")
	if err := os.WriteFile(p, long, 0o600); err != nil {
		t.Fatal(err)
	}
	passes := 0
	setSeam(t, &sourcePassHook, func(string) { passes++ })
	full, size, prefix, err := hashSourceProof(context.Background(), p, int64(len(long)-7))
	if err != nil || passes != 1 {
		t.Fatalf("err=%v passes=%d, want one pass", err, passes)
	}
	hf, hn, _ := HashSource(context.Background(), p)
	if full != hf || size != hn || full != shaFull(long) || prefix != shaFull(long[:len(long)-7]) {
		t.Fatal("full digest, size or prefix digest wrong")
	}
	if _, _, pre, _ := hashSourceProof(context.Background(), p, int64(len(long)+10)); pre != shaFull(long) {
		t.Fatal("a source shorter than the prefix must hash whole")
	}
	if _, _, pre, _ := hashSourceProof(context.Background(), p, 0); pre != shaFull(nil) {
		t.Fatal("a zero-length prefix must be the empty digest")
	}
	if _, _, pre, _ := hashSourceProof(context.Background(), p, -1); pre != "" {
		t.Fatal("no prefix was asked for")
	}
	// Create adds exactly the stability re-hash on a proven-superset replace.
	e := newKenv(t)
	e.mustCreate("thr_a", prior, dayAt(0))
	passes = 0
	e.mustCreate("thr_a", grown(), dayAt(0))
	if passes != 2 {
		t.Fatalf("a superset replace read the source %d times, want 2 (the hash with the proof, and the stability check)", passes)
	}
}

// T20 (fail closed): an unreadable exact-stem manifest, on the same day or an
// earlier one, makes Create refuse and write nothing; it is never "no prior".
func TestSessionKeyedUnreadablePriorManifestFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		later int
	}{{"same day", 0}, {"earlier day (cross-day)", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newKenv(t)
			first := e.mustCreate("thr_a", prior, dayAt(0))
			if err := os.WriteFile(first.ManifestPath, []byte("{not json"), 0o644); err != nil {
				t.Fatal(err)
			}
			before := e.snapshot()
			_, err := e.create("thr_a", grown(), dayAt(tc.later))
			if err == nil || !strings.Contains(err.Error(), first.ManifestPath) || !strings.Contains(err.Error(), "vp archive repair-manifest") {
				t.Fatalf("err = %v, want a refusal naming the path and `vp archive repair-manifest`", err)
			}
			e.wantSnapshot(before)
			if got := e.manifests(); len(got) != 1 {
				t.Fatalf("manifests = %v, want only the unreadable one (no second day archive)", got)
			}
		})
	}
}

// A manifest named for the session whose recorded session id disagrees cannot be
// attributed either; another adapter's manifest is skipped, not refused.
func TestSessionKeyedAttributionFailsClosedOnlyForTheSameAdapter(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	m, _ := ReadManifest(first.ManifestPath)
	m.SessionID = "someone-else"
	if err := WriteManifest(e.vault, first.ManifestPath, m); err != nil {
		t.Fatal(err)
	}
	before := e.snapshot()
	if _, err := e.create("thr_a", prior, dayAt(2)); err == nil || !strings.Contains(err.Error(), "records session") {
		t.Fatalf("err = %v, want an attribution refusal", err)
	}
	e.wantSnapshot(before)
	m.SessionID = "thr_a"
	m.Adapter = ClaudeCodeAdapterName
	if err := WriteManifest(e.vault, first.ManifestPath, m); err != nil {
		t.Fatal(err)
	}
	if r := e.mustCreate("thr_a", prior, dayAt(2)); r.Skipped || r.ManifestPath == first.ManifestPath {
		t.Fatalf("another adapter's manifest must be ignored, got %s skipped=%v", r.ManifestPath, r.Skipped)
	}
}

// A ReadDir failure other than not-exist refuses, writing nothing.
func TestSessionKeyedReadDirFailureFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e := newKenv(t)
	e.mustCreate("thr_a", prior, dayAt(0))
	before := e.snapshot()
	if err := os.Chmod(e.dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.dir, 0o755) })
	_, err := e.create("thr_a", grown(), dayAt(2))
	_ = os.Chmod(e.dir, 0o755)
	if err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("err = %v, want a refusal that wrote nothing", err)
	}
	e.wantSnapshot(before)
	// a MISSING directory is not an error: it is the first capture
	if m, err := findSessionManifest(filepath.Join(e.dir, "absent"), CodexRawAdapterName, "thr_a"); m != nil || err != nil {
		t.Fatalf("absent dir = (%v, %v), want (nil, nil)", m, err)
	}
}

// A -> B -> A -> C: the two manifests whose source_sha256 is A are different
// files; both backups must survive, each named by its own bytes.
func TestSessionKeyedRepeatedSourceVersionKeepsBothManifestBackups(t *testing.T) {
	e := newKenv(t)
	A := prior
	B := []byte("{\"rewritten\":\"b\"}\n")
	C := []byte("{\"rewritten\":\"c\"}\n")
	r1 := e.mustCreate("thr_a", A, dayAt(0))
	manA1 := mustRead(t, r1.ManifestPath)
	e.mustCreate("thr_a", B, dayAt(1))
	r3 := e.mustCreate("thr_a", A, dayAt(2)) // A again: a NEW manifest with the same source_sha256
	manA2 := mustRead(t, r3.ManifestPath)
	if bytes.Equal(manA1, manA2) {
		t.Fatal("setup: the two A manifests must differ (captured_at)")
	}
	e.mustCreate("thr_a", C, dayAt(3))
	for name, want := range map[string][]byte{"first A": manA1, "second A": manA2} {
		got, err := os.ReadFile(r1.ManifestPath + "." + sha12(want) + ".bak")
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("the %s manifest backup is missing or changed (%v)", name, err)
		}
	}
}

// Same-hash existing manifest backup is present (no duplicate); a different file
// at the short name is never overwritten.
func TestSessionKeyedManifestBackupNeverOverwrites(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	man := mustRead(t, first.ManifestPath)
	short := first.ManifestPath + "." + sha12(man) + ".bak"
	if err := os.WriteFile(short, []byte("not the manifest"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.mustCreate("thr_a", notSuperset[0].next, dayAt(0))
	if string(mustRead(t, short)) != "not the manifest" {
		t.Fatal("a file at the manifest backup name was overwritten")
	}
	if !bytes.Equal(mustRead(t, first.ManifestPath+"."+shaFull(man)+".bak"), man) {
		t.Fatal("the manifest was not preserved under its full-digest name")
	}
}

// Orphan manifest (live blob absent): no blob is preserved and the result says so.
func TestSessionKeyedOrphanManifestIsNotReportedAsACompletePair(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	man := mustRead(t, first.ManifestPath)
	if err := os.Remove(first.ArchivePath); err != nil {
		t.Fatal(err)
	}
	r := e.mustCreate("thr_a", notSuperset[0].next, dayAt(0))
	if !r.NoBlobPreserved {
		t.Fatal("result does not say no blob was preserved")
	}
	if got := e.withSuffix(".jsonl.zst.*"); len(got) != 0 {
		t.Fatal(got)
	}
	for _, n := range e.withSuffix(".bak") {
		if strings.Contains(n, ".jsonl.zst.") {
			t.Fatalf("a blob backup exists for an absent blob: %s", n)
		}
	}
	if !bytes.Equal(mustRead(t, first.ManifestPath+"."+sha12(man)+".bak"), man) {
		t.Fatal("the prior manifest was not preserved")
	}
	// and an ordinary replace reports a complete pair
	if r2 := e.mustCreate("thr_a", notSuperset[1].next, dayAt(0)); r2.NoBlobPreserved {
		t.Fatal("an ordinary replace claims no blob was preserved")
	}
}

// T22: an over-ceiling non-superset refusal changes nothing.
func TestSessionKeyedOverCeilingNonSupersetLeavesTheTreeUnchanged(t *testing.T) {
	e := newKenv(t)
	e.mustCreate("thr_a", prior, dayAt(0))
	big := make([]byte, 64*1024)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	before := e.snapshot()
	_, err := e.create("thr_a", big, dayAt(0), func(o *CreateOptions) { o.MaxArchiveBytes = 512 })
	if !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("err = %v, want ErrArchiveTooLarge", err)
	}
	e.wantSnapshot(before)
}

// T23: a corrupt pre-existing backup is never trusted and never overwritten.
func TestSessionKeyedCorruptExistingBackupIsNeverOverwritten(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	priorBlob := mustRead(t, first.ArchivePath)
	short := first.ArchivePath + "." + sha12(priorBlob) + ".bak"
	full := first.ArchivePath + "." + shaFull(priorBlob) + ".bak"
	if err := os.WriteFile(short, []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Run("short name corrupt: preserved under the full digest", func(t *testing.T) {
		setSeam(t, &afterBlobPreservedHook, errHook(errSimulatedCrash))
		if _, err := e.create("thr_a", notSuperset[0].next, dayAt(0)); !errors.Is(err, errSimulatedCrash) {
			t.Fatal(err)
		}
		if string(mustRead(t, short)) != "corrupt" {
			t.Fatal("the corrupt file was overwritten")
		}
		if !bytes.Equal(mustRead(t, full), priorBlob) {
			t.Fatal("the true bytes were not preserved under the full-digest name")
		}
		setSeam(t, &afterBlobPreservedHook, nil)
		e.mustCreate("thr_a", notSuperset[0].next, dayAt(0)) // the re-run must not duplicate
		var fulls []string
		for _, n := range e.withSuffix(".bak") {
			if strings.Contains(n, shaFull(priorBlob)) {
				fulls = append(fulls, n)
			}
		}
		if len(fulls) != 1 {
			t.Fatalf("full-digest backups = %v, want exactly one", fulls)
		}
	})
	t.Run("both names corrupt: refuse, overwrite nothing", func(t *testing.T) {
		e2 := newKenv(t)
		f2 := e2.mustCreate("thr_a", prior, dayAt(0))
		pb := mustRead(t, f2.ArchivePath)
		s2 := f2.ArchivePath + "." + sha12(pb) + ".bak"
		l2 := f2.ArchivePath + "." + shaFull(pb) + ".bak"
		for _, p := range []string{s2, l2} {
			if err := os.WriteFile(p, []byte("corrupt"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		before := e2.snapshot()
		if _, err := e2.create("thr_a", notSuperset[0].next, dayAt(0)); err == nil || !strings.Contains(err.Error(), "nothing was overwritten") {
			t.Fatalf("err = %v, want a refusal that says nothing was overwritten", err)
		}
		e2.wantSnapshot(before)
	})
}

// T24: a negative source_bytes, a malformed source_sha256 and a missing sha are
// never a superset; a malformed sha gets a content-derived manifest backup name.
func TestSessionKeyedUnusablePriorTakesTheBackupArm(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Manifest)
	}{
		{"negative source_bytes", func(m *Manifest) { m.SourceBytes = -1 }},
		// source_bytes -1 beside the digest of the EMPTY string: clamping the length
		// to zero would make an empty prefix match it and call everything a superset.
		{"negative source_bytes with the empty-string digest", func(m *Manifest) { m.SourceBytes = -1; m.SourceSHA256 = shaFull(nil) }},
		{"malformed source_sha256", func(m *Manifest) { m.SourceSHA256 = "XYZ-not-hex" }},
		{"empty source_sha256", func(m *Manifest) { m.SourceSHA256 = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newKenv(t)
			first := e.mustCreate("thr_a", prior, dayAt(0))
			priorBlob := mustRead(t, first.ArchivePath)
			m, _ := ReadManifest(first.ManifestPath)
			tc.mutate(m)
			if err := WriteManifest(e.vault, first.ManifestPath, m); err != nil {
				t.Fatal(err)
			}
			rawBefore := mustRead(t, first.ManifestPath)
			r := e.mustCreate("thr_a", grown(), dayAt(0)) // a true superset of the real bytes
			if !bytes.Equal(mustRead(t, first.ArchivePath+"."+sha12(priorBlob)+".bak"), priorBlob) {
				t.Fatal("the prior blob was not preserved: the superset arm ran on an unusable prior")
			}
			var manBak string
			for _, n := range e.withSuffix(".bak") {
				if strings.Contains(n, ".manifest.json.") {
					manBak = n
				}
			}
			if manBak == "" {
				t.Fatal("no manifest backup")
			}
			if tc.mutate != nil && strings.Contains(tc.name, "sha") {
				want := filepath.Base(first.ManifestPath) + "." + sha12(rawBefore) + ".bak"
				if manBak != want {
					t.Fatalf("manifest backup = %s, want the content-derived %s", manBak, want)
				}
			}
			e.verify(r)
		})
	}
}

// T25: a source that changes while it is being staged leaves the tree unchanged.
func TestSessionKeyedStabilityFailureLeavesTheTreeUnchanged(t *testing.T) {
	e := newKenv(t)
	e.mustCreate("thr_a", prior, dayAt(0))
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
	if _, err := e.create("thr_a", notSuperset[0].next, dayAt(0)); err == nil || !strings.Contains(err.Error(), "source changed") {
		t.Fatalf("err = %v, want the source-changed refusal", err)
	}
	e.wantSnapshot(before)
}

// Pass-3 item 1: a stale stage or backup temp is removed under the lock before
// an early Skip, so a session that never changes again does not keep it.
func TestSessionKeyedStaleStageIsRemovedBeforeAnEarlySkip(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	stale := []string{first.ArchivePath + stageSuffix, first.ArchivePath + bakCopySuffix}
	for _, p := range stale {
		if err := os.WriteFile(p, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := e.mustCreate("thr_a", prior, dayAt(2))
	if !r.Skipped {
		t.Fatal("expected a Skip")
	}
	for _, p := range stale {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("stale %s survived the early Skip", filepath.Base(p))
		}
	}
}

// Pass-3 item 1: the stage is removed on every failure path until the install
// consumes it, including a failure in the preserve phase and in the install.
func TestSessionKeyedStageIsRemovedOnEveryFailurePath(t *testing.T) {
	t.Run("preserve phase fails", func(t *testing.T) {
		e := newKenv(t)
		e.mustCreate("thr_a", prior, dayAt(0))
		setSeam(t, &afterBlobPreservedHook, errHook(errSimulatedCrash))
		if _, err := e.create("thr_a", notSuperset[0].next, dayAt(0)); !errors.Is(err, errSimulatedCrash) {
			t.Fatal(err)
		}
		if got := e.withSuffix(".new"); len(got) != 0 {
			t.Fatalf("stage survived: %v", got)
		}
	})
	t.Run("install fails", func(t *testing.T) {
		e := newKenv(t)
		e.mustCreate("thr_a", prior, dayAt(0))
		setSeam(t, &afterManifestCopyHook, func() error {
			for _, n := range e.withSuffix(stageSuffix) { // the staged file vanishes: the rename must fail
				_ = os.Remove(filepath.Join(e.dir, n))
			}
			return nil
		})
		if _, err := e.create("thr_a", notSuperset[0].next, dayAt(0)); err == nil || !strings.Contains(err.Error(), "install staged archive") {
			t.Fatalf("err = %v, want the install failure", err)
		}
		if got := e.withSuffix(".new"); len(got) != 0 {
			t.Fatalf("disposable files survived: %v", got)
		}
	})
}

// Pass-3 item 4: the live blob is read ONCE; the backup name comes from the digest
// computed while it streams into the temp.
func TestSessionKeyedBlobBackupIsHashedWhileItStreams(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	priorBlob := mustRead(t, first.ArchivePath)
	opens := 0
	setSeam(t, &preserveOpenHook, func(string) { opens++ })
	e.mustCreate("thr_a", notSuperset[0].next, dayAt(0))
	if opens != 1 {
		t.Fatalf("the live blob was opened %d times, want 1", opens)
	}
	if !bytes.Equal(mustRead(t, first.ArchivePath+"."+sha12(priorBlob)+".bak"), priorBlob) {
		t.Fatal("the backup is not named by the digest of the bytes it holds")
	}
	if got := e.withSuffix(".new"); len(got) != 0 {
		t.Fatalf("the streaming temp was left behind: %v", got)
	}
}

// The hashing and the copy honour the context.
func TestSessionKeyedPreserveHonoursContextCancellation(t *testing.T) {
	e := newKenv(t)
	e.mustCreate("thr_a", prior, dayAt(0))
	before := e.snapshot()
	ctx, cancel := context.WithCancel(context.Background())
	setSeam(t, &afterStageHook, func() error { cancel(); return nil })
	_, err := e.create("thr_a", notSuperset[0].next, dayAt(0), func(o *CreateOptions) { o.Context = ctx })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	e.wantSnapshot(before)
}

// The manifest backup of an unsigned parseable prior is a COPY: there is never a
// moment with no live manifest.
func TestSessionKeyedManifestIsNeverAbsentDuringTheBackupArm(t *testing.T) {
	e := newKenv(t)
	first := e.mustCreate("thr_a", prior, dayAt(0))
	for _, hook := range []*func() error{&afterStageHook, &afterBlobPreservedHook, &afterManifestCopyHook, &afterInstallHook} {
		setSeam(t, hook, func() error {
			if _, err := os.Stat(first.ManifestPath); err != nil {
				t.Errorf("no live manifest at a step of the backup arm: %v", err)
			}
			return nil
		})
	}
	e.mustCreate("thr_a", notSuperset[0].next, dayAt(0))
}

func TestMarshalledPriorUsesWellFormedSHAs(t *testing.T) {
	m := &Manifest{SourceSHA256: shaFull(prior), SourceBytes: 3}
	b, _ := json.Marshal(m)
	if !wellFormedSHA(m.SourceSHA256) || wellFormedSHA("ABC") || wellFormedSHA(strings.Repeat("g", 64)) || len(b) == 0 {
		t.Fatal("wellFormedSHA wrong")
	}
}
