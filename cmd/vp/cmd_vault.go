// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/cli"
	"github.com/suykerbuyk/vibe-palace/internal/indexstore"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
	"github.com/suykerbuyk/vibe-palace/internal/vaultfs"
)

var vaultDryRunFlag = []cli.FlagDef{
	{Name: "--dry-run", Help: "Print git commands without executing"},
	vaultRootFlag,
}

// vaultSyncFlags is dedicated to `vault sync`: it carries --no-tidy in addition
// to --dry-run, and must NOT be shared with pull/push (which never tidy).
var vaultSyncFlags = []cli.FlagDef{
	{Name: "--dry-run", Help: "Print git commands without executing"},
	{Name: "--no-tidy", Help: "Skip the implicit capture-artifact tidy; raw pull+push (refuses on any dirt)"},
	vaultRootFlag,
}

func cmdVault() *cli.Command {
	return &cli.Command{
		Name:        "vault",
		Synopsis:    "vp vault <command> [flags]",
		Description: "Manage the vault git repository. The vault stores all palace data in a git-tracked directory for versioning and multi-machine sync.",
	}
}

func cmdVaultPull() *cli.Command {
	// Run hands c to vaultRootFor, which reads its registered MutatesVault.
	var c *cli.Command
	c = &cli.Command{
		Name:        "vault pull",
		Synopsis:    "vp vault pull [--dry-run] [--vault PATH|LABEL]",
		Description: "Pull from all configured vault remotes.",
		Flags:       vaultDryRunFlag,
		Examples: []cli.Example{
			{Cmd: "vp vault pull", Comment: "Pull from all remotes"},
			{Cmd: "vp vault pull --dry-run", Comment: "Preview pull commands without executing"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultDryRunFlag, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault pull: %v\n", err)
				return cli.ExitUser
			}
			// git_enabled refuses here, before the dry-run split and ListRemotes.
			root, code := vaultRootForBinding(c, fv, "pull", true)
			if code != cli.ExitOK {
				return code
			}
			// storage.ListRemotes reports an empty repo as `(nil, nil)`. Refuse it
			// here: pullAll/pushAll iterate the slice, so zero remotes would exit OK
			// having contacted nothing.
			remotes, err := storage.ListRemotes(root)
			if err == nil && len(remotes) == 0 {
				err = fmt.Errorf("no git remotes configured in %s", root)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault pull: %v\n", err)
				return cli.ExitSystem
			}
			return pullAll(root, remotes, fv.Bool("--dry-run"))
		},
	}
	return c
}

func cmdVaultPush() *cli.Command {
	// Run hands c to vaultRootFor, which reads its registered MutatesVault.
	var c *cli.Command
	c = &cli.Command{
		Name:        "vault push",
		Synopsis:    "vp vault push [--dry-run] [--vault PATH|LABEL]",
		Description: "Push to all configured vault remotes. Requires clean vault state.",
		Flags:       vaultDryRunFlag,
		Examples: []cli.Example{
			{Cmd: "vp vault push", Comment: "Push to all remotes"},
			{Cmd: "vp vault push --dry-run", Comment: "Preview push commands without executing"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultDryRunFlag, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault push: %v\n", err)
				return cli.ExitUser
			}
			// git_enabled refuses here, before the dry-run split and ListRemotes.
			root, code := vaultRootForBinding(c, fv, "push", true)
			if code != cli.ExitOK {
				return code
			}
			// storage.ListRemotes reports an empty repo as `(nil, nil)`. Refuse it
			// here: pullAll/pushAll iterate the slice, so zero remotes would exit OK
			// having contacted nothing.
			remotes, err := storage.ListRemotes(root)
			if err == nil && len(remotes) == 0 {
				err = fmt.Errorf("no git remotes configured in %s", root)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault push: %v\n", err)
				return cli.ExitSystem
			}
			return pushAll(root, remotes, fv.Bool("--dry-run"))
		},
	}
	return c
}

