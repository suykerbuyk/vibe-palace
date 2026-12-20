// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	"github.com/suykerbuyk/vibe-palace/internal/capture"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/detachlaunch"
	"github.com/suykerbuyk/vibe-palace/internal/embedder"
	"github.com/suykerbuyk/vibe-palace/internal/indexstore"
	"github.com/suykerbuyk/vibe-palace/internal/ingest"
	"github.com/suykerbuyk/vibe-palace/internal/search"
	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

var drainArchivesFlags = []cli.FlagDef{
	{Name: "--vault-root", Arg: "PATH", Help: "Absolute path to the vault root (required; never inferred)"},
	{Name: "--project", Arg: "SLUG", Help: "The project the trigger resolved (required; never inferred)"},
	{Name: "--first", Arg: "SHA256", Help: "source_sha256 of the archive the trigger just created (optional)"},
	{Name: "--owned", Arg: "REL", Help: "Vault-relative capture artifact the triggering hook wrote; repeatable. The child commits exactly these (locally, never pushed) before it ingests"},
	{Name: "--receipt-manifest", Arg: "REL", Help: "Vault-relative codex archive manifest whose session receipt the hook could not write in its budget; must also be one of the --owned paths. The child writes the receipt (retrying up to 30 s) and commits it with the pair before it ingests"},
	{Name: "--commit-only", Help: "Commit the --owned artifacts and exit without ingesting"},
}

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func cmdDrainArchives() *cli.Command {
	return &cli.Command{
		Name:     "drain archives",
		Synopsis: "vp drain archives --vault-root PATH --project SLUG [--first SHA256] [--owned REL ...] [--receipt-manifest REL] [--commit-only]",
		Description: "Ingest the pending transcript archives of a vault into this host's " +
			"local index (palace/.local/), the triggering project first: one bounded, " +
			"idempotent pass, then exit. It is launched detached by the session hook, " +
			"vp_capture_session, the pull paths and `vp mcp` startup; nothing else runs " +
			"the automatic pass. --vault-root and --project are required and never " +
			"inferred from the working directory. --first names the archive the trigger " +
			"just created, by its source_sha256. --owned (repeatable) names the capture " +
			"artifacts the session hook itself wrote; they are committed locally, and " +
			"only those (plus, under --receipt-manifest, the receipt note and the notes the " +
			"child re-pointed), before any ingest (never pushed). --receipt-manifest names " +
			"an --owned codex archive manifest whose receipt the hook could not write; the " +
			"child writes it first, retrying its non-blocking locks for up to 30 s. " +
			"--commit-only stops after that commit. It always exits 0: what happened goes to palace/.local/vp.log. " +
			"Ingesting writes nothing tracked.",
		Flags: drainArchivesFlags,
		Examples: []cli.Example{
			{Cmd: "vp drain archives --vault-root /path/to/vault --project myproj", Comment: "Ingest pending archives, myproj first"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(drainArchivesFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp drain archives: %v\n", err)
				return cli.ExitOK
			}
			return runDrainArchives(context.Background(), fv.Get("--vault-root"), fv.Get("--project"), fv.Get("--first"), drainCommit{owned: fv.GetAll("--owned"), commitOnly: fv.Bool("--commit-only"), receiptManifest: fv.Get("--receipt-manifest")}, os.Stderr)
		},
	}
}

// drainCommit is the hook hand-off a drain child may carry: the capture
// artifacts the triggering session hook wrote, and whether to stop after
// committing them.
type drainCommit struct {
	owned      []string
	commitOnly bool
	// receiptManifest, when set, is a vault-relative codex archive manifest the
	// hook could not write a receipt for. It must be one of owned.
	receiptManifest string
}

// drainReceiptBound bounds the child's receipt retries. The child has no hook
// ceiling; it may give up slightly earlier, by design: capture.RetryReceipt
// stops admitting attempts once the remaining budget is under max(2 x the
// longest attempt observed, 250 ms).
const drainReceiptBound = 30 * time.Second

// runDrainArchives is the testable body of `vp drain archives` (Scope 5). It
// resolves nothing: an empty or relative vault root, or a missing or invalid
// project, is one line on errOut and exit 0, with no archive opened and no
// lock taken. Otherwise it logs to the vault's palace/.local/vp.log (plan
// revision D12: a detached run's working directory is not the vault), and
// runs ingest.Run with an engine over a lazy embedder, so the model loads
// only on the first cache miss. It exits 0 whatever happened.
// The capture-artifact commit (commit, below) runs FIRST: right after the log is
// pointed at the vault and BEFORE the config load and ingest, so an unreadable
// project config or an excluded transcript tier (both end the ingest early) can
// never skip it. It is LOCAL only (storage.CommitOwnedCaptureArtifacts never
// pushes), commits only the validated --owned list, and whatever it returns the
// ingest still runs (unless commit.commitOnly) and the exit stays 0.
func runDrainArchives(ctx context.Context, vaultRoot, project, first string, commit drainCommit, errOut io.Writer) int {
	if vaultRoot == "" || project == "" {
		fmt.Fprintln(errOut, "vp drain archives: --vault-root and --project are required; nothing ingested")
		return cli.ExitOK
	}
	if !filepath.IsAbs(vaultRoot) {
		fmt.Fprintf(errOut, "vp drain archives: --vault-root must be absolute, got %q; nothing ingested\n", vaultRoot)
		return cli.ExitOK
	}
	if err := slug.Validate(project); err != nil {
		fmt.Fprintf(errOut, "vp drain archives: --project: %v; nothing ingested\n", err)
		return cli.ExitOK
	}
	v := storage.NewVault(vaultRoot)
	initLoggingForVault(v)
	owned := commit.owned
	if commit.receiptManifest != "" {
		owned = append(owned, writeDrainReceipt(ctx, v, project, commit)...)
	}
	if len(owned) > 0 {
		res, err := storage.CommitOwnedCaptureArtifacts(vaultRoot, owned)
		switch {
		case err != nil:
			slog.Warn("vp drain archives: capture commit failed; the artifacts are left for the next tidy",
				"project", project, "error", err)
		case res.Committed:
			slog.Info("vp drain archives: committed the session's capture artifacts",
				"project", project, "commit", res.CommitSHA, "paths", len(res.Swept), "left", len(res.Left))
		default:
			slog.Info("vp drain archives: no capture commit", "project", project, "why", res.Skipped, "left", len(res.Left))
		}
	}
	if commit.commitOnly {
		return cli.ExitOK
	}
	if first != "" && !sha256Pattern.MatchString(first) {
		slog.Warn("vp drain archives: --first is not a source_sha256; ignored", "first", first, "project", project)
		first = ""
	}
	cfg, err := v.LoadConfig(project)
	if err != nil {
		slog.Warn("vp drain archives: cannot load the config; nothing ingested", "project", project, "error", err)
		return cli.ExitOK
	}
	emb := embedder.NewLazy(func() (embedder.Embedder, error) { return newVaultEmbedder(v, cfg) })
	// WithConfigFor: a drain pass visits the triggering project and the
	// vault's others, and each one's engine rebuild must use its own config.
	eng := search.NewEngine(emb, v, cfg, search.WithConfigFor(v.LoadConfig))
	defer eng.Close()
	res, err := ingest.Run(ctx, ingest.Deps{
		Vault: v, Engine: eng, Embedder: emb, GraphHealer: ingest.NewEngineHealer(eng),
		// ConfigFor, not just Config: a drain pass visits the triggering
		// project AND the vault's others, and cfg is the triggering project's.
		Config: cfg, ConfigFor: v.LoadConfig,
		// ADR-016 U4 B2/B3: the drain is the guaranteed consumer of a pending
		// rebuild-corpus want. These seams keep the process-spawn and liveness
		// machinery out of internal/ingest (which imports neither cmd/vp's
		// detachlaunch nor syscall).
		RebuildSpawner: spawnRebuildFor(v),
		HolderAlive:    holderAlive,
	}, ingest.RunOptions{
		VaultRoot: vaultRoot, Project: project, First: first,
		// ADR-016 decision 6: the production drain opts in to the inter-run
		// cooldown; the zero default keeps it out of the fixture tests.
		Cooldown: indexstore.DefaultRunCooldown,
		// The disk/inode watchdog as the during-run check, so a background
		// run cannot fill the filesystem that holds palace/.local/ either.
		// ingestFreeSpace is nil in production: the platform statfs reader.
		Checkpoint: ingest.ReserveCheckpoint(ingestFreeSpace, v.VaultLocalDir(), ingest.Reserve{}),
	})
	if err != nil {
		slog.Warn("vp drain archives: the run stopped", "project", project, "error", err)
		return cli.ExitOK
	}
	if res.LockHeld {
		slog.Info("vp drain archives: another index run holds the lock; it serves this trigger", "project", project)
		return cli.ExitOK
	}
	slog.Info("vp drain archives: done", "project", project, "committed", res.Committed, "failed", res.Failed,
		"changed", res.Changed, "repaired", res.Repaired, "stopped", res.Stopped, "passes", res.Passes)
	return cli.ExitOK
}

// writeDrainReceipt writes the codex session receipt the SessionEnd hook could
// not, and returns the vault-relative paths the child itself wrote so they join
// the owned commit: the receipt note and every note the link step re-pointed.
// They are returned on a final failure too (a partial write is still a write).
//
// The manifest must be one of the --owned paths (the hook always owns it),
// sit under Projects/<project>/transcripts/, end in .manifest.json and name a
// codex-raw archive; anything else is one Warn and nothing is written. The
// session id comes from the manifest, never from the argv. Every lock the
// receipt takes is released before the caller takes the vault root lock for
// the commit (ADR-003 lock order).
func writeDrainReceipt(ctx context.Context, v *storage.Vault, project string, commit drainCommit) []string {
	rel := path.Clean(commit.receiptManifest)
	refuse := func(why string) []string {
		slog.Warn("vp drain archives: --receipt-manifest refused; no receipt written", "project", project, "manifest", commit.receiptManifest, "why", why)
		return nil
	}
	owned := false
	for _, o := range commit.owned {
		owned = owned || path.Clean(o) == rel
	}
	if !owned {
		return refuse("not one of the --owned paths")
	}
	if !strings.HasPrefix(rel, "Projects/"+project+"/transcripts/") || !strings.HasSuffix(rel, ".manifest.json") || strings.Contains(rel, "..") {
		return refuse("not a manifest under this project's transcripts")
	}
	abs := filepath.Join(v.Root, filepath.FromSlash(rel))
	man, err := archive.ReadManifest(abs)
	if err != nil {
		return refuse("manifest unreadable: " + err.Error())
	}
	if man.Adapter != archive.CodexRawAdapterName || man.SessionID == "" {
		return refuse("not a codex-raw archive manifest")
	}
	rctx, cancel := context.WithTimeout(ctx, drainReceiptBound)
	defer cancel()
	ref, repointed, err := capture.WriteCodexArchiveReceiptWithin(rctx, v, project, man.SessionID, abs)
	var wrote []string
	if ref.NotePath != "" {
		wrote = append(wrote, ref.NotePath)
	}
	wrote = append(wrote, repointed...)
	if err != nil {
		slog.Warn("vp drain archives: the receipt could not be written; the pair is still committed",
			"project", project, "session_id", man.SessionID, "error", err)
		return wrote
	}
	slog.Info("vp drain archives: wrote the session receipt the hook could not", "project", project, "session_id", man.SessionID, "note", ref.NotePath)
	return wrote
}

// spawnRebuildFor returns the ingest.Deps.RebuildSpawner for this vault: it
// spawns a detached `vp index rebuild <project>` WITHOUT taking the run lock
// (ADR-016 decision 6, U4 B2). The drain calls it to serve a pending
// rebuild-corpus want — the only path that consumes one — once the cooldown is
// inactive and no live holder is building; the spawned child's own TryRunLock
// is the authority. A launch failure is logged and dropped: no lock was taken,
// so nothing is lost, and the durable want is served by a later trigger.
// drainRebuildLaunch is the spawn seam of spawnRebuildFor, a var so a guard
// can capture the argv this AUTOMATIC site emits and feed it back through the
// production command registry. Production never replaces it. The sibling
// automatic site, tools.NewRebuildLauncher, already takes its LaunchFunc as a
// parameter; this is the same seam at the same kind of site.
var drainRebuildLaunch = detachlaunch.Launch

func spawnRebuildFor(v *storage.Vault) func(project string) {
	return func(project string) {
		// 🔴 --no-transcripts, UNCONDITIONALLY — the second AUTOMATIC spawn
		// site, bounded by construction for the same reason as the
		// cold-search launcher (tools.NewRebuildLauncher). See internal/
		// sourceaudit's automatic-rebuild-spawn rule, which fails the build if
		// either site loses the flag.
		args := []string{"index", "rebuild", project, "--vault-root", v.Root, "--no-transcripts"}
		logPath := filepath.Join(v.VaultLocalDir(), "rebuild.log")
		if _, err := drainRebuildLaunch("", args, logPath); err != nil {
			slog.Warn("vp drain archives: could not spawn the rebuild for a pending corpus want",
				"project", project, "error", err)
		}
	}
}

// holderAlive is the ingest.Deps.HolderAlive liveness check (ADR-016 U4 B3). It
// mirrors tools.pidAlive — signal 0, with a process owned by another user
// (EPERM) counted as alive — and lives here, in cmd/vp, so internal/ingest
// imports neither internal/tools nor syscall. The holder record is advisory and
// the spawned rebuild's own try-lock is authoritative, so a conservative answer
// only ever costs an extra harmless spawn.
func holderAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}
