// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/embedder"
	"github.com/suykerbuyk/vibe-palace/internal/migrate"
	"github.com/suykerbuyk/vibe-palace/internal/search"
	"github.com/suykerbuyk/vibe-palace/internal/slug"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

func cmdMigrate() *cli.Command {
	return &cli.Command{
		Name:     "migrate",
		Synopsis: "vp migrate <command> [flags]",
		Description: "Import data into vibe-palace from external sources, and run in-place vault data migrations. " +
			"A subcommand refuses to write into a vault with an unfinished git operation or unmerged files; " +
			"a dry run there warns. authored-only-palace refuses its dry run too.",
	}
}

var migrateVibeVaultFlags = []cli.FlagDef{
	{Name: "--vault-path", Arg: "PATH", Help: "SOURCE VibeVault root to read sessions from (default: the configured vault). Writes always land in the configured vault_path, never here."},
	{Name: "--dry-run", Help: "Preview import; prompts for conflict resolution like a real run. Use --yes to auto-accept defaults. Writes nothing."},
	{Name: "--strict", Help: "Abort on the first frontmatter parse error (default: log file path, skip the session, continue)"},
	{Name: "--yes", Short: "-y", Help: "Accept default slug-rename suggestions without prompting"},
	{Name: "--slug-map", Arg: "OLD=NEW[,OLD=NEW...]", Help: "Pre-specify slug renames; uncovered collisions fall back to interactive or auto"},
	{Name: "--only", Arg: "SLUG[,SLUG...]", Help: "Restrict the run to these projects (matched by source dir slug or final slug). Default: every project in the source vault."},
	{Name: "--agentctx", Help: "Also carry each project's agentctx tree (resume, iterations, workflow, knowledge, tasks, memory) plus a verbatim migrated/ archive of commands/skills/snippets/features. Copy-if-absent."},
	{Name: "--force", Help: "Overwrite existing agentctx destination files (default: skip present files). Re-seeds from source, discarding vault-side edits. Requires --agentctx."},
	{Name: "--no-sessions", Help: "Skip archiving sessions and knowledge.md; copy agentctx only. Requires --agentctx."},
}

