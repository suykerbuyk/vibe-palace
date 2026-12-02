// Package cli provides a lightweight CLI framework with structured command
// metadata, flag parsing, and help rendering.
package cli

// Exit codes for consistent CLI behavior.
const (
	ExitOK     = 0 // success
	ExitUser   = 1 // bad arguments, missing config, validation failure
	ExitSystem = 2 // I/O error, embedder failure, internal bug
)

// FlagDef describes a single command-line flag.
type FlagDef struct {
	Name    string // long form, e.g. "--project"
	Short   string // short form, e.g. "-p" (empty if none)
	Arg     string // argument placeholder, e.g. "PROJECT" (empty for booleans)
	Help    string // one-line description
	Default string // display default (empty if none)
}

// IsBool returns true if the flag takes no argument value.
func (f FlagDef) IsBool() bool { return f.Arg == "" }

// Example describes a command usage example.
type Example struct {
	Cmd     string // e.g. "vp search \"database\" --project myapp"
	Comment string // e.g. "Search myapp for database content"
}

// Command describes a CLI command with structured metadata.
//
// Run may be nil when Subcommands is non-empty: the dispatcher renders
// parent help for bare invocation (`vp <parent>`) and emits an
// unknown-subcommand error for `vp <parent> <bogus>`. Set
// BareInvocation to route `vp <parent>` back to Run (used by commands
// that are both a parent and a handler, e.g. `vp hook` which reads
// stdin from Claude Code).
type Command struct {
	Name        string    // e.g. "search" or "vault sync" (two-word)
	Synopsis    string    // e.g. "vp search <query> [flags]"
	Description string    // paragraph description
	Flags       []FlagDef // supported flags
	Examples    []Example // usage examples
	Subcommands []string  // registered names of child commands (e.g. "vault pull")
	Run         func(args []string) int
	Hidden      bool // exclude from top-level help
	// BareInvocation routes bare/flag-only invocations of a parent
	// command back to Run instead of rendering parent help.
	// Non-flag unknown subcommand tokens still produce the standard
	// unknown-subcommand error. Has no effect when Subcommands is
	// empty.
	BareInvocation bool
	// MutatesVault marks a command that writes vault content. The
	// dispatcher's pre-run hook (see Registry.SetPreRun) fail-stops such a
	// command when the vault's MCP surface version exceeds this binary's;
	// non-mutating commands are warn-only. The framework itself stays
	// app-agnostic — cmd/vp injects the actual surface policy via SetPreRun.
	MutatesVault bool
	// MutatesVaultWhenFlag makes the command mutating only for an invocation that
	// carries this flag (a command that is host-config-only without it, such as
	// `vault register`, and a vault writer with `--adopt-id`). When the flag is among
	// the args, the pre-run hook receives the command with MutatesVault set, so the
	// surface gate sees exactly what mutates() would produce; without it the command
	// is untouched. The scan can only over-gate: it does not stop at "--". "" means
	// the command has no conditional gate. cmd/vp's mutatesWhenFlag sets it.
	MutatesVaultWhenFlag string
	// RoutesProject marks a command that takes --project and opens the vault
	// that project routes to, not the global one. The pre-run surface gate
	// exempts it (the global vault is not the one it acts on); the command gates
	// its own routed root, through cmd/vp's openVaultForProjectGated. Setting it
	// without doing so leaves the command ungated.
	RoutesProject bool
	// Aliases are alternative spellings of Name's first word. An alias is an
	// exact synonym: it resolves to Name before any lookup, so it reaches the
	// command AND every "Name <sub>" child, including help. Only a single-word
	// command may carry aliases, and Registry.Register refuses one that
	// collides with a command name or another alias.
	Aliases []string
}