func cmdVaultSync() *cli.Command {
	// Run hands c to vaultRootFor, which reads its registered MutatesVault.
	var c *cli.Command
	c = &cli.Command{
		Name:     "vault sync",
		Synopsis: "vp vault sync [--dry-run] [--no-tidy] [--vault PATH|LABEL]",
		Description: "Tidy capture artifacts, then pull and push all configured vault " +
			"remotes. By default sync classifies the working tree, commits ONLY " +
			"capture artifacts (never git add -A), then pulls and pushes — refusing " +
			"up front on genuine non-artifact dirt. --no-tidy restores the raw " +
			"behavior: a plain pull+push that refuses on any uncommitted changes.",
		Flags: vaultSyncFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault sync", Comment: "Tidy capture artifacts, then pull and push all remotes"},
			{Cmd: "vp vault sync --dry-run", Comment: "Preview the sweep and sync without committing or executing"},
			{Cmd: "vp vault sync --no-tidy", Comment: "Raw pull+push (refuses on any dirt)"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultSyncFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault sync: %v\n", err)
				return cli.ExitUser
			}
			// git_enabled refuses here, before the dry-run split and ListRemotes.
			root, code := vaultRootForBinding(c, fv, "sync", true)
			if code != cli.ExitOK {
				return code
			}
			// storage.ListRemotes reports an empty repo as `(nil, nil)`. Refuse it
			// here: pullAll/pushAll iterate the slice, so zero remotes would exit OK
			// having contacted nothing.
			remotes, err := storage.ListRemotes(root)
			if err == nil && len(remotes) == 0 {
				err = fmt.Errorf("no git remotes configured in %s", root)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault sync: %v\n", err)
				return cli.ExitSystem
			}

			noTidy := fv.Bool("--no-tidy")
			dryRun := fv.Bool("--dry-run")

			// --no-tidy: the exact old behavior — raw pull then push, honoring
			// dry-run. The push guard refuses on any uncommitted changes.
			if noTidy {
				if code := pullAll(root, remotes, dryRun); code != cli.ExitOK {
					return code
				}
				return pushAll(root, remotes, dryRun)
			}

			// --dry-run (tidy path): commit NOTHING. Classify and print the
			// sweep/report split, then preview the network with dry-run pull+push.
			if dryRun {
				scan, refused, refusal := storage.SyncPreview(root)
				if scan == nil {
					fmt.Fprintf(os.Stderr, "vp vault sync: %v\n", refusal)
					return cli.ExitSystem
				}
				// Above the dirt list, same contract as `vault tidy`. `root`
				// is the value the git_enabled preflight bound at the top of this Run —
				// not a re-resolution. Only the --dry-run tidy path prints a
				// dirt list, so this is the only sync branch that needs it.
				printVaultRoot(os.Stdout, root)
				printTidyList("Would sweep", scan.Swept)
				printTidyReported(scan)
				// A real sync refuses here, before any network I/O (genuine dirt
				// first, then the U1 commit guard), so the preview stops here too,
				// with the real run's exit code for that refusal.
				if refusal != nil {
					fmt.Fprintf(os.Stderr, "vp vault sync: a real run would refuse: %v\n", refusal)
					if refused {
						return cli.ExitUser
					}
					return cli.ExitSystem
				}
				if code := pullAll(root, remotes, true); code != cli.ExitOK {
					return code
				}
				return pushAll(root, remotes, true)
			}

			// Default: tidy-then-sync via the shared orchestration.
			res, err := storage.SyncVault(root, remotes)
			// A pull is how this host learns a project left the vault: the index sweep
			// removes its host-local index store now that no vault lock is held.
			indexstore.ReapGoneProjects(context.Background(), storage.NewVault(root))
			if res.Committed {
				fmt.Fprintf(os.Stderr, "swept %d capture artifact%s before sync\n", len(res.Swept), plural(len(res.Swept)))
			}
			if n := len(res.Deferred); n > 0 {
				pairs := "pairs"
				if n == 1 {
					pairs = "pair"
				}
				fmt.Printf("Deferred %d incomplete transcript %s (manifest pending) — left for the next sweep\n", n, pairs)
			}
			if note := storage.OrphanedNotice(res.Orphaned); note != "" {
				fmt.Println(note)
			}
			if res.Pull != nil {
				printPullOutput(remotes, res.Pull)
			}
			if res.Push != nil {
				printPushOutput(remotes, res.Push)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault sync: %v\n", err)
				if res.Refused {
					return cli.ExitUser
				}
				return cli.ExitSystem
			}
			return cli.ExitOK
		},
	}
	return c
}

// plural returns "s" for any count other than 1, for terse pluralization in
// human-readable output.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

var vaultCommitFlags = []cli.FlagDef{
	{Name: "--paths", Arg: "LIST", Help: "Comma-separated vault-relative paths to stage and commit (required)"},
	{Name: "--message", Arg: "MSG", Help: "Commit message (required)"},
	{Name: "--push", Help: "Push to all configured remotes after committing"},
	vaultRootFlag,
}

func cmdVaultCommit() *cli.Command {
	// Run hands c to vaultRootFor, which reads its registered MutatesVault.
	var c *cli.Command
	c = &cli.Command{
		Name:        "vault commit",
		Synopsis:    "vp vault commit --paths <p1,p2,...> --message <msg> [--push] [--vault PATH|LABEL]",
		Description: "Stage and commit ONLY the named vault-relative paths (never git add -A), with a hostname-stamped message. Other dirty files are left untouched. Pass --push to also push to all configured remotes.",
		Flags:       vaultCommitFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault commit --paths Projects/foo/resume.md --message 'wrap foo'", Comment: "Commit one file locally"},
			{Cmd: "vp vault commit --paths Projects/foo/resume.md,Projects/foo/knowledge.md --message 'wrap' --push", Comment: "Commit two files and push"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultCommitFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault commit: %v\n", err)
				return cli.ExitUser
			}
			var paths []string
			for p := range strings.SplitSeq(fv.Get("--paths"), ",") {
				if p = strings.TrimSpace(p); p != "" {
					paths = append(paths, p)
				}
			}
			if len(paths) == 0 {
				fmt.Fprintln(os.Stderr, "vp vault commit: --paths is required (comma-separated)")
				return cli.ExitUser
			}
			message := fv.Get("--message")
			if message == "" {
				fmt.Fprintln(os.Stderr, "vp vault commit: --message is required")
				return cli.ExitUser
			}
			// git_enabled refuses here, before the dry-run split and ListRemotes.
			root, code := vaultRootForBinding(c, fv, "commit", true)
			if code != cli.ExitOK {
				return code
			}
			push := fv.Bool("--push")
			res, err := storage.CommitAndPushPaths(root, message, paths, push)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault commit: %v\n", err)
				return cli.ExitSystem
			}
			for _, sp := range res.SkippedPaths {
				reason := "absent"
				if r, ok := res.SkipReasons[sp]; ok {
					reason = r
				}
				fmt.Fprintf(os.Stderr, "Skipped (%s): %s\n", reason, sp)
			}
			if res.CommitSHA == "" {
				fmt.Fprintln(os.Stderr, "vp vault commit: nothing to commit for the given paths")
				return cli.ExitOK
			}
			fmt.Fprintf(os.Stderr, "Committed %s\n", res.CommitSHA)
			if push {
				for remote, rerr := range res.RemoteResults {
					if rerr != nil {
						fmt.Fprintf(os.Stderr, "  push %s: %v\n", remote, rerr)
					} else {
						fmt.Fprintf(os.Stderr, "  push %s: ok\n", remote)
					}
				}
				// Stranded AND partial both fail here. Gating on Stranded() alone —
				// which only fires when NO remote succeeded — meant a 1-of-2 remote
				// failure exited 0 with the failure printed and then contradicted.
				if v := storage.RemoteVerdict(storage.OpPush, res.RemoteResults, res.CommitSHA); v != "" {
					fmt.Fprintln(os.Stderr, v)
					return cli.ExitSystem
				}
			}
			return cli.ExitOK
		},
	}
	return c
}

