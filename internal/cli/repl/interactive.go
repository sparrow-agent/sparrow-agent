// This file wires the line-based REPL (US-003) and session persistence
// (US-024, #43) into the sparrow command. When invoked without a prompt on a
// terminal, sparrow starts the REPL loop (see repl.go); each run's messages are
// persisted to a local JSONL session so the conversation can be listed, resumed
// and replayed later.
package repl

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/dreamcmd"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/goal"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/headless"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/prompts"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
	"github.com/sparrow-agent/sparrow-agent/internal/memory"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

// sessionStore returns the session store for the interactive REPL. It is a thin
// alias for headless.SessionStore so the REPL and headless runs share one store
// rooted at ~/.sparrow/sessions (or SPARROW_HOME).
func sessionStore() (*session.Store, error) {
	return headless.SessionStore()
}

// Options carries the resolved run configuration plus optional
// resume state into Run.
type Options struct {
	Workspace             *run.WorkspaceSession
	Review                config.ReviewConfig
	SetSubagentHooks      func(agentcore.BeforeToolCallFunc, agentcore.AfterToolCallFunc)
	ResumeConfig          cli.ResumeFunc
	OverridePrompt        bool
	Model                 string
	ProviderName          string
	ProviderExplicit      bool
	Provider              provider.Provider
	BaseURL               string
	APIKey                string
	APIKeySource          string
	ActiveCredential      string
	Protocol              string
	DefaultBaseURL        string
	DefaultProtocol       string
	EntryScoped           bool
	Models                []config.ModelConfig
	DefaultModel          string
	ContextWindow         int
	ContextWindowOverride int
	DefaultContextWindow  int
	MaxContext            config.MaxContext
	CheckpointReserved    config.IntOrString
	ActiveModelEntry      *config.ModelConfig
	Plan                  config.PlanSettings
	OnModelSwitch         func(*cli.LiveConfig, *provider.CredentialStore)
	// ThinkingLevel is the resolved reasoning-effort level (US-023): it seeds the
	// live run config so every REPL turn requests it, until a control command
	// changes it.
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
	// Skills is the pre-loaded skill set (loaded once by setupAgentEnv, shared
	// with prompt injection). Each is registered as a /skill-name command. Empty
	// under --no-skills, so nothing is registered.
	Skills []*runtime.Skill

	// Plugins holds the loaded plugin manager so the REPL can deliver lifecycle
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

	// Dream is the resolved [dream] configuration (US-008). Run uses it to decide
	// whether to launch the startup background consolidation; a zero value
	// (Enabled false) disables the auto-trigger entirely.
	Dream dream.Config
}

