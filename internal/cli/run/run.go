// Package run holds the run-assembly layer (US-005, #362): the shared setup that
// both the interactive REPL and the headless driver need — resolving the
// provider, building the tool set rooted at the working directory, discovering
// skills and plugins, and constructing the loop RunConfig. Pulling it out of
// cmd/sparrow lets the subpackages assemble a run through one exported API instead
// of duplicating the wiring.
package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/builtinskills"
	cliConfig "github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/memory"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/semantic"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
	"github.com/sparrow-agent/sparrow-agent/internal/workspace"
)

type subagentRuntimeConfig struct {
	mu              sync.RWMutex
	workingDir      string
	thinkingLevel   agentcore.ThinkingLevel
	onUsage         func(ctx context.Context, toolCallID, description string, usage runtime.SubAgentUsage, runErr error)
	model           string
	providerName    string
	provExplicit    bool
	maxWorkers      int
	baseURL         string
	protocol        string
	provider        provider.Provider
	creds           *provider.CredentialStore
	contextWindow   int
	compaction      compaction.CompactionSettings
	temperature     *float64
	topP            *float64
	wrapStream      func(provider.StreamFn) provider.StreamFn
	beforeToolCall  agentcore.BeforeToolCallFunc
	afterToolCall   agentcore.AfterToolCallFunc
	overrideTools   []agentcore.AgentTool
	hasToolOverride bool
	parentTools     []agentcore.AgentTool
}

func (c *subagentRuntimeConfig) getWorkingDir() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.workingDir
}

func (c *subagentRuntimeConfig) reportUsage(ctx context.Context, toolCallID, description string, usage runtime.SubAgentUsage, runErr error) {
	c.mu.RLock()
	fn := c.onUsage
	c.mu.RUnlock()
	if fn != nil {
		fn(ctx, toolCallID, description, usage, runErr)
	}
}

func (c *subagentRuntimeConfig) buildRunConfig(fallbackCwd string, policy ToolPolicy) runtime.RunConfig {
	c.mu.RLock()
	wd := c.workingDir
	tl := c.thinkingLevel
	m := c.model
	pn := c.providerName
	p := c.provider
	creds := c.creds
	cw := c.contextWindow
	cs := c.compaction
	temp := cloneFloatPtrRun(c.temperature)
	topP := cloneFloatPtrRun(c.topP)
	wrapStream := c.wrapStream
	before := c.beforeToolCall
	after := c.afterToolCall
	hasOverride := c.hasToolOverride
	overrideTools := append([]agentcore.AgentTool(nil), c.overrideTools...)
	parentTools := append([]agentcore.AgentTool(nil), c.parentTools...)
	c.mu.RUnlock()

	effectiveCwd := wd
	if effectiveCwd == "" {
		effectiveCwd = fallbackCwd
	}

	var childTools []agentcore.AgentTool
	var cleanup func()
	if hasOverride {
		childTools = make([]agentcore.AgentTool, 0, len(overrideTools))
		for _, t := range overrideTools {
			if n := normalizeToolName(t.Name()); n == "task" || n == "swarm" || n == "swarm_board" || n == "ask_user" {
				continue
			}
			childTools = append(childTools, t)
		}
		childTools = SyncBashBackgroundMode(childTools)
	} else {
		childTools = ChildToolSet(effectiveCwd, policy)
		if snap := SnapshotRecorderFromTools(parentTools); snap != nil {
			for _, tool := range childTools {
				switch t := tool.(type) {
				case *agenttool.ReadTool:
					t.Snap = snap
				case *agenttool.WriteTool:
					t.Snap = snap
				case *agenttool.EditTool:
					t.Snap = snap
				case *agenttool.BashTool:
					t.Snap = snap
				}
			}
		}
		if inherited := agenttool.CollectAllowedReadRoots(parentTools); len(inherited) > 0 {
			agenttool.AllowReadRoots(childTools, inherited...)
		}
		if childJobs := BashJobStoreFromTools(childTools); childJobs != nil {
			cleanup = childJobs.KillAll
		}
	}
	var streamFn provider.StreamFn
	if p != nil {
		streamFn = provider.StreamFnFromProvider(p)
		if wrapStream != nil {
			streamFn = wrapStream(streamFn)
		}
	}
	var getAPIKey func(context.Context, string) string
	if creds != nil {
		getAPIKey = creds.GetAPIKey
	}
	return runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         m,
			Provider:      pn,
			ThinkingLevel: tl,
			Temperature:   temp,
			TopP:          topP,
			Stream:        streamFn,
			GetAPIKey:     getAPIKey,
			ContextWindow: cw,
			Compaction:    cs,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{
				Registry:       ToolRegistry(childTools),
				BeforeToolCall: before,
				AfterToolCall:  after,
			},
		},
		Cleanup: cleanup,
	}
}

