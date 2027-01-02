// Command sparrow is the CLI entry point for the sparrow agent. The same binary
// is also installed under the short alias spw. It parses flags,
// overlays config.toml, and dispatches to one of the run modes — interactive
// REPL, headless print, session listing, or the internal sub-agent RPC server:
//
//	sparrow                                          # interactive REPL (on a TTY)
//	sparrow -p "read README and summarize"           # print mode: final text
//	sparrow -p "..." --output-format stream-json      # line-delimited JSON events
//	sparrow install <pkg> | list | uninstall | update # package management
//
// The provider is resolved from --model against the built-in OpenAI-compatible
// gateways (OpenRouter by default, Ollama for local models), with the API key
// taken from the environment. The process exit code reflects success (0) or
// failure (1), so the command composes cleanly in pipelines. All run-assembly,
// REPL, headless, and config logic lives under internal/cli/*; this file keeps
// only flag parsing (cliOptions), config overlay (applyFileConfig), and the
// dispatch seam that wires those subpackages together.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	flag "github.com/spf13/pflag"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/behaviorcmd"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/dreamcmd"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/headless"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/pkgcmd"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/prompts"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/repl"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/sessioncmd"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/subagentscmd"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/tui"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/verifycmd"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/workspacecmd"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/selfupdate"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	"github.com/sparrow-agent/sparrow-agent/internal/webhook"
)

// Build metadata, injected at release time via -ldflags by goreleaser
// (see .goreleaser.yaml). They keep their default values for `go build`/
// `go run` from source, so `sparrow --version` still works without a release build.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// cliOptions is the parsed command line, produced by main() and consumed by
// dispatch. Separating parse from dispatch makes the dispatch logic testable
// without touching the global flag set.
type cliOptions struct {
	changed           func(string) bool
	configuredBaseURL string
	prompt            string
	model             string
	baseURL           string
	apiKey            string
	protocol          string
	// provider, when non-empty, selects a built-in provider by name from the
	// registry (mirrors pi's provider selection): provider.ResolveProvider then builds the
	// matching wire driver using the provider's default base URL, protocol, and
	// API-key env var, ignoring the model-id heuristics.
	provider         string
	providerExplicit bool
	outputFmt        string
	noTools          bool
	listSessions     bool
	// GitHub review webhook mode (--github-review, issue #567): run an isolated
	// webhook listener that turns PR ready-for-review events into read-only
	// review sessions.
	workspace              string
	workspaceApply         bool
	semanticFlag           bool
	noSemanticFlag         bool
	review                 bool
	reviewLevel            string
	githubReview           bool
	githubWebhookSecretEnv string
	githubWebhookAddr      string
	githubWebhookRepo      string
	resumeID               string
	start                  cli.SessionStartOptions
	forkSession            bool
	continueLast           bool
	// approve grants the launch directory session-level trust up front (mirrors pi's
	// --approve/-a): the first-launch trust prompt is skipped and side-effect
	// tools (bash/write/edit) run without per-call confirmation for this run.
	approve bool
	// noSkills disables skill discovery (mirrors pi's --no-skills): skills under
	// ~/.agents/skills are not loaded as /skill-name commands.
	noSkills bool
	// systemPrompt, when non-empty, replaces the default coding-assistant base
	// instruction (mirrors pi's --system-prompt). The environment block and
	// AGENTS.md injection still apply on top of it.
	systemPrompt string
	// appendSystemPrompt holds --append-system-prompt values (mirrors pi, repeatable):
	// each is a path to a file whose contents are appended, or literal text when
	// it is not an existing file. Appended after the base prompt and AGENTS.md.
	appendSystemPrompt []string
	// configPrompts holds prompt-template paths from the config.toml `prompts`
	// array (settings tier); each is a file or directory loaded non-recursively.
	// Populated by applyFileConfig; empty when the config omits `prompts`.
	configPrompts []string
	// promptTemplates holds --prompt-template paths (CLI tier, repeatable); each
	// is a file or directory loaded non-recursively.
	promptTemplates []string
	// noPromptTemplates disables all prompt-template discovery (global, project,
	// settings, CLI); built-in slash commands are unaffected. Independent of
	// --no-skills.
	noPromptTemplates bool
	// subagentRPC selects the process-isolated sub-agent server mode (US-019,
	// #135): sparrow reads JSON-RPC sub-agent run requests from stdin and writes
	// results to stdout. Internal, used by SubAgentTool's process mode.
	subagentRPC bool
	// dream, when set, runs the process-isolated memory-consolidation pass and
	// exits: sparrow enumerates + consolidates the global/project memory scope, emits
	// a single-line Report JSON on stdout, and exits 0/1. Internal, spawned by the
	// dream scheduler (and usable headlessly by scripts). See internal/dream and
	// SPEC §4.1/§4.2.
	dream bool
	// dreamDryRun pairs with --dream: analyze and report without writing files or
	// updating dream state (the lock is still taken). SPEC §5.5 dry-run row.
	dreamDryRun bool
	// thinkingLevel, when non-empty, is the --thinking-level flag: the reasoning
	// effort for requests (off|minimal|low|medium|high|xhigh|max). It is the highest-
	// precedence layer in resolveThinkingLevel, overriding SPARROW_THINKING_LEVEL, the
	// config files, and the built-in default (medium).
	thinkingLevel string
	// thinkingLevelOverride holds the explicit --thinking-level CLI flag value
	// (when provided), so it takes precedence over [[models]].thinking_level on
	// both startup and runtime /model switches.
	thinkingLevelOverride string
	// defaultThinkingLevel is the global config.toml fallback, below the
	// project and environment layers.
	defaultThinkingLevel string
	// showVersion prints build metadata (version/commit/date, injected at release
	// time by goreleaser) and exits, without running the agent.
	showVersion bool
	// credentialRef is the config.toml `credential` value (issue #568): a named
	// reference into ~/.sparrow/.credentials.yaml (0600). It resolves to opts.apiKey
	// when no --api-key / config api_key is present; the literal secret never
	// touches config files.
	credentialRef string
	// noTUI forces the line-based REPL instead of the full-screen TUI (US-001).
	// When set — or when stdout is not a TTY — the no-prompt path falls back to
	// repl.Run rather than launching tui.Run.
	noTUI bool
	// theme selects the built-in TUI color theme. Precedence is CLI, config,
	// then automatic terminal detection.
	theme string
	// showThinking controls reasoning visibility in the TUI transcript.
	showThinking bool
	// showToolCalls controls tool-card visibility in the TUI transcript.
	showToolCalls bool
	// autoRecap controls the optional TUI background recap after each finished
	// turn.
	autoRecap bool
	// autoRecapIdle is how long the model must stay idle after a finished turn
	// before an automatic recap fires. It is populated by applyFileConfig from
	// [recap] idle_seconds and defaults to config.DefaultRecapIdleSeconds.
	autoRecapIdle time.Duration
	// predictPrompt and predictPromptHistory control optional TUI next-prompt
	// prediction and whether it samples historical style sources.
	predictPrompt        bool
	predictPromptHistory bool
	// statusLine is the resolved [status_line] TOML table.
	statusLine pubconfig.StatusLineConfig
	// planSettings holds optional [plan] dual-stage model profile settings.
	planSettings pubconfig.PlanSettings
	// inlineScroll enables optional primary-screen inline TUI mode.
	inlineScroll bool
	// cwd, when non-empty, is the working directory sparrow switches to before doing
	// anything else (matches the Claude Agent SDK's cwd option / git -C). Every
	// cwd-derived resolution — built-in tool file roots, project trust, hooks
	// project dir, .sparrow/ project config, git info, the status-bar path — reads
	// os.Getwd(), so a single os.Chdir here makes all of them operate in the
	// given directory. This is what makes sparrow usable as an SDK backend that can
	// be pointed at an arbitrary project root.
	cwd string
	// memory holds the resolved [memory]/[checkpoint]/[compaction] config tables
	// (defaults applied, string forms parsed). These have no CLI flags — the
	// config file is their only source — so applyFileConfig always populates this
	// (defaults when the tables are absent) for downstream memory/checkpoint/
	// compaction wiring to consume. See config.MemorySettings.
	memory config.MemorySettings
	// dreamCfg is the resolved [dream] configuration (enabled / interval /
	// recent-sessions), populated by applyFileConfig from the [dream] table with
	// defaults applied. The interactive REPL consumes it to decide the startup
	// background auto-consolidation (US-008). Like memory it has no CLI flags.
	dreamCfg dream.Config
	// allowedTools and disallowedTools are the --allowed-tools/--disallowed-tools
	// values: the tool-level admission boundary for the run, filling the gap
	// between "all tools" and --no-tools. Each is repeatable and each value may be
	// comma-separated. Names match case-insensitively, and deny wins over allow
	// when a name appears on both sides (fail-closed). The boundary is enforced at
	// the tool-registration layer in run.SetupEnv, strictly before the
	// BeforeToolCall confirmation gate, so --approve waives confirmation prompts
	// but can never widen the boundary.
	toolProfile           string
	allowedTools          []string
	disallowedTools       []string
	disabledPlugins       []string
	models                []config.ModelConfig
	defaultModel          string
	defaultBaseURL        string
	defaultProtocol       string
	apiKeySource          string
	activeCredential      string
	entryScoped           bool
	contextWindowRaw      string
	contextWindowOverride int
	defaultContextWindow  int
	entryContextWindow    int
	connection            string
	connectionConfig      pubconfig.Config
	activeModelEntry      *config.ModelConfig
	startupWarnings       []string
}

