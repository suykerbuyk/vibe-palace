// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package tools

import (
	vpctx "github.com/suykerbuyk/vibe-palace/internal/context"
	"github.com/suykerbuyk/vibe-palace/internal/detachlaunch"
	"github.com/suykerbuyk/vibe-palace/internal/ingest"
	"github.com/suykerbuyk/vibe-palace/internal/mcp"
	"github.com/suykerbuyk/vibe-palace/internal/search"
	"github.com/suykerbuyk/vibe-palace/internal/storage"
)

// registerOptions holds the optional, transport-specific knobs threaded into
// RegisterAll, as functional options rather than a trailing variadic.
//
// It once carried a second knob, WithBootstrapSlimDefault, which made the
// HTTP transport reduce every resume to a 4,000-byte prefix. It was justified
// by "that channel truncates large inline results" — a bound nobody ever
// measured. The only refusal on record is ~62,463 characters, 15x the cap, and
// payloads were under it either way. Knob and mechanism were deleted together.
//
// requireExplicitProject disables cwd defaulting on vp_bootstrap_context for
// multiplexed transports (HTTP serve) whose process cwd is not per-client.
type registerOptions struct {
	cfg                    storage.Config
	requireExplicitProject bool
	launch                 detachlaunch.LaunchFunc
	freeSpace              ingest.FreeSpaceReader
}

// RegisterOption configures RegisterAll. The zero set of options preserves the
// default behaviour (empty config, cwd defaulting allowed on bootstrap).
type RegisterOption func(*registerOptions)

// WithConfig supplies the storage.Config used to build the capture indexer.
// Mirrors the old trailing cfg argument.
func WithConfig(cfg storage.Config) RegisterOption {
	return func(o *registerOptions) { o.cfg = cfg }
}

// WithRequireExplicitProject disables cwd-based project defaulting on
// vp_bootstrap_context. Use on multiplexed transports (vp mcp serve / HTTP)
// where os.Getwd() is the server process cwd, not the caller's project.
func WithRequireExplicitProject() RegisterOption {
	return func(o *registerOptions) { o.requireExplicitProject = true }
}

// WithLaunch supplies the detachlaunch.LaunchFunc used by any tool that needs
// to launch a detached background process. RegisterAll defaults to
// detachlaunch.Launch whenever the resolved option is nil — whether because
// WithLaunch was never passed, or because it was passed an explicit nil — so
// the zero set of options preserves the real production behaviour, and only
// a test harness needs to override this with a fake that records its
// arguments instead of spawning a process.
func WithLaunch(launch detachlaunch.LaunchFunc) RegisterOption {
	return func(o *registerOptions) { o.launch = launch }
}

// WithFreeSpace supplies the free-space reader vp_refresh_index's dry_run hands
// the disk/inode watchdog. nil — the zero value, and what production passes by
// never naming this option — means ingest's platform statfs reader, so
// production is unchanged. It exists so a test (this package's, and the
// in-process integration harness in internal/testinfra) can report a fixed
// figure instead of the host's: a /tmp below the 500k-inode reserve made every
// dry run in a test report a refusal. Pinned nil-by-default by
// TestTheProductionFreeSpaceReaderIsThePlatformDefault.
func WithFreeSpace(r ingest.FreeSpaceReader) RegisterOption {
	return func(o *registerOptions) { o.freeSpace = r }
}

