// This file implements the line-based interactive REPL (US-003/#106) that
// replaces the former full-screen bubbletea TUI. When sparrow is invoked without a
// prompt on a terminal it runs a simple read → run → stream-print loop over a
// persisted session: no full-screen rendering, no popup menus, no viewport — a
// prompt, the agent's streamed reply, and a new prompt.
//
// The REPL is a synchronous loop on the main goroutine: it reads one line,
// resolves slash-commands, launches an agent run, drains the run's event stream
// to stdout as it streams, persists the session, and returns to the prompt. A
// SIGINT during a run cancels that run's context and returns to the prompt; when
// idle, the reader sees EOF/interrupt and exits cleanly.
package repl

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/muesli/cancelreader"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/btw"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/goal"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/memstatus"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/prompts"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/status"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/clipboard"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
	"github.com/sparrow-agent/sparrow-agent/internal/memory"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/recap"
	"github.com/sparrow-agent/sparrow-agent/internal/review"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	"github.com/sparrow-agent/sparrow-agent/internal/subagentstatus"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
	"github.com/sparrow-agent/sparrow-agent/internal/trust"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// replDeps bundles the collaborators a REPL run needs. They are assembled once
// by Run and reused across every prompt in the session.
type replDeps struct {
	swarmMgr         *swarm.Manager
	toolPolicy       run.ToolPolicy
	setSubagentHooks func(agentcore.BeforeToolCallFunc, agentcore.AfterToolCallFunc)
	reviewGate       *run.ReviewGateSession
	acceptEngine     *review.AcceptanceEngine
	reviewCfg        config.ReviewConfig
	pendingInputs    []pendingInput
	resumeConfig     cli.ResumeFunc
	overridePrompt   bool
	store            *session.Store
	header           session.SessionHeader
	agentCtx         *agentcore.AgentContext
	baseSysPrompt    string
	live             *cli.LiveConfig
	reg              *agenttool.ToolRegistry
	// reminders holds the per-turn system-reminder providers (US-002). It is nil
	// when no todo tool is present; when set, streamRun wires it so ephemeral
	// <system-reminder> context is injected into each turn's request.
	reminders       *runtime.ReminderRegistry
	workspace       *run.WorkspaceSession
	subagentTracker *subagentstatus.Tracker

	// schedule is the session-local reminder scheduler (issue #565). It is nil
	// when the schedule_* tools are not wired in (e.g. --no-tools); when set,
	// streamRun wires it so due reminders are delivered as follow-up user turns.
	schedule *agenttool.Schedule
	slash    *runtime.SlashRegistry
	creds    *provider.CredentialStore

	// notifier delivers agent lifecycle events to subscribed plugins (US-017,
	// #133). It is nil when no plugin subscribes; DrainStream's OnEvent stays
	// unset in that case.
	notifier *plugin.EventNotifier
	// plugins is the loaded plugin manager. runREPL installs the terminal asker
	// on it while a turn runs so plugin tools can ask the user via ui/ask.
	plugins *plugin.Manager

	// trust persists project-trust decisions (US-018, #134). It is nil when
	// trust is disabled (e.g. the store could not be loaded); when nil the
	// BeforeToolCall hook is not installed and the first-run prompt is skipped.
	trust *trust.Manager
	// cwd is the directory sparrow was launched in, used as the trust key and as
	// the directory side-effect tools are gated against. It does not change
	// during a session (sparrow does not cd).
	cwd string
	// in is the shared buffered input reader. The main loop and the tool-call
	// confirmation prompt both read from it so input typed ahead is never split
	// between them. It is created by Run (wrapping os.Stdin) or, for
	// direct test callers, lazily from the in argument at the top of runREPL.
	in     *bufio.Reader
	source *promptSource
	// confirmMu serializes tool-call confirmation prompts so concurrent
	// parallel side-effect tool calls do not interleave on the shared
	// stdin/stdout. It is a pointer so every value copy of replDeps (passed to
	// streamRun per prompt) shares one mutex.
	confirmMu *sync.Mutex
	// runInputPause is set by watchRunInput while a run owns the terminal:
	// it pauses the steer reader, runs fn exclusively on stdin, then resumes.
	runInputPause *replInputPause
	askRemote     *askRemoteRoute

	// curLeaf is the id of the entry the conversation currently descends from —
	// the active leaf of the on-disk session tree (US-007, #123). A fresh session
	// starts empty (""); each persisted turn advances it to the newly written
	// leaf. /tree can move it to a historical entry so the next turn branches from
	// there rather than the tip.
	curLeaf string
	// persisted is the number of agentCtx.Messages already written to disk. The
	// per-turn persist appends only Messages[persisted:] as a branch descending
	// from curLeaf, so switching leaves and continuing grows a real tree instead
	// of rewriting the file as a single linear chain.
	persisted   int
	msgEntryIDs []string
	// persistMu serializes concurrent reads/writes of curLeaf/persisted/msgEntryIDs
	// between background compaction hooks and main-loop event/turn handling. It is
	// a pointer so value copies of replDeps share one mutex.
	persistMu *sync.Mutex

	// goal holds the session's autonomous-goal state (mirrors pi-goal), driven by
	// the /goal command. It is always non-nil (Run seeds an idle
	// state); the interactive mode and the goal tools share this handle so
	// the objective is injected each turn and goal_complete/goal_blocked can end
	// the run.
	goal        *agenttool.GoalState
	work        goal.Mode
	planProfile prompts.PlanProfileSwitcher

	// shellRunFn overrides execution of user-entered `!` / `!!` commands in
	// tests; nil uses agenttool.RunShellCommand.
	shellRunFn func(ctx context.Context, dir, explicitShell, command string, timeout time.Duration, onChunk func(chunk string)) agenttool.ShellCommandResult

	// lastBtw holds the most recent /btw side thread from this process (US-004,
	// #281), so a bare "/btw" reopens it and shows its history. It is nil until
	// the first /btw and is reset to nil on any session switch (/fork, /clone,
	// /import) because a side thread branched from the old conversation no longer
	// makes sense against a different one. It is never persisted: restarting sparrow
	// starts with lastBtw nil again.
	lastBtw *agentcore.AgentContext
	// lastBtwBase is the number of leading messages in lastBtw.Messages that were
	// copied from the main conversation as background — the side thread's own Q&A
	// is everything from this index on. Reopening replays only Messages[base:] so
	// the whole main transcript is not reprinted.
	lastBtwBase int

	// telemetry holds the retained per-run telemetry events (US-001, #291) and
	// the cumulative accumulator that sums metrics across all runs in the session.
	// It is reset to "no telemetry yet" on any session switch (/fork, /clone,
	// /import).
	telemetry *cli.TelemetryHolder

	// dispatcher is the run's hook dispatcher (#425), nil when no hooks are
	// configured (FR-18) so every hook path is skipped. It is resolved once per
	// session (trust-gated, FR-14) at the top of runREPL, which also fires
	// SessionStart. Each turn's streamRun installs the per-turn seams
	// (PreToolUse/PostToolUse/Stop) and runs UserPromptSubmit through it.
	dispatcher *hooks.Dispatcher
	// hookDeps carries the session id / project dir stamped onto every HookInput.
	hookDeps run.HookDeps

	// remote holds the active remote-control session (#443), or nil when remote
	// control is off. The /remote-control command sets/clears it in place; the
	// input loop selects on its RemoteInput channel and the confirm seam routes
	// tool-call approvals to the paired browser while it is non-nil. When nil the
	// REPL behaves exactly as before (byte-identical).
	remote *remoteSession
	// tee wraps out so REPL output can be mirrored to the remote browser while a
	// session is active. It is created at the top of runREPL; the /remote-control
	// command toggles its secondary writer. When no remote session is active it
	// forwards only to the terminal.
	tee *teeWriter

	// memoryRoot is the persistent-memory Store root (empty when memory is
	// disabled). streamRun routes auto-compaction checkpoints here and /rebuild
	// recovers from <memoryRoot>/sessions/<id>/, the canonical checkpoint location.
	memoryRoot string
	// memstore is the live persistent-memory Store (nil when memory is disabled).
	// It lets /memory inspect entry counts without re-opening the database.
	memstore *memory.Store
	// dreamCfg is the resolved [dream] configuration used by /dream status and
	// the /memory dream status section.
	dreamCfg dream.Config

	// snap is the shared file-snapshot recorder backing /rewind (nil under
	// --no-tools). Each turn's write/edit mutations are captured into it; after the
	// turn persists, commitRewindPoint groups them into a restore point tagged with
	// the pre-turn leaf so /rewind can roll files and the conversation back together.
	snap *agenttool.FileSnapshotRecorder

	// jobs holds background bash jobs launched with run_in_background. On REPL
	// exit its still-running jobs are killed so background processes are not
	// orphaned. nil when the shell tool is disabled.
	jobs *agenttool.BashJobStore

	// lastResumeIDs records the session IDs in the exact order shown by the most
	// recent `/resume` or `/resume --all` listing so a following `/resume <n>`
	// resolves against what the user actually saw.
	lastResumeIDs []string

	// Optional test seams.
	nowFn    func() time.Time
	onEditor func(*replLineEditor)
}

// replScanBufInit is the initial size of the shared input reader. A REPL user
// may paste a long single line (a big prompt or a pasted file); bufio.Reader
// grows its returned string beyond this buffer on demand, so a long line is
// still read whole (just accumulated rather than capped). This drops the hard
// 4MiB cap the previous bufio.Scanner had: ReadString is unbounded, so a
// pathological paste can grow the line buffer. That is an acceptable tradeoff
// for a terminal REPL (where OS line buffering bounds normal input) in exchange
// for correct buffer sharing with the tool-call confirmation prompt.
const replScanBufInit = 64 * 1024

// notifierHandle returns the plugin event-delivery callback for this session's
// runs, or nil when no plugin subscribed. Returning nil (rather than a func that
// dispatches to a nil notifier) keeps DrainStream's OnEvent unset in the common
// no-plugin case, so the drain loop skips the per-event call entirely.

type replInputPause struct {
	mu sync.Mutex
	f  func(func(bool, cancelreader.CancelReader))
}

func (d *replDeps) setRunInputPause(f func(func(bool, cancelreader.CancelReader))) {
	if d.runInputPause == nil {
		d.runInputPause = &replInputPause{}
	}
	d.runInputPause.mu.Lock()
	d.runInputPause.f = f
	d.runInputPause.mu.Unlock()
}

func (d *replDeps) getRunInputPause() func(func(bool, cancelreader.CancelReader)) {
	if d.runInputPause == nil {
		return nil
	}
	d.runInputPause.mu.Lock()
	defer d.runInputPause.mu.Unlock()
	return d.runInputPause.f
}

func (deps *replDeps) notifierHandle() func(agentcore.AgentEvent) {
	if deps.notifier == nil {
		return nil
	}
	return deps.notifier.Handle
}

