// This file binds the full-screen TUI to the real agent run seam and the local
// session store (US-009, FR-16/17). It is the TUI counterpart to the REPL's
// replDeps + streamRun + cli.PersistTurn plumbing (internal/cli/repl): it
// assembles an AgentContext + RunConfig from the model's Options, feeds them to
// the event bridge (bridge.go's startRun → runtime.StartRun/DrainStream), and
// persists the growing conversation to ~/.sparrow/sessions after each turn.
//
// It deliberately imports the SHARED lower-level packages the REPL also uses
// (session, runtime, provider, cli, cli/run, cli/headless, cli/ui) rather than
// the repl package itself, so the two entry paths share one store and one
// run-config shape without an import cycle (repl and tui are siblings; prompts
// imports tui, so tui must not reach back into repl/prompts).
package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/btw"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/goal"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/headless"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/prompts"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/memory"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/predict"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/recap"
	"github.com/sparrow-agent/sparrow-agent/internal/review"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	"github.com/sparrow-agent/sparrow-agent/internal/subagentstatus"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
)

// runSession holds the assembled per-session state for a TUI run: the persisted
// store + header, the growing conversation context, the live (mutable) run
// config, and the tool/credential collaborators. It mirrors the subset of
// repl.replDeps the TUI needs, and owns the same session-tree cursor bookkeeping
// (curLeaf / persisted) so each turn is persisted as a branch rather than a
// flattening rewrite.
type runSession struct {
	steering        *cli.Steering
	swarmMgr        *swarm.Manager
	toolPolicy      run.ToolPolicy
	reviewGate      *run.ReviewGateSession
	acceptEngine    *review.AcceptanceEngine
	work            goal.Mode
	planProfile     prompts.PlanProfileSwitcher
	store           *session.Store
	header          session.SessionHeader
	agentCtx        *agentcore.AgentContext
	live            *cli.LiveConfig
	reg             *agenttool.ToolRegistry
	reminders       *runtime.ReminderRegistry
	schedule        *agenttool.Schedule
	creds           *provider.CredentialStore
	subagentTracker *subagentstatus.Tracker
	// plugins is the loaded plugin manager; each run installs a ui/ask handler
	// bound to that run's message channel so plugin tools can prompt the user.
	plugins *plugin.Manager

	// cwd is the directory sparrow was launched in, captured once at session
	// assembly. It is the trust key and the /status environment display.
	cwd string
	// trust persists project-trust decisions (US-018, #134). It is nil when
	// trust is disabled (store could not be loaded / no cwd); when nil /status
	// reports "disabled" and the trust-gated hook layer is skipped.
	trust *trust.Manager
	// slash is the shared slash-command registry the TUI consults exactly as the
	// REPL does. It is assembled per-session against the live config (withSession
	// rebinds the model's registry to this one) so /model switches reach it.
	slash *runtime.SlashRegistry
	// telemetry holds the retained per-run telemetry events (US-001, #291) and
	// the cumulative accumulator that sums metrics across all runs in the
	// session. The run loop folds each run's TelemetryEvent into it; /status
	// reads it back through the Host contract.
	telemetry *cli.TelemetryHolder

	// memoryRoot is the persistent-memory Store root (empty when memory is
	// disabled). It routes auto-compaction checkpoints and /rebuild recovery to
	// <memoryRoot>/sessions/<id>/, the canonical checkpoint location.
	memoryRoot string
	// memstore is the live persistent-memory Store (nil when memory is disabled).
	// It lets /memory inspect entry counts without re-opening the database.
	memstore *memory.Store

	// dispatcher is the session's hook dispatcher, nil when no hooks are
	// configured (FR-18). hookDeps carries the session id / project dir stamped
	// onto every HookInput and hook process environment.
	dispatcher *hooks.Dispatcher
	hookDeps   run.HookDeps
	// Keep the plugin observer separate. Each run binds its own context and session ID.
	baseOnEvent        func(agentcore.AgentEvent)
	observerGeneration atomic.Uint64

	// baseSysPrompt retains the launch system prompt so /clear starts fresh and
	// /resume falls back to it when a stored header has no SystemPrompt.
	baseSysPrompt  string
	resumeConfig   cli.ResumeFunc
	overridePrompt bool

	// curLeaf is the id of the on-disk entry the next turn descends from; persisted
	// is the number of agentCtx.Messages already written. persist() appends only
	// Messages[persisted:] as a branch from curLeaf (see cli.PersistTurn).
	curLeaf     string
	persisted   int
	msgEntryIDs []string
	persistMu   sync.Mutex
	// saved is true once the session exists in the store (loaded on resume or
	// written by persist). resumable() uses it instead of persisted > 0 so a
	// header-only session file is still advertised as resumable.
	saved bool

	// compacted is set when the run loop compacted the context (CompactionEvent):
	// compaction rewrites Messages into a summary + recent tail, which both shrinks
	// the slice below persisted (so an incremental Messages[persisted:] would panic)
	// and invalidates the branch prefix. persist() honors this by re-saving the
	// flattened context linearly and resetting the branch cursor, then clears it.
	compacted bool

	// cancelRun cancels the in-flight run's context; startRun sets it and the
	// two-stage interrupt (Model.interruptFn → interrupt) calls it. It is nil
	// before the first run and after a run is cancelled.
	cancelRun context.CancelFunc

	// lastBtw is the /btw side thread's context from this process and
	// lastBtwBase the background-message index it diverged from. Both are
	// carried on the Host contract for parity with the REPL; the TUI does not
	// run /btw today, so they stay nil/0.
	lastBtw     *agentcore.AgentContext
	lastBtwBase int
	// idleMsgs is a stable snapshot used when /btw starts during a main run.
	idleMsgs agentcore.MessageList

	// remote owns the running remote-control server+bridge (remotecontrol.go),
	// nil when /remote-control is off. buildConfig reads it to install the remote
	// confirm seam so risky tool calls route to the paired browser while connected.
	remote           *remoteSession
	setSubagentHooks func(agentcore.BeforeToolCallFunc, agentcore.AfterToolCallFunc)

	// startupWarnings captures non-fatal slash/session diagnostics produced while
	// assembling the session so the TUI renders them once in the transcript.
	startupWarnings []string
}