func cmdMigrateVibeVault() *cli.Command {
	return &cli.Command{
		Name:     "migrate vibevault",
		Synopsis: "vp migrate vibevault [--vault-path PATH] [--dry-run] [--agentctx]",
		Description: "Import data from a VibeVault directory into the palace. By default it " +
			"archives sessions only: each session with text becomes a transcript archive under " +
			"Projects/<slug>/transcripts/, dated by the session's own date, and knowledge.md is " +
			"archived the same way. Nothing is embedded or indexed, so no model is loaded; the archives " +
			"are not indexed on this host until a later release indexes archives. --agentctx additionally carries each " +
			"project's agentctx tree — resume, iterations, workflow, knowledge, tasks, and memory " +
			"land in their canonical slots; commands/skills/snippets/features are preserved " +
			"verbatim under Projects/<slug>/migrated/. Agentctx copy is copy-if-absent (use --force " +
			"to overwrite); --no-sessions copies agentctx only. " +
			"--vault-path names the SOURCE vault; the DESTINATION is always the configured vault_path " +
			"(~/.config/vibe-palace/config.toml). When --vault-path is omitted, source and destination " +
			"are the same configured vault. Every run prints a Source/Destination/Same-vault banner to " +
			"stderr before scanning; a real (non-dry-run) cross-vault import requires confirmation " +
			"(--yes, or an interactive [y/N] prompt on a TTY). A source with no Projects/ directory " +
			"is refused (exit 1) before that confirmation.",
		Flags: migrateVibeVaultFlags,
		Examples: []cli.Example{
			{Cmd: "vp migrate vibevault", Comment: "Import sessions in place: source and destination are the configured vault"},
			{Cmd: "vp migrate vibevault --vault-path ~/old-vault --dry-run", Comment: "Preview import reading from another vault (writes nothing)"},
			{Cmd: "vp migrate vibevault --vault-path /home/johns/obsidian/VibeVault --agentctx --slug-map RezBldrVault=rezbldrvault --yes", Comment: "Cross-vault import of sessions + agentctx, pinning the canonical slug"},
			{Cmd: "vp migrate vibevault --vault-path ~/old-vault --agentctx --no-sessions --dry-run", Comment: "Preview an agentctx-only copy (no sessions archived)"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(migrateVibeVaultFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate vibevault: %v\n", err)
				return cli.ExitUser
			}
			vaultPath := fv.Get("--vault-path")
			dryRun := fv.Bool("--dry-run")
			strict := fv.Bool("--strict")
			yes := fv.Bool("--yes")
			slugMapArg := fv.Get("--slug-map")
			withAgentctx := fv.Bool("--agentctx")
			force := fv.Bool("--force")
			noSessions := fv.Bool("--no-sessions")
			onlyProjects := parseCommaList(fv.Get("--only"))

			if force && !withAgentctx {
				fmt.Fprintln(os.Stderr, "vp migrate vibevault: --force only applies to --agentctx")
				return cli.ExitUser
			}
			if noSessions && !withAgentctx {
				fmt.Fprintln(os.Stderr, "vp migrate vibevault: --no-sessions requires --agentctx (nothing to import otherwise)")
				return cli.ExitUser
			}

			dest, _, err := openMigrateDestination()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate: %v\n", err)
				return cli.ExitUser
			}

			source, err := openMigrateSource(vaultPath, dest)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate: %v\n", err)
				return cli.ExitUser
			}

			// Resolve both roots to absolute paths for an accurate
			// "Same vault" comparison without mutating the vaults.
			resolvedSource, err := expandAndAbsPath(source.Root)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate: %v\n", err)
				return cli.ExitUser
			}
			resolvedDest, err := expandAndAbsPath(dest.Root)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate: %v\n", err)
				return cli.ExitUser
			}
			sameVault := resolvedSource == resolvedDest

			// Banner on every run (real and dry), before any other output.
			fmt.Fprint(os.Stderr, migrateBanner(resolvedSource, resolvedDest))

			// The source must hold a Projects/ directory. Checked before the
			// confirmation gate, so an operator is never asked to approve a
			// write from a source that cannot supply one, and before the
			// embedder, so a typo in --vault-path costs nothing.
			if code := checkMigrateSource(resolvedSource, vaultPath != ""); code != cli.ExitOK {
				return code
			}

			// Before the confirmation, so an operator is never asked to approve a
			// write that is then refused.
			if code := gateMigration("migrate vibevault", dest.Root, !dryRun); code != cli.ExitOK {
				return code
			}

			// Real-run cross-vault confirmation gate (before the embedder
			// loads, so an abort costs nothing).
			proceed, abortMsg := confirmCrossVaultWrite(
				sameVault, dryRun, yes, cli.IsTerminal(os.Stdin),
				resolvedSource, resolvedDest, os.Stdin, os.Stderr,
			)
			if !proceed {
				if abortMsg != "" {
					fmt.Fprintln(os.Stderr, abortMsg)
				}
				return cli.ExitUser
			}

			// Orphan-marker preflight warning for cross-vault runs.
			if sourceHasOrphanMarkers(resolvedSource, resolvedDest) {
				fmt.Fprintf(os.Stderr,
					"NOTE: prior runs left idempotency markers in the source vault (%s), but\n"+
						"markers are read from the destination (%s). Those sessions are checked\n"+
						"against their archives again; an archive already there is skipped, so\n"+
						"nothing is duplicated.\n",
					resolvedSource, resolvedDest,
				)
			}

			// Resolver scans the SOURCE for sibling-collision avoidance.
			resolver, err := buildSlugResolver(source.Root, yes, slugMapArg)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate: %v\n", err)
				return cli.ExitUser
			}

			// No embedder: a vibevault import writes transcript archives
			// and embeds nothing, so it never loads a model.
			if dryRun {
				fmt.Fprintln(os.Stderr, dryRunNotice)
			}
			fmt.Fprintln(os.Stderr, "Scanning projects...")

			result, err := migrate.ImportVibeVault(
				context.Background(), source, dest,
				migrate.ImportOptions{
					DryRun:       dryRun,
					Strict:       strict,
					Progress:     migrateProgressFuncDeferred(),
					Resolver:     resolver,
					WithAgentctx: withAgentctx,
					Force:        force,
					SkipSessions: noSessions,
					OnlyProjects: onlyProjects,
				},
			)
			if err != nil {
				if errors.Is(err, migrate.ErrResolverAbort) {
					fmt.Fprintf(os.Stderr, "\nAborted: %v\n", err)
					return cli.ExitUser
				}
				fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
				return cli.ExitSystem
			}

			printMigrateResult(result, dryRun)
			return importExit(result)
		},
	}
}