// runREPL runs the read → run → stream-print loop until EOF, /exit or /quit. It
// reads from in (os.Stdin in production) and writes prompts, streamed replies
// and status lines to out (os.Stdout). It is the interactive replacement for the
// bubbletea program.
func runREPL(in io.Reader, out io.Writer, deps replDeps) error {
	if sm := deps.swarmMgr; sm != nil {
		defer sm.Close()
	}
	if deps.goal == nil {
		deps.goal = agenttool.NewGoalState()
	}
	deps.work.State = deps.goal
	if deps.persistMu == nil {
		deps.persistMu = &sync.Mutex{}
	}
	if deps.baseSysPrompt == "" && deps.agentCtx != nil {
		deps.baseSysPrompt = deps.agentCtx.SystemPrompt
	}
	// Use the shared buffered reader so the main loop and the tool-call
	// confirmation prompt read from the same buffer: input is never split
	// between them the way it would be if the loop used a bufio.Scanner with
	// its own private buffer (a Scanner can read past the current line into its
	// internal buffer, trapping bytes the confirmation prompt would then never
	// see). deps.in is set by Run (wrapping os.Stdin); the in
	// parameter is only a fallback for direct callers (tests) that do not set
	// deps.in, and is ignored once deps.in is populated.
	if deps.in == nil {
		deps.source = &promptSource{Reader: in}
		deps.in = bufio.NewReaderSize(deps.source, replScanBufInit)
	}
	if deps.acceptEngine == nil {
		toolRoot := deps.cwd
		if deps.workspace != nil && deps.workspace.ToolRoot() != "" {
			toolRoot = deps.workspace.ToolRoot()
		}
		deps.acceptEngine = review.NewAcceptanceEngine(review.GateConfig{Cwd: toolRoot, TrustCwd: deps.cwd, ManualOnly: true})
	}

	// Mirror all REPL output to the remote browser while a /remote-control
	// session is active (#443). teeWriter forwards to the terminal
	// unconditionally and, when the command toggles a secondary, also to the
	// bridge's output writer. When remote control is off it is a thin
	// pass-through, so terminal output is byte-identical to before.
	deps.tee = newTeeWriter(out)
	out = deps.tee
	if deps.confirmMu == nil {
		deps.confirmMu = &sync.Mutex{}
	}
	if deps.runInputPause == nil {
		deps.runInputPause = &replInputPause{}
	}
	if deps.askRemote == nil {
		deps.askRemote = &askRemoteRoute{}
	}

	// Stop a still-running remote-control server when the REPL exits (FR-16), so
	// quitting sparrow tears down the LAN listener rather than leaking it. The
	// closure reads deps.remote at exit time, so it covers a session started mid
	// run; an explicit /remote-control stop clears deps.remote and makes this a
	// no-op.
	defer func() {
		if deps.remote != nil {
			_ = deps.remote.server.Stop(context.Background())
			deps.remote = nil
		}
	}()

	// Kill any still-running background bash jobs on exit so long-running
	// commands (dev servers, watchers) launched with run_in_background are not
	// orphaned when the REPL quits. No-op when the shell tool is disabled.
	defer func() {
		if deps.jobs != nil {
			deps.jobs.KillAll()
		}
	}()

	// Resolve the run's hooks once per session and fire SessionStart so any
	// injected context lands in the first turn (#423/#425). The project layer is
	// honored only when the working directory is trusted (FR-14). A malformed hook
	// layer disables hooks with a warning rather than aborting an interactive
	// session. deps.dispatcher stays nil when no hooks are configured (FR-18), so
	// streamRun skips all hook work.
	deps.subagentTracker = subagentstatus.New(deps.header.ID, deps.cwd)
	defer func() {
		if deps.subagentTracker != nil {
			deps.subagentTracker.Close()
		}
	}()
	hookProjectDir := deps.cwd
	if deps.workspace != nil {
		hookProjectDir = deps.workspace.ToolRoot()
	}
	deps.hookDeps = run.HookDeps{Store: deps.store, SessionID: deps.header.ID, ProjectDir: hookProjectDir, WarnLog: out, ModelSettings: cli.HookModelSettingsFromLive(deps.live, deps.creds, deps.agentCtx.Tools, hookProjectDir)}
	if deps.workspace != nil {
		defer func() {
			wctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			summary, _ := deps.workspace.Close(wctx, false)
			if summary != "" {
				fmt.Fprintln(out, summary)
			}
		}()
	}
	trusted := deps.trust != nil && deps.trust.IsTrusted(deps.cwd)
	if set, err := run.ResolveHookSet(deps.cwd, trusted); err != nil {
		fmt.Fprintf(out, "sparrow: hooks disabled: %v\n", err)
	} else if d := run.BuildDispatcher(set, deps.hookDeps); d != nil {
		deps.dispatcher = d
		if deps.reminders == nil {
			deps.reminders = runtime.NewReminderRegistry()
		}
		ssCfg := runtime.RunConfig{Reminders: deps.reminders}
		run.DispatchSessionStart(context.Background(), d, &ssCfg, deps.hookDeps, "startup")
		deps.reminders = ssCfg.Reminders
	}
	var priorInputs []string
	for _, msg := range deps.agentCtx.Messages {
		if user, ok := msg.(agentcore.UserMessage); ok {
			priorInputs = append(priorInputs, agentcore.ContentToText(user.Content))
		}
	}
	editor := newREPLLineEditor(in, deps.in, out, deps.slash, priorInputs)
	if deps.onEditor != nil {
		deps.onEditor(editor)
	}
	nowFn := deps.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	if len(deps.live.ConfiguredModels) > 0 {
		cfgIDs := make([]string, 0, len(deps.live.ConfiguredModels))
		for _, m := range deps.live.ConfiguredModels {
			cfgIDs = append(cfgIDs, m.ID)
		}
		editor.models = append(cfgIDs, editor.models...)
	}
	editor.models = append([]string{deps.live.Model}, editor.models...)

	// A SIGINT during a run cancels only that run; the handler is installed for
	// the whole REPL and targets whichever run is active via runCancel. runCancel
	// is read on the signal goroutine and written on the main loop, so a mutex
	// guards it against a data race.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	sigDone := make(chan struct{})
	defer func() {
		signal.Stop(sigCh)
		close(sigCh)
		<-sigDone
	}()
	var (
		mu        sync.Mutex
		runCancel context.CancelFunc
	)
	setCancel := func(c context.CancelFunc) {
		mu.Lock()
		runCancel = c
		mu.Unlock()
	}
	go func() {
		defer close(sigDone)
		for range sigCh {
			mu.Lock()
			c := runCancel
			mu.Unlock()
			if c != nil {
				c()
			}
		}
	}()

	for {
		replPrompt := fmt.Sprintf("sparrow(%s)> ", deps.live.Model)
		var raw string
		var fromRemote bool
		var err error
		fromReminder := false
		if len(deps.pendingInputs) > 0 {
			fmt.Fprintln(out)
			item := deps.pendingInputs[0]
			deps.pendingInputs = deps.pendingInputs[1:]
			raw, fromRemote = item.text, item.remote
			fromReminder = item.reminder
		} else {
			// Drain reminders that are already due before blocking on input;
			// this also covers non-cancellable (piped/scripted) input where a
			// background timer cannot interrupt ReadLine safely.
			if deps.schedule != nil {
				if due := deps.schedule.ClaimDue(nowFn()); len(due) > 0 {
					for _, p := range due {
						deps.pendingInputs = append(deps.pendingInputs, pendingInput{text: p, reminder: true})
					}
					continue
				}
			}
			fmt.Fprintln(out)
			var remindTimer *time.Timer
			var remindC <-chan time.Time
			if deps.schedule != nil {
				if next := deps.schedule.NextFire(); !next.IsZero() {
					d := next.Sub(nowFn())
					if d < 0 {
						d = 0
					}
					remindTimer = time.NewTimer(d)
					remindC = remindTimer.C
				}
			}
			var remindFired bool
			raw, fromRemote, remindFired, err = editor.nextPromptRemind(replPrompt, deps.source, deps.remote.inputChan(), remindC)
			if remindTimer != nil {
				if !remindTimer.Stop() {
					select {
					case <-remindTimer.C:
					default:
					}
				}
			}
			if remindFired {
				// Claim due reminders atomically and run the first immediately
				// (avoiding a double blank line); queue any remaining ones.
				due := deps.schedule.ClaimDue(nowFn())
				if len(due) == 0 {
					continue
				}
				raw = due[0]
				fromReminder = true
				err = nil
				for _, p := range due[1:] {
					deps.pendingInputs = append(deps.pendingInputs, pendingInput{text: p, reminder: true})
				}
			}
		}
		if fromRemote || fromReminder {
			fmt.Fprintf(out, "%s%s\n", replPrompt, raw)
		}
		if errors.Is(err, errLineInterrupted) {
			continue
		}
		if err != nil && raw == "" {
			// EOF (Ctrl+D) or read error with no partial line: exit cleanly.
			fmt.Fprintln(out)
			if err == io.EOF {
				return nil
			}
			return err
		}
		line := strings.TrimSpace(raw)
		if !fromRemote && !fromReminder {
			editor.remember(line)
		}
		if line == "" {
			if err != nil {
				// A trailing partial line at EOF that trims to empty: exit.
				fmt.Fprintln(out)
				return nil
			}
			continue
		}
		label := line
		if !fromReminder {
			if cli.IsSteer(line) {
				fmt.Fprintln(out, "steer: no running prompt")
				continue
			}
			if deps.work.Plan {
				cmd, _, _ := strings.Cut(line, " ")
				_, _, shell := cli.ParseShellCommand(line)
				if shell || cmd == "/btw" || cmd == "/rewind" || cmd == "/dream" {
					fmt.Fprintln(out, "disabled in read-only plan mode")
					continue
				}
			}
			if line == "/exit" || line == "/quit" {
				return nil
			}
			if line == "/branch" || strings.HasPrefix(line, "/branch ") {
				cli.PersistTurn(out, &deps)
				if deps.persisted != len(deps.agentCtx.Messages) {
					continue
				}
				if deps.curLeaf == "" && len(deps.agentCtx.Messages) == 0 {
					fmt.Fprintln(out, "nothing to branch yet — send a message first")
					continue
				}
				fork, err := deps.store.Public().Fork(deps.header.ID, deps.curLeaf, pubsession.ForkOptions{Title: cli.PathCommandArg(line, "/branch"), Cwd: deps.cwd})
				if err != nil {
					fmt.Fprintf(out, "branch failed: %v\n", err)
					continue
				}
				runResume(out, &deps, "/resume "+fork.ID)
				continue
			}
			if line == "/clear" || strings.HasPrefix(line, "/clear ") || line == "/new" {
				if name := cli.PathCommandArg(line, "/clear"); name != "" {
					cli.PersistTurn(out, &deps)
					if deps.persisted != len(deps.agentCtx.Messages) {
						continue
					}
					if err := cli.TitleBeforeClear(deps.store, deps.header, name); err != nil {
						fmt.Fprintf(out, "rename failed: %v\n", err)
						continue
					}
					deps.header.Title = name
				}
				runClear(out, &deps)
				continue
			}
			if line == "/resume" || strings.HasPrefix(line, "/resume ") {
				runResume(out, &deps, line)
				continue
			}
			if line == "/rename" || strings.HasPrefix(line, "/rename ") {
				runRename(out, &deps, line)
				continue
			}
			if line == "/compact" {
				// /compact is intercepted here (like /exit) because compaction must run
				// an agent stream and mutate the shared context — neither of which a
				// slash Action closure (string in, string out) can do. runManualCompact
				// appends a non-destructive EntryTypeCompaction node via CompactionHook
				// without overwriting other branches in the session file.
				runManualCompact(out, &deps)
				continue
			}
			if line == "/rebuild" {
				// /rebuild is intercepted here for the same reason as /compact: it
				// reconstructs the whole message list (checkpoint summary + retained
				// tail) and mutates the shared context, which a slash Action closure
				// cannot do. It reloads a persisted checkpoint when present, else falls
				// back to lossy compaction.
				runManualRebuild(out, &deps)
				continue
			}
			if line == "/clone" || line == "/fork" || strings.HasPrefix(line, "/fork ") {
				// /fork and /clone are intercepted here (like /compact) because they
				// switch the active session — replacing the header and the shared
				// context in place — which a slash Action closure (pure string→string)
				// cannot do. runForkClone saves the current session, forks it, and
				// swaps deps.header / deps.agentCtx to the new branch on success.
				runForkClone(out, &deps, line)
				continue
			}
			if line == "/tree" || strings.HasPrefix(line, "/tree ") {
				// /tree is intercepted here (like /fork) because "/tree <n>" moves the
				// active leaf and rebuilds the shared context in place — mutating
				// per-run state a slash Action closure cannot reach. With no argument
				// it just prints the tree.
				runTree(out, &deps, line)
				continue
			}
			if line == "/rewind" || strings.HasPrefix(line, "/rewind ") {
				// /rewind is intercepted here (like /tree) because "/rewind <n>" restores
				// files on disk AND moves the active leaf, rebuilding the shared context in
				// place — per-run state a slash Action closure cannot reach. With no
				// argument it lists the restore points.
				runRewind(out, &deps, line)
				continue
			}
			if line == "/export" || strings.HasPrefix(line, "/export ") {
				// /export writes the current session to a file. It is intercepted here
				// (not a slash Action) because it must first persist the live turn so the
				// export reflects unsaved messages. The exact-or-space-prefix guard keeps
				// "/exporter" from being mistaken for "/export".
				runExport(out, &deps, line)
				continue
			}
			if line == "/import" || strings.HasPrefix(line, "/import ") {
				// /import loads a JSONL export as a fresh session and switches to it,
				// swapping deps.header / deps.agentCtx in place — which a slash Action
				// closure cannot do. The guard keeps "/important" from matching.
				runImport(out, &deps, line)
				continue
			}
			if line == "/copy" {
				// /copy writes the most recent assistant text to the clipboard. It is
				// intercepted here (not a slash Action) because it must read the live
				// message list, which an Action closure cannot reach.
				runCopy(out, &deps)
				continue
			}
			if line == "/session" {
				// /session prints live session stats (message count, tokens, compactions)
				// derived from deps.header + the in-memory context — state a pure
				// string→string Action closure cannot see.
				runSession(out, &deps)
				continue
			}
			if line == "/recap" || strings.HasPrefix(line, "/recap ") {
				// /recap generates a one-line orientation summary without changing the
				// conversation or persisted session. It runs an isolated provider request
				// with a bounded timeout and reuses the SIGINT cancel plumbing so
				// Ctrl-C stops it cleanly. The command takes no arguments: a trailing
				// argument gets a usage note instead of falling through to the
				// registry's placeholder builtin, which silently does nothing.
				if arg := strings.TrimSpace(strings.TrimPrefix(line, "/recap")); arg != "" {
					fmt.Fprintln(out, "usage: /recap (no arguments — it summarizes the whole conversation)")
					continue
				}
				runCtx, cancel := context.WithTimeout(context.Background(), recap.RequestTimeout)
				setCancel(cancel)
				runRecap(runCtx, out, deps)
				cancel()
				setCancel(nil)
				continue
			}
			if line == "/status" || strings.HasPrefix(line, "/status ") {
				// /status prints a colored multi-section status report with runtime
				// config, context usage, and more — state a pure string→string Action
				// closure cannot see. The exact-or-space-prefix guard keeps "/statusfoo"
				// from being mistaken for "/status".
				status.RunStatus(out, &deps)
				continue
			}
			if cli.ReviewCommand(line) != "" {
				ctx, cancel := context.WithCancel(context.Background())
				setCancel(cancel)
				fmt.Fprintln(out, cli.RunReview(ctx, &deps, deps.acceptEngine, line, deps.work.Plan))
				cancel()
				setCancel(nil)
				continue
			}
			if line == "/memory" || strings.HasPrefix(line, "/memory ") {
				// /memory prints the persistent-memory + infinite-context report.
				// Like /status it needs live state (the memory store, memory root,
				// session id, and messages) that a string→string Action closure
				// cannot reach, so it is intercepted here.
				memstatus.RunMemoryWithSettings(out, deps.memstore, deps.memoryRoot, deps.header.ID,
					deps.agentCtx.Messages, deps.live.ContextWindow, deps.live.CompactionSettings(), deps.dreamCfg)
				continue
			}
			if line == "/dream" || strings.HasPrefix(line, "/dream ") {
				// /dream is intercepted here (like /memory/status) because it spawns the
				// process-isolated consolidation subprocess (sparrow --dream) and renders the
				// returned Report against live state (deps.cwd / deps.memoryRoot) — work a
				// string→string Action closure cannot do. It never mutates the shared
				// context, so no session re-save/leaf reset is needed. The
				// exact-or-space-prefix guard keeps "/dreamer" from matching, and
				// "/dream --dry-run" runs the same analysis without writing.
				runDream(out, deps, line)
				continue
			}
			if goal.IsCommand(line) {
				if fromRemote {
					fmt.Fprintln(out, strings.Fields(line)[0]+" requires local terminal input")
					continue
				}
				prevPlan := deps.work.Plan
				prevState := deps.work.PersistedState()
				oldID := deps.header.ID
				gCmd, gArgs, _ := strings.Cut(line, " ")
				gArgs = strings.TrimSpace(gArgs)
				if gCmd == "/plan" && (gArgs == "proceed" || gArgs == "proceed fresh" || gArgs == "fresh" || gArgs == "goal") {
					hint := "/plan " + gArgs
					if gArgs == "fresh" {
						hint = "/plan proceed fresh"
					}
					if msg, ok := deps.work.CanApprove(hint, false); !ok {
						fmt.Fprintln(out, msg)
						continue
					}
					if _, err := deps.planProfile.ApplyPlanApprove(deps.live, deps.creds, prevState.UserOverrodeModel, prevState.UserOverrodeThinking); err != nil {
						fmt.Fprintf(out, "sparrow: plan approve failed: %v\n", err)
						continue
					}
					var res goal.CommandResult
					switch gArgs {
					case "proceed fresh", "fresh":
						res = deps.work.ApproveFreshSession(oldID, true)
					case "goal":
						res = deps.work.ApproveGoal(true)
					default:
						res = deps.work.ApproveKeepContext(true)
					}
					deps.work.ClearUserOverrides()
					if res.Action == goal.ActionApproveFresh {
						planMsg := internalplan.FormatApprovedPlanMessage(prevState.Draft, oldID)
						newID := startFreshREPLPlanSession(out, &deps, oldID)
						fmt.Fprintf(out, "started fresh session %s from plan (%s)\n", newID, oldID)
						line = planMsg
					} else {
						persistREPLPlanState(out, &deps)
						fmt.Fprintln(out, res.Notice)
						line = res.Prompt
					}
				} else {
					res := deps.work.ExecuteCommand(line)
					if res.ModeChanged && deps.work.Plan && !prevPlan {
						if _, err := deps.planProfile.ApplyPlanEnter(deps.live, deps.creds, prevState.UserOverrodeModel, prevState.UserOverrodeThinking); err != nil {
							deps.work.RestorePersistedState(prevState)
							fmt.Fprintf(out, "sparrow: plan mode switch failed: %v\n", err)
							continue
						}
					} else if res.ModeChanged && !deps.work.Plan && prevPlan {
						deps.planProfile.ApplyPlanExit(deps.live, deps.creds, prevState.UserOverrodeModel, prevState.UserOverrodeThinking)
						deps.work.ClearUserOverrides()
					}
					if res.StateChanged {
						persistREPLPlanState(out, &deps)
					}
					if res.Notice != "" {
						fmt.Fprintln(out, res.Notice)
					}
					if res.Prompt == "" {
						continue
					}
					line = res.Prompt
				}
			}
			if line == "/btw" || strings.HasPrefix(line, "/btw ") {
				if fromRemote {
					fmt.Fprintln(out, "/btw requires local terminal input")
					continue
				}
				// /btw is intercepted here (like /goal) because it must run an agent
				// stream against a COPY of the main context and must NOT mutate or
				// persist the main conversation — none of which a slash Action closure
				// can express. The exact-or-space-prefix guard keeps "/btweak" from
				// being mistaken for "/btw". It reuses the same SIGINT cancel plumbing
				// as a normal turn via setCancel.
				btw.RunBtw(setCancel, out, &deps, editor, line)
				continue
			}
			if line == "/remote-control" || strings.HasPrefix(line, "/remote-control ") {
				// /remote-control is intercepted here (not a slash Action) because it
				// starts/stops the in-process server and toggles deps.remote / the
				// output tee in place — per-session state a pure string→string Action
				// closure cannot reach (#443). The exact-or-space-prefix guard keeps a
				// longer command from being mistaken for it.
				runRemoteControl(out, &deps, line)
				continue
			}

			if shellCmd, exclude, isShell := cli.ParseShellCommand(line); isShell {
				if fromRemote {
					fmt.Fprintln(out, "sparrow: remote shell commands (!) are disabled; run ! locally")
					continue
				}
				if shellCmd == "" {
					fmt.Fprintln(out, cli.ShellCommandUsage)
					continue
				}
				runCtx, cancel := context.WithCancel(context.Background())
				setCancel(cancel)
				var outMu sync.Mutex
				var wroteAny bool
				var lastByte byte
				runFn := deps.shellRunFn
				if runFn == nil {
					runFn = agenttool.RunShellCommand
				}
				res := runFn(runCtx, deps.cwd, "", shellCmd, 0, func(chunk string) {
					if chunk == "" {
						return
					}
					outMu.Lock()
					_, _ = io.WriteString(out, chunk)
					wroteAny = true
					lastByte = chunk[len(chunk)-1]
					outMu.Unlock()
				})
				cancel()
				setCancel(nil)
				if wroteAny && lastByte != '\n' {
					fmt.Fprintln(out)
				}
				switch {
				case res.Canceled:
					fmt.Fprintln(out, "[canceled]")
				case res.TimedOut:
					fmt.Fprintln(out, "[timed out]")
				case res.ExitCode > 0:
					fmt.Fprintf(out, "[exit code %d]\n", res.ExitCode)
				case res.Err != nil:
					fmt.Fprintf(out, "sparrow: %v\n", res.Err)
				}
				if !exclude {
					deps.agentCtx.Messages = append(deps.agentCtx.Messages, cli.ShellContextUserMessage(res))
					cli.SyncSession(&deps.header, deps.live, deps.agentCtx.SystemPrompt)
					cli.PersistTurn(out, &deps)
				}
				continue
			}

		}

		// Resolve slash-commands: an action command runs and prints its message
		// (no agent run); a prompt command or skill expands to the text we run; a
		// hybrid (plugin) command runs its side effect, prints its message
		// (notifications), then runs the returned prompt if non-empty; an unknown
		// command prints an error and returns to the prompt.
		prompt := line
		if !fromReminder && strings.HasPrefix(line, "/") {
			if deps.work.Plan && strings.Fields(line)[0] == "/swarm" {
				if cmd, err := swarm.ParseCommand(strings.TrimSpace(strings.TrimPrefix(line, "/swarm"))); err == nil && cmd.Kind == swarm.CmdLaunch {
					fmt.Fprintln(out, "/swarm launch disabled in read-only plan mode")
					continue
				}
			}
			var prevModel, prevProv string
			var prevThinking agentcore.ThinkingLevel
			var prevOverrideModel, prevOverrideThink bool
			if deps.live != nil {
				prevModel = deps.live.Model
				prevProv = deps.live.ProviderName
				prevThinking = deps.live.ThinkingLevel
				if deps.live.PrePlanHeader != nil {
					prevOverrideModel = deps.live.PrePlanHeader.OverrideModel
					prevOverrideThink = deps.live.PrePlanHeader.OverrideThink
				}
			}
			outcome, err := deps.slash.ResolveOutcome(line)
			if err != nil {
				fmt.Fprintf(out, "%v\n", err)
				continue
			}
			if deps.live != nil && deps.work.Plan {
				modelChanged := deps.live.Model != prevModel || deps.live.ProviderName != prevProv ||
					(!prevOverrideModel && deps.live.PrePlanHeader != nil && deps.live.PrePlanHeader.OverrideModel)
				thinkingChanged := deps.live.ThinkingLevel != prevThinking ||
					(!prevOverrideThink && deps.live.PrePlanHeader != nil && deps.live.PrePlanHeader.OverrideThink)
				if deps.live.PrePlanHeader != nil {
					if modelChanged {
						deps.live.PrePlanHeader.OverrideModel = true
					}
					if thinkingChanged {
						deps.live.PrePlanHeader.OverrideThink = true
					}
				}
				if deps.work.MarkUserOverride(modelChanged, thinkingChanged) {
					persistREPLPlanState(out, &deps)
				}
			}
			if outcome.Kind == runtime.SlashAction {
				if outcome.Message != "" {
					fmt.Fprintln(out, outcome.Message)
				}
				continue
			}
			// SlashPrompt. A hybrid command may carry a Message to surface first
			// (e.g. plugin notifications) alongside the prompt to run.
			if outcome.Message != "" {
				fmt.Fprintln(out, outcome.Message)
			}
			// A hybrid command with no prompt (only notifications) has nothing to
			// run; return to the prompt without starting a turn.
			if outcome.Prompt == "" {
				continue
			}
			if trimmed := strings.TrimSpace(line); trimmed == "/swarm" || strings.HasPrefix(trimmed, "/swarm ") {
				if updated, added := run.EnsureSwarmTool(deps.agentCtx.Tools, deps.swarmMgr); added {
					deps.agentCtx.Tools = updated
					if deps.reg != nil {
						_ = deps.reg.Register(deps.swarmMgr.Tool())
					}
				}
			}
			prompt = outcome.Prompt
		}

		// Launch the run and stream it to out. runCancel is published so the SIGINT
		// handler can interrupt this run; it is cleared when the run settles.
		runCtx, cancel := context.WithCancel(context.Background())
		setCancel(cancel)
		var remoteCh chan string
		if fromRemote && deps.remote.hasClient() {
			remoteCh = make(chan string, 4)
		}
		if deps.plugins != nil {
			// Only a remote-triggered turn routes ui/ask prompts to the paired
			// browser; locally-started turns always ask on the local terminal.
			// The route channel is NOT registered here: askRemote registers and
			// clears it only while an individual question awaits an answer.
			deps.plugins.SetAsker(replAsker(runCtx, deps.in, deps.tee, deps.confirmMu, deps.getRunInputPause, remoteCh, deps.remote.hasClient, deps.setAskRemoteRoute))
		}
		askUserFn := replAskUserHandler(runCtx, deps.in, deps.tee, deps.confirmMu, deps.getRunInputPause, remoteCh, deps.remote.hasClient, deps.setAskRemoteRoute)
		if deps.agentCtx != nil {
			agenttool.SetAskUserHandler(deps.agentCtx.Tools, askUserFn, agenttool.DefaultUserInputTimeout)
		}
		if deps.reg != nil {
			agenttool.SetAskUserHandler(deps.reg.List(), askUserFn, agenttool.DefaultUserInputTimeout)
		}
		// Capture the leaf the turn descends from before it advances, so a rewind
		// to this turn can move the conversation back to exactly here.
		preTurnLeaf := deps.curLeaf
		streamRunWithMode(runCtx, out, &deps, prompt, fromRemote, fromReminder)
		if deps.agentCtx != nil {
			agenttool.SetAskUserHandler(deps.agentCtx.Tools, nil, 0)
		}
		if deps.reg != nil {
			agenttool.SetAskUserHandler(deps.reg.List(), nil, 0)
		}
		if deps.plugins != nil {
			deps.plugins.SetAsker(nil)
		}
		if deps.askRemote != nil {
			deps.askRemote.mu.Lock()
			deps.askRemote.ch = nil
			deps.askRemote.mu.Unlock()
		}
		cancel()
		setCancel(nil)

		// Persist the turn as a branch descending from the active leaf, so a
		// prior /tree leaf-switch produces a real sibling branch on disk rather
		// than a truncated linear rewrite.
		cli.SyncSession(&deps.header, deps.live, deps.agentCtx.SystemPrompt)
		cli.PersistTurn(out, &deps)
		if deps.work.WasPlanRun() {
			persistREPLPlanState(out, &deps)
		}
		// Group this turn's file mutations (if any) into a rewind restore point.
		deps.snap.Commit(preTurnLeaf, rewindLabel(label))
	}
}