// newRunSession assembles the run session from the resolved Options, opening the
// shared ~/.sparrow/sessions store. When Options carries a ResumeID it loads that
// session's entries and rebuilds the context (the returned history seeds the
// replayed transcript); otherwise it starts a fresh session with a new header.
// It is the production entry; newRunSessionWithStore holds the store-agnostic
// core so tests can drive it against a temp-dir store.
func newRunSession(opts Options) (*runSession, []agentcore.Message, error) {
	store, err := headless.SessionStore()
	if err != nil {
		return nil, nil, err
	}
	return newRunSessionWithStore(store, opts)
}

// newRunSessionWithStore is the store-agnostic core of newRunSession: given an
// already-opened store it resolves resume-vs-fresh, builds the live config and
// collaborators, and returns the session plus the resumed history (nil for a
// fresh session).
func newRunSessionWithStore(store *session.Store, opts Options) (*runSession, []agentcore.Message, error) {
	creds := cli.NewCredentialStore(opts.ProviderName, opts.APIKey, opts.APIKeySource, opts.ActiveCredential)

	// cwd is the launch directory, captured once: it stamps fresh sessions, is
	// the trust key, and feeds /status's environment section and the hook layer.
	cwd, _ := os.Getwd()

	now := time.Now().UTC()
	var (
		agentCtx    *agentcore.AgentContext
		header      session.SessionHeader
		history     []agentcore.Message
		curLeaf     string
		msgEntryIDs []string
		saved       bool
	)
	if opts.ResumeID != "" {
		h, msgs, ids, leaf, err := store.LoadActiveBranchWithIDs(opts.ResumeID, "")
		if err != nil {
			return nil, nil, err
		}
		curLeaf = leaf
		msgEntryIDs = ids
		header = h
		saved = true
		sysPrompt := h.SystemPrompt
		if opts.OverridePrompt || sysPrompt == "" {
			sysPrompt = opts.SysPrompt
		}
		agentCtx = &agentcore.AgentContext{SystemPrompt: sysPrompt, Messages: msgs, Tools: opts.Tools}
		history = msgs
	} else {
		agentCtx = &agentcore.AgentContext{SystemPrompt: opts.SysPrompt, Tools: opts.Tools}
		// Stamp the launch directory onto a fresh session (#526/#524) so the
		// session is attributed to a project and a later /dream pass can distill it
		// under the right scope, mirroring headless/REPL. An unresolvable cwd
		// yields "" (session stays unattributed) rather than aborting.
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
			return nil, nil, err
		}
		saved = opts.Start.ID != ""
	}

	live := cli.NewLiveConfig(opts.liveConfigParams())
	live.ConfigPath = defaultConfigPath()
	if live.OnModelSwitch != nil {
		live.OnModelSwitch(live, creds)
	}

	// Project trust (US-018, #134): load the persisted trust store for the
	// launch directory, mirroring the REPL. A load failure (or an unresolvable
	// cwd) is non-fatal: trust is disabled (mgr stays nil) and the TUI still
	// runs — the store is surfaced rather than silently overwritten.
	mgr, mgrErr := trust.NewManager(trust.DefaultPath())
	if mgrErr != nil {
		fmt.Fprintf(os.Stderr, "sparrow: trust store unavailable, trust disabled: %v\n", mgrErr)
		mgr = nil
	}
	if cwd == "" && mgr != nil {
		fmt.Fprintf(os.Stderr, "sparrow: cannot resolve working directory, trust disabled\n")
		mgr = nil
	}

	if opts.Approve && mgr != nil && cwd != "" {
		mgr.SetSessionTrust(cwd)
	}
	slash, slashWarnings := newSlashRegistryWithWarnings(opts, live, creds)
	memstore := opts.Memory
	if memstore == nil {
		memstore = run.MemoryStoreFromTools(opts.Tools)
	}
	sched := agenttool.ScheduleFromTools(opts.Tools)
	sched.SetIdleWakeup(true)
	s := &runSession{
		store:            store,
		setSubagentHooks: opts.SetSubagentHooks,
		header:           header,
		agentCtx:         agentCtx,
		live:             live,
		reg:              run.ToolRegistry(opts.Tools),
		reminders:        run.RemindersForEnv(opts.Tools, opts.Memory),
		schedule:         sched,
		creds:            creds,
		subagentTracker:  subagentstatus.New(header.ID, cwd),
		cwd:              cwd,
		trust:            mgr,
		slash:            slash,
		telemetry:        cli.NewTelemetryHolder(),
		curLeaf:          curLeaf,
		persisted:        len(history),
		msgEntryIDs:      msgEntryIDs,
		saved:            saved,
		memoryRoot:       run.MemoryRoot(opts.Tools, opts.Memory),
		memstore:         memstore,
		baseSysPrompt:    opts.SysPrompt,
		resumeConfig:     opts.ResumeConfig,
		overridePrompt:   opts.OverridePrompt,
		startupWarnings:  slashWarnings,
		toolPolicy:       opts.ToolPolicy,
		plugins:          opts.Plugins,
	}
	// /trust is a per-session command (its closure captures mgr + cwd), so it is
	// registered here rather than in newSlashRegistry. A nil mgr is a no-op.
	trust.RegisterCommand(s.slash, mgr, cwd)
	run.RegisterHooksCommand(s.slash, cwd, func() bool { return mgr != nil && mgr.IsTrusted(cwd) })
	run.RegisterWorkspaceCommand(s.slash, opts.Workspace)
	s.swarmMgr = run.SwarmFromTools(opts.Tools)
	if s.swarmMgr == nil {
		s.swarmMgr = opts.Swarm
	}

	// Wire hooks uniformly with every other driver (#425): resolve the trust-gated
	// hook set, build the dispatcher, dispatch SessionStart once, and compose the
	// SessionEnd/PreCompact observer with the plugin notifier. Trust is granted by
	// --approve (Options.Approve) or the shared trust store; project-layer hooks
	// only apply when trusted (FR-14). A malformed hook layer disables hooks with a
	// warning rather than failing the TUI launch.
	hookProjectDir := cwd
	if opts.Workspace != nil {
		hookProjectDir = opts.Workspace.ToolRoot()
	}
	s.hookDeps = run.HookDeps{Store: store, SessionID: header.ID, ProjectDir: hookProjectDir, WarnLog: os.Stderr, ModelSettings: cli.HookModelSettingsFromLive(s.live, s.creds, opts.Tools, hookProjectDir)}
	if opts.Review.IsEnabled() {
		toolRoot := s.cwd
		if opts.Workspace != nil && opts.Workspace.ToolRoot() != "" {
			toolRoot = opts.Workspace.ToolRoot()
		}
		s.reviewGate = run.NewReviewGateSession(true, opts.Review.EffectiveLevel(), toolRoot, run.SnapshotRecorderFromTools(opts.Tools), func() bool {
			return s.trust != nil && s.trust.IsTrusted(s.cwd)
		})
	}
	if s.acceptEngine == nil {
		toolRoot := s.cwd
		if opts.Workspace != nil && opts.Workspace.ToolRoot() != "" {
			toolRoot = opts.Workspace.ToolRoot()
		}
		s.acceptEngine = review.NewAcceptanceEngine(review.GateConfig{Cwd: toolRoot, TrustCwd: s.cwd, ManualOnly: true})
	}
	trusted := mgr != nil && mgr.IsTrusted(cwd)
	if n := plugin.NewEventNotifier(opts.Plugins, os.Stderr); n != nil {
		s.baseOnEvent = n.Handle
	}
	if set, err := run.ResolveHookSet(cwd, trusted); err != nil {
		fmt.Fprintf(os.Stderr, "sparrow: hooks disabled: %v\n", err)
	} else if d := run.BuildDispatcher(set, s.hookDeps); d != nil {
		s.dispatcher = d
		s.rebindSessionHooks(sessionStartSource(opts))
	}
	if opts.ResumeID != "" {
		if st, found := cli.LoadPlanState(store, header.ID, curLeaf); found {
			s.work.RestorePersistedState(st)
			if s.work.Plan {
				if _, pErr := s.planProfile.ApplyPlanEnter(s.live, s.creds, s.work.UserOverrodeModel(), s.work.UserOverrodeThinking()); pErr != nil {
					s.work.Plan = false
				}
			}
		}
	}
	return s, history, nil
}