// Env is the environment every run shares: the working directory, the tool set
// rooted at it, the resolved provider, and the system prompt. It is assembled
// once (SetupEnv) and consumed by whichever driver runs.
type Env struct {
	Cwd   string
	Tools []agentcore.AgentTool
	// Tools and AllTools share the assembled pool; Policy records the effective
	// ToolPolicy so front-ends (such as Plan Mode fallback) distinguish
	// tool_profile presets from explicit --allowed-tools/--disallowed-tools.
	Policy ToolPolicy
	// AllTools holds the complete pre-policy tool pool assembled by SetupEnv so
	// callers (such as agent.Session.SetTools) can dynamically enable/disable
	// tools via *, +name, -name rules at runtime.
	AllTools     []agentcore.AgentTool
	Provider     provider.Provider
	ProviderName string
	SysPrompt    string

	// Skills is the discovered skill set (loaded once here, empty under
	// --no-skills). It is threaded into the REPL so each skill is registered as a
	// /skill-name command, and the model-invocable subset is already injected into
	// SysPrompt.
	Skills []*runtime.Skill

	// SkillWarnings holds non-fatal skill load diagnostics (spec violations,
	// skipped malformed files). SetupEnv no longer writes them to stderr because
	// the TUI would hide that output behind its alt-screen and surface it on
	// exit; each driver decides where to show them (the TUI renders a startup
	// block, while REPL/headless/SDK print them to stderr).
	SkillWarnings []runtime.SkillWarning

	// Plugins holds any loaded external plugins so the caller can Close them when
	// the run ends. It is nil when no plugins were discovered.
	Plugins *plugin.Manager

	// Memory is the persistent memory store opened once for the run (issue #481),
	// or nil when persistent memory is disabled (memory.enabled=false), tools are
	// disabled (--no-tools), or the store could not be opened (a non-fatal
	// failure). When non-nil the caller MUST Close it when the run ends. The store
	// is also handed to the memory_search tool (in Tools) and, through it, the
	// per-turn memory reminder provider, so this field exists mainly so the owner
	// can close the DB — downstream wiring reaches the store via the tool.
	Memory *memory.Store

	// Schedule is the session-local reminder scheduler (issue #565), or nil when
	// tools are disabled. Its schedule_* tools are already in Tools; the store is
	// surfaced so run assembly can wire due-reminder delivery into the loop's
	// GetFollowUpMessages seam (see NewConfig) and front-ends can reach it via
	// agenttool.ScheduleFromTools.
	Schedule *agenttool.Schedule

	// BashJobs is the shared background bash job store created before tool
	// policy filtering so callers can KillAll on shutdown even if bash is later
	// hidden via SetTools or filtered out.
	BashJobs *agenttool.BashJobStore

	subagentCtx *subagentRuntimeConfig

	// Resolver resolves optional per-task/swarm LLM overrides. Non-nil whenever
	// tools are enabled. Swarm is the session's swarm orchestration manager (nil
	// under --no-tools). Close it via CloseSwarm on teardown.
	Resolver *swarm.LLMResolver
	Swarm    *swarm.Manager

	// Workspace is non-nil only when [workspace].mode = "worktree" isolation is
	// active; WorkspaceDir is always the effective tool/Bash working root
	// (candidate directory in worktree mode, Cwd in direct mode).
	Workspace    *WorkspaceSession
	WorkspaceDir string
	// Semantic is non-nil when [semantic].enabled = true and built-in tools
	// are enabled. Call CloseSemantic on shutdown to stop lazy gopls.
	Semantic *semantic.Manager
}

// CloseSemantic releases the optional semantic LSP client if any.
func (e *Env) CloseSemantic() {
	if e != nil && e.Semantic != nil {
		_ = e.Semantic.Close()
	}
}

// EffectiveToolRoot returns the directory file/shell tools operate in.
func (e Env) EffectiveToolRoot() string {
	if e.WorkspaceDir != "" {
		return e.WorkspaceDir
	}
	return e.Cwd
}

// CloseWorkspace cleans up an isolated candidate (saving unapplied bundles or
// auto-applying when requested). A no-op in direct mode.
func (e *Env) CloseWorkspace(ctx context.Context, autoApply bool) (string, error) {
	if e == nil || e.Workspace == nil {
		return "", nil
	}
	return e.Workspace.Close(ctx, autoApply)
}

// SetSubagentRouting updates the parent's current gateway routing used when a
// sub-agent override resolves onto the same provider.
func (e *Env) SetSubagentRouting(baseURL, protocol string, provExplicit bool) {
	if e == nil || e.subagentCtx == nil {
		return
	}
	e.subagentCtx.mu.Lock()
	e.subagentCtx.baseURL = baseURL
	e.subagentCtx.protocol = protocol
	e.subagentCtx.provExplicit = provExplicit
	e.subagentCtx.mu.Unlock()
}

// SetSubagentContext updates the ContextWindow and Compaction settings used by
// child sub-agents spawned via the `task` tool. Safe for concurrent reads.
func (e *Env) SetSubagentContext(contextWindow int, settings compaction.CompactionSettings) {
	if e == nil || e.subagentCtx == nil {
		return
	}
	e.subagentCtx.mu.Lock()
	e.subagentCtx.contextWindow = contextWindow
	e.subagentCtx.compaction = settings
	e.subagentCtx.mu.Unlock()
}

// SetSubagentToolHooks sets the BeforeToolCall and AfterToolCall hooks
// inherited by child sub-agents spawned via the `task` tool so approval gates
// and OnToolCall/OnToolResult hooks cannot be bypassed via sub-agents.
func (e *Env) SetSubagentToolHooks(before agentcore.BeforeToolCallFunc, after agentcore.AfterToolCallFunc) {
	if e == nil || e.subagentCtx == nil {
		return
	}
	e.subagentCtx.mu.Lock()
	e.subagentCtx.beforeToolCall = before
	e.subagentCtx.afterToolCall = after
	e.subagentCtx.mu.Unlock()
}

// SetSubagentTools updates the tool set inherited by child sub-agents (with
// "task" excluded automatically to preserve the nesting guard).
func (e *Env) SetSubagentTools(tools []agentcore.AgentTool) {
	if e == nil || e.subagentCtx == nil {
		return
	}
	e.subagentCtx.mu.Lock()
	e.subagentCtx.overrideTools = append([]agentcore.AgentTool(nil), tools...)
	e.subagentCtx.hasToolOverride = true
	e.subagentCtx.mu.Unlock()
}

// SetSubagentWorkingDir updates the working directory anchored into child
// sub-agents' Environment block, AGENTS.md discovery, and default tool root.
// Safe for concurrent use.
func (e *Env) SetSubagentWorkingDir(dir string) {
	if e == nil || e.subagentCtx == nil {
		return
	}
	if e.Workspace != nil && dir != "" {
		dir = e.Workspace.mapToolDir(dir)
	}
	e.subagentCtx.mu.Lock()
	e.subagentCtx.workingDir = dir
	e.subagentCtx.mu.Unlock()
}

// SetSubagentThinkingLevel updates the reasoning-effort level forwarded to
// child sub-agents spawned via the `task` tool. Safe for concurrent use.
func (e *Env) SetSubagentThinkingLevel(level agentcore.ThinkingLevel) {
	if e == nil || e.subagentCtx == nil {
		return
	}
	e.subagentCtx.mu.Lock()
	e.subagentCtx.thinkingLevel = level
	e.subagentCtx.mu.Unlock()
}

// SetSubagentModelParams updates sampling overrides and an optional outbound
// stream wrapper (e.g. image-limit scaling) forwarded to child sub-agents.
// Safe for concurrent use.
func (e *Env) SetSubagentModelParams(temp, topP *float64, wrapStream func(provider.StreamFn) provider.StreamFn) {
	if e == nil || e.subagentCtx == nil {
		return
	}
	e.subagentCtx.mu.Lock()
	e.subagentCtx.temperature = cloneFloatPtrRun(temp)
	e.subagentCtx.topP = cloneFloatPtrRun(topP)
	e.subagentCtx.wrapStream = wrapStream
	e.subagentCtx.mu.Unlock()
}