// streamRun appends the prompt to the shared context, starts an agent run, and
// prints the streamed assistant text and tool activity to out. It blocks until
// the run ends. The context grows in place so the next prompt continues the
// conversation.
func streamRun(ctx context.Context, out io.Writer, deps *replDeps, prompt string, fromRemote bool) {
	streamRunWithMode(ctx, out, deps, prompt, fromRemote, false)
}

func streamRunWithMode(ctx context.Context, out io.Writer, deps *replDeps, prompt string, fromRemote, fromReminder bool) {
	defer func() {
		if notice := deps.work.Finish(); notice != "" {
			fmt.Fprintln(out, notice)
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if deps.persistMu == nil {
		deps.persistMu = &sync.Mutex{}
	}
	if deps.baseSysPrompt == "" && deps.agentCtx != nil {
		deps.baseSysPrompt = deps.agentCtx.SystemPrompt
	}
	var (
		content agentcore.ContentList
		refs    []ui.ReferencedPath
		err     error
	)
	if fromReminder {
		// Reminders come from model-supplied tool args, not user input: keep
		// them strictly plain text so @path/@image cannot expand or widen
		// dynamic read roots (matching FollowUpMessages during busy runs).
		content = agentcore.ContentList{agentcore.NewTextContent(prompt)}
	} else {
		content, refs, err = ui.BuildUserContentWithRefs(prompt, deps.cwd)
		if err != nil {
			fmt.Fprintf(out, "sparrow: %v\n", err)
			return
		}
	}
	// UserPromptSubmit runs before the prompt is committed to the shared context,
	// so a block aborts the turn without leaving a dangling user message; any
	// additionalContext is injected into this turn only (one-shot reminder).
	if deps.dispatcher != nil {
		pc := runtime.RunConfig{Reminders: deps.reminders}
		if block, reason := run.DispatchUserPromptSubmit(ctx, deps.dispatcher, &pc, deps.hookDeps, prompt); block {
			fmt.Fprintf(out, "sparrow: prompt blocked by hook: %s\n", reason)
			return
		}
		deps.reminders = pc.Reminders
	}
	if deps.reg != nil && len(refs) > 0 {
		refPaths := make([]string, len(refs))
		for i, ref := range refs {
			refPaths[i] = ref.Path
		}
		agenttool.AllowReadRoots(deps.reg.List(), refPaths...)
	}
	deps.agentCtx.Messages = append(deps.agentCtx.Messages, agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   content,
	})
	var compactErrBuf bytes.Buffer
	temp, topP := deps.live.SamplingParams()
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         deps.live.Model,
			Provider:      deps.live.ProviderName,
			ThinkingLevel: deps.live.ThinkingLevel,
			Temperature:   temp,
			TopP:          topP,
			Stream:        deps.live.StreamFn(),
			GetAPIKey:     deps.creds.GetAPIKey,
			ContextWindow: deps.live.ContextWindow,
			Compaction:    deps.live.CompactionSettings(),
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{
				Registry:       deps.reg,
				BeforeToolCall: beforeToolCall(*deps, out, fromRemote),
			},
		},
		Reminders:   deps.reminders,
		SessionID:   deps.header.ID,
		Subagents:   deps.subagentTracker,
		MemoryRoot:  deps.memoryRoot,
		OnCompacted: cli.CompactionHook(&compactErrBuf, deps),
	}
	// Per-turn wiring of the tool-execution + Stop seams (PreToolUse/PostToolUse/
	// Stop) onto this turn's freshly-built cfg; a nil dispatcher is a no-op so the
	// hot path pays nothing when no hooks are configured (FR-18).
	if deps.dispatcher != nil {
		run.InstallSeams(&cfg, deps.dispatcher, deps.hookDeps)
	}
	// Due session-local reminders ride the follow-up seam (issue #565): when the
	// run is about to settle, the scheduler queues each due reminder as a normal
	// user turn. A nil scheduler (no schedule_* tools) leaves the seam unwired.
	if deps.schedule != nil {
		cfg.GetFollowUpMessages = deps.schedule.FollowUpMessages
	}
	if deps.reviewGate == nil && deps.reviewCfg.IsEnabled() {
		deps.reviewGate = newREPLReviewGate(deps.reviewCfg, deps.trust, deps.cwd, deps.workspace, deps.reg)
	}
	deps.reviewGate.Install(&cfg)
	toolRoot := deps.cwd
	if deps.workspace != nil && deps.workspace.ToolRoot() != "" {
		toolRoot = deps.workspace.ToolRoot()
	}
	var activeAskUserFn agenttool.UserInputAskFunc
	if deps.agentCtx != nil {
		if at := agenttool.AskUserToolFromTools(deps.agentCtx.Tools); at != nil {
			activeAskUserFn = at.Handler()
		}
	}
	if activeAskUserFn == nil && deps.reg != nil {
		if at := agenttool.AskUserToolFromTools(deps.reg.List()); at != nil {
			activeAskUserFn = at.Handler()
		}
	}
	deps.work.ConfigureWithPlanFallback(&cfg, deps.agentCtx, func() []agentcore.AgentTool {
		fb := run.PlanModeFallbackToolsForPolicy(toolRoot, deps.toolPolicy)
		agenttool.SetAskUserHandler(fb, activeAskUserFn, agenttool.DefaultUserInputTimeout)
		return fb
	})
	defer deps.watchRunInput(ctx, out, &cfg, cancel)()
	// Must run AFTER watchRunInput (its outer call wraps cfg.Batch.BeforeToolCall
	// with inputMu/stop/start terminal-reader serialization and q.Install wires
	// steering): otherwise child/swarm workers would bypass inputMu and read
	// deps.in concurrently with the steer reader or main editor.
	if deps.setSubagentHooks != nil {
		deps.setSubagentHooks(cfg.Batch.BeforeToolCall, cfg.Batch.AfterToolCall)
	}
	notifier := deps.notifierHandle()
	telemetry := deps.telemetry
	deps.reviewGate.BeginRun(ctx)
	if deps.acceptEngine != nil && !fromReminder {
		// Reminder-driven runs are system prompts, not user coding tasks: they
		// must not replace the task baseline that /verify compares against.
		deps.acceptEngine.Start(ctx, deps.header.ID, "", prompt, cli.CanVerifyProject(deps))
	}
	stream := runtime.StartRun(ctx, deps.agentCtx, cfg)

	// The assistant reply is Markdown, which can only be laid out once the whole
	// block is known, so streamed text is buffered here and rendered at turn end
	// (ui.RenderMarkdown). On non-terminal output it returns the raw
	// source, so pipes/tests are unchanged. flushReply guarantees the rendered
	// block ends on a fresh line so tool activity below it starts cleanly.
	var reply strings.Builder
	flushReply := func() {
		if reply.Len() == 0 {
			return
		}
		rendered := ui.RenderMarkdown(reply.String())
		fmt.Fprint(out, rendered)
		if !strings.HasSuffix(rendered, "\n") {
			fmt.Fprintln(out)
		}
		reply.Reset()
	}
	// The SessionEnd/PreCompact observer chains onto the existing OnEvent closure
	// (plugin notifier + telemetry). Nil when no hooks are configured.
	var hookEvent func(agentcore.AgentEvent)
	if deps.dispatcher != nil {
		hookEvent = hooks.NewHookNotifier(deps.dispatcher, deps.hookDeps.SessionID, deps.hookDeps.ProjectDir, ctx).Handle
	}
	_, err = runtime.DrainStream(ctx, stream, runtime.StreamHandler{
		OnEvent: func(ev agentcore.AgentEvent) {
			// First call the notifier if present.
			if notifier != nil {
				notifier(ev)
			}
			// Capture TelemetryEvent and fold it into the holder.
			if telemetryEv, ok := ev.(agentcore.TelemetryEvent); ok && telemetry != nil {
				telemetry.Fold(telemetryEv)
			}
			// Deliver SessionEnd/PreCompact to any configured hook.
			if hookEvent != nil {
				hookEvent(ev)
			}
			// Surface auto-compaction progress: a "Compacting conversation…" line
			// when it starts, then a token summary when it finishes. Manual
			// /compact prints its own summary via runManualCompact (it bypasses
			// the loop), so only threshold/overflow events reach here.
			switch e := ev.(type) {
			case agentcore.CompactionStartEvent:
				fmt.Fprintln(out, ui.Colorize(ui.Enabled(), ui.Dim, "Compacting conversation…"))
			case agentcore.CompactionEvent:
				if e.ErrorMessage != "" {
					fmt.Fprintf(out, "compaction failed: %s\n", e.ErrorMessage)
				} else {
					fmt.Fprintf(out, "compacted: %d → %d tokens, summarized %d messages, kept %d\n",
						e.TokensBefore, e.TokensAfter, e.SummarizedCount, e.KeptCount)
				}
			}
		},
		OnText: func(delta string) {
			reply.WriteString(delta)
		},
		OnTurnEnd: func(msg agentcore.AssistantMessage, results []agentcore.ToolResultMessage) {
			flushReply()
			for _, c := range msg.ToolCalls() {
				fmt.Fprintf(out, "  %s %s\n", ui.Colorize(ui.Enabled(), ui.Green, "→ tool:"), ui.ToolCallLabel(c))
			}
			for _, tr := range results {
				ui.RenderToolResult(out, tr)
			}
			// Surface a failed turn so a provider/API error is never silent. The
			// loop delivers request failures as a terminal assistant message with
			// stopReason error/aborted (they do not ride the run's result error),
			// so without this the REPL would print nothing at all for, e.g., a 4xx
			// from the endpoint or an empty/unparseable response.
			switch msg.StopReason {
			case agentcore.StopReasonError:
				reason := strings.TrimSpace(msg.ErrorMessage)
				if reason == "" {
					reason = "the provider returned an error with no message"
				}
				fmt.Fprintf(out, "%s %s\n", ui.Colorize(ui.Enabled(), ui.Red, "error:"), reason)
			case agentcore.StopReasonAborted:
				fmt.Fprintf(out, "%s aborted\n", ui.Colorize(ui.Enabled(), ui.Red, "error:"))
			default:
				// A turn that ends cleanly (end_turn) but produced no text, no
				// thinking, and no tool calls means the endpoint accepted the
				// request but sent back nothing usable (e.g. a 200 whose body was
				// not in the wire format this protocol expects). Say so instead of
				// returning to the prompt with no output.
				if len(msg.Content) == 0 && len(results) == 0 {
					fmt.Fprintf(out, "%s empty response from the model (no content). "+
						"Check that --model, --base-url and --protocol match the same provider.\n",
						ui.Colorize(ui.Enabled(), ui.Yellow, "note:"))
				}
			}
		},
	})
	// A run can end (error or interrupt) with buffered text from a final turn
	// that never fired OnTurnEnd; flush it so no reply is silently dropped.
	flushReply()
	if compactErrBuf.Len() > 0 {
		fmt.Fprint(out, compactErrBuf.String())
	}
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintln(out, "^C interrupted")
		} else {
			fmt.Fprintf(out, "error: %v\n", err)
		}
	}
	for _, notice := range deps.reviewGate.DrainNotices() {
		fmt.Fprintln(out, notice)
	}
	if sum := deps.reviewGate.LastSummary(); sum != "" {
		fmt.Fprintln(out, sum)
	}
}

