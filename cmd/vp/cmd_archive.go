// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/archive"
	zedreader "github.com/suykerbuyk/vibe-palace/internal/archive/zed"
	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/project"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultaudit"
)

// Root `vp archive` is a container that prints usage. All real work
// lives in child commands so each can carry its own flag set cleanly.
func cmdArchive() *cli.Command {
	return &cli.Command{
		Name:        "archive",
		Synopsis:    "vp archive <command> [flags]",
		Description: "Archive AI session transcripts with provenance manifests. See doc/adr/001-transcript-archive.md.",
	}
}

// -------- archive create --------

// adapterFlagHelp renders the --adapter help from the archive adapter
// registry, so a newly registered adapter shows up in `--help` without a
// second edit here. Package archive's init functions have already run by
// the time this package's variables are initialized, so the registry is
// fully populated.
func adapterFlagHelp() string {
	return "Source adapter (" + strings.Join(archive.RegisteredAdapterNames(), ", ") + ")"
}

var archiveCreateFlags = []cli.FlagDef{
	{Name: "--adapter", Arg: "NAME", Help: adapterFlagHelp(), Default: archive.ClaudeCodeAdapterName},
	{Name: "--session-id", Arg: "ID", Help: "Session identifier within the adapter (thread id for zed)"},
	{Name: "--project", Short: "-p", Arg: "PROJECT", Help: "Project slug (default: auto-detect)"},
	{Name: "--source", Arg: "PATH", Help: "Override source path (JSONL for claude-code/codex-raw, threads.db for zed)"},
	{Name: "--cwd", Arg: "DIR", Help: "Working directory for path resolution (claude-code only)"},
	{Name: "--quiet", Short: "-q", Help: "Suppress non-error output"},
}

