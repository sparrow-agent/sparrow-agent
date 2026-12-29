// This file is the headless run driver: the print / stream-json run path
// (US-020) extracted from the CLI dispatch seam (#363). dispatch resolves the
// output mode and the run environment, then hands off to Run, which wires the
// session, prompt, thinking level, and provider credentials into a
// runtime.HeadlessConfig and executes one run. Plugin slash commands and output
// mode parsing live here because they are specific to the headless path.
package headless

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/subagentstatus"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
)

// RunParams carries the resolved inputs for one headless run. Mode and Env are
// resolved by the caller (dispatch) — Mode via ParseOutputMode, Env via
// run.SetupEnv — so their distinct exit codes stay at the call site; Run owns
// the rest of the run lifecycle.
type RunParams struct {
	// WorkspaceApply applies isolated worktree candidate changes after the run
	// (only succeeds without conflicts; otherwise saves a bundle and exits 1).
	WorkspaceApply      bool
	Review              pubconfig.ReviewConfig
	Approve             bool
	BaseURL, Protocol   string
	OverridePrompt      bool
	Mode                runtime.HeadlessMode
	Env                 run.Env
	Prompt              string
	Model               string
	APIKey              string
	ThinkingLevel       string
	GlobalThinkingLevel string
	ResumeID            string
	Start               cli.SessionStartOptions
	ContextWindow       int
	MaxContext          config.MaxContext
	CheckpointReserved  config.IntOrString
	ActiveModelEntry    *config.ModelConfig
}

