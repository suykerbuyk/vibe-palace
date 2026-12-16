// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package dedupe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/surface"
	"github.com/suykerbuyk/vibe-palace/internal/testutil"
)

// env is a committed git vault whose transcripts are written by hand (blob and
// manifest), so each test controls exactly which bytes every archive holds.
type env struct {
	t    *testing.T
	root string
	v    *storage.Vault
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitErr(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %s: %v", args, out, err)
	}
	return out
}

func gitErr(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func newEnv(t *testing.T, projects ...string) *env {
	t.Helper()
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "user.email", "test@example.com")
	git(t, root, "config", "user.name", "Test User")
	if err := surface.WriteFormat(root, surface.RequiredDataFormat); err != nil {
		t.Fatal(err)
	}
	testutil.InitProject(t, root, projects...)
	e := &env{t: t, root: root, v: storage.NewVault(root)}
	e.write(".gitignore", ".vp-locks/\n*.bak\n*.new\n")
	e.commit("fixture")
	return e
}

func (e *env) abs(rel string) string { return filepath.Join(e.root, filepath.FromSlash(rel)) }

func (e *env) write(rel, content string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(e.abs(rel)), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.abs(rel), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) commit(msg string) string {
	e.t.Helper()
	git(e.t, e.root, "add", "-A")
	if out, _ := gitErr(e.root, "status", "--porcelain"); out == "" {
		return git(e.t, e.root, "rev-parse", "HEAD")
	}
	git(e.t, e.root, "commit", "-q", "-m", msg)
	return git(e.t, e.root, "rev-parse", "HEAD")
}

func shaHex(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func zstBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// arch describes one archive to write.
type arch struct {
	project, day, session, adapter, at string
	content                            []byte
	claim                              *archive.Claim
	note                               string // vault_rel_session_note
}

// put writes the archive and returns its manifest rel.
func (e *env) put(a arch) string {
	e.t.Helper()
	if a.adapter == "" {
		a.adapter = "codex-raw"
	}
	stem := fmt.Sprintf("Projects/%s/transcripts/%s-%s", a.project, a.day, a.session)
	blob := zstBytes(e.t, a.content)
	c := archive.Claim{Bytes: int64(len(a.content)), SHA: shaHex(a.content)}
	if a.claim != nil {
		c = *a.claim
	}
	m := &archive.Manifest{SchemaVersion: 1, Adapter: a.adapter, SessionID: a.session, SourceSHA256: c.SHA, SourceBytes: c.Bytes,
		CompressedBytes: int64(len(blob)), ProjectSlug: a.project, CapturedAt: a.at, VaultRelSessionNote: a.note}
	mb, err := archive.MarshalManifest(m)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(e.abs(stem)), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.abs(stem+".jsonl.zst"), blob, 0o644); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.abs(stem+".manifest.json"), mb, 0o644); err != nil {
		e.t.Fatal(err)
	}
	return stem + ".manifest.json"
}

func rec(i int) string { return fmt.Sprintf("{\"codex_record\":\"%04d\"}\n", i) }

// recs is n records; recs(m) is always a byte prefix of recs(n) for m <= n.
func recs(n int) []byte {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(rec(i))
	}
	return []byte(b.String())
}

// standard seeds the census shapes: a multi-prefix codex session, a duplicate
// codex session, a claude-code session and a second project's session. All
// committed.
func standard(t *testing.T) *env {
	e := newEnv(t, "alpha", "beta")
	e.put(arch{project: "alpha", day: "2026-12-10", session: "s1", at: "2026-12-10T10:00:00Z", content: recs(20)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "s1", at: "2026-12-11T10:00:00Z", content: recs(60)})
	e.put(arch{project: "alpha", day: "2026-12-12", session: "s1", at: "2026-12-12T10:00:00Z", content: recs(100)})
	e.put(arch{project: "alpha", day: "2026-12-10", session: "s2", at: "2026-12-10T11:00:00Z", content: recs(40)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "s2", at: "2026-12-11T11:00:00Z", content: recs(40)})
	e.put(arch{project: "alpha", day: "2026-12-10", session: "c1", adapter: "claude-code", at: "2026-12-10T12:00:00Z", content: recs(30)})
	e.put(arch{project: "alpha", day: "2026-12-11", session: "c1", adapter: "claude-code", at: "2026-12-11T12:00:00Z", content: recs(90)})
	e.put(arch{project: "alpha", day: "2026-12-10", session: "single", at: "2026-12-10T13:00:00Z", content: recs(5)})
	e.put(arch{project: "beta", day: "2026-12-10", session: "b1", at: "2026-12-10T10:00:00Z", content: recs(10)})
	e.put(arch{project: "beta", day: "2026-12-11", session: "b1", at: "2026-12-11T10:00:00Z", content: recs(30)})
	e.commit("transcripts")
	return e
}