// Run starts the line-based REPL over a persisted session. It keeps
// a single growing AgentContext across prompts (so turns share history) and
// saves the session's messages after each run completes (see runREPL/streamRun
// in repl.go).
func Run(opts Options) error {
	creds := cli.NewCredentialStore(opts.ProviderName, opts.APIKey, opts.APIKeySource, opts.ActiveCredential)
	reg := run.ToolRegistry(opts.Tools)

	store, err := sessionStore()
	if err != nil {
		return err
	}

	// Resolve the launch directory once (sparrow does not cd during a session). It is
	// the trust key, the directory side-effect tools are gated against, and — new
	// for #526 — the value stamped onto a fresh SessionHeader.Cwd so the session is
	// attributed to a project and a later /dream pass can distill it under the
	// right scope (mirrors headless.headlessCwd). An unresolvable cwd yields ""
	// (the session stays unattributed) rather than aborting the session.
	cwd, cwdErr := os.Getwd()

	// Establish the session: resume an existing one or create a fresh header.
	now := time.Now().UTC()
	var (
		agentCtx    *agentcore.AgentContext
		header      session.SessionHeader
		history     []agentcore.AgentMessage
		curLeaf     string // active leaf id on resume; "" for a fresh session
		msgEntryIDs []string
	)
	if opts.ResumeID != "" {
		// Interactive resume loads the active branch ending at the latest leaf,
		// so branched or compacted sessions do not mix abandoned branches.
		h, msgs, ids, leaf, err := store.LoadActiveBranchWithIDs(opts.ResumeID, "")
		if err != nil {
			return err
		}
		curLeaf = leaf
		msgEntryIDs = ids
		header = h
		agentCtx = &agentcore.AgentContext{SystemPrompt: h.SystemPrompt, Messages: msgs, Tools: opts.Tools}
		history = msgs
		if opts.OverridePrompt || agentCtx.SystemPrompt == "" {
			agentCtx.SystemPrompt = opts.SysPrompt
		}
	} else {
		agentCtx = &agentcore.AgentContext{SystemPrompt: opts.SysPrompt, Tools: opts.Tools}
		header = session.SessionHeader{
			ID:           session.NewID(now),
			CreatedAt:    now,
			UpdatedAt:    now,
			Model:        opts.Model,
			Provider:     opts.ProviderName,
			SystemPrompt: opts.SysPrompt,
			Cwd:          cwd,
		}
		if err := opts.Start.Apply(store, &header); err != nil {
			return err
		}
	}

	// live holds the run configuration that a control command (e.g. /model) may
	// mutate mid-session. streamRun reads it on each prompt so a model switch
	// takes effect on the next turn; header is updated so the switch is persisted
	// with the session.
	live := cli.NewLiveConfig(cli.LiveConfigParams{
		Model:                 opts.Model,
		ProviderName:          opts.ProviderName,
		ProviderExplicit:      opts.ProviderExplicit,
		Provider:              opts.Provider,
		BaseURL:               opts.BaseURL,
		Protocol:              opts.Protocol,
		DefaultBaseURL:        opts.DefaultBaseURL,
		DefaultProtocol:       opts.DefaultProtocol,
		Models:                opts.Models,
		DefaultModel:          opts.DefaultModel,
		ActiveCredential:      opts.ActiveCredential,
		EntryScoped:           opts.EntryScoped,
		ThinkingLevel:         opts.ThinkingLevel,
		ThinkingLevelOverride: opts.ThinkingLevelOverride,
		DefaultThinkingLevel:  opts.DefaultThinkingLevel,
		ContextWindow:         opts.ContextWindow,
		ContextWindowOverride: opts.ContextWindowOverride,
		DefaultContextWindow:  opts.DefaultContextWindow,
		MaxContext:            opts.MaxContext,
		CheckpointReserved:    opts.CheckpointReserved,
		ActiveModelEntry:      opts.ActiveModelEntry,
		Plan:                  opts.Plan,
		OnModelSwitch:         opts.OnModelSwitch,
	})
	live.ConfigPath = config.FileConfigPath()
	if live.OnModelSwitch != nil {
		live.OnModelSwitch(live, creds)
	}

	// Project trust (US-018, #134): load the persisted trust store for the
	// launch directory. A load failure (e.g. a corrupted trust.json) is
	// non-fatal: trust is disabled (mgr stays nil) and the REPL still runs -
	// the store is surfaced rather than silently overwritten. cwd is captured
	// once above since sparrow does not cd during a session; if it cannot be resolved
	// trust is disabled too, since an empty cwd would silently never match.
	mgr, mgrErr := trust.NewManager(trust.DefaultPath())
	if mgrErr != nil {
		fmt.Fprintf(os.Stderr, "sparrow: trust store unavailable, trust disabled: %v\n", mgrErr)
		mgr = nil
	}
	if cwdErr != nil && mgr != nil {
		fmt.Fprintf(os.Stderr, "sparrow: cannot resolve working directory, trust disabled: %v\n", cwdErr)
		mgr = nil
	}
	// in is the shared input reader for the main loop and the tool-call
	// confirmation prompt (see repl.go). Wrapping os.Stdin once here means both
	// read from the same buffer.
	source := &promptSource{Reader: os.Stdin}
	reader := bufio.NewReaderSize(source, replScanBufInit)

	slash, err := startupRegistry(os.Stdout, reader, mgr, cwd, opts, live, creds)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sparrow: slash-commands: %v\n", err)
	}
	trust.RegisterCommand(slash, mgr, cwd)
	run.RegisterHooksCommand(slash, cwd, func() bool { return mgr != nil && mgr.IsTrusted(cwd) })
	run.RegisterWorkspaceCommand(slash, opts.Workspace)
	swarmMgr := run.SwarmFromTools(opts.Tools)
	if swarmMgr == nil {
		swarmMgr = opts.Swarm
	}
	swarm.RegisterCommand(slash, swarmMgr)

	// Replay the resumed conversation so the user sees history before re-prompting.
	if len(history) > 0 {
		replayTranscript(os.Stdout, history)
	}

	// Startup background consolidation (US-008, FR-4/FR-17): if dream is enabled
	// and due, spawn `sparrow --dream` in a goroutine now so it runs while the user
	// works — it never blocks the first prompt, and prints a one-line notice on
	// completion. The dream state/lock live under dream.ResolveMemoryRoot (the
	// same root the subprocess consolidates), independent of whether the memory
	// tool is wired into this session. Not-due / disabled is a cheap no-op.
	maybeStartBackgroundDream(os.Stdout, dream.ResolveMemoryRoot(), cwd, opts.Dream, dreamcmd.NewParentModel(context.Background(), live, creds))

	memstore := opts.Memory
	if memstore == nil {
		memstore = run.MemoryStoreFromTools(opts.Tools)
	}
	sched := agenttool.ScheduleFromTools(opts.Tools)
	sched.SetIdleWakeup(true)
	goalState := agenttool.NewGoalState()
	initialWork := goal.Mode{State: goalState}
	var initialPlanProfile prompts.PlanProfileSwitcher
	if opts.ResumeID != "" {
		if st, found := cli.LoadPlanState(store, header.ID, curLeaf); found {
			initialWork.RestorePersistedState(st)
			if initialWork.Plan {
				if _, pErr := initialPlanProfile.ApplyPlanEnter(live, creds, initialWork.UserOverrodeModel(), initialWork.UserOverrodeThinking()); pErr != nil {
					initialWork.Plan = false
				}
			}
		}
	}
	return runREPL(os.Stdin, os.Stdout, replDeps{
		store:            store,
		header:           header,
		agentCtx:         agentCtx,
		baseSysPrompt:    opts.SysPrompt,
		resumeConfig:     opts.ResumeConfig,
		overridePrompt:   opts.OverridePrompt,
		live:             live,
		reg:              reg,
		reminders:        run.RemindersForEnv(opts.Tools, opts.Memory),
		schedule:         sched,
		slash:            slash,
		creds:            creds,
		trust:            mgr,
		cwd:              cwd,
		in:               reader,
		source:           source,
		confirmMu:        &sync.Mutex{},
		persistMu:        &sync.Mutex{},
		curLeaf:          curLeaf,
		persisted:        len(history),
		msgEntryIDs:      msgEntryIDs,
		memoryRoot:       run.MemoryRoot(opts.Tools, opts.Memory),
		memstore:         memstore,
		dreamCfg:         opts.Dream,
		workspace:        opts.Workspace,
		setSubagentHooks: opts.SetSubagentHooks,
		swarmMgr:         swarmMgr,
		toolPolicy:       opts.ToolPolicy,
		reviewCfg:        opts.Review,
		reviewGate:       newREPLReviewGate(opts.Review, mgr, cwd, opts.Workspace, run.ToolRegistry(opts.Tools)),
		snap:             run.SnapshotRecorderFromTools(opts.Tools),
		jobs:             run.BashJobStoreFromTools(opts.Tools),
		notifier:         plugin.NewEventNotifier(opts.Plugins, os.Stderr),
		plugins:          opts.Plugins,
		goal:             goalState,
		work:             initialWork,
		planProfile:      initialPlanProfile,
		telemetry:        cli.NewTelemetryHolder(),
	})
}

