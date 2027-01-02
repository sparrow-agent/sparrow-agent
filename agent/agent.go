package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	intsession "github.com/sparrow-agent/sparrow-agent/internal/session"
	"github.com/sparrow-agent/sparrow-agent/session"
	"github.com/sparrow-agent/sparrow-agent/trust"
)

var (
	// ErrSessionBusy indicates that an operation requires an idle session while
	// a run (Prompt/Stream/StreamEvents/StreamContent) is currently active.
	ErrSessionBusy = errors.New("agent: session is busy")

	// ErrSessionIdle indicates that a run-only operation (such as Steer or
	// FollowUp) was called when no run is currently active.
	ErrSessionIdle = errors.New("agent: session is idle")

	// ErrSessionClosed indicates that Close has been called on the session.
	ErrSessionClosed = errors.New("agent: session is closed")
)

// Session is a single, stateful sparrow agent conversation. Create one with New,
// drive it with Prompt or Stream, and release its resources with Close. The
// conversation history accumulates across calls, so follow-up prompts see the
// earlier exchange; call Reset to start over on the same session.
//
// Session is concurrency-safe for control operations: IsRunning, Abort,
// WaitForIdle, Steer, FollowUp, and Close may be called from other goroutines
// while a run is active. Concurrent runs are rejected fail-fast with
// ErrSessionBusy.
type Session struct {
	env        run.Env
	runCfg     runtime.RunConfig
	agentCtx   *agentcore.AgentContext
	model      string
	modelAlias string

	baseProv           provider.Provider
	baseProvName       string
	baseProvExplicit   bool
	providerExplicit   bool
	baseEndpointURL    string
	baseEndpointProto  string
	baseModel          string
	baseModelAlias     string
	baseThinking       agentcore.ThinkingLevel
	baseWindow         int
	creds              *provider.CredentialStore
	defaultBaseURL     string
	defaultProtocol    string
	baseURL            string
	protocol           string
	apiKey             string
	contextWindow      int
	contextWindowSet   bool
	appCfg             *config.Config
	catalog            *config.Catalog
	explicitModelEntry *config.ModelEntry
	activeModelEntry   *config.ModelEntry
	activeImageLimits  *config.ImageInputLimits
	thinkingOverride   agentcore.ThinkingLevel
	defaultThinking    agentcore.ThinkingLevel

	stateMu       sync.Mutex
	state         sessionState
	opBusy        bool
	idleOps       sync.WaitGroup
	closeOnce     sync.Once
	closing       bool
	queueOpen     bool
	runCancel     context.CancelFunc
	idleCh        chan struct{}
	steerQueue    []agentcore.AgentMessage
	followUpQueue []agentcore.AgentMessage

	persistMu        sync.Mutex
	store            session.Store
	id               string
	leafID           string
	msgEntryIDs      []string
	persistErr       error
	pendingRootTools bool

	hooks           []Hooks
	trustMgr        *trust.Manager
	approvalHandler ApprovalHandler
	approvalTools   map[string]bool
	approvalMu      sync.Mutex
	sessionTrusted  bool

	userInputHandler UserInputHandler
	userInputTimeout time.Duration
	// Independent leaf lock: never held while emitting events or invoking callbacks.
	userInputMu      sync.Mutex
	pendingUserInput *pendingUserInput

	allTools             []agentcore.AgentTool
	baseTools            []agentcore.AgentTool
	toolPolicy           run.ToolPolicy
	activeBatchReg       atomic.Pointer[agenttool.ToolRegistry]
	resumeToolUpperBound map[string]bool
	hasResumeUpperBound  bool
	resumeCustomTools    map[string]bool
	extToolNames         map[string]bool

	// Lock ordering: stateMu -> persistMu -> planMu (planMu is a leaf lock).
	planMu                     sync.RWMutex
	planMode                   CollaborationMode
	planDraft                  string
	planDraftStale             bool
	planDraftStructured        bool
	planRunning                bool
	planProfiles               PlanProfileOptions
	prePlanSnap                prePlanSnapshot
	userOverrodeModelInPlan    bool
	userOverrodeThinkingInPlan bool
	planSessionFactory         PlanSessionFactory
	goalState                  *agenttool.GoalState
	initCfg                    sessionConfig

	subMu      sync.RWMutex
	nextSubID  uint64
	subs       []eventSubscriber
	runOnEvent func(Event)

	turnIDMu  sync.RWMutex
	curTurnID string
}

func (s *Session) currentTurnID() string {
	s.turnIDMu.RLock()
	defer s.turnIDMu.RUnlock()
	return s.curTurnID
}

func (s *Session) setCurrentTurnID(id string) {
	s.turnIDMu.Lock()
	s.curTurnID = id
	s.turnIDMu.Unlock()
}

func buildAllToolsPool(envAll, active []agentcore.AgentTool, denied []string) []agentcore.AgentTool {
	denySet := make(map[string]bool, len(denied))
	for _, n := range run.SplitToolNames(denied) {
		denySet[n] = true
	}
	pool := make([]agentcore.AgentTool, 0, len(envAll)+len(active))
	seen := make(map[string]bool, len(envAll)+len(active))
	for _, t := range envAll {
		k := strings.ToLower(t.Name())
		if denySet[k] || seen[k] {
			continue
		}
		seen[k] = true
		pool = append(pool, t)
	}
	for _, t := range active {
		k := strings.ToLower(t.Name())
		if !seen[k] {
			seen[k] = true
			pool = append(pool, t)
		}
	}
	return pool
}

// New builds a Session from the given options. It resolves the provider and
// credentials, assembles the tool set, and validates the tool policy and
// thinking level up front, so a configuration mistake (an unknown tool name, an
// invalid thinking level, an unresolvable provider) is returned here rather than
// surfacing on the first Prompt.
//
// No network call is made by New: the provider is only contacted when you call
// Prompt or Stream. This makes New cheap and safe to use in tests.
//
// See the package documentation for the default tool, skill, and memory
// behavior — in particular, that tools are enabled and auto-executed by default.
func New(opts ...Option) (*Session, error) {
	c := sessionConfig{model: "openrouter/free"}
	for _, o := range opts {
		o(&c)
	}
	return newWithConfig(c)
}

func newWithConfig(c sessionConfig) (*Session, error) {
	initCfg := cloneSessionConfig(c)
	defaultBaseURL := strings.TrimSpace(c.baseURL)
	defaultProtocol := strings.TrimSpace(c.protocol)
	if c.appCfg != nil {
		if defaultBaseURL == "" {
			defaultBaseURL = strings.TrimSpace(c.appCfg.BaseURL)
		}
		if defaultProtocol == "" {
			defaultProtocol = strings.TrimSpace(c.appCfg.Protocol)
		}
	}
	applyConfigDefaults(&c, defaultBaseURL, defaultProtocol)
	if c.contextWindowSet && c.contextWindow < 0 {
		return nil, fmt.Errorf("context window must be non-negative (%d)", c.contextWindow)
	}
	if err := validateSessionReminderMode(c.sessionReminderMode); err != nil {
		return nil, err
	}
	if c.userInputTimeoutSet && c.userInputTimeout < 0 {
		return nil, fmt.Errorf("agent: user input timeout must be non-negative (%s)", c.userInputTimeout)
	}
	initialPlanMode := ModeDefault
	if c.planModeSet {
		if err := validateCollaborationMode(c.planMode); err != nil {
			return nil, err
		}
		initialPlanMode = c.planMode
	}
	if c.sessionReminderMode == SessionRemindersDisabled && !c.noTools {
		c.disallowedTools = mergeDisallowedTools(c.disallowedTools, agenttool.ScheduleToolNames...)
	}

	// Validate the reasoning-effort level through the same layered config chain
	// the CLI uses, so an invalid WithThinkingLevel value fails fast here.
	thinking, err := run.ResolveThinkingLevel(c.thinking)
	if err != nil {
		return nil, err
	}
	var thinkingOverride agentcore.ThinkingLevel
	if c.thinkingSet {
		thinkingOverride = thinking
	}
	defaultThinkingRaw := ""
	if c.appCfg != nil {
		defaultThinkingRaw = c.appCfg.ThinkingLevel
	}
	defaultThinking, err := run.ResolveThinkingLevel(defaultThinkingRaw)
	if err != nil {
		defaultThinking = thinking
	}

	// One ToolPolicy value carries both lists so they cannot be swapped; deny
	// always wins over allow inside run.ApplyToolPolicy.
	policy, _, err := resolveSDKToolPolicy(&c)
	if err != nil {
		return nil, err
	}

	// Resolve the session working directory up front: an explicit WithWorkingDir
	// is normalized to an absolute path and validated to be an existing
	// directory, so a configuration mistake fails here rather than surfacing as
	// a tool error on the first Prompt. Empty keeps the process working
	// directory (SetupEnv falls back to os.Getwd).
	workingDir, err := resolveWorkingDir(c.workingDir)
	if err != nil {
		return nil, err
	}

	// SetupEnv resolves the provider, assembles the (policy-filtered) tool set,
	// builds the system prompt, and — because skills/memory are opt-in here —
	// leaves the machine's shared state untouched unless WithSkills/WithMemory
	// were passed. It also validates the tool policy against the real tool set,
	// so an unknown tool name is reported as an error.
	var disabledPlugins []string
	if c.appCfg != nil {
		disabledPlugins = c.appCfg.DisabledPlugins
	}
	// SDK hermetic default: task/swarm model and worker settings come only from
	// WithConfig's Config (or zero config), never the host's config.toml.
	var swarmCfg config.Config
	if c.appCfg != nil {
		swarmCfg = *c.appCfg
	}
	env, err := run.SetupEnvWithDisabledPluginsAndConfig(
		c.model, c.baseURL, c.protocol, c.provider, c.apiKey,
		c.noTools, !c.skills, c.systemPrompt, c.appendSystemPrompt, c.memory, policy,
		workingDir, disabledPlugins, &swarmCfg,
	)
	if err != nil {
		return nil, err
	}

	// Surface skill diagnostics on stderr as before (SetupEnv no longer prints
	// them directly so the TUI can render its own startup warning block).
	cleanupOnError := true
	defer func() {
		if cleanupOnError {
			_ = closeSessionEnv(&env)
		}
	}()
	run.WriteSkillWarnings(os.Stderr, env.SkillWarnings)

	extHooks, extTools, err := resolveExtensions(c.extensions)
	if err != nil {
		return nil, err
	}
	extToolNames := make(map[string]bool, len(extTools))
	for _, et := range extTools {
		extToolNames[strings.ToLower(strings.TrimSpace(et.Name))] = true
	}
	combinedCustomTools := make([]Tool, 0, len(extTools)+len(c.customTools))
	combinedCustomTools = append(combinedCustomTools, extTools...)
	combinedCustomTools = append(combinedCustomTools, c.customTools...)

	allTools, err := adaptCustomTools(combinedCustomTools, env.Tools)
	if err != nil {
		return nil, err
	}
	allPool := buildAllToolsPool(env.AllTools, allTools, c.disallowedTools)
	env.Tools = allTools
	if agenttool.ScheduleFromTools(allPool) == nil {
		env.Schedule = nil
	}

	approvalTools, err := buildApprovalToolsSet(c.approvalToolsSet, c.approvalTools, env.Tools)
	if err != nil {
		return nil, err
	}

	// Resolve the API key by provider name: an explicit WithAPIKey overrides the
	// provider's environment variable. The key is held only in the credential
	// store and never logged.
	creds := provider.NewCredentialStore(nil)
	if c.apiKey != "" {
		creds.SetOverride(env.ProviderName, c.apiKey)
	}

	model := provider.ResolvedModelID(env.Provider, env.ProviderName, c.model)
	modelAlias := modelAliasFor(c.model, model)
	activeEntry := resolveActiveModelEntryWithAlias(c.modelEntry, c.appCfg, c.catalog, env.ProviderName, model, modelAlias)
	resolved := resolveEffectiveModelSettings(activeEntry, c.appCfg, env.ProviderName, model, thinking, c.contextWindow, c.contextWindowSet)
	contextWindow := resolved.contextWindow
	env.SetSubagentContext(contextWindow, resolved.compaction)
	syncSubagentModelParams(&env, resolved.temperature, resolved.topP, resolved.imageLimits, activeEntry)
	runCfg := run.NewConfig(
		model, env.ProviderName, thinking, env.Provider, creds,
		run.ToolRegistry(env.Tools), run.RemindersForEnv(env.Tools, env.Memory), env.Schedule,
	)
	runCfg.ContextWindow = contextWindow
	runCfg.Compaction = resolved.compaction
	runCfg.Temperature = resolved.temperature
	runCfg.TopP = resolved.topP

	if env.BashJobs == nil {
		env.BashJobs = run.BashJobStoreFromTools(allPool)
	}
	s := &Session{
		env:    env,
		runCfg: runCfg,
		agentCtx: &agentcore.AgentContext{
			SystemPrompt: env.SysPrompt,
			Tools:        env.Tools,
		},
		model:              model,
		modelAlias:         modelAlias,
		baseProv:           env.Provider,
		baseProvName:       env.ProviderName,
		baseEndpointURL:    c.baseURL,
		baseProvExplicit:   strings.TrimSpace(c.provider) != "",
		providerExplicit:   strings.TrimSpace(c.provider) != "",
		baseEndpointProto:  c.protocol,
		baseModel:          model,
		baseModelAlias:     modelAlias,
		baseThinking:       thinking,
		baseWindow:         contextWindow,
		creds:              creds,
		defaultBaseURL:     defaultBaseURL,
		defaultProtocol:    defaultProtocol,
		baseURL:            c.baseURL,
		protocol:           c.protocol,
		apiKey:             c.apiKey,
		contextWindow:      c.contextWindow,
		contextWindowSet:   c.contextWindowSet,
		appCfg:             c.appCfg,
		catalog:            c.catalog,
		explicitModelEntry: cloneModelEntryPtr(c.modelEntry),
		activeModelEntry:   activeEntry,
		activeImageLimits:  resolved.imageLimits,
		thinkingOverride:   thinkingOverride,
		defaultThinking:    defaultThinking,
		store:              c.sessionStore,
		hooks:              append(append([]Hooks(nil), extHooks...), c.hooks...),
		trustMgr:           c.trustMgr,
		approvalHandler:    c.approvalHandler,
		approvalTools:      approvalTools,
		userInputHandler:   c.userInputHandler,
		userInputTimeout:   c.userInputTimeout,
		allTools:           allPool,
		baseTools:          append([]agentcore.AgentTool(nil), env.Tools...),
		toolPolicy:         policy,
		planMode:           initialPlanMode,
		planProfiles:       resolveEffectivePlanProfiles(c.appCfg, c.planProfiles),
		planSessionFactory: c.planSessionFactory,
		goalState:          agenttool.NewGoalState(),
		initCfg:            initCfg,
		extToolNames:       extToolNames,
	}
	if initialPlanMode == ModePlan {
		effPlan := mergeModelProfile(s.planProfiles.PlanProfile, c.planProfileOverride)
		s.persistMu.Lock()
		profPlan, pErr := s.prepareRuntimeProfileLocked(effPlan.Model, effPlan.ThinkingLevel)
		if pErr != nil {
			s.persistMu.Unlock()
			return nil, pErr
		}
		s.prePlanSnap = s.capturePrePlanSnapshotLocked()
		s.applyRuntimeProfileLocked(profPlan)
		s.persistMu.Unlock()
	}
	s.installHooksAndApproval()
	s.wireSubagentHooks()
	s.wireSchedule(c.sessionReminderMode)
	s.wireAskUserTools(s.allTools...)
	s.wireAskUserTools(s.env.Tools...)
	if s.store != nil {
		// Session header intentionally records the pre-plan baseline so that
		// automatic Plan model switches never leak into persisted history.
		// s.env is a value copy of env, so env.ProviderName stays aligned with
		// the pre-plan model, modelAlias, and thinking values.
		now := time.Now().UTC()
		created, err := s.store.Create(session.Header{
			Version:        session.SchemaVersion,
			ID:             c.sessionID,
			CreatedAt:      now,
			UpdatedAt:      now,
			Cwd:            env.Cwd,
			Model:          model,
			ModelAlias:     modelAlias,
			Provider:       env.ProviderName,
			ThinkingLevel:  string(thinking),
			SystemPrompt:   env.SysPrompt,
			ActiveTools:    s.ToolNames(),
			HasActiveTools: true,
			ParentSession:  c.parentSessionID,
		})
		if err != nil {
			return nil, err
		}
		s.id = created.ID
		s.runCfg.SessionID = created.ID
		s.runCfg.OnCompacted = s.handleCompacted
		if initialPlanMode == ModePlan {
			s.persistMu.Lock()
			pErr := s.persistPlanStateLocked(internalplan.PersistedState{Mode: internalplan.ModePlan})
			s.persistMu.Unlock()
			if pErr != nil {
				return nil, pErr
			}
		}
	}
	cleanupOnError = false
	return s, nil
}