var vaultTidyFlags = []cli.FlagDef{
	{Name: "--dry-run", Help: "Classify dirt and print what would be swept, without committing anything"},
	{Name: "--no-push", Help: "Commit the swept artifacts locally without pushing to remotes"},
	vaultRootFlag,
}

// printVaultRoot renders the vault a command acted on, above the paths it
// qualifies. It is the ONLY definition of this line: `vault status`, `vault
// tidy`, `vault sync --dry-run` and the three migrate commands all route here,
// so the spelling cannot drift between surfaces.
//
// Callers pass the root they ALREADY resolved. Do not re-resolve inside this
// helper: a second resolution can bind a different vault than the one that
// produced the output being qualified.
//
// It takes an io.Writer because the call sites disagree about their sink —
// `vault status` and the vault subcommands write to stdout, while the migrate
// family writes to an injected writer its tests capture.
func printVaultRoot(w io.Writer, root string) {
	fmt.Fprintf(w, "Vault: %s\n", root)
}

// printTidyList prints a counted, indented "label (N):" block for a set of
// tidy paths. An empty set still prints its header (with count 0) so the
// sweep/report split is always visible.
func printTidyList(label string, paths []string) {
	fmt.Printf("%s (%d):\n", label, len(paths))
	for _, p := range paths {
		fmt.Printf("  %s\n", p)
	}
}

// printTidyReported splits the full Reported catch-all into expected user-memory
// (committed later by wrap/SessionEnd) and genuinely-unexpected dirt, so the
// "needs your eyes" warning isn't diluted by routine memory writes. The memory
// block is only printed when non-empty (it is the expected case, not a warning);
// the dirt warning header always prints so the report is always visible.
func printTidyReported(res *storage.TidyResult) {
	userContent := make(map[string]bool, len(res.ReportedUserContent))
	for _, p := range res.ReportedUserContent {
		userContent[p] = true
	}
	var dirt []string
	for _, p := range res.Reported {
		if !userContent[p] {
			dirt = append(dirt, p)
		}
	}
	printTidyList("Reported — needs your eyes", dirt)
	if len(res.ReportedUserContent) > 0 {
		printTidyList("User-memory pending commit (committed by wrap/SessionEnd)", res.ReportedUserContent)
	}
	if len(res.LeftDeparted) > 0 {
		printTidyList("Left untouched — under a departed project (the departure record wins; this vault never commits them)", res.LeftDeparted)
	}
	// In-flight transcript halves are neither dirt nor swept: their manifest is
	// still pending, so they are left for the next sweep. One-line notice only.
	if n := len(res.Deferred); n > 0 {
		pairs := "pairs"
		if n == 1 {
			pairs = "pair"
		}
		fmt.Printf("Deferred %d incomplete transcript %s (manifest pending) — left for the next sweep\n", n, pairs)
	}
	if note := storage.OrphanedNotice(res.Orphaned); note != "" {
		fmt.Println(note)
	}
}

func cmdVaultTidy() *cli.Command {
	// Run hands c to vaultRootFor, which reads its registered MutatesVault.
	var c *cli.Command
	c = &cli.Command{
		Name:     "vault tidy",
		Synopsis: "vp vault tidy [--dry-run] [--no-push] [--vault PATH|LABEL]",
		Description: "Scan the whole vault and commit ONLY classified capture artifacts " +
			"(session summaries, transcript archives, knowledge-graph entities/triples, " +
			"and tracked .surface stamps; on a vault without the migration marker also " +
			"drawers and every KG record, on a migrated vault only authored KG records " +
			"and never drawers) with a hostname-stamped message. " +
			"git add -A is NEVER used: every other dirty file is reported for your eyes " +
			"and left untouched. By default the tidy commit is pushed to all configured " +
			"remotes (downgrading to a local-only commit when none are configured); " +
			"--no-push commits locally only, and --dry-run classifies without committing.",
		Flags: vaultTidyFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault tidy --dry-run", Comment: "Preview the sweep/report split without committing"},
			{Cmd: "vp vault tidy --no-push", Comment: "Commit swept artifacts locally only"},
			{Cmd: "vp vault tidy", Comment: "Commit swept artifacts and push to all remotes"},
			{Cmd: "vp vault tidy --no-push --vault ~/scratch/vault-copy", Comment: "Rehearse against a throwaway copy without redirecting config"},
			{Cmd: "vp vault tidy --dry-run --vault team", Comment: "Act on the vault registered as team (a directory here is ./team)"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultTidyFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault tidy: %v\n", err)
				return cli.ExitUser
			}
			// git_enabled refuses here, before the dry-run split and ListRemotes.
			root, code := vaultRootForBinding(c, fv, "tidy", true)
			if code != cli.ExitOK {
				return code
			}

			// Printed once, BEFORE the dry-run/apply split, so it is the first
			// line of output on either path and sits above every relative path
			// the command goes on to print. A root rendered below the paths it
			// qualifies does not close the reporting gap. This is the root
			// git_enabled preflight already bound — never a second resolution.
			printVaultRoot(os.Stdout, root)

			// --dry-run: classify only, never commit.
			if fv.Bool("--dry-run") {
				res, err := storage.TidyPreview(root)
				if res == nil {
					fmt.Fprintf(os.Stderr, "vp vault tidy: %v\n", err)
					return cli.ExitSystem
				}
				printTidyList("Would sweep", res.Swept)
				printTidyReported(res)
				fmt.Println("dry run: nothing was committed")
				// The real run's verdict and exit code: it refuses (the U1
				// commit guard), so the preview says so and exits as it would.
				if err != nil {
					fmt.Fprintf(os.Stderr, "vp vault tidy: a real run would refuse: %v\n", err)
					return cli.ExitSystem
				}
				return cli.ExitOK
			}

			res, err := storage.TidyVault(root, !fv.Bool("--no-push"))
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault tidy: %v\n", err)
				return cli.ExitSystem
			}
			if res.Committed {
				artifacts := "artifacts"
				if len(res.Swept) == 1 {
					artifacts = "artifact"
				}
				fmt.Printf("Swept %d %s (commit %s)\n", len(res.Swept), artifacts, res.CommitSHA)
			} else {
				fmt.Println("nothing to sweep")
			}
			// Reported dirt always needs human eyes — show it even on a no-op.
			printTidyReported(res)
			if res.PushDowngraded {
				fmt.Println("no remotes configured — committed locally only")
			}
			for remote, rerr := range res.RemoteResults {
				if rerr != nil {
					fmt.Printf("  push %s: %v\n", remote, rerr)
				} else {
					fmt.Printf("  push %s: ok\n", remote)
				}
			}
			if v := storage.RemoteVerdict(storage.OpPush, res.RemoteResults, res.CommitSHA); v != "" {
				fmt.Fprintln(os.Stderr, v)
				return cli.ExitSystem
			}
			return cli.ExitOK
		},
	}
	return c
}