// rebindSessionHooks updates hookDeps.SessionID to the active session, drops
// stale one-shot reminders from the prior session, fires SessionStart with
// source ("startup", "clear", or "resume"), so
// SessionEnd/PreCompact hooks observe the new session ID.
func (s *runSession) rebindSessionHooks(source string) {
	s.observerGeneration.Add(1)
	// Cancel/wait all swarm workers and clean isolated worktrees from the old
	// chat session before rebinding the sub-agent tracker to the new session ID.
	if s.swarmMgr != nil && source != "startup" {
		s.swarmMgr.Reset()
	}
	s.hookDeps.SessionID = s.header.ID
	s.subagentTracker = subagentstatus.Rebind(s.subagentTracker, s.hookDeps.SessionID, s.cwd)
	if s.reminders != nil {
		s.reminders.DropOneShots()
	}
	if s.dispatcher != nil {
		if s.reminders == nil {
			s.reminders = runtime.NewReminderRegistry()
		}
		ssCfg := runtime.RunConfig{Reminders: s.reminders}
		run.DispatchSessionStart(context.Background(), s.dispatcher, &ssCfg, s.hookDeps, source)
		s.reminders = ssCfg.Reminders
	}
}

// persistPlanState appends the current sparrow.plan_state entry when the
// session is already persisted on disk.
func (s *runSession) persistPlanState() error {
	if s == nil || s.store == nil || s.store.Public() == nil || s.header.ID == "" {
		return nil
	}
	s.persistMu.Lock()
	saved := s.saved
	id := s.header.ID
	leaf := s.curLeaf
	s.persistMu.Unlock()
	if !saved {
		return nil
	}
	newLeaf, err := cli.PersistPlanState(s.store, id, leaf, s.work.PersistedState())
	if err != nil {
		return err
	}
	s.persistMu.Lock()
	s.curLeaf = newLeaf
	s.persistMu.Unlock()
	return nil
}

// startFreshPlanSession flushes and exits Plan mode on the current planning
// session (so it remains resumable in /resume), then initializes a fresh linked
// session with Header.ParentSession set to the originating session ID.
func (s *runSession) startFreshPlanSession(oldID string) (string, error) {
	if s == nil {
		return "", nil
	}
	if err := s.persist(); err != nil {
		return "", err
	}
	if s.saved && s.store != nil && s.store.Public() != nil && s.header.ID != "" {
		exited := s.work.PersistedState()
		exited.Mode = internalplan.ModeDefault
		s.persistMu.Lock()
		leaf := s.curLeaf
		id := s.header.ID
		s.persistMu.Unlock()
		if _, err := cli.PersistPlanState(s.store, id, leaf, exited); err != nil {
			return "", err
		}
	}
	now := time.Now().UTC()
	newID := cli.NextUniqueSessionID(s.store, oldID, now)
	model := s.header.Model
	providerName := s.header.Provider
	if s.live != nil {
		model = s.live.Model
		providerName = s.live.ProviderName
	}
	s.persistMu.Lock()
	s.header = session.SessionHeader{
		ID:            newID,
		ParentSession: oldID,
		CreatedAt:     now,
		UpdatedAt:     now,
		Model:         model,
		Provider:      providerName,
		SystemPrompt:  s.baseSysPrompt,
		Cwd:           s.cwd,
	}
	if s.agentCtx != nil {
		s.agentCtx.SystemPrompt = s.baseSysPrompt
		s.agentCtx.Messages = nil
	}
	s.curLeaf = ""
	s.persisted = 0
	s.msgEntryIDs = nil
	s.saved = false
	s.compacted = false
	s.persistMu.Unlock()
	if s.agentCtx != nil {
		run.SnapshotRecorderFromTools(s.agentCtx.Tools).Reset()
	}
	s.steering.Close()
	s.steering = nil
	s.work.RestorePersistedState(internalplan.PersistedState{Mode: internalplan.ModeDefault})
	if s.work.State != nil {
		s.work.State.Clear()
	}
	s.lastBtw = nil
	s.lastBtwBase = 0
	if s.telemetry != nil {
		s.telemetry.Reset()
	}
	if s.schedule != nil {
		s.schedule.Reset()
	}
	s.rebindSessionHooks("clear")
	return newID, nil
}

func (s *runSession) runObserver(ctx context.Context) func(agentcore.AgentEvent) {
	if s.dispatcher == nil {
		return s.baseOnEvent
	}
	n := hooks.NewHookNotifier(s.dispatcher, s.hookDeps.SessionID, s.hookDeps.ProjectDir, ctx)
	generation := s.observerGeneration.Load()
	return chainTUIEvent(s.baseOnEvent, func(ev agentcore.AgentEvent) {
		if s.observerGeneration.Load() == generation {
			n.Handle(ev)
		}
	})
}