// Resume loads an existing persisted session from store and reconstructs its
// active conversation branch. Options may override the working directory
// (subject to [WithMissingCwdPolicy]), model, provider, thinking level, target
// leaf ID ([WithLeafID]), system prompt, tools, or context window.
//
// Tool option override semantics on Resume:
//   - Without tool options: restores the branch's persisted active tool set.
//   - [WithDisallowedTools] alone: narrows (subtracts from) the persisted
//     active tool set without widening it to default built-ins.
//   - [WithCustomTools] / extensions alone (or with [WithDisallowedTools]):
//     preserves the persisted built-in tool set (minus any denied names) and
//     adds the caller-supplied custom tools.
//   - [WithTools] or [WithoutTools]: explicitly replaces the built-in tool
//     policy and sets an upper bound for subsequent [Session.SwitchLeaf] calls.
func Resume(ctx context.Context, store session.Store, id string, opts ...Option) (*Session, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if store == nil {
		return nil, fmt.Errorf("agent: Resume requires a non-nil session store")
	}
	if id == "" {
		return nil, fmt.Errorf("%w: empty session id", session.ErrInvalidSessionID)
	}

	var c sessionConfig
	for _, o := range opts {
		o(&c)
	}
	initCfg := cloneSessionConfig(c)
	initCfg.sessionStore = store
	if c.contextWindowSet && c.contextWindow < 0 {
		return nil, fmt.Errorf("context window must be non-negative (%d)", c.contextWindow)
	}
	if err := validateSessionReminderMode(c.sessionReminderMode); err != nil {
		return nil, err
	}
	if c.userInputTimeoutSet && c.userInputTimeout < 0 {
		return nil, fmt.Errorf("agent: user input timeout must be non-negative (%s)", c.userInputTimeout)
	}
	if c.planModeSet {
		if err := validateCollaborationMode(c.planMode); err != nil {
			return nil, err
		}
	}

	transcript, err := store.Get(id)
	if err != nil {
		return nil, err
	}
	res, err := store.ResolveBranch(id, c.leafID)
	if err != nil {
		return nil, err
	}

	effectiveID := id
	effectiveLeafID := res.LeafID
	targetDir, needsFork, err := planResumeCwd(id, c, transcript.Header.Cwd)
	if err != nil {
		return nil, err
	}

	modelArg := res.ActiveModel
	aliasArg := res.ActiveModelAlias
	if c.modelSet && c.model != "" {
		modelArg = c.model
		aliasArg = ""
	}
	if (c.providerSet && c.provider != "" && !strings.EqualFold(strings.TrimSpace(c.provider), strings.TrimSpace(res.ActiveProvider))) ||
		strings.TrimSpace(c.protocol) != "" {
		aliasArg = ""
	}
	if modelArg == "" {
		modelArg = "openrouter/free"
	}

	providerArg := ""
	providerFromSession := false
	switch {
	case c.providerSet && c.provider != "":
		providerArg = c.provider
	case c.protocol != "":
		providerArg = ""
	case c.modelSet && c.model != "" && c.model != res.ActiveModel:
		providerArg = ""
	case res.ActiveProvider != "":
		if _, ok := provider.LookupProviderSpec(res.ActiveProvider); ok {
			providerArg = res.ActiveProvider
			providerFromSession = true
		}
	}

	defaultBaseURL := strings.TrimSpace(c.baseURL)
	defaultProtocol := strings.TrimSpace(c.protocol)
	if c.appCfg != nil {
		if defaultBaseURL == "" {
			defaultBaseURL = strings.TrimSpace(c.appCfg.BaseURL)
		}
		if defaultProtocol == "" {
			defaultProtocol = strings.TrimSpace(c.appCfg.Protocol)
		}
	}
	baseURLArg := c.baseURL
	protocolArg := c.protocol
	apiKeyArg := c.apiKey
	if c.appCfg != nil {
		if apiKeyArg == "" && strings.TrimSpace(c.appCfg.APIKey) != "" {
			apiKeyArg = c.appCfg.APIKey
		}
		if configured := strings.TrimSpace(c.appCfg.Provider); !c.providerSet && configured != "" {
			if providerArg == "" {
				providerArg = configured
			}
			if strings.EqualFold(providerArg, configured) {
				providerFromSession = false
			}
		}
		if !c.noTools && c.appCfg.NoTools {
			c.noTools = true
		}
		if len(c.allowedTools) == 0 && !c.toolProfileSet && len(c.appCfg.AllowedTools) > 0 {
			c.allowedTools = append([]string(nil), c.appCfg.AllowedTools...)
		}
		if len(c.disallowedTools) == 0 && len(c.appCfg.DisallowedTools) > 0 {
			c.disallowedTools = append([]string(nil), c.appCfg.DisallowedTools...)
		}
	}
	if c.sessionReminderMode == SessionRemindersDisabled && !c.noTools {
		c.disallowedTools = mergeDisallowedTools(c.disallowedTools, agenttool.ScheduleToolNames...)
	}
	lookupProv := providerArg
	if lookupProv == "" && res.ActiveProvider != "" {
		lookupProv = res.ActiveProvider
	}
	resumeRouting := resolveRoutingEntryWithAlias(c.modelEntry, c.appCfg, c.catalog, lookupProv, modelArg, aliasArg)
	resumeEntry := resolveActiveModelEntryWithAlias(c.modelEntry, c.appCfg, c.catalog, lookupProv, modelArg, aliasArg)
	if resumeRouting != nil {
		entryProv, entryBaseURL, entryProtocol := cli.EffectiveEntryRouting(*resumeRouting, defaultBaseURL, defaultProtocol, os.Getenv)
		if !c.providerSet {
			if entryProv != "" {
				providerArg = entryProv
				providerFromSession = false
			} else if entryProtocol != "" {
				providerArg = ""
			} else if entryBaseURL != "" && !providerFromSession {
				providerArg = ""
			}
		}
		if !c.baseURLSet {
			baseURLArg = entryBaseURL
		}
		if !c.protocolSet {
			protocolArg = entryProtocol
		}
	} else {
		if !c.baseURLSet && baseURLArg == "" {
			baseURLArg = defaultBaseURL
		}
		if !c.protocolSet && protocolArg == "" {
			protocolArg = defaultProtocol
		}
	}

	thinkingArg := res.ActiveThinkingLevel
	if thinkingArg == "" && !c.thinkingSet {
		if resumeEntry != nil && strings.TrimSpace(resumeEntry.ThinkingLevel) != "" {
			thinkingArg = strings.TrimSpace(resumeEntry.ThinkingLevel)
		} else if c.appCfg != nil && strings.TrimSpace(c.appCfg.ThinkingLevel) != "" {
			thinkingArg = strings.TrimSpace(c.appCfg.ThinkingLevel)
		}
	}
	if c.thinkingSet {
		thinkingArg = c.thinking
	}
	thinking, err := run.ResolveThinkingLevel(thinkingArg)
	if err != nil {
		return nil, err
	}

	policy, hasAllow, err := resolveSDKToolPolicy(&c)
	if err != nil {
		return nil, err
	}

	effectiveCwd := targetDir
	if effectiveCwd == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			if resolvedWd, rErr := resolveWorkingDir(wd); rErr == nil {
				effectiveCwd = resolvedWd
			} else {
				effectiveCwd = wd
			}
		}
	}
	promptCwd := extractEnvironmentWorkingDir(transcript.Header.SystemPrompt)
	cwdChanged := needsFork || c.workingDirSet ||
		(transcript.Header.Cwd != "" && !sameWorkingDir(transcript.Header.Cwd, effectiveCwd)) ||
		(promptCwd != "" && !sameWorkingDir(promptCwd, effectiveCwd))

	sysPromptArg := ""
	preserveSavedPrompt := false
	switch {
	case c.systemPromptSet:
		sysPromptArg = c.systemPrompt
	case transcript.Header.SystemPrompt != "" && !cwdChanged && len(c.appendSystemPrompt) == 0:
		preserveSavedPrompt = true
	case transcript.Header.SystemPrompt != "":
		sysPromptArg = stripEnvironmentSection(transcript.Header.SystemPrompt)
	case c.appCfg != nil && c.appCfg.SystemPrompt != "":
		sysPromptArg = c.appCfg.SystemPrompt
	}

	var disabledPlugins []string
	if c.appCfg != nil {
		disabledPlugins = c.appCfg.DisabledPlugins
	}
	var swarmCfg config.Config
	if c.appCfg != nil {
		swarmCfg = *c.appCfg
	}
	env, err := run.SetupEnvWithDisabledPluginsAndConfig(
		modelArg, baseURLArg, protocolArg, providerArg, apiKeyArg,
		c.noTools, !c.skills, sysPromptArg, c.appendSystemPrompt, c.memory, policy,
		targetDir, disabledPlugins, &swarmCfg,
	)
	if err != nil {
		return nil, err
	}
	providerExplicit := !providerFromSession && strings.TrimSpace(providerArg) != ""
	env.SetSubagentRouting(baseURLArg, protocolArg, providerExplicit)
	cleanupOnError := true
	defer func() {
		if cleanupOnError {
			_ = closeSessionEnv(&env)
		}
	}()
	run.WriteSkillWarnings(os.Stderr, env.SkillWarnings)

	extHooks, extTools, err := resolveExtensions(c.extensions)
	if err != nil {
		return nil, err
	}
	extToolNames := make(map[string]bool, len(extTools))
	for _, et := range extTools {
		extToolNames[strings.ToLower(strings.TrimSpace(et.Name))] = true
	}
	combinedCustomTools := make([]Tool, 0, len(extTools)+len(c.customTools))
	combinedCustomTools = append(combinedCustomTools, extTools...)
	combinedCustomTools = append(combinedCustomTools, c.customTools...)

	allTools, err := adaptCustomTools(combinedCustomTools, env.Tools)
	if err != nil {
		return nil, err
	}
	allPool := buildAllToolsPool(env.AllTools, allTools, c.disallowedTools)
	env.Tools = allTools
	if agenttool.ScheduleFromTools(allPool) == nil {
		env.Schedule = nil
	}

	approvalTools, err := buildApprovalToolsSet(c.approvalToolsSet, c.approvalTools, env.Tools)
	if err != nil {
		return nil, err
	}

	// Defer MissingCwdFork until all option/environment/tool checks succeed so
	// validation errors leave no orphan fork session in store.
	if needsFork {
		forked, err := store.Fork(id, effectiveLeafID, session.ForkOptions{Cwd: targetDir})
		if err != nil {
			return nil, err
		}
		effectiveID = forked.ID
		transcript, err = store.Get(effectiveID)
		if err != nil {
			return nil, err
		}
		res, err = store.ResolveBranch(effectiveID, forked.LeafID)
		if err != nil {
			return nil, err
		}
		effectiveLeafID = res.LeafID
		if err := store.UpdateHeader(effectiveID, func(h *session.Header) error {
			h.SystemPrompt = env.SysPrompt
			return nil
		}); err != nil {
			return nil, err
		}
	}

	creds := provider.NewCredentialStore(nil)
	if apiKeyArg != "" {
		creds.SetOverride(env.ProviderName, apiKeyArg)
	}

	model := provider.ResolvedModelID(env.Provider, env.ProviderName, modelArg)
	modelAlias := modelAliasFor(aliasArg, model)
	if c.modelSet && c.model != "" {
		modelAlias = modelAliasFor(c.model, model)
	}
	activeEntry := resolveActiveModelEntryWithAlias(c.modelEntry, c.appCfg, c.catalog, env.ProviderName, model, modelAlias)
	if activeEntry == nil {
		activeEntry = resumeEntry
	}
	resolved := resolveEffectiveModelSettings(activeEntry, c.appCfg, env.ProviderName, model, thinking, c.contextWindow, c.contextWindowSet)
	contextWindow := resolved.contextWindow
	env.SetSubagentContext(contextWindow, resolved.compaction)
	syncSubagentModelParams(&env, resolved.temperature, resolved.topP, resolved.imageLimits, activeEntry)

	var thinkingOverride agentcore.ThinkingLevel
	if c.thinkingSet {
		thinkingOverride = thinking
	}
	defaultThinkingRaw := ""
	if c.appCfg != nil {
		defaultThinkingRaw = c.appCfg.ThinkingLevel
	}
	defaultThinking, dtErr := run.ResolveThinkingLevel(defaultThinkingRaw)
	if dtErr != nil {
		defaultThinking = thinking
	}

	runCfg := run.NewConfig(
		model, env.ProviderName, thinking, env.Provider, creds,
		run.ToolRegistry(env.Tools), run.RemindersForEnv(env.Tools, env.Memory), env.Schedule,
	)
	runCfg.ContextWindow = contextWindow
	runCfg.Compaction = resolved.compaction
	runCfg.Temperature = resolved.temperature
	runCfg.TopP = resolved.topP
	runCfg.SessionID = effectiveID

	agentSysPrompt := env.SysPrompt
	if preserveSavedPrompt {
		agentSysPrompt = transcript.Header.SystemPrompt
	}

	msgs, entryIDs := intsession.PubEntriesToMessages(res.ContextEntries)
	// Repair any unclosed tool calls or trailing empty aborted assistant
	// placeholders from legacy interrupted sessions in memory without mutating
	// existing on-disk lines. Keep entryIDs and effectiveLeafID strictly aligned
	// with the repaired message list.
	msgs, entryIDs, effectiveLeafID = repairResumedMessages(msgs, entryIDs, effectiveLeafID, time.Now().UnixMilli())
	if env.BashJobs == nil {
		env.BashJobs = run.BashJobStoreFromTools(allPool)
	}
	s := &Session{
		env:    env,
		runCfg: runCfg,
		agentCtx: &agentcore.AgentContext{
			SystemPrompt: agentSysPrompt,
			Messages:     msgs,
			Tools:        env.Tools,
		},
		model:              model,
		modelAlias:         modelAlias,
		baseProv:           env.Provider,
		baseProvName:       env.ProviderName,
		baseEndpointURL:    baseURLArg,
		baseProvExplicit:   providerExplicit,
		providerExplicit:   providerExplicit,
		baseEndpointProto:  protocolArg,
		baseModel:          model,
		baseModelAlias:     modelAlias,
		baseThinking:       thinking,
		baseWindow:         contextWindow,
		creds:              creds,
		defaultBaseURL:     defaultBaseURL,
		defaultProtocol:    defaultProtocol,
		baseURL:            baseURLArg,
		protocol:           protocolArg,
		apiKey:             apiKeyArg,
		contextWindow:      c.contextWindow,
		contextWindowSet:   c.contextWindowSet,
		appCfg:             c.appCfg,
		catalog:            c.catalog,
		explicitModelEntry: cloneModelEntryPtr(c.modelEntry),
		activeModelEntry:   activeEntry,
		activeImageLimits:  resolved.imageLimits,
		thinkingOverride:   thinkingOverride,
		defaultThinking:    defaultThinking,
		store:              store,
		id:                 effectiveID,
		leafID:             effectiveLeafID,
		msgEntryIDs:        entryIDs,
		hooks:              append(append([]Hooks(nil), extHooks...), c.hooks...),
		trustMgr:           c.trustMgr,
		approvalHandler:    c.approvalHandler,
		approvalTools:      approvalTools,
		userInputHandler:   c.userInputHandler,
		userInputTimeout:   c.userInputTimeout,
		allTools:           allPool,
		baseTools:          append([]agentcore.AgentTool(nil), env.Tools...),
		toolPolicy:         policy,
		planMode:           ModeDefault,
		planProfiles:       resolveEffectivePlanProfiles(c.appCfg, c.planProfiles),
		planSessionFactory: c.planSessionFactory,
		goalState:          agenttool.NewGoalState(),
		initCfg:            initCfg,
		extToolNames:       extToolNames,
	}
	modelOverridden := (c.modelSet && c.model != "" && (model != res.ActiveModel || modelAlias != res.ActiveModelAlias)) ||
		(c.providerSet && c.provider != "" && (env.ProviderName != res.ActiveProvider || modelAlias != res.ActiveModelAlias)) ||
		(strings.TrimSpace(c.protocol) != "" && (env.ProviderName != res.ActiveProvider || modelAlias != res.ActiveModelAlias))
	thinkingOverridden := c.thinkingSet && string(thinking) != res.ActiveThinkingLevel

	if resolvedPlan, found := internalplan.ResolveFromPath(res.Path); found {
		s.restorePlanStateLocked(resolvedPlan)
	}
	effectiveResumeMode := s.planMode
	if c.planModeSet {
		effectiveResumeMode = c.planMode
	}
	if effectiveResumeMode == ModePlan {
		effPlan := mergeModelProfile(s.planProfiles.PlanProfile, c.planProfileOverride)
		s.planMu.RLock()
		overModel := s.planMode == ModePlan && s.userOverrodeModelInPlan
		overThink := s.planMode == ModePlan && s.userOverrodeThinkingInPlan
		s.planMu.RUnlock()
		if modelOverridden {
			overModel = true
		}
		if thinkingOverridden {
			overThink = true
		}
		targetM, targetT := effPlan.Model, effPlan.ThinkingLevel
		if overModel {
			targetM = ""
		}
		if overThink {
			targetT = ""
		}
		s.persistMu.Lock()
		profPlan, pErr := s.prepareRuntimeProfileLocked(targetM, targetT)
		if pErr != nil {
			s.persistMu.Unlock()
			return nil, pErr
		}
		s.prePlanSnap = s.capturePrePlanSnapshotLocked()
		s.applyRuntimeProfileLocked(profPlan)
		s.persistMu.Unlock()
	}
	if len(combinedCustomTools) > 0 {
		customNames := make(map[string]bool, len(combinedCustomTools))
		for _, ct := range combinedCustomTools {
			customNames[strings.ToLower(ct.Name)] = true
		}
		s.resumeCustomTools = customNames
	}
	explicitBuiltinOverride := c.noTools || hasAllow || c.toolProfileSet
	if explicitBuiltinOverride {
		s.hasResumeUpperBound = true
		s.resumeToolUpperBound = make(map[string]bool, len(env.Tools))
		for _, t := range env.Tools {
			s.resumeToolUpperBound[strings.ToLower(t.Name())] = true
		}
	} else if res.HasActiveTools {
		s.restoreToolsWithCustomLocked(res.ActiveTools, s.resumeCustomTools)
	}
	s.installHooksAndApproval()
	s.wireSubagentHooks()
	s.wireSchedule(c.sessionReminderMode)
	s.wireAskUserTools(s.allTools...)
	s.wireAskUserTools(s.env.Tools...)
	s.runCfg.OnCompacted = s.handleCompacted

	if modelOverridden || thinkingOverridden {
		now := time.Now().UTC()
		parent := s.leafID
		var overrideEntries []session.Entry
		if modelOverridden {
			mcID := session.NewEntryID()
			overrideEntries = append(overrideEntries, session.Entry{
				ID:        mcID,
				ParentID:  parent,
				Timestamp: now,
				Type:      session.EntryTypeModelChange,
				ModelChange: &session.ModelChangeData{
					Provider:   env.ProviderName,
					Model:      model,
					ModelAlias: modelAlias,
				},
			})
			parent = mcID
		}
		if thinkingOverridden {
			tcID := session.NewEntryID()
			overrideEntries = append(overrideEntries, session.Entry{
				ID:        tcID,
				ParentID:  parent,
				Timestamp: now,
				Type:      session.EntryTypeThinkingLevelChange,
				ThinkingLevelChange: &session.ThinkingLevelChangeData{
					Level: string(thinking),
				},
			})
		}
		appended, err := s.store.Append(s.id, overrideEntries...)
		if err != nil {
			return nil, err
		}
		s.leafID = appended[len(appended)-1].ID
	}
	if c.planModeSet || (s.planMode == ModePlan && (modelOverridden || thinkingOverridden)) {
		s.persistMu.Lock()
		s.planMu.RLock()
		curMode := normalizeCollaborationMode(s.planMode)
		curDraft := s.planDraft
		curStale := s.planDraftStale
		curStructured := s.planDraftStructured
		curOverModel := s.userOverrodeModelInPlan
		curOverThink := s.userOverrodeThinkingInPlan
		s.planMu.RUnlock()
		targetMode := curMode
		if c.planModeSet {
			targetMode = c.planMode
		}
		nextOverModel := curOverModel
		nextOverThink := curOverThink
		if targetMode == ModePlan {
			if curMode != ModePlan {
				nextOverModel = modelOverridden
				nextOverThink = thinkingOverridden
			} else {
				nextOverModel = curOverModel || modelOverridden
				nextOverThink = curOverThink || thinkingOverridden
			}
		} else {
			nextOverModel = false
			nextOverThink = false
		}
		var pErr error
		if curMode != targetMode || nextOverModel != curOverModel || nextOverThink != curOverThink {
			pErr = s.persistPlanStateLocked(internalplan.PersistedState{
				Mode:                 internalplan.Mode(targetMode),
				Draft:                curDraft,
				DraftStale:           curStale,
				DraftStructured:      curStructured,
				UserOverrodeModel:    nextOverModel,
				UserOverrodeThinking: nextOverThink,
			})
			if pErr == nil {
				s.planMu.Lock()
				s.planMode = targetMode
				s.userOverrodeModelInPlan = nextOverModel
				s.userOverrodeThinkingInPlan = nextOverThink
				s.planMu.Unlock()
			}
		}
		s.persistMu.Unlock()
		if pErr != nil {
			return nil, pErr
		}
	}

	cleanupOnError = false
	return s, nil
}