// importExit is an import's exit code: a failure recorded per item (a session
// that could not be read, parsed or dated, a failed baseline addition, archive
// write or marker write) does not stop the import, but it does not leave the
// exit code at 0 either, or a script cannot tell an incomplete import from a
// complete one.
func importExit(result migrate.ImportResult) int {
	if n := len(result.Errors); n > 0 {
		fmt.Fprintf(os.Stderr, "\nThe import is incomplete: %s (see the ERROR lines above).\n", countOf(n, "error", "errors"))
		return cli.ExitSystem
	}
	return cli.ExitOK
}

// buildSlugResolver constructs a SlugResolver from CLI flags.
// Selection rules:
//   - --slug-map (optional) pre-resolves listed collisions.
//   - --yes → AutoResolver for anything not covered.
//   - Else (stdin TTY) → InteractiveResolver; (non-TTY) → AutoResolver.
func buildSlugResolver(vaultRoot string, yes bool, slugMapArg string) (migrate.SlugResolver, error) {
	onDisk, err := scanOnDiskSlugsForResolver(filepath.Join(vaultRoot, "Projects"))
	if err != nil {
		return nil, fmt.Errorf("scan existing slugs: %w", err)
	}

	var base migrate.SlugResolver
	if yes || !cli.IsTerminal(os.Stdin) {
		base = &migrate.AutoResolver{OnDisk: onDisk}
	} else {
		base = &migrate.InteractiveResolver{OnDisk: onDisk}
	}

	parsed, err := migrate.ParseSlugMap(slugMapArg)
	if err != nil {
		return nil, fmt.Errorf("--slug-map: %w", err)
	}
	if len(parsed) == 0 {
		return base, nil
	}
	return &migrate.MapResolver{Map: parsed, Fallback: base}, nil
}

// scanOnDiskSlugsForResolver returns the set of slugs already present
// as directories under {vault}/Projects/ so the resolver can avoid
// proposing rename targets that would collide with prior migrations.
func scanOnDiskSlugsForResolver(projectsDir string) (map[string]bool, error) {
	out := make(map[string]bool)
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		s := slug.Slugify(e.Name())
		if s != "" {
			out[s] = true
		}
	}
	return out, nil
}

var migrateMemPalaceFlags = []cli.FlagDef{
	{Name: "--export-path", Arg: "PATH", Help: "Path to MemPalace JSON export file"},
	{Name: "--project", Arg: "SLUG", Help: "Existing project to import into (required): the import is written to that project's host-local index on this host only"},
	{Name: "--dry-run", Help: "Show what would be imported without writing or loading the embedding model"},
}