// ---------------------------------------------------------------------------
// vault status — read-only sync + dirt snapshot.
//
// Versioned JSON report parallel to `vp check --json`: a Version field plus a
// typed payload. Producing it never commits, pushes, or mutates the working
// tree; the default per-remote `git fetch` only updates .git tracking refs so
// behind counts are real. --no-fetch is the fast cached path (behind unknown).
// ---------------------------------------------------------------------------

var vaultStatusFlags = []cli.FlagDef{
	{Name: "--json", Help: "Output the versioned status report as JSON"},
	{Name: "--no-fetch", Help: "Skip the per-remote git fetch (fast cached path); behind counts are reported as unknown"},
	vaultRootFlag,
}

// humanAge renders a coarse, readable age for a fetch timestamp (e.g. "3h ago").
// Returns "" for the zero time so callers can omit the hint entirely.
func humanAge(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours())/24)
	}
}

// remoteAge renders the fetch-age hint for a RemoteStatusJSON, dereferencing the
// optional LastFetched pointer (nil → "" so callers omit the hint entirely).
func remoteAge(st storage.RemoteStatusJSON) string {
	if st.LastFetched == nil {
		return ""
	}
	return humanAge(*st.LastFetched)
}

// printVaultRemoteLine renders one human-readable remote status line.
func printVaultRemoteLine(st storage.RemoteStatusJSON) {
	if !st.Reachable {
		fmt.Printf("%s: unreachable", st.Remote)
		if age := remoteAge(st); age != "" {
			fmt.Printf(" (last fetch %s)", age)
		}
		fmt.Println()
		return
	}
	switch {
	case st.RemoteEmpty:
		fmt.Printf("%s: remote is empty — %d commit(s) to publish (run `vp vault sync`)\n", st.Remote, st.Ahead)
	case st.Diverged:
		fmt.Printf("%s: DIVERGED — ahead %d, behind %d\n", st.Remote, st.Ahead, st.Behind)
	case st.Ahead > 0:
		// Only claim UNPUSHED when the count came from the live remote. A count
		// against a stale tracking ref is the phantom that made 191 report four
		// unpushed commits five times and write it into resume.md.
		if st.AheadKnown {
			fmt.Printf("%s: ahead %d — UNPUSHED", st.Remote, st.Ahead)
		} else {
			fmt.Printf("%s: ahead %d UNVERIFIED — from the cached tracking ref, which is not the remote; "+
				"confirm with `git ls-remote` or a fetch before recording it", st.Remote, st.Ahead)
		}
		if st.BehindKnown {
			fmt.Printf(" (behind %d)\n", st.Behind)
		} else {
			fmt.Printf(" (behind unknown — run without --no-fetch")
			if age := remoteAge(st); age != "" {
				fmt.Printf("; last fetch %s", age)
			}
			fmt.Println(")")
		}
	case st.BehindKnown && st.Behind > 0:
		fmt.Printf("%s: BEHIND %d — run `vp vault pull`\n", st.Remote, st.Behind)
	case st.BehindKnown:
		fmt.Printf("%s: in sync\n", st.Remote)
	default:
		// Behind unknown (cached / --no-fetch path).
		fmt.Printf("%s: ahead 0 (behind unknown — run without --no-fetch", st.Remote)
		if age := remoteAge(st); age != "" {
			fmt.Printf("; last fetch %s", age)
		}
		fmt.Println(")")
	}
}