func planResumeCwd(id string, c sessionConfig, recordedCwd string) (string, bool, error) {
	if recordedCwd == "" {
		targetDir, err := resolveWorkingDir(c.workingDir)
		return targetDir, false, err
	}

	info, statErr := os.Stat(recordedCwd)
	if statErr == nil && info.IsDir() {
		if c.workingDir != "" {
			targetDir, err := resolveWorkingDir(c.workingDir)
			return targetDir, false, err
		}
		targetDir, err := resolveWorkingDir(recordedCwd)
		return targetDir, false, err
	}

	cause := statErr
	if cause == nil {
		cause = fmt.Errorf("%q is not a directory", recordedCwd)
	}

	switch c.missingCwdPolicy {
	case session.MissingCwdFail:
		return "", false, &session.MissingCwdError{
			SessionID:   id,
			OriginalCwd: recordedCwd,
			Cause:       cause,
		}
	case session.MissingCwdContinue:
		targetDir, err := resolveWorkingDir(c.workingDir)
		return targetDir, false, err
	case session.MissingCwdFork:
		forkDir := c.workingDir
		if forkDir == "" {
			wd, err := os.Getwd()
			if err != nil {
				return "", false, fmt.Errorf("resolve working directory: %w", err)
			}
			forkDir = wd
		}
		resolvedForkDir, err := resolveWorkingDir(forkDir)
		if err != nil {
			return "", false, err
		}
		return resolvedForkDir, true, nil
	default:
		return "", false, fmt.Errorf("agent: unknown MissingCwdPolicy (%d)", c.missingCwdPolicy)
	}
}