func cmdMigrateMemPalace() *cli.Command {
	return &cli.Command{
		Name:          "migrate mempalace",
		RoutesProject: true,
		Synopsis:      "vp migrate mempalace --export-path PATH --project SLUG [--dry-run]",
		Description: "Import a MemPalace JSON export into an existing project's host-local index, " +
			"as ledgered import batches: its drawers, entities and triples are written to this host only, " +
			"never to the tracked vault, so no other host will have them. Keep the export file: an index " +
			"rebuild discards the import (it has no archive), and re-running the import from the export is " +
			"the only way back. --project must name a project the vault already holds. The export is " +
			"read and parsed before anything else happens: a missing, directory, or malformed " +
			"export exits 1 without loading the embedding model. --dry-run never loads the model, " +
			"and neither does a real import whose drawers are all blank.",
		Flags: migrateMemPalaceFlags,
		Examples: []cli.Example{
			{Cmd: "vp migrate mempalace --export-path ~/export.json --project notes", Comment: "Import a MemPalace export into project notes on this host"},
			{Cmd: "vp migrate mempalace --export-path ~/export.json --project notes --dry-run", Comment: "Preview the import without writing"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(migrateMemPalaceFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate mempalace: %v\n", err)
				return cli.ExitUser
			}
			exportPath := fv.Get("--export-path")
			project := fv.Get("--project")
			dryRun := fv.Bool("--dry-run")

			if exportPath == "" {
				fmt.Fprintln(os.Stderr, "vp migrate mempalace: --export-path is required")
				return cli.ExitUser
			}

			// Parse the export first: a missing or malformed file is the
			// cheapest failure there is, and must not wait on a model load.
			export, err := migrate.LoadMemPalaceExport(exportPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate mempalace: %v\n", err)
				return migrateInputExit(err)
			}
			if project == "" {
				fmt.Fprintln(os.Stderr, "vp migrate mempalace: --project is required (an existing project of this vault)")
				return cli.ExitUser
			}

			// The destination is the vault the named project routes to (an
			// existing project of that vault), not the cwd's. Fail-stopped on that
			// root: the command is exempt from the global pre-run gate.
			dest, code := openVaultForProjectGated("migrate mempalace", project, true, true)
			if code != cli.ExitOK {
				return code
			}
			cfg, err := dest.LoadConfig("")
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate mempalace: load config: %v\n", err)
				return cli.ExitUser
			}
			// The project must already exist: a slug in neither tree is not
			// searchable, and the index sweep would remove its store. Checked
			// before the model loads.
			exists, err := dest.ProjectExists(project)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp migrate mempalace: could not check project %q: %v\n", project, err)
				return cli.ExitSystem
			}
			if !exists {
				fmt.Fprintf(os.Stderr, "vp migrate mempalace: project %q is not in the vault; import into an existing project\n", project)
				return cli.ExitUser
			}

			if code := gateMigration("migrate mempalace", dest.Root, !dryRun); code != cli.ExitOK {
				return code
			}

			// Only a real run with something to embed needs the model. A dry
			// run embeds nothing, and entities and triples need no vectors.
			var (
				emb     embedder.Embedder
				eng     *search.Engine
				cleanup = func() {}
			)
			if !dryRun && export.EmbeddableDrawers() > 0 {
				emb, eng, cleanup, err = setupEmbedder(dest, cfg)
				if err != nil {
					fmt.Fprintf(os.Stderr, "vp migrate: %v\n", err)
					return cli.ExitSystem
				}
			}
			defer cleanup()

			if dryRun {
				fmt.Fprintln(os.Stderr, dryRunNotice)
			}
			fmt.Fprintln(os.Stderr, "Importing MemPalace data...")

			var writers migrate.CacheWriterSource
			if eng != nil {
				writers = eng
			}
			result, err := migrate.ImportMemPalace(
				context.Background(), dest, project, writers, emb, export,
				migrate.ImportOptions{
					DryRun:   dryRun,
					Progress: migrateProgressFunc(),
				},
			)
			if err != nil {
				fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
				return cli.ExitSystem
			}

			printMemPalaceResult(result, dryRun)
			fmt.Fprintln(os.Stderr, mempalaceDayLine(result))
			if !dryRun {
				fmt.Fprint(os.Stderr, mempalaceCaveat(result))
			}
			return importExit(result)
		},
	}
}

