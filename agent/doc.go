// Package agent is the public, embeddable SDK for driving a sparrow agent from
// your own Go program. It wraps sparrow's internal run-assembly, provider, and
// agent-loop packages behind a stable public surface of SDK-owned values and
// callbacks. No exported signature mentions a sparrow internal type, so sparrow
// can evolve its implementation packages without forcing consumers to depend on
// them.
//
// # Quick start
//
//	sess, err := agent.New(
//		agent.WithModel("claude-opus-4-8"),
//		agent.WithAPIKey(os.Getenv("ANTHROPIC_API_KEY")),
//	)
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer sess.Close()
//
//	reply, err := sess.Prompt(context.Background(), "Say hello in one word.")
//	fmt.Println(reply)
//
// # Model, provider, credentials
//
// The model id selects the provider the same way the sparrow CLI does:
// "claude-opus-4-8" resolves to Anthropic, "openrouter/free" to OpenRouter,
// and so on. Point at any OpenAI- or Anthropic-compatible endpoint with
// [WithBaseURL] + [WithProtocol], or a named provider from your config with
// [WithProvider]. The API key comes from [WithAPIKey] or, if unset, the
// provider's usual environment variable (e.g. ANTHROPIC_API_KEY). Keys are
// never logged.
//
// # Tools run automatically — read this
//
// By default a session is created with sparrow's full built-in tool set (read,
// write, edit, bash, find, grep, and more) and those tools are executed WITHOUT
// any per-call confirmation prompt — equivalent to running the CLI with
// --approve. An agent can therefore read, modify, and delete files under its
// working directory and run shell commands on the host. This is the right
// default for an automated SDK, but it means you should only send prompts you
// trust, and run in a directory (and, ideally, a sandbox) you are willing to let
// the agent modify. To constrain or remove built-ins use [WithTools] (an
// allowlist), [WithDisallowedTools] (a denylist, which always wins), or
// [WithoutTools]. Explicit caller-owned tools can be added with [WithCustomTools];
// combining WithoutTools with WithCustomTools creates a custom-only session.
//
// # Interactive approval and directory trust
//
// To require interactive confirmation for side-effecting tools (by default
// bash, write, and edit, customizable via [WithApprovalTools]), attach a
// [WithApprovalHandler] and optionally a [trust.Manager] via [WithTrustManager].
// Approval decisions support [ApprovalScopeOnce], [ApprovalScopeSession]
// (isolated to the current Session), and [ApprovalScopeDirectory] (persisted
// into the trust manager, compatible with ~/.sparrow/trust.json). Approval
// gating and tool hooks are also propagated to task sub-agents.
//
// # Interactive clarifying questions (ask_user)
//
// The built-in ask_user tool (comparable to Codex request_user_input) lets the
// model ask 1 to 3 structured clarifying questions in both default and Plan
// modes (never delegated to sub-agents, and removable via
// [WithDisallowedTools]("ask_user")). Pass [WithUserInputHandler] for direct
// callback handling without emitting [UserInputRequestEvent]. When no handler
// is set, sessions with an active event listener emit [UserInputRequestEvent]
// and wait for [Session.RespondUserInput] or [Session.CancelUserInput]
// (emitting [UserInputResolvedEvent] when settled); unattended sessions with
// neither a handler nor a listener fast-fail as unavailable. Use
// [WithUserInputTimeout] to customize the default 5-minute timeout.
//
// # In-process Hooks and Extensions
//
// Embedders can observe or intercept the agent lifecycle in-process via
// [WithHooks] (or modular [Extension] bundles via [WithExtensions]):
//   - BeforeAgentStart: inspect user input, append system prompt text, or cancel the run
//   - OnContext: transform the outbound LLM context view without mutating disk history
//   - OnToolCall: block a tool invocation or rewrite its JSON arguments
//   - OnToolResult: modify tool output, error status, or details
//   - BeforeCompact: cancel or customize auto/manual context compaction
//   - OnProjectTrust: react when directory trust changes during the session
//
// # Working directory
//
// By default a session is rooted at the process working directory, exactly
// like the CLI. [WithWorkingDir] overrides that per session: the built-in
// file tools bound their workspace at the given directory, bash runs there,
// and the system prompt's Environment block and AGENTS.md discovery anchor
// there. [Session.WorkingDir] reports the effective root. Combined with one
// Session per goroutine, this gives concurrent sessions separate file-tool
// workspaces (for example one checkout directory per task in a multi-tenant
// agent service). The directory must exist; an invalid path fails at New.
//
// Know the boundary: only the file tools are confined to the session root.
// bash is not sandboxed — Dir is merely the command's starting directory, so
// shell commands can touch anything the host process can. Confining bash
// requires an OS-level sandbox (container, seatbelt, etc.), not this option.
// Task sub-agents inherit the session's latest effective working directory
// (including after [Resume] with [session.MissingCwdContinue] or
// [session.MissingCwdFork]), anchoring their Environment block, AGENTS.md
// discovery, and tool root to it, and report aggregated token/cost usage back
// to the parent session as [UsageEvent] records with source "subagent".
//
// # Persistent sessions and tree branching
//
// Pass a [session.Store] (such as [session.NewFileStore] or [session.NewMemStore])
// via [WithSessionStore] to persist conversation history in sparrow's Schema v4
// tree-structured JSONL format, 100% interoperable with the sparrow CLI. Use
// [Resume] to reopen an existing session by ID and [Session.SwitchLeaf] to jump
// to any historical node (optionally summarizing the abandoned branch).
//
// # Streaming and Events v2
//
// [Session.Stream] reports incremental assistant text. [Session.StreamEvents]
// and [Session.StreamContent] (supporting multimodal [TextPart] / [ImagePart]
// input) report SDK-owned structured events while returning the final assistant
// text. For UI / daemon hosts that need push-based event fan-out across runs,
// register one or more concurrent-safe, panic-isolated listeners with
// [Session.Subscribe] (covering [AgentStartEvent], [AgentEndEvent],
// [AgentSettledEvent], [MessageDeltaEvent], [MessageEndEvent],
// [ThinkingDeltaEvent], [ToolExecutionStartEvent], [ToolExecutionUpdateEvent],
// [ToolExecutionEndEvent], [UsageEvent], [QueueUpdateEvent],
// [ApprovalRequiredEvent], [ApprovalResolvedEvent], [CompactionStartEvent],
// [CompactionEndEvent], [SubagentUpdateEvent], [ReminderUpdateEvent],
// [CollaborationModeChangedEvent], [PlanDraftUpdatedEvent],
// [GoalStateChangedEvent], [ModelConfigChangedEvent], [UserInputRequestEvent],
// [UserInputResolvedEvent], and [ErrorEvent]).
//
// # Concurrency, runtime queue, and dynamic controls
//
// A [Session] keeps conversation history across turns; call [Session.Reset] to
// start a fresh conversation, or [Session.Close] to abort any active run, wait
// for it to settle, and release resources.
//
// Control operations are safe to call concurrently from other goroutines while
// a run is in flight:
//   - [Session.IsRunning], [Session.Abort], and [Session.WaitForIdle]
//   - [Session.Steer] / [Session.SteerContent] (interrupt after the current tool)
//   - [Session.FollowUp] / [Session.FollowUpContent] (enqueue for the next turn)
//   - [Session.Subscribe] / [Session.AppendUsage] / [Session.Close]
//
// Concurrent prompt runs on the same Session are rejected fail-fast with
// [ErrSessionBusy] (likewise [ErrSessionIdle] for Steer/FollowUp when idle, and
// [ErrSessionClosed] after Close).
//
// Between runs, callers can dynamically reconfigure a live session without
// recreating it:
//   - [Session.SetModel] (with Clean Model Switching that strips incompatible
//     cross-model thinking blocks on the outbound wire view while keeping disk
//     history lossless)
//   - [Session.SetThinkingLevel] / [Session.ThinkingLevel]
//   - [Session.SetTools] (full replacement or incremental "*", "+name", "-name"
//     rules, persisted in Schema v4 sessions)
//   - [Session.Compact] (manual context compaction)
//
// # Plan mode
//
// Plan mode restricts each run to read-only inspection tools via a per-run
// override layer (never calling [Session.SetTools] or altering persistent
// [WithTools] / [WithDisallowedTools] boundaries), disables follow-up
// continuation and tool reminders, and persists mode/draft/stale state as
// Schema v4 [session.PlanStateCustomType] entries.
//
// Use [WithPlan] to start or resume in [ModePlan], [Session.SetCollaborationMode]
// to toggle modes while idle, [Session.RequestPlan] to draft or revise a plan
// (retaining the previous draft marked stale if a revision fails or aborts), and
// [Session.PlanState] to read the current snapshot concurrently. Subscribe to
// [CollaborationModeChangedEvent], [PlanDraftUpdatedEvent], and
// [GoalStateChangedEvent] to keep UI views in sync.
//
// When read-only tools are available in Plan mode, the session registers the
// built-in submit_plan tool (absent from [ModeDefault]) so the model submits a
// finalized Markdown draft structurally. Once a structured draft exists, plain
// text answers to clarifying questions never overwrite it or mark it stale;
// plain-text fallback applies only when no structured draft exists (e.g. weak
// models or [WithoutTools]).
//
// Call [Session.ApprovePlan] to exit Plan mode with one of three targets:
//   - [ApprovalKeepContext]: persist the approved plan as a UserMessage in the
//     current session (surviving compaction and [Resume]).
//   - [ApprovalFreshSession]: create a new sibling session (linked via
//     Header.ParentSession, customizable with [WithPlanSessionFactory]) seeded
//     only with the approved plan message while keeping the planning session
//     intact. Callers decide when to Close the old session (independent
//     sessions may share local resources such as plugins or memory stores if
//     kept open concurrently).
//   - [ApprovalGoal]: persist the approved plan and start an autonomous goal
//     loop with token budgets, turn/no-progress guards, and evidence-quoted
//     goal_complete / goal_blocked tools.
//
// [ApprovePlan] returns a [PlanHandoff] without blocking to execute the plan;
// call [PlanHandoff.Run] to stream execution without duplicating the approved
// plan message. Standalone autonomous goal loops are also available via
// [Session.StartGoal], [Session.PauseGoal], [Session.CancelGoal],
// [Session.ResumeGoal], [Session.ClearGoal], and [Session.GoalState].
//
// Configure automatic dual-phase model/thinking switching with
// [WithPlanProfiles] (or `[plan]` in [config.Config]) and per-call
// [WithPlanProfileOverride]. Plan/Exec transitions apply purely in memory
// without modifying config.toml, defaultThinking, or persisting model_change /
// thinking_level_change entries, respect manual [Session.SetModel] /
// [Session.SetThinkingLevel] overrides made during planning, restore the
// pre-plan snapshot for unspecified dimensions on exit, and emit
// [ModelConfigChangedEvent].
//
// # Session-local reminders
//
// By default ([SessionRemindersActiveRunOnly]), built-in schedule_create /
// schedule_list / schedule_delete tools remain available for backward
// compatibility, but a [Session] never spawns hidden background model calls
// while idle, and schedule_create instructs the model not to promise automatic
// follow-up after ending its turn.
//
// Interactive hosts (desktop apps, web UIs, bots) that want idle reminders
// should opt in with [WithSessionReminders](SessionRemindersHostWakeup), listen
// for [ReminderUpdateEvent] via [Session.Subscribe] to reschedule timers
// immediately without polling, consult [Session.NextReminderFire] (both to arm
// a one-shot timer and to protect sessions with pending reminders from idle
// eviction), and claim due reminders with [Session.ClaimDueReminders]. While a
// run is active, ClaimDueReminders returns nil without consuming reminders so
// the active run keeps exclusive delivery via GetFollowUpMessages. Because
// ClaimDueReminders does not reserve the session for the following run call,
// hosts that initiate runs from multiple goroutines must serialize run starts
// with ClaimDueReminders, or hold claimed prompts in a host-owned pending
// queue and retry after [AgentSettledEvent] on [ErrSessionBusy]. When
// rescheduling a timer from [ReminderUpdateEvent], consult
// [Session.NextReminderFire] as authoritative. Use [Session.ResetReminders] to
// clear reminders without wiping conversation history.
//
// Security boundary: claimed reminder prompts originate from model-supplied
// tool arguments, not user input. Hosts MUST pass them straight to
// [Session.Prompt], [Session.Stream], or [Session.StreamEvents] as plain text
// (bypassing any host-side /, !, @path, or @image: preprocessing and read-root
// widening), and keep pending reminders isolated from editable user drafts or
// queues.
//
// For one-shot, batch, or external-scheduler ([schedule.Runner]) hosts, pass
// [WithSessionReminders](SessionRemindersDisabled) (or [WithDisallowedTools])
// to structurally remove all schedule_* tools.
//
// # Defaults
//
//   - Tools: on (full built-in set, auto-executed; see the safety note above).
//   - Skills: off — enable discovery of on-disk skills with [WithSkills].
//   - Memory: off — enable the persistent memory store with [WithMemory].
//   - Thinking: "medium" — override with [WithThinkingLevel].
//
// Skills and memory are off by default so an embedded session is hermetic: it
// does not read or write the machine's shared sparrow state unless you ask it to.
package agent