func sameWorkingDir(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	ra, errA := resolveWorkingDir(a)
	if errA != nil {
		ra = filepath.Clean(a)
	}
	rb, errB := resolveWorkingDir(b)
	if errB != nil {
		rb = filepath.Clean(b)
	}
	return ra == rb
}

func extractEnvironmentWorkingDir(prompt string) string {
	const marker = "\n\nEnvironment:\n- Working directory: "
	idx := strings.Index(prompt, marker)
	if idx < 0 {
		return ""
	}
	rest := prompt[idx+len(marker):]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[:nl]
	}
	return strings.TrimSpace(rest)
}

func stripEnvironmentSection(prompt string) string {
	if idx := strings.Index(prompt, "\n\nEnvironment:\n"); idx >= 0 {
		return prompt[:idx]
	}
	return prompt
}

type switchLeafConfig struct {
	withSummary bool
	summarizer  session.BranchSummarizer
}

// SwitchLeafOption configures [Session.SwitchLeaf].
type SwitchLeafOption func(*switchLeafConfig)

// WithBranchSummary enables branch summarization during [Session.SwitchLeaf]:
// abandoned messages between the current leaf and the target branch are
// summarized using the session's active model and appended as an
// [session.EntryTypeBranchSummary] entry under the target leaf.
func WithBranchSummary() SwitchLeafOption {
	return func(c *switchLeafConfig) { c.withSummary = true }
}

// WithBranchSummarizer enables branch summarization during [Session.SwitchLeaf]
// and invokes fn instead of the built-in LLM summarizer.
func WithBranchSummarizer(fn session.BranchSummarizer) SwitchLeafOption {
	return func(c *switchLeafConfig) {
		if fn != nil {
			c.withSummary = true
			c.summarizer = fn
		}
	}
}

// ID returns the persisted session ID, or "" for an in-memory Session created
// without [WithSessionStore].
func (s *Session) ID() string { return s.id }

// LeafID returns the active tree leaf entry ID, or "" when running purely in
// memory or before any entry has been persisted.
func (s *Session) LeafID() string {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	return s.leafID
}

type branchConfigPlan struct {
	nextProv         provider.Provider
	nextProvName     string
	providerExplicit bool
	nextBaseURL      string
	nextProtocol     string
	nextModel        string
	nextModelAlias   string
	nextWindow       int
	resolvedThinking agentcore.ThinkingLevel
	configChanged    bool
}

func (s *Session) planBranchConfig(targetModel, targetModelAlias, targetProvider, targetThinking string) (branchConfigPlan, error) {
	resolvedThinking, err := run.ResolveThinkingLevel(targetThinking)
	if err != nil {
		return branchConfigPlan{}, err
	}
	configChanged := resolvedThinking != s.runCfg.ThinkingLevel

	nextProv := s.env.Provider
	nextProvName := s.env.ProviderName
	effectiveModel := s.model
	effectiveAlias := s.modelAlias
	if targetModel != "" {
		effectiveModel = targetModel
		effectiveAlias = modelAliasFor(targetModelAlias, targetModel)
	}

	branchEntry := resolveRoutingEntryWithAlias(s.explicitModelEntry, s.appCfg, s.catalog, targetProvider, effectiveModel, effectiveAlias)
	nextBaseURL := s.defaultBaseURL
	nextProtocol := s.defaultProtocol
	hasCustomBranchEndpoint := false
	resolveProv := targetProvider
	if branchEntry != nil {
		entryProv, entryBaseURL, entryProtocol := cli.EffectiveEntryRouting(*branchEntry, s.defaultBaseURL, s.defaultProtocol, os.Getenv)
		nextBaseURL = entryBaseURL
		nextProtocol = entryProtocol
		if entryProv != "" && resolveProv == "" {
			resolveProv = entryProv
		}
		if strings.TrimSpace(branchEntry.BaseURL) != "" {
			hasCustomBranchEndpoint = true
		}
	}

	leavingCustomEndpoint := s.activeModelEntry != nil && strings.TrimSpace(s.activeModelEntry.BaseURL) != "" &&
		!hasCustomBranchEndpoint && (effectiveModel != s.model || effectiveAlias != s.modelAlias)
	resolveModelWithProvider := false
	needProviderRebuild := (resolveProv != "" && resolveProv != s.env.ProviderName) ||
		nextBaseURL != s.baseURL || nextProtocol != s.protocol || leavingCustomEndpoint
	if needProviderRebuild {
		if s.baseProv != nil && resolveProv == s.baseProvName &&
			nextBaseURL == s.baseEndpointURL && nextProtocol == s.baseEndpointProto {
			nextProv = s.baseProv
			nextProvName = s.baseProvName
		} else {
			var (
				p     provider.Provider
				pName string
				pErr  error
			)
			if resolveProv != "" {
				if _, ok := provider.LookupProviderSpec(resolveProv); ok {
					namedBaseURL, namedProtocol := nextBaseURL, nextProtocol
					if branchEntry == nil && resolveProv != s.baseProvName {
						namedBaseURL, namedProtocol = "", ""
					}
					p, pName, pErr = provider.ResolveNamedProvider(resolveProv, effectiveModel, namedBaseURL, namedProtocol, os.Getenv)
					nextBaseURL, nextProtocol = namedBaseURL, namedProtocol
				} else {
					p, pName, pErr = provider.ResolveProvider(effectiveModel, nextBaseURL, nextProtocol, resolveProv, os.Getenv)
				}
			} else {
				p, pName, pErr = provider.ResolveProvider(effectiveModel, nextBaseURL, nextProtocol, "", os.Getenv)
			}
			if pErr != nil {
				return branchConfigPlan{}, pErr
			}
			nextProv = p
			nextProvName = pName
			resolveModelWithProvider = true
		}
		configChanged = true
	}

	nextModel := effectiveModel
	if resolveModelWithProvider {
		nextModel = provider.ResolvedModelID(nextProv, nextProvName, effectiveModel)
	}
	nextModelAlias := modelAliasFor(effectiveAlias, nextModel)
	if nextModel != s.model || nextModelAlias != s.modelAlias || nextProvName != s.env.ProviderName || nextBaseURL != s.baseURL || nextProtocol != s.protocol {
		configChanged = true
	}

	nextWindow := s.contextWindow
	if !s.contextWindowSet {
		nextWindow = cli.ResolveContextWindow(0, 0, nextProvName, nextModel, 0)
	}
	if nextWindow != s.runCfg.ContextWindow {
		configChanged = true
	}

	// Transcript providers describe resolved bindings, not user overrides.
	explicit := branchEntry != nil && branchEntry.Provider != "" && strings.EqualFold(branchEntry.Provider, nextProvName)
	if nextModel == s.baseModel && nextModelAlias == s.baseModelAlias && nextProvName == s.baseProvName {
		explicit = s.baseProvExplicit
	} else if nextModel == s.model && nextModelAlias == s.modelAlias && nextProvName == s.env.ProviderName {
		explicit = s.providerExplicit
	}
	return branchConfigPlan{
		providerExplicit: explicit,
		nextProv:         nextProv,
		nextProvName:     nextProvName,
		nextBaseURL:      nextBaseURL,
		nextProtocol:     nextProtocol,
		nextModel:        nextModel,
		nextModelAlias:   nextModelAlias,
		nextWindow:       nextWindow,
		resolvedThinking: resolvedThinking,
		configChanged:    configChanged || explicit != s.providerExplicit,
	}, nil
}