// runForkClone handles the /fork and /clone commands (US-006, #122), which
// branch the conversation tree into a new, independent session.
//
//   - "/clone" duplicates the entire current conversation at its current leaf
//     into a fresh session and switches to it. Appending to the clone never
//     affects the original (they are separate files).
//   - "/fork" with no argument lists the historical user messages, numbered, so
//     the user can pick one.
//   - "/fork N" branches from BEFORE the N-th listed user message: the new
//     session holds everything up to (but excluding) that message, so the user
//     re-prompts from that point on an independent branch.
//
// Both first persist the current session (so the fork copies a saved tree),
// then call store.Fork to write the new branch, and finally swap deps.header and
// deps.agentCtx to the new session in place so subsequent prompts continue on
// the branch. resume of either session id later walks to its own leaf.
func runForkClone(out io.Writer, deps *replDeps, line string) {
	// Persist the current turn as a branch so Fork copies an up-to-date tree
	// without flattening any existing branches (a plain Save would rewrite the
	// file linearly and drop siblings).
	cli.PersistTurn(out, deps)
	if deps.persisted != len(deps.agentCtx.Messages) {
		fmt.Fprintln(out, "cannot switch branch: unsaved messages")
		return
	}
	_, entries, err := deps.store.LoadEntries(deps.header.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(out, "sparrow: cannot read session tree: %v\n", err)
		return
	}
	if len(entries) == 0 {
		fmt.Fprintln(out, "nothing to fork yet — send a message first")
		return
	}

	fields := strings.Fields(line)
	cmd := fields[0]

	var leafID string
	if cmd == "/clone" {
		// Clone the whole conversation at the current active leaf.
		leafID = deps.curLeaf
		if leafID == "" {
			leafID = entries[len(entries)-1].ID
		}
	} else { // /fork
		// Collect the historical user messages, in order, with their entry index.
		type userMsg struct {
			idx  int // index into entries
			text string
		}
		var users []userMsg
		for i, e := range entries {
			if e.Type == pubsession.EntryTypeBranchSummary {
				continue
			}
			if u, ok := e.Message.(agentcore.UserMessage); ok {
				users = append(users, userMsg{idx: i, text: agentcore.ContentToText(u.Content)})
			}
		}
		if len(users) == 0 {
			fmt.Fprintln(out, "no user messages to fork from")
			return
		}
		if len(fields) < 2 {
			// List the user messages for selection.
			fmt.Fprintln(out, "fork from which message? run /fork <n>:")
			for n, u := range users {
				fmt.Fprintf(out, "  %d. %s\n", n+1, ui.OneLine(u.text))
			}
			return
		}
		n, convErr := strconv.Atoi(fields[1])
		if convErr != nil || n < 1 || n > len(users) {
			fmt.Fprintf(out, "invalid selection %q — run /fork to list messages (1..%d)\n", fields[1], len(users))
			return
		}
		// Fork BEFORE the chosen user message: its parent becomes the new leaf, so
		// the copied branch excludes that message and everything after it.
		leafID = entries[users[n-1].idx].ParentID
	}

	newHeader, path, err := deps.store.Fork(deps.header.ID, leafID, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(out, "sparrow: fork failed: %v\n", err)
		return
	}

	// Swap the live session to the new branch: rebuild the active branch
	// context and point the REPL at the new header. Subsequent prompts
	// grow the branch, never the original.
	var (
		msgs     agentcore.MessageList
		entryIDs []string
		curLeaf  string
	)
	if len(path) > 0 {
		curLeaf = path[len(path)-1].ID
		_, loadedMsgs, loadedIDs, resolvedLeaf, bErr := deps.store.LoadActiveBranchWithIDs(newHeader.ID, curLeaf)
		if bErr == nil {
			msgs = loadedMsgs
			entryIDs = loadedIDs
			curLeaf = resolvedLeaf
		} else {
			msgs = make(agentcore.MessageList, len(path))
			entryIDs = make([]string, len(path))
			for i, e := range path {
				msgs[i] = e.Message
				entryIDs[i] = e.ID
			}
		}
	}
	activateSession(deps, newHeader, msgs, entryIDs, curLeaf)
	action := "cloned"
	if cmd == "/fork" {
		action = "forked"
	}
	fmt.Fprintf(out, "%s session %s → %s (%d messages)\n", action, newHeader.ParentSession, newHeader.ID, len(msgs))
}