func main() {
	// Tell providers and the gateways in front of them who is asking: sparrow
	// sends "sparrow/<version>" as its User-Agent. Recorded before any
	// subcommand dispatch so every path sends it.
	provider.SetVersion(version)

	// Best-effort cleanup of *.old binaries left behind by a Windows self-update.
	selfupdate.CleanupOldBinary()

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "init", "doctor", "provider":
			os.Exit(configCommand(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
		}
	}
	// Session subcommands (sparrow session export|list, issue #570) dispatch early
	// like the package-management ones: they are standalone actions that never
	// touch the interactive/headless flag surface.
	if len(os.Args) > 1 && os.Args[1] == "verify" {
		os.Exit(verifycmd.Run(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "behavior" {
		os.Exit(behaviorcmd.Run(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "workspace" {
		os.Exit(workspacecmd.Run(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "subagents" {
		os.Exit(subagentscmd.Run(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "session" {
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: sparrow session export <session-id> [flags] | sparrow session list")
			os.Exit(2)
		}
		os.Exit(sessioncmd.Run(os.Args[2], os.Args[3:], os.Stdout, os.Stderr))
	}

	// Package-management subcommands (sparrow install|list|uninstall|update ...) are
	// positional and distinct from the flag-driven agent modes, so peel them off
	// before pflag parsing — the agent flags don't apply to them.
	if len(os.Args) > 1 && pkgcmd.Subcommands[os.Args[1]] {
		// `sparrow update` routes by whether a positional package name follows it:
		// none — or flags-only, e.g. `sparrow update --check` — is binary self-update
		// (#466: download the latest release and replace this binary); a package
		// name stays package-update (handled by pkgcmd). This is the US-003 dispatch
		// split, with updateIsSelfUpdate as the pure classifier so routing is
		// unit-testable (TestUpdateIsSelfUpdate).
		if os.Args[1] == "update" && hasHelpFlag(os.Args[2:]) {
			writeUpdateUsage(os.Stdout, os.Args[0])
			os.Exit(0)
		}
		if os.Args[1] == "update" && updateIsSelfUpdate(os.Args[2:]) {
			os.Exit(selfupdate.Run(context.Background(), version, os.Stdout, os.Stderr, os.Args[2:]...))
		}
		os.Exit(pkgcmd.Run(os.Args[1], os.Args[2:], os.Stdout, os.Stderr))
	}

	opts := cliOptions{
		showThinking:         true,
		showToolCalls:        true,
		autoRecap:            true,
		autoRecapIdle:        config.DefaultRecapIdleSeconds * time.Second,
		predictPromptHistory: true,
	}
	flag.StringVarP(&opts.prompt, "print", "p", "", "prompt to run in headless print mode")
	flag.StringVar(&opts.connection, "connection", "", "select a named [connections.name] gateway")
	flag.StringVarP(&opts.model, "model", "m", "openrouter/free", "model id to run against (a well-known model name like claude-opus-4-8 or deepseek-chat auto-selects its provider when --provider/--protocol/--base-url are unset)")
	flag.StringVarP(&opts.baseURL, "base-url", "u", "", "override provider base URL (e.g. local Ollama)")
	flag.StringVarP(&opts.apiKey, "api-key", "k", "", "API key for the resolved provider (overrides env/config; else <PROVIDER>_API_KEY)")
	flag.StringVarP(&opts.protocol, "protocol", "P", "", "force wire protocol for a custom endpoint: openai | anthropic (default: inferred from model id)")
	flag.StringVar(&opts.provider, "provider", "", "select a built-in provider by name (e.g. deepseek, minimax); uses its default base URL, protocol, and API-key env var (see --help provider list)")
	flag.BoolVar(&opts.githubReview, "github-review", false, "run the isolated GitHub ready-for-review webhook (issue #567): PR draft→ready creates a read-only review session and runs it")
	flag.StringVar(&opts.githubWebhookSecretEnv, "github-webhook-secret-env", "SPARROW_GITHUB_WEBHOOK_SECRET", "name of the env var holding the high-entropy GitHub webhook secret (credential reference; never the secret itself)")
	flag.StringVar(&opts.githubWebhookAddr, "github-webhook-addr", "127.0.0.1:3081", "listen address for the GitHub review webhook (put a TLS reverse proxy/tunnel in front; the endpoint is plain HTTP)")
	flag.StringVar(&opts.githubWebhookRepo, "github-webhook-repo", "", "restrict review to this repository (owner/name); empty accepts any repo")
	flag.StringVarP(&opts.outputFmt, "output-format", "o", "text", "output format: text | stream-json")
	flag.BoolVarP(&opts.noTools, "no-tools", "n", false, "disable the built-in file/shell tools")
	flag.StringVar(&opts.toolProfile, "tool-profile", "", "tool preset: full | coding | minimal | bash-only (overrides config.toml; --allowed-tools overrides the preset allowlist and --disallowed-tools always applies)")
	flag.StringArrayVar(&opts.allowedTools, "allowed-tools", nil, "restrict the model to these tools (repeatable, comma-separated, case-insensitive); empty means no restriction and --disallowed-tools wins on conflict")
	flag.StringArrayVar(&opts.disallowedTools, "disallowed-tools", nil, "remove these tools from the model's set (repeatable, comma-separated, case-insensitive); takes precedence over --allowed-tools")
	flag.BoolVarP(&opts.listSessions, "list-sessions", "l", false, "list stored interactive sessions and exit")
	flag.StringVarP(&opts.resumeID, "resume", "r", "", "resume by ID, name or JSONL path (omit value for picker)")
	flag.StringVar(&opts.start.ID, "session-id", "", "claim a unique ID for a new session")
	flag.StringVar(&opts.start.Name, "name", "", "name a new or forked session")
	flag.BoolVar(&opts.forkSession, "fork-session", false, "fork the active branch of --resume or --continue")
	flag.BoolVarP(&opts.continueLast, "continue", "c", false, "resume the most recent session in this project")
	flag.BoolVarP(&opts.approve, "approve", "a", false, "trust the working directory for this run: skip the first-launch trust prompt and run side-effect tools without per-call confirmation")
	flag.BoolVar(&opts.noSkills, "no-skills", false, "disable skill discovery (do not load skills under ~/.agents/skills as /skill-name commands)")
	flag.BoolVar(&opts.noPromptTemplates, "no-prompt-templates", false, "disable prompt-template discovery (do not load ~/.sparrow/{commands,prompts}, .sparrow/prompts, config prompts, or --prompt-template); built-in slash commands are unaffected")
	flag.StringVar(&opts.systemPrompt, "system-prompt", "", "system prompt to use instead of the default coding-assistant prompt (mirrors pi --system-prompt)")
	flag.StringArrayVar(&opts.appendSystemPrompt, "append-system-prompt", nil, "append text or file contents to the system prompt; repeatable (mirrors pi --append-system-prompt)")
	flag.StringArrayVar(&opts.promptTemplates, "prompt-template", nil, "load a prompt template from a file or directory (non-recursive); repeatable (mirrors pi --prompt-template)")
	flag.StringVar(&opts.thinkingLevel, "thinking-level", "", "reasoning effort: off|minimal|low|medium|high|xhigh|max (overrides SPARROW_THINKING_LEVEL and config; default medium)")
	flag.StringVar(&opts.contextWindowRaw, "context-window", "", "override model context window size (e.g. 200000, 200K, 1M; overrides config and built-in presets)")
	flag.BoolVar(&opts.subagentRPC, "subagent-rpc", false, "internal: run as a process-isolated sub-agent JSON-RPC server over stdio (US-019)")
	flag.BoolVar(&opts.dream, "dream", false, "internal: run a memory-consolidation pass over the global/project memory scope, emit a Report JSON on stdout, and exit (SPEC §4.1)")
	flag.BoolVar(&opts.dreamDryRun, "dream-dry-run", false, "internal: with --dream, analyze and report without writing files or updating dream state (SPEC §5.5)")
	flag.BoolVar(&opts.noTUI, "no-tui", false, "use the line-based REPL instead of the full-screen TUI")
	flag.StringVar(&opts.theme, "theme", "", "TUI color theme: auto | dark | light | dark-colorblind | light-colorblind | dark-ansi | light-ansi")
	flag.StringVar(&opts.workspace, "workspace", "", "workspace isolation mode: direct | worktree (overrides config.toml [workspace].mode)")
	flag.BoolVar(&opts.workspaceApply, "workspace-apply", false, "with --workspace=worktree in -p mode, apply candidate changes back after run (conflicts refuse and exit non-zero)")
	flag.BoolVar(&opts.semanticFlag, "semantic", false, "enable Go semantic tools (repo_map, symbol_inspect, blast_radius, semantic_edit; overrides [semantic].enabled)")
	flag.BoolVar(&opts.noSemanticFlag, "no-semantic", false, "disable Go semantic tools (overrides [semantic].enabled)")
	flag.BoolVar(&opts.review, "review", false, "verify changed Go packages automatically when a run settles in trusted workspaces (go build/go test; overrides [review].enabled; pass --review=false to disable config true)")
	flag.StringVar(&opts.reviewLevel, "review-level", "", "delivery verification level: minimal | standard | thorough (overrides [review].level)")
	flag.StringVarP(&opts.cwd, "cwd", "C", "", "run as if sparrow was started in this directory (matches the Claude Agent SDK's cwd; like git -C): tool file access, trust, hooks, and project config all resolve against it")
	flag.BoolVarP(&opts.showVersion, "version", "v", false, "print version information and exit")
	// Top-level --help: usage lines, positional subcommands (main dispatches
	// them before pflag parsing, so they must be advertised explicitly), the
	// flag block, and the derived "Supported providers" list (--provider
	// values, so it never drifts from the registry).
	flag.Usage = func() {
		writeUsage(flag.CommandLine.Output(), os.Args[0], flag.PrintDefaults)
	}
	if err := parseSessionFlags(flag.CommandLine, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "sparrow:", err)
		os.Exit(2)
	}

	if err := parseCLIContextWindow(&opts); err != nil {
		fmt.Fprintf(os.Stderr, "sparrow: --context-window: %v\n", err)
		os.Exit(2)
	}

	// --cwd switches the process working directory before anything cwd-derived is
	// resolved (tool roots, trust, hooks, project config, git info). Doing it here
	// — after parse, before config overlay and dispatch — means every downstream
	// os.Getwd() sees the requested directory, so sparrow behaves as if it had been
	// launched there. A bad path is a usage error (exit 2) rather than a silent
	// fall-through to the original directory.
	if opts.cwd != "" {
		if err := os.Chdir(opts.cwd); err != nil {
			fmt.Fprintf(os.Stderr, "sparrow: --cwd: %v\n", err)
			os.Exit(2)
		}
	}

	// Overlay ~/.config/sparrow/config.toml: file values replace built-in defaults,
	// but any flag the user set on the command line still wins (CLI > file >
	// default). A malformed file warns but does not abort — defaults apply.
	if cfg, err := config.LoadFileConfig(config.FileConfigPath()); err != nil {
		fmt.Fprintf(os.Stderr, "sparrow: %v\n", err)
	} else {
		opts.startupWarnings = collectContextConfigWarnings(cfg)
		applyFileConfig(&opts, cfg, flag.CommandLine.Changed)
	}

	opts.changed = flag.CommandLine.Changed
	if opts.dream || opts.githubReview {
		resolved, err := resolveSessionOptions(opts, session.SessionHeader{}, opts.changed, os.Stderr)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		opts = resolved
	}

	// --version is a standalone action: print build metadata and exit.
	if opts.showVersion {
		fmt.Printf("sparrow %s (commit %s, built %s)\n", version, commit, date)
		os.Exit(0)
	}

	// A prompt may also be supplied as positional args.
	if opts.prompt == "" {
		opts.prompt = strings.TrimSpace(strings.Join(flag.Args(), " "))
	}

	os.Exit(dispatchWithSignals(opts))
}

// Interactive modes own their interrupt handling. Let non-interactive
// drivers unwind their cleanup defers before main calls os.Exit.
func dispatchWithSignals(opts cliOptions) int {
	ctx := context.Background()
	if opts.prompt != "" || opts.githubReview || opts.dream || opts.subagentRPC {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		// Restore default handling so a second interrupt can force exit.
		context.AfterFunc(ctx, stop)
		if opts.subagentRPC {
			// The RPC scanner can be waiting for the next request.
			unblock := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
			defer unblock()
		}
	}
	return dispatch(ctx, opts, os.Stdout, os.Stderr)
}

// applyFileConfig overlays config.toml values onto opts, but only for flags the
// user did not set on the command line (changed reports whether a flag name was
// explicitly passed). This yields the precedence: CLI flag > config file >
// default. Zero-valued config fields never override.
func applyFileConfig(opts *cliOptions, cfg config.FileConfig, changed func(string) bool) {
	opts.configuredBaseURL = cfg.BaseURL
	opts.connectionConfig = cfg
	if !changed("workspace") {
		opts.workspace = cfg.Workspace.Mode
	}
	if !changed("review") {
		opts.review = cfg.Review.IsEnabled()
	}
	if !changed("review-level") {
		opts.reviewLevel = cfg.Review.Level
	}
	opts.models = config.NormalizeModels(cfg.Models)
	opts.defaultModel = cfg.DefaultModelID()
	if cfg.Model != "" && !changed("model") {
		opts.model = cfg.Model
	} else if cfg.Model == "" && !changed("model") && len(opts.models) > 0 {
		opts.model = opts.models[0].ID
	}
	if cfg.BaseURL != "" && !changed("base-url") {
		opts.baseURL = cfg.BaseURL
	}
	if changed("api-key") && opts.apiKey != "" {
		opts.apiKeySource = "cli --api-key"
	} else if cfg.APIKey != "" && !changed("api-key") {
		opts.apiKey = cfg.APIKey
		opts.apiKeySource = "config api_key"
	}
	if cfg.Credential != "" && !changed("api-key") {
		// A direct api_key in the file wins over a reference when both are set;
		// a reference only fills the gap (issue #568).
		if cfg.APIKey == "" {
			opts.credentialRef = cfg.Credential
			opts.apiKeySource = fmt.Sprintf("config credential %q", cfg.Credential)
		}
	}
	if cfg.Protocol != "" && !changed("protocol") {
		opts.protocol = cfg.Protocol
	}
	if cfg.Provider != "" && !changed("provider") {
		opts.provider = cfg.Provider
	}
	opts.defaultBaseURL = opts.baseURL
	opts.defaultProtocol = opts.protocol
	opts.defaultThinkingLevel = strings.TrimSpace(cfg.ThinkingLevel)
	if changed("thinking-level") {
		opts.thinkingLevelOverride = strings.TrimSpace(opts.thinkingLevel)
	}
	if w, err := cfg.ContextWindow.ResolveContextWindow(); err == nil && w > 0 {
		opts.defaultContextWindow = w
	}
	if cfg.OutputFormat != "" && !changed("output-format") {
		opts.outputFmt = cfg.OutputFormat
	}
	if cfg.Theme != "" && !changed("theme") {
		opts.theme = cfg.Theme
	}
	opts.showThinking = cfg.IsShowThinking()
	opts.showToolCalls = cfg.IsShowToolCalls()
	opts.autoRecap = cfg.Recap.IsEnabled()
	opts.autoRecapIdle = cfg.Recap.IdleDelay()
	opts.predictPrompt = cfg.IsPredictPrompt()
	opts.predictPromptHistory = cfg.IsPredictPromptHistory()
	opts.statusLine = cfg.StatusLine
	opts.planSettings = cfg.Plan
	opts.inlineScroll = cfg.InlineScroll
	if cfg.NoTools && !changed("no-tools") {
		opts.noTools = true
	}
	if cfg.NoSkills && !changed("no-skills") {
		opts.noSkills = true
	}
	if cfg.Approve && !changed("approve") {
		opts.approve = true
	}
	if cfg.SystemPrompt != "" && !changed("system-prompt") {
		opts.systemPrompt = cfg.SystemPrompt
	}
	// The tool boundary follows the standard precedence (CLI > file > default)
	// rather than the additive treatment prompts get below. Merging would be the
	// wrong semantics for a security boundary: a user passing --allowed-tools to
	// widen what the file's allowed_tools narrowed must actually get the wider
	// set, not the intersection. Each flag overrides its own key independently:
	// --allowed-tools does not clear a file-level disallowed_tools, and because
	// deny wins on conflict a file deny survives a CLI allow — re-admitting a
	// file-denied tool requires overriding --disallowed-tools on the CLI.
	if cfg.ToolProfile != "" && !changed("tool-profile") {
		opts.toolProfile = cfg.ToolProfile
	}
	if len(cfg.AllowedTools) > 0 && !changed("allowed-tools") && !changed("tool-profile") {
		opts.allowedTools = cfg.AllowedTools
	}
	if len(cfg.DisallowedTools) > 0 && !changed("disallowed-tools") {
		opts.disallowedTools = cfg.DisallowedTools
	}
	// prompts (settings tier) are additive with --prompt-template (CLI tier,
	// wired in #339), so they are always passed through when present.
	if len(cfg.Prompts) > 0 {
		opts.configPrompts = cfg.Prompts
	}
	if len(cfg.DisabledPlugins) > 0 {
		opts.disabledPlugins = append([]string(nil), cfg.DisabledPlugins...)
	}
	// The [memory]/[checkpoint]/[compaction] tables have no CLI flags, so they
	// are resolved (with defaults) and overlaid unconditionally — an absent set
	// of tables yields the default-safe MemorySettings.
	opts.memory = cfg.ResolveMemorySettings()
	// The [dream] table also has no CLI flags; normalize it (defaults applied when
	// the table is absent) so the interactive startup trigger has a resolved
	// Config. NewConfig treats a nil enabled as true, so dream is on by default.
	opts.dreamCfg = dream.NewConfig(cfg.Dream.Enabled, cfg.Dream.IntervalDays, cfg.Dream.RecentSessions).WithModel(cfg.Dream.Model)
}

// applySelectedModelConfig overlays a matching `[[models]]` entry onto opts
// for startup resolution (TUI, REPL, headless, dream), while preserving explicit
// CLI flags.
func applySelectedModelConfig(opts *cliOptions, changed func(string) bool, env func(string) string) {
	entry, ok := config.LookupModel(opts.models, opts.model)
	if !ok {
		return
	}
	opts.entryScoped = true
	opts.activeModelEntry = cli.CloneModelEntry(&entry)
	opts.model = entry.RequestModel()
	explicitProv, baseURL, protocol := cli.EffectiveEntryRouting(entry, opts.defaultBaseURL, opts.defaultProtocol, env)
	if !changed("provider") {
		opts.provider = explicitProv
	}
	if !changed("base-url") {
		opts.baseURL = baseURL
	}
	if !changed("protocol") {
		opts.protocol = protocol
	}
	if entry.Credential != "" && !changed("api-key") {
		opts.activeCredential = entry.Credential
	}
	if !changed("thinking-level") {
		if lvl, err := config.ParseThinkingLevel(entry.ThinkingLevel); err == nil && lvl != "" {
			opts.thinkingLevel = lvl
		}
	}
	if w, err := entry.ContextWindow.ResolveContextWindow(); err == nil && w > 0 {
		opts.entryContextWindow = w
	}
}

func parseCLIContextWindow(opts *cliOptions) error {
	if strings.TrimSpace(opts.contextWindowRaw) == "" {
		return nil
	}
	w, err := config.ParseContextWindow(opts.contextWindowRaw)
	if err != nil {
		return err
	}
	opts.contextWindowOverride = w
	return nil
}

func collectContextConfigWarnings(cfg config.FileConfig) []string {
	var warnings []string
	if _, err := cfg.ContextWindow.ResolveContextWindow(); err != nil {
		warnings = append(warnings, fmt.Sprintf("%v (ignoring top-level context_window)", err))
	}
	if cfg.Checkpoint.Reserved.Set && strings.TrimSpace(cfg.Checkpoint.Reserved.String()) != "" {
		if _, err := pubconfig.ResolveTokenBudget("checkpoint.reserved", cfg.Checkpoint.Reserved); err != nil {
			warnings = append(warnings, fmt.Sprintf("%v (ignoring checkpoint.reserved)", err))
		}
	}
	for _, m := range cfg.Models {
		id := strings.TrimSpace(m.ID)
		if _, err := m.ContextWindow.ResolveContextWindow(); err != nil {
			warnings = append(warnings, fmt.Sprintf("model %q: %v (ignoring context_window)", id, err))
		}
		if _, err := config.ParseThinkingLevel(m.ThinkingLevel); err != nil {
			warnings = append(warnings, fmt.Sprintf("model %q: %v (ignoring thinking_level)", id, err))
		}
		if m.Compaction != nil {
			if m.Compaction.MaxContext.Set && strings.TrimSpace(m.Compaction.MaxContext.String()) != "" {
				if _, err := pubconfig.ResolveTokenBudget("compaction.max_context", m.Compaction.MaxContext); err != nil {
					warnings = append(warnings, fmt.Sprintf("model %q: %v (ignoring compaction.max_context)", id, err))
				}
			}
			if m.Compaction.Reserved.Set && strings.TrimSpace(m.Compaction.Reserved.String()) != "" {
				if _, err := pubconfig.ResolveTokenBudget("compaction.reserved", m.Compaction.Reserved); err != nil {
					warnings = append(warnings, fmt.Sprintf("model %q: %v (ignoring compaction.reserved)", id, err))
				}
			}
		}
		if len(m.SamplingParamsByThinkingLevel) > 0 {
			levels := make([]string, 0, len(m.SamplingParamsByThinkingLevel))
			for lvl := range m.SamplingParamsByThinkingLevel {
				levels = append(levels, lvl)
			}
			sort.Strings(levels)
			for _, lvl := range levels {
				sp := m.SamplingParamsByThinkingLevel[lvl]
				if _, err := config.ParseThinkingLevel(strings.ToLower(lvl)); err != nil {
					warnings = append(warnings, fmt.Sprintf("model %q: sampling_params_by_thinking_level.%s: invalid thinking level (ignoring entry)", id, lvl))
				}
				if sp.Temperature != nil {
					t := *sp.Temperature
					if math.IsNaN(t) || math.IsInf(t, 0) || t < 0 || t > 2 {
						warnings = append(warnings, fmt.Sprintf("model %q: sampling_params_by_thinking_level.%s.temperature %v out of range [0, 2] (ignoring temperature)", id, lvl, t))
					}
				}
				if sp.TopP != nil {
					p := *sp.TopP
					if math.IsNaN(p) || math.IsInf(p, 0) || p <= 0 || p > 1 {
						warnings = append(warnings, fmt.Sprintf("model %q: sampling_params_by_thinking_level.%s.top_p %v out of range (0, 1] (ignoring top_p)", id, lvl, p))
					}
				}
			}
		}
		if m.ImageLimits != nil {
			if m.ImageLimits.MaxWidthPx < 0 {
				warnings = append(warnings, fmt.Sprintf("model %q: image_limits.max_width_px must be non-negative (%d) (ignoring limit)", id, m.ImageLimits.MaxWidthPx))
			}
			if m.ImageLimits.MaxHeightPx < 0 {
				warnings = append(warnings, fmt.Sprintf("model %q: image_limits.max_height_px must be non-negative (%d) (ignoring limit)", id, m.ImageLimits.MaxHeightPx))
			}
			if m.ImageLimits.MaxBytes < 0 {
				warnings = append(warnings, fmt.Sprintf("model %q: image_limits.max_bytes must be non-negative (%d) (ignoring limit)", id, m.ImageLimits.MaxBytes))
			}
		}
	}
	if cfg.Compaction.MaxContext.Set && strings.TrimSpace(cfg.Compaction.MaxContext.String()) != "" {
		if _, err := cfg.Compaction.ResolveMaxContext(); err != nil {
			warnings = append(warnings, fmt.Sprintf("%v (ignoring compaction.max_context)", err))
		}
	}
	return warnings
}

func entryCompaction(entry *config.ModelConfig) *pubconfig.CompactionBudget {
	if entry == nil {
		return nil
	}
	return entry.Compaction
}

func syncSubagentModelParams(env *run.Env, entry *config.ModelConfig, thinking agentcore.ThinkingLevel) {
	if env == nil {
		return
	}
	temp, topP := cli.ResolveEntrySamplingParams(entry, thinking)
	var imgLimits *pubconfig.ImageInputLimits
	if entry != nil {
		imgLimits = cli.CloneImageLimits(entry.ImageLimits)
	}
	env.SetSubagentModelParams(temp, topP, func(base provider.StreamFn) provider.StreamFn {
		return cli.WithOutputSettings(cli.WrapStreamWithImageLimits(base, imgLimits), entry)
	})
}

func warnInvalidContextConfig(cfg config.FileConfig, errOut io.Writer) {
	writeStartupWarnings(errOut, collectContextConfigWarnings(cfg))
}

func writeStartupWarnings(errOut io.Writer, warnings []string) {
	if errOut == nil {
		return
	}
	for _, w := range warnings {
		fmt.Fprintf(errOut, "sparrow: config warning: %s\n", w)
	}
}

// resolveStartupCredentials resolves named credential references from
// $SPARROW_HOME/.credentials.yaml. An entry-level `[[models]]` credential wins
// over top-level config `api_key`/`credential`, while an explicit CLI `--api-key`
// always wins.
func resolveStartupCredentials(opts *cliOptions, changed func(string) bool, errOut io.Writer) {
	if changed("api-key") && opts.apiKey != "" {
		opts.apiKeySource = "cli --api-key"
		opts.activeCredential = ""
		return
	}
	path := provider.CredentialFilePath()
	warned := false
	warnPerm := func() {
		if !warned && provider.CredentialFilePermissionsWarn(path) {
			fmt.Fprintf(errOut, "sparrow: warning: %s is readable by group/other; chmod 600 recommended\n", path)
			warned = true
		}
	}
	if opts.activeCredential != "" {
		warnPerm()
		key, err := provider.ResolveCredentialReference(path, opts.activeCredential)
		if err != nil {
			fmt.Fprintf(errOut, "sparrow: credential %q: %v\n", opts.activeCredential, err)
			// Never send an unrelated top-level api_key/credential to an entry
			// whose explicit credential failed to resolve.
			opts.activeCredential = ""
			opts.credentialRef = ""
			opts.apiKey = ""
			opts.apiKeySource = ""
			return
		}
		opts.apiKey = key
		opts.apiKeySource = fmt.Sprintf("config credential %q", opts.activeCredential)
		return
	}
	if opts.credentialRef != "" && opts.apiKey == "" {
		warnPerm()
		key, err := provider.ResolveCredentialReference(path, opts.credentialRef)
		if err != nil {
			fmt.Fprintf(errOut, "sparrow: credential %q: %v\n", opts.credentialRef, err)
		} else {
			opts.apiKey = key
			opts.apiKeySource = fmt.Sprintf("config credential %q", opts.credentialRef)
		}
	}
}

// dispatch runs the resolved command and returns a process exit code, writing
// diagnostics to errOut. It is the run-assembly seam: every path (list, REPL,
// headless, subagent-rpc) is reached from here, so the CLI's behavior can be
// exercised without re-parsing flags. A returned code of 0 is success.
func dispatch(ctx context.Context, opts cliOptions, out, errOut io.Writer) int {
	// --subagent-rpc is a fully separate mode: speak the sub-agent JSON-RPC
	// protocol over stdio and exit. It is the subprocess end of process-isolated
	// sub-agents and shares nothing with the interactive/headless paths.
	if opts.subagentRPC {
		writeStartupWarnings(errOut, opts.startupWarnings)
		return headless.RunSubAgentRPC(ctx, os.Stdin, out, errOut)
	}

	// --dream is the subprocess consolidation mode (SPEC §4.1/§4.2): run one
	// memory-consolidation pass to completion, emit a single-line Report JSON on
	// stdout (progress/logs go to stderr), and exit 0 on success / 1 on failure.
	// It runs before any interactive/headless session assembly and honors -C/--cwd
	// for the project scope (applied above via os.Chdir). It shares nothing with
	// the REPL/headless paths.
	if opts.dream {
		writeStartupWarnings(errOut, opts.startupWarnings)
		return runDream(ctx, opts, out, errOut)
	}

	// --github-review is a standalone long-running mode: the isolated webhook
	// listener (issue #567). It shares nothing with interactive/headless paths.
	if opts.githubReview {
		writeStartupWarnings(errOut, opts.startupWarnings)
		return runGitHubReview(ctx, opts, errOut)
	}

	// --list-sessions is a standalone action: print and exit.
	if opts.listSessions {
		writeStartupWarnings(errOut, opts.startupWarnings)
		if err := headless.PrintSessions(out); err != nil {
			fmt.Fprintf(errOut, "sparrow: %v\n", err)
			return 1
		}
		return 0
	}

	if err := validateSessionFlags(opts); err != nil {
		fmt.Fprintln(errOut, "sparrow:", err)
		return 2
	}
	// --continue resolves to the most recently updated session id.
	resumeID := opts.resumeID
	if opts.continueLast && resumeID == "" {
		id, err := headless.MostRecentSessionID()
		if err != nil {
			writeStartupWarnings(errOut, opts.startupWarnings)
			fmt.Fprintf(errOut, "sparrow: %v\n", err)
			return 1
		}
		if id == "" {
			writeStartupWarnings(errOut, opts.startupWarnings)
			fmt.Fprintln(errOut, "sparrow: no sessions to continue in the current project")
			return 1
		}
		resumeID = id
	}

	var header session.SessionHeader
	if resumeID != "" {
		store, err := headless.SessionStore()
		if err == nil {
			resumeID, header, err = selectSession(store, resumeID, opts, os.Stdin, errOut)
		}
		if err != nil {
			fmt.Fprintf(errOut, "sparrow: resume failed: %v\n", err)
			return 1
		}
	}
	changed := opts.changed
	if changed == nil {
		changed = func(string) bool { return false }
	}
	restore := resumeLive(opts, changed, errOut)
	overridePrompt := changed("system-prompt") || changed("append-system-prompt")
	resolved, resolveErr := resolveSessionOptions(opts, header, changed, errOut)
	if resolveErr != nil {
		fmt.Fprintf(errOut, "sparrow: resume failed: %v\n", resolveErr)
		return 1
	}
	opts = resolved

	// No prompt + an interactive terminal → start the interactive UI. By default
	// this is the full-screen TUI (US-001); --no-tui (or a non-terminal stdout)
	// forces the line-based REPL (US-003). A --resume id also enters the
	// interactive UI to continue an existing session. No prompt with a
	// non-terminal stdout (pipe/CI) and no resume is an error, since there is
	// nothing to run and nothing to interact with.
	if opts.workspace != "" && opts.workspace != "direct" && opts.workspace != "worktree" {
		fmt.Fprintf(errOut, "sparrow: invalid --workspace %q (want direct|worktree)\n", opts.workspace)
		return 2
	}
	if opts.semanticFlag && opts.noSemanticFlag {
		fmt.Fprintln(errOut, "sparrow: --semantic and --no-semantic are mutually exclusive")
		return 2
	}
	reviewLevel := config.ReviewConfig{Level: opts.reviewLevel}.EffectiveLevel()
	if reviewLevel != "minimal" && reviewLevel != "standard" && reviewLevel != "thorough" {
		fmt.Fprintf(errOut, "sparrow: invalid review level %q (want minimal|standard|thorough)\n", opts.reviewLevel)
		return 2
	}
	reviewEnabled := opts.review
	reviewCfg := config.ReviewConfig{Enabled: &reviewEnabled, Level: reviewLevel}
	envFileCfg := opts.connectionConfig
	if opts.workspace != "" {
		envFileCfg.Workspace.Mode = opts.workspace
	}
	if opts.semanticFlag {
		v := true
		envFileCfg.Semantic.Enabled = &v
	} else if opts.noSemanticFlag {
		v := false
		envFileCfg.Semantic.Enabled = &v
	}

	if opts.prompt == "" {
		isTTY := ui.StdoutIsTerminal()
		if resumeID == "" && !isTTY {
			writeStartupWarnings(errOut, opts.startupWarnings)
			fmt.Fprintln(errOut, "sparrow: no prompt (use -p \"...\" or positional args)")
			return 2
		}
		policy, err := resolveEffectiveToolPolicy(opts)
		if err != nil {
			writeStartupWarnings(errOut, opts.startupWarnings)
			fmt.Fprintf(errOut, "sparrow: %v\n", err)
			return 2
		}
		env, err := run.SetupEnvWithDisabledPluginsAndConfig(opts.model, opts.baseURL, opts.protocol, opts.provider, opts.apiKey, opts.noTools, opts.noSkills, opts.systemPrompt, opts.appendSystemPrompt, opts.memory.Memory.Enabled, policy, "", opts.disabledPlugins, &envFileCfg)
		if err != nil {
			writeStartupWarnings(errOut, opts.startupWarnings)
			fmt.Fprintf(errOut, "sparrow: %v\n", err)
			return setupExitCode(err)
		}
		defer func() {
			env.CloseSemantic()
			env.CloseSwarm(errOut)
			if env.Workspace != nil {
				wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_, _ = env.CloseWorkspace(wctx, false)
				cancel()
			}
		}()
		opts.model = provider.ResolvedModelID(env.Provider, env.ProviderName, opts.model)
		contextWindow := cli.ResolveContextWindow(opts.contextWindowOverride, opts.entryContextWindow, env.ProviderName, opts.model, opts.defaultContextWindow)
		compSettings := cli.ResolveCompactionSettings(contextWindow, opts.memory.MaxContext, opts.memory.CheckpointReserved, entryCompaction(opts.activeModelEntry))
		env.SetSubagentContext(contextWindow, compSettings)
		env.SetSubagentRouting(opts.baseURL, opts.protocol, opts.providerExplicit)
		onModelSwitch := func(live *cli.LiveConfig, creds *provider.CredentialStore) {
			if live == nil {
				return
			}
			env.SetSubagentRuntime(live.Model, live.ProviderName, live.Provider, creds, live.ContextWindow, live.CompactionSettings(), run.SubagentRoute{BaseURL: live.BaseURL, Protocol: live.Protocol, ProviderExplicit: live.ProviderExplicit})
			env.SetSubagentThinkingLevel(live.ThinkingLevel)
			temp, topP := live.SamplingParams()
			imgLimits := live.ImageLimits()
			entry := live.ActiveModelEntry
			env.SetSubagentModelParams(temp, topP, func(base provider.StreamFn) provider.StreamFn {
				return cli.WithOutputSettings(cli.WrapStreamWithImageLimits(base, imgLimits), entry)
			})
		}
		if env.BashJobs != nil {
			defer env.BashJobs.KillAll()
		}
		if env.Plugins != nil {
			defer env.Plugins.Close()
		}
		if env.Memory != nil {
			defer env.Memory.Close()
		}
		thinking, defaultThinking, thinkingOverride, err := resolveInteractiveThinking(&opts)
		if err != nil {
			writeStartupWarnings(errOut, opts.startupWarnings)
			fmt.Fprintf(errOut, "sparrow: %v\n", err)
			return 2
		}
		env.SetSubagentThinkingLevel(thinking)
		syncSubagentModelParams(&env, opts.activeModelEntry, thinking)
		if shouldUseTUI(opts, isTTY) {
			// Refresh the cached latest-release check off the hot path so the banner
			// can show an upgrade hint on this or the next launch without blocking
			// startup (US-004). No-ops for dev builds or a fresh cache.
			selfupdate.StartBackgroundCheck(version)
			res, err := tui.Run(tui.Options{
				Workspace:                  env.Workspace,
				Review:                     reviewCfg,
				ResumeConfig:               restore,
				OverridePrompt:             overridePrompt,
				SetSubagentHooks:           env.SetSubagentToolHooks,
				Model:                      opts.model,
				ProviderName:               env.ProviderName,
				ProviderExplicit:           opts.providerExplicit,
				Provider:                   env.Provider,
				BaseURL:                    opts.baseURL,
				APIKey:                     opts.apiKey,
				APIKeySource:               opts.apiKeySource,
				ActiveCredential:           opts.activeCredential,
				Protocol:                   opts.protocol,
				DefaultBaseURL:             opts.defaultBaseURL,
				DefaultProtocol:            opts.defaultProtocol,
				EntryScoped:                opts.entryScoped,
				Models:                     opts.models,
				DefaultModel:               opts.defaultModel,
				ContextWindow:              contextWindow,
				ContextWindowOverride:      opts.contextWindowOverride,
				DefaultContextWindow:       opts.defaultContextWindow,
				MaxContext:                 opts.memory.MaxContext,
				CheckpointReserved:         opts.memory.CheckpointReserved,
				ActiveModelEntry:           opts.activeModelEntry,
				Plan:                       opts.planSettings,
				OnModelSwitch:              onModelSwitch,
				Version:                    version,
				ThinkingLevel:              thinking,
				ThinkingLevelOverride:      thinkingOverride,
				DefaultThinkingLevel:       defaultThinking,
				Tools:                      env.Tools,
				SysPrompt:                  env.SysPrompt,
				ResumeID:                   resumeID,
				Start:                      opts.start,
				Approve:                    opts.approve,
				Skills:                     env.Skills,
				SkillWarnings:              env.SkillWarnings,
				StartupWarnings:            opts.startupWarnings,
				Plugins:                    env.Plugins,
				Memory:                     env.Memory,
				Swarm:                      env.Swarm,
				ToolPolicy:                 env.Policy,
				ConfigPrompts:              opts.configPrompts,
				CliPrompts:                 opts.promptTemplates,
				NoPromptTemplates:          opts.noPromptTemplates,
				Theme:                      opts.theme,
				HideThinking:               !opts.showThinking,
				HideToolCalls:              !opts.showToolCalls,
				AutoRecap:                  opts.autoRecap,
				AutoRecapIdle:              opts.autoRecapIdle,
				Dream:                      opts.dreamCfg,
				PredictPrompt:              opts.predictPrompt,
				PredictPromptHistory:       opts.predictPromptHistory,
				StatusLineCommand:          opts.statusLine.EffectiveCommand(),
				StatusLineRefresh:          opts.statusLine.RefreshInterval(),
				StatusLineTimeout:          opts.statusLine.Timeout(),
				StatusLineMirrorTranscript: opts.statusLine.EffectiveCommand() != "" && opts.statusLine.MirrorTranscript,
				InlineScroll:               opts.inlineScroll,
			})
			if err != nil {
				fmt.Fprintf(errOut, "sparrow: %v\n", err)
				return 1
			}
			if hint := res.ResumeHint(); hint != "" {
				fmt.Fprint(out, hint)
			}
			if res.WorkspaceSummary != "" {
				fmt.Fprintln(errOut, res.WorkspaceSummary)
			}
			return 0
		}
		writeStartupWarnings(errOut, opts.startupWarnings)
		run.WriteSkillWarnings(errOut, env.SkillWarnings)
		if err := repl.Run(repl.Options{
			Workspace:             env.Workspace,
			Review:                reviewCfg,
			SetSubagentHooks:      env.SetSubagentToolHooks,
			ResumeConfig:          restore,
			OverridePrompt:        overridePrompt,
			Model:                 opts.model,
			ProviderName:          env.ProviderName,
			ProviderExplicit:      opts.providerExplicit,
			Provider:              env.Provider,
			BaseURL:               opts.baseURL,
			APIKey:                opts.apiKey,
			APIKeySource:          opts.apiKeySource,
			ActiveCredential:      opts.activeCredential,
			Protocol:              opts.protocol,
			DefaultBaseURL:        opts.defaultBaseURL,
			DefaultProtocol:       opts.defaultProtocol,
			EntryScoped:           opts.entryScoped,
			Models:                opts.models,
			DefaultModel:          opts.defaultModel,
			ContextWindow:         contextWindow,
			ContextWindowOverride: opts.contextWindowOverride,
			DefaultContextWindow:  opts.defaultContextWindow,
			MaxContext:            opts.memory.MaxContext,
			CheckpointReserved:    opts.memory.CheckpointReserved,
			ActiveModelEntry:      opts.activeModelEntry,
			Plan:                  opts.planSettings,
			OnModelSwitch:         onModelSwitch,
			ThinkingLevel:         thinking,
			ThinkingLevelOverride: thinkingOverride,
			DefaultThinkingLevel:  defaultThinking,
			Tools:                 env.Tools,
			SysPrompt:             env.SysPrompt,
			ResumeID:              resumeID,
			Start:                 opts.start,
			Approve:               opts.approve,
			Skills:                env.Skills,
			Plugins:               env.Plugins,
			Memory:                env.Memory,
			Swarm:                 env.Swarm,
			ToolPolicy:            env.Policy,
			ConfigPrompts:         opts.configPrompts,
			CliPrompts:            opts.promptTemplates,
			NoPromptTemplates:     opts.noPromptTemplates,
			Dream:                 opts.dreamCfg,
		}); err != nil {
			fmt.Fprintf(errOut, "sparrow: %v\n", err)
			return 1
		}
		return 0
	}

	writeStartupWarnings(errOut, opts.startupWarnings)
	mode, err := headless.ParseOutputMode(opts.outputFmt)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 2
	}

	policy, err := resolveEffectiveToolPolicy(opts)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 2
	}
	env, err := run.SetupEnvWithDisabledPluginsAndConfig(opts.model, opts.baseURL, opts.protocol, opts.provider, opts.apiKey, opts.noTools, opts.noSkills, opts.systemPrompt, opts.appendSystemPrompt, opts.memory.Memory.Enabled, policy, "", opts.disabledPlugins, &envFileCfg)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return setupExitCode(err)
	}
	defer func() {
		env.CloseSemantic()
		env.CloseSwarm(nil)
		if env.Workspace != nil {
			wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, _ = env.CloseWorkspace(wctx, false)
			cancel()
		}
	}()
	opts.model = provider.ResolvedModelID(env.Provider, env.ProviderName, opts.model)
	contextWindow := cli.ResolveContextWindow(opts.contextWindowOverride, opts.entryContextWindow, env.ProviderName, opts.model, opts.defaultContextWindow)
	compSettings := cli.ResolveCompactionSettings(contextWindow, opts.memory.MaxContext, opts.memory.CheckpointReserved, entryCompaction(opts.activeModelEntry))
	env.SetSubagentContext(contextWindow, compSettings)
	env.SetSubagentRouting(opts.baseURL, opts.protocol, opts.providerExplicit)
	if env.BashJobs != nil {
		defer env.BashJobs.KillAll()
	}
	if env.Plugins != nil {
		defer env.Plugins.Close()
	}
	if env.Memory != nil {
		defer env.Memory.Close()
	}
	run.WriteSkillWarnings(errOut, env.SkillWarnings)
	return headless.Run(ctx, headless.RunParams{
		WorkspaceApply:      opts.workspaceApply,
		Review:              reviewCfg,
		Approve:             opts.approve,
		BaseURL:             opts.baseURL,
		Protocol:            opts.protocol,
		OverridePrompt:      overridePrompt,
		Mode:                mode,
		Env:                 env,
		Prompt:              opts.prompt,
		Model:               opts.model,
		APIKey:              opts.apiKey,
		ThinkingLevel:       opts.thinkingLevel,
		GlobalThinkingLevel: opts.defaultThinkingLevel,
		ResumeID:            resumeID,
		Start:               opts.start,
		ContextWindow:       contextWindow,
		MaxContext:          opts.memory.MaxContext,
		CheckpointReserved:  opts.memory.CheckpointReserved,
		ActiveModelEntry:    opts.activeModelEntry,
	}, out, errOut)
}

// resolveInteractiveThinking resolves the active, fallback default, and CLI
// override thinking levels for interactive startup. A malformed top-level
// config.toml thinking_level is warned and ignored only when shadowed by an
// explicit --thinking-level flag or valid [[models]].thinking_level; layer
// file errors from run.ResolveThinkingLevel are never swallowed.
func resolveInteractiveThinking(opts *cliOptions) (thinking, defaultThinking, thinkingOverride agentcore.ThinkingLevel, err error) {
	thinking, err = run.ResolveThinkingWithGlobal(opts.thinkingLevel, opts.defaultThinkingLevel)
	if err != nil {
		return "", "", "", err
	}
	defaultArg := opts.defaultThinkingLevel
	if _, parseErr := config.ParseThinkingLevel(defaultArg); parseErr != nil {
		opts.startupWarnings = append(opts.startupWarnings, fmt.Sprintf("%v (ignoring top-level thinking_level)", parseErr))
		defaultArg = ""
	}
	defaultThinking, err = run.ResolveThinkingWithGlobal("", defaultArg)
	if err != nil {
		return "", "", "", err
	}
	if opts.thinkingLevelOverride != "" {
		thinkingOverride = thinking
	}
	return thinking, defaultThinking, thinkingOverride, nil
}

// resolveEffectiveToolPolicy combines --tool-profile / tool_profile with
// --allowed-tools / --disallowed-tools. An explicit allowedTools list overrides
// the profile allowlist; disallowedTools always applies on top (fail-closed).
func resolveEffectiveToolPolicy(opts cliOptions) (run.ToolPolicy, error) {
	profileAllow, err := run.ResolveToolProfile(opts.toolProfile)
	if err != nil {
		return run.ToolPolicy{}, err
	}
	allow := profileAllow
	fromProfile := len(profileAllow) > 0
	if len(opts.allowedTools) > 0 {
		allow = opts.allowedTools
		fromProfile = false
	}
	pol := run.NewToolPolicy(allow, opts.disallowedTools)
	pol.FromProfile = fromProfile
	return pol, nil
}

// setupExitCode maps a run.SetupEnv failure to a process exit code. A bad tool
// policy or profile is a usage error (2), matching --cwd and --output-format;
// everything else — provider resolution, prompt assembly — is a runtime failure (1).
func setupExitCode(err error) int {
	var policyErr *run.ToolPolicyError
	var profileErr *run.ToolProfileError
	if errors.As(err, &policyErr) || errors.As(err, &profileErr) {
		return 2
	}
	return 1
}

// runDream executes the subprocess memory-consolidation pass (SPEC §4.1/§4.2).
// It runs dream.Runner to completion, marshals the resulting Report as a single
// line of JSON on stdout (the parent/scheduler parses this), and returns the
// process exit code: 0 on success (including a "skipped" run when another dream
// holds the lock) or 1 on failure. Progress and diagnostics go to errOut. The
// project scope comes from the working directory, which -C/--cwd already applied
// via os.Chdir before dispatch, so an empty ProjectDir here resolves to cwd.
// runGitHubReview serves the isolated GitHub ready-for-review webhook
// (issue #567). The secret is resolved indirectly — the flag names the env var
// that carries the high-entropy shared secret — so it never sits in config or
// the process list. The provider/environment resolve through the normal
// SetupEnv chain, but each review run executes only the read-only tool subset.
func runGitHubReview(ctx context.Context, opts cliOptions, errOut io.Writer) int {
	secret := strings.TrimSpace(os.Getenv(strings.TrimSpace(opts.githubWebhookSecretEnv)))
	if secret == "" {
		fmt.Fprintf(errOut, "sparrow: --github-review requires a webhook secret in $%s\n", opts.githubWebhookSecretEnv)
		return 2
	}
	// Webhook reviews manage their own per-PR checkout.
	reviewCfg := opts.connectionConfig
	reviewCfg.Workspace.Mode = "direct"
	policy, err := resolveEffectiveToolPolicy(opts)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 2
	}
	env, err := run.SetupEnvWithDisabledPluginsAndConfig(opts.model, opts.baseURL, opts.protocol, opts.provider, opts.apiKey, opts.noTools, opts.noSkills, opts.systemPrompt, opts.appendSystemPrompt, opts.memory.Memory.Enabled, policy, "", opts.disabledPlugins, &reviewCfg)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return setupExitCode(err)
	}
	defer env.CloseSwarm(errOut)
	defer env.CloseSemantic()
	if env.Plugins != nil {
		defer env.Plugins.Close()
	}
	if env.Memory != nil {
		defer env.Memory.Close()
	}
	opts.model = provider.ResolvedModelID(env.Provider, env.ProviderName, opts.model)
	thinking, err := run.ResolveThinkingWithGlobal(opts.thinkingLevel, opts.defaultThinkingLevel)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 2
	}
	contextWindow := cli.ResolveContextWindow(opts.contextWindowOverride, opts.entryContextWindow, env.ProviderName, opts.model, opts.defaultContextWindow)
	compSettings := cli.ResolveCompactionSettings(contextWindow, opts.memory.MaxContext, opts.memory.CheckpointReserved, entryCompaction(opts.activeModelEntry))
	env.SetSubagentContext(contextWindow, compSettings)
	env.SetSubagentRouting(opts.baseURL, opts.protocol, opts.providerExplicit)
	env.SetSubagentThinkingLevel(thinking)
	syncSubagentModelParams(&env, opts.activeModelEntry, thinking)
	run.WriteSkillWarnings(errOut, env.SkillWarnings)
	store, err := headless.SessionStore()
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 1
	}
	srv := newGitHubReviewServer(secret, opts, env, store, thinking, contextWindow, compSettings, errOut)
	srv.BaseContext = ctx
	defer func() {
		drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(drain); err != nil {
			fmt.Fprintf(errOut, "sparrow: waiting for reviews: %v\n", err)
		}
	}()
	fmt.Fprintf(errOut, "sparrow: github review webhook listening on %s (repo filter: %q; TLS reverse proxy required in front)\n", opts.githubWebhookAddr, opts.githubWebhookRepo)
	httpSrv := &http.Server{Addr: opts.githubWebhookAddr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.ListenAndServe() }()
	select {
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(errOut, "sparrow: webhook listener: %v\n", err)
			return 1
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdown); err != nil {
			_ = httpSrv.Close()
			fmt.Fprintf(errOut, "sparrow: webhook shutdown: %v\n", err)
			return 1
		}
	}
	return 0
}

func newGitHubReviewServer(
	secret string,
	opts cliOptions,
	env run.Env,
	store *session.Store,
	thinking agentcore.ThinkingLevel,
	contextWindow int,
	compSettings compaction.CompactionSettings,
	errOut io.Writer,
) *webhook.Server {
	temp, topP := cli.ResolveEntrySamplingParams(opts.activeModelEntry, thinking)
	var imgLimits *pubconfig.ImageInputLimits
	if opts.activeModelEntry != nil {
		imgLimits = cli.CloneImageLimits(opts.activeModelEntry.ImageLimits)
	}
	srv := &webhook.Server{
		Secret:        secret,
		Repo:          opts.githubWebhookRepo,
		Store:         store,
		Workspace:     env.Cwd,
		Model:         opts.model,
		ProviderName:  env.ProviderName,
		BaseURL:       opts.baseURL,
		Protocol:      opts.protocol,
		SysPrompt:     env.SysPrompt,
		APIKey:        opts.apiKey,
		Provider:      env.Provider,
		ContextWindow: contextWindow,
		Compaction:    compSettings,
		ThinkingLevel: thinking,
		Temperature:   temp,
		TopP:          topP,
		ImageLimits:   imgLimits,
		ErrOut:        errOut,

		ActiveModelEntry: cli.CloneModelEntry(opts.activeModelEntry),
	}
	srv.Runner = srv.DefaultRunner()
	return srv
}

func runDream(ctx context.Context, opts cliOptions, out, errOut io.Writer) int {
	projectDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: dream: %v\n", err)
		return 1
	}
	// The dream pass reuses the main-session model (SPEC Q3): resolve the same
	// model/provider/api-key tuple cmd/sparrow already overlaid from flags+config,
	// and inject a real LLM-backed Consolidator so `sparrow --dream` performs the
	// semantic merge/prune step (not just the deterministic dedup/path-clean).
	thinking, err := run.ResolveThinkingWithGlobal(opts.thinkingLevel, opts.defaultThinkingLevel)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: dream: %v\n", err)
		return 1
	}
	if err := applyDreamParentFromEnv(&opts, &thinking, os.Getenv); err != nil {
		fmt.Fprintf(errOut, "sparrow: dream: %v\n", err)
		return 1
	}
	cons, err := resolveDreamConsolidator(ctx, opts, thinking)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: dream: %v\n", err)
		return 1
	}
	r := &dream.Runner{Consolidator: cons}
	report, err := r.Run(ctx, dream.RunOptions{
		DryRun:         opts.dreamDryRun,
		ProjectDir:     projectDir,
		RecentSessions: opts.dreamCfg.RecentSessions,
	})
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: dream: %v\n", err)
		return 1
	}
	// Single-line JSON on stdout is the stdout contract (SPEC §4.2). Encoder
	// writes a trailing newline, keeping the report one line.
	if err := json.NewEncoder(out).Encode(report); err != nil {
		fmt.Fprintf(errOut, "sparrow: dream: encode report: %v\n", err)
		return 1
	}
	return 0
}