func (s *Session) applyBranchConfig(plan branchConfigPlan) {
	if !plan.configChanged {
		return
	}
	s.baseURL = plan.nextBaseURL
	s.protocol = plan.nextProtocol
	s.providerExplicit = plan.providerExplicit
	if plan.nextProv != nil && (plan.nextProvName != s.env.ProviderName || plan.nextProv != s.env.Provider) {
		if s.apiKey != "" && s.creds != nil && plan.nextProvName == s.baseProvName {
			s.creds.SetOverride(plan.nextProvName, s.apiKey)
		}
		s.env.Provider = plan.nextProv
		s.env.ProviderName = plan.nextProvName
		s.runCfg.Provider = plan.nextProvName
		s.runCfg.Stream = provider.StreamFnFromProvider(plan.nextProv)
	}
	if plan.nextModel != "" && plan.nextModel != s.model {
		s.model = plan.nextModel
		s.runCfg.Model = plan.nextModel
	}
	s.modelAlias = plan.nextModelAlias
	if plan.nextWindow != s.runCfg.ContextWindow {
		s.runCfg.ContextWindow = plan.nextWindow
	}
	if plan.resolvedThinking != s.runCfg.ThinkingLevel {
		s.runCfg.ThinkingLevel = plan.resolvedThinking
	}
	if s.catalog != nil || s.appCfg != nil || s.activeModelEntry != nil || s.explicitModelEntry != nil {
		entry := resolveActiveModelEntryWithAlias(s.explicitModelEntry, s.appCfg, s.catalog, s.env.ProviderName, s.model, s.modelAlias)
		if entry == nil && s.activeModelEntry != nil {
			activeID := strings.TrimSpace(s.activeModelEntry.ID)
			if activeID == strings.TrimSpace(s.model) || (s.modelAlias != "" && activeID == strings.TrimSpace(s.modelAlias)) {
				entry = cloneModelEntry(*s.activeModelEntry)
			}
		}
		resolved := resolveEffectiveModelSettings(entry, s.appCfg, s.env.ProviderName, s.model, s.runCfg.ThinkingLevel, s.contextWindow, s.contextWindowSet)
		s.activeModelEntry = entry
		s.activeImageLimits = resolved.imageLimits
		s.runCfg.ContextWindow = resolved.contextWindow
		s.runCfg.Compaction = resolved.compaction
		s.runCfg.Temperature = resolved.temperature
		s.runCfg.TopP = resolved.topP
	}
	s.env.SetSubagentRuntime(s.model, s.env.ProviderName, s.env.Provider, s.creds, s.runCfg.ContextWindow, s.runCfg.Compaction, run.SubagentRoute{BaseURL: s.baseURL, Protocol: s.protocol, ProviderExplicit: s.providerExplicit})
	s.env.SetSubagentThinkingLevel(s.runCfg.ThinkingLevel)
	syncSubagentModelParams(&s.env, s.runCfg.Temperature, s.runCfg.TopP, s.activeImageLimits, s.activeModelEntry)
}

func (s *Session) wireSubagentHooks() {
	s.env.SetSubagentWorkingDir(s.env.Cwd)
	s.env.SetSubagentThinkingLevel(s.runCfg.ThinkingLevel)
	s.env.SetSubagentUsageHook(func(runCtx context.Context, toolCallID, description string, u runtime.SubAgentUsage, runErr error) {
		if u.IsZero() {
			return
		}
		status := "completed"
		if runErr != nil {
			if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) || (runCtx != nil && runCtx.Err() != nil) || strings.Contains(strings.ToLower(runErr.Error()), "aborted") {
				status = "aborted"
			} else {
				status = "error"
			}
		}
		if err := s.appendUsage(UsageRecord{
			Source:           "subagent",
			Provider:         u.Provider,
			Model:            u.Model,
			InputTokens:      u.InputTokens,
			OutputTokens:     u.OutputTokens,
			CacheReadTokens:  u.CacheReadTokens,
			CacheWriteTokens: u.CacheWriteTokens,
			EstimatedCostUSD: u.EstimatedCostUSD,
			Metadata: map[string]any{
				"toolCallId":  toolCallID,
				"description": description,
				"turns":       u.Turns,
				"status":      status,
				"workingDir":  s.WorkingDir(),
			},
		}, true); err != nil && !errors.Is(err, ErrSessionClosed) {
			s.emitEvent(ErrorEvent{
				TurnID:      s.currentTurnID(),
				Code:        "subagent_usage_persist_failed",
				Message:     err.Error(),
				Recoverable: true,
			})
		}
	})
}

