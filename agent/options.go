package agent

import (
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/session"
	"github.com/sparrow-agent/sparrow-agent/trust"
)

// sessionConfig is the resolved, unexported construction state for a Session. It is
// populated only through Option values, so callers never name or mutate it
// directly — the exported surface stays limited to With* constructors and the
// Session methods.
type sessionConfig struct {
	model               string
	modelSet            bool
	baseURL             string
	baseURLSet          bool
	protocol            string
	protocolSet         bool
	provider            string
	providerSet         bool
	apiKey              string
	systemPrompt        string
	systemPromptSet     bool
	appendSystemPrompt  []string
	thinking            string
	thinkingSet         bool
	noTools             bool
	sessionReminderMode SessionReminderMode
	toolProfile         string
	toolProfileSet      bool
	allowedTools        []string
	disallowedTools     []string
	customTools         []Tool
	skills              bool
	memory              bool
	workingDir          string
	workingDirSet       bool
	contextWindow       int
	contextWindowSet    bool
	modelEntry          *config.ModelEntry
	appCfg              *config.Config
	catalog             *config.Catalog
	sessionStore        session.Store
	sessionID           string
	leafID              string
	missingCwdPolicy    session.MissingCwdPolicy
	trustMgr            *trust.Manager
	approvalHandler     ApprovalHandler
	approvalTools       []string
	approvalToolsSet    bool
	hooks               []Hooks
	extensions          []Extension
	planMode            CollaborationMode
	planModeSet         bool
	planProfileOverride ModelProfile
	planProfiles        PlanProfileOptions
	parentSessionID     string
	planSessionFactory  PlanSessionFactory
	userInputHandler    UserInputHandler
	userInputTimeout    time.Duration
	userInputTimeoutSet bool
}

func cloneSessionConfig(c sessionConfig) sessionConfig {
	out := c
	out.appendSystemPrompt = append([]string(nil), c.appendSystemPrompt...)
	out.allowedTools = append([]string(nil), c.allowedTools...)
	out.disallowedTools = append([]string(nil), c.disallowedTools...)
	out.customTools = append([]Tool(nil), c.customTools...)
	out.approvalTools = append([]string(nil), c.approvalTools...)
	out.hooks = append([]Hooks(nil), c.hooks...)
	out.extensions = append([]Extension(nil), c.extensions...)
	out.modelEntry = cloneModelEntryPtr(c.modelEntry)
	if c.appCfg != nil {
		out.appCfg = cloneAppConfig(*c.appCfg)
	}
	out.sessionID = ""
	out.leafID = ""
	out.planMode = ModeDefault
	out.planModeSet = false
	out.planProfileOverride = ModelProfile{}
	out.parentSessionID = ""
	return out
}

// Option configures a Session at construction time. Options are applied in the
// order passed to New, so a later option overrides an earlier one that sets the
// same field. Because sessionConfig is unexported, the only way to produce an Option is
// through the With* constructors below — which keeps the public surface free of
// internal types.
type Option func(*sessionConfig)

// WithModel sets the model id, which also selects the provider the way the sparrow
// CLI does (e.g. "claude-opus-4-8" → Anthropic, "openrouter/free" → OpenRouter).
// The default is "openrouter/free".
func WithModel(model string) Option {
	return func(c *sessionConfig) {
		c.model = model
		c.modelSet = true
	}
}

// WithBaseURL points the session at a custom endpoint. Pair it with
// [WithProtocol] to say whether that endpoint speaks the OpenAI or Anthropic
// wire format.
func WithBaseURL(baseURL string) Option {
	return func(c *sessionConfig) {
		c.baseURL = baseURL
		c.baseURLSet = true
	}
}

// WithProtocol selects the wire protocol for a custom endpoint: "openai" or
// "anthropic". It is only consulted when [WithBaseURL] is set.
func WithProtocol(protocol string) Option {
	return func(c *sessionConfig) {
		c.protocol = protocol
		c.protocolSet = true
	}
}

// WithProvider selects a named provider from your sparrow configuration instead of
// inferring one from the model id.
func WithProvider(name string) Option {
	return func(c *sessionConfig) {
		c.provider = name
		c.providerSet = true
	}
}