func cmdVaultStatus() *cli.Command {
	// Run hands c to vaultRootFor, which reads its registered MutatesVault.
	var c *cli.Command
	c = &cli.Command{
		Name:     "vault status",
		Synopsis: "vp vault status [--json] [--no-fetch] [--vault PATH|LABEL]",
		Description: "Report the vault's sync state against every configured remote " +
			"(ahead/unpushed, behind, diverged, reachable, or empty and awaiting its first publish) plus working-tree dirt " +
			"(the tidy sweep/report split). Read-only: never commits, pushes, or " +
			"touches the working tree. By default it runs a bounded per-remote " +
			"`git fetch` (network) so behind counts are real; --no-fetch is the fast " +
			"cached path that reports behind as unknown.",
		Flags: vaultStatusFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault status", Comment: "Fetch and report sync state for all remotes"},
			{Cmd: "vp vault status --no-fetch", Comment: "Fast cached report (behind unknown)"},
			{Cmd: "vp vault status --json", Comment: "Emit the versioned report as JSON"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultStatusFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault status: %v\n", err)
				return cli.ExitUser
			}
			// git_enabled refuses here, before the dry-run split and ListRemotes.
			root, code := vaultRootForBinding(c, fv, "report vault status", false)
			if code != cli.ExitOK {
				return code
			}
			fetch := !fv.Bool("--no-fetch")
			if fetch {
				switch mirror, err := storage.RegisteredMirror(root); {
				case err != nil:
					fetch = false
					fmt.Fprintf(os.Stderr, "note: the host registry cannot say whether this vault is a mirror, so it was not fetched; counts are cached: %v\n", err)
				case mirror:
					fetch = false
					fmt.Fprintln(os.Stderr, "note: this vault is a registered mirror, so it was not fetched (a fetch writes into it); counts are cached")
				}
			}

			report, err := storage.BuildStatusReport(root, fetch)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault status: %v\n", err)
				return cli.ExitSystem
			}

			if fv.Bool("--json") {
				return printVaultJSON(report)
			}

			// Human-readable.
			printVaultRoot(os.Stdout, report.VaultPath)
			fmt.Printf("Identity: %s\n", formatVaultIdentity(report.ID, report.Name))
			fmt.Printf("Branch: %s\n", report.Branch)
			if len(report.Remotes) == 0 {
				fmt.Println("Remotes: none configured")
			} else {
				fmt.Println("Remotes:")
				for _, st := range report.Remotes {
					fmt.Print("  ")
					printVaultRemoteLine(st)
				}
			}

			dirt := report.Dirt
			if dirt.Clean() {
				fmt.Println("Working tree: clean")
			} else {
				fmt.Println("Working tree:")
				printTidyList("  Would sweep", dirt.Swept)
				printTidyReported(&storage.TidyResult{
					Reported:            dirt.Reported,
					ReportedUserContent: dirt.ReportedUserContent,
					Deferred:            dirt.Deferred,
					Orphaned:            dirt.Orphaned,
					LeftDeparted:        dirt.LeftDeparted,
				})
			}
			return cli.ExitOK
		},
	}
	return c
}

func vaultRoot() (string, error) {
	root, _, err := vaultRootWithSource()
	return root, err
}

// vaultRootWithSource resolves the GLOBAL vault root and the source that bound
// it, in ONE call, for callers that report which vault they acted on.
//
// It replaces an OpenVaultGlobal -> OpenVault("") -> VaultRoot("") chain that
// never computed a source at all. ResolveGlobalVaultPath reaches the same file
// by the same route — VaultConfigFilePath() then VaultRoot on it — so the root
// is unchanged and the deliberate cwd-ignoring binding this family relies on
// (TestOpenVaultGlobal_IgnoresCwdOverride) is untouched. The only difference is
// that the source now survives the call instead of being unavailable.
func vaultRootWithSource() (root, source string, err error) {
	return storage.ResolveGlobalVaultPath()
}

// vaultBindingRootWithSource resolves the vault root for the vault GIT family
// (pull/push/sync/commit/tidy/status) the cwd-aware way (ADR-012 rule 6, amended
// 2026-10-12): storage.ResolveVaultPath walks from the process working directory
// through the ADR-012 tiers — the nearest .vibe-palace.toml vault_path, then the
// global [project_vaults] entry for that marker's project, then the global
// vault_path — so `cd`-ing into a project operates on that project's own vault.
//
// It is DELIBERATELY not the fallback for vaultRootWithSource: the 7 file-CRUD
// commands, the surface gate (vaultRoot()) and the vault lifecycle commands
// (copy/rename/project-delete) stay global-only, because unifying them would
// change their binding to match the git family's.
func vaultBindingRootWithSource() (root, source string, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", fmt.Errorf("get working directory: %w", err)
	}
	return storage.ResolveVaultPath(cwd)
}

// reportVaultBinding prints which vault a file operation acted on, to STDERR.
//
// Stderr, not stdout, because `vp vault read` writes the file's bytes to stdout
// and a binding line there would corrupt every redirect and pipe. The operator
// at a terminal still sees it; a script reading stdout is unaffected. The --json
// surfaces carry the same two fields in band.
func reportVaultBinding(b vaultfs.VaultBinding) {
	fmt.Fprintf(os.Stderr, "vault_path = %s\n", b.VaultPath)
	fmt.Fprintf(os.Stderr, "vault_path source = %s\n", b.VaultPathSource)
}

func pullAll(root string, remotes []string, dryRun bool) int {
	if dryRun {
		for _, remote := range remotes {
			fmt.Fprintf(os.Stderr, "would run: git -C %s pull %s main\n", root, remote)
		}
		return cli.ExitOK
	}

	// storage.Pull attempts every remote and returns per-remote results plus the
	// captured git output; it never streams to stderr (so live streaming is lost)
	// and self-heals phantom Templates/commands/*.md dirt before the merge.
	res, err := storage.Pull(root, remotes)
	// A pull is how this host learns a project left the vault: the index sweep
	// removes its host-local index store now that no vault lock is held.
	indexstore.ReapGoneProjects(context.Background(), storage.NewVault(root))
	if err != nil {
		fmt.Fprintf(os.Stderr, "vp vault pull: %v\n", err)
		return cli.ExitSystem
	}

	printPullOutput(remotes, res)

	// ANY REMOTE FAILURE IS A FAILURE. This used to return ExitOK here — it printed
	// each failing remote and then told its caller everything was fine, so a `vp
	// vault pull` in a script, a hook or a restart flow succeeded while the host
	// quietly ran on stale vault state. The vault is synced across machines, and
	// this is the mechanism that is supposed to TELL you a machine is out of sync.
	if v := storage.RemoteVerdict(storage.OpPull, res.RemoteResults, ""); v != "" {
		fmt.Fprintln(os.Stderr, v)
		return cli.ExitSystem
	}
	return cli.ExitOK
}