// printMemPalaceResult prints a mempalace import's summary: batches and
// records, never the vibevault summary's projects and sessions, which a
// mempalace import has none of.
func printMemPalaceResult(r migrate.ImportResult, dryRun bool) {
	if dryRun {
		fmt.Fprintf(os.Stderr, "\nWould import: %s, %d drawers, %d entities, %d triples",
			countOf(r.BatchesCommitted, "batch", "batches"), r.DrawersCreated, r.EntitiesCreated, r.TriplesCreated)
	} else {
		fmt.Fprintf(os.Stderr, "\nDone: %s committed, %d already imported, %d drawers, %d entities, %d triples",
			countOf(r.BatchesCommitted, "batch", "batches"), r.BatchesSkipped, r.DrawersCreated, r.EntitiesCreated, r.TriplesCreated)
	}
	if r.DrawersSkippedBlank > 0 {
		fmt.Fprintf(os.Stderr, "; %s skipped", countOf(r.DrawersSkippedBlank, "blank drawer", "blank drawers"))
	}
	if len(r.Errors) > 0 {
		fmt.Fprintf(os.Stderr, " (%s)", countOf(len(r.Errors), "error", "errors"))
	}
	fmt.Fprintln(os.Stderr)
}

// mempalaceDayLine says which day every batch of the import carries, and
// where it came from; when no timestamp in the export parsed, it says so
// rather than leaving the epoch to look like a real date.
func mempalaceDayLine(r migrate.ImportResult) string {
	switch r.StartDaySource {
	case migrate.StartDayFromFiledAt:
		return fmt.Sprintf("Every batch is dated %s, the earliest drawer filed_at in the export.", r.StartDay)
	case migrate.StartDayFromValidFrom:
		return fmt.Sprintf("No drawer has a parseable filed_at: every batch is dated %s, the earliest triple valid_from in the export.", r.StartDay)
	default:
		return fmt.Sprintf("No drawer filed_at or triple valid_from in the export parsed as a date: every batch is dated %s, a fixed epoch.", r.StartDay)
	}
}

// mempalaceCaveat is what a mempalace import's output must say (task
// importers-write-the-frozen-tracked-corpus, Scope 4 and plan revision R-2).
// It names no command: the full index rebuild it warns about is not the
// operator's to run on a live vault from this output.
func mempalaceCaveat(r migrate.ImportResult) string {
	var b strings.Builder
	b.WriteString("\nThis import is single-host and not tracked: it lives in this host's local index only, " +
		"and no other host will have it.\n")
	b.WriteString("It has no archive: if the project's chunk recipe changes (chunks.fingerprint), the project " +
		"is marked stale and the next full index rebuild discards this import. Keep the export file: " +
		"re-running the import from it is the only way to restore it.\n")
	if r.LedgerCreated {
		b.WriteString("This import created the project's index ledger on this host: the project's existing " +
			"tracked archives were recorded as historical backlog, which a later full index rebuild indexes.\n")
	}
	return b.String()
}

// openMigrateDestination opens the canonical write target — always the
// config `vault_path`-rooted vault (honoring any cwd-local override) — and
// loads its config. This is where all migration writes land.
func openMigrateDestination() (*storage.Vault, storage.Config, error) {
	vault, err := openProjectVault()
	if err != nil {
		return nil, storage.Config{}, fmt.Errorf("open vault: %w", err)
	}

	cfg, err := vault.LoadConfig("")
	if err != nil {
		return nil, storage.Config{}, fmt.Errorf("load config: %w", err)
	}

	return vault, cfg, nil
}

// openMigrateSource resolves the read source for a migration. When
// vaultPath is set, it returns a new Vault rooted at the resolved
// (tilde-expanded, absolute) path; otherwise it returns dest, so the
// shared-vault (in-place) case reuses the destination pointer.
func openMigrateSource(vaultPath string, dest *storage.Vault) (*storage.Vault, error) {
	if vaultPath == "" {
		return dest, nil
	}
	resolved, err := expandAndAbsPath(vaultPath)
	if err != nil {
		return nil, fmt.Errorf("resolve --vault-path: %w", err)
	}
	return storage.NewVault(resolved), nil
}