// clear persists any unsaved messages from the current session, starts a fresh
// session with a unique ID, resets context/cursors/telemetry/btw state, and
// rebinds session hooks with source "clear".
func (s *runSession) clear() (string, error) {
	persistErr := s.persist()
	now := time.Now().UTC()
	newID := cli.NextUniqueSessionID(s.store, s.header.ID, now)
	model := s.header.Model
	providerName := s.header.Provider
	if s.live != nil {
		model = s.live.Model
		providerName = s.live.ProviderName
	}
	s.persistMu.Lock()
	s.header = session.SessionHeader{
		ID:           newID,
		CreatedAt:    now,
		UpdatedAt:    now,
		Model:        model,
		Provider:     providerName,
		SystemPrompt: s.baseSysPrompt,
		Cwd:          s.cwd,
	}
	if s.agentCtx != nil {
		s.agentCtx.SystemPrompt = s.baseSysPrompt
		s.agentCtx.Messages = nil
	}
	s.curLeaf = ""
	s.persisted = 0
	s.msgEntryIDs = nil
	s.saved = false
	s.compacted = false
	s.persistMu.Unlock()
	if s.agentCtx != nil {
		run.SnapshotRecorderFromTools(s.agentCtx.Tools).Reset()
	}
	s.steering.Close()
	s.steering = nil
	s.planProfile.ApplyPlanExit(s.live, s.creds, s.work.UserOverrodeModel(), s.work.UserOverrodeThinking())
	s.work = goal.Mode{}
	s.lastBtw = nil
	s.lastBtwBase = 0
	if s.telemetry != nil {
		s.telemetry.Reset()
	}
	if s.schedule != nil {
		s.schedule.Reset()
	}
	s.rebindSessionHooks("clear")
	return newID, persistErr
}

// resume switches the live session to targetID's active branch, resets
// per-session transient state (telemetry, btw), and rebinds hooks with source
// "resume".
func (s *runSession) resume(targetID string) (session.SessionHeader, agentcore.MessageList, error) {
	h, msgs, ids, leaf, err := s.store.LoadActiveBranchWithIDs(targetID, "")
	if err != nil {
		return session.SessionHeader{}, nil, err
	}
	configReloaded := false
	if s.resumeConfig != nil {
		if err := s.resumeConfig(h, s.live, s.creds); err != nil {
			return session.SessionHeader{}, nil, err
		}
		configReloaded = true
	}
	s.persistMu.Lock()
	s.header = h
	if s.agentCtx != nil {
		s.agentCtx.Messages = msgs
		s.agentCtx.SystemPrompt = firstNonEmpty(h.SystemPrompt, s.baseSysPrompt)
		if s.overridePrompt {
			s.agentCtx.SystemPrompt = s.baseSysPrompt
		}
	}
	s.curLeaf = leaf
	s.msgEntryIDs = ids
	s.persisted = len(msgs)
	s.saved = true
	s.compacted = false
	s.persistMu.Unlock()
	if s.agentCtx != nil {
		run.SnapshotRecorderFromTools(s.agentCtx.Tools).Reset()
	}
	s.steering.Close()
	s.steering = nil
	if configReloaded {
		// resumeConfig already loaded the target session's model/provider/thinking;
		// discard the old session's Plan snapshot instead of reverting live back to it.
		s.planProfile.Reset()
		if s.live != nil {
			s.live.PrePlanHeader = nil
		}
	} else if s.work.Plan {
		s.planProfile.ApplyPlanExit(s.live, s.creds, s.work.UserOverrodeModel(), s.work.UserOverrodeThinking())
	} else {
		s.planProfile.Reset()
		if s.live != nil {
			s.live.PrePlanHeader = nil
		}
	}
	s.work = goal.Mode{}
	if st, found := cli.LoadPlanState(s.store, h.ID, leaf); found {
		s.work.RestorePersistedState(st)
		if s.work.Plan {
			if _, pErr := s.planProfile.ApplyPlanEnter(s.live, s.creds, s.work.UserOverrodeModel(), s.work.UserOverrodeThinking()); pErr != nil {
				s.work.Plan = false
			}
		}
	}
	s.lastBtw = nil
	s.lastBtwBase = 0
	if s.telemetry != nil {
		s.telemetry.Reset()
	}
	if s.schedule != nil {
		s.schedule.Reset()
	}
	s.rebindSessionHooks("resume")
	return h, msgs, nil
}

// rename updates the current session's title. When the session is already
// persisted on disk, it writes the title into the session header first and
// updates the in-memory title only after persistence succeeds.
func (s *runSession) rename(title string) error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if s.saved && s.store != nil && s.store.Public() != nil {
		if err := s.store.Public().UpdateTitle(s.header.ID, title); err != nil {
			return err
		}
	}
	s.header.Title = title
	return nil
}

// sessionStartSource maps the resolved run options to the SessionStart source
// tag: "resume" when continuing an existing session, "startup" otherwise.
func sessionStartSource(opts Options) string {
	if opts.ResumeID != "" {
		return "resume"
	}
	return "startup"
}

// chainTUIEvent composes the plugin notifier with the hook notifier into one
// observer; a nil operand is identity.
func chainTUIEvent(prev, next func(agentcore.AgentEvent)) func(agentcore.AgentEvent) {
	if prev == nil {
		return next
	}
	if next == nil {
		return prev
	}
	return func(ev agentcore.AgentEvent) {
		prev(ev)
		next(ev)
	}
}