// SwitchLeaf moves the active conversation branch to entryID (empty string
// switches to an empty root context). By default the switch is purely in-memory
// without writing to the store; pass [WithBranchSummary] or
// [WithBranchSummarizer] to persist a summary of abandoned branch entries onto
// the target branch.
func (s *Session) SwitchLeaf(ctx context.Context, entryID string, opts ...SwitchLeafOption) error {
	release, err := s.acquireIdleOp()
	if err != nil {
		return err
	}
	defer release()

	if s.store == nil {
		return errors.New("agent: SwitchLeaf requires a session store")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	var cfg switchLeafConfig
	for _, o := range opts {
		o(&cfg)
	}

	var (
		targetMsgs     agentcore.MessageList
		targetIDs      []string
		plan           branchConfigPlan
		targetTools    []string
		hasTargetTools bool
		targetPlan     = internalplan.PersistedState{Mode: internalplan.ModeDefault}
	)
	if entryID != "" {
		res, err := s.store.ResolveBranch(s.id, entryID)
		if err != nil {
			return err
		}
		targetMsgs, targetIDs = intsession.PubEntriesToMessages(res.ContextEntries)
		plan, err = s.planBranchConfig(res.ActiveModel, res.ActiveModelAlias, res.ActiveProvider, res.ActiveThinkingLevel)
		if err != nil {
			return err
		}
		targetTools = res.ActiveTools
		hasTargetTools = res.HasActiveTools
		if resolvedPlan, found := internalplan.ResolveFromPath(res.Path); found {
			targetPlan = resolvedPlan
		}
	} else {
		tr, err := s.store.Get(s.id)
		if err != nil {
			return err
		}
		plan, err = s.planBranchConfig(tr.Header.Model, tr.Header.ModelAlias, tr.Header.Provider, tr.Header.ThinkingLevel)
		if err != nil {
			return err
		}
		if tr.Header.ActiveTools != nil || tr.Header.HasActiveTools {
			targetTools = tr.Header.ActiveTools
			hasTargetTools = true
		}
	}

	newLeafID := entryID
	if cfg.withSummary {
		// Use the same source branch even if usage is appended while
		// the summarizer runs outside the lock.
		s.persistMu.Lock()
		fromID := s.leafID
		tr, err := s.store.Get(s.id)
		s.persistMu.Unlock()
		if err != nil {
			return err
		}
		abandoned := session.CollectAbandonedBranch(tr.Entries, fromID, entryID)
		if len(abandoned) > 0 {
			var (
				summary string
				usage   *agentcore.Usage
			)
			if cfg.summarizer != nil {
				summary, err = cfg.summarizer(ctx, abandoned)
				if err != nil {
					return err
				}
			} else {
				abandonedMsgs, _ := intsession.PubEntriesToMessages(abandoned)
				if len(abandonedMsgs) > 0 {
					sumModel := provider.Model{
						Provider:      s.env.ProviderName,
						ID:            s.model,
						ContextWindow: s.runCfg.ContextWindow,
					}
					key, oauth := provider.StreamKey(ctx, s.env.ProviderName, s.runCfg.APIKey, s.runCfg.GetAPIKey)
					reserveTokens := s.runCfg.Compaction.ReserveTokens
					if reserveTokens <= 0 {
						reserveTokens = compaction.DefaultCompactionSettings.ReserveTokens
					}
					scfg := provider.StreamConfig{APIKey: key, OAuth: oauth, ThinkingLevel: s.runCfg.ThinkingLevel}
					summary, usage, err = compaction.GenerateSummaryWithUsage(
						ctx, cli.WithOutputSettings(s.runCfg.Stream, s.activeModelEntry), sumModel, abandonedMsgs, reserveTokens, "", scfg,
					)
					if err != nil {
						return err
					}
				}
			}
			if summary != "" {
				ts := time.Now().UTC()
				parent := newLeafID
				var toAppend []session.Entry
				if usage != nil && (usage.InputTokens > 0 || usage.OutputTokens > 0) {
					usageID := session.NewEntryID()
					toAppend = append(toAppend, session.Entry{
						ID:        usageID,
						ParentID:  parent,
						Timestamp: ts,
						Type:      session.EntryTypeUsage,
						Usage: &session.UsageEntryData{
							Source:       "branch_summary",
							Provider:     s.env.ProviderName,
							Model:        s.model,
							InputTokens:  usage.InputTokens,
							OutputTokens: usage.OutputTokens,
						},
					})
					parent = usageID
				}
				bsID := session.NewEntryID()
				toAppend = append(toAppend, session.Entry{
					ID:        bsID,
					ParentID:  parent,
					Timestamp: ts,
					Type:      session.EntryTypeBranchSummary,
					BranchSummary: &session.BranchSummaryData{
						FromID:  fromID,
						Summary: summary,
					},
				})
				appended, err := s.store.Append(s.id, toAppend...)
				if err != nil {
					return err
				}
				newLeafID = appended[len(appended)-1].ID
				targetMsgs = append(targetMsgs, intsession.BranchSummaryMessage(summary, ts.UnixMilli()))
				targetIDs = append(targetIDs, newLeafID)
			}
		}
	}

	s.persistMu.Lock()
	var (
		branchProfPlan     *runtimeProfilePlan
		branchModelChanged bool
		branchModelEv      ModelConfigChangedEvent
	)
	if targetPlan.Mode == internalplan.ModePlan {
		targetM, targetT := s.planProfiles.PlanProfile.Model, s.planProfiles.PlanProfile.ThinkingLevel
		if targetPlan.UserOverrodeModel {
			targetM = ""
		}
		if targetPlan.UserOverrodeThinking {
			targetT = ""
		}
		var pErr error
		branchProfPlan, pErr = s.prepareRuntimeProfileLocked(targetM, targetT)
		if pErr != nil {
			s.persistMu.Unlock()
			return pErr
		}
	}
	s.applyBranchConfig(plan)
	if hasTargetTools {
		if s.hasResumeUpperBound {
			bounded := make([]string, 0, len(targetTools))
			for _, name := range targetTools {
				if s.resumeToolUpperBound[strings.ToLower(strings.TrimSpace(name))] {
					bounded = append(bounded, name)
				}
			}
			targetTools = bounded
		}
		s.restoreToolsWithCustomLocked(targetTools, s.resumeCustomTools)
	}
	s.agentCtx.Messages = targetMsgs
	s.msgEntryIDs = targetIDs
	s.leafID = newLeafID
	s.pendingRootTools = false
	planDelta := s.restorePlanStateLocked(targetPlan)
	s.prePlanSnap = prePlanSnapshot{}
	if planDelta.newMode == ModePlan && branchProfPlan != nil {
		s.prePlanSnap = s.capturePrePlanSnapshotLocked()
		branchModelChanged, branchModelEv = s.applyRuntimeProfileLocked(branchProfPlan)
		branchModelEv.Reason = "branch_switch"
	}
	s.persistMu.Unlock()
	s.emitPlanStateDelta(planDelta)
	if branchModelChanged {
		s.emitEvent(branchModelEv)
	}
	return nil
}

// resolveSDKToolPolicy combines WithToolProfile / appCfg.ToolProfile with
// WithTools / WithDisallowedTools. An explicit allowedTools list overrides the
// profile allowlist; disallowedTools always applies on top (fail-closed).
func resolveSDKToolPolicy(c *sessionConfig) (run.ToolPolicy, bool, error) {
	profile := c.toolProfile
	if !c.toolProfileSet && c.appCfg != nil && strings.TrimSpace(c.appCfg.ToolProfile) != "" {
		profile = c.appCfg.ToolProfile
	}
	profileAllow, err := run.ResolveToolProfile(profile)
	if err != nil {
		return run.ToolPolicy{}, false, err
	}
	allow := profileAllow
	fromProfile := len(profileAllow) > 0
	if len(c.allowedTools) > 0 {
		allow = c.allowedTools
		fromProfile = false
	}
	pol := run.NewToolPolicy(allow, c.disallowedTools)
	pol.FromProfile = fromProfile
	return pol, len(allow) > 0, nil
}

// resolveWorkingDir validates an explicit WithWorkingDir value: the path must
// exist and be a directory, and is returned as the canonical physical path
// (absolute, symlinks resolved) so tool roots and the system prompt agree with
// what the OS reports — os.Getwd, the source of the CLI's root, resolves
// symlinks, and resolveWithin compares physical forms. An empty value means
// "process working directory" and passes through untouched.
func resolveWorkingDir(dir string) (string, error) {
	if dir == "" {
		return "", nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve working directory %q: %w", dir, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("working directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("working directory %q is not a directory", dir)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return abs, nil
}

func structuredStreamHandler(onEvent func(Event)) runtime.StreamHandler {
	if onEvent == nil {
		return runtime.StreamHandler{}
	}
	mapper := &eventMapper{emit: onEvent}
	return runtime.StreamHandler{OnEvent: mapper.handle}
}

// Prompt sends one user message, runs the agent loop to completion (executing
// any tool calls the model makes along the way), and returns the assistant's
// final text. The exchange is appended to the session history so later prompts
// have this context.
func (s *Session) Prompt(ctx context.Context, prompt string) (string, error) {
	return s.Stream(ctx, prompt, nil)
}

// Stream is Prompt with incremental output: onText, if non-nil, is called with
// each chunk of assistant text as it arrives, and the complete final text is
// also returned. Tool calls still run automatically between text chunks. A nil
// onText makes Stream behave exactly like Prompt.
func (s *Session) Stream(ctx context.Context, prompt string, onText func(string)) (string, error) {
	return s.runContent(ctx, agentcore.ContentList{agentcore.NewTextContent(prompt)}, runtime.StreamHandler{OnText: onText}, nil)
}

// StreamEvents is Prompt with stable structured events. onEvent, if non-nil,
// receives v2 lifecycle, message/thinking delta, tool execution, queue,
// approval, compaction, usage, and settled events in agent-loop order. The
// complete final assistant text is also returned. A nil onEvent behaves
// exactly like Prompt.
func (s *Session) StreamEvents(ctx context.Context, prompt string, onEvent func(Event)) (string, error) {
	return s.runContent(ctx, agentcore.ContentList{agentcore.NewTextContent(prompt)}, runtime.StreamHandler{}, onEvent)
}

// StreamContent is StreamEvents with structured multi-modal user input (text
// and base64 images). Shares the same state-machine, concurrency, and
// persistence guarantees as Prompt/Stream/StreamEvents.
func (s *Session) StreamContent(ctx context.Context, parts []ContentPart, onEvent func(Event)) (string, error) {
	content, err := validateUserParts(parts)
	if err != nil {
		return "", err
	}
	return s.runContent(ctx, content, runtime.StreamHandler{}, onEvent)
}

func (s *Session) acquireRun(ctx context.Context) (context.Context, context.CancelFunc, error) {
	s.stateMu.Lock()
	if s.state == stateClosed || s.closing {
		s.stateMu.Unlock()
		return nil, nil, ErrSessionClosed
	}
	if s.state != stateIdle || s.opBusy {
		s.stateMu.Unlock()
		return nil, nil, ErrSessionBusy
	}
	runCtx, runCancel := context.WithCancel(ctx)
	idleCh := make(chan struct{})
	s.state = stateRunning
	s.queueOpen = true
	s.runCancel = runCancel
	s.idleCh = idleCh
	s.steerQueue = nil
	s.followUpQueue = nil
	s.stateMu.Unlock()
	return runCtx, runCancel, nil
}

func (s *Session) runContent(ctx context.Context, content agentcore.ContentList, handler runtime.StreamHandler, onEvent func(Event)) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, runCancel, err := s.acquireRun(ctx)
	if err != nil {
		return "", err
	}
	return s.runContentAcquired(ctx, runCtx, runCancel, content, handler, onEvent, false)
}

func (s *Session) runContentAcquired(ctx, runCtx context.Context, runCancel context.CancelFunc, content agentcore.ContentList, handler runtime.StreamHandler, onEvent func(Event), skipAppendUser bool) (string, error) {
	s.setRunEventListener(onEvent)
	s.setCurrentTurnID("")

	isPlanRun := s.isPlanMode()
	isGoalRun := !isPlanRun && s.goalState != nil && s.goalState.Snapshot().Status == agenttool.GoalActive
	var (
		runToolsCleaned       bool
		origCtxTools          []agentcore.AgentTool
		planTools             []agentcore.AgentTool
		planReg               *agenttool.ToolRegistry
		goalReg               *agenttool.ToolRegistry
		submitPlanEnabled     bool
		prevDraft             string
		prevDraftStale        bool
		prevDraftStructured   bool
		planStateMu           sync.Mutex
		planSubmittedViaTool  bool
		planRunDrafted        bool
		capturedDraft         string
		capturedToolCallID    string
		capturedStructured    bool
		lastTurnStopReason    string
		goalEvidence          []string
		goalEvidenceMu        sync.Mutex
		goalTerminalEventNeed bool
	)
	if isPlanRun {
		s.persistMu.Lock()
		baseTools := append([]agentcore.AgentTool(nil), s.env.Tools...)
		s.persistMu.Unlock()

		s.planMu.Lock()
		prevDraft = s.planDraft
		prevDraftStale = s.planDraftStale
		prevDraftStructured = s.planDraftStructured
		s.planRunning = true
		s.planMu.Unlock()

		planTools, planReg = internalplan.FilterReadOnlyTools(baseTools, func() []agentcore.AgentTool {
			return run.PlanModeFallbackToolsForPolicy(s.env.Cwd, s.toolPolicy)
		})
		s.wireAskUserTools(planTools...)
		if len(planTools) > 0 {
			submitPlanEnabled = true
			submitTool := &internalplan.SubmitPlanTool{
				OnSubmit: func(toolCallID, planText, _ string) error {
					planStateMu.Lock()
					planSubmittedViaTool = true
					planRunDrafted = true
					capturedDraft = planText
					capturedToolCallID = toolCallID
					capturedStructured = true
					planStateMu.Unlock()
					return nil
				},
			}
			planTools = append(planTools, submitTool)
			_ = planReg.Register(submitTool)
		}
		origCtxTools = s.agentCtx.Tools
		s.agentCtx.Tools = planTools
		s.activeBatchReg.Store(planReg)
	} else if isGoalRun {
		s.persistMu.Lock()
		baseTools := append([]agentcore.AgentTool(nil), s.env.Tools...)
		s.persistMu.Unlock()

		goalReg = agenttool.NewToolRegistry()
		goalTools := make([]agentcore.AgentTool, 0, len(baseTools)+2)
		for _, t := range baseTools {
			if t.Name() == "goal_complete" || t.Name() == "goal_blocked" {
				continue
			}
			goalTools = append(goalTools, t)
			_ = goalReg.Register(t)
		}
		verify := func(quote string) bool {
			if utf8.RuneCountInString(quote) < 4 || len(s.agentCtx.Messages) == 0 {
				return false
			}
			current, ok := s.agentCtx.Messages[len(s.agentCtx.Messages)-1].(agentcore.AssistantMessage)
			if !ok || len(current.ToolCalls()) != 1 {
				return false
			}
			goalEvidenceMu.Lock()
			evCopy := append([]string(nil), goalEvidence...)
			goalEvidenceMu.Unlock()
			for _, result := range evCopy {
				if strings.Contains(result, quote) {
					return true
				}
			}
			return false
		}
		completeTool := &agenttool.GoalCompleteTool{State: s.goalState, Verify: verify}
		blockedTool := &agenttool.GoalBlockedTool{State: s.goalState}
		goalTools = append(goalTools, completeTool, blockedTool)
		_ = goalReg.Register(completeTool)
		_ = goalReg.Register(blockedTool)

		origCtxTools = s.agentCtx.Tools
		s.agentCtx.Tools = goalTools
		s.activeBatchReg.Store(goalReg)
	}
	cleanupPlanRun := func() {
		if (!isPlanRun && !isGoalRun) || runToolsCleaned {
			return
		}
		runToolsCleaned = true
		s.agentCtx.Tools = origCtxTools
		s.activeBatchReg.Store(nil)
		if isPlanRun {
			s.planMu.Lock()
			s.planRunning = false
			s.planMu.Unlock()
		}
	}

	mapper := &eventMapper{
		emit:          s.emitEvent,
		contextWindow: s.runCfg.ContextWindow,
		onTurnChange:  s.setCurrentTurnID,
		ctxErr:        runCtx.Err,
	}
	prevOnEvent := handler.OnEvent
	handler.OnEvent = func(ev agentcore.AgentEvent) {
		if prevOnEvent != nil {
			prevOnEvent(ev)
		}
		mapper.handle(ev)
	}

	settled := false
	settle := func(reason, errMsg, finalText string) {
		if settled {
			return
		}
		settled = true
		cleanupPlanRun()
		runCancel()

		// Detach per-run state (turnID and per-call onEvent) BEFORE releasing
		// the session to Idle so a new run started immediately after WaitForIdle
		// or IsRunning()==false can never have its state clobbered.
		s.setCurrentTurnID("")
		detachedRunFn := s.takeRunEventListener()

		s.stateMu.Lock()
		s.queueOpen = false
		s.runCancel = nil
		clearedSteer := len(s.steerQueue) > 0
		clearedFollow := len(s.followUpQueue) > 0
		s.steerQueue = nil
		s.followUpQueue = nil
		if s.state != stateClosed {
			s.state = stateIdle
		}
		ch := s.idleCh
		s.idleCh = nil
		// Hold idleOps until final events are delivered and idleCh is closed so
		// Close() never transitions to stateClosed before AgentSettledEvent emits.
		s.idleOps.Add(1)
		s.stateMu.Unlock()

		if clearedSteer {
			s.emitEventWithListener(detachedRunFn, QueueUpdateEvent{Kind: "steer", Action: "cleared"})
		}
		if clearedFollow {
			s.emitEventWithListener(detachedRunFn, QueueUpdateEvent{Kind: "follow_up", Action: "cleared"})
		}
		if reason == "" {
			reason = "error"
		}
		s.emitEventWithListener(detachedRunFn, AgentSettledEvent{
			TurnCount: mapper.turnSeq,
			Reason:    reason,
			Error:     errMsg,
			FinalText: finalText,
			Usage:     mapper.totalUsage,
		})
		if ch != nil {
			close(ch)
		}
		s.idleOps.Done()
	}
	defer func() {
		if !settled {
			settle("error", "run aborted abnormally", "")
		}
	}()

	appendSysPrompt, err := s.runBeforeAgentStartHooks(runCtx, content)
	if err != nil {
		settle("error", err.Error(), "")
		return "", err
	}

	s.persistMu.Lock()
	s.persistErr = nil
	if !skipAppendUser {
		// The loop expects the initiating user message already appended; it then
		// mutates agentCtx.Messages in place (assistant + tool results), which is
		// what carries the conversation forward across calls.
		s.agentCtx.Messages = append(s.agentCtx.Messages, agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   content,
			Timestamp: time.Now().UnixMilli(),
		})
		if s.store != nil && len(s.agentCtx.Messages) > len(s.msgEntryIDs) {
			if err := s.persistMessagesLocked(s.agentCtx.Messages[len(s.msgEntryIDs):]); err != nil {
				s.agentCtx.Messages = s.agentCtx.Messages[:len(s.msgEntryIDs)]
				s.persistMu.Unlock()
				settle("error", err.Error(), "")
				return "", err
			}
		}
	}
	activeProvider := s.env.ProviderName
	activeModel := s.model
	activeImageLimits := cloneImageLimits(s.activeImageLimits)
	activeEntry := s.activeModelEntry
	s.persistMu.Unlock()

	runCfg := s.runCfg
	runCfg.Stream = cli.WithOutputSettings(wrapStreamWithImageLimits(runCfg.Stream, activeImageLimits), activeEntry)
	baseTransformLLM := s.runCfg.TransformLLMContext
	runCfg.TransformLLMContext = func(c context.Context, sysPrompt string, msgs agentcore.MessageList) (string, agentcore.MessageList) {
		// Clean Model Switching: strip thinking blocks from messages produced
		// by a different (provider, model) without mutating persisted history.
		msgs = sanitizeCrossModelThinking(msgs, activeProvider, activeModel)
		if baseTransformLLM != nil {
			sysPrompt, msgs = baseTransformLLM(c, sysPrompt, msgs)
		}
		if appendSysPrompt != "" {
			if sysPrompt != "" {
				sysPrompt = sysPrompt + "\n\n" + appendSysPrompt
			} else {
				sysPrompt = appendSysPrompt
			}
		}
		if s.hasOnContextHooks() {
			sysPrompt, msgs = s.runOnContextHooks(c, sysPrompt, msgs)
		}
		return sysPrompt, msgs
	}
	runCfg.GetSteeringMessages = s.drainSteerMessages
	if isPlanRun {
		runCfg.Batch.Registry = planReg
		runCfg.Reminders = runCfg.Reminders.WithoutToolReminders()
		runCfg.GetFollowUpMessages = nil
		prevTransform := runCfg.TransformContext
		runCfg.TransformContext = func(c context.Context, msgs agentcore.MessageList) agentcore.MessageList {
			if prevTransform != nil {
				msgs = prevTransform(c, msgs)
			}
			return append(msgs, agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   agentcore.ContentList{agentcore.NewTextContent(runtime.WrapSystemReminder(internalplan.ReadOnlyInstructionForTools(planTools)))},
			})
		}
		prevOnTurnEnd := runCfg.OnTurnEnd
		runCfg.OnTurnEnd = func(turn agentcore.TurnEndEvent) {
			if prevOnTurnEnd != nil {
				prevOnTurnEnd(turn)
			}
			planStateMu.Lock()
			if turn.Message.StopReason != "" {
				lastTurnStopReason = turn.Message.StopReason
			}
			keepStructured := submitPlanEnabled && prevDraftStructured && prevDraft != ""
			shouldFallback := !planSubmittedViaTool && !keepStructured
			planStateMu.Unlock()
			if shouldFallback {
				if draft, ok := internalplan.ExtractTurnDraft(turn); ok {
					planStateMu.Lock()
					capturedDraft = draft
					capturedToolCallID = ""
					capturedStructured = false
					planRunDrafted = true
					planStateMu.Unlock()
				}
			}
		}
		prevStop := runCfg.ShouldStopAfterTurn
		runCfg.ShouldStopAfterTurn = func(c context.Context, ac *agentcore.AgentContext) bool {
			planStateMu.Lock()
			submitted := planSubmittedViaTool
			planStateMu.Unlock()
			return submitted || (prevStop != nil && prevStop(c, ac))
		}
	} else if isGoalRun {
		runCfg.Batch.Registry = goalReg
		goalObj := s.goalState.Snapshot().Objective
		prevTransform := runCfg.TransformContext
		runCfg.TransformContext = func(c context.Context, msgs agentcore.MessageList) agentcore.MessageList {
			if prevTransform != nil {
				msgs = prevTransform(c, msgs)
			}
			return append(msgs, agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   agentcore.ContentList{agentcore.NewTextContent(runtime.WrapSystemReminder(internalplan.GoalSystemInstruction(goalObj)))},
			})
		}
		prevOnTurnEnd := runCfg.OnTurnEnd
		runCfg.OnTurnEnd = func(turn agentcore.TurnEndEvent) {
			if prevOnTurnEnd != nil {
				prevOnTurnEnd(turn)
			}
			tokens, _ := internalplan.GoalTurnActivity([]agentcore.AgentMessage{turn.Message})
			ev := internalplan.VerificationOutput(turn.ToolResults)
			goalEvidenceMu.Lock()
			goalEvidence = ev
			goalEvidenceMu.Unlock()
			s.goalState.RecordIteration(tokens, len(turn.ToolResults) > 0 && !internalplan.OnlyErrors(turn.ToolResults))
			if cont, status := internalplan.GoalFollowUpDecision(s.goalState.Snapshot()); !cont && status != agenttool.GoalIdle {
				s.goalState.StopActive(status)
			}
		}
		prevStop := runCfg.ShouldStopAfterTurn
		runCfg.ShouldStopAfterTurn = func(c context.Context, ac *agentcore.AgentContext) bool {
			return s.goalState.Snapshot().Status != agenttool.GoalActive || (prevStop != nil && prevStop(c, ac))
		}
		baseFollowUp := s.runCfg.GetFollowUpMessages
		runCfg.GetFollowUpMessages = func(c context.Context, agentCtx *agentcore.AgentContext) []agentcore.AgentMessage {
			if c.Err() != nil || s.goalState.Snapshot().Status != agenttool.GoalActive {
				return nil
			}
			if msgs := s.drainFollowUpMessages(c, agentCtx, false); len(msgs) > 0 {
				return msgs
			}
			if baseFollowUp != nil {
				if msgs := baseFollowUp(c, agentCtx); len(msgs) > 0 {
					return msgs
				}
			}
			// Keep queueOpen=true across synthetic goal continuations so Steer/FollowUp
			// remain usable until the run actually settles.
			return []agentcore.AgentMessage{agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   agentcore.ContentList{agentcore.NewTextContent(internalplan.GoalContinuationPrompt)},
			}}
		}
	} else {
		baseFollowUp := s.runCfg.GetFollowUpMessages
		runCfg.GetFollowUpMessages = func(c context.Context, agentCtx *agentcore.AgentContext) []agentcore.AgentMessage {
			if msgs := s.drainFollowUpMessages(c, agentCtx, false); len(msgs) > 0 {
				return msgs
			}
			if baseFollowUp != nil {
				if msgs := baseFollowUp(c, agentCtx); len(msgs) > 0 {
					return msgs
				}
			}
			return s.drainFollowUpMessages(c, agentCtx, true)
		}
	}
	runCfg.OnMessagesAppended = s.handleMessagesAppended

	stream := runtime.StartRun(runCtx, s.agentCtx, runCfg)
	final, runErr := runtime.DrainStream(runCtx, stream, handler)

	if runErr == nil {
		switch {
		case ctx.Err() != nil:
			runErr = ctx.Err()
		case runCtx.Err() != nil:
			runErr = runCtx.Err()
		case final != nil && final.StopReason == agentcore.StopReasonAborted:
			runErr = context.Canceled
		case final != nil && final.StopReason == agentcore.StopReasonError:
			msg := strings.TrimSpace(final.ErrorMessage)
			if msg == "" {
				msg = "provider error"
			}
			runErr = errors.New(msg)
		}
	}

	// Restore per-run Plan overrides before persistence/settling so callbacks
	// and subsequent runs always see the persistent tool set.
	cleanupPlanRun()

	// Authoritative idempotent repair before final persistence so interrupted
	// tool calls always have matching error ToolResultMessages on disk and in
	// memory, using a non-canceled lifecycle.
	s.agentCtx.Messages = agentcore.RepairUnclosedToolCalls(s.agentCtx.Messages, time.Now().UnixMilli())

	var pendingDraftEvent *PlanDraftUpdatedEvent
	s.persistMu.Lock()
	if s.store != nil && s.persistErr == nil && len(s.agentCtx.Messages) > len(s.msgEntryIDs) {
		if err := s.persistMessagesLocked(s.agentCtx.Messages[len(s.msgEntryIDs):]); err != nil {
			s.persistErr = err
		}
	}
	if isPlanRun && s.persistErr == nil {
		planStateMu.Lock()
		runDrafted := planRunDrafted
		draftVal := capturedDraft
		draftToolCallID := capturedToolCallID
		draftStruct := capturedStructured
		lastStop := lastTurnStopReason
		planStateMu.Unlock()

		abnormal := runErr != nil || ctx.Err() != nil || runCtx.Err() != nil ||
			lastStop == agentcore.StopReasonAborted ||
			lastStop == agentcore.StopReasonError ||
			lastStop == agentcore.StopReasonLength
		keepExistingStructured := submitPlanEnabled && prevDraftStructured && prevDraft != "" && !abnormal

		s.planMu.RLock()
		curOverModel := s.userOverrodeModelInPlan
		curOverThink := s.userOverrodeThinkingInPlan
		s.planMu.RUnlock()

		switch {
		case runDrafted:
			changed := draftVal != prevDraft || prevDraftStale || draftStruct != prevDraftStructured
			if changed && s.store != nil {
				if err := s.persistPlanStateLocked(internalplan.PersistedState{
					Mode:                 internalplan.ModePlan,
					Draft:                draftVal,
					DraftStale:           false,
					DraftStructured:      draftStruct,
					UserOverrodeModel:    curOverModel,
					UserOverrodeThinking: curOverThink,
				}); err != nil {
					s.persistErr = err
				}
			}
			if s.persistErr == nil && changed {
				s.planMu.Lock()
				s.planDraft = draftVal
				s.planDraftStale = false
				s.planDraftStructured = draftStruct
				s.planMu.Unlock()
				pendingDraftEvent = &PlanDraftUpdatedEvent{
					Draft:      draftVal,
					Stale:      false,
					ToolCallID: draftToolCallID,
				}
			}
		case prevDraft != "" && !prevDraftStale && !keepExistingStructured:
			if s.store != nil {
				if err := s.persistPlanStateLocked(internalplan.PersistedState{
					Mode:                 internalplan.ModePlan,
					Draft:                prevDraft,
					DraftStale:           true,
					DraftStructured:      prevDraftStructured,
					UserOverrodeModel:    curOverModel,
					UserOverrodeThinking: curOverThink,
				}); err != nil {
					s.persistErr = err
				}
			}
			if s.persistErr == nil {
				s.planMu.Lock()
				s.planDraftStale = true
				s.planMu.Unlock()
				pendingDraftEvent = &PlanDraftUpdatedEvent{Draft: prevDraft, Stale: true}
			}
		}
	}
	if isGoalRun && s.goalState != nil {
		s.goalState.StopActive(agenttool.GoalPaused)
		goalTerminalEventNeed = true
	}
	var resyncDelta planStateDelta
	if s.store != nil && s.persistErr != nil {
		resyncDelta = s.resyncFromLeafLocked()
		pendingDraftEvent = nil
	}
	persistErr := s.persistErr
	s.persistMu.Unlock()

	if resyncDelta.modeChanged || resyncDelta.draftChanged {
		s.emitPlanStateDelta(resyncDelta)
	}
	if pendingDraftEvent != nil {
		s.emitEvent(*pendingDraftEvent)
	}
	if goalTerminalEventNeed {
		s.emitEvent(GoalStateChangedEvent{State: s.GoalState()})
	}

	var finalErr error
	if runErr != nil && persistErr != nil {
		finalErr = errors.Join(runErr, persistErr)
	} else if runErr != nil {
		finalErr = runErr
	} else if persistErr != nil {
		finalErr = persistErr
	}

	finalText := ""
	if final != nil {
		finalText = agentcore.ContentToText(final.Content)
	}
	reason := "completed"
	errMsg := ""
	if finalErr != nil {
		errMsg = finalErr.Error()
		if errors.Is(finalErr, context.Canceled) || errors.Is(finalErr, context.DeadlineExceeded) {
			reason = "aborted"
		} else {
			reason = "error"
		}
	} else if final != nil && final.StopReason == agentcore.StopReasonError {
		reason = "error"
		errMsg = final.ErrorMessage
	}

	settle(reason, errMsg, finalText)

	if finalErr != nil {
		return "", finalErr
	}
	return finalText, nil
}