// dryRunNotice is the stderr line both migrate subcommands print on a dry
// run. It names the model because not loading it is the point: a preview must
// never cost a ~90 MB download.
const dryRunNotice = "Dry run — no data will be written and the embedding model is not loaded."

// migrateInputExit maps an error from reading a migration's INPUT — the
// mempalace export's load, or the vibevault source's Projects/ stat — to an
// exit code. Not-found, a directory where a file was expected (fs.ErrInvalid),
// and malformed JSON are the operator's to fix by retyping: ExitUser.
// Everything else (permission, I/O, ENOTDIR) is ExitSystem, per
// internal/cli/command.go.
//
// It is scoped to those two input checks. Applied to an import's own errors it
// would misreport, say, a mid-import ENOENT from a vault write as a user error.
func migrateInputExit(err error) int {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) ||
		errors.As(err, &syn) || errors.As(err, &typ) {
		return cli.ExitUser
	}
	return cli.ExitSystem
}

// checkMigrateSource confirms the vibevault source root holds a Projects/
// directory, printing the refusal and returning its exit code when it does
// not (cli.ExitOK when it does). viaFlag says whether the root came from
// --vault-path, so the message blames the flag only when the operator typed
// one; an in-place run names the configured vault instead.
func checkMigrateSource(root string, viaFlag bool) int {
	projectsDir := filepath.Join(root, "Projects")
	info, err := os.Stat(projectsDir)
	if err == nil && !info.IsDir() {
		err = fmt.Errorf("%s is not a directory: %w", projectsDir, fs.ErrInvalid)
	}
	if err == nil {
		return cli.ExitOK
	}
	code := migrateInputExit(err)
	switch {
	case code != cli.ExitUser:
		fmt.Fprintf(os.Stderr, "vp migrate: source vault %s: %v\n", root, err)
	case viaFlag:
		fmt.Fprintf(os.Stderr, "vp migrate: source vault %s has no Projects/ directory (check --vault-path)\n", root)
	default:
		fmt.Fprintf(os.Stderr, "vp migrate: configured vault %s has no Projects/ directory; nothing to import\n", root)
	}
	return code
}

// migrateBanner formats the source/destination summary printed before
// every vibevault migration run. source and dest must be already-resolved
// absolute paths.
func migrateBanner(source, dest string) string {
	same := "no"
	if source == dest {
		same = "yes"
	}
	return fmt.Sprintf("Source:      %s\nDestination: %s\nSame vault:  %s\n", source, dest, same)
}

// confirmCrossVaultWrite gates a real (non-dry-run) migration that writes
// into a destination different from the source.
//
//   - same vault, dry run, or --yes → proceed (no prompt).
//   - TTY → prompt on promptOut, read a line from in, proceed on y/yes.
//   - non-TTY without --yes → refuse, returning an explanatory message.
//
// Returns (proceed, abortMsg); abortMsg is a user-facing reason to print
// when proceed is false (empty if no message is warranted).
func confirmCrossVaultWrite(sameVault, dryRun, yes, tty bool, source, dest string, in io.Reader, promptOut io.Writer) (bool, string) {
	if sameVault || dryRun || yes {
		return true, ""
	}
	if !tty {
		return false, "cross-vault migration into a different destination requires --yes (or a TTY to confirm)"
	}
	fmt.Fprintf(promptOut, "Write into %s (reading from %s)? [y/N]: ", dest, source)
	line, _ := bufio.NewReader(in).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, ""
	default:
		return false, "Aborted."
	}
}

// sourceHasOrphanMarkers reports whether the source vault holds
// per-project idempotency markers (palace/*/.local/imported-sessions.jsonl)
// that the destination lacks. After the source/destination split, markers
// are read from the destination, so orphaned source-side markers would no
// longer suppress re-processing. Returns false when the roots are identical.
func sourceHasOrphanMarkers(srcRoot, dstRoot string) bool {
	if srcRoot == dstRoot {
		return false
	}
	srcMarkers, _ := filepath.Glob(filepath.Join(srcRoot, "palace", "*", ".local", "imported-sessions.jsonl"))
	if len(srcMarkers) == 0 {
		return false
	}
	dstMarkers, _ := filepath.Glob(filepath.Join(dstRoot, "palace", "*", ".local", "imported-sessions.jsonl"))
	return len(dstMarkers) == 0
}