func cmdArchiveCreate(info cli.BuildInfo) *cli.Command {
	return &cli.Command{
		Name:          "archive create",
		RoutesProject: true,
		Synopsis:      "vp archive create --session-id ID [--adapter NAME] [--project P] [--source PATH]",
		Description:   "Archive a raw AI session transcript under <vault>/Projects/<slug>/transcripts/ with a provenance manifest.",
		Flags:         archiveCreateFlags,
		Examples: []cli.Example{
			{Cmd: "vp archive create --session-id abc123", Comment: "Archive the current project's Claude Code session abc123"},
			{Cmd: "vp archive create --session-id abc123 -p myapp", Comment: "Archive into a specific project"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(archiveCreateFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive create: %v\n", err)
				return cli.ExitUser
			}
			sessionID := fv.Get("--session-id")
			if sessionID == "" {
				fmt.Fprintln(os.Stderr, "vp archive create: --session-id is required")
				return cli.ExitUser
			}
			proj, vaultRoot, code := resolveProjectForWrite(fv.Get("--project"), "archive create")
			if code != cli.ExitOK {
				return code
			}

			adapter := fv.Get("--adapter")
			if adapter == "" {
				adapter = archive.ClaudeCodeAdapterName
			}

			signOpts, signErr := archiveSignOptsFromVault(vaultRoot, proj)
			if signErr != nil {
				fmt.Fprintf(os.Stderr, "vp archive create: %v\n", signErr)
				return cli.ExitUser
			}

			// LOCKING POSTURE: BLOCKING (the CreateOptions zero value).
			// `vp archive create` is mutates()-wrapped and already fail-stop, so
			// waiting on a contended manifest is the right trade — it is what
			// every other vault-mutating subcommand does. The hook is the one
			// caller that must NOT wait; see archive.LockPosture.
			res, err := archive.Create(archive.CreateOptions{
				Adapter:     adapter,
				SessionID:   sessionID,
				SourcePath:  fv.Get("--source"),
				SourceCWD:   fv.Get("--cwd"),
				VaultRoot:   vaultRoot,
				ProjectSlug: proj,
				VPVersion:   info.Version,
				Sign:        signOpts,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive create: %v\n", err)
				return cli.ExitSystem
			}

			if fv.Bool("--quiet") {
				return cli.ExitOK
			}
			if res.Skipped {
				fmt.Fprintf(os.Stdout, "already archived: %s\n", res.ManifestPath)
				return cli.ExitOK
			}
			fmt.Fprintf(os.Stdout, "archived: %s\n  manifest: %s\n  source_sha256: %s\n  turns: %d  bytes: %d -> %d\n",
				res.ArchivePath, res.ManifestPath,
				res.Manifest.SourceSHA256,
				res.Manifest.TurnCount,
				res.Manifest.SourceBytes, res.Manifest.CompressedBytes)
			return cli.ExitOK
		},
	}
}

// -------- archive threads --------

// archive threads is READ-ONLY: it lists native Zed panel threads from
// threads.db so an operator can DECLARE which id to archive. It never
// writes the vault and must not pick a thread for the caller.

var archiveThreadsFlags = []cli.FlagDef{
	{Name: "--adapter", Arg: "NAME", Help: "Source adapter (only zed lists native-panel threads)", Default: archive.ZedAdapterName},
	{Name: "--source", Arg: "PATH", Help: "Override threads.db path (default: Zed's per-OS location, or $ZED_THREADS_DB)"},
	{Name: "--last", Short: "-n", Arg: "N", Help: "Max threads to show (default 20; 0 = all)"},
	{Name: "--json", Help: "Output JSON"},
}

func cmdArchiveThreads() *cli.Command {
	return &cli.Command{
		Name:     "archive threads",
		Synopsis: "vp archive threads --adapter zed [--last N] [--source PATH] [--json]",
		Description: "List native Zed agent-panel threads from threads.db (most recently updated first). " +
			"Read-only. The id you pass to `vp archive create --adapter zed --session-id` must be " +
			"declared by a human — never pick the newest row. ACP / Claude-shaped threads are not " +
			"in this store.",
		Flags: archiveThreadsFlags,
		Examples: []cli.Example{
			{Cmd: "vp archive threads --adapter zed", Comment: "List recent native Zed threads"},
			{Cmd: "vp archive threads --adapter zed --json --last 5", Comment: "Last 5 threads as JSON"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(archiveThreadsFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive threads: %v\n", err)
				return cli.ExitUser
			}
			limit := 20
			if fv.IsSet("--last") {
				limit = fv.Int("--last")
			}
			return runArchiveThreads(fv.Get("--adapter"), fv.Get("--source"), limit, fv.Bool("--json"), os.Stdout)
		},
	}
}

func runArchiveThreads(adapter, source string, limit int, asJSON bool, stdout io.Writer) int {
	if adapter == "" {
		adapter = archive.ZedAdapterName
	}
	if adapter != archive.ZedAdapterName {
		fmt.Fprintf(os.Stderr, "vp archive threads: adapter %q has no native-panel thread list (use --adapter zed)\n", adapter)
		return cli.ExitUser
	}
	dbPath := source
	if dbPath == "" {
		dbPath = zedreader.DefaultDBPath()
	}
	if dbPath == "" {
		fmt.Fprintln(os.Stderr, "vp archive threads: could not resolve threads.db (set --source or ZED_THREADS_DB)")
		return cli.ExitUser
	}
	if _, err := os.Stat(dbPath); err != nil {
		fmt.Fprintf(os.Stderr, "vp archive threads: %v\n", err)
		return cli.ExitUser
	}
	rows, err := zedreader.ListThreads(dbPath, limit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "vp archive threads: %v\n", err)
		return cli.ExitSystem
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rows); err != nil {
			fmt.Fprintf(os.Stderr, "vp archive threads: %v\n", err)
			return cli.ExitSystem
		}
		return cli.ExitOK
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "No native Zed threads found.")
		return cli.ExitOK
	}
	fmt.Fprintf(stdout, "%-36s  %-32s  %s\n", "ID", "UPDATED", "SUMMARY")
	for _, r := range rows {
		fmt.Fprintf(stdout, "%-36s  %-32s  %s\n", r.ID, r.UpdatedAt, r.Summary)
	}
	return cli.ExitOK
}