// buildConfig applies the same approval and hook chain to the parent and its tasks.
func (s *runSession) buildConfig() runtime.RunConfig {
	temp, topP := s.live.SamplingParams()
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         s.live.Model,
			Provider:      s.live.ProviderName,
			ThinkingLevel: s.live.ThinkingLevel,
			Temperature:   temp,
			TopP:          topP,
			Stream:        s.live.StreamFn(),
			GetAPIKey:     s.creds.GetAPIKey,
			ContextWindow: s.live.ContextWindow,
			Compaction:    s.live.CompactionSettings(),
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{
				Registry: s.reg,
			},
		},
		Reminders:   s.reminders,
		SessionID:   s.header.ID,
		Subagents:   s.subagentTracker,
		MemoryRoot:  s.memoryRoot,
		OnCompacted: s.handleCompacted,
	}
	// Install confirmation first so InstallSeams chains PreToolUse after it.
	cfg.Batch.BeforeToolCall = remoteConfirmSeam(s.remote, s.trust, s.cwd)
	// Per-turn wiring of the tool-execution + Stop seams; nil dispatcher is a
	// no-op so the hot path pays nothing when no hooks are configured (FR-18).
	if s.dispatcher != nil {
		run.InstallSeams(&cfg, s.dispatcher, s.hookDeps)
	}
	if s.setSubagentHooks != nil {
		s.setSubagentHooks(cfg.Batch.BeforeToolCall, cfg.Batch.AfterToolCall)
	}
	// Due session-local reminders ride the follow-up seam (issue #565); a nil
	// scheduler (no schedule_* tools) leaves the seam unwired.
	if s.schedule != nil {
		cfg.GetFollowUpMessages = s.schedule.FollowUpMessages
	}
	s.reviewGate.Install(&cfg)
	return cfg
}

// compactCmd runs a manual /compact off the tea loop and yields compactDoneMsg.
func (s *runSession) compactCmd() tea.Cmd {
	return func() tea.Msg {
		summary, err := s.compact()
		return compactDoneMsg{summary: summary, err: err}
	}
}

// compact summarizes and compacts the active conversation context, mirroring
// the REPL's runManualCompact.
func (s *runSession) compact() (string, error) {
	if err := s.persist(); err != nil {
		return "", fmt.Errorf("session persist before compact: %w", err)
	}
	msgs := s.agentCtx.Messages
	settings := s.live.CompactionSettings()
	before := compaction.EstimateContextTokens(msgs).Tokens

	stream := s.live.StreamFn()
	model := provider.Model{Provider: s.live.ProviderName, ID: s.live.Model, ContextWindow: s.live.ContextWindow}
	scfg := provider.StreamConfig{}
	if s.creds != nil {
		scfg.APIKey, scfg.OAuth = provider.StreamKey(context.Background(), s.live.ProviderName, "", s.creds.GetAPIKey)
	}
	prevIdx, prevDetails, prevSummary := compaction.FindPreviousCompaction(msgs)
	res, err := compaction.Compact(context.Background(), stream, model, msgs, settings, prevIdx, prevDetails, prevSummary, scfg)
	if err != nil {
		return "", err
	}
	if res == nil {
		return fmt.Sprintf("nothing to compact (%d tokens, %d messages)", before, len(msgs)), nil
	}
	now := time.Now().UnixMilli()
	s.handleCompacted(msgs, res, now)
	rebuilt := res.RebuildContext(msgs, now)
	s.agentCtx.Messages = rebuilt
	after := compaction.EstimateContextTokens(rebuilt).Tokens
	summarized := len(msgs) - (len(rebuilt) - 1)
	return fmt.Sprintf("compacted: %d → %d tokens, summarized %d messages, kept %d",
		before, after, summarized, len(rebuilt)-1), nil
}

// rebuildDoneMsg reports the outcome of a manual /rebuild to the model: summary
// is the status line to show in the transcript, err is set when the rebuild
// failed (the context is then left unchanged).
type rebuildDoneMsg struct {
	summary string
	err     error
}

// rebuildCmd runs a context rebuild off the tea loop (the no-checkpoint fallback
// makes a summarization LLM call, so it must not block the UI goroutine) and
// yields a rebuildDoneMsg the model folds into the transcript. It mirrors the
// REPL's runManualRebuild.
func (s *runSession) rebuildCmd() tea.Cmd {
	// Snapshot remote dispatch and confirmation state on the UI goroutine.
	cfg := s.buildConfig()
	return func() tea.Msg {
		summary, err := s.rebuild(cfg)
		return rebuildDoneMsg{summary: summary, err: err}
	}
}

// recapCmd snapshots the live request settings and conversation on the tea
// goroutine, then runs one isolated recap request off the UI goroutine. The
// snapshot keeps a concurrent /model switch or new turn from racing with it.
func (s *runSession) recapCmd(turns int, auto bool, reqSeq int) tea.Cmd {
	live := *s.live
	msgs := append(agentcore.MessageList(nil), s.agentCtx.Messages...)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), recap.RequestTimeout)
		defer cancel()
		text, err := recap.Generate(ctx, cli.BuildRecapConfig(ctx, &live, s.creds), msgs)
		return recapDoneMsg{text: text, err: err, auto: auto, turns: turns, reqSeq: reqSeq}
	}
}

// predictPromptCmd snapshots the live request settings and conversation on the
// tea goroutine, then runs one isolated prediction request off the UI goroutine.
// Historical style sources are sampled only when withStyle is true, and only
// inside the background command.
func (s *runSession) predictPromptCmd(seq int, withStyle bool) tea.Cmd {
	live := *s.live
	msgs := append(agentcore.MessageList(nil), s.agentCtx.Messages...)
	store, cwd, sessionID, mem := s.store, s.cwd, s.header.ID, s.memstore
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), predict.RequestTimeout)
		defer cancel()
		cfg := cli.BuildPredictConfig(ctx, &live, s.creds)
		if withStyle {
			cfg.Style = predict.CollectStyle(ctx, cli.PredictStyleSources(mem, store, cwd, sessionID), msgs)
		}
		text, err := predict.Generate(ctx, cfg, msgs)
		return predictionDoneMsg{text: text, err: err, seq: seq}
	}
}

// rebuild reconstructs the shared context from the session's persisted checkpoint
// (collapsing the pre-watermark prefix to the checkpoint summary and preserving
// the recent tail verbatim), falling back to lossy compaction when no checkpoint
// exists. It replaces agentCtx.Messages in place on success and flags compacted
// so persist() re-saves the flattened context linearly (as after a /compact).
func (s *runSession) rebuild(cfg runtime.RunConfig) (string, error) {
	msgs := s.agentCtx.Messages
	before := compaction.EstimateContextTokens(msgs).Tokens
	// Checkpoints live under <memoryRoot>/sessions/<id>/; recover from the same
	// root the loop writes to. Empty when memory is disabled — RebuildFromCheckpoint
	// then falls back to lossy compaction.
	memoryRoot := s.memoryRoot
	res, err := runtime.RebuildFromCheckpoint(context.Background(), msgs, s.header.ID, memoryRoot, &cfg, nil)
	if err != nil {
		return "", err
	}
	if res.NoOp {
		return fmt.Sprintf("nothing to rebuild (%d tokens, %d messages)", before, len(msgs)), nil
	}
	s.persistMu.Lock()
	s.agentCtx.Messages = res.Messages
	s.compacted = true
	s.persistMu.Unlock()
	source := "checkpoint"
	if !res.FromCheckpoint {
		source = "compaction (no checkpoint)"
	}
	return fmt.Sprintf("context rebuilt from %s: %d → %d tokens, collapsed %d messages, kept %d",
		source, res.TokensBefore, res.TokensAfter, res.SummarizedCount, res.KeptCount), nil
}