// Run executes one headless run over p.Prompt, writing agent output to out and
// diagnostics to errOut, and returns a process exit code (0 = success). The run
// is backed by a session so its id appears in the first stream-json event and it
// can be resumed with --resume/--continue; a resumed session seeds its prior
// messages ahead of the new prompt.
func Run(ctx context.Context, p RunParams, out, errOut io.Writer) int {
	env := p.Env
	wsHandled := false
	defer func() {
		if !wsHandled && env.Workspace != nil {
			wctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, _ = env.CloseWorkspace(wctx, false)
		}
	}()
	bashJobs := env.BashJobs
	if bashJobs == nil {
		bashJobs = run.BashJobStoreFromTools(env.Tools)
	}
	if bashJobs != nil {
		defer bashJobs.KillAll()
	}
	// Handle /swarm commands directly in headless mode: informational actions
	// print and exit without a model call, while `/swarm <goal>` runs the
	// coordinator prompt. Under a tool_profile preset, env.Swarm stays set so
	// /swarm still works and attaches the swarm tool only when launched.
	// Explicit --disallowed-tools swarm / --allowed-tools leaves both nil.
	if env.Swarm != nil {
		defer func() {
			if !wsHandled {
				env.CloseSwarm(errOut)
			}
		}()
	}
	if trimmed := strings.TrimSpace(p.Prompt); trimmed == "/swarm" || strings.HasPrefix(trimmed, "/swarm ") {
		args := strings.TrimSpace(strings.TrimPrefix(trimmed, "/swarm"))
		swarmMgr := run.SwarmFromTools(env.Tools)
		if swarmMgr == nil {
			swarmMgr = env.Swarm
		}
		msg, prompt, serr := swarm.ExecuteCommand(swarmMgr, args)
		if serr != nil {
			fmt.Fprintf(errOut, "sparrow: %v\n", serr)
			return 2
		}
		if prompt == "" {
			if msg != "" {
				if p.Mode == runtime.StreamJSONMode {
					data, _ := json.Marshal(map[string]string{"type": "swarm_command", "text": msg})
					fmt.Fprintln(out, string(data))
				} else {
					fmt.Fprintln(out, msg)
				}
			}
			return 0
		}
		if msg != "" {
			fmt.Fprintln(errOut, msg)
		}
		env.Tools, _ = run.EnsureSwarmTool(env.Tools, swarmMgr)
		p.Prompt = prompt
	}
	// Best-effort plugin slash-command support in headless mode: if the prompt is
	// a "/cmd ..." naming a plugin command, invoke it, print its notifications to
	// errOut, and use the returned prompt for this run (appending the raw args if
	// the command produced no prompt). Headless has no turn injection, so
	// appending the returned prompt is the accepted behavior. A non-plugin prompt
	// or unknown command is left untouched.
	headlessPrompt := resolveHeadlessPluginCommand(p.Prompt, env.Plugins, errOut)
	promptContent, refs, err := ui.BuildUserContentWithRefs(headlessPrompt, env.Cwd)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 1
	}

	// Back the headless run with a session so its id appears in the first
	// stream-json event and the run can be resumed with --resume/--continue,
	// matching the interactive REPL and pi/Claude Code. A resumed session seeds
	// its prior messages ahead of the new prompt.
	priorMsgs, hs, err := openHeadlessSession(p.ResumeID, p.Model, env.ProviderName, env.SysPrompt)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 1
	}
	if p.ResumeID == "" {
		if err := p.Start.Apply(hs.store, &hs.header); err != nil {
			fmt.Fprintf(errOut, "sparrow: %v\n", err)
			return 1
		}
	}
	if p.OverridePrompt {
		hs.header.SystemPrompt = env.SysPrompt
	}
	messages := append(priorMsgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: promptContent})
	agentCtx := &agentcore.AgentContext{
		SystemPrompt: hs.header.SystemPrompt,
		Messages:     messages,
		Tools:        env.Tools,
	}

	// Resolve the effective reasoning-effort level through the layered config
	// chain (default < global < project < env < --thinking-level flag).
	thinking, err := run.ResolveThinkingWithGlobal(p.ThinkingLevel, p.GlobalThinkingLevel)
	if err != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", err)
		return 2
	}
	cli.SyncSession(&hs.header, &cli.LiveConfig{Model: p.Model, ProviderName: env.ProviderName, BaseURL: p.BaseURL, Protocol: p.Protocol, ThinkingLevel: thinking, ActiveModelEntry: p.ActiveModelEntry}, agentCtx.SystemPrompt)
	env.SetSubagentThinkingLevel(thinking)

	// Resolve the API key by provider name from the environment (never logged).
	// An explicit --api-key overrides env/config for the resolved provider.
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride(env.ProviderName, p.APIKey)
	runCfg := run.NewConfig(p.Model, env.ProviderName, thinking, env.Provider, creds, run.ToolRegistry(env.Tools), run.RemindersForEnv(env.Tools, env.Memory), env.Schedule)
	window := p.ContextWindow
	if window <= 0 {
		window = cli.ResolveContextWindow(0, 0, env.ProviderName, p.Model, 0)
	}
	var entryComp *pubconfig.CompactionBudget
	var imgLimits *pubconfig.ImageInputLimits
	if p.ActiveModelEntry != nil {
		entryComp = p.ActiveModelEntry.Compaction
		imgLimits = cli.CloneImageLimits(p.ActiveModelEntry.ImageLimits)
	}
	runCfg.ContextWindow = window
	runCfg.Compaction = cli.ResolveCompactionSettings(window, p.MaxContext, p.CheckpointReserved, entryComp)
	temp, topP := cli.ResolveEntrySamplingParams(p.ActiveModelEntry, thinking)
	runCfg.Temperature = temp
	runCfg.TopP = topP
	runCfg.Stream = cli.WithOutputSettings(cli.WrapStreamWithImageLimits(runCfg.Stream, imgLimits), p.ActiveModelEntry)
	env.SetSubagentContext(window, runCfg.Compaction)
	env.SetSubagentModelParams(temp, topP, func(base provider.StreamFn) provider.StreamFn {
		return cli.WithOutputSettings(cli.WrapStreamWithImageLimits(base, imgLimits), p.ActiveModelEntry)
	})
	runCfg.SessionID = hs.header.ID
	tracker := subagentstatus.New(hs.header.ID, env.Cwd)
	defer tracker.Close()
	runCfg.Subagents = tracker
	// Route auto-compaction checkpoints to the shared memory root so a rebuild can
	// recover the pre-watermark prefix (no-op when memory is disabled → empty root).
	runCfg.MemoryRoot = run.MemoryRoot(env.Tools, env.Memory)
	runCfg.OnCompacted = hs.handleCompacted

	// Wire hooks uniformly with every other driver (#425): resolve the trust-gated
	// hook set, install the tool-execution + Stop seams, dispatch SessionStart, and
	// chain the SessionEnd/PreCompact observer onto the plugin event notifier. A
	// malformed hook layer is a config error (exit 2), matching thinking-level.
	source := "startup"
	if p.ResumeID != "" {
		source = "resume"
	}
	set, herr := run.ResolveHookSet(env.Cwd, run.Trusted(env.Cwd))
	if herr != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", herr)
		return 2
	}
	hookProjectDir := env.EffectiveToolRoot()
	hookDeps := run.HookDeps{
		Store: hs.store, SessionID: hs.header.ID, ProjectDir: hookProjectDir, WarnLog: errOut,
		ModelSettings: func() run.HookModelSettings {
			s := run.HookModelSettings{
				Model:        p.Model,
				ProviderName: env.ProviderName,
				Provider:     env.Provider,
				GetAPIKey:    creds.GetAPIKey,
				ProjectDir:   hookProjectDir,
				Tools:        env.Tools,
			}
			if p.ActiveModelEntry != nil {
				s.MaxOutputTokens = p.ActiveModelEntry.MaxOutputTokens
				s.ServiceTier = p.ActiveModelEntry.ServiceTier
			}
			return s
		},
	}
	// Deliver agent lifecycle events to any subscribed plugin (US-017, #133).
	// NewEventNotifier returns nil when no plugin subscribes, so the base handler
	// stays nil in the common no-plugin case.
	var baseOnEvent func(agentcore.AgentEvent)
	if n := plugin.NewEventNotifier(env.Plugins, errOut); n != nil {
		baseOnEvent = n.Handle
	}
	d, onEvent := run.InstallDriverHooks(ctx, &runCfg, set, hookDeps, source, baseOnEvent)
	// Share parent tool hooks (including PreToolUse/PostToolUse from InstallSeams)
	// with task sub-agents and swarm workers.
	env.SetSubagentToolHooks(runCfg.Batch.BeforeToolCall, runCfg.Batch.AfterToolCall)
	// UserPromptSubmit runs before the prompt is handed to the loop: a block aborts
	// the headless run non-zero; additionalContext is injected into this run only.
	if d != nil {
		if block, reason := run.DispatchUserPromptSubmit(ctx, d, &runCfg, hookDeps, headlessPrompt); block {
			fmt.Fprintf(errOut, "sparrow: prompt blocked by hook: %s\n", reason)
			return 1
		}
	}
	if len(refs) > 0 {
		refPaths := make([]string, len(refs))
		for i, ref := range refs {
			refPaths[i] = ref.Path
		}
		agenttool.AllowReadRoots(env.Tools, refPaths...)
	}

	// Optional delivery gate verifies changed Go packages at natural run end in
	// trusted workspaces only. Notices and summary go to errOut so stream-json on
	// stdout stays clean.
	var reviewGate *run.ReviewGateSession
	if p.Review.IsEnabled() {
		toolRoot := env.EffectiveToolRoot()
		reviewGate = run.NewReviewGateSession(true, p.Review.EffectiveLevel(), toolRoot, run.SnapshotRecorderFromTools(env.Tools), func() bool {
			return p.Approve || run.Trusted(env.Cwd)
		})
	}
	reviewGate.Install(&runCfg)

	cfg := runtime.HeadlessConfig{
		Mode: p.Mode,
		Out:  out,
		Run:  runCfg,
	}
	cfg.OnEvent = onEvent
	reviewGate.BeginRun(ctx)
	runErr := runtime.RunHeadless(ctx, agentCtx, cfg)
	for _, notice := range reviewGate.DrainNotices() {
		fmt.Fprintln(errOut, notice)
	}
	if sum := reviewGate.LastSummary(); sum != "" {
		fmt.Fprintln(errOut, sum)
	}
	reviewFailed := reviewGate.VerificationFailed()
	if env.Workspace != nil {
		wsHandled = true
		autoApply := p.WorkspaceApply
		if autoApply && reviewFailed {
			autoApply = false
			fmt.Fprintln(errOut, "sparrow: --workspace-apply refused because delivery review failed; candidate changes left unapplied")
		}
		env.CloseSwarm(errOut)
		wctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		var summary string
		var werr error
		if env.Swarm != nil {
			werr = env.Swarm.WaitForShutdown(wctx)
		}
		if werr != nil {
			summary = fmt.Sprintf("sparrow: workers did not stop; candidate preserved at %s: %v", env.Workspace.Candidate.Dir, werr)
		} else {
			summary, werr = env.Workspace.CloseWithReview(wctx, autoApply, reviewGate)
		}
		cancel()
		if summary != "" {
			fmt.Fprintln(errOut, summary)
		}
		if werr != nil && runErr == nil {
			runErr = werr
		}
	}
	// Persist the run's messages regardless of run outcome so a partial run is
	// still resumable; a persistence failure is reported but does not mask a run
	// error.
	if perr := hs.persist(agentCtx); perr != nil {
		fmt.Fprintf(errOut, "sparrow: warning: could not persist session %s: %v\n", hs.header.ID, perr)
	}
	if runErr != nil {
		fmt.Fprintf(errOut, "sparrow: %v\n", runErr)
		return 1
	}
	if reviewFailed {
		return 1
	}
	return 0
}