func (s *Session) handleMessagesAppended(msgs agentcore.MessageList) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if s.store == nil || s.persistErr != nil || len(msgs) <= len(s.msgEntryIDs) {
		return
	}
	if err := s.persistMessagesLocked(msgs[len(s.msgEntryIDs):]); err != nil {
		s.persistErr = err
	}
}

func (s *Session) resyncFromLeafLocked() planStateDelta {
	if s.store == nil {
		return planStateDelta{}
	}
	if s.leafID == "" {
		s.agentCtx.Messages = nil
		s.msgEntryIDs = nil
		return s.restorePlanStateLocked(internalplan.PersistedState{Mode: internalplan.ModeDefault})
	}
	res, err := s.store.ResolveBranch(s.id, s.leafID)
	if err != nil {
		return planStateDelta{}
	}
	msgs, ids := intsession.PubEntriesToMessages(res.ContextEntries)
	s.agentCtx.Messages = msgs
	s.msgEntryIDs = ids
	if resolvedPlan, found := internalplan.ResolveFromPath(res.Path); found {
		return s.restorePlanStateLocked(resolvedPlan)
	}
	return s.restorePlanStateLocked(internalplan.PersistedState{Mode: internalplan.ModeDefault})
}

func (s *Session) persistMessagesLocked(msgs agentcore.MessageList) error {
	if s.store == nil || len(msgs) == 0 {
		return nil
	}
	now := time.Now().UTC()
	entries := make([]session.Entry, 0, len(msgs)+1)
	parent := s.leafID
	seeded := false
	if seed, ok := s.rootToolSetEntryLocked(now); ok {
		entries = append(entries, seed)
		parent = seed.ID
		seeded = true
	}
	for _, m := range msgs {
		id := session.NewEntryID()
		entries = append(entries, intsession.MessageToPubEntry(m, id, parent, now))
		parent = id
	}
	appended, err := s.store.Append(s.id, entries...)
	if err != nil {
		return err
	}
	msgEntries := appended
	if seeded {
		s.pendingRootTools = false
		msgEntries = appended[1:]
	}
	for _, ae := range msgEntries {
		s.msgEntryIDs = append(s.msgEntryIDs, ae.ID)
	}
	if len(appended) > 0 {
		s.leafID = appended[len(appended)-1].ID
	}
	return nil
}