// runTree handles the /tree command (US-007, #123): the branch-navigation view
// for a pure line REPL.
//
//   - "/tree" with no argument persists the current turn, then prints the
//     session's entry tree with ├─/└─ connectors, tagging the active leaf with
//     "← current". Each printed row is numbered so it can be selected.
//   - "/tree N" switches the active leaf to the N-th printed entry: it rebuilds
//     the shared context to the root→leaf path feeding that entry, so the next
//     prompt continues from there. Because persistTurn appends new turns as a
//     branch descending from the (moved) leaf, continuing after a switch grows a
//     real sibling branch on disk rather than truncating history.
func runTree(out io.Writer, deps *replDeps, line string) {
	// Persist any un-saved turn first so the tree reflects the live conversation.
	cli.PersistTurn(out, deps)
	if deps.persisted != len(deps.agentCtx.Messages) {
		fmt.Fprintln(out, "cannot switch branch: unsaved messages")
		return
	}
	_, entries, err := deps.store.LoadEntries(deps.header.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(out, "sparrow: cannot read session tree: %v\n", err)
		return
	}
	if len(entries) == 0 {
		fmt.Fprintln(out, "session tree is empty — send a message first")
		return
	}

	displayLeaf := deps.curLeaf
	if displayLeaf != "" {
		foundLeaf := false
		for _, e := range entries {
			if e.ID == displayLeaf {
				foundLeaf = true
				break
			}
		}
		if !foundLeaf && len(deps.msgEntryIDs) > 0 {
			displayLeaf = deps.msgEntryIDs[len(deps.msgEntryIDs)-1]
		}
	}
	lines := session.RenderTreeLines(entries, displayLeaf)
	fields := strings.Fields(line)
	if len(fields) < 2 {
		// Print the numbered tree for selection.
		fmt.Fprintln(out, "session tree (run /tree <n> to switch the active branch):")
		for i, l := range lines {
			fmt.Fprintf(out, "  %d. %s\n", i+1, l.Text)
		}
		return
	}

	n, convErr := strconv.Atoi(fields[1])
	if convErr != nil || n < 1 || n > len(lines) {
		fmt.Fprintf(out, "invalid selection %q — run /tree to list nodes (1..%d)\n", fields[1], len(lines))
		return
	}

	// Switch the active leaf to the chosen node and rebuild the active-branch
	// context from its root→leaf path. The chosen entry is already persisted, so
	// persisted stays at the rebuilt length; the next turn branches from curLeaf.
	target := lines[n-1].Entry
	_, msgs, entryIDs, resolvedLeaf, bErr := deps.store.LoadActiveBranchWithIDs(deps.header.ID, target.ID)
	if bErr != nil {
		fmt.Fprintf(out, "sparrow: cannot switch branch: %v\n", bErr)
		return
	}
	if err := deps.store.Public().SelectLeaf(deps.header.ID, resolvedLeaf); err != nil {
		fmt.Fprintf(out, "sparrow: cannot save branch: %v\n", err)
		return
	}
	deps.agentCtx.Messages = msgs
	deps.msgEntryIDs = entryIDs
	deps.curLeaf = resolvedLeaf
	deps.persisted = len(msgs)
	restoreREPLPlanState(deps, deps.header.ID, resolvedLeaf)
	fmt.Fprintf(out, "switched to branch at node %d (%d messages) — next prompt continues from here\n", n, len(msgs))
}