func (s *runSession) syncIdleMessages() {
	msgs := make(agentcore.MessageList, len(s.agentCtx.Messages))
	copy(msgs, s.agentCtx.Messages)
	s.idleMsgs = msgs
}

// btwDoneMsg carries an isolated TUI /btw result back to the tea goroutine.
type btwDoneMsg struct {
	seq                       uint64
	question, answer, warning string
	err                       error
	side                      *agentcore.AgentContext
	base                      int
}

const btwRequestTimeout = 2 * time.Minute

func (s *runSession) btwCmd(ctx context.Context, question string, mainRunning bool, seq uint64) tea.Cmd {
	var warnBuf bytes.Buffer
	settings := btw.ResolveBtwSettings(&warnBuf, s)
	warning := strings.TrimSpace(warnBuf.String())
	srcMsgs := s.idleMsgs
	if !mainRunning {
		srcMsgs = s.agentCtx.Messages
	}
	msgs := make(agentcore.MessageList, len(srcMsgs))
	copy(msgs, srcMsgs)
	base := len(msgs)
	side := &agentcore.AgentContext{SystemPrompt: s.agentCtx.SystemPrompt, Messages: msgs, Tools: s.agentCtx.Tools}
	content, refs, err := ui.BuildUserContentWithRefs(question, s.cwd)
	if err != nil {
		return func() tea.Msg {
			return btwDoneMsg{seq: seq, question: question, warning: warning, err: err}
		}
	}
	if s.reg != nil && len(refs) > 0 {
		refPaths := make([]string, len(refs))
		for i, ref := range refs {
			refPaths[i] = ref.Path
		}
		agenttool.AllowReadRoots(s.reg.List(), refPaths...)
	}
	side.Messages = append(side.Messages, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: content})

	ctxWindow := settings.Window()
	if ctxWindow == 0 && s.live != nil {
		ctxWindow = s.live.ContextWindow
	}
	entry := settings.Entry()
	var entryComp *pubconfig.CompactionBudget
	var imgLimits *pubconfig.ImageInputLimits
	if entry != nil {
		entryComp = entry.Compaction
		imgLimits = cli.CloneImageLimits(entry.ImageLimits)
	}
	temp, topP := cli.ResolveEntrySamplingParams(entry, settings.ThinkingLevel)
	comp := compaction.DefaultCompactionSettings
	if s.live != nil {
		comp = cli.ResolveCompactionSettings(ctxWindow, s.live.MaxContext, s.live.CheckpointReserved, entryComp)
	}
	streamFn := cli.WithOutputSettings(cli.WrapStreamWithImageLimits(provider.StreamFnFromProvider(settings.Provider), imgLimits), entry)
	creds := s.creds
	if settings.Creds() != nil {
		creds = settings.Creds()
	}
	var getAPIKey func(context.Context, string) string
	if creds != nil {
		getAPIKey = creds.GetAPIKey
	}

	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{Model: settings.Model, Provider: settings.ProviderName, ThinkingLevel: settings.ThinkingLevel, Temperature: temp, TopP: topP, Stream: streamFn, GetAPIKey: getAPIKey, ContextWindow: ctxWindow, Compaction: comp},
		Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: s.reg}},
		Reminders:  s.reminders,
	}
	cfg.Batch.BeforeToolCall = remoteConfirmSeam(s.remote, s.trust, s.cwd)
	if s.dispatcher != nil {
		run.InstallSeams(&cfg, s.dispatcher, s.hookDeps)
	}
	if s.setSubagentHooks != nil {
		s.setSubagentHooks(cfg.Batch.BeforeToolCall, cfg.Batch.AfterToolCall)
	}

	return func() tea.Msg {
		stream := runtime.StartRun(ctx, side, cfg)
		var out strings.Builder
		var turnErr string
		lastMsg, runErr := runtime.DrainStream(ctx, stream, runtime.StreamHandler{
			OnText: func(delta string) { out.WriteString(delta) },
			OnTurnEnd: func(msg agentcore.AssistantMessage, _ []agentcore.ToolResultMessage) {
				if msg.StopReason == agentcore.StopReasonError && strings.TrimSpace(msg.ErrorMessage) != "" {
					turnErr = strings.TrimSpace(msg.ErrorMessage)
				}
				if out.Len() == 0 {
					out.WriteString(agentcore.ContentToText(msg.Content))
				}
			},
		})
		if out.Len() == 0 && lastMsg != nil {
			out.WriteString(agentcore.ContentToText(lastMsg.Content))
		}
		if runErr == nil && turnErr != "" {
			runErr = fmt.Errorf("%s", turnErr)
		}
		return btwDoneMsg{seq: seq, question: question, answer: strings.TrimSpace(out.String()), warning: warning, err: runErr, side: side, base: base}
	}
}

// prompt to the growing context as a user message, then hands the context and a
// freshly-built config to the event bridge (bridge.startRun → runtime.StartRun +
// DrainStream on a goroutine), returning the bridge channel and the first
// waitForEvent Cmd so Update can pump the run's events. The context grows in
// place (agentCtx is a pointer), so the next turn continues the conversation.
func (s *runSession) startRun(prompt string) (chan tea.Msg, tea.Cmd) {
	return s.startRunWithMode(prompt, false)
}

func (s *runSession) startReminderRun(prompt string) (chan tea.Msg, tea.Cmd) {
	return s.startRunWithMode(prompt, true)
}