func cloneFloatPtrRun(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// SetSubagentUsageHook registers the callback invoked once when a child
// sub-agent spawned via the `task` tool settles. Safe for concurrent use.
func (e *Env) SetSubagentUsageHook(fn func(ctx context.Context, toolCallID, description string, usage runtime.SubAgentUsage, runErr error)) {
	if e == nil || e.subagentCtx == nil {
		return
	}
	e.subagentCtx.mu.Lock()
	e.subagentCtx.onUsage = fn
	e.subagentCtx.mu.Unlock()
}

// SubagentRoute is updated together with credentials when switching models.
type SubagentRoute struct {
	BaseURL, Protocol string
	ProviderExplicit  bool
}

// SetSubagentRuntime updates the model, provider, credentials, ContextWindow,
// and Compaction settings used by child sub-agents spawned via the `task` tool.
// Empty model/providerName or nil prov/creds leave the existing values intact.
func (e *Env) SetSubagentRuntime(model, providerName string, prov provider.Provider, creds *provider.CredentialStore, contextWindow int, settings compaction.CompactionSettings, route SubagentRoute) {
	if e == nil || e.subagentCtx == nil {
		return
	}
	e.subagentCtx.mu.Lock()
	e.subagentCtx.baseURL, e.subagentCtx.protocol, e.subagentCtx.provExplicit = route.BaseURL, route.Protocol, route.ProviderExplicit
	if model != "" {
		e.subagentCtx.model = model
	}
	if providerName != "" {
		e.subagentCtx.providerName = providerName
	}
	if prov != nil {
		e.subagentCtx.provider = prov
	}
	if creds != nil {
		e.subagentCtx.creds = creds
	}
	e.subagentCtx.contextWindow = contextWindow
	e.subagentCtx.compaction = settings
	e.subagentCtx.mu.Unlock()
}

// SetupEnv resolves the provider for model/baseURL, builds the tool set rooted
// at the working directory, and constructs the system prompt — the setup the
// REPL and headless drivers both need. systemPrompt, when non-empty, replaces
// the default base instruction (mirrors pi's --system-prompt); appendSystemPrompt
// entries are each resolved (a path to an existing file is read, otherwise the
// value is literal text) and layered onto the end of the prompt (mirrors pi's
// --append-system-prompt). apiKey is the resolved credential (CLI --api-key or
// config.toml) used as the override for sub-agent credential resolution so
// dispatched task children authenticate the same way the parent does. policy is
// the --allowed-tools/--disallowed-tools boundary; it is validated against the
// fully assembled tool set and then applied, so an unknown tool name is a usage
// error rather than a silently ineffective boundary. It returns an error rather
// than exiting so the caller owns exit-code mapping. workingDir, when non-empty,
// overrides the process working directory as the root of the tool set and the
// anchor of the system prompt (the SDK's per-session working directory); an
// empty value keeps the process working directory.
func SetupEnv(model, baseURL, protocol, providerName, apiKey string, noTools, noSkills bool, systemPrompt string, appendSystemPrompt []string, memEnabled bool, policy ToolPolicy, workingDir string) (Env, error) {
	return SetupEnvWithDisabledPlugins(model, baseURL, protocol, providerName, apiKey, noTools, noSkills, systemPrompt, appendSystemPrompt, memEnabled, policy, workingDir, nil)
}

// SetupEnvWithDisabledPlugins is like SetupEnv but skips any plugin whose
// filename or full path appears in disabledPlugins.
func SetupEnvWithDisabledPlugins(model, baseURL, protocol, providerName, apiKey string, noTools, noSkills bool, systemPrompt string, appendSystemPrompt []string, memEnabled bool, policy ToolPolicy, workingDir string, disabledPlugins []string) (Env, error) {
	return SetupEnvWithDisabledPluginsAndConfig(model, baseURL, protocol, providerName, apiKey, noTools, noSkills, systemPrompt, appendSystemPrompt, memEnabled, policy, workingDir, disabledPlugins, nil)
}

// SetupEnvWithDisabledPluginsAndConfig is SetupEnvWithDisabledPlugins with an
// explicit config.toml snapshot for sub-agent model/max_workers settings. A nil
// fileCfgOverride loads the user's on-disk config (CLI behavior); SDK callers
// pass a non-nil config (possibly zero) so host config.toml is never consulted.
func SetupEnvWithDisabledPluginsAndConfig(model, baseURL, protocol, providerName, apiKey string, noTools, noSkills bool, systemPrompt string, appendSystemPrompt []string, memEnabled bool, policy ToolPolicy, workingDir string, disabledPlugins []string, fileCfgOverride *cliConfig.FileConfig) (Env, error) {
	cwd := workingDir
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	prov, resolvedName, err := provider.ResolveProvider(model, baseURL, protocol, providerName, os.Getenv)
	if err != nil {
		return Env{}, err
	}
	model = provider.ResolvedModelID(prov, resolvedName, model)
	appends, err := resolveAppendInstructions(appendSystemPrompt)
	if err != nil {
		return Env{}, err
	}
	var fileCfg cliConfig.FileConfig
	if fileCfgOverride != nil {
		fileCfg = *fileCfgOverride
	} else {
		fileCfg, _ = cliConfig.LoadFileConfig(cliConfig.FileConfigPath())
	}
	wsMode := strings.ToLower(strings.TrimSpace(fileCfg.Workspace.Mode))
	if wsMode == "" {
		wsMode = "direct"
	}
	if wsMode != "direct" && wsMode != "worktree" {
		return Env{}, fmt.Errorf("invalid workspace.mode %q (want direct|worktree)", fileCfg.Workspace.Mode)
	}
	if wsMode == "worktree" && noTools {
		return Env{}, errors.New("workspace=worktree requires built-in tools and cannot be combined with --no-tools")
	}
	toolCwd := cwd
	var wsSession *WorkspaceSession
	if !noTools && wsMode == "worktree" {
		baseline, berr := workspace.CaptureBaseline(context.Background(), cwd, workspace.BaselineOptions{})
		if berr != nil {
			return Env{}, fmt.Errorf("workspace=worktree requires a git repository with at least one commit: %w", berr)
		}
		mgr := workspace.NewManager(baseline, "")
		cand, cerr := mgr.CreateCandidate(context.Background(), "session")
		if cerr != nil {
			return Env{}, cerr
		}
		// Anchor OrigRoot at the git repository toplevel (Baseline.RepoRoot) so
		// candidate worktree paths and patch paths align even when --cwd is a subdir.
		wsSession = newWorkspaceSession(baseline.RepoRoot, mgr, baseline, cand)
		toolCwd = cand.Dir
	}
	tools := BuiltinTools(toolCwd, noTools)
	var semMgr *semantic.Manager
	if wsSession != nil {
		wsSession.snap = SnapshotRecorderFromTools(tools)
		candJobs := wsSession.Candidate.Jobs
		for _, t := range tools {
			switch ft := t.(type) {
			case *agenttool.WriteTool:
				ft.ExtraRoots = nil
			case *agenttool.EditTool:
				ft.ExtraRoots = nil
			case *agenttool.BashTool:
				ft.Jobs = candJobs
			case *agenttool.BashOutputTool:
				ft.Jobs = candJobs
			case *agenttool.BashKillTool:
				ft.Jobs = candJobs
			}
		}
	}
	if !noTools && fileCfg.Semantic.IsEnabled() {
		semMgr = semantic.NewManager(toolCwd, SnapshotRecorderFromTools(tools))
		tools = append(tools, semMgr.Tools()...)
	}
	// Open the persistent memory store once (issue #481) and expose it as the
	// memory_search tool so the agent can recall earlier context. Memory is a
	// tool, so it is skipped under --no-tools; memory.enabled=false disables it
	// too. Opening is non-fatal: a failure logs and leaves memory off, matching
	// the "fall back to file-based auto-memory" contract.
	var memStore *memory.Store
	if !noTools {
		if store, err := OpenMemoryStore(memEnabled); err != nil {
			fmt.Fprintf(os.Stderr, "sparrow: memory disabled: %v\n", err)
		} else if store != nil {
			memStore = store
			tools = append(tools, &agenttool.MemorySearchTool{Store: store})
		}
	}
	// Wire the generic task tool (US-002, #454) unless tools are disabled. It
	// dispatches general-purpose sub-agents that reuse the resolved provider
	// stream/model. Each spawn gets a fresh child RunConfig whose registry is the
	// builtins with "task" removed (the nesting guard, so a child cannot fan out
	// again), and all task calls in a run share one semaphore capping concurrency.
	initWindow := provider.LookupPresetContextWindow(resolvedName, model)
	if initWindow <= 0 {
		initWindow = 128000
	}
	// The child resolves credentials the same way the parent does: env/OAuth via
	// a fresh store, plus the CLI/config api key as an override. Without the
	// override a child would get an empty key whenever auth comes from config.toml
	// or --api-key (not an env var), leaving every sub-agent unauthenticated.
	childCreds := provider.NewCredentialStore(nil)
	childCreds.SetOverride(resolvedName, apiKey)
	subCtx := &subagentRuntimeConfig{
		workingDir:    toolCwd,
		model:         model,
		providerName:  resolvedName,
		provExplicit:  strings.TrimSpace(providerName) != "",
		baseURL:       baseURL,
		protocol:      protocol,
		provider:      prov,
		creds:         childCreds,
		contextWindow: initWindow,
		compaction:    compaction.DefaultCompactionSettings,
		parentTools:   append([]agentcore.AgentTool(nil), tools...),
	}
	var llmResolver *swarm.LLMResolver
	var swarmMgr *swarm.Manager
	if !noTools {
		maxWorkers := resolveMaxWorkers(os.Getenv, fileCfg.Swarm.MaxWorkers)
		subCtx.maxWorkers = maxWorkers
		sem := make(chan struct{}, maxWorkers)
		llmResolver = swarm.NewLLMResolver(func() swarm.ParentLLM {
			subCtx.mu.RLock()
			m, pn, p, bURL, proto, tl, cw, creds := subCtx.model, subCtx.providerName, subCtx.provider, subCtx.baseURL, subCtx.protocol, subCtx.thinkingLevel, subCtx.contextWindow, subCtx.creds
			explicit := subCtx.provExplicit
			wrap := subCtx.wrapStream
			subCtx.mu.RUnlock()
			var stream provider.StreamFn
			if p != nil {
				stream = provider.StreamFnFromProvider(p)
				if wrap != nil {
					stream = wrap(stream)
				}
			}
			var getKey func(context.Context, string) string
			if creds != nil {
				getKey = creds.GetAPIKey
			}
			return swarm.ParentLLM{
				Model: m, ProviderName: pn, ProviderExplicit: explicit, Provider: p, BaseURL: bURL, Protocol: proto,
				ThinkingLevel: tl, ContextWindow: cw, Stream: stream, GetAPIKey: getKey,
			}
		}, fileCfg, os.Getenv)
		factory := func() runtime.RunConfig {
			return subCtx.buildRunConfig(toolCwd, policy)
		}
		tools = append(tools, runtime.NewTaskToolWithOptions(factory, sem, runtime.TaskToolOptions{
			WorkingDirFunc: subCtx.getWorkingDir,
			OnUsage:        subCtx.reportUsage,
			ResolveRunConfig: func(req runtime.SubAgentModelRequest) (runtime.RunConfig, error) {
				return subCtx.buildTaskRunConfig(toolCwd, policy, req, llmResolver)
			},
		}))
		// Multi-agent swarm orchestration. `swarm` and coordinator `swarm_board`
		// are registered before ValidateToolPolicy/ApplyToolPolicy so --allowed-tools
		// and --disallowed-tools govern them structurally. Workers share the
		// max_workers semaphore and inherit subCtx's approval/hook seams.
		parentBaseTools := append([]agentcore.AgentTool(nil), tools...)
		swarmMgr = swarm.NewManager(swarm.ManagerConfig{
			RepoRoot:   cwd,
			InheritDir: toolCwd,
			Resolver:   llmResolver,
			ChildTools: func(workDir string) []agentcore.AgentTool { return ChildToolSet(workDir, policy) },
			ToolFilter: func(ts []agentcore.AgentTool) []agentcore.AgentTool {
				return swarmWorkerAllowedTools(subCtx, ts, policy)
			},
			BuildRunConfig: func(workDir string, llm swarm.ResolvedLLM, workerTools []agentcore.AgentTool) runtime.RunConfig {
				return buildSwarmWorkerRunConfig(subCtx, workDir, llm, workerTools, policy, parentBaseTools)
			},
			Sem:          sem,
			DefaultModel: fileCfg.Swarm.DefaultModel,
			MaxTokens:    fileCfg.Swarm.MaxTokens,
			MaxCostUSD:   fileCfg.Swarm.MaxCostUSD,
			OnUsage:      subCtx.reportUsage,
		})
		tools = append(tools, swarmMgr.Tool(), swarmMgr.CoordinatorBoardTool())
	}
	// Wire the session-local reminder scheduler (issue #565) unless tools are
	// disabled: three schedule_* tools over one in-memory store, whose due
	// reminders are delivered as follow-up user turns through the loop's
	// GetFollowUpMessages seam. The store is surfaced on Env so run assembly
	// (NewConfig) and front-ends (ScheduleFromTools) can wire delivery.
	var sched *agenttool.Schedule
	if !noTools {
		sched = agenttool.NewSchedule()
		tools = append(tools, agenttool.ScheduleTools(sched)...)
	}
	// Discover external plugins (US-016) and append their tools. Plugin loading
	// is fault-tolerant: a plugin that fails to start is logged and skipped, and
	// disabling tools (--no-tools) skips plugin discovery entirely.
	var mgr *plugin.Manager
	// Ownership transfers to Env only after validation and prompt assembly.
	ready := false
	defer func() {
		if ready {
			return
		}
		if semMgr != nil {
			_ = semMgr.Close()
		}
		if swarmMgr != nil {
			swarmMgr.Close()
		}
		if wsSession != nil {
			wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, _ = wsSession.Close(wctx, false)
			cancel()
		}
		if mgr != nil {
			_ = mgr.Close()
		}
		if memStore != nil {
			_ = memStore.Close()
		}
	}()
	if !noTools {
		if m, err := plugin.DiscoverFiltered(PluginsDir(), disabledPlugins, os.Stderr, os.Stderr); err == nil {
			tools = append(tools, m.Tools()...)
			mgr = m
		} else {
			fmt.Fprintf(os.Stderr, "sparrow: plugin discovery failed: %v\n", err)
		}
	}
	// Enforce the --allowed-tools/--disallowed-tools boundary now that the set is
	// complete. Validation must happen here rather than at flag-parse time: plugin
	// and memory tool names only exist at runtime, so an earlier check would reject
	// legitimate names. Filtering here — at the registration layer, before the
	// BeforeToolCall confirmation gate — is what makes the boundary structural: a
	// removed tool is never advertised and never dispatchable, so --approve cannot
	// widen it.
	if err := ValidateToolPolicy(tools, policy); err != nil {
		return Env{}, err
	}
	allTools := append([]agentcore.AgentTool(nil), tools...)
	bashJobs := BashJobStoreFromTools(allTools)
	tools = ApplyToolPolicy(tools, policy)
	if swarmMgr != nil && (policy.Denies("swarm") || (!hasTool(tools, "swarm") && !policy.FromProfile)) {
		swarmMgr.Close()
		swarmMgr = nil
		filteredAll := make([]agentcore.AgentTool, 0, len(allTools))
		for _, t := range allTools {
			if n := normalizeToolName(t.Name()); n == "swarm" || n == "swarm_board" {
				continue
			}
			filteredAll = append(filteredAll, t)
		}
		allTools = filteredAll
	}
	if len(tools) == 0 && !noTools && !policy.IsZero() {
		fmt.Fprintln(os.Stderr, "sparrow: warning: the tool policy removed every tool; the model will run without tools")
	}
	// --no-tools already disables everything, so a tool policy alongside it has
	// no effect — and because the set is empty, ValidateToolPolicy above skipped
	// name validation, meaning a typo here would otherwise pass unnoticed. Say so
	// rather than letting the user believe a boundary is in force.
	if noTools && !policy.IsZero() {
		fmt.Fprintln(os.Stderr, "sparrow: warning: --no-tools disables all tools; --allowed-tools/--disallowed-tools are ignored (and unvalidated)")
	}
	// Load skills once (shared between prompt injection and /skill-name
	// registration). A partial parse error still yields the skills that DID load,
	// and diagnostics are carried on Env for the driver to render rather than
	// printed here (see Env.SkillWarnings).
	skills, skillWarnings := LoadSkillsWithWarnings(noSkills)
	// The model can load a skill's body via read or bash (preferring read when
	// both exist). EnabledTools prunes task guidance when absent.
	if wsSession != nil {
		appends = append(append([]string(nil), appends...),
			"Workspace isolation: file tools and bash run inside the isolated candidate worktree "+toolCwd+" (an overlay of the original repository baseline including uncommitted changes). Keep relative paths within this working directory; the original repository is modified only by an explicit workspace apply step.")
	}
	sysPrompt, err := runtime.BuildSystemPrompt(runtime.PromptConfig{
		BaseInstruction:    systemPrompt,
		WorkingDir:         toolCwd,
		Root:               toolCwd,
		AppendInstructions: appends,
		Skills:             skills,
		ReadToolAvailable:  hasTool(tools, "read"),
		BashToolAvailable:  hasTool(tools, "bash"),
		EnabledTools:       toolNamesNonNil(tools),
	})
	if err != nil {
		return Env{}, err
	}
	ready = true
	return Env{
		Cwd:           cwd,
		Tools:         tools,
		AllTools:      allTools,
		Policy:        policy,
		Provider:      prov,
		ProviderName:  resolvedName,
		SysPrompt:     sysPrompt,
		Skills:        skills,
		SkillWarnings: skillWarnings,
		Plugins:       mgr,
		Memory:        memStore,
		Schedule:      sched,
		BashJobs:      bashJobs,
		subagentCtx:   subCtx,
		Resolver:      llmResolver,
		Workspace:     wsSession,
		WorkspaceDir:  toolCwd,
		Semantic:      semMgr,
		Swarm:         swarmMgr,
	}, nil
}

// hasTool reports whether a tool matching name is present in the tool set.
func hasTool(tools []agentcore.AgentTool, name string) bool {
	for _, t := range tools {
		if strings.EqualFold(t.Name(), name) {
			return true
		}
	}
	return false
}

// toolNamesNonNil returns a non-nil slice of tool names so BuildSystemPrompt
// distinguishes "no tools enabled" from "unspecified (keep full default prompt)".
func toolNamesNonNil(tools []agentcore.AgentTool) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name()
	}
	return out
}