// pathCommandArg extracts the path argument for a "/cmd <path>" line, enforcing a
// command-token boundary (so "/exporter x" is NOT "/export" with arg "x") and
// stripping a single layer of surrounding double quotes (so a path with spaces
// can be given as /export "my session.html"). It returns "" when line is not the
// given command or carries no argument.
func pathCommandArg(line, cmd string) string {
	return cli.PathCommandArg(line, cmd)
}

func runClear(out io.Writer, deps *replDeps) {
	if deps.swarmMgr != nil {
		deps.swarmMgr.Reset()
	}
	cli.PersistTurn(out, deps)
	now := time.Now().UTC()
	newID := cli.NextUniqueSessionID(deps.store, deps.header.ID, now)
	model := deps.header.Model
	providerName := deps.header.Provider
	if deps.live != nil {
		model = deps.live.Model
		providerName = deps.live.ProviderName
	}
	deps.header = session.SessionHeader{
		ID:           newID,
		CreatedAt:    now,
		UpdatedAt:    now,
		Model:        model,
		Provider:     providerName,
		SystemPrompt: deps.baseSysPrompt,
		Cwd:          deps.cwd,
	}
	if deps.agentCtx != nil {
		deps.agentCtx.SystemPrompt = deps.baseSysPrompt
		deps.agentCtx.Messages = nil
	}
	deps.curLeaf = ""
	deps.persisted = 0
	deps.msgEntryIDs = nil
	deps.lastBtw = nil
	deps.lastBtwBase = 0
	if deps.telemetry != nil {
		deps.telemetry.Reset()
	}
	if deps.snap != nil {
		deps.snap.Reset()
	}
	if deps.goal != nil {
		deps.goal.Clear()
		deps.planProfile.ApplyPlanExit(deps.live, deps.creds, deps.work.UserOverrodeModel(), deps.work.UserOverrodeThinking())
		deps.work = goal.Mode{State: deps.goal}
	}
	if deps.schedule != nil {
		deps.schedule.Reset()
	}
	if deps.reminders != nil {
		deps.reminders.DropOneShots()
	}
	deps.lastResumeIDs = nil
	deps.hookDeps.SessionID = newID
	deps.subagentTracker = subagentstatus.Rebind(deps.subagentTracker, newID, deps.cwd)
	if deps.dispatcher != nil {
		if deps.reminders == nil {
			deps.reminders = runtime.NewReminderRegistry()
		}
		ssCfg := runtime.RunConfig{Reminders: deps.reminders}
		run.DispatchSessionStart(context.Background(), deps.dispatcher, &ssCfg, deps.hookDeps, "clear")
		deps.reminders = ssCfg.Reminders
	}
	fmt.Fprintf(out, "cleared conversation — started new session %s\n", newID)
}

func runResume(out io.Writer, deps *replDeps, line string) {
	cli.PersistTurn(out, deps)
	if deps.store == nil {
		fmt.Fprintln(out, "sparrow: session store unavailable")
		return
	}
	arg := strings.TrimSpace(strings.TrimPrefix(line, "/resume"))
	if arg == "" || arg == "--all" || arg == "-a" {
		includeAll := arg == "--all" || arg == "-a"
		items, showingAll, err := cli.ListSessionSummaries(deps.store, deps.cwd, includeAll)
		if err != nil {
			fmt.Fprintf(out, "sparrow: resume failed: %v\n", err)
			return
		}
		if len(items) == 0 {
			fmt.Fprintln(out, "no saved sessions yet")
			return
		}
		scope := "this dir"
		if showingAll {
			scope = "all projects"
		}
		fmt.Fprintf(out, "recent sessions (%s, run /resume <n|id|query> or /resume --all):\n", scope)
		now := time.Now()
		deps.lastResumeIDs = make([]string, len(items))
		for i, s := range items {
			deps.lastResumeIDs[i] = s.ID
			mark := " "
			if s.ID == deps.header.ID {
				mark = "*"
			}
			title := strings.TrimSpace(s.Title)
			if title == "" {
				title = s.ID
			}
			meta := make([]string, 0, 3)
			if age := cli.FormatSessionAge(s.UpdatedAt, now); age != "" {
				meta = append(meta, age)
			}
			meta = append(meta, fmt.Sprintf("%d msgs", s.MessageCount))
			if s.Model != "" {
				meta = append(meta, s.Model)
			}
			fmt.Fprintf(out, "  %s %d. %s  [%s] (%s)\n", mark, i+1, title, strings.Join(meta, " · "), s.ID)
		}
		return
	}

	var targetID string
	if n, convErr := strconv.Atoi(arg); convErr == nil && len(deps.lastResumeIDs) > 0 && n >= 1 && n <= len(deps.lastResumeIDs) {
		targetID = deps.lastResumeIDs[n-1]
	} else {
		if convErr == nil && len(deps.lastResumeIDs) > 0 {
			// Check exact/prefix ID match only so an out-of-range menu number never
			// falls through to an unrelated fuzzy title match.
			all, listErr := deps.store.Public().List(pubsession.ListFilter{IncludeAll: true})
			if listErr != nil {
				fmt.Fprintf(out, "sparrow: resume failed: %v\n", listErr)
				return
			}
			var idMatches []pubsession.Summary
			for _, s := range all {
				if s.ID == arg {
					idMatches = []pubsession.Summary{s}
					break
				}
				if strings.HasPrefix(strings.ToLower(s.ID), strings.ToLower(arg)) {
					idMatches = append(idMatches, s)
				}
			}
			if len(idMatches) == 1 {
				targetID = idMatches[0].ID
			} else if len(idMatches) > 1 {
				fmt.Fprintf(out, "multiple sessions match %q:\n", arg)
				for _, s := range idMatches {
					title := strings.TrimSpace(s.Title)
					if title == "" {
						title = s.ID
					}
					fmt.Fprintf(out, "  %s  %s\n", s.ID, title)
				}
				return
			} else {
				fmt.Fprintf(out, "invalid selection %q — run /resume to list sessions (1..%d)\n", arg, len(deps.lastResumeIDs))
				return
			}
		} else {
			target, matches, matched, err := cli.ResolveSessionTarget(deps.store, deps.cwd, deps.header.ID, arg)
			if err != nil {
				fmt.Fprintf(out, "sparrow: resume failed: %v\n", err)
				return
			}
			if !matched {
				if len(matches) > 1 {
					fmt.Fprintf(out, "multiple sessions match %q:\n", arg)
					for _, s := range matches {
						title := strings.TrimSpace(s.Title)
						if title == "" {
							title = s.ID
						}
						fmt.Fprintf(out, "  %s  %s\n", s.ID, title)
					}
					return
				}
				fmt.Fprintf(out, "no session matching %q\n", arg)
				return
			}
			targetID = target.ID
		}
	}
	if targetID == deps.header.ID {
		fmt.Fprintf(out, "already in session %s\n", targetID)
		return
	}

	h, msgs, ids, leaf, err := deps.store.LoadActiveBranchWithIDs(targetID, "")
	if err != nil {
		fmt.Fprintf(out, "sparrow: resume failed: %v\n", err)
		return
	}
	if deps.resumeConfig != nil {
		if err := deps.resumeConfig(h, deps.live, deps.creds); err != nil {
			fmt.Fprintf(out, "sparrow: resume failed: %v\n", err)
			return
		}
		// resumeConfig already loaded the target session's route into deps.live;
		// drop the old session's Plan snapshot so restoreREPLPlanState does not
		// revert deps.live back to the previous session's baseline.
		deps.planProfile.Reset()
		deps.work.Plan = false
		if deps.live != nil {
			deps.live.PrePlanHeader = nil
		}
	}
	activateSession(deps, h, msgs, ids, leaf)
	fmt.Fprintf(out, "resumed session %s (%d messages)\n", h.ID, len(msgs))
	if len(msgs) > 0 {
		replayTranscript(out, msgs)
	}
}