func (s *runSession) startRunWithMode(prompt string, plainText bool) (chan tea.Msg, tea.Cmd) {
	s.syncIdleMessages()
	var (
		content agentcore.ContentList
		refs    []ui.ReferencedPath
		err     error
	)
	if plainText {
		// Reminders come from model-supplied tool args, not user input: keep
		// them strictly plain text so @path/@image cannot expand or widen
		// dynamic read roots (matching FollowUpMessages during busy runs).
		content = agentcore.ContentList{agentcore.NewTextContent(prompt)}
	} else {
		content, refs, err = ui.BuildUserContentWithRefs(prompt, s.cwd)
		if err != nil {
			// A malformed image reference must not swallow the turn: fall back to the
			// raw prompt as plain text so the run still starts.
			content = agentcore.ContentList{agentcore.NewTextContent(prompt)}
			refs = nil
		}
	}
	// UserPromptSubmit runs before the prompt is committed to the context: a block
	// aborts the turn (emitting a runEndMsg carrying the reason) without leaving a
	// dangling user message; additionalContext is injected into this turn only.
	if s.dispatcher != nil {
		pc := runtime.RunConfig{Reminders: s.reminders}
		if block, reason := run.DispatchUserPromptSubmit(context.Background(), s.dispatcher, &pc, s.hookDeps, prompt); block {
			ch := newEventChan()
			go func() { ch <- runEndMsg{err: fmt.Errorf("prompt blocked by hook: %s", reason)} }()
			return ch, waitForEvent(ch)
		}
		s.reminders = pc.Reminders
	}
	if s.reg != nil && len(refs) > 0 {
		refPaths := make([]string, len(refs))
		for i, ref := range refs {
			refPaths[i] = ref.Path
		}
		agenttool.AllowReadRoots(s.reg.List(), refPaths...)
	}
	s.agentCtx.Messages = append(s.agentCtx.Messages, agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   content,
	})
	// Use a cancellable context so the two-stage interrupt (FR-14) can stop this
	// run: cancelling propagates through StartRun/DrainStream, which then emits a
	// runEndMsg and the model returns to idle.
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelRun = cancel
	cfg := s.buildConfig()
	s.steering = &cli.Steering{}
	toolRoot := s.hookDeps.ProjectDir
	if toolRoot == "" {
		toolRoot = s.cwd
	}
	ch := newEventChan()
	askHandler := tuiAskUserHandler(ctx, ch)
	s.work.ConfigureWithPlanFallback(&cfg, s.agentCtx, func() []agentcore.AgentTool {
		fb := run.PlanModeFallbackToolsForPolicy(toolRoot, s.toolPolicy)
		agenttool.SetAskUserHandler(fb, askHandler, agenttool.DefaultUserInputTimeout)
		return fb
	})
	s.installAskUserHandler(askHandler)
	s.steering.Install(&cfg)
	s.reviewGate.BeginRun(ctx)
	if s.acceptEngine != nil && !plainText {
		// Reminder-driven runs are system prompts, not user coding tasks: they
		// must not replace the task baseline that /verify compares against.
		s.acceptEngine.Start(ctx, s.header.ID, "", prompt, cli.CanVerifyProject(s))
	}
	go pump(ctx, ch, s.agentCtx, cfg, s.runObserver(ctx))
	s.installPluginAsker(ctx, ch)
	return ch, waitForEvent(ch)
}

// ensureSwarmTool attaches the swarm coordinator tool on demand when /swarm
// launches under a tool_profile preset that omits swarm from normal turns.
func (s *runSession) ensureSwarmTool() {
	if s == nil || s.swarmMgr == nil || s.agentCtx == nil {
		return
	}
	if updated, added := run.EnsureSwarmTool(s.agentCtx.Tools, s.swarmMgr); added {
		s.agentCtx.Tools = updated
		if s.reg != nil {
			_ = s.reg.Register(s.swarmMgr.Tool())
		}
	}
}

// interrupt cancels the in-flight run, if any. It is bound to Model.interruptFn
// by withSession so pressing Esc / Ctrl+C while running stops the current run
// instead of quitting the program (FR-14). Safe to call when no run is active.
func (s *runSession) interrupt() {
	if s.cancelRun != nil {
		s.steering.Close()
		s.cancelRun()
	}
}

// sanitizeInterrupted cleans up any dangling ToolCallContent blocks left at the
// tail of agentCtx.Messages if an in-flight turn was interrupted mid-stream.
func (s *runSession) sanitizeInterrupted() {
	if s == nil || s.agentCtx == nil {
		return
	}
	s.agentCtx.Messages = sanitizeInterruptedMessages(s.agentCtx.Messages)
}

// sanitizeInterruptedMessages scans trailing ToolResultMessages to collect
// completed ToolCallIDs and strips any unmatched ToolCallContent blocks from the
// immediately preceding AssistantMessage. If that leaves the AssistantMessage
// with empty content, the partial assistant message is removed.
func sanitizeInterruptedMessages(msgs agentcore.MessageList) agentcore.MessageList {
	if len(msgs) == 0 {
		return msgs
	}
	toolResults := make(map[string]bool)
	idx := len(msgs) - 1
	for idx >= 0 {
		tr, ok := msgs[idx].(agentcore.ToolResultMessage)
		if !ok {
			break
		}
		if tr.ToolCallID != "" {
			toolResults[tr.ToolCallID] = true
		}
		idx--
	}
	if idx < 0 {
		return msgs
	}
	asst, ok := msgs[idx].(agentcore.AssistantMessage)
	if !ok {
		return msgs
	}
	hasDangling := false
	for _, block := range asst.Content {
		if tc, isTC := block.(agentcore.ToolCallContent); isTC {
			if tc.ID == "" || !toolResults[tc.ID] {
				hasDangling = true
				break
			}
		}
	}
	if !hasDangling {
		return msgs
	}
	filtered := make(agentcore.ContentList, 0, len(asst.Content))
	for _, block := range asst.Content {
		if tc, isTC := block.(agentcore.ToolCallContent); isTC && (tc.ID == "" || !toolResults[tc.ID]) {
			continue
		}
		filtered = append(filtered, block)
	}
	out := make(agentcore.MessageList, len(msgs))
	copy(out, msgs)
	if len(filtered) == 0 {
		return append(out[:idx], out[idx+1:]...)
	}
	asst.Content = filtered
	out[idx] = asst
	return out
}

// resumable reports whether the session exists in the store and can be
// continued with `sparrow --resume`. A fresh session only writes to the store
// after its first persist, so exiting an untouched session yields no file to
// load and must not advertise its id.
func (s *runSession) resumable() bool {
	return s.runResult().Resumable
}