func pushAll(root string, remotes []string, dryRun bool) int {
	// Dry-run executes nothing, so it must preview unconditionally and never fail
	// on tree state — the clean-state guard below is a precondition for an ACTUAL
	// push, not for printing what one would run. (Gating the preview here made
	// `vault sync --dry-run` on a vault dirty with capture artifacts print
	// "Would sweep N" and then error "commit before pushing" — contradicting the
	// tidy-then-sync the real run performs.)
	if dryRun {
		for _, remote := range remotes {
			fmt.Fprintf(os.Stderr, "would run: git -C %s push %s main\n", root, remote)
		}
		return cli.ExitOK
	}

	// Delegate the plain push loop to storage.PushPlain, which attempts every
	// remote and returns structured per-remote results. This trades live push
	// streaming for shared structured results — the same tradeoff Pull/pullAll
	// already made: the captured git output is re-printed to stderr below.
	//
	// PushPlain refuses a dirty tree itself (the refuse-on-dirty precheck lives
	// in storage once, shared with MCP); this front-end only presents it.
	res, err := storage.PushPlain(root, remotes)
	var dirty *storage.DirtyTreeError
	if errors.As(err, &dirty) {
		fmt.Fprintf(os.Stderr, "vp vault push: vault has uncommitted changes:\n%s\nCommit or stash changes before pushing.\n", dirty.Porcelain)
		return cli.ExitUser
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "vp vault push: %v\n", err)
		return cli.ExitSystem
	}

	printPushOutput(remotes, res)

	// Same rule as pull and commit: any remote failure is a failure. This loop used
	// to print the error and return ExitOK — a push that reached no remote at all
	// still reported success.
	if v := storage.RemoteVerdict(storage.OpPush, res.RemoteResults, "HEAD"); v != "" {
		fmt.Fprintln(os.Stderr, v)
		return cli.ExitSystem
	}
	return cli.ExitOK
}

// printPullOutput re-prints the captured per-remote pull output to stderr —
// `Pulling from <remote>...` followed by git's combined output and any per-remote
// failure. Shared by pullAll and the sync tidy path so both render identically.
func printPullOutput(remotes []string, res *storage.PullResult) {
	// A heal that FAILED is printed before the per-remote output so the reader
	// meets the cause before the merge failure it explains. Only failures are
	// rendered here: this front-end has never printed the HealedTemplates
	// successes that the MCP front-end does, and adding them is a separate,
	// unfiled asymmetry rather than part of this finding.
	for _, f := range res.FailedHeals {
		fmt.Fprintf(os.Stderr, "vp vault pull: [heal] FAILED to clear %s: %s — path is still dirty and may block the merge\n", f.Path, f.Reason)
	}
	for _, l := range res.Derived.Lines() {
		fmt.Fprintf(os.Stderr, "vp vault pull: %s\n", l)
	}
	for _, remote := range remotes {
		fmt.Fprintf(os.Stderr, "Pulling from %s...\n", remote)
		if out := strings.TrimSpace(res.RemoteOutput[remote]); out != "" {
			fmt.Fprintln(os.Stderr, out)
		}
		if rerr := res.RemoteResults[remote]; rerr != nil {
			fmt.Fprintf(os.Stderr, "vp vault pull: %s: %v\n", remote, rerr)
			// Best-effort on REPORTING — every remote is attempted and printed. The
			// VERDICT (in the caller) is not best-effort.
		}
	}
}

// printPushOutput re-prints the captured per-remote push output to stderr —
// `Pushing to <remote>...` followed by git's combined output and any per-remote
// failure. Shared by pushAll and the sync tidy path so both render identically.
func printPushOutput(remotes []string, res *storage.PlainPushResult) {
	for _, remote := range remotes {
		fmt.Fprintf(os.Stderr, "Pushing to %s...\n", remote)
		if out := strings.TrimSpace(res.RemoteOutput[remote]); out != "" {
			fmt.Fprintln(os.Stderr, out)
		}
		if rerr := res.RemoteResults[remote]; rerr != nil {
			fmt.Fprintf(os.Stderr, "vp vault push: %s: %v\n", remote, rerr)
		}
	}
}

// ---------------------------------------------------------------------------
// Vault file CRUD subcommands.
//
// These share the internal/vaultfs backend with the vp_vault_* MCP tools — one
// implementation, two front-ends. The vault root is resolved via vaultRoot()
// (global config) for consistency with the sibling `vp vault` git subcommands.
// ---------------------------------------------------------------------------

// printVaultJSON writes res as indented JSON to stdout.
func printVaultJSON(res any) int {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(res); err != nil {
		fmt.Fprintf(os.Stderr, "vp vault: encode result: %v\n", err)
		return cli.ExitSystem
	}
	return cli.ExitOK
}

var vaultReadFlags = []cli.FlagDef{
	{Name: "--max-bytes", Arg: "N", Help: "Read cap in bytes (default 1 MiB, max 10 MiB)"},
	{Name: "--json", Help: "Output JSON (content, bytes, sha256, mtime, vault_path, vault_path_source)"},
}