func runRename(out io.Writer, deps *replDeps, line string) {
	title := strings.TrimSpace(strings.TrimPrefix(line, "/rename"))
	if title == "" {
		if deps.header.Title != "" {
			fmt.Fprintf(out, "session title: %s\nusage: /rename <title>\n", deps.header.Title)
		} else {
			fmt.Fprintln(out, "usage: /rename <title>")
		}
		return
	}
	if deps.store != nil && deps.store.Public() != nil {
		if err := deps.store.Public().UpdateTitle(deps.header.ID, title); err != nil && !errors.Is(err, pubsession.ErrSessionNotFound) {
			fmt.Fprintf(out, "sparrow: rename failed: %v\n", err)
			return
		}
	}
	deps.header.Title = title
	fmt.Fprintf(out, "session renamed to: %s\n", title)
}

// runExport handles the /export command (US-008, #124): it persists the live
// turn, then writes the current session to a file. "/export" with no path
// defaults to "<session-id>.jsonl" in the working directory; "/export path.html"
// (or .htm) writes a self-contained HTML transcript; any other extension writes
// JSONL. The JSONL form round-trips losslessly through /import.
func runExport(out io.Writer, deps *replDeps, line string) {
	cli.PersistTurn(out, deps)
	path := pathCommandArg(line, "/export")
	if path == "" {
		path = deps.header.ID + ".jsonl"
	}
	n, err := deps.store.Export(deps.header.ID, path)
	if err != nil {
		fmt.Fprintf(out, "sparrow: export failed: %v\n", err)
		return
	}
	fmt.Fprintf(out, "exported %d entries to %s\n", n, path)
}

// runImport handles the /import command (US-008, #124): it reads a JSONL export
// and materializes it as a fresh, independent session, then switches the live
// REPL to it (swapping header + shared context in place) so the next prompt
// continues the imported conversation. The original file is untouched; the new
// session records the source id as its ParentSession.
func runImport(out io.Writer, deps *replDeps, line string) {
	path := pathCommandArg(line, "/import")
	if path == "" {
		fmt.Fprintln(out, "usage: /import <path.jsonl>")
		return
	}
	newHeader, entries, err := deps.store.Import(path, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(out, "sparrow: import failed: %v\n", err)
		return
	}
	// Swap the live session to the imported one: resolve the active branch so
	// multi-branch/compacted imports resume without mixing branches.
	_, msgs, entryIDs, curLeaf, bErr := deps.store.LoadActiveBranchWithIDs(newHeader.ID, "")
	if bErr != nil {
		msgs = make(agentcore.MessageList, len(entries))
		entryIDs = make([]string, len(entries))
		for i, e := range entries {
			msgs[i] = e.Message
			entryIDs[i] = e.ID
		}
		if len(entries) > 0 {
			curLeaf = entries[len(entries)-1].ID
		}
	}
	activateSession(deps, newHeader, msgs, entryIDs, curLeaf)
	fmt.Fprintf(out, "imported %d entries from %s → session %s\n", len(entries), path, newHeader.ID)
}

// runCopy handles the /copy command (US-009, #125): it copies the most recent
// assistant text message to the system clipboard. When no clipboard utility is
// available it degrades to printing the text with a notice, so the content is
// never lost. An empty conversation (no assistant reply yet) is reported.
func runCopy(out io.Writer, deps *replDeps) {
	text := ""
	for i := len(deps.agentCtx.Messages) - 1; i >= 0; i-- {
		if a, ok := deps.agentCtx.Messages[i].(agentcore.AssistantMessage); ok {
			if t := strings.TrimSpace(agentcore.ContentToText(a.Content)); t != "" {
				text = t
				break
			}
		}
	}
	if text == "" {
		fmt.Fprintln(out, "nothing to copy — no assistant reply yet")
		return
	}
	if err := clipboard.Copy(text); err != nil {
		if errors.Is(err, clipboard.ErrUnavailable) {
			// Degrade gracefully: print the text and tell the user why it was not
			// copied, so the content is still recoverable.
			fmt.Fprintln(out, "no clipboard utility found (install pbcopy/wl-copy/xclip/xsel); printing instead:")
			fmt.Fprintln(out, text)
			return
		}
		fmt.Fprintf(out, "sparrow: copy failed: %v\n", err)
		return
	}
	fmt.Fprintf(out, "copied last reply to clipboard (%d chars)\n", len(text))
}

// runSession handles the /session command (US-009, #125): it prints a summary of
// the live session — id, message count, estimated token usage, model/provider,
// creation time, and how many compaction checkpoints it contains. Counts are
// derived from the in-memory context (the source of truth for the live turn) so
// the numbers reflect unsaved messages too.
func runSession(out io.Writer, deps *replDeps) {
	msgs := deps.agentCtx.Messages
	tokens := compaction.EstimateContextTokens(msgs).Tokens
	compactions := 0
	for _, m := range msgs {
		if _, ok := m.(agentcore.CompactionMessage); ok {
			compactions++
		}
	}
	fmt.Fprintf(out, "session:      %s\n", deps.header.ID)
	if deps.header.Title != "" {
		fmt.Fprintf(out, "title:        %s\n", deps.header.Title)
	}
	fmt.Fprintf(out, "messages:     %d\n", len(msgs))
	fmt.Fprintf(out, "tokens (est): %d\n", tokens)
	model := deps.live.Model
	providerName := deps.live.ProviderName
	if model == "" {
		model = deps.header.Model
	}
	if providerName == "" {
		providerName = deps.header.Provider
	}
	fmt.Fprintf(out, "model:        %s (provider: %s)\n", model, providerName)
	if !deps.header.CreatedAt.IsZero() {
		fmt.Fprintf(out, "created:      %s\n", deps.header.CreatedAt.Format(time.RFC3339))
	}
	fmt.Fprintf(out, "compactions:  %d\n", compactions)
}

// runRecap handles the /recap command. It calls the live provider over a bounded
// copy of the conversation and prints a one-line summary; the shared context
// and session stay untouched.
func runRecap(ctx context.Context, out io.Writer, deps replDeps) {
	msgs := deps.agentCtx.Messages
	if len(msgs) == 0 {
		fmt.Fprintln(out, "recap: nothing to recap yet")
		return
	}
	fmt.Fprintln(out, ui.Colorize(ui.Enabled(), ui.Dim, "Recapping conversation…"))
	text, err := recap.Generate(ctx, cli.BuildRecapConfig(ctx, deps.live, deps.creds), msgs)
	switch {
	case errors.Is(err, recap.ErrNothingToRecap):
		fmt.Fprintln(out, "recap: nothing to recap yet")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		fmt.Fprintln(out, "recap timed out")
	case ctx.Err() != nil:
		fmt.Fprintln(out, "recap cancelled")
	case err != nil:
		fmt.Fprintf(out, "recap failed: %v\n", err)
	default:
		fmt.Fprintf(out, "recap: %s\n", text)
	}
}

// runManualCompact compacts the shared context on an explicit /compact request:
// it runs the summarization stream, replaces the context with the checkpoint +
// retained tail, and prints the before/after token counts and retained message
// count. A failure is reported but non-fatal — the original context is kept
// unchanged (US-004). It uses the same provider/model as the live run.
func runManualCompact(out io.Writer, deps *replDeps) {
	cli.PersistTurn(out, deps)

	msgs := deps.agentCtx.Messages
	settings := deps.live.CompactionSettings()
	before := compaction.EstimateContextTokens(msgs).Tokens

	stream := deps.live.StreamFn()
	model := provider.Model{Provider: deps.live.ProviderName, ID: deps.live.Model, ContextWindow: deps.live.ContextWindow}

	// Resolve the API key like a normal turn so summarization authenticates
	// against auth-requiring providers (otherwise Compact fails with
	// "missing API key" and /compact would always report a non-fatal failure).
	scfg := provider.StreamConfig{}
	if deps.creds != nil {
		scfg.APIKey, scfg.OAuth = provider.StreamKey(context.Background(), deps.live.ProviderName, "", deps.creds.GetAPIKey)
	}
	fmt.Fprintln(out, ui.Colorize(ui.Enabled(), ui.Dim, "Compacting conversation…"))
	prevIdx, prevDetails, prevSummary := compaction.FindPreviousCompaction(msgs)
	res, err := compaction.Compact(context.Background(), stream, model, msgs, settings, prevIdx, prevDetails, prevSummary, scfg)
	if err != nil {
		fmt.Fprintf(out, "compaction failed: %v (context left unchanged)\n", err)
		return
	}
	if res == nil {
		fmt.Fprintf(out, "nothing to compact (%d tokens, %d messages)\n", before, len(msgs))
		return
	}
	now := time.Now().UnixMilli()
	cli.CompactionHook(out, deps)(msgs, res, now)
	rebuilt := res.RebuildContext(msgs, now)
	deps.agentCtx.Messages = rebuilt
	after := compaction.EstimateContextTokens(rebuilt).Tokens
	summarized := len(msgs) - (len(rebuilt) - 1)
	fmt.Fprintf(out, "compacted: %d → %d tokens, summarized %d messages, kept %d\n",
		before, after, summarized, len(rebuilt)-1)
}