// applyDreamParentFromEnv overlays the interactive parent's live model tuple
// (passed via SPARROW_DREAM_PARENT_* env vars by dreamcmd.SpawnSubprocess) onto
// the child's file/flag-resolved opts and thinking level so [dream].model empty
// inherits the live session model. Non-empty [dream].model still resolves on
// top of this baseline through SwitchModel's credential isolation rules.
func applyDreamParentFromEnv(opts *cliOptions, thinking *agentcore.ThinkingLevel, getenv func(string) string) error {
	pm := dreamcmd.ParentModelFromEnv(getenv)
	if pm == nil {
		return nil
	}
	opts.model = pm.Model
	opts.baseURL = pm.BaseURL
	opts.protocol = pm.Protocol
	opts.provider = pm.Provider
	opts.apiKey = pm.APIKey
	opts.apiKeySource = pm.APIKeySource
	opts.activeCredential = pm.ActiveCredential
	opts.entryScoped = pm.EntryScoped
	if pm.DefaultBaseURL != "" {
		opts.defaultBaseURL = pm.DefaultBaseURL
	}
	if pm.DefaultProtocol != "" {
		opts.defaultProtocol = pm.DefaultProtocol
	}
	if pm.ThinkingLevel != "" {
		lvl, err := pubconfig.ParseThinkingLevel(pm.ThinkingLevel)
		if err != nil || lvl == "" {
			return fmt.Errorf("invalid parent thinking level %q", pm.ThinkingLevel)
		}
		*thinking = agentcore.ThinkingLevel(lvl)
	}
	return nil
}