func cmdVaultRead() *cli.Command {
	return &cli.Command{
		Name:        "vault read",
		Synopsis:    "vp vault read <path> [--max-bytes N] [--json]",
		Description: "Read a vault-relative file. Prints content; --json adds size, sha256, mtime. Binds the GLOBAL vault_path, not a cwd .vibe-palace.toml override; the vault acted on is reported on stderr and in --json.",
		Flags:       vaultReadFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault read Projects/foo/agentctx/resume.md", Comment: "Print file content"},
			{Cmd: "vp vault read notes.md --json", Comment: "Print full metadata as JSON"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultReadFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault read: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) == 0 {
				fmt.Fprintln(os.Stderr, "vp vault read: path argument required")
				return cli.ExitUser
			}
			root, vaultSource, err := vaultRootWithSource()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault read: %v\n", err)
				return cli.ExitUser
			}
			res, err := vaultfs.Read(root, pos[0], int64(fv.Int("--max-bytes")))
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault read: %v\n", err)
				return cli.ExitSystem
			}
			res.VaultPathSource = vaultSource
			if fv.Bool("--json") {
				return printVaultJSON(res)
			}
			reportVaultBinding(res.VaultBinding)
			fmt.Print(res.Content)
			return cli.ExitOK
		},
	}
}

var vaultWriteFlags = []cli.FlagDef{
	{Name: "--content", Arg: "STR", Help: "File content (if omitted, read from stdin)"},
	{Name: "--expected-sha256", Arg: "SHA", Help: "Compare-and-set guard: current SHA-256 must match"},
	{Name: "--json", Help: "Output JSON result (bytes, sha256, replaced_sha256, vault_path, vault_path_source)"},
}

func cmdVaultWrite() *cli.Command {
	return &cli.Command{
		Name:        "vault write",
		Synopsis:    "vp vault write <path> [--content STR | <stdin>] [--expected-sha256 SHA] [--json]",
		Description: "Atomically write a vault-relative file. Content comes from --content or stdin. Refuses '.git' paths. Binds the GLOBAL vault_path, not a cwd .vibe-palace.toml override; the vault acted on is reported on stderr and in --json.",
		Flags:       vaultWriteFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault write notes.md --content 'hello'", Comment: "Write inline content"},
			{Cmd: "echo hi | vp vault write notes.md", Comment: "Write content from stdin"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultWriteFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault write: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) == 0 {
				fmt.Fprintln(os.Stderr, "vp vault write: path argument required")
				return cli.ExitUser
			}
			content := fv.Get("--content")
			if !fv.IsSet("--content") {
				data, rerr := io.ReadAll(os.Stdin)
				if rerr != nil {
					fmt.Fprintf(os.Stderr, "vp vault write: read stdin: %v\n", rerr)
					return cli.ExitSystem
				}
				content = string(data)
			}
			root, vaultSource, err := vaultRootWithSource()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault write: %v\n", err)
				return cli.ExitUser
			}
			res, err := vaultfs.Write(root, pos[0], content, fv.Get("--expected-sha256"))
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault write: %v\n", err)
				return cli.ExitSystem
			}
			res.VaultPathSource = vaultSource
			if fv.Bool("--json") {
				return printVaultJSON(res)
			}
			reportVaultBinding(res.VaultBinding)
			fmt.Printf("wrote %s (%d bytes, sha256 %s)\n", pos[0], res.Bytes, res.Sha256)
			return cli.ExitOK
		},
	}
}

var vaultEditFlags = []cli.FlagDef{
	{Name: "--old", Arg: "STR", Help: "String to replace (required)"},
	{Name: "--new", Arg: "STR", Help: "Replacement string (may be empty)"},
	{Name: "--replace-all", Help: "Replace all occurrences (default: reject ambiguous multi-match)"},
	{Name: "--expected-sha256", Arg: "SHA", Help: "Compare-and-set guard"},
	{Name: "--json", Help: "Output JSON result (bytes, sha256, replacements, vault_path, vault_path_source)"},
}

func cmdVaultEdit() *cli.Command {
	return &cli.Command{
		Name:        "vault edit",
		Synopsis:    "vp vault edit <path> --old STR --new STR [--replace-all] [--expected-sha256 SHA] [--json]",
		Description: "Replace old_string with new_string in a vault-relative file. Multi-occurrence requires --replace-all. Binds the GLOBAL vault_path, not a cwd .vibe-palace.toml override; the vault acted on is reported on stderr and in --json.",
		Flags:       vaultEditFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault edit notes.md --old foo --new bar", Comment: "Replace a single occurrence"},
			{Cmd: "vp vault edit notes.md --old foo --new bar --replace-all", Comment: "Replace all occurrences"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultEditFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault edit: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) == 0 {
				fmt.Fprintln(os.Stderr, "vp vault edit: path argument required")
				return cli.ExitUser
			}
			if !fv.IsSet("--old") {
				fmt.Fprintln(os.Stderr, "vp vault edit: --old is required")
				return cli.ExitUser
			}
			root, vaultSource, err := vaultRootWithSource()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault edit: %v\n", err)
				return cli.ExitUser
			}
			res, err := vaultfs.Edit(root, pos[0], fv.Get("--old"), fv.Get("--new"), fv.Bool("--replace-all"), fv.Get("--expected-sha256"))
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault edit: %v\n", err)
				return cli.ExitSystem
			}
			res.VaultPathSource = vaultSource
			if fv.Bool("--json") {
				return printVaultJSON(res)
			}
			reportVaultBinding(res.VaultBinding)
			fmt.Printf("edited %s (%d replacement(s), %d bytes, sha256 %s)\n", pos[0], res.Replacements, res.Bytes, res.Sha256)
			return cli.ExitOK
		},
	}
}

var vaultDeleteFlags = []cli.FlagDef{
	{Name: "--expected-sha256", Arg: "SHA", Help: "Compare-and-set guard"},
	{Name: "--json", Help: "Output JSON result (removed)"},
}