func (s *Session) handleCompacted(preMsgs agentcore.MessageList, res *compaction.CompactionResult, now int64) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if s.store == nil || res == nil || s.persistErr != nil {
		return
	}
	if len(preMsgs) > len(s.msgEntryIDs) {
		if err := s.persistMessagesLocked(preMsgs[len(s.msgEntryIDs):]); err != nil {
			s.persistErr = err
			return
		}
	}
	firstKeptID := ""
	if res.FirstKeptIndex >= 0 && res.FirstKeptIndex < len(s.msgEntryIDs) {
		for i := res.FirstKeptIndex; i < len(s.msgEntryIDs); i++ {
			if s.msgEntryIDs[i] != "" {
				firstKeptID = s.msgEntryIDs[i]
				break
			}
		}
	}
	var details json.RawMessage
	if b, err := json.Marshal(res.Details); err == nil {
		details = b
	}
	compEntry := session.Entry{
		ParentID:  s.leafID,
		Timestamp: time.UnixMilli(now).UTC(),
		Type:      session.EntryTypeCompaction,
		Compaction: &session.CompactionData{
			Summary:          res.Summary,
			FirstKeptEntryID: firstKeptID,
			TokensBefore:     res.TokensBefore,
			Details:          details,
		},
	}
	appended, err := s.store.Append(s.id, compEntry)
	if err != nil {
		s.persistErr = err
		return
	}
	compID := appended[0].ID
	newIDs := make([]string, 0, 1+len(s.msgEntryIDs))
	newIDs = append(newIDs, compID)
	if res.FirstKeptIndex >= 0 && res.FirstKeptIndex < len(s.msgEntryIDs) {
		newIDs = append(newIDs, s.msgEntryIDs[res.FirstKeptIndex:]...)
	}
	s.msgEntryIDs = newIDs
	s.leafID = compID
}

// Reset clears the conversation history, so the next Prompt starts a fresh
// exchange. For a persisted Session, existing on-disk entries remain untouched,
// the next Prompt starts a new root branch inside the same session, and runtime
// model/provider/thinking/context-window settings are restored to the session's
// header/root defaults. The tool set and system prompt are unchanged.
func (s *Session) Reset() {
	release, err := s.acquireIdleOp()
	if err != nil {
		return
	}
	defer release()

	var (
		hasPlan bool
		plan    branchConfigPlan
		header  session.Header
		hasHdr  bool
	)
	if s.store != nil && s.id != "" {
		if tr, err := s.store.Get(s.id); err == nil {
			header = tr.Header
			hasHdr = true
			if p, pErr := s.planBranchConfig(tr.Header.Model, tr.Header.ModelAlias, tr.Header.Provider, tr.Header.ThinkingLevel); pErr == nil {
				plan = p
				hasPlan = true
			}
		}
	}

	s.persistMu.Lock()
	s.agentCtx.Messages = nil
	s.msgEntryIDs = nil
	s.leafID = ""
	if s.store != nil {
		curNames := s.toolNamesLocked()
		s.pendingRootTools = !hasHdr || !(header.HasActiveTools || header.ActiveTools != nil) || !slices.Equal(header.ActiveTools, curNames)
	} else {
		s.pendingRootTools = false
	}
	if hasPlan {
		s.applyBranchConfig(plan)
	} else if s.baseProv != nil || s.baseModel != "" || s.baseProvName != "" {
		s.applyBranchConfig(branchConfigPlan{
			nextProv:         s.baseProv,
			providerExplicit: s.baseProvExplicit,
			nextProvName:     s.baseProvName,
			nextBaseURL:      s.baseEndpointURL,
			nextProtocol:     s.baseEndpointProto,
			nextModel:        s.baseModel,
			nextModelAlias:   s.baseModelAlias,
			nextWindow:       s.baseWindow,
			resolvedThinking: s.baseThinking,
			configChanged: s.providerExplicit != s.baseProvExplicit || s.model != s.baseModel ||
				s.modelAlias != s.baseModelAlias ||
				s.env.ProviderName != s.baseProvName ||
				s.env.Provider != s.baseProv ||
				s.baseURL != s.baseEndpointURL ||
				s.protocol != s.baseEndpointProto ||
				s.runCfg.ThinkingLevel != s.baseThinking ||
				s.runCfg.ContextWindow != s.baseWindow,
		})
	}
	planDelta := s.restorePlanStateLocked(internalplan.PersistedState{Mode: internalplan.ModeDefault})
	s.prePlanSnap = prePlanSnapshot{}
	var goalCleared bool
	if s.goalState != nil && s.goalState.Snapshot().Status != agenttool.GoalIdle {
		s.goalState.Clear()
		goalCleared = true
	}
	s.persistMu.Unlock()
	s.emitPlanStateDelta(planDelta)
	if goalCleared {
		s.emitEvent(GoalStateChangedEvent{State: s.GoalState()})
	}
	if s.env.Schedule != nil && s.env.Schedule.ResetSilent() {
		s.env.Schedule.FlushNotifications()
	}
}

// ToolNames returns the names of the tools available to this session, in the
// order they are advertised to the model. It reflects both the applied built-in
// tool policy and explicitly registered custom tools. A WithoutTools session is
// empty unless WithCustomTools supplied an explicit custom set.
func (s *Session) ToolNames() []string {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	return s.toolNamesLocked()
}

func (s *Session) toolNamesLocked() []string {
	names := make([]string, len(s.env.Tools))
	for i, t := range s.env.Tools {
		names[i] = t.Name()
	}
	return names
}

func (s *Session) rootToolSetEntryLocked(now time.Time) (session.Entry, bool) {
	if !s.pendingRootTools || s.leafID != "" {
		return session.Entry{}, false
	}
	payload, err := json.Marshal(struct {
		Tools []string `json:"tools"`
	}{Tools: s.toolNamesLocked()})
	if err != nil {
		return session.Entry{}, false
	}
	return session.Entry{
		ID:        session.NewEntryID(),
		ParentID:  "",
		Timestamp: now,
		Type:      session.EntryTypeCustom,
		Custom: &session.CustomData{
			CustomType: session.ToolSetCustomType,
			Data:       payload,
		},
	}, true
}

// Model returns the active model id for this session.
func (s *Session) Model() string {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	return s.model
}

// WorkingDir returns the session's working directory: the root of the built-in
// file tools' workspace, the bash working directory, and the anchor of the
// system prompt's Environment block. It is the process working directory unless
// [WithWorkingDir] set it, in which case it is the canonical (symlink-resolved)
// form of the given directory.
func (s *Session) WorkingDir() string { return s.env.Cwd }

// Provider returns the active provider name (e.g. "anthropic", "openrouter"),
// which is inferred from the model id unless WithProvider was set.
func (s *Session) Provider() string {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	return s.env.ProviderName
}

// Close aborts any active run, waits for it to settle, and releases resources
// held by the session (any loaded plugin manager and the persistent memory
// store when WithMemory was used). Close is idempotent; subsequent calls return
// nil, and subsequent run/queue operations return ErrSessionClosed.
//
// Close waits for idle operations and pending usage writes. Compact and
// SwitchLeaf retain their caller contexts. Set a deadline on those contexts
// to bound how long summarization can delay shutdown.
//
// Do not call Close from inside the session's own callbacks (hooks, onText,
// onEvent, or a tool's Execute); call Abort instead to avoid deadlocking on the
// active run settling.
func (s *Session) Close() (err error) {
	s.closeOnce.Do(func() { err = s.closeResources() })
	return err
}

func (s *Session) closeResources() error {
	s.stateMu.Lock()
	if s.state == stateClosed {
		s.stateMu.Unlock()
		return nil
	}
	var (
		waitCh chan struct{}
		cancel context.CancelFunc
	)
	if s.state == stateRunning || s.state == stateAborting {
		cancel = s.runCancel
		s.state = stateAborting
		s.queueOpen = false
		s.steerQueue = nil
		s.followUpQueue = nil
		waitCh = s.idleCh
	}
	s.closing = true
	s.stateMu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.cancelPendingUserInput("closed")
	if waitCh != nil {
		<-waitCh
	}
	// New idle operations are excluded by closing under stateMu.
	s.idleOps.Wait()

	s.stateMu.Lock()
	if s.state == stateClosed {
		s.stateMu.Unlock()
		return nil
	}
	s.state = stateClosed
	s.queueOpen = false
	s.runCancel = nil
	s.stateMu.Unlock()

	if s.env.Schedule != nil {
		s.env.Schedule.SetOnChange(nil)
		s.env.Schedule.ResetSilent()
	}

	return closeSessionEnv(&s.env)
}

func closeSessionEnv(env *run.Env) error {
	var firstErr error
	if env.BashJobs != nil {
		env.BashJobs.KillAll()
	}
	env.CloseSemantic()
	env.CloseSwarm(nil)
	if env.Workspace != nil {
		wctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		summary, werr := env.CloseWorkspace(wctx, false)
		if summary != "" {
			fmt.Fprintln(os.Stderr, summary)
		}
		cancel()
		if werr != nil && firstErr == nil {
			firstErr = werr
		}
	}
	if env.Plugins != nil {
		if err := env.Plugins.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if env.Memory != nil {
		if err := env.Memory.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