// WithAPIKey sets the API key for the resolved provider, overriding the
// provider's environment variable. When unset, the provider's usual environment
// variable is used (e.g. ANTHROPIC_API_KEY, OPENROUTER_API_KEY).
func WithAPIKey(key string) Option {
	return func(c *sessionConfig) { c.apiKey = key }
}

// WithSystemPrompt replaces sparrow's built-in base instruction with prompt. Use
// this for full control over the agent's persona and rules; use
// [WithAppendSystemPrompt] instead to keep the built-in instruction and add to
// it.
func WithSystemPrompt(prompt string) Option {
	return func(c *sessionConfig) {
		c.systemPrompt = prompt
		c.systemPromptSet = true
	}
}

// WithAppendSystemPrompt appends one or more blocks to the system prompt,
// leaving sparrow's built-in instruction in place. Repeated calls accumulate.
func WithAppendSystemPrompt(blocks ...string) Option {
	return func(c *sessionConfig) {
		c.appendSystemPrompt = append(c.appendSystemPrompt, blocks...)
	}
}

// WithThinkingLevel sets the reasoning-effort level. Valid values are "off",
// "minimal", "low", "medium", "high", "xhigh", and "max". The default is
// "medium". An invalid value makes New return an error.
func WithThinkingLevel(level string) Option {
	return func(c *sessionConfig) {
		c.thinking = level
		c.thinkingSet = true
	}
}

// WithToolProfile selects a named built-in tool preset ("full", "coding",
// "minimal" / "four-tools", or "bash-only" / "bash"). An explicit [WithTools]
// allowlist overrides the preset's allowlist, while [WithDisallowedTools]
// always applies on top (fail-closed). Passing WithToolProfile also overrides
// config.Config.ToolProfile and config.Config.AllowedTools from [WithConfig].
func WithToolProfile(profile string) Option {
	return func(c *sessionConfig) {
		c.toolProfile = profile
		c.toolProfileSet = true
	}
}

// WithTools restricts the session to the named built-in tools (an allowlist,
// e.g. WithTools("read", "grep")). Names are matched case-insensitively, so
// "Read" and "read" are equivalent. A name that matches no built-in makes New
// return an error rather than silently ignoring it. Combine with
// [WithDisallowedTools]; deny always wins over allow. Explicit custom tools
// registered with [WithCustomTools] are separate from this built-in allowlist.
func WithTools(names ...string) Option {
	return func(c *sessionConfig) { c.allowedTools = append(c.allowedTools, names...) }
}

// WithDisallowedTools removes the named built-in tools (a denylist, e.g.
// WithDisallowedTools("bash")). Deny always wins: a built-in named here is
// removed even if it also appears in [WithTools]. As with WithTools, an unknown
// built-in name makes New return an error. Explicit custom tools registered with
// [WithCustomTools] are not filtered by this built-in denylist.
//
// On [Resume], passing WithDisallowedTools without [WithTools] or
// [WithoutTools] narrows the persisted active tool set instead of resetting it
// to the default built-in set.
func WithDisallowedTools(names ...string) Option {
	return func(c *sessionConfig) { c.disallowedTools = append(c.disallowedTools, names...) }
}

// WithoutTools removes every built-in tool. It overrides [WithTools] and
// [WithDisallowedTools], which become inert once the built-in set is empty.
// Explicit tools registered with [WithCustomTools] remain available, so
// WithoutTools plus WithCustomTools is the custom-only embedding pattern.
func WithoutTools() Option {
	return func(c *sessionConfig) { c.noTools = true }
}

// WithSessionReminders configures how session-local reminders
// (schedule_create / schedule_list / schedule_delete) behave on the Session.
// The default is [SessionRemindersActiveRunOnly]: Session never makes hidden
// background model calls while idle. Pass [SessionRemindersHostWakeup] when
// your host wires [Session.NextReminderFire] and [Session.ClaimDueReminders],
// or [SessionRemindersDisabled] to structurally remove all schedule_* tools.
func WithSessionReminders(mode SessionReminderMode) Option {
	return func(c *sessionConfig) { c.sessionReminderMode = mode }
}

// WithCustomTools explicitly registers caller-owned tools. Custom tools are
// installed after built-in policy resolution, so they remain available when
// [WithoutTools] is used. New validates tool names, schemas, execution modes,
// duplicate names, and collisions with any surviving built-in tool.
//
// On [Resume], passing WithCustomTools without [WithTools] or [WithoutTools]
// preserves the persisted built-in tool set (minus any [WithDisallowedTools])
// and adds the supplied custom tools.
func WithCustomTools(tools ...Tool) Option {
	return func(c *sessionConfig) {
		c.customTools = append(c.customTools, tools...)
	}
}