func cmdVaultDelete() *cli.Command {
	return &cli.Command{
		Name:        "vault delete",
		Synopsis:    "vp vault delete <path> [--expected-sha256 SHA] [--json]",
		Description: "Delete a vault-relative file (file-only). Refuses directories and '.git' paths. Binds the GLOBAL vault_path, not a cwd .vibe-palace.toml override; the vault acted on is reported on stderr and in --json.",
		Flags:       vaultDeleteFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault delete stale.md", Comment: "Delete a file"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultDeleteFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault delete: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) == 0 {
				fmt.Fprintln(os.Stderr, "vp vault delete: path argument required")
				return cli.ExitUser
			}
			root, vaultSource, err := vaultRootWithSource()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault delete: %v\n", err)
				return cli.ExitUser
			}
			res, err := vaultfs.Delete(root, pos[0], fv.Get("--expected-sha256"))
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault delete: %v\n", err)
				return cli.ExitSystem
			}
			res.VaultPathSource = vaultSource
			if fv.Bool("--json") {
				return printVaultJSON(res)
			}
			reportVaultBinding(res.VaultBinding)
			fmt.Printf("removed %s\n", pos[0])
			return cli.ExitOK
		},
	}
}

var vaultMoveFlags = []cli.FlagDef{
	{Name: "--json", Help: "Output JSON result (moved)"},
}

func cmdVaultMove() *cli.Command {
	return &cli.Command{
		Name:        "vault move",
		Synopsis:    "vp vault move <from> <to> [--json]",
		Description: "Rename a vault-relative file. Regular files only: refuses a directory or a symlink as the source. Refuses to overwrite an existing destination and '.git' paths. Binds the GLOBAL vault_path, not a cwd .vibe-palace.toml override; the vault acted on is reported on stderr and in --json.",
		Flags:       vaultMoveFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault move old.md new.md", Comment: "Rename a file"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultMoveFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault move: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) < 2 {
				fmt.Fprintln(os.Stderr, "vp vault move: <from> and <to> arguments required")
				return cli.ExitUser
			}
			root, vaultSource, err := vaultRootWithSource()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault move: %v\n", err)
				return cli.ExitUser
			}
			res, err := vaultfs.Move(root, pos[0], pos[1])
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault move: %v\n", err)
				return cli.ExitSystem
			}
			res.VaultPathSource = vaultSource
			if fv.Bool("--json") {
				return printVaultJSON(res)
			}
			reportVaultBinding(res.VaultBinding)
			fmt.Printf("moved %s -> %s\n", pos[0], pos[1])
			return cli.ExitOK
		},
	}
}

var vaultExistsFlags = []cli.FlagDef{
	{Name: "--json", Help: "Output JSON result (exists, type, vault_path, vault_path_source)"},
}

func cmdVaultExists() *cli.Command {
	return &cli.Command{
		Name:        "vault exists",
		Synopsis:    "vp vault exists <path> [--json]",
		Description: "Check whether a vault-relative path exists. Prints exists/type. Binds the GLOBAL vault_path, not a cwd .vibe-palace.toml override; the vault acted on is reported on stderr and in --json.",
		Flags:       vaultExistsFlags,
		Examples: []cli.Example{
			{Cmd: "vp vault exists notes.md", Comment: "Report existence and type"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultExistsFlags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault exists: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) == 0 {
				fmt.Fprintln(os.Stderr, "vp vault exists: path argument required")
				return cli.ExitUser
			}
			root, vaultSource, err := vaultRootWithSource()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault exists: %v\n", err)
				return cli.ExitUser
			}
			res, err := vaultfs.Exists(root, pos[0])
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault exists: %v\n", err)
				return cli.ExitSystem
			}
			res.VaultPathSource = vaultSource
			if fv.Bool("--json") {
				return printVaultJSON(res)
			}
			reportVaultBinding(res.VaultBinding)
			if res.Exists {
				fmt.Printf("exists: %s\n", res.Type)
			} else {
				fmt.Println("does not exist")
			}
			return cli.ExitOK
		},
	}
}

var vaultSha256Flags = []cli.FlagDef{
	{Name: "--json", Help: "Output JSON result (sha256, bytes, mtime)"},
}

func cmdVaultSha256() *cli.Command {
	return &cli.Command{
		Name:        "vault sha256",
		Synopsis:    "vp vault sha256 <path> [--json]",
		Description: "Compute the SHA-256 of a vault-relative file. Prints the hex digest. Binds the GLOBAL vault_path, not a cwd .vibe-palace.toml override; the vault acted on is reported on stderr and in --json.",
		Flags:       vaultSha256Flags,
		Examples: []cli.Example{
			{Cmd: "vp vault sha256 notes.md", Comment: "Print the file's SHA-256"},
		},
		Run: func(args []string) int {
			fv, err := cli.ParseFlags(vaultSha256Flags, args)
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault sha256: %v\n", err)
				return cli.ExitUser
			}
			pos := fv.Args()
			if len(pos) == 0 {
				fmt.Fprintln(os.Stderr, "vp vault sha256: path argument required")
				return cli.ExitUser
			}
			root, vaultSource, err := vaultRootWithSource()
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault sha256: %v\n", err)
				return cli.ExitUser
			}
			res, err := vaultfs.Sha256(root, pos[0])
			if err != nil {
				fmt.Fprintf(os.Stderr, "vp vault sha256: %v\n", err)
				return cli.ExitSystem
			}
			res.VaultPathSource = vaultSource
			if fv.Bool("--json") {
				return printVaultJSON(res)
			}
			reportVaultBinding(res.VaultBinding)
			fmt.Println(res.Sha256)
			return cli.ExitOK
		},
	}
}