// resolveRegisterOptions applies opts to a zero registerOptions. It applies no
// defaults: RegisterAll defaults launch itself, and freeSpace stays nil (the
// platform reader) unless a caller names WithFreeSpace.
func resolveRegisterOptions(opts ...RegisterOption) registerOptions {
	var o registerOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// StdioOnlyToolNames are the tools RegisterAll registers on the stdio
// transport only (never on `vp mcp serve`, which passes
// WithRequireExplicitProject), because they write the host the process runs
// on. Pinned by TestStdioOnlyToolsAreAbsentOnServe.
var StdioOnlyToolNames = []string{"vp_config_bind", "vp_vault_project_delete"}

// RegisterAll registers all tools with the MCP registry.
// If engine is nil, search tools and capture tools are not registered.
func RegisterAll(reg *mcp.Registry, resolver *vpctx.Resolver, vault *storage.Vault, engine *search.Engine, opts ...RegisterOption) {
	o := resolveRegisterOptions(opts...)
	if o.launch == nil {
		o.launch = detachlaunch.Launch
	}

	if o.requireExplicitProject {
		reg.MustRegister(BootstrapContextToolExplicit(resolver, vault, engine))
	} else {
		reg.MustRegister(BootstrapContextTool(resolver, vault, engine))
	}
	reg.MustRegister(GetCommandTool(resolver))
	reg.MustRegister(GetSkillTool(resolver))
	reg.MustRegister(ListCommandsTool(resolver))
	reg.MustRegister(ListSkillsTool(resolver))
	reg.MustRegister(CmdTool(resolver))
	reg.MustRegister(SkillCmdTool(resolver))
	reg.MustRegister(GetSkillSectionTool(resolver))
	reg.MustRegister(PalaceStatusTool(vault))
	reg.MustRegister(ListWingsTool(vault))
	reg.MustRegister(ListRoomsTool(vault))
	reg.MustRegister(TraverseTool(vault))
	reg.MustRegister(FindTunnelsTool(vault))
	reg.MustRegister(PalaceQueryTool(vault))
	reg.MustRegister(HealthTool(vault))
	reg.MustRegister(KGQueryTool(vault))
	reg.MustRegister(KGAddTool(vault))
	reg.MustRegister(KGInvalidateTool(vault))
	reg.MustRegister(KGTimelineTool(vault))
	reg.MustRegister(KGStatsTool(vault))
	reg.MustRegister(GetWorkflowTool(resolver))
	reg.MustRegister(GetDoctrineTool(resolver))
	reg.MustRegister(ManualTool(reg, resolver))
	reg.MustRegister(GetResumeTool(resolver))
	reg.MustRegister(UpdateResumeTool(vault))
	reg.MustRegister(GetKnowledgeTool(vault))
	reg.MustRegister(ListLearningsTool(vault))
	reg.MustRegister(GetLearningTool(vault))
	reg.MustRegister(ListProjectsTool(vault))
	reg.MustRegister(AuditVaultTool(vault))
	reg.MustRegister(ArchiveLinkTool(vault))
	reg.MustRegister(ArchiveRepairManifestTool(vault))
	reg.MustRegister(AppendIterationTool(vault))
	reg.MustRegister(GetIterationTool(vault))
	reg.MustRegister(ListTasksTool(vault))
	reg.MustRegister(GetTaskTool(vault))
	reg.MustRegister(ManageTaskTool(vault))
	reg.MustRegister(ReadResourceTool(resolver, vault))
	reg.MustRegister(InitProjectTool(vault))
	// The stdio-only tools write THIS host's own state (vp_config_bind: the
	// global config, verified against this host's checkouts), so they exist
	// only where the process is the caller's own: on the multiplexed
	// `vp mcp serve` that state belongs to the server host.
	if !o.requireExplicitProject {
		reg.MustRegister(ConfigBindTool())
		// vp_vault_project_delete: operator ruling Q2, delete is stdio and CLI
		// only in v1.
		reg.MustRegister(VaultProjectDeleteTool(vault))
	}
	reg.MustRegister(VaultSyncTool(vault))
	reg.MustRegister(VaultTidyTool(vault))
	reg.MustRegister(VaultCopyTool(vault))
	reg.MustRegister(VaultRenameTool(vault))
	reg.MustRegister(VaultStatusTool(vault))
	reg.MustRegister(VaultReadTool(vault))
	reg.MustRegister(VaultListTool(vault))
	reg.MustRegister(VaultExistsTool(vault))
	reg.MustRegister(VaultSha256Tool(vault))
	reg.MustRegister(VaultWriteTool(vault))
	reg.MustRegister(VaultEditTool(vault))
	reg.MustRegister(VaultDeleteTool(vault))
	reg.MustRegister(VaultMoveTool(vault))
	reg.MustRegister(MemoryWriteTool(vault))
	reg.MustRegister(MemoryReadTool(vault))
	reg.MustRegister(MemoryListTool(vault))
	reg.MustRegister(MemoryDeleteTool(vault))
	reg.MustRegister(MemoryHarvestTool(vault))
	reg.MustRegister(IngestCommitMsgTool(vault))
	reg.MustRegister(ArchiveCommitLogTool(vault))
	reg.MustRegister(CollectWrapStateTool(vault))
	reg.MustRegister(StampIterTool(vault))
	reg.MustRegister(PreflightWrapTool(vault))
	reg.MustRegister(EnqueueIterationSummaryTool())
	reg.MustRegister(TriggerSummarizationDrainTool(vault, o.launch))
	reg.MustRegister(CheckSummarizationQueueTool(vault))
	reg.MustRegister(SurfaceCheckTool(vault))
	reg.MustRegister(CheckTool(vault))
	reg.MustRegister(ScanPlansTool(vault))
	reg.MustRegister(WorktreeReconcileTool())
	reg.MustRegister(RepoFreshnessTool())
	// vp_index_status registers whether or not an engine exists: it never needs
	// one (its handler builds a no-embedder engine on demand), so a host with no
	// search engine still answers "why is search empty here?".
	reg.MustRegister(IndexStatusTool(vault))
	if engine != nil {
		reg.MustRegister(SearchTool(engine))
		reg.MustRegister(SearchCrossProjectTool(engine))
		reg.MustRegister(CaptureSessionTool(vault, o.launch))
		reg.MustRegister(FrictionTrendsTool(vault))
		reg.MustRegister(SearchSessionsTool(vault))
		reg.MustRegister(GetSessionDetailTool(vault))
		reg.MustRegister(GetProjectContextTool(vault, resolver))
		reg.MustRegister(GetEffectivenessTool(vault))
		reg.MustRegister(RefreshIndexTool(engine, vault, o.launch, WithFreeSpace(o.freeSpace)))
	}
}