// WithSkills enables discovery of on-disk skills, which are advertised to the
// model and loadable during a run. Skills are off by default so an embedded
// session stays independent of the machine's shared skills directory.
func WithSkills() Option {
	return func(c *sessionConfig) { c.skills = true }
}

// WithMemory enables sparrow's persistent memory store, letting the agent recall
// context saved by earlier runs and record new memories. Memory is off by
// default so an embedded session does not read or write shared state unless
// asked.
func WithMemory() Option {
	return func(c *sessionConfig) { c.memory = true }
}

// WithWorkingDir roots the session at dir instead of the process working
// directory: the built-in file tools (read, write, edit, grep, find) bound
// their workspace at dir, bash runs with dir as its working directory, and
// the system prompt's Environment block and AGENTS.md discovery anchor
// there. [Session.WorkingDir] reports the effective root. dir must be an
// existing directory; an empty value (the default) keeps the process working
// directory. Use this to give concurrent sessions separate file-tool
// workspaces — for example one checkout directory per task in a multi-tenant
// agent service.
//
// The confinement applies to the file tools only: bash is not sandboxed (Dir
// is just its starting directory), so it can reach anything the host process
// can. Task sub-agents inherit the session's latest effective working directory
// for their Environment block, AGENTS.md discovery, and tool roots, and report
// aggregated token/cost usage back to the parent session.
func WithWorkingDir(dir string) Option {
	return func(c *sessionConfig) {
		c.workingDir = dir
		c.workingDirSet = true
	}
}

// WithContextWindow overrides the model's context window budget (in tokens)
// for automatic compaction. Passing 0 disables auto-compaction; a negative
// value fails Session construction. When unset, New resolves the window from
// built-in model presets or falls back to the conservative 128000-token default.
func WithContextWindow(tokens int) Option {
	return func(c *sessionConfig) {
		c.contextWindow = tokens
		c.contextWindowSet = true
	}
}

// WithModelConfig applies per-model settings (ContextWindow,
// SamplingParamsByThinkingLevel, CompactionBudget, ImageLimits) to the session.
// If WithModel is unset, a non-empty entry ID selects the initial model.
func WithModelConfig(entry config.ModelEntry) Option {
	return func(c *sessionConfig) {
		c.modelEntry = cloneModelEntry(entry)
	}
}

// WithConfig attaches a config.Config and Catalog so New/Resume and
// SetModel/SetThinkingLevel automatically look up and apply per-model settings
// without caller glue code. When catalog is nil, a catalog is built from
// cfg.Models. Explicit With* options take precedence over cfg defaults.
func WithConfig(cfg config.Config, catalog *config.Catalog) Option {
	return func(c *sessionConfig) {
		c.appCfg = cloneAppConfig(cfg)
		if catalog != nil {
			c.catalog = catalog
		} else {
			c.catalog = config.NewCatalog(cfg.Models)
		}
	}
}

// WithSessionStore binds a persistence Store to the Session. Without it, a
// Session stays purely in memory and performs no session file I/O.
func WithSessionStore(store session.Store) Option {
	return func(c *sessionConfig) { c.sessionStore = store }
}

// WithSessionID sets the session ID used when creating a new persisted Session
// via [New] with [WithSessionStore]. If a session with that ID already exists in
// the store, New returns [session.ErrSessionExists].
func WithSessionID(id string) Option {
	return func(c *sessionConfig) { c.sessionID = id }
}

// WithLeafID selects the target branch leaf entry ID when resuming a session via
// [Resume]. Empty resumes the session's default latest leaf.
func WithLeafID(entryID string) Option {
	return func(c *sessionConfig) { c.leafID = entryID }
}

// WithMissingCwdPolicy controls how [Resume] behaves when the session header's
// recorded working directory no longer exists or is not a directory. Defaults to
// [session.MissingCwdFail].
func WithMissingCwdPolicy(policy session.MissingCwdPolicy) Option {
	return func(c *sessionConfig) { c.missingCwdPolicy = policy }
}