// dreamModelSettings is the resolved request tuple for the dream consolidator.
type dreamModelSettings struct {
	model        string
	baseURL      string
	protocol     string
	providerName string
	apiKey       string
	thinking     agentcore.ThinkingLevel
}

func resolveDreamConsolidator(ctx context.Context, opts cliOptions, thinking agentcore.ThinkingLevel) (dream.Consolidator, error) {
	s, err := resolveDreamModelSettings(ctx, opts, thinking)
	if err != nil {
		return nil, err
	}
	return dream.NewLLMConsolidator(s.model, s.baseURL, s.protocol, s.providerName, s.apiKey, s.thinking)
}

// resolveDreamModelSettings resolves [dream].model through the same SwitchModel
// chain as /model (named connections and credentials, [[models]] entries, or
// heuristic routing) on an isolated copy of the live config so parent settings
// and credentials are not mutated. Empty [dream].model inherits opts unchanged.
func resolveDreamModelSettings(ctx context.Context, opts cliOptions, thinking agentcore.ThinkingLevel) (dreamModelSettings, error) {
	dreamModel := strings.TrimSpace(opts.dreamCfg.Model)
	if dreamModel == "" {
		return dreamModelSettings{opts.model, opts.baseURL, opts.protocol, opts.provider, opts.apiKey, thinking}, nil
	}

	models := opts.models
	cc := opts.connectionConfig
	if len(cc.Connections) > 0 || cc.Connection != "" || len(cc.Models) > 0 {
		extra := dreamModel
		if prefix, rest, ok := strings.Cut(dreamModel, ":"); ok {
			if _, named := cc.Connections[prefix]; named {
				extra = rest
			}
		}
		entries, err := cc.ConnectionModels(extra)
		if err != nil {
			return dreamModelSettings{}, fmt.Errorf("resolve [dream].model %q: %w", dreamModel, err)
		}
		models = config.NormalizeModels(entries)
	}

	creds := cli.NewCredentialStore(opts.provider, opts.apiKey, opts.apiKeySource, opts.activeCredential).ForSideRun()
	side := &cli.LiveConfig{
		Model:                 opts.model,
		ProviderName:          opts.provider,
		BaseURL:               opts.baseURL,
		Protocol:              opts.protocol,
		DefaultBaseURL:        opts.defaultBaseURL,
		DefaultProtocol:       opts.defaultProtocol,
		ConfiguredModels:      models,
		ActiveCredential:      opts.activeCredential,
		EntryScoped:           opts.entryScoped,
		ThinkingLevel:         thinking,
		DefaultThinkingLevel:  thinking,
		ContextWindowOverride: opts.contextWindowOverride,
		DefaultContextWindow:  opts.defaultContextWindow,
		ActiveModelEntry:      opts.activeModelEntry,
	}
	if msg, ok := prompts.SwitchModel(side, creds, dreamModel); !ok {
		return dreamModelSettings{}, fmt.Errorf("resolve [dream].model %q: %s", dreamModel, msg)
	}
	key := creds.GetAPIKey(ctx, side.ProviderName)
	return dreamModelSettings{side.Model, side.BaseURL, side.Protocol, side.ProviderName, key, side.ThinkingLevel}, nil
}