// parseCommaList splits a comma-separated flag value into a trimmed,
// non-empty slice. Returns nil for an empty input.
func parseCommaList(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// setupEmbedder creates the vault's embedder (through newVaultEmbedder) and a
// search engine for migration. Callers invoke it only for a real run that will
// embed, and only after every input has been validated: it loads the model,
// which on a cold cache is a ~90 MB download.
func setupEmbedder(vault *storage.Vault, cfg storage.Config) (embedder.Embedder, *search.Engine, func(), error) {
	emb, err := newVaultEmbedder(vault, cfg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("embedder: %w", err)
	}

	eng := search.NewEngine(emb, vault, cfg, search.WithConfigFor(vault.LoadConfig))

	cleanup := func() {
		eng.Close()
		emb.Close()
	}
	return emb, eng, cleanup, nil
}

// migrateProgressFunc returns a progress callback that prints to stderr.
func migrateProgressFunc() migrate.ProgressFunc {
	var lastProject string
	return func(evt migrate.ProgressEvent) {
		switch evt.Type {
		case migrate.ProgressProjectStart:
			lastProject = evt.Project
			fmt.Fprintf(os.Stderr, "  %s:\n", evt.Project)
		case migrate.ProgressSessionDone:
			fmt.Fprintf(os.Stderr, "    %s%s\n", progressLabel(evt), progressCount(evt))
		case migrate.ProgressSessionSkip:
			fmt.Fprintf(os.Stderr, "    %s (skipped)%s\n", progressLabel(evt), progressCount(evt))
		case migrate.ProgressProjectDone:
			// newline between projects handled by next ProjectStart
		case migrate.ProgressError:
			if evt.File != "" {
				fmt.Fprintf(os.Stderr, "    ERROR (%s) %s: %s\n", lastProject, evt.File, evt.Message)
			} else {
				fmt.Fprintf(os.Stderr, "    ERROR (%s): %s\n", lastProject, evt.Message)
			}
		}
	}
}

// progressLabel names a progress event's item: its session id, else its
// message (a mempalace batch).
func progressLabel(evt migrate.ProgressEvent) string {
	if evt.SessionID != "" {
		return evt.SessionID
	}
	return evt.Message
}

// progressCount is " [i/n]", or nothing for an event that carries no count:
// a "[0/0]" would claim a position the event does not have.
func progressCount(evt migrate.ProgressEvent) string {
	if evt.Total <= 0 {
		return ""
	}
	return fmt.Sprintf(" [%d/%d]", evt.Current, evt.Total)
}

// migrateProgressFuncDeferred wraps migrateProgressFunc with a one-shot
// "Importing VibeVault sessions..." banner emitted on the first
// project-start event — so the scan/prompt phase can complete first.
func migrateProgressFuncDeferred() migrate.ProgressFunc {
	inner := migrateProgressFunc()
	var banner bool
	return func(evt migrate.ProgressEvent) {
		if !banner && evt.Type == migrate.ProgressProjectStart {
			fmt.Fprintln(os.Stderr, "Importing VibeVault data...")
			banner = true
		}
		inner(evt)
	}
}

// printMigrateResult prints the migration summary to stderr.
func printMigrateResult(result migrate.ImportResult, dryRun bool) {
	prefix := "Done"
	if dryRun {
		prefix = "Would import"
	}
	fmt.Fprintf(os.Stderr, "\n%s: %d projects, %d sessions imported, %d skipped, %d drawers, %d entities, %d triples",
		prefix,
		result.ProjectsScanned,
		result.SessionsImported,
		result.SessionsSkipped,
		result.DrawersCreated,
		result.EntitiesCreated,
		result.TriplesCreated,
	)
	if len(result.Errors) > 0 {
		fmt.Fprintf(os.Stderr, " (%d errors)", len(result.Errors))
	}
	fmt.Fprintln(os.Stderr)

	if len(result.SlugRemap) > 0 {
		fmt.Fprintln(os.Stderr, "\nSlug remap (collisions resolved):")
		keys := make([]string, 0, len(result.SlugRemap))
		for k := range result.SlugRemap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(os.Stderr, "  %s → %s\n", k, result.SlugRemap[k])
		}
	}

	printAgentctxResult(result.Agentctx, dryRun)

	if result.SessionsEmpty > 0 {
		fmt.Fprintf(os.Stderr, "%d sessions were empty: no archive.\n", result.SessionsEmpty)
	}
	if !dryRun && result.ArchivesWritten > 0 {
		fmt.Fprintln(os.Stderr, archivedNotice(result.ArchivesWritten, result.KnowledgeArchived))
	}
}