// resolveHeadlessPluginCommand gives the headless / print path best-effort
// support for plugin slash commands. When prompt is a "/cmd ..." naming a
// plugin command (from mgr.Commands()), it invokes the command, prints each
// returned notification to notifyOut, and returns the command's returned Prompt
// as the run's prompt. If the command returns no prompt, the raw argument text
// is used instead (so a bare "/cmd" with only notifications still runs
// something sensible rather than an empty prompt). Any other input — a
// non-command, an unknown command, or a call error — leaves prompt unchanged so
// the normal headless run proceeds. mgr may be nil (no plugins).
//
// Headless has no turn-injection loop, so "inject the returned prompt" degrades
// to "use the returned prompt for this run", which the acceptance criteria
// permit.
func resolveHeadlessPluginCommand(prompt string, mgr *plugin.Manager, notifyOut io.Writer) string {
	if mgr == nil || !strings.HasPrefix(strings.TrimLeft(prompt, " \t"), "/") {
		return prompt
	}
	trimmed := strings.TrimLeft(prompt, " \t")[1:]
	name := trimmed
	args := ""
	if i := strings.IndexAny(trimmed, " \t"); i >= 0 {
		name = trimmed[:i]
		args = strings.TrimSpace(trimmed[i+1:])
	}
	for _, pc := range mgr.Commands() {
		if pc.Spec.Name != name {
			continue
		}
		// Encode the raw arg text as a JSON string (never null), matching the
		// host's CommandCallParams.Args contract.
		raw, _ := json.Marshal(args)
		res, err := pc.Plugin.CallCommand(context.Background(), name, json.RawMessage(raw))
		if err != nil {
			fmt.Fprintf(notifyOut, "sparrow: plugin command %q failed: %v\n", name, err)
			return prompt
		}
		for _, n := range res.Notifications {
			if n.Type != "" {
				fmt.Fprintf(notifyOut, "[%s] %s\n", n.Type, n.Message)
			} else {
				fmt.Fprintln(notifyOut, n.Message)
			}
		}
		if res.Prompt != "" {
			return res.Prompt
		}
		return args
	}
	return prompt
}

// ParseOutputMode maps the --output-format flag onto a HeadlessMode, erroring on
// an unknown value.
func ParseOutputMode(outputFmt string) (runtime.HeadlessMode, error) {
	switch outputFmt {
	case "text", "":
		return runtime.PrintMode, nil
	case "stream-json":
		return runtime.StreamJSONMode, nil
	default:
		return 0, fmt.Errorf("unknown --output-format %q (want text|stream-json)", outputFmt)
	}
}