func (s *runSession) runResult() RunResult {
	if s == nil {
		return RunResult{}
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	return RunResult{SessionID: s.header.ID, Resumable: s.header.ID != "" && s.saved}
}

// persist writes the messages produced since the last persist as a new branch
// descending from the active leaf, advancing the leaf and the persisted cursor.
// It mirrors cli.PersistTurn: growing the on-disk tree with AppendBranch (rather
// than a linear rewrite) keeps history intact. A no-op when nothing new was
// produced, so an idle turn-end never regenerates entry ids.
func (s *runSession) persist() error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	// Fallback when a manual /rebuild or synthetic caller replaces Messages
	// without going through handleCompacted: re-save linearly and reset cursors.
	if s.compacted || s.persisted > len(s.agentCtx.Messages) {
		s.header.UpdatedAt = time.Now().UTC()
		cli.SyncSession(&s.header, s.live, s.agentCtx.SystemPrompt)
		if err := s.store.Save(s.header, s.agentCtx.Messages); err != nil {
			return err
		}
		s.saved = true
		s.persisted = len(s.agentCtx.Messages)
		s.curLeaf = ""
		s.msgEntryIDs = nil
		if _, _, ids, leaf, err := s.store.LoadActiveBranchWithIDs(s.header.ID, ""); err == nil {
			s.curLeaf = leaf
			s.msgEntryIDs = ids
		}
		s.compacted = false
		return nil
	}
	tail := s.agentCtx.Messages[s.persisted:]
	if len(tail) == 0 {
		return nil
	}
	s.header.UpdatedAt = time.Now().UTC()
	cli.SyncSession(&s.header, s.live, s.agentCtx.SystemPrompt)
	ids, leaf, err := s.store.AppendBranchWithIDs(s.header, s.curLeaf, tail)
	if err != nil {
		return err
	}
	s.saved = true
	s.curLeaf = leaf
	s.msgEntryIDs = append(s.msgEntryIDs, ids...)
	s.persisted = len(s.agentCtx.Messages)
	return nil
}

func (s *runSession) handleCompacted(preMsgs agentcore.MessageList, res *compaction.CompactionResult, now int64) {
	if s == nil || s.store == nil || res == nil {
		return
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	if s.persisted > len(preMsgs) {
		s.persisted = len(preMsgs)
	}
	if len(s.msgEntryIDs) < s.persisted && s.curLeaf != "" {
		if _, _, loadedIDs, _, err := s.store.LoadActiveBranchWithIDs(s.header.ID, s.curLeaf); err == nil {
			s.msgEntryIDs = loadedIDs
		}
	}
	s.header.UpdatedAt = time.UnixMilli(now).UTC()
	if s.live != nil {
		cli.SyncSession(&s.header, s.live, s.agentCtx.SystemPrompt)
	}

	if s.persisted < len(preMsgs) {
		tail := preMsgs[s.persisted:]
		ids, leaf, err := s.store.AppendBranchWithIDs(s.header, s.curLeaf, tail)
		if err != nil {
			s.compacted = true
			return
		}
		s.saved = true
		s.curLeaf = leaf
		s.msgEntryIDs = append(s.msgEntryIDs, ids...)
		s.persisted = len(preMsgs)
	}

	firstKeptID := ""
	if res.FirstKeptIndex >= 0 && res.FirstKeptIndex < len(s.msgEntryIDs) {
		firstKeptID = s.msgEntryIDs[res.FirstKeptIndex]
	}
	var details json.RawMessage
	if b, err := json.Marshal(res.Details); err == nil {
		details = b
	}
	compID, err := s.store.AppendCompaction(
		s.header, s.curLeaf, firstKeptID, res.Summary, res.TokensBefore, details, time.UnixMilli(now).UTC(),
	)
	if err != nil {
		s.compacted = true
		return
	}
	s.saved = true
	nextIDs := make([]string, 0, 1+len(s.msgEntryIDs))
	nextIDs = append(nextIDs, compID)
	if res.FirstKeptIndex >= 0 && res.FirstKeptIndex < len(s.msgEntryIDs) {
		nextIDs = append(nextIDs, s.msgEntryIDs[res.FirstKeptIndex:]...)
	}
	s.msgEntryIDs = nextIDs
	s.curLeaf = compID
	s.persisted = len(nextIDs)
	s.compacted = false
}

// seedTranscript replays a resumed session's prior messages into the transcript
// so the user sees the conversation so far before re-prompting (the TUI analogue
// of repl.replayTranscript). User and assistant text become their respective
// blocks; each assistant tool call is rebuilt as a real tool card paired with
// its stored ToolResultMessage, so the command/input and output are visible and
// the card expands/collapses like a live one.
func seedTranscript(t *transcript, history []agentcore.Message) {
	results := make(map[string]agentcore.ToolResultMessage)
	for _, m := range history {
		if res, ok := m.(agentcore.ToolResultMessage); ok && res.ToolCallID != "" {
			results[res.ToolCallID] = res
		}
	}
	for _, m := range history {
		switch msg := m.(type) {
		case agentcore.UserMessage:
			if text := agentcore.ContentToText(msg.Content); text != "" {
				t.addUser(text)
			}
		case agentcore.AssistantMessage:
			if text := agentcore.ContentToText(msg.Content); text != "" {
				t.finalizeTurn(msg)
			}
			for _, c := range msg.ToolCalls() {
				res, hasResult := results[c.ID]
				t.addToolCard(replayToolCard(c, res, hasResult))
			}
		case agentcore.CompactionMessage:
			t.addSystem("(context compacted)")
		}
	}
}

// replayToolCard rebuilds a tool card from a persisted tool call and its
// matching result. A call without a stored result (e.g. an interrupted run)
// still renders its input with a warning marker rather than an empty row.
func replayToolCard(call agentcore.ToolCallContent, res agentcore.ToolResultMessage, hasResult bool) *toolCard {
	card := &toolCard{
		id:    call.ID,
		name:  call.Name,
		input: argsToMap(call.Arguments),
		state: cardWarn,
	}
	if !hasResult {
		return card
	}
	if !res.IsError {
		card.state = cardSuccess
	}
	result := agentcore.ContentToText(res.Content)
	if diff, ok := ui.DiffFromDetails(res.Details); ok {
		card.diff = diff
		result = stripDiffTail(result)
	}
	card.response = parseToolResultFor(call.Name, result)
	return card
}