// resolveAppendInstructions maps each --append-system-prompt value to the text
// to append. Following pi, a value that names an existing regular file is read
// and its contents are appended; any other value (a non-existent path, or a
// directory) is treated as literal text. Only a value that stats as a regular
// file but then fails to read (e.g. a permission error) is reported, so a
// genuinely broken file path is not silently appended verbatim.
func resolveAppendInstructions(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		info, statErr := os.Stat(v)
		if statErr == nil && !info.IsDir() {
			data, err := os.ReadFile(v)
			if err != nil {
				return nil, fmt.Errorf("read --append-system-prompt file %q: %w", v, err)
			}
			out = append(out, string(data))
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// BuiltinTools returns the default file/shell tool set rooted at cwd, or nil
// when tools are disabled.
func BuiltinTools(cwd string, disabled bool) []agentcore.AgentTool {
	if disabled {
		return nil
	}
	// A single recorder is shared by the write, edit, and bash tools so /rewind
	// can roll back mutations from a turn regardless of which tool made them.
	snap := agenttool.NewFileSnapshotRecorder()
	snap.EnableGit(cwd)
	roots := ReadableExtraRoots()
	// A single job store is shared by bash, bash_output and kill_bash so a
	// background command launched by bash is visible to the drain/kill tools.
	jobs := agenttool.NewBashJobStore()
	return []agentcore.AgentTool{
		&agenttool.ReadTool{Root: cwd, ExtraRoots: roots, Snap: snap},
		&agenttool.WriteTool{Root: cwd, ExtraRoots: roots, Snap: snap},
		&agenttool.EditTool{Root: cwd, ExtraRoots: roots, Snap: snap},
		&agenttool.GrepTool{Root: cwd},
		&agenttool.FindTool{Root: cwd},
		&agenttool.GitInspectTool{Dir: cwd},
		&agenttool.AskUserTool{},
		&agenttool.BashTool{Dir: cwd, Jobs: jobs, Snap: snap},
		&agenttool.BashOutputTool{Jobs: jobs},
		&agenttool.BashKillTool{Jobs: jobs},
		&agenttool.WebFetchTool{},
		&agenttool.WebSearchTool{},
		// web_search rides the same registry and tool policy as the local tools
		// but is executed by the provider: on the OpenAI Responses wire it lets
		// the model search and answer in a single round instead of paying a whole
		// extra turn for a sparrow-dispatched search. Other wires skip it.
		&agenttool.NativeWebSearchTool{},
	}
}

// BuiltinToolsExcept returns the default builtin tool set (BuiltinTools) with
// any tool whose name matches one of the except names removed. It backs the
// nesting guard for the generic task tool: a child sub-agent's registry is built
// with "task" excluded so a child can never spawn further sub-agents, capping
// delegation depth at one. With no except names it is equivalent to BuiltinTools.
func BuiltinToolsExcept(cwd string, disabled bool, except ...string) []agentcore.AgentTool {
	all := BuiltinTools(cwd, disabled)
	if len(except) == 0 || len(all) == 0 {
		return all
	}
	skip := make(map[string]struct{}, len(except))
	for _, n := range except {
		skip[n] = struct{}{}
	}
	out := make([]agentcore.AgentTool, 0, len(all))
	for _, t := range all {
		if _, ok := skip[t.Name()]; ok {
			continue
		}
		out = append(out, t)
	}
	return out
}

// ReadableExtraRoots returns trusted directories the file tools may reach beyond
// the workspace root. The skills directory is included so the model can load the
// absolute SKILL.md paths sparrow advertises in the system prompt, and author or
// update skills there (they otherwise resolve outside the workspace and are
// rejected). An empty skills dir is dropped, so this stays a no-op when the home
// directory cannot be resolved.
func ReadableExtraRoots() []string {
	if dir := SkillsDir(); dir != "" {
		return []string{dir}
	}
	return nil
}

// PlanModeFallbackTools returns the temporary read-only inspection tools
// supplied during Plan Mode when a tool profile (such as bash-only) omits all
// built-in read-only tools.
func PlanModeFallbackTools(cwd string) []agentcore.AgentTool {
	roots := ReadableExtraRoots()
	return []agentcore.AgentTool{
		&agenttool.ReadTool{Root: cwd, ExtraRoots: roots},
		&agenttool.GrepTool{Root: cwd},
		&agenttool.FindTool{Root: cwd},
		&agenttool.GitInspectTool{Dir: cwd},
		&agenttool.AskUserTool{},
	}
}

// PlanModeFallbackToolsForPolicy returns temporary read-only inspection tools
// only when the session's tool restriction came from a tool_profile preset
// (policy.FromProfile), omitting any tool explicitly listed in policy.Deny.
// Explicit --allowed-tools / --disallowed-tools policies stay strictly
// fail-closed.
func PlanModeFallbackToolsForPolicy(cwd string, policy ToolPolicy) []agentcore.AgentTool {
	if !policy.FromProfile {
		return nil
	}
	var out []agentcore.AgentTool
	for _, t := range PlanModeFallbackTools(cwd) {
		if policy.Denies(t.Name()) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func isPlanModeReadOnlyTool(t agentcore.AgentTool) bool {
	switch t.(type) {
	case *agenttool.ReadTool, *agenttool.GrepTool, *agenttool.FindTool, *agenttool.LsTool, *agenttool.GitInspectTool, *agenttool.AskUserTool:
		return true
	default:
		ro, ok := t.(interface{ ReadOnlySemantic() bool })
		return ok && ro.ReadOnlySemantic()
	}
}

// PlanModeTools returns the Plan Mode read-only tool slice and an optional
// temporary ToolRegistry. When tools are enabled under a tool_profile preset
// (e.g. bash-only) and filtering strips every tool, temporary read/grep/find
// tools (excluding any explicitly denied tool) are supplied for the duration of
// Plan Mode so the model can still inspect code read-only. Explicit
// --allowed-tools / --disallowed-tools policies and --no-tools are never
// widened.
func PlanModeTools(cwd string, base []agentcore.AgentTool, policy ToolPolicy) ([]agentcore.AgentTool, *agenttool.ToolRegistry) {
	if len(base) == 0 {
		return nil, nil
	}
	filtered := make([]agentcore.AgentTool, 0, len(base))
	for _, t := range base {
		if isPlanModeReadOnlyTool(t) {
			filtered = append(filtered, t)
		}
	}
	if len(filtered) == 0 {
		ro := PlanModeFallbackToolsForPolicy(cwd, policy)
		if len(ro) == 0 {
			return nil, nil
		}
		return ro, ToolRegistry(ro)
	}
	return filtered, nil
}

// ToolRegistry builds a registry from the given tools (skipping any that fail to
// register, e.g. a bad schema, which should not happen for built-ins).
func ToolRegistry(tools []agentcore.AgentTool) *agenttool.ToolRegistry {
	reg := agenttool.NewToolRegistry()
	for _, t := range tools {
		_ = reg.Register(t)
	}
	return reg
}

// TodoReminders builds the per-turn system-reminder registry for a tool set.
// It delegates to RemindersForEnv(tools, nil).
func TodoReminders(tools []agentcore.AgentTool) *runtime.ReminderRegistry {
	return RemindersForEnv(tools, nil)
}

// RemindersForEnv builds the per-turn system-reminder registry. The date
// provider is always included; memory auto-recall binds to mem when non-nil,
// falling back to a MemorySearchTool's store inside tools when mem is nil.
// This keeps memory recall active even when memory_search is hidden by a tool
// profile such as bash-only.
func RemindersForEnv(tools []agentcore.AgentTool, mem *memory.Store) *runtime.ReminderRegistry {
	providers := []runtime.ReminderProvider{&runtime.DateReminderProvider{}}
	if mem != nil {
		providers = append(providers, &runtime.MemoryReminderProvider{Store: mem})
	} else {
		for _, t := range tools {
			if mt, ok := t.(*agenttool.MemorySearchTool); ok && mt.Store != nil {
				providers = append(providers, &runtime.MemoryReminderProvider{Store: mt.Store})
				break
			}
		}
	}
	return runtime.NewReminderRegistry(providers...)
}

// MemoryRoot returns mem.Root() when mem is non-nil, otherwise falling back to
// MemoryRootFromTools(tools).
func MemoryRoot(tools []agentcore.AgentTool, mem *memory.Store) string {
	if mem != nil {
		return mem.Root()
	}
	return MemoryRootFromTools(tools)
}

// MemoryRootFromTools returns the persistent memory root the run's memory_search
// tool is backed by (its Store.Root()), or "" when persistent memory is not wired
// into this tool set (memory.enabled=false, --no-tools, or the store failed to
// open). It is the canonical source of the memory root for checkpoint persistence
// and context rebuild (<root>/sessions/<id>/checkpoint.md): callers resolve the
// root through the opened store rather than re-deriving it from the session store.
func MemoryRootFromTools(tools []agentcore.AgentTool) string {
	for _, t := range tools {
		if mt, ok := t.(*agenttool.MemorySearchTool); ok && mt.Store != nil {
			return mt.Store.Root()
		}
	}
	return ""
}

// MemoryStoreFromTools returns the persistent memory Store backing the run's
// memory_search tool, or nil when persistent memory is not wired into this tool
// set. It lets status commands (/memory) inspect the live store without
// re-opening the database.
func MemoryStoreFromTools(tools []agentcore.AgentTool) *memory.Store {
	for _, t := range tools {
		if mt, ok := t.(*agenttool.MemorySearchTool); ok && mt.Store != nil {
			return mt.Store
		}
	}
	return nil
}

// SnapshotRecorderFromTools returns the shared FileSnapshotRecorder backing the
// run's write/edit/bash tools, or nil when tools are disabled (--no-tools).
func SnapshotRecorderFromTools(tools []agentcore.AgentTool) *agenttool.FileSnapshotRecorder {
	for _, t := range tools {
		switch tool := t.(type) {
		case *agenttool.WriteTool:
			if tool.Snap != nil {
				return tool.Snap
			}
		case *agenttool.EditTool:
			if tool.Snap != nil {
				return tool.Snap
			}
		case *agenttool.BashTool:
			if tool.Snap != nil {
				return tool.Snap
			}
		}
	}
	return nil
}

// BashJobStoreFromTools returns the shared BashJobStore backing the run's bash /
// bash_output / kill_bash tools, or nil when the shell tool is disabled. The
// REPL uses it to kill any still-running background jobs on exit so they are not
// orphaned.
func BashJobStoreFromTools(tools []agentcore.AgentTool) *agenttool.BashJobStore {
	for _, t := range tools {
		if bt, ok := t.(*agenttool.BashTool); ok && bt.Jobs != nil {
			return bt.Jobs
		}
	}
	return nil
}

// MemoryDir returns the persistent memory root directory: $SPARROW_HOME/memory, or
// ~/.sparrow/memory by default (a single global store so cross-project "global"
// memories are searchable, mirroring the session store's ~/.sparrow base). It
// returns "" when the home directory cannot be resolved and no override is set.
func MemoryDir() string {
	dir := os.Getenv("SPARROW_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".sparrow")
	}
	return filepath.Join(dir, "memory")
}

// OpenMemoryStore opens the persistent memory store under MemoryDir() (index DB
// at <root>/index.db). It returns (nil, nil) — not an error — when persistent
// memory is disabled (memEnabled=false) or the home dir is unresolvable, so the
// caller degrades to file-based auto-memory without treating the off state as a
// failure. A genuine open failure is returned as an error for the caller to log
// non-fatally.
func OpenMemoryStore(memEnabled bool) (*memory.Store, error) {
	if !memEnabled {
		return nil, nil
	}
	root := MemoryDir()
	if root == "" {
		return nil, nil
	}
	dbPath := filepath.Join(root, "index.db")
	return memory.Open(dbPath, root, "")
}

// SkillsDir returns the directory skills are loaded from. It defaults to
// ~/.agents/skills, overridable via SPARROW_SKILLS_DIR. An empty string is returned
// when the home directory cannot be resolved and no override is set.
func SkillsDir() string {
	if dir := os.Getenv("SPARROW_SKILLS_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".agents", "skills")
}

// LoadSkillsWithWarnings discovers skills from SkillsDir() once, for both prompt
// injection and /skill-name registration, and returns structured non-fatal
// diagnostics. Under --no-skills it is a no-op. Built-in skills are bootstrapped
// into the skills dir first, then the directory is loaded.
func LoadSkillsWithWarnings(noSkills bool) ([]*runtime.Skill, []runtime.SkillWarning) {
	if noSkills {
		return nil, nil
	}
	var blog io.Writer
	if os.Getenv("SPARROW_DEBUG") != "" {
		blog = os.Stderr
	}
	builtinskills.Bootstrap(ConfigDir(), SkillsDir(), blog)
	dir := SkillsDir()
	if dir == "" {
		return nil, nil
	}
	return runtime.LoadSkillsDirWithWarnings(dir)
}

// LoadSkills is the error-shaped wrapper around LoadSkillsWithWarnings kept for
// callers that only need the loaded set; each warning is joined as
// "skill <path>: <reason>".
func LoadSkills(noSkills bool) ([]*runtime.Skill, error) {
	skills, warnings := LoadSkillsWithWarnings(noSkills)
	if len(warnings) == 0 {
		return skills, nil
	}
	errs := make([]error, 0, len(warnings))
	for _, w := range warnings {
		errs = append(errs, fmt.Errorf("skill %s: %s", w.Path, w.Reason))
	}
	return skills, errors.Join(errs...)
}

// WriteSkillWarnings writes the grouped [Skill warnings] block to w for drivers
// that surface diagnostics on stderr (REPL, headless, SDK). It is a no-op when
// w is nil or there are no warnings. The TUI renders the same block inside its
// startup transcript instead.
func WriteSkillWarnings(w io.Writer, warnings []runtime.SkillWarning) {
	if w == nil || len(warnings) == 0 {
		return
	}
	fmt.Fprintln(w, runtime.FormatSkillWarnings(warnings))
}

// PluginsDir returns the directory external plugins are discovered from:
// $SPARROW_HOME/plugins, or ~/.sparrow/plugins by default. An empty string is returned
// when the home directory cannot be resolved and no override is set (Discover
// then treats it as "no plugins").
func PluginsDir() string {
	dir := os.Getenv("SPARROW_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".sparrow")
	}
	return filepath.Join(dir, "plugins")
}

// ConfigDir returns the directory sparrow reads its global config layer from:
// $SPARROW_HOME, or ~/.sparrow by default. An empty string is returned when the home
// directory cannot be resolved and no override is set (the caller then treats
// the global layer as absent).
func ConfigDir() string {
	dir := os.Getenv("SPARROW_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".sparrow")
	}
	return dir
}

// ResolveThinkingLevel resolves the effective reasoning-effort level through the
// layered config chain (US-023): default < global < project < env < CLI flag.
// The global layer is $SPARROW_HOME/config.json (or ~/.sparrow/config.json); the
// project layer is ./.sparrow/config.json in the working directory. A malformed
// layer file or an invalid resolved value is a hard error, surfaced to the
// caller for exit-code mapping. cliLevel is the raw --thinking-level flag ("" =
// unset, so lower layers show through).
func ResolveThinkingLevel(cliLevel string) (agentcore.ThinkingLevel, error) {
	return ResolveThinkingWithGlobal(cliLevel, "")
}

// ResolveThinkingWithGlobal puts config.toml above the legacy global
// config.json and below the project, environment and model/CLI layers.
func ResolveThinkingWithGlobal(cliLevel, globalLevel string) (agentcore.ThinkingLevel, error) {
	def := runtime.DefaultConfigLayer()
	layers := []*runtime.ConfigLayer{&def}

	if dir := ConfigDir(); dir != "" {
		global, err := runtime.LoadConfigLayer(filepath.Join(dir, "config.json"))
		if err != nil {
			return "", err
		}
		layers = append(layers, global)
	}
	if value := strings.TrimSpace(globalLevel); value != "" {
		layers = append(layers, &runtime.ConfigLayer{ThinkingLevel: &value})
	}
	project, err := runtime.LoadConfigLayer(filepath.Join(".sparrow", "config.json"))
	if err != nil {
		return "", err
	}
	layers = append(layers, project)

	env := runtime.EnvConfigLayer(os.Getenv)
	layers = append(layers, &env)

	if v := strings.TrimSpace(cliLevel); v != "" {
		cli := runtime.ConfigLayer{ThinkingLevel: &v}
		layers = append(layers, &cli)
	}

	cfg, err := runtime.ResolveConfig(layers...)
	if err != nil {
		return "", err
	}
	return cfg.ThinkingLevel, nil
}

// ResolveHookSet resolves the effective hook set through the append-merged hook
// layers: global config.json, global config.toml [hooks], then trusted project
// config.json. The project layer (./.sparrow/config.json under cwd) is only
// merged when the directory is trusted. An untrusted directory
// therefore contributes no hooks, so a checked-out repo cannot run arbitrary
// commands until the user trusts it. A malformed layer file is a hard error,
// surfaced to the caller. The returned set is empty (len 0) when no layer
// defines hooks, which InstallHooks treats as "no hooks" (FR-18).
func ResolveHookSet(cwd string, trusted bool) (hooks.HookSet, error) {
	layers, err := ResolveHookLayers(cwd, trusted)
	if err != nil {
		return nil, err
	}
	return MergeHookLayers(layers), nil
}

// Trusted reports whether cwd is a trusted directory per the shared trust store
// ($SPARROW_HOME/trust.json). It is the trust gate for the non-interactive drivers
// (headless / TUI / sub-agent) that have no live trust.Manager to consult, so
// ResolveHookSet can honor FR-14 uniformly. A missing or unreadable store is
// treated as untrusted (fail closed): a directory only runs project-layer hooks
// after the user has explicitly trusted it.
func Trusted(cwd string) bool {
	m, err := trust.NewManager(trust.DefaultPath())
	if err != nil || m == nil {
		return false
	}
	return m.IsTrusted(cwd)
}

// NewConfig builds the loop configuration shared by every driver: the provider
// stream, the dynamic API-key resolver, and the tool registry. It is the single
// definition of "how a run is wired", so the REPL (streamRun) and the headless
// driver cannot drift apart.
func NewConfig(model, providerName string, thinking agentcore.ThinkingLevel, prov provider.Provider, creds *provider.CredentialStore, reg *agenttool.ToolRegistry, reminders *runtime.ReminderRegistry, sched *agenttool.Schedule) runtime.RunConfig {
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         model,
			Provider:      providerName,
			ThinkingLevel: thinking,
			Stream:        provider.StreamFnFromProvider(prov),
			GetAPIKey:     creds.GetAPIKey,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg},
		},
		Reminders: reminders,
	}
	// Due session-local reminders ride the follow-up seam (issue #565): when the
	// run is about to settle, the loop consults the scheduler and queues each due
	// reminder as a normal user turn. A nil scheduler leaves the seam unwired.
	if sched != nil {
		cfg.GetFollowUpMessages = sched.FollowUpMessages
	}
	return cfg
}