// formatHelpLine renders one slash-command line for /help as
// "/name <argument-hint> - description (source: <tier>)", omitting the hint
// segment when absent. It is the plain, testable form of the /help line; the
// /help Action applies color on top of the same structure.
func formatHelpLine(c runtime.SlashCommand) string {
	s := "/" + c.Name
	if c.ArgumentHint != "" {
		s += " " + c.ArgumentHint
	}
	if c.Description != "" {
		s += " - " + c.Description
	}
	s += " (source: " + c.Tier.String() + ")"
	return s
}

// Resolve the first-run choice before discovering project-local templates.
func startupRegistry(out io.Writer, reader *bufio.Reader, mgr *trust.Manager, cwd string, opts Options, live *cli.LiveConfig, creds *provider.CredentialStore) (*runtime.SlashRegistry, error) {
	trust.EstablishTrust(out, reader, mgr, cwd, opts.Approve)
	return prompts.BuildSlashRegistry(live, creds, opts.Skills, opts.Plugins, prompts.PromptTemplateSources{
		Settings:       opts.ConfigPrompts,
		CLI:            opts.CliPrompts,
		Disable:        opts.NoPromptTemplates,
		ProjectDir:     filepath.Join(cwd, ".sparrow", "prompts"),
		ProjectTrusted: mgr != nil && mgr.IsTrusted(cwd),
	})
}