// the files standard() should remove: every victim's blob and manifest.
var standardVictims = []string{
	"Projects/alpha/transcripts/2026-12-10-s1", "Projects/alpha/transcripts/2026-12-11-s1",
	"Projects/alpha/transcripts/2026-12-10-s2",
	"Projects/alpha/transcripts/2026-12-10-c1",
	"Projects/beta/transcripts/2026-12-10-b1",
}

func victimFiles(stems []string) []string {
	var out []string
	for _, s := range stems {
		out = append(out, s+".jsonl.zst", s+".manifest.json")
	}
	sort.Strings(out)
	return out
}

func (e *env) opts(apply bool) Options {
	return Options{VaultRoot: e.root, Apply: apply, AllowLocalHistory: true}
}

func (e *env) run(o Options) *Report { return Run(context.Background(), o) }

// snapshot is every file under the vault (symlinks by their target text), the
// index listing and HEAD, excluding the host-local lock sidecars.
func (e *env) snapshot() map[string]string {
	e.t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(e.root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(e.root, p)
		if rel == ".vp-locks" {
			return filepath.SkipDir
		}
		if rel == ".git" {
			// Only the state that matters: HEAD and the refs, the index and a
			// merge in progress. Objects and logs are not behaviour.
			for _, f := range []string{"HEAD", "index", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
				if b, rerr := os.ReadFile(filepath.Join(p, f)); rerr == nil {
					out[".git/"+f] = string(b)
				}
			}
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			tgt, _ := os.Readlink(p)
			out[rel] = "-> " + tgt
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
	out["HEAD-sha"] = git(e.t, e.root, "rev-parse", "HEAD")
	return out
}

func (e *env) mustEqual(before, after map[string]string) {
	e.t.Helper()
	var diffs []string
	for k, v := range before {
		if a, ok := after[k]; !ok {
			diffs = append(diffs, "removed "+k)
		} else if a != v {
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
		e.t.Fatalf("the vault changed: %v", diffs)
	}
}

func (e *env) exists(rel string) bool {
	_, err := os.Lstat(e.abs(rel))
	return err == nil
}

// commitsSince lists the commits after base, oldest first.
func (e *env) commitsSince(base string) []string {
	out := git(e.t, e.root, "rev-list", "--reverse", base+"..HEAD")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func (e *env) filesOf(commit string) []string {
	out := git(e.t, e.root, "diff-tree", "--no-commit-id", "--name-status", "-r", commit)
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if l != "" {
			lines = append(lines, strings.Join(strings.Fields(l), " "))
		}
	}
	sort.Strings(lines)
	return lines
}

func findSession(t *testing.T, r *Report, project, session string) *SessionReport {
	t.Helper()
	for pi := range r.Projects {
		if r.Projects[pi].Project != project {
			continue
		}
		for si := range r.Projects[pi].Sessions {
			if r.Projects[pi].Sessions[si].SessionID == session {
				return &r.Projects[pi].Sessions[si]
			}
		}
	}
	t.Fatalf("no session %s/%s in the report", project, session)
	return nil
}

func eligibleVictims(s *SessionReport) int {
	n := 0
	for _, v := range s.Victims {
		if v.Eligible || v.Removed {
			n++
		}
	}
	return n
}