// WithTrustManager binds a directory trust manager to the Session. When paired
// with [WithApprovalHandler], trusted directories automatically bypass approval
// prompts and [ApprovalScopeDirectory] decisions are persisted to mgr.
func WithTrustManager(mgr *trust.Manager) Option {
	return func(c *sessionConfig) { c.trustMgr = mgr }
}

// WithApprovalHandler enables interactive tool approval gating for the tools
// configured by [WithApprovalTools] (defaulting to bash, write, and edit).
// When unset (nil), tools execute automatically without prompting, preserving
// Stage 1 default behavior.
func WithApprovalHandler(fn ApprovalHandler) Option {
	return func(c *sessionConfig) { c.approvalHandler = fn }
}

// WithApprovalTools overrides the set of tool names gated by
// [WithApprovalHandler]. Defaults to ["bash", "write", "edit"]. Passing no
// names disables tool-name gating.
func WithApprovalTools(names ...string) Option {
	return func(c *sessionConfig) {
		c.approvalTools = append([]string(nil), names...)
		c.approvalToolsSet = true
	}
}

// WithHooks registers in-process lifecycle callbacks aligned with pi's
// extension hooks. Repeated calls accumulate and execute in registration order
// after any hooks registered by [WithExtensions].
func WithHooks(h Hooks) Option {
	return func(c *sessionConfig) {
		c.hooks = append(c.hooks, h)
	}
}

// WithExtensions registers named modular extensions that contribute Hooks and
// custom Tools to the Session. Extensions are validated and registered during
// [New] or [Resume].
func WithExtensions(exts ...Extension) Option {
	return func(c *sessionConfig) {
		c.extensions = append(c.extensions, exts...)
	}
}

// WithPlan configures the session's collaboration mode at construction or
// resume time. Called with no options it enables [ModePlan]. Pass
// [WithInitialMode] to select a specific initial collaboration mode.
func WithPlan(opts ...PlanOption) Option {
	return func(c *sessionConfig) {
		cfg := planModeConfig{
			mode:    ModePlan,
			modeSet: true,
		}
		for _, o := range opts {
			if o != nil {
				o(&cfg)
			}
		}
		if cfg.modeSet {
			c.planMode = cfg.mode
			c.planModeSet = true
		}
		if strings.TrimSpace(cfg.profileOverride.Model) != "" {
			c.planProfileOverride.Model = strings.TrimSpace(cfg.profileOverride.Model)
		}
		if strings.TrimSpace(cfg.profileOverride.ThinkingLevel) != "" {
			c.planProfileOverride.ThinkingLevel = strings.TrimSpace(cfg.profileOverride.ThinkingLevel)
		}
	}
}

// WithPlanProfiles configures dual-phase model and thinking-level profiles
// applied automatically when entering Plan mode and when approving a plan.
// Non-empty fields override [config.Config.Plan] from [WithConfig].
func WithPlanProfiles(opts PlanProfileOptions) Option {
	return func(c *sessionConfig) {
		c.planProfiles = opts
	}
}

// WithPlanSessionFactory overrides how [Session.ApprovePlan] constructs a new
// sibling session for [ApprovalFreshSession]. When unset, ApprovePlan clones
// the parent session's construction configuration and links Header.ParentSession.
func WithPlanSessionFactory(fn PlanSessionFactory) Option {
	return func(c *sessionConfig) {
		c.planSessionFactory = fn
	}
}

// WithUserInputHandler registers a synchronous callback invoked when the model
// calls ask_user (similar to Codex request_user_input). When set, requests go
// straight to fn without emitting [UserInputRequestEvent]. When nil, sessions
// with an active event listener emit [UserInputRequestEvent] and wait for
// [Session.RespondUserInput] or [Session.CancelUserInput]; unattended sessions
// without any listener fast-fail as unavailable.
func WithUserInputHandler(fn UserInputHandler) Option {
	return func(c *sessionConfig) {
		c.userInputHandler = fn
	}
}

// WithUserInputTimeout sets the maximum duration an ask_user call waits for a
// response before returning a cancelled/timeout status to the model. Zero
// keeps the 5-minute default; negative values fail Session construction.
func WithUserInputTimeout(d time.Duration) Option {
	return func(c *sessionConfig) {
		c.userInputTimeout = d
		c.userInputTimeoutSet = true
	}
}
