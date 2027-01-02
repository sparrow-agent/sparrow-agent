package tui

import (
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
	"github.com/sparrow-agent/sparrow-agent/internal/memory"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
)

// Options carries the resolved run configuration into Run. It deliberately
// mirrors repl.Options (see internal/cli/repl/interactive.go) field-for-field so
// cmd/sparrow's dispatch can map the same assembled environment to either path, and
// so downstream nodes can port the REPL's session/live/slash/trust wiring into
// the TUI without reshaping the entry seam. This skeleton node does not yet
// consume most fields — they are here to lock the contract.
type Options struct {
	Workspace        *run.WorkspaceSession
	Review           config.ReviewConfig
	ResumeConfig     cli.ResumeFunc
	OverridePrompt   bool
	SetSubagentHooks func(agentcore.BeforeToolCallFunc, agentcore.AfterToolCallFunc)
	Model            string
	ProviderName     string
	ProviderExplicit bool
	Provider         provider.Provider
	BaseURL          string
	APIKey           string
	APIKeySource     string
	ActiveCredential string
	Protocol         string
	DefaultBaseURL   string
	DefaultProtocol  string
	EntryScoped      bool
	Models           []config.ModelConfig
	// DefaultModel is the startup default model id implied by config.toml
	// (top-level model, or the first [[models]] entry when omitted). The /model
	// picker marks it "default"; Ctrl+S persists the highlighted model here.
	DefaultModel          string
	ContextWindow         int
	ContextWindowOverride int
	DefaultContextWindow  int
	MaxContext            config.MaxContext
	CheckpointReserved    config.IntOrString
	ActiveModelEntry      *config.ModelConfig
	Plan                  config.PlanSettings
	OnModelSwitch         func(*cli.LiveConfig, *provider.CredentialStore)
	// Version is the running build version (main.version), shown in the startup
	// banner. Empty or "dev"/"unknown" renders as-is with no update hint.
	Version string
	// ThinkingLevel is the resolved reasoning-effort level (US-023): it seeds the
	// live run config so every turn requests it, until a control command changes
	// it.
	ThinkingLevel         agentcore.ThinkingLevel
	ThinkingLevelOverride agentcore.ThinkingLevel
	DefaultThinkingLevel  agentcore.ThinkingLevel
	Tools                 []agentcore.AgentTool
	SysPrompt             string

	// ResumeID, when non-empty, resumes an existing session: its messages seed
	// the context and replayed transcript. Otherwise a fresh session is created.
	ResumeID string
	Start    cli.SessionStartOptions

	// Approve, when true, grants the launch directory session trust before the
	// run so the first-launch trust prompt is skipped and side-effect tools run
	// without per-call confirmation (mirrors pi's --approve/-a).
	Approve bool
	// Skills is the pre-loaded skill set (loaded once by run.SetupEnv, shared with
	// prompt injection). Each is registered as a /skill-name command. Empty under
	// --no-skills, so nothing is registered.
	Skills []*runtime.Skill

	// SkillWarnings carries non-fatal skill load diagnostics from run.SetupEnv.
	// They are rendered as a [Skill warnings] block right after the banner at
	// startup so they stay visible in the transcript instead of leaking to
	// stderr before the alt-screen (where they would only appear on exit).
	SkillWarnings []runtime.SkillWarning

	// StartupWarnings carries non-fatal config/startup diagnostics (e.g. invalid
	// context_window or compaction.max_context) so the TUI renders them at the
	// top of the transcript instead of printing to stderr behind the alt-screen.
	StartupWarnings []string

	// Plugins holds the loaded plugin manager so the TUI can deliver lifecycle
	// events to subscribed plugins (US-017, #133). It may be nil (no plugins).
	Plugins *plugin.Manager

	// Memory is the live persistent-memory store (nil when disabled). Passed
	// directly so auto-recall works even when memory_search is hidden by a profile.
	Memory *memory.Store

	// Swarm is the swarm coordinator manager (nil when disabled or denied).
	// Passed directly so /swarm works under tool_profile presets and attaches
	// the swarm tool on demand.
	Swarm *swarm.Manager

	// ToolPolicy records the effective tool boundary so Plan Mode fallback only
	// triggers for tool_profile presets and honors explicit Deny entries.
	ToolPolicy run.ToolPolicy

	// ConfigPrompts holds prompt-template paths from the config.toml `prompts`
	// array (settings tier); each is a file or dir loaded non-recursively.
	ConfigPrompts []string
	// CliPrompts holds --prompt-template paths (CLI tier, repeatable).
	CliPrompts []string
	// NoPromptTemplates disables all prompt-template discovery (global, project,
	// settings, CLI); built-in slash commands are unaffected. Independent of
	// --no-skills.
	NoPromptTemplates bool

	// Theme selects the TUI palette: auto|dark|light|dark-colorblind|
	// light-colorblind|dark-ansi|light-ansi.
	Theme string
	// HideThinking suppresses reasoning blocks in the transcript.
	HideThinking bool
	// HideToolCalls suppresses tool-call cards in the transcript.
	HideToolCalls bool
	// AutoRecap generates an isolated recap after each finished turn sits idle.
	// Manual /recap remains available when this is false.
	AutoRecap bool
	// AutoRecapIdle is how long the model must stay idle after a finished turn
	// before an automatic recap fires. cmd/sparrow sets it from [recap]
	// idle_seconds; zero or negative falls back to
	// config.DefaultRecapIdleSeconds.
	AutoRecapIdle time.Duration
	// Dream is the resolved [dream] configuration for manual /dream, /dream
	// status, startup background consolidation, and the /memory dream section.
	Dream dream.Config
	// PredictPrompt enables next-prompt prefill prediction (default off).
	PredictPrompt bool
	// PredictPromptHistory enables historical tone sampling for prediction.
	PredictPromptHistory bool
	// StatusLineCommand, when non-empty, runs through the shell with a JSON
	// payload and replaces the built-in status bar while succeeding.
	StatusLineCommand          string
	StatusLineRefresh          time.Duration
	StatusLineTimeout          time.Duration
	StatusLineMirrorTranscript bool
	// InlineScroll opts into primary-screen native scrollback rendering.
	// Default false preserves full-screen AltScreen + viewport + mouse selection.
	InlineScroll bool
}

func (o Options) liveConfigParams() cli.LiveConfigParams {
	return cli.LiveConfigParams{
		Model:                 o.Model,
		ProviderName:          o.ProviderName,
		ProviderExplicit:      o.ProviderExplicit,
		Provider:              o.Provider,
		BaseURL:               o.BaseURL,
		Protocol:              o.Protocol,
		DefaultBaseURL:        o.DefaultBaseURL,
		DefaultProtocol:       o.DefaultProtocol,
		Models:                o.Models,
		DefaultModel:          o.DefaultModel,
		ActiveCredential:      o.ActiveCredential,
		EntryScoped:           o.EntryScoped,
		ThinkingLevel:         o.ThinkingLevel,
		ThinkingLevelOverride: o.ThinkingLevelOverride,
		DefaultThinkingLevel:  o.DefaultThinkingLevel,
		ContextWindow:         o.ContextWindow,
		ContextWindowOverride: o.ContextWindowOverride,
		DefaultContextWindow:  o.DefaultContextWindow,
		MaxContext:            o.MaxContext,
		CheckpointReserved:    o.CheckpointReserved,
		ActiveModelEntry:      o.ActiveModelEntry,
		Plan:                  o.Plan,
		OnModelSwitch:         o.OnModelSwitch,
	}
}