// -------- archive list --------

var archiveListFlags = []cli.FlagDef{
	{Name: "--project", Short: "-p", Arg: "PROJECT", Help: "Project slug (default: auto-detect)"},
	{Name: "--json", Help: "Output JSON"},
}

func cmdArchiveList() *cli.Command {
	return &cli.Command{
		Name:          "archive list",
		RoutesProject: true,
		Synopsis:      "vp archive list [--project P] [--json]",
		Description:   "List archived transcripts for a project (oldest first).",
		Flags:         archiveListFlags,
		Examples: []cli.Example{
			{Cmd: "vp archive list", Comment: "List archives in the current project"},
			{Cmd: "vp archive list -p myapp --json", Comment: "Emit JSON for scripting"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(archiveListFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive list: %v\n", err)
				return cli.ExitUser
			}
			proj, vaultRoot, code := resolveProjectAndVault(fv.Get("--project"), "archive list")
			if code != cli.ExitOK {
				return code
			}

			entries, err := archive.ListEntries(vaultRoot, proj)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive list: %v\n", err)
				return cli.ExitSystem
			}

			if fv.Bool("--json") {
				ms := make([]*archive.Manifest, 0, len(entries))
				for _, e := range entries {
					ms = append(ms, e.Manifest)
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(ms)
				return cli.ExitOK
			}

			if len(entries) == 0 {
				fmt.Fprintln(os.Stdout, "No archives found.")
				return cli.ExitOK
			}
			fmt.Fprintf(os.Stdout, "%-20s %-10s %-6s %-14s %s\n",
				"CAPTURED", "ADAPTER", "TURNS", "COMPRESSED", "SESSION")
			for _, e := range entries {
				m := e.Manifest
				fmt.Fprintf(os.Stdout, "%-20s %-10s %-6d %-14s %s\n",
					m.CapturedAt, m.Adapter, m.TurnCount,
					humanBytes(m.CompressedBytes), m.SessionID)
			}
			return cli.ExitOK
		},
	}
}

// -------- archive verify --------

var archiveVerifyFlags = []cli.FlagDef{
	{Name: "--project", Short: "-p", Arg: "PROJECT", Help: "Project slug (default: auto-detect)"},
	{Name: "--all", Help: "Verify every archive in the project"},
	{Name: "--json", Help: "Output JSON"},
}

func cmdArchiveVerify() *cli.Command {
	return &cli.Command{
		Name:          "archive verify",
		RoutesProject: true,
		Synopsis:      "vp archive verify [<path-or-session-id> | --all] [--project P]",
		Description:   "Recompute source_sha256 from the compressed archive and compare against the manifest. Exits nonzero on any mismatch.",
		Flags:         archiveVerifyFlags,
		Examples: []cli.Example{
			{Cmd: "vp archive verify abc123", Comment: "Verify one archive by session id"},
			{Cmd: "vp archive verify --all", Comment: "Verify every archive in the current project"},
			{Cmd: "vp archive verify path/to/file.manifest.json", Comment: "Verify by manifest path"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(archiveVerifyFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive verify: %v\n", err)
				return cli.ExitUser
			}
			proj, vaultRoot, code := resolveProjectAndVault(fv.Get("--project"), "archive verify")
			if code != cli.ExitOK {
				return code
			}

			var toCheck []*archive.Entry
			if fv.Bool("--all") {
				entries, err := archive.ListEntries(vaultRoot, proj)
				if err != nil {
					fmt.Fprintf(os.Stderr, "vp archive verify: %v\n", err)
					return cli.ExitSystem
				}
				toCheck = entries
			} else {
				pos := fv.Args()
				if len(pos) == 0 {
					fmt.Fprintln(os.Stderr, "vp archive verify: provide <path-or-session-id> or use --all")
					return cli.ExitUser
				}
				e, err := archive.ResolveEntry(vaultRoot, proj, pos[0])
				if err != nil {
					fmt.Fprintf(os.Stderr, "vp archive verify: %v\n", err)
					return cli.ExitUser
				}
				toCheck = []*archive.Entry{e}
			}

			verifyOpts := archiveVerifyOptsFromVault(vaultRoot, proj)

			results := make([]*archive.VerifyResult, 0, len(toCheck))
			anyFail := false
			for _, e := range toCheck {
				r := archive.VerifyWithOptions(e, verifyOpts)
				results = append(results, r)
				if !r.OK {
					anyFail = true
				}
			}

			if fv.Bool("--json") {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(results)
			} else {
				for _, r := range results {
					status := "OK"
					if !r.OK {
						status = "FAIL"
					}
					sig := ""
					switch {
					case r.SignatureChecked && r.SignatureOK:
						sig = " sig:ok"
					case r.SignatureChecked && !r.SignatureOK:
						sig = " sig:FAIL"
					}
					fmt.Fprintf(os.Stdout, "[%s]%s %s  (session %s)\n",
						status, sig, r.Entry.ManifestPath, r.Entry.Manifest.SessionID)
					for _, p := range r.Problems {
						fmt.Fprintf(os.Stdout, "  - %s\n", p)
					}
				}
			}
			if anyFail {
				return cli.ExitSystem
			}
			return cli.ExitOK
		},
	}
}

// -------- archive extract --------

var archiveExtractFlags = []cli.FlagDef{
	{Name: "--project", Short: "-p", Arg: "PROJECT", Help: "Project slug (default: auto-detect)"},
	{Name: "--to", Arg: "PATH", Help: "Output file path, or - for stdout", Default: "-"},
	{Name: allowInsideVaultFlag, Help: allowInsideVaultHelp},
}

func cmdArchiveExtract() *cli.Command {
	return &cli.Command{
		Name:          "archive extract",
		RoutesProject: true,
		Synopsis:      "vp archive extract <path-or-session-id> [--to PATH] [--project P]",
		Description:   "Decompress an archived transcript to a file or stdout. Output matches the original pre-compression bytes.",
		Flags:         archiveExtractFlags,
		Examples: []cli.Example{
			{Cmd: "vp archive extract abc123", Comment: "Decompress to stdout by session id"},
			{Cmd: "vp archive extract abc123 --to session.jsonl", Comment: "Decompress to a file"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(archiveExtractFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive extract: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) == 0 {
				fmt.Fprintln(os.Stderr, "vp archive extract: provide <path-or-session-id>")
				return cli.ExitUser
			}
			proj, vaultRoot, code := resolveProjectAndVault(fv.Get("--project"), "archive extract")
			if code != cli.ExitOK {
				return code
			}
			dest := fv.Get("--to")
			if dest == "" {
				dest = "-"
			}
			// Guard the destination BEFORE resolving the source entry: the
			// destination is operator input, checking it is cheap, and a
			// refused destination means no work should be done at all. "-" is
			// stdout and has no destination to guard.
			if dest != "-" {
				if code := guardExportDestination(vaultRoot, dest, fv.Bool(allowInsideVaultFlag), os.Stderr); code != cli.ExitOK {
					return code
				}
			}

			e, err := archive.ResolveEntry(vaultRoot, proj, pos[0])
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive extract: %v\n", err)
				return cli.ExitUser
			}

			var out io.Writer = os.Stdout
			if dest != "-" {
				f, err := os.Create(dest)
				if err != nil {
					fmt.Fprintf(os.Stderr, "vp archive extract: %v\n", err)
					return cli.ExitSystem
				}
				defer f.Close()
				out = f
			}
			if _, err := archive.Extract(e.ArchivePath, out); err != nil {
				fmt.Fprintf(os.Stderr, "vp archive extract: %v\n", err)
				return cli.ExitSystem
			}
			return cli.ExitOK
		},
	}
}

// -------- archive backfill --------

var archiveBackfillFlags = []cli.FlagDef{
	{Name: "--project", Short: "-p", Arg: "PROJECT", Help: "Limit to one project (default: whole vault)"},
	{Name: "--json", Help: "Output JSON"},
}

// cmdArchiveBackfill is READ-ONLY: it lists the recoverable pairs and the exact
// command that applies each one. The applier is `vp archive link` — one pair
// per invocation, because running it IS the human approval for that pair.
func cmdArchiveBackfill() *cli.Command {
	return &cli.Command{
		Name:     "archive backfill",
		Synopsis: "vp archive backfill [--project P] [--json]",
		Description: "List stranded transcript manifests whose session note is mechanically recoverable: " +
			"the note carries the session id as a caller-pushed session_key. For each recoverable session it " +
			"prints the note, every stranded manifest (marking the NEWEST as the link target), and the exact " +
			"`vp archive link <id> -p <project>` command that repairs it. Read-only: it plans, it never writes " +
			"— running the printed `vp archive link` is the human approval for that pair. Vault-global unless " +
			"--project is given.",
		Flags: archiveBackfillFlags,
		Examples: []cli.Example{
			{Cmd: "vp archive backfill", Comment: "List every recoverable pair in the vault"},
			{Cmd: "vp archive backfill -p myapp --json", Comment: "One project, as JSON"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(archiveBackfillFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive backfill: %v\n", err)
				return cli.ExitUser
			}
			vault, err := openProjectVault()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive backfill: %v\n", err)
				return cli.ExitUser
			}

			cands, err := vaultaudit.BackfillCandidates(vault)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive backfill: %v\n", err)
				return cli.ExitSystem
			}
			if proj := fv.Get("--project"); proj != "" {
				filtered := cands[:0]
				for _, c := range cands {
					if c.Project == proj {
						filtered = append(filtered, c)
					}
				}
				cands = filtered
			}

			if fv.Bool("--json") {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(cands)
				return cli.ExitOK
			}

			if len(cands) == 0 {
				fmt.Fprintln(os.Stdout, "No recoverable pairs found.")
				return cli.ExitOK
			}
			for _, c := range cands {
				fmt.Fprintf(os.Stdout, "session %s  (project %s)\n", c.SessionID, c.Project)
				for _, n := range c.NoteRels {
					fmt.Fprintf(os.Stdout, "  note:     %s  (session_key_source: caller)\n", n)
				}
				for _, m := range c.StrandedManifests {
					mark := ""
					if m == c.TargetManifest {
						mark = "  <- target (newest stranded)"
					}
					fmt.Fprintf(os.Stdout, "  stranded: %s%s\n", m, mark)
				}
				fmt.Fprintf(os.Stdout, "  apply:    vp archive link %s -p %s\n", c.SessionID, c.Project)
			}
			fmt.Fprintf(os.Stdout, "%d recoverable pair(s).\n", len(cands))
			return cli.ExitOK
		},
	}
}

// -------- archive link --------

var archiveLinkFlags = []cli.FlagDef{
	{Name: "--project", Short: "-p", Arg: "PROJECT", Help: "Project slug (default: auto-detect)"},
}

func cmdArchiveLink() *cli.Command {
	return &cli.Command{
		Name:          "archive link",
		RoutesProject: true,
		Synopsis:      "vp archive link SESSION_ID [--project P]",
		Description: "Backfill the note<->transcript link for ONE recoverable session (see `vp archive backfill`). " +
			"Stamps archive_session_id (provenance: backfilled) onto the session's caller-keyed notes, points their " +
			"archive: field at the newest stranded manifest, and back-links that manifest to the canonical note. " +
			"Running this command is the human approval for the pair; there is deliberately no bulk mode.",
		Flags: archiveLinkFlags,
		Examples: []cli.Example{
			{Cmd: "vp archive link 9e17615c-01dc-4f5c-8136-e2e29325f50a -p vibe-palace", Comment: "Apply one reviewed pair"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(archiveLinkFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive link: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) == 0 {
				fmt.Fprintln(os.Stderr, "vp archive link: provide SESSION_ID (list candidates with `vp archive backfill`)")
				return cli.ExitUser
			}
			proj, vaultRoot, code := resolveProjectForWrite(fv.Get("--project"), "archive link")
			if code != cli.ExitOK {
				return code
			}

			res, err := vaultaudit.ApplyBackfill(storage.NewVault(vaultRoot), proj, pos[0])
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive link: %v\n", err)
				return cli.ExitUser
			}
			if res.NothingToDo != "" {
				fmt.Fprintf(os.Stdout, "nothing to do: %s\n", res.NothingToDo)
				return cli.ExitOK
			}
			for _, n := range res.NotesUpdated {
				fmt.Fprintf(os.Stdout, "note updated:  %s\n", n)
			}
			if len(res.NotesUpdated) == 0 {
				fmt.Fprintln(os.Stdout, "notes already stamped (idempotent skip)")
			}
			fmt.Fprintf(os.Stdout, "canonical:     %s\nmanifest:      %s -> %s\n",
				res.Canonical, res.TargetManifest, res.Canonical)
			return cli.ExitOK
		},
	}
}

var archiveRepairFlags = []cli.FlagDef{
	{Name: "--project", Short: "-p", Arg: "PROJECT", Help: "Project slug (default: auto-detect)"},
	{Name: "--adapter", Arg: "NAME", Help: "REQUIRED to repair: the adapter that captured the archive (" + "claude-code, codex-raw, zed, inline" + "); never guessed, because claude-code and inline archives are the same shape and differ in authenticity"},
	{Name: "--captured-at", Arg: "RFC3339", Help: "REQUIRED to repair: the capture time you vouch for (the listing shows the file mtime and filename day as hints only); stored in UTC"},
	{Name: "--json", Help: "Output JSON"},
}

func cmdArchiveRepairManifest(info cli.BuildInfo) *cli.Command {
	return &cli.Command{
		Name:          "archive repair-manifest",
		RoutesProject: true,
		Synopsis:      "vp archive repair-manifest [ARCHIVE --adapter NAME --captured-at RFC3339] [--project P] [--json]",
		Description: "Write the missing manifest for ONE orphaned transcript archive (a .jsonl.zst whose capture died before its " +
			".manifest.json was written), beside the EXISTING archive: the archive is never rewritten and keeps its name and date, " +
			"so the next `vp vault tidy` sweeps both halves. With no ARCHIVE it lists the orphans (read-only), with each archive's " +
			"age, file mtime and filename day as hints, and the exact command to run. " +
			"DO NOT RUN until every host, hooks included, is on v11 or later: an older hook drops the manifest's `regenerated` " +
			"marker when it next links the manifest, and the marker is the only record that the manifest is not an original. " +
			"The manifest records what was derived from the archive's bytes (hash, sizes, model, turn count), what was read from " +
			"the filename and path (session id, project), what YOU supplied (adapter, captured_at), and what nothing can recover " +
			"(git_head, captured_by_hostname, vp_version, the session-note link; `vp archive backfill` can link the note later). " +
			"It refuses an archive younger than the pair grace, never overwrites an existing manifest, refuses an archive that has a stray .sig beside it but no manifest (an anomaly to investigate, listed as not repairable), and takes the same " +
			"per-manifest lock as the capture writer. Running it IS the human approval for that archive; there is no bulk mode.",
		Flags: archiveRepairFlags,
		Examples: []cli.Example{
			{Cmd: "vp archive repair-manifest", Comment: "List orphaned archives and the command that repairs each"},
			{Cmd: "vp archive repair-manifest 2026-11-01-25cb1a36 -p pveforge --adapter claude-code --captured-at 2026-11-01T12:31:54Z", Comment: "Repair one"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(archiveRepairFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive repair-manifest: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) == 0 { // listing: read-only
				// --project here is a FILTER inside the cwd's vault (ruling 4),
				// not a route. The command is exempt from the global gate, so the
				// cwd vault is fail-stopped here, as the whole command was before.
				vault, code := openVaultForProjectGated("archive repair-manifest", "", false, true)
				if code != cli.ExitOK {
					return code
				}
				orphans, err := archive.ListOrphans(vault.Root, fv.Get("--project"), time.Now())
				if err != nil {
					fmt.Fprintf(os.Stderr, "vp archive repair-manifest: %v\n", err)
					return cli.ExitSystem
				}
				if fv.Bool("--json") {
					enc := json.NewEncoder(os.Stdout)
					enc.SetIndent("", "  ")
					_ = enc.Encode(orphans)
					return cli.ExitOK
				}
				printOrphans(os.Stdout, orphans)
				return cli.ExitOK
			}
			proj, vaultRoot, code := resolveProjectForWrite(fv.Get("--project"), "archive repair-manifest")
			if code != cli.ExitOK {
				return code
			}
			signOpts, signErr := archive.SignOptionsForProject(vaultRoot, proj)
			if signErr != nil {
				fmt.Fprintf(os.Stderr, "vp archive repair-manifest: %v\n", signErr)
				return cli.ExitUser
			}
			res, err := archive.RepairManifest(archive.RepairOptions{
				VaultRoot:  vaultRoot,
				Project:    proj,
				Archive:    pos[0],
				Adapter:    fv.Get("--adapter"),
				CapturedAt: fv.Get("--captured-at"),
				VPVersion:  info.Version,
				Sign:       signOpts,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp archive repair-manifest: %v\n", err)
				return cli.ExitUser
			}
			for _, w := range res.Warnings {
				fmt.Fprintf(os.Stderr, "warning: %s\n", w)
			}
			if fv.Bool("--json") {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(res)
				return cli.ExitOK
			}
			if res.NothingToDo != "" {
				fmt.Fprintf(os.Stdout, "nothing to do: %s\n  manifest: %s\n", res.NothingToDo, res.ManifestPath)
				return cli.ExitOK
			}
			fmt.Fprintf(os.Stdout, "manifest written: %s\n  archive (unchanged): %s\n  source_sha256: %s\n  turns: %d  bytes: %d -> %d\n  captured_at: %s (operator-supplied)\n",
				res.ManifestPath, res.ArchivePath, res.Manifest.SourceSHA256, res.Manifest.TurnCount,
				res.Manifest.SourceBytes, res.Manifest.CompressedBytes, res.Manifest.CapturedAt)
			fmt.Fprintln(os.Stdout, "next: `vp vault tidy` sweeps both halves; `vp archive backfill` can link the session note.")
			return cli.ExitOK
		},
	}
}

// printOrphans renders ListOrphans for a human: one block per orphan with the
// hints an operator needs to choose --captured-at, and the exact apply command.
func printOrphans(w io.Writer, orphans []archive.Orphan) {
	if len(orphans) == 0 {
		fmt.Fprintln(w, "No orphaned transcript archives.")
		return
	}
	for _, o := range orphans {
		fmt.Fprintf(w, "%s  (project %s)\n", o.Name, o.Project)
		fmt.Fprintf(w, "  archive:   %s\n", o.ArchivePath)
		fmt.Fprintf(w, "  age:       %s   file mtime: %s   filename day: %s   (hints only; --captured-at is yours to vouch for)\n",
			(time.Duration(o.AgeSeconds) * time.Second).Round(time.Second), o.ModTime.UTC().Format(time.RFC3339), o.FilenameDay)
		if o.Repairable {
			fmt.Fprintf(w, "  apply:     vp archive repair-manifest %s -p %s --adapter <claude-code|codex-raw|zed|inline> --captured-at <RFC3339>\n", o.Name, o.Project)
		} else {
			fmt.Fprintf(w, "  not yet:   %s\n", o.Reason)
		}
	}
	fmt.Fprintf(w, "%d orphaned archive(s).\n", len(orphans))
}

// archiveProject is the project an archive subcommand names: --project, else
// the one detected from the working directory. It reports the failure itself.
func archiveProject(projArg, cmdName string) (string, int) {
	proj := projArg
	if proj == "" {
		proj, _ = project.DetectProject(".")
	}
	if proj == "" {
		fmt.Fprintf(os.Stderr, "vp %s: could not detect project (use --project)\n", cmdName)
		return "", cli.ExitUser
	}
	return proj, cli.ExitOK
}

// resolveProjectAndVault is shared by the READ archive subcommands (list,
// verify, extract). Returns the project slug, the root of the vault the project
// routes to (an explicit --project is routed; the cwd's vault otherwise), and
// cli.ExitOK or an error exit code. The routed root is surface-warned, not the
// global vault: these commands are RoutesProject.
func resolveProjectAndVault(projArg, cmdName string) (string, string, int) {
	proj, code := archiveProject(projArg, cmdName)
	if code != cli.ExitOK {
		return "", "", code
	}
	vault, code := openVaultForProjectGated(cmdName, proj, projArg != "", false)
	if code != cli.ExitOK {
		return "", "", code
	}
	return proj, vault.Root, cli.ExitOK
}

// resolveProjectForWrite is resolveProjectAndVault for the archive subcommands
// that WRITE under Projects/<slug>/ (`create`, `link`, `repair-manifest`). The
// vault is opened FAIL-STOP: the routed root's surface stamp is enforced here,
// because RoutesProject exempts the command from the global pre-run gate. A
// project that departed this vault — renamed, or moved to another vault — is
// refused with the redirect instead of having its transcripts tree re-created
// under the old slug. The read subcommands (list, verify, extract) use the plain
// helper: a read of a departed slug finds nothing and writes nothing, exactly as
// the MCP dispatch seam admits reads. See project.Departed.
func resolveProjectForWrite(projArg, cmdName string) (string, string, int) {
	proj, code := archiveProject(projArg, cmdName)
	if code != cli.ExitOK {
		return "", "", code
	}
	vault, code := openVaultForProjectGated(cmdName, proj, projArg != "", true)
	if code != cli.ExitOK {
		return "", "", code
	}
	if err := project.RefuseDeparted(vault.Root, proj); err != nil {
		fmt.Fprintf(os.Stderr, "vp %s: %v\n", cmdName, err)
		return "", "", cli.ExitUser
	}
	return proj, vault.Root, cli.ExitOK
}

// archiveSignOptsFromVault reads the `[archive]` section of the
// project's effective vibe-palace config and returns the signing
// options that Create should use. An unset sign_mode disables signing.
func archiveSignOptsFromVault(vaultRoot, proj string) (archive.SignOptions, error) {
	return archive.SignOptionsForProject(vaultRoot, proj)
}

// archiveVerifyOptsFromVault mirrors the above for the verify path.
func archiveVerifyOptsFromVault(vaultRoot, proj string) archive.VerifyOptions {
	v := storage.NewVault(vaultRoot)
	cfg, err := v.LoadConfig(proj)
	if err != nil {
		return archive.VerifyOptions{}
	}
	return archive.VerifyOptions{
		AllowedSigners: cfg.Archive.AllowedSigners,
		Identity:       cfg.Archive.SignerIdentity,
	}
}

// humanBytes renders sizes compactly for table display. Not a precise
// SI/IEC formatter; readability trumps strict standards here.
func humanBytes(n int64) string {
	const (
		_  = iota
		kb = 1 << (10 * iota)
		mb
		gb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1fG", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1fM", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1fK", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%dB", n)
	}
}