// archivedNotice is a vibevault import's last line. It speaks of the
// archives, not the sessions: on an in-place import the session notes are
// already in Projects/<slug>/sessions/ and the search engine's note corpus
// serves their text, while the archives' transcripts are indexed by nothing
// yet. It names no command and claims no indexing: the host-local pending-archive ingester, which indexes
// archives, depends on this import and does not exist yet, and the operator
// warning forbids a transcript backfill (vp_refresh_index) on a live vault
// (task importers-write-the-frozen-tracked-corpus, plan revision R-2).
//
// n counts every archive written, knowledge of them the knowledge.md
// archives: those are not sessions, so they are counted apart.
func archivedNotice(n, knowledge int) string {
	const tail = "; the archives are not indexed on this host until a later release indexes archives; nothing to run now."
	sessions := n - knowledge
	if knowledge == 0 {
		return fmt.Sprintf("\n%s archived%s", countOf(sessions, "session", "sessions"), tail)
	}
	k := "knowledge.md"
	if knowledge > 1 {
		k = fmt.Sprintf("%d knowledge.md files", knowledge)
	}
	return fmt.Sprintf("\n%s written (%s, %s)%s", countOf(n, "archive", "archives"), countOf(sessions, "session", "sessions"), k, tail)
}

// countOf is n with the singular or plural noun.
func countOf(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// printAgentctxResult renders the agentctx file-copy summary. It is a no-op
// when --agentctx was not requested (zero counts, no skips). Crown-jewel
// skips are surfaced LOUDLY and individually so a scaffold placeholder can
// never silently shadow real history.
func printAgentctxResult(a migrate.AgentctxResult, dryRun bool) {
	if a.Copied == 0 && a.Skipped == 0 {
		return
	}
	verb := "copied"
	if dryRun {
		verb = "would copy"
	}
	fmt.Fprintf(os.Stderr, "\nAgentctx: %d files %s, %d skipped (present), %d bytes\n",
		a.Copied, verb, a.Skipped, a.Bytes)

	if len(a.CrownJewelSkipped) > 0 {
		fmt.Fprintln(os.Stderr, "\n  WARNING — crown-jewel files already present, NOT overwritten:")
		for _, p := range a.CrownJewelSkipped {
			fmt.Fprintf(os.Stderr, "    %s (skipped)\n", p)
		}
		fmt.Fprintln(os.Stderr, "  Verify these by content; re-run with --force to re-seed from source.")
	}

	if dryRun {
		if len(a.CopiedPaths) > 0 {
			fmt.Fprintln(os.Stderr, "\n  Planned agentctx copies:")
			for _, p := range a.CopiedPaths {
				fmt.Fprintf(os.Stderr, "    %s\n", p)
			}
		}
		if len(a.SkippedPaths) > 0 {
			fmt.Fprintln(os.Stderr, "\n  Skipped (already present):")
			for _, p := range a.SkippedPaths {
				fmt.Fprintf(os.Stderr, "    %s\n", p)
			}
		}
	}
}