// shouldUseTUI is the pure entry-gating predicate for the no-prompt path
// (US-001, SPEC 4.2/5.2): the full-screen TUI is used only when stdout is a TTY
// and --no-tui was not set. --no-tui or a non-terminal stdout always forces the
// line-based REPL. Keeping the decision in a side-effect-free function lets the
// gating be unit-tested without a real terminal or spawning Bubble Tea (see
// TestDispatchTUIGating); dispatch handles the non-TTY/no-resume usage error
// before calling this, so it only decides TUI-vs-REPL for the interactive case.
func shouldUseTUI(opts cliOptions, isTTY bool) bool {
	return isTTY && !opts.noTUI
}

// writeUsage prints the top-level help: usage lines, the positional
// subcommands that main() dispatches before pflag parsing, the flag block
// (printFlags), and the provider list. printFlags is a callback so tests can
// exercise the command listing without the CLI's global flag set.
func writeUsage(out io.Writer, prog string, printFlags func()) {
	fmt.Fprintf(out, "Usage of %s:\n", prog)
	fmt.Fprintf(out, "  %s [flags]\n", prog)
	fmt.Fprintf(out, "  %s <command> [args]\n\n", prog)
	fmt.Fprintln(out, "Commands:")
	commands := []struct{ usage, desc string }{
		{"init [--model id]", "create config or back up and update the default model"},
		{"doctor [--fix]", "diagnose config and credential permissions offline"},
		{"provider list|status|models|check", "inspect providers or check a model endpoint"},
		{"install <pkg>...", "install packages from npm: sources (e.g. npm:pi-mcp-adapter)"},
		{"list", "list installed packages"},
		{"uninstall <pkg>...", "uninstall installed packages"},
		{"update", "self-update the sparrow binary to the latest GitHub release"},
		{"update <pkg>...", "update installed packages to their latest versions"},
		{"session export <session-id>", "export a session as md, json, or html"},
		{"session list [--project|--all]", "list stored interactive sessions"},
		{"subagents [--json] [--all]", "show sub-agent snapshots (also --pane <p>, --session <id>)"},
		{"workspace apply <bundle.json>", "replay a saved worktree patch bundle (optional --root <repoDir>)"},
		{"verify [--deep] [--base ref] [--strict] [--json]", "run project checks in an isolated worktree (see sparrow verify -h)"},
		{"behavior diff|bisect|shrink|capture|contract ...", "compare behaviors across commits and manage behavior contracts"},
	}
	for _, c := range commands {
		fmt.Fprintf(out, "  %-30s %s\n", c.usage, c.desc)
	}
	fmt.Fprintln(out, "\nFlags:")
	printFlags()
	fmt.Fprintln(out)
	cli.PrintProviderHelp(out)
}

// hasHelpFlag reports whether args contains -h or --help before any "--"
// end-of-flags separator.
func hasHelpFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

// writeUpdateUsage prints help text for `sparrow update`.
func writeUpdateUsage(out io.Writer, prog string) {
	fmt.Fprintf(out, "Usage:\n")
	fmt.Fprintf(out, "  %s update              self-update the sparrow binary to the latest GitHub release\n", prog)
	fmt.Fprintf(out, "  %s update --check      check for a new version without installing it\n", prog)
	fmt.Fprintf(out, "  %s update <pkg>...     update installed packages to their latest versions\n", prog)
}

// updateIsSelfUpdate classifies the arguments that follow `sparrow update` (US-003)
// to route between binary self-update and pkgmgr package-update. It returns true
// — self-update — when no positional package name is present: any argument that
// does not begin with '-' is treated as a package name and routes to
// package-update, while flags-only invocations (e.g. `sparrow update --check`) stay
// on the self-update path. Keeping the decision side-effect-free lets the routing
// be unit-tested without spawning either update path (see TestUpdateIsSelfUpdate).
func updateIsSelfUpdate(rest []string) bool {
	for _, a := range rest {
		if !strings.HasPrefix(a, "-") {
			return false
		}
	}
	return true
}