// runManualRebuild reconstructs the shared context on an explicit /rebuild
// request. It reloads the session's persisted checkpoint (from #480) and inserts
// the compression boundary at its watermark — collapsing the pre-watermark
// prefix into the checkpoint summary and preserving the recent tail verbatim. If
// no checkpoint exists it falls back to the same lossy compaction /compact runs.
// It prints the before/after token counts; a failure is reported but non-fatal
// (the original context is kept unchanged).
func runManualRebuild(out io.Writer, deps *replDeps) {
	msgs := deps.agentCtx.Messages
	before := compaction.EstimateContextTokens(msgs).Tokens

	// Build a RunConfig matching a normal turn so the no-checkpoint fallback can
	// summarize against the live provider/model (RebuildFromCheckpoint reuses the
	// loop's compaction path). The checkpoint path itself is pure/local.
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         deps.live.Model,
			Provider:      deps.live.ProviderName,
			ThinkingLevel: deps.live.ThinkingLevel,
			Stream:        deps.live.StreamFn(),
			ContextWindow: deps.live.ContextWindow,
			Compaction:    deps.live.CompactionSettings(),
		},
	}
	if deps.creds != nil {
		cfg.GetAPIKey = deps.creds.GetAPIKey
	}

	// Checkpoints live at <memoryRoot>/sessions/<id>/checkpoint.md; recover from
	// the same root streamRun writes to. Empty when memory is disabled — then
	// RebuildFromCheckpoint falls back to lossy compaction.
	memoryRoot := deps.memoryRoot

	fmt.Fprintln(out, ui.Colorize(ui.Enabled(), ui.Dim, "Preparing conversation context…"))
	res, err := runtime.RebuildFromCheckpoint(context.Background(), msgs, deps.header.ID, memoryRoot, &cfg, nil)
	if err != nil {
		fmt.Fprintf(out, "rebuild failed: %v (context left unchanged)\n", err)
		return
	}
	if res.NoOp {
		fmt.Fprintf(out, "nothing to rebuild (%d tokens, %d messages)\n", before, len(msgs))
		return
	}
	header := deps.header
	header.UpdatedAt = time.Now().UTC()
	cli.SyncSession(&header, deps.live, deps.agentCtx.SystemPrompt)
	ids, err := deps.store.SaveRebuild(header, res.Messages)
	if err != nil {
		fmt.Fprintf(out, "sparrow: session save failed: %v (context left unchanged)\n", err)
		return
	}
	deps.header = header
	deps.agentCtx.Messages = res.Messages
	deps.persisted = len(res.Messages)
	deps.curLeaf = ids[len(ids)-1]
	deps.msgEntryIDs = ids
	source := "checkpoint"
	if !res.FromCheckpoint {
		source = "compaction (no checkpoint)"
	}
	fmt.Fprintf(out, "rebuilt from %s: %d → %d tokens, collapsed %d messages, kept %d\n",
		source, res.TokensBefore, res.TokensAfter, res.SummarizedCount, res.KeptCount)
}

// replayTranscript prints a resumed session's prior messages to out so the user
// sees the conversation so far before the first new prompt.
func replayTranscript(out io.Writer, messages []agentcore.AgentMessage) {
	color := ui.Enabled()
	for _, m := range messages {
		switch msg := m.(type) {
		case agentcore.UserMessage:
			if t := agentcore.ContentToText(msg.Content); t != "" {
				fmt.Fprintf(out, "> %s\n", t)
			}
		case agentcore.AssistantMessage:
			if t := agentcore.ContentToText(msg.Content); t != "" {
				fmt.Fprintln(out, t)
			}
			for _, c := range msg.ToolCalls() {
				fmt.Fprintf(out, "  %s %s\n", ui.Colorize(color, ui.Green, "→ tool:"), ui.ToolCallLabel(c))
			}
		case agentcore.ToolResultMessage:
			if msg.IsError {
				fmt.Fprintf(out, "  %s %s\n", ui.Colorize(color, ui.Red, "← error:"), ui.OneLine(agentcore.ContentToText(msg.Content)))
			} else {
				fmt.Fprintf(out, "  %s %s\n", ui.Colorize(color, ui.Green, "← result:"), ui.OneLine(agentcore.ContentToText(msg.Content)))
			}
		}
	}
}

// (Compact tool-activity renderers moved to internal/cli/ui: ui.RenderToolResult,
// ui.ToolCallLabel, ui.OneLine — shared by the REPL, /btw and /goal.)

// activateSession rebinds all session-local state after a successful switch.
func activateSession(deps *replDeps, h session.SessionHeader, msgs agentcore.MessageList, ids []string, leaf string) {
	deps.header = h
	if deps.agentCtx != nil {
		deps.agentCtx.Messages = msgs
		if !deps.overridePrompt && h.SystemPrompt != "" {
			deps.agentCtx.SystemPrompt = h.SystemPrompt
		} else {
			deps.agentCtx.SystemPrompt = deps.baseSysPrompt
		}
	}
	deps.curLeaf = leaf
	deps.msgEntryIDs = ids
	deps.persisted = len(msgs)
	deps.lastBtw = nil
	deps.lastBtwBase = 0
	if deps.telemetry != nil {
		deps.telemetry.Reset()
	}
	if deps.snap != nil {
		deps.snap.Reset()
	}
	// Exit any active Plan profile BEFORE resetting deps.work so /fork,
	// /import, and /resume (without resumeConfig) restore the baseline cleanly.
	if deps.work.Plan {
		deps.planProfile.ApplyPlanExit(deps.live, deps.creds, deps.work.UserOverrodeModel(), deps.work.UserOverrodeThinking())
	} else {
		deps.planProfile.Reset()
		if deps.live != nil {
			deps.live.PrePlanHeader = nil
		}
	}
	if deps.goal != nil {
		deps.goal.Clear()
	}
	deps.work = goal.Mode{State: deps.goal}
	restoreREPLPlanState(deps, h.ID, leaf)
	if deps.schedule != nil {
		deps.schedule.Reset()
	}
	if deps.reminders != nil {
		deps.reminders.DropOneShots()
	}
	deps.lastResumeIDs = nil
	if deps.swarmMgr != nil {
		deps.swarmMgr.Reset()
	}
	deps.hookDeps.SessionID = h.ID
	deps.subagentTracker = subagentstatus.Rebind(deps.subagentTracker, h.ID, deps.cwd)
	if deps.dispatcher != nil {
		if deps.reminders == nil {
			deps.reminders = runtime.NewReminderRegistry()
		}
		ssCfg := runtime.RunConfig{Reminders: deps.reminders}
		run.DispatchSessionStart(context.Background(), deps.dispatcher, &ssCfg, deps.hookDeps, "resume")
		deps.reminders = ssCfg.Reminders
	}
}

func persistREPLPlanState(out io.Writer, deps *replDeps) {
	if deps == nil || deps.store == nil || deps.store.Public() == nil || deps.header.ID == "" {
		return
	}
	if deps.curLeaf == "" && deps.persisted == 0 {
		return
	}
	newLeaf, err := cli.PersistPlanState(deps.store, deps.header.ID, deps.curLeaf, deps.work.PersistedState())
	if err != nil {
		fmt.Fprintf(out, "sparrow: plan state save failed: %v\n", err)
		return
	}
	deps.curLeaf = newLeaf
}

func restoreREPLPlanState(deps *replDeps, sessionID, leafID string) {
	if deps == nil || deps.store == nil || deps.store.Public() == nil || sessionID == "" {
		return
	}
	// Exit the current branch's Plan state first so switching branches never
	// leaks the previous branch's Plan mode or snapshots its Plan model as the
	// new branch's pre-plan baseline.
	if deps.work.Plan {
		deps.planProfile.ApplyPlanExit(deps.live, deps.creds, deps.work.UserOverrodeModel(), deps.work.UserOverrodeThinking())
	} else {
		deps.planProfile.Reset()
		if deps.live != nil {
			deps.live.PrePlanHeader = nil
		}
	}
	st, found := cli.LoadPlanState(deps.store, sessionID, leafID)
	if !found || internalplan.NormalizeMode(st.Mode) != internalplan.ModePlan {
		if found {
			deps.work.RestorePersistedState(st)
		} else {
			deps.work.RestorePersistedState(internalplan.PersistedState{Mode: internalplan.ModeDefault})
		}
		deps.work.ClearUserOverrides()
		return
	}
	deps.work.RestorePersistedState(st)
	if _, err := deps.planProfile.ApplyPlanEnter(deps.live, deps.creds, st.UserOverrodeModel, st.UserOverrodeThinking); err != nil {
		deps.work.Plan = false
	}
}

func startFreshREPLPlanSession(out io.Writer, deps *replDeps, oldID string) string {
	cli.PersistTurn(out, deps)
	if deps.store != nil && deps.store.Public() != nil && deps.header.ID != "" && (deps.curLeaf != "" || deps.persisted > 0) {
		exited := deps.work.PersistedState()
		exited.Mode = internalplan.ModeDefault
		_, _ = cli.PersistPlanState(deps.store, deps.header.ID, deps.curLeaf, exited)
	}
	now := time.Now().UTC()
	newID := cli.NextUniqueSessionID(deps.store, oldID, now)
	model := deps.header.Model
	providerName := deps.header.Provider
	if deps.live != nil {
		model = deps.live.Model
		providerName = deps.live.ProviderName
	}
	deps.header = session.SessionHeader{
		ID:            newID,
		ParentSession: oldID,
		CreatedAt:     now,
		UpdatedAt:     now,
		Model:         model,
		Provider:      providerName,
		SystemPrompt:  deps.baseSysPrompt,
		Cwd:           deps.cwd,
	}
	if deps.agentCtx != nil {
		deps.agentCtx.SystemPrompt = deps.baseSysPrompt
		deps.agentCtx.Messages = nil
	}
	deps.curLeaf = ""
	deps.persisted = 0
	deps.msgEntryIDs = nil
	deps.lastBtw = nil
	deps.lastBtwBase = 0
	if deps.telemetry != nil {
		deps.telemetry.Reset()
	}
	if deps.snap != nil {
		deps.snap.Reset()
	}
	if deps.goal != nil {
		deps.goal.Clear()
	}
	deps.work.RestorePersistedState(internalplan.PersistedState{Mode: internalplan.ModeDefault})
	if deps.schedule != nil {
		deps.schedule.Reset()
	}
	if deps.reminders != nil {
		deps.reminders.DropOneShots()
	}
	deps.lastResumeIDs = nil
	if deps.swarmMgr != nil {
		deps.swarmMgr.Reset()
	}
	deps.hookDeps.SessionID = newID
	deps.subagentTracker = subagentstatus.Rebind(deps.subagentTracker, newID, deps.cwd)
	if deps.dispatcher != nil {
		if deps.reminders == nil {
			deps.reminders = runtime.NewReminderRegistry()
		}
		ssCfg := runtime.RunConfig{Reminders: deps.reminders}
		run.DispatchSessionStart(context.Background(), deps.dispatcher, &ssCfg, deps.hookDeps, "clear")
		deps.reminders = ssCfg.Reminders
	}
	return newID
}
