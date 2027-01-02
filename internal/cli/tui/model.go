package tui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/goal"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/memstatus"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/prompts"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/status"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/clipboard"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/memory"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/plugin"
	"github.com/sparrow-agent/sparrow-agent/internal/programstatus"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/swarm"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// Model is the root Bubble Tea model for the full-screen TUI. It composes a
// scrolling transcript (US-005) with the persistent status bar (#386) and a
// minimal input line, and owns the run lifecycle: on prompt submit it starts an
// agent run through the event bridge (bridge.go) and pumps the resulting tea.Msg
// stream into the transcript one message at a time. Downstream nodes grow the
// input into a full textarea (#390), render tool cards (#389), and wire the real
// session/run assembly (#392); the Init/Update/View contract and the alt-screen
// + quit-key handling stay stable.
type Model struct {
	opts  Options
	theme Theme
	// configPath is the user config.toml path used by /theme and /config to
	// persist choices. Captured at construction so tests can point it at a temp
	// file.
	configPath string
	// terminalDark records the terminal background reported by bubbletea, used
	// to resolve the "auto" theme.
	terminalDark bool
	// awaitingBackground is true while inline mode with the "auto" theme has
	// not yet heard back from the terminal-background probe (OSC 11, requested
	// in Init). Until it resolves, the banner is pinned in the live region (see
	// transcript.bannerPinned) so a dark→light flip repaints it in place instead
	// of printing a second copy into scrollback.
	awaitingBackground bool
	// themePicker is the interactive /theme chooser modal.
	themePicker themePicker
	// configPicker is the interactive /config boolean-settings modal.
	configPicker configPicker
	swarmBoard   swarmBoard
	// ask is the modal a plugin tool opens through the host ui/ask request.
	ask askDialog
	// planModal is the post-draft approval menu rendered when a Plan run finishes.
	planModal planApprovalModal
	// btw is the bottom /btw overlay panel, isolated from the main transcript.
	btw       btwPanel
	btwSeq    uint64
	btwCancel context.CancelFunc
	btwCopyFn func(string) tea.Cmd

	// width and height track the terminal size reported by tea.WindowSizeMsg.
	// They are zero until the first size message arrives; View degrades to a
	// minimal render in that window.
	width  int
	height int

	// transcript is the scrolling message log (user / assistant / system turns).
	transcript transcript

	// input is the multi-line prompt editor (#390). It wraps a bubbles textarea
	// so CJK / emoji are edited by rune (no dropped-byte bug), Enter submits and
	// Shift+Enter inserts a newline. It is blurred while a run is in flight.
	input input

	// history holds previously submitted inputs (prompts and slash commands, in
	// order), and histIdx is the browse cursor into it: len(history) means "not
	// browsing — on the live draft", any smaller index points at a recalled entry.
	// histDraft stashes the in-progress buffer when browsing begins so ↓ past the
	// newest entry restores it. ↑/↓ walk history when the caret is on the first /
	// last line of the composer, so multi-line editing is unaffected.
	history   []string
	histIdx   int
	histDraft string

	// running is true while an agent run is draining through runCh. Input submit
	// is gated on it so a new run cannot start mid-run.
	running bool
	// runCh is the bridge channel for the in-flight run, or nil when idle. Update
	// re-issues waitForEvent(runCh) after every bridged msg except runEndMsg.
	runCh chan tea.Msg

	// startRunFn launches an agent run for the submitted prompt, returning the
	// bridge channel and the first waitForEvent Cmd (see bridge.startRun). It is
	// bound to runSession.startRun by withSession (#392): the real binding
	// constructs an AgentContext + RunConfig from opts and the live session. It is
	// nil for a session-less model (the pure constructor / tests), in which case a
	// submit records the prompt but starts no run.
	startRunFn func(prompt string) (chan tea.Msg, tea.Cmd)
	// startReminderRunFn launches a scheduled-reminder run as plain text
	// (skipping @path/@image expansion and AllowReadRoots). Falls back to
	// startRunFn when unset (e.g. unit tests that only stub startRunFn).
	startReminderRunFn func(prompt string) (chan tea.Msg, tea.Cmd)
	// startRecapFn launches an isolated background recap request. It is bound to
	// runSession.recapCmd by withSession; nil for a session-less model.
	startRecapFn func(turns int, auto bool, reqSeq int) tea.Cmd
	// startPredictFn launches an isolated next-prompt prediction request; nil
	// when session-less.
	startPredictFn func(seq int, withStyle bool) tea.Cmd
	// prediction owns next-prompt prediction state.
	prediction predictionState

	// recap owns the auto-recap timer/request generations and the monotonic
	// conversation revision that was last recapped.
	recap recapState

	// scheduleTimer tracks the session-local reminder idle timer generation.
	scheduleTimer scheduleTimerState

	// session is the assembled run/persistence state (store, header, growing
	// context, live config). It is nil for a session-less model; when set, the
	// model persists the conversation to ~/.sparrow/sessions after each turn ends.
	session *runSession

	// interruptFn cancels the in-flight run (the first stage of the two-stage
	// interrupt, FR-14): pressing Esc / Ctrl+C while running signals the run to
	// stop rather than quitting the program. It is a seam wired alongside
	// startRunFn by session assembly (#392) — typically the run ctx's cancel
	// func. Until then it may be nil, in which case an interrupt while running is
	// a safe no-op (the pump keeps draining until it ends on its own).
	interruptFn func()

	// quitting is set when a quit key (Ctrl+C / Ctrl+D) is seen, so View can be a
	// no-op on the final frame while the program tears down and restores the
	// terminal.
	quitting bool

	// statusBar renders the persistent bottom line (#386, US-003). It is fed the
	// terminal width, telemetry-derived context usage, and the async git probe
	// result; View renders it just above the input line.
	statusBar statusBar
	// statusEnabled gates OSC 7501 emission to a real terminal. statusLine runs
	// the optional [status_line] external command when configured.
	statusEnabled bool
	statusLine    statusLineState
	// runInterrupted marks that the active run was interrupted by the user so
	// OSC 7501 run-end reporting emits idle rather than error.
	runInterrupted bool
	// inlineMode enables optional primary-screen native scrollback rendering.
	inlineMode         bool
	pendingClearScreen bool
	pendingPrint       []string
	printDeferred      bool
	scrollbackPrinted  bool
	liveWasVisible     bool
	lastFrameHeight    int

	// cwd is the launch directory, captured once at construction and reused for
	// the git probe and the status bar's path display.
	cwd string

	// slash is the shared slash-command registry (#383) the TUI consults exactly
	// as the REPL does: /model, /help, user templates, plugin commands and skills.
	// It is bound to live so a /model switch mutates the same config the run loop
	// reads. Built in NewModel (built-ins + disk templates) and rebuilt in
	// withSession against the session's live config.
	slash *runtime.SlashRegistry
	// live is the mutable run configuration the /model command switches. In a
	// session-bound model it is the SAME pointer the run loop reads (set by
	// withSession), so a switch takes effect on the next turn.
	live *cli.LiveConfig
	// creds is the shared credential store backing /models, /model picker, and
	// live agent turns.
	creds *provider.CredentialStore
	// menu is the autocomplete popup shown while a "/name" is being typed (#391).
	// It filters slash by the typed prefix; the model intercepts arrow/Tab/Enter
	// keys to drive it before delegating to the textarea.
	menu slashMenu
	// fileMenu is the @ file/directory autocomplete popup shown when typing an
	// @token in the composer.
	fileMenu         fileMenu
	fileIndex        []ui.FileEntry
	fileIndexLoaded  bool
	fileIndexLoading bool
	fileIndexAt      time.Time
	fileIndexFn      func(string) ([]ui.FileEntry, error)
	absDirCache      map[string]absDirCacheEntry
	absDirLoadingDir string
	absDirListFn     func(string) ([]ui.FileEntry, error)
	// picker is the interactive model-selection overlay opened by bare `/model`
	// when `[[models]]` entries are configured in config.toml.
	picker modelPicker
	// sessionPicker is the interactive session-selection overlay opened by `/resume`.
	sessionPicker sessionPicker
	// defaultModel is the configured startup default model id shown as the
	// picker's "default" marker. Ctrl+S updates it after persisting config.toml.
	defaultModel string

	// toolCards indexes the rich tool-call cards (#389, US-006) by tool-call id so
	// a toolEndMsg can locate the card started earlier and flip its state / attach
	// the parsed response. Each card is also appended to the transcript as an
	// ordered block (by pointer), so mutating one here re-renders it inline on the
	// next reflow.
	toolCards map[string]*toolCard
	// lastToolCard points at the most recently started card (used by tests to
	// observe card state transitions; Ctrl+O toggles the latest prompt's
	// collapsible blocks).
	lastToolCard *toolCard

	// draggingScrollbar is set while the left mouse button is held after pressing
	// on the transcript scrollbar column, so subsequent motion events drag the
	// thumb (and scroll the viewport) until the button is released.
	draggingScrollbar bool

	// sel is the current mouse text selection over the rendered shell (screen
	// cells). A left-press off the scrollbar starts it, drag extends it, and it
	// persists after release so Ctrl+C can copy the highlighted text.
	sel selection

	// spinner is the animated "working" indicator (verb + elapsed/token/effort
	// stats) shown on the row above the input while a run is in flight.
	spinner spinner

	// subagents is the ordered set of live sub-agents dispatched by the `task`
	// tool (SPEC 4.4, US-006). A toolStartMsg with name=="task" adds a row (and
	// records its start time), subagentProgressMsg refreshes activity/tokens, and
	// the task's toolEndMsg removes it. View renders it as a multi-line panel just
	// above the spinner; it contributes zero rows when empty.
	subagents subagentPanel

	// pastes stores the full text of collapsed multi-line pastes, keyed by the id
	// shown in the "[Pasted text #N +M lines]" placeholder left in the composer.
	// submit expands the placeholders back to their content before sending, so a
	// large paste never floods the editor (mirroring Claude Code).
	pastes map[int]string
	// pasteSeq is the monotonic counter behind the paste placeholder ids. It keeps
	// climbing across submits so ids stay unique for the session.
	pasteSeq int

	// images maps the id shown in an "[Image #N]" placeholder to the temp PNG a
	// Ctrl+V / Cmd+V image paste was saved to. submit expands the placeholder to an
	// "@image:<path>" reference so BuildUserContent attaches the image as
	// multimodal content (mirroring Claude Code's image paste).
	images map[int]string
	// imageSeq is the monotonic counter behind the image placeholder ids.
	imageSeq int

	// Double-Ctrl+C quit confirmation state: first Ctrl+C (when idle+empty, or
	// while interrupting a running turn) arms quitArmed within quitConfirmWindow;
	// a second Ctrl+C within the window exits. nowFn is injectable for tests.
	nowFn       func() time.Time
	quitArmed   bool
	quitArmedAt time.Time
	quitArmSeq  int

	// Dual-path clipboard copy state: copyNativeFn writes directly to the OS
	// clipboard (defaults to clipboard.Copy; injectable in tests), while
	// copyHintActive/copyHintSeq drive a transient "Copied" notice on the
	// status bar.
	copyNativeFn   func(string) error
	copyHintActive bool
	copyHintSeq    int

	// Mid-run input queueing and interrupt-and-redirect state (see queue.go):
	// queued holds prompts/slash commands submitted while running (executed in
	// FIFO order once the active run settles); rebuilding is true while /rebuild
	// runs (allowing queueing while disallowing Tab interrupt-and-redirect);
	// redirectQueued indicates Tab/Ctrl+Enter interrupted the active run to
	// switch immediately to queued input.
	queued         []queuedInput
	rebuilding     bool
	redirectQueued bool

	// dreamCancel cancels an in-flight manual /dream subprocess. While non-nil
	// m.running is true and Esc/Ctrl+C cancel the dream rather than the agent run.
	dreamCancel  context.CancelFunc
	verifyCancel context.CancelFunc
	// dreamMemoryRoot overrides dream root resolution in tests.
	dreamMemoryRoot string

	// User-initiated ! / !! shell execution state (shell.go). shellCancel is
	// kept separate from interruptFn so shell cancellation never clobbers the
	// session's agent interrupt hook.
	shellRunning bool
	shellCancel  context.CancelFunc
	shellExit    context.CancelFunc
	shellCard    *toolCard
	shellOutput  string
	shellSeq     int
	shellRunFn   func(ctx context.Context, cwd, command string, exclude bool, ch chan tea.Msg)

	// runTools counts tools started in the active run for the completion summary.
	runTools          int
	runTerminalFailed bool
}

const (
	quitConfirmWindow = 2 * time.Second
	quitConfirmHint   = "Press Ctrl+C again to exit"
	copyHintDuration  = 1500 * time.Millisecond
	copyHintText      = "Copied"
	fileIndexTTL      = 15 * time.Second
)

type absDirCacheEntry struct {
	entries []ui.FileEntry
	at      time.Time
}

// NewModel builds the root model from the assembled Options. It reads the
// current working directory (for the status bar's path display and git probe)
// and assembles the shared slash-command registry (#391), which reads the user
// prompt-template dirs (~/.sparrow/{commands,prompts}) and the pre-loaded skills;
// missing dirs are not an error. The registry is bound here to a live config
// derived from Options; withSession rebinds it to the session's live config so a
// /model switch reaches the run loop.
func NewModel(opts Options) Model {
	live := cli.NewLiveConfig(opts.liveConfigParams())
	creds := cli.NewCredentialStore(opts.ProviderName, opts.APIKey, opts.APIKeySource, opts.ActiveCredential)
	return newModelFromParts(opts, live, creds, newSlashRegistry(opts, live, creds))
}

func newModelWithSession(opts Options, s *runSession, history []agentcore.Message) Model {
	return newModelFromParts(opts, s.live, s.creds, s.slash).withSession(s, history)
}

func newModelFromParts(opts Options, live *cli.LiveConfig, creds *provider.CredentialStore, slash *runtime.SlashRegistry) Model {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	theme := ResolveTheme(opts.Theme, true)
	SetMarkdownDark(theme.Dark)
	transcript := newTranscript(theme)
	transcript.inlineMode = opts.InlineScroll
	transcript.showThinking = !opts.HideThinking
	transcript.showTools = !opts.HideToolCalls
	// In inline mode, the "auto" theme assumes a dark terminal until the OSC 11
	// reply lands, so keep the banner in the live region until then: it can
	// repaint in place, whereas a banner already printed into scrollback cannot
	// be erased.
	awaitingBackground := opts.InlineScroll && theme.Name == "auto"
	transcript.bannerPinned = awaitingBackground
	live.ConfigPath = defaultConfigPath()
	return Model{
		opts:               opts,
		theme:              theme,
		configPath:         defaultConfigPath(),
		terminalDark:       true,
		awaitingBackground: awaitingBackground,
		transcript:         transcript,
		input:              newInputWithTheme(theme),
		cwd:                cwd,
		statusBar:          newStatusBar(theme, opts, cwd),
		statusEnabled:      programstatus.IsTerminal(os.Stdout),
		statusLine:         newStatusLineState(opts),
		toolCards:          make(map[string]*toolCard),
		slash:              slash,
		live:               live,
		creds:              creds,
		menu:               newSlashMenu(theme),
		fileMenu:           newFileMenu(theme),
		picker:             newModelPicker(theme),
		sessionPicker:      newSessionPicker(theme),
		defaultModel:       opts.DefaultModel,
		spinner:            newSpinner(theme),
		recap:              newRecapState(opts.AutoRecap, opts.AutoRecapIdle),
		prediction:         newPredictionState(opts.PredictPrompt, opts.PredictPromptHistory),
		inlineMode:         opts.InlineScroll,
		pastes:             make(map[int]string),
		images:             make(map[int]string),
	}
}

// withSession binds the assembled run session to the model: it wires the real
// run seam (startRunFn) and, for a resumed session, replays the prior history
// into the transcript so the user sees the conversation so far before entering
// interactive mode. Run calls it right after NewModel; the session-less
// constructor path (tests, pure construction) leaves startRunFn nil.
func (m Model) withSession(s *runSession, history []agentcore.Message) Model {
	m.session = s
	m.statusLine.foldMetrics(history)
	m.startRunFn = s.startRun
	m.startReminderRunFn = s.startReminderRun
	m.startRecapFn = s.recapCmd
	m.startPredictFn = s.predictPromptCmd
	m.interruptFn = s.interrupt
	// Rebind the registry to the session's own one (assembled against s.live, the
	// very config the run loop reads via buildConfig) so /model mutates the live
	// config, /trust reaches the session's trust manager (registered in
	// newRunSessionWithStore), and /status can list skill/plugin/user commands.
	m.live = s.live
	m.creds = s.creds
	m.slash = s.slash
	m.transcript.addBanner(renderBanner(m.theme, m.opts, m.cwd))
	if warnings := formatStartupWarnings(m.opts.StartupWarnings, s.startupWarnings); warnings != "" {
		m.transcript.addWarning(warnings)
	}
	if warnings := runtime.FormatSkillWarnings(m.opts.SkillWarnings); warnings != "" {
		m.transcript.addWarning(warnings)
	}
	seedTranscript(&m.transcript, history)
	return m
}

func formatStartupWarnings(groups ...[]string) string {
	var lines []string
	for _, g := range groups {
		for _, w := range g {
			if t := strings.TrimSpace(w); t != "" {
				lines = append(lines, t)
			}
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "[Startup warnings]\n  " + strings.Join(lines, "\n  ")
}

// Init implements tea.Model. It kicks off the async git probe so the status bar
// can show the branch/dirty state as soon as it resolves; the alt-screen is
// requested declaratively via the AltScreen field on the View returned by View.
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{fetchGitCmd(m.cwd), m.input.Focus(), func() tea.Msg {
		return tea.RequestBackgroundColor()
	}}
	if cmd := m.maybeStartBackgroundDreamCmd(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.statusCmd(programstatus.Root(programstatus.StateIdle, "Ready")); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if tick := m.statusLineTick(); tick != nil {
		cmds = append(cmds, tick)
	}
	if m.awaitingBackground {
		// Safety valve: terminals that never answer the OSC 11 probe must not
		// keep the banner pinned in the live region forever.
		cmds = append(cmds, tea.Tick(backgroundProbeTimeout, func(time.Time) tea.Msg {
			return backgroundProbeTimeoutMsg{}
		}))
	}
	return tea.Batch(cmds...)
}

// backgroundProbeTimeout bounds how long the startup banner waits for the OSC 11
// reply before it is allowed into scrollback anyway. Terminals that never answer
// the probe (some tmux / CI setups) would otherwise keep the banner pinned in the
// live region forever.
const backgroundProbeTimeout = 500 * time.Millisecond

// backgroundProbeTimeoutMsg reports that the terminal-background probe went
// unanswered, so startup stops waiting for it.
type backgroundProbeTimeoutMsg struct{}

// releaseBanner ends the wait for the terminal background probe, unpinning the
// startup banner so the next Update flushes it into scrollback exactly once (in
// whichever palette is current). Safe to call after it already ran.
func (m *Model) releaseBanner() {
	m.awaitingBackground = false
	m.transcript.bannerPinned = false
}

// Update implements tea.Model. It tracks the terminal size, drives the minimal
// input line, starts runs on submit, and pumps bridged run events into the
// transcript and status bar. It quits on the standard exit keys (Ctrl+C /
// Ctrl+D).
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	return m.wrapInlineUpdate(msg)
}

func (m Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.relayout()
		lineCmd := m.requestStatusLine()
		return m, lineCmd

	case quitArmExpireMsg:
		if msg.seq == m.quitArmSeq {
			m.disarmQuit()
		}
		return m, nil

	case copyHintExpireMsg:
		if msg.seq == m.copyHintSeq {
			m.copyHintActive = false
			m.syncStatusHint()
		}
		return m, nil

	case gitInfoMsg:
		m.statusBar.SetGit(msg)
		return m, nil

	case fileIndexMsg:
		m.fileIndexLoading = false
		if msg.err == nil {
			m.fileIndex = msg.entries
			m.fileIndexLoaded = true
			m.fileIndexAt = m.now()
		}
		if !m.hasModalPicker() && !m.menu.active {
			if query, startCol, endCol, ok := fileTokenAtCursor(m.input.Value(), m.input.Line(), m.input.Column()); ok && !ui.IsFilesystemPathQuery(query) {
				if msg.err != nil && !m.fileIndexLoaded {
					m.fileMenu.close()
				} else {
					m.fileMenu.refresh(query, m.input.Line(), startCol, endCol, m.fileIndex)
				}
				m.relayout()
			}
		}
		return m, nil

	case absDirListMsg:
		if m.absDirLoadingDir == msg.fsDir {
			m.absDirLoadingDir = ""
		}
		if msg.err == nil {
			if m.absDirCache == nil || len(m.absDirCache) >= 64 {
				m.absDirCache = make(map[string]absDirCacheEntry)
			}
			m.absDirCache[msg.fsDir] = absDirCacheEntry{
				entries: msg.entries,
				at:      m.now(),
			}
		}
		if !m.hasModalPicker() && !m.menu.active {
			if query, startCol, endCol, ok := fileTokenAtCursor(m.input.Value(), m.input.Line(), m.input.Column()); ok &&
				!m.fileMenu.isDismissedAt(m.input.Line(), startCol) &&
				ui.IsFilesystemPathQuery(query) {
				if displayDir, fsDir, baseQuery, splitOK := ui.SplitFilesystemPathQuery(query); splitOK && fsDir == msg.fsDir {
					if msg.err != nil {
						if _, has := m.absDirCache[fsDir]; !has {
							m.fileMenu.close()
						}
					} else {
						m.fileMenu.setFiltered(ui.MatchDirectoryEntries(msg.entries, displayDir, baseQuery, fileMenuMaxCandidates), m.input.Line(), startCol, endCol)
					}
					m.relayout()
				}
			}
		}
		return m, nil

	case shellChunkMsg:
		return m.handleShellChunk(msg)

	case shellDoneMsg:
		next, cmd := m.handleShellDone(msg)
		return withScheduleTimer(next, cmd)

	case verifyDoneMsg:
		if m.verifyCancel != nil {
			m.verifyCancel()
			m.verifyCancel = nil
		}
		m.running = false
		m.spinner.unpin()
		m.spinner.stop()
		m.transcript.addSystem(string(msg))
		m.relayout()
		if len(m.queued) > 0 && !m.quitting {
			return withScheduleTimer(m.dispatchQueued())
		}
		return withScheduleTimer(m, tea.Batch(m.input.Focus(), m.statusCmd(programstatus.Root(programstatus.StateIdle, "Verification finished"))))

	case tea.BackgroundColorMsg:
		// Feed the terminal's real background to the Markdown renderer so glamour
		// picks a matching light/dark palette WITHOUT issuing its own terminal
		// query (which would leak its reply into the input — see SetMarkdownDark).
		m.terminalDark = msg.IsDark()
		if m.theme.Name == "auto" {
			// Use applyThemePalette instead of applyTheme so a late probe reply
			// after backgroundProbeTimeout never clears/reprints already-flushed
			// scrollback blocks. When the banner is still pinned, it repaints in
			// place and releaseBanner lets it flush once in the resolved palette.
			prevDark := m.theme.Dark
			m.applyThemePalette(ResolveTheme("auto", m.terminalDark))
			m.releaseBanner()
			// If the timeout already drained the banner into pendingPrint during
			// the 35ms defer window, nothing has been printed to scrollback yet:
			// drop the stale buffer and rewind so it re-drains in the new palette.
			if m.theme.Dark != prevDark && m.inlineMode && !m.scrollbackPrinted && len(m.pendingPrint) > 0 {
				m.pendingPrint = nil
				m.printDeferred = false
				m.transcript.resetFlush()
			}
			return m, nil
		}
		m.releaseBanner()
		SetMarkdownDark(m.theme.Dark)
		m.transcript.reflow()
		return m, nil

	case backgroundProbeTimeoutMsg:
		m.releaseBanner()
		return m, nil

	case recapTimerMsg:
		return m.handleRecapTimer(msg)

	case scheduleTickMsg:
		return m.handleScheduleTick(msg)

	case recapDoneMsg:
		return m.handleRecapDone(msg)

	case predictionDoneMsg:
		return m.handlePredictionDone(msg)

	case statusLineMsg:
		return m.handleStatusLineMsg(msg)

	case statusLineTickMsg:
		tick := m.statusLineTick()
		lineCmd := m.requestStatusLine()
		return m, tea.Batch(tick, lineCmd)

	case btwDoneMsg:
		if msg.seq == m.btwSeq {
			if m.btwCancel != nil {
				m.btwCancel()
				m.btwCancel = nil
			}
			if m.session != nil && msg.side != nil && msg.err == nil {
				m.session.lastBtw = msg.side
				m.session.lastBtwBase = msg.base
			}
		}
		m.btw.applyDone(msg)
		m.relayout()
		return withScheduleTimer(m, nil)

	case tea.MouseWheelMsg:
		if m.inlineMode {
			return m, nil
		}
		// When the /btw bottom overlay is open and the wheel scrolls over it,
		// scroll the overlay body instead of the main transcript.
		if m.btw.active && msg.Y >= m.transcript.viewportHeight() {
			switch msg.Button {
			case tea.MouseWheelUp:
				m.btw.scrollBy(-3, m.theme, m.width, m.btwMaxHeight())
			case tea.MouseWheelDown:
				m.btw.scrollBy(3, m.theme, m.width, m.btwMaxHeight())
			}
			return m, nil
		}
		// Mouse-wheel scrolling reaches the transcript viewport whether idle or
		// running, so history stays scrollable with the wheel — not just PgUp/PgDn.
		// The viewport (MouseWheelEnabled by default) turns the wheel event into a
		// scroll; enabling MouseModeCellMotion in View is what makes the terminal
		// deliver these events under the alt-screen at all.
		cmd := m.transcript.update(msg)
		m.sel = selection{}
		return m, cmd

	case tea.MouseClickMsg:
		if m.ask.active {
			if msg.Button == tea.MouseLeft {
				w := m.width
				if w <= 0 {
					w = 80
				}
				if m.ask.handleMouseClick(m.theme, w, msg.Y) {
					focusCmd := m.input.Focus()
					m.relayout()
					return m, focusCmd
				}
			}
			return m, nil
		}
		if m.inlineMode {
			return m, nil
		}
		// A left press on the scrollbar column grabs the thumb (jump + drag). A left
		// press anywhere else begins a text selection at that cell, replacing any
		// prior one; a bare click (no drag) leaves it empty so it clears the old
		// highlight without starting a copyable range.
		if msg.Button == tea.MouseLeft {
			if m.onScrollbar(msg.X, msg.Y) {
				m.draggingScrollbar = true
				m.transcript.scrollToRow(msg.Y)
				return m, nil
			}
			m.sel = selection{active: true, dragging: true, anchor: point{msg.X, msg.Y}, cursor: point{msg.X, msg.Y}}
			return m, nil
		}
		return m, nil

	case tea.MouseMotionMsg:
		if m.inlineMode {
			return m, nil
		}
		// While the thumb is grabbed, vertical motion drags it regardless of the
		// cursor's column. Otherwise, motion after a left press extends the text
		// selection to the current cell.
		if m.draggingScrollbar {
			m.transcript.scrollToRow(msg.Y)
			return m, nil
		}
		if m.sel.dragging {
			m.sel.cursor = point{msg.X, msg.Y}
		}
		return m, nil

	case tea.MouseReleaseMsg:
		if m.inlineMode {
			return m, nil
		}
		wasDragging := m.draggingScrollbar
		m.draggingScrollbar = false
		if m.sel.dragging {
			m.sel.cursor = point{msg.X, msg.Y}
			m.sel.dragging = false
			if !wasDragging && m.sel.anchor == m.sel.cursor {
				m.transcript.toggleAtRow(m.sel.anchor.y)
				return m, nil
			}
			if !m.sel.empty() {
				if text := m.selectedText(); text != "" {
					return m, m.copyToClipboard(text)
				}
			}
		}
		return m, nil

	case tea.PasteMsg:
		// Bracketed paste (e.g. Cmd+V / right-click paste): the terminal delivers
		// the whole clipboard payload as one message. A multi-line paste is
		// collapsed to a compact placeholder (expanded at submit); a single-line
		// paste is inserted verbatim. Allowed both idle and while running.
		if m.ask.active {
			if m.ask.allowFreeText {
				m.ask.text = append(m.ask.text, []rune(msg.Content)...)
				m.relayout()
			}
			return m, nil
		}
		if m.swarmBoard.active {
			m.swarmBoard.pasteText(msg.Content)
			m.relayout()
			return m, nil
		}
		if !m.hasModalPicker() {
			return m.handlePaste(msg.Content)
		}
		return m, nil

	case tea.ClipboardMsg:
		// OSC52 clipboard read reply (from tea.ReadClipboard on Ctrl+V / Cmd+V).
		// Route through the same collapse-or-insert path as bracketed paste.
		if m.ask.active {
			if m.ask.allowFreeText {
				m.ask.text = append(m.ask.text, []rune(msg.Content)...)
				m.relayout()
			}
			return m, nil
		}
		if m.swarmBoard.active {
			m.swarmBoard.pasteText(msg.Content)
			m.relayout()
			return m, nil
		}
		if !m.hasModalPicker() {
			return m.handlePaste(msg.Content)
		}
		return m, nil

	case clipboardImageMsg:
		if m.ask.active {
			return m, nil
		}
		// Reply to a Ctrl+V / Cmd+V image-read attempt. With an image, drop an
		// "[Image #N]" placeholder (expanded to an @image reference at submit); with
		// none, fall back to a normal OSC52 text read so plain-text paste still works.
		if !m.hasModalPicker() {
			if msg.ok {
				return m.handleImagePaste(msg.path)
			}
			return m, tea.ReadClipboard
		}
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)

	case swarmBoardTickMsg:
		if m.swarmBoard.active && msg.seq == m.swarmBoard.seq {
			m.swarmBoard.refresh()
			m.relayout()
			return m, m.tickSwarmBoard(msg.seq)
		}
		return m, nil

	case swarmBoardKillDoneMsg:
		if m.swarmBoard.active {
			if msg.err != nil {
				m.swarmBoard.notice = "kill failed: " + msg.err.Error()
			} else if msg.notice != "" {
				m.swarmBoard.notice = msg.notice
			}
			m.swarmBoard.refresh()
			m.relayout()
		}
		return m, nil

	case spinnerTickMsg:
		// Advance the working animation and schedule the next frame, but only while
		// a run is in flight; once idle the tick is not re-issued so the spinner
		// stops without a lingering goroutine.
		if !m.running {
			return m, nil
		}
		m.spinner.advance()
		return m, m.tickSpinner()

	case textDeltaMsg:
		m.spinner.addTokens(msg.delta)
		m.transcript.appendDelta(msg.delta)
		m.remoteEcho(msg.delta)
		return m, m.pumpNext()

	case turnStartMsg:
		m.transcript.startActivity()
		return m, m.pumpNext()

	case turnEndMsg:
		m.transcript.finalizeActivity(msg.thoughtDuration, thinkingFromContent(msg.msg.Content))
		m.transcript.finalizeTurn(msg.msg)
		// Surface a failed or empty turn so a provider/API error is never silent.
		// The loop delivers request failures (e.g. a 4xx from the endpoint) as a
		// terminal assistant message with stopReason error/aborted via TurnEndEvent
		// — not as the run's result error (runEndMsg.err) — so without this check
		// the TUI would finalize an empty turn and return to the prompt with no
		// output at all. Mirrors the headless driver and the line-based REPL.
		switch msg.msg.StopReason {
		case agentcore.StopReasonError:
			m.runTerminalFailed = true
			reason := strings.TrimSpace(msg.msg.ErrorMessage)
			if reason == "" {
				reason = "the provider returned an error with no message"
			}
			m.transcript.addSystem("error: " + reason)
		case agentcore.StopReasonAborted:
			m.runTerminalFailed = true
			m.transcript.addSystem("error: aborted")
		default:
			// A turn that ends cleanly (end_turn) but produced no text, no thinking,
			// and no tool calls means the endpoint accepted the request but sent back
			// nothing usable (e.g. a 200 whose body was not in the wire format this
			// protocol expects). Note it instead of showing nothing.
			if len(msg.msg.Content) == 0 && len(msg.results) == 0 {
				m.transcript.addSystem("note: empty response from the model (no content). " +
					"Check that --model, --base-url and --protocol match the same provider.")
			}
		}
		return m, m.pumpNext()

	case toolStartMsg:
		// Create a rich tool-call card, index it by id for the later end event, and
		// append it as an ordered transcript block so it renders inline (#389).
		if m.running {
			m.runTools++
		}
		card := &toolCard{
			id: msg.id, name: msg.name, input: msg.input, state: cardRunning,
			batch: msg.batchID, batchSize: msg.batchSize, index: msg.index,
		}
		m.toolCards[msg.id] = card
		m.lastToolCard = card
		m.transcript.addToolCard(card)
		m.remoteEcho("\n· " + msg.name + "\n")
		// A `task` tool call dispatches a sub-agent: open a status-panel row keyed by
		// the tool-call id (matching the later progress/end events) and record its
		// start so elapsed can be shown live (SPEC 4.4).
		if msg.name == "task" {
			m.subagents.add(msg.id, taskDescription(msg.input), time.Now())
			m.relayout() // the new panel row shrinks the transcript to fit
		}
		return m, m.pumpNext()

	case toolUpdateMsg:
		// A `task` sub-agent forwards its text as incremental tool-update deltas;
		// accumulate them onto the matching panel row so the expanded view can show
		// the running output. appendOutput is a no-op for non-task ids (nothing to
		// attach to), so ordinary tool updates are unaffected. Relayout only when the
		// delta lands on the currently expanded row, whose growing output changes the
		// panel height; other rows' output is buffered without touching the layout.
		m.subagents.appendOutput(msg.id, msg.partial)
		if m.subagents.expandedID() == msg.id {
			m.relayout()
		}
		return m, m.pumpNext()

	case subagentProgressMsg:
		if msg.done {
			m.subagents.remove(msg.id)
			m.subagents.removePrefix(msg.id + ":")
		} else {
			m.subagents.updateWithModel(msg.id, msg.desc, msg.model, msg.activity, msg.tokens, time.Now())
		}
		m.relayout()
		return m, m.pumpNext()

	case toolEndMsg:
		// Flip the card's state and attach the parsed response tree. The card is
		// held by pointer in the transcript, so a reflow re-renders it in place.
		if card, ok := m.toolCards[msg.id]; ok {
			if msg.ok {
				card.state = cardSuccess
			} else {
				card.state = cardWarn
			}
			// A tool that reported a diff (edit) gets a colored Diff section; the
			// diff is also embedded in the result text, so strip it there to keep
			// the card from showing the change twice (#560).
			result := msg.result
			if diff, ok := ui.DiffFromDetails(msg.details); ok {
				card.diff = diff
				result = stripDiffTail(result)
			}
			card.response = parseToolResultFor(card.name, result)
			m.transcript.reflow()
		}
		// Retire the sub-agent's status-panel row (a no-op for non-task tools whose id
		// was never added), reclaiming its reserved height.
		removedSub := false
		if _, wasSub := m.subagents.byID[msg.id]; wasSub {
			m.subagents.remove(msg.id)
			removedSub = true
		}
		if m.subagents.removePrefix(msg.id + ":") {
			removedSub = true
		}
		if removedSub {
			m.relayout()
		}
		return m, m.pumpNext()

	case telemetryMsg:
		// Feed the status bar's context-usage readout, and retain the event on the
		// session's telemetry holder so /status can render the cumulative + last-run
		// telemetry report (US-002, #292). Then keep the pump running.
		m.statusBar.SetTelemetry(telemetryEventView{
			util:   msg.ev.ContextUtilization,
			window: msg.ev.ContextWindow,
			tokens: msg.ev.ContextTokens,
		})
		if m.session != nil && m.session.telemetry != nil {
			m.session.telemetry.Fold(msg.ev)
		}
		return m, m.pumpNext()

	case toolBatchEndMsg:
		m.transcript.markBatchSettled(msg.batchID)
		m.transcript.reflow()
		return m, m.pumpNext()

	case compactionStartMsg:
		m.spinner.pin("Compacting conversation")
		return m, m.pumpNext()

	case compactionMsg:
		m.spinner.unpin()
		m.transcript.addSystem("(context compacted)")
		return m, m.pumpNext()

	case compactDoneMsg:
		if m.session != nil {
			m.statusLine.foldMetrics(m.session.agentCtx.Messages)
		}
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		m.rebuilding = false
		var status, autoRecap tea.Cmd
		if msg.err != nil {
			m.transcript.addSystem("compaction failed: " + msg.err.Error() + " (context left unchanged)")
			status = m.statusCmd(programstatus.Root(programstatus.StateError, msg.err.Error()))
		} else {
			m.recap.conversationRev++
			m.transcript.addSystem(msg.summary)
			status = m.statusCmd(programstatus.Root(programstatus.StateDone, "Conversation compacted"))
			if m.session != nil && m.live != nil && m.live.ContextWindow > 0 {
				tokens := compaction.EstimateContextTokens(m.session.agentCtx.Messages).Tokens
				m.statusBar.SetTelemetry(telemetryEventView{
					util:   float64(tokens) / float64(m.live.ContextWindow),
					window: m.live.ContextWindow,
					tokens: tokens,
				})
			}
			autoRecap = m.scheduleAutoRecap()
		}
		if msg.err == nil && !m.quitting && !m.quitArmed && len(m.queued) > 0 {
			return withScheduleTimer(m.dispatchQueued())
		}
		if len(m.queued) > 0 && !m.quitting {
			m.restoreQueuedToComposer(m.queued)
			m.queued = nil
		}
		m.relayout()
		return withScheduleTimer(m, tea.Batch(status, autoRecap))

	case dreamDoneMsg:
		next, cmd := m.handleDreamDone(msg)
		return withScheduleTimer(next, cmd)

	case flushScrollbackMsg:
		m.printDeferred = false
		return m, nil

	case rebuildDoneMsg:
		if m.session != nil {
			m.statusLine.foldMetrics(m.session.agentCtx.Messages)
		}
		// A manual /rebuild finished: clear the pinned "Preparing conversation
		// context…" spinner (no run is pumping, so stop it and drop out of the
		// running state) and report the outcome. rebuild() already applied the
		// rebuilt messages and set session.compacted on success.
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		m.rebuilding = false
		var autoRecap tea.Cmd
		if msg.err != nil {
			m.transcript.addSystem("rebuild failed: " + msg.err.Error() + " (context left unchanged)")
		} else {
			m.recap.conversationRev++
			m.transcript.addSystem(msg.summary)
			autoRecap = m.scheduleAutoRecap()
		}
		if msg.err == nil && !m.quitting && !m.quitArmed && len(m.queued) > 0 {
			return withScheduleTimer(m.dispatchQueued())
		}
		if len(m.queued) > 0 && !m.quitting {
			m.restoreQueuedToComposer(m.queued)
			m.queued = nil
		}
		m.relayout()
		return withScheduleTimer(m, autoRecap)

	case pluginAskMsg:
		if msg.ctx != nil && msg.ctx.Err() != nil {
			if msg.reply != nil {
				select {
				case msg.reply <- plugin.AskResponse{Cancelled: true}:
				default:
				}
			}
			if msg.structured != nil {
				select {
				case msg.structured <- askUserQuestionReply{cancelled: true}:
				default:
				}
			}
			return m, m.pumpNext()
		}
		if m.ask.active {
			// One dialog at a time: a concurrent request is cancelled rather
			// than replacing the open question and stranding its waiter.
			if msg.reply != nil {
				select {
				case msg.reply <- plugin.AskResponse{Cancelled: true}:
				default:
				}
			}
			if msg.structured != nil {
				select {
				case msg.structured <- askUserQuestionReply{cancelled: true}:
				default:
				}
			}
			return m, m.pumpNext()
		}
		m.ask.openMsg(msg)
		m.relayout()
		return m, m.pumpNext()

	case pluginAskCancelMsg:
		if m.ask.active && msg.structured != nil && m.ask.structured == msg.structured {
			m.ask.finish(plugin.AskResponse{Cancelled: true})
			focusCmd := m.input.Focus()
			m.relayout()
			return m, tea.Batch(focusCmd, m.pumpNext())
		}
		return m, m.pumpNext()

	case runEndMsg:
		runElapsed := time.Since(m.spinner.start)
		wasRunning := m.spinner.running && !m.spinner.start.IsZero()
		succeeded := msg.err == nil && wasRunning && !m.runTerminalFailed
		endStatusCmd := m.statusCmd(m.runEndReport(msg.err))
		m.runInterrupted = false
		m.running = false
		m.runCh = nil
		if m.ask.active {
			m.ask.finish(plugin.AskResponse{Cancelled: true})
			m.input.Focus()
		}
		if m.session != nil {
			if m.session.plugins != nil {
				m.session.plugins.SetAsker(nil)
			}
			m.session.clearAskUserHandler()
		}
		m.transcript.closeActivity()
		m.fileIndexLoaded = false
		m.absDirCache = nil
		m.spinner.unpin()
		m.spinner.stop()
		wasRedirect := m.redirectQueued
		m.redirectQueued = false
		// The run is over: any still-open sub-agent rows are stale (their tasks ended
		// with the run), so clear the panel to reclaim its height.
		m.subagents = subagentPanel{}
		if m.session != nil {
			if n := m.session.steering.Close(); n > 0 {
				m.transcript.addSystem(fmt.Sprintf("discarded %d pending steering messages", n))
			}
			m.session.steering = nil
			if notice := m.session.work.Finish(); notice != "" {
				m.transcript.addSystem(notice)
			}
			for _, notice := range m.session.reviewGate.DrainNotices() {
				m.transcript.addSystem(notice)
			}
			if msg.err == nil {
				if sum := m.session.reviewGate.LastSummary(); sum != "" {
					m.transcript.addSystem(sum)
				}
			}
			m.session.sanitizeInterrupted()
		}
		if msg.err != nil && !wasRedirect {
			m.transcript.addSystem("Run ended: " + msg.err.Error())
		}
		if succeeded {
			summary := "Finished in " + formatElapsed(runElapsed)
			if m.runTools > 0 {
				summary += fmt.Sprintf(" · %d tool", m.runTools)
				if m.runTools != 1 {
					summary += "s"
				}
			}
			summary += " · done " + time.Now().Format("3:04 PM")
			m.transcript.addSystem(summary)
		}
		m.runTools = 0
		m.runTerminalFailed = false
		if succeeded {
			m.recap.conversationRev++
		}
		// Persist the turn's new messages as a branch so the conversation survives
		// exit and can be resumed (FR-16). This is race-free: the pump goroutine
		// owns agentCtx.Messages during the run and only sends runEndMsg after
		// DrainStream returns (loop done), so no goroutine is still writing the
		// context when persist reads it here on the tea goroutine. A save failure
		// is surfaced but non-fatal.
		if m.session != nil {
			// Run pump has finished: safe on the tea goroutine to fold session metrics.
			m.statusLine.foldMetrics(m.session.agentCtx.Messages)
			if err := m.session.persist(); err != nil {
				m.transcript.addSystem("Session save failed: " + err.Error())
			}
			if m.session.work.WasPlanRun() {
				if err := m.session.persistPlanState(); err != nil {
					m.transcript.addSystem("Plan state save failed: " + err.Error())
				}
			}
		}
		focus := m.input.Focus()
		if len(m.queued) > 0 && !m.quitting && !m.quitArmed && (wasRedirect || msg.err == nil) {
			next, qCmd := m.dispatchQueued()
			// If draining queued items only ran non-starting slash commands
			// (e.g. /status), we are now idle and must emit the run-end status.
			// When a new run already started, its working status stands.
			if nm, ok := next.(Model); ok && !nm.running {
				qCmd = tea.Batch(qCmd, endStatusCmd)
			}
			return withScheduleTimer(next, tea.Batch(focus, fetchGitCmd(m.cwd), qCmd))
		}
		if len(m.queued) > 0 && !m.quitting {
			m.restoreQueuedToComposer(m.queued)
			m.queued = nil
		}
		if succeeded && m.session != nil && !m.running && !m.hasModalPicker() &&
			m.session.work.WasPlanRun() && m.session.work.Plan &&
			m.session.work.LastRunDrafted() && !m.session.work.DraftStale() &&
			strings.TrimSpace(m.session.work.Draft()) != "" {
			m.planModal.open(prompts.EffectivePlanExecSummary(m.live))
		}
		m.relayout()
		var recapCmd, predictionCmd tea.Cmd
		if succeeded {
			recapCmd = m.scheduleAutoRecap()
			predictionCmd = m.schedulePromptPrediction()
		}
		return withScheduleTimer(m, tea.Batch(focus, fetchGitCmd(m.cwd), recapCmd, predictionCmd, endStatusCmd))

	case remoteInputMsg:
		if msg.source != nil {
			if m.session == nil || m.session.remote != msg.source {
				return m, nil
			}
			if !msg.source.hasClient() {
				return m, m.waitRemoteInput()
			}
		}
		if m.hasModalPicker() {
			return m, m.waitRemoteInput()
		}
		// A prompt arrived from the paired browser (remote-control). Always re-issue
		// the listener so successive remote prompts keep arriving. While a run is in
		// flight the prompt is refused with a note (mirroring the local single-run
		// gate); when idle it is echoed as a user block and run — as a slash command
		// if it starts with "/", else a normal prompt.
		text := strings.TrimSpace(msg.text)
		if goal.IsCommand(text) {
			m.transcript.addSystem("plan and goal commands require local input")
			m.relayout()
			return m, m.waitRemoteInput()
		}
		if cli.IsSteer(text) {
			m.handleSteer(text)
			return m, m.waitRemoteInput()
		}
		if m.running || text == "" {
			if m.running && text != "" {
				m.transcript.addSystem("(remote input ignored: a run is in progress)")
				m.relayout()
			}
			return m, m.waitRemoteInput()
		}
		if _, _, isShell := cli.ParseShellCommand(text); isShell {
			m.transcript.addSystem("(remote shell commands (!) are disabled; run ! locally)")
			m.relayout()
			return m, m.waitRemoteInput()
		}
		var cmd tea.Cmd
		var next tea.Model = m
		if strings.HasPrefix(text, "/") || cli.ReviewCommand(text) != "" {
			next, cmd = m.execSlash(text, false)
		} else {
			m.transcript.addUser(text)
			m.remoteEcho("\n> " + text + "\n")
			m.relayout()
			next, cmd = m.startPrompt(text)
		}
		m = next.(Model)
		return m, tea.Batch(cmd, m.waitRemoteInput())
	}
	return m, nil
}

// handleKey processes a key press. It resolves the keys the shell owns —
// two-stage interrupt/quit, prompt submit, transcript scrolling — and delegates
// everything else (character entry, in-buffer cursor movement, Shift+Enter
// newline) to the input editor while idle. Keys are matched via KeyPressMsg
// .String() so the mapping is terminal-independent.
func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.ask.active {
		return m.handleAskKey(msg)
	}
	if !m.running && m.planModal.active {
		return m.handlePlanModalKey(msg)
	}
	// Any key other than Ctrl+C immediately cancels an armed double-Ctrl+C
	// quit window so resuming work never accidentally exits on a later Ctrl+C.
	if msg.String() != "ctrl+c" && m.quitArmed {
		m.disarmQuit()
	}
	if m.btw.active {
		return m.handleBtwPanelKey(msg)
	}
	if m.swarmBoard.active {
		return m.handleSwarmBoardKey(msg)
	}
	if !m.running && m.themePicker.active {
		return m.handleThemePickerKey(msg)
	}
	if !m.running && m.configPicker.active {
		return m.handleConfigPickerKey(msg)
	}
	if !m.running {
		// Any idle key press invalidates a not-yet-returned prediction request so
		// late results never land while the user is actively typing or navigating.
		m.invalidatePrediction()
	}

	// While idle with the /model selector overlay open, ↑/↓/j/k/Enter/Ctrl+S/Esc
	// drive the picker instead of the transcript or textarea. Copy and page-scroll
	// shortcuts plus Ctrl+C fall through so selection copy and dismissal work.
	if !m.running && m.picker.active {
		switch msg.String() {
		case "up", "k":
			m.picker.moveUp()
			return m, nil
		case "down", "j":
			m.picker.moveDown()
			return m, nil
		case "esc":
			m.picker.close()
			m.syncStatusHint()
			if !m.quitting && !m.quitArmed && len(m.queued) > 0 {
				return m.dispatchQueued()
			}
			m.relayout()
			return m, nil
		case "enter":
			return m.finishPickerChoice(false)
		case "ctrl+s":
			return m.finishPickerChoice(true)
		case "ctrl+c", "super+c", "ctrl+shift+c", "ctrl+shift+C", "pgup", "pgdown":
			// Fall through to standard selection-copy, scroll, or picker-dismissal handling below.
		default:
			return m, nil
		}
	}

	// While idle with the /resume session picker overlay open, arrows/Ctrl+P/N
	// navigate, Tab/Ctrl+A toggle cwd vs all projects, typing filters live, Enter
	// resumes, and Esc closes.
	if !m.running && m.sessionPicker.active {
		switch msg.String() {
		case "up", "ctrl+p":
			m.sessionPicker.moveUp()
			return m, nil
		case "down", "ctrl+n":
			m.sessionPicker.moveDown()
			return m, nil
		case "tab", "ctrl+a":
			m.toggleSessionPickerScope()
			m.relayout()
			return m, nil
		case "backspace":
			m.sessionPicker.backspaceQuery()
			m.relayout()
			return m, nil
		case "ctrl+u":
			m.sessionPicker.clearQuery()
			m.relayout()
			return m, nil
		case "esc":
			m.sessionPicker.close()
			m.syncStatusHint()
			if !m.quitting && !m.quitArmed && len(m.queued) > 0 {
				return m.dispatchQueued()
			}
			m.relayout()
			return m, nil
		case "enter":
			if _, ok := m.sessionPicker.current(); ok {
				return m.finishSessionPickerChoice()
			}
			return m, nil
		case "ctrl+c", "super+c", "ctrl+shift+c", "ctrl+shift+C", "pgup", "pgdown":
			// Fall through to standard selection-copy, scroll, or picker-dismissal handling below.
		case "space":
			m.sessionPicker.appendQuery(" ")
			m.relayout()
			return m, nil
		default:
			if msg.Text != "" && msg.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModSuper) == 0 {
				m.sessionPicker.appendQuery(msg.Text)
				m.relayout()
			}
			return m, nil
		}
	}

	// While the autocomplete popup is open (idle or running), arrow / Tab / Esc /
	// Enter keys drive the menu instead of the transcript or textarea (FR-15).
	if !m.hasModalPicker() && m.menu.active {
		switch msg.String() {
		case "up":
			m.menu.moveUp()
			return m, nil
		case "down":
			m.menu.moveDown()
			return m, nil
		case "tab":
			m = m.completeSlash()
			m.relayout()
			return m, nil
		case "esc":
			m.menu.close()
			m.relayout()
			return m, nil
		case "enter":
			if !m.running {
				return m.submitSlashSelected()
			}
			if c, ok := m.menu.current(); ok {
				m.input.SetValue("/" + c.Name)
			}
			return m.submitWhileRunning()
		}
	}

	// While the @ file picker popup is open (idle or running), arrow / Tab /
	// Esc / Enter drive file selection instead of submitting or cycling history.
	if !m.hasModalPicker() && !m.menu.active && m.fileMenu.active {
		switch msg.String() {
		case "up":
			m.fileMenu.moveUp()
			return m, nil
		case "down":
			m.fileMenu.moveDown()
			return m, nil
		case "tab":
			if _, ok := m.fileMenu.current(); ok {
				next, cmd := m.completeFileSelection(false)
				next.relayout()
				return next, cmd
			}
			return m, nil
		case "esc":
			m.fileMenu.dismiss()
			m.relayout()
			return m, nil
		case "enter":
			if _, ok := m.fileMenu.current(); ok {
				next, cmd := m.completeFileSelection(true)
				next.relayout()
				return next, cmd
			}
			m.fileMenu.close()
		}
	}

	// While a sub-agent run is streaming and the composer is empty, ↓ enters
	// the live sub-agent status panel, and ↑ also enters it unless queued items
	// are waiting to be recalled (once a row is selected, ↑/↓/Enter/Esc stay on
	// the panel). Once text is typed into the composer, arrows and Enter belong
	// to editing/queuing again.
	if m.running && m.subagents.active() > 0 && m.input.Value() == "" {
		switch msg.String() {
		case "up":
			if len(m.queued) == 0 || m.subagents.hasSelection() {
				m.subagents.selectUp()
				m.relayout()
				return m, nil
			}
		case "down":
			m.subagents.selectDown()
			m.relayout()
			return m, nil
		case "enter":
			m.subagents.toggleExpand()
			m.relayout()
			return m, nil
		case "esc":
			if m.subagents.hasSelection() {
				m.subagents.clearSelection()
				focus := m.input.Focus()
				m.relayout()
				return m, focus
			}
		}
	}

	switch msg.String() {
	case "ctrl+c":
		return m.handleCtrlC()
	case "super+c", "ctrl+shift+c", "ctrl+shift+C":
		// Cmd+C on macOS and Ctrl+Shift+C on Linux/Windows copy the mouse
		// selection when present (clearing it), else the current input buffer
		// (both idle and running). Unlike Ctrl+C they never interrupt/quit.
		if !m.sel.empty() {
			text := m.selectedText()
			m.sel = selection{}
			if text != "" {
				return m, m.copyToClipboard(text)
			}
			return m, nil
		}
		if v := m.input.Value(); v != "" {
			return m, m.copyToClipboard(v)
		}
		return m, nil
	case "esc":
		return m.handleEsc()
	case "ctrl+o":
		// Expand or collapse the current prompt's tool-card output and
		// thoughts; activity groups stay expanded and earlier prompts stay as
		// they are.
		if m.transcript.toggleCollapsibles() {
			m.relayout()
			if m.inlineMode {
				m.resetInlineFlushedForRedraw()
			}
		}
		return m, nil
	case "alt+o", "ctrl+shift+o", "ctrl+shift+O":
		// Expand or collapse tool-card output and standalone thoughts across
		// the entire transcript, including historical turns in inline mode.
		if m.transcript.toggleAllCollapsibles() {
			m.relayout()
			if m.inlineMode {
				m.resetInlineFlushedForRedraw()
			}
		}
		return m, nil
	case "ctrl+d":
		// Ctrl+D quits only when idle, no overlay is active, and both the input
		// buffer and follow-up queue are empty, avoiding accidental exit with an
		// unsent draft, queued message, or mid-run.
		if !m.running && !m.hasModalPicker() && len(m.queued) == 0 && m.input.Value() == "" {
			m.shutdownForExit()
			m.quitting = true
			return m, m.quitWithStatusClear()
		}
		return m, nil
	case "enter":
		// Enter submits immediately when idle, or queues the composed input when a
		// run/rebuild is in flight (except /btw, which opens its side panel right
		// away). Shift+Enter inserts a newline.
		if !m.running {
			return m.submit()
		}
		return m.submitWhileRunning()
	case "shift+tab":
		if !m.running && !m.rebuilding && !m.shellRunning && m.session != nil {
			return m.execSlash("/plan", false)
		}
		return m, nil
	case "tab", "ctrl+enter":
		// While running (except during /rebuild or ! shell), Tab / Ctrl+Enter
		// interrupts the current run and switches immediately to queued or newly
		// composed input.
		if m.running {
			if !m.rebuilding && !m.shellRunning {
				return m.triggerInterruptAndRedirect()
			}
			return m, nil
		}
		if msg.String() == "ctrl+enter" {
			return m, nil
		}
	case "pgup", "pgdown":
		if m.inlineMode {
			return m, nil
		}
		// Page scrolling reaches the transcript viewport whether idle or running,
		// so history stays readable while a run streams. Scrolling shifts the
		// content under a screen-anchored selection, so drop the selection to avoid
		// a stale highlight. Line-oriented keys (up / down / home / end) belong to
		// the multi-line editor and are delegated below.
		m.sel = selection{}
		cmd := m.transcript.update(msg)
		return m, cmd
	case "ctrl+v":
		// Explicit paste key: first try to pull an image off the clipboard (Claude
		// Code-style image paste); the reply arrives as clipboardImageMsg and, when
		// no image is present, falls back to an OSC52 text read (tea.ClipboardMsg).
		if !m.hasModalPicker() {
			return m, readClipboardImage
		}
		return m, nil
	case "super+v":
		// Cmd+V on macOS is the platform-standard paste. Most terminals turn it
		// into a bracketed paste (tea.PasteMsg, handled in Update); this branch
		// covers terminals that instead forward the Super modifier as a key.
		if !m.hasModalPicker() {
			return m, readClipboardImage
		}
		return m, nil
	case "ctrl+y":
		// Copy: the editor has no text selection, so this copies the whole buffer
		// to the system clipboard over both native clipboard and OSC52.
		if v := m.input.Value(); v != "" {
			return m, m.copyToClipboard(v)
		}
		return m, nil
	}

	// Everything else is editing input (allowed both idle and while running so
	// users can compose or queue follow-ups mid-run). Clear any prior mouse
	// selection highlight once the user resumes typing, and refresh the slash
	// autocomplete menu after buffer changes.
	m.sel = selection{}
	switch msg.String() {
	case "up":
		if m.input.Value() == "" && len(m.queued) > 0 {
			last := m.queued[len(m.queued)-1]
			m.queued = m.queued[:len(m.queued)-1]
			m.restoreQueuedToComposer([]queuedInput{last})
			m.relayout()
			return m, nil
		}
		return m.historyPrev(msg)
	case "down":
		return m.historyNext(msg)
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	syncCmd := m.syncComposerState()
	m.relayout()
	if syncCmd != nil {
		return m, tea.Batch(cmd, syncCmd)
	}
	return m, cmd
}

func (m *Model) syncShellMode() {
	_, exclude, isShell := cli.ParseShellCommand(m.input.Value())
	switch {
	case !isShell:
		m.input.setShellMode(shellModeNone)
	case exclude:
		m.input.setShellMode(shellModeLocal)
	default:
		m.input.setShellMode(shellModeContext)
	}
	m.syncStatusHint()
}

func (m *Model) syncComposerState() tea.Cmd {
	m.syncShellMode()
	m.menu.refresh(m.input.Value(), m.slash)
	if m.menu.active {
		m.fileMenu.close()
		return nil
	}
	query, startCol, endCol, ok := fileTokenAtCursor(m.input.Value(), m.input.Line(), m.input.Column())
	if !ok {
		m.fileMenu.close()
		return nil
	}
	if m.fileMenu.isDismissedAt(m.input.Line(), startCol) {
		return nil
	}
	if ui.IsFilesystemPathQuery(query) {
		if query == "~" {
			if entry, homeOK := ui.HomeDirEntry(); homeOK {
				m.fileMenu.setFiltered([]ui.FileEntry{entry}, m.input.Line(), startCol, endCol)
			} else if m.absDirListFn != nil {
				m.fileMenu.setFiltered([]ui.FileEntry{{Path: "~/", IsDir: true}}, m.input.Line(), startCol, endCol)
			} else {
				m.fileMenu.close()
			}
			return nil
		}
		displayDir, fsDir, baseQuery, splitOK := ui.SplitFilesystemPathQuery(query)
		if !splitOK {
			m.fileMenu.close()
			return nil
		}
		cached, hasCached := m.absDirCache[fsDir]
		if hasCached && m.now().Sub(cached.at) < fileIndexTTL {
			m.fileMenu.setFiltered(ui.MatchDirectoryEntries(cached.entries, displayDir, baseQuery, fileMenuMaxCandidates), m.input.Line(), startCol, endCol)
			return nil
		}
		if hasCached {
			m.fileMenu.setFiltered(ui.MatchDirectoryEntries(cached.entries, displayDir, baseQuery, fileMenuMaxCandidates), m.input.Line(), startCol, endCol)
		} else {
			m.fileMenu.setLoading(m.input.Line(), startCol, endCol)
		}
		if m.absDirLoadingDir != fsDir {
			m.absDirLoadingDir = fsDir
			return fetchAbsDirCmd(fsDir, m.absDirListFn)
		}
		return nil
	}
	fresh := m.fileIndexLoaded && m.now().Sub(m.fileIndexAt) < fileIndexTTL
	if fresh {
		m.fileMenu.refresh(query, m.input.Line(), startCol, endCol, m.fileIndex)
		return nil
	}
	if m.fileIndexLoaded {
		m.fileMenu.refresh(query, m.input.Line(), startCol, endCol, m.fileIndex)
	} else {
		m.fileMenu.setLoading(m.input.Line(), startCol, endCol)
	}
	if !m.fileIndexLoading {
		m.fileIndexLoading = true
		return fetchFileIndexCmd(m.cwd, m.fileIndexFn)
	}
	return nil
}

func (m Model) completeFileSelection(isEnter bool) (Model, tea.Cmd) {
	entry, ok := m.fileMenu.current()
	if !ok {
		return m, nil
	}
	addTrailingSpace := isEnter || !entry.IsDir
	replacement := formatFileMention(entry, addTrailingSpace)
	m.input.ReplaceSpan(m.fileMenu.row, m.fileMenu.startCol, m.fileMenu.endCol, replacement)
	if addTrailingSpace {
		m.fileMenu.close()
	} else if strings.HasSuffix(replacement, `"`) && m.input.Column() > 0 {
		// Keep the caret inside the closing quote so @"dir/" stays open for
		// drilling into child entries while remaining syntactically valid.
		m.input.ta.SetCursorColumn(m.input.Column() - 1)
	}
	cmd := m.syncComposerState()
	return m, cmd
}

// submit starts a run for the current buffer: it appends the user block, clears
// and blurs the editor, flips to running, and — when a run starter is wired —
// returns the first pump Cmd. With no starter (pre-#392) it records the prompt
// and a system note without launching anything, and leaves the editor ready for
// the next line.
func (m Model) submit() (tea.Model, tea.Cmd) {
	raw := strings.TrimSpace(m.input.Value())
	prompt := strings.TrimSpace(m.expandImages(m.expandPastes(m.input.Value())))
	if prompt == "" {
		return m, nil
	}
	// Record the input (as typed) into the browse history, then exit browse mode.
	m.recordHistory(raw)
	// The placeholders have been expanded into the prompt, so the stored paste
	// bodies and image paths are consumed; drop them (the id counters keep climbing).
	m.pastes = make(map[int]string)
	m.images = make(map[int]string)
	// A "/name ..." line is a slash-command invocation, not a prompt: resolve it
	// against the shared registry (same as the REPL) rather than sending it to the
	// agent verbatim.
	if strings.HasPrefix(prompt, "/") || cli.ReviewCommand(prompt) != "" {
		return m.runSlash(prompt)
	}
	if shellCmd, exclude, isShell := cli.ParseShellCommand(prompt); isShell {
		m.input.Clear()
		m.input.setShellMode(shellModeNone)
		m.menu.close()
		m.fileMenu.close()
		m.syncStatusHint()
		if shellCmd == "" {
			m.transcript.addSystem(cli.ShellCommandUsage)
			m.relayout()
			return m, nil
		}
		return m.startShell(prompt, shellCmd, exclude)
	}
	m.transcript.addUser(prompt)
	m.remoteEcho("\n> " + prompt + "\n")
	m.input.Clear()
	m.input.setShellMode(shellModeNone)
	m.menu.close()
	m.fileMenu.close()
	m.syncStatusHint()
	m.relayout()
	return m.startPrompt(prompt)
}

// completeSlash fills the buffer with the highlighted candidate's "/name " so the
// user can go on to type arguments; the trailing space ends name-completion, so
// the refresh closes the popup. It is the Tab action while the menu is open.
func (m Model) completeSlash() Model {
	if c, ok := m.menu.current(); ok {
		m.input.SetValue("/" + c.Name + " ")
		m.menu.refresh(m.input.Value(), m.slash)
	}
	return m
}

// submitSlashSelected runs the command the popup highlights (Enter while the
// menu is open). Navigating with the arrows then pressing Enter runs the
// selected command even if the typed prefix is shorter; with no selection it
// falls back to the raw buffer so a fully-typed "/name" still runs.
func (m Model) submitSlashSelected() (tea.Model, tea.Cmd) {
	line := strings.TrimSpace(m.input.Value())
	if c, ok := m.menu.current(); ok {
		line = "/" + c.Name
	}
	m.recordHistory(line)
	return m.runSlash(line)
}

// runSlash resolves a slash-command line against the shared registry and folds
// its outcome into the transcript, mirroring the REPL's dispatch: the invocation
// is echoed as a user block; an action command's status (e.g. /help, /model)
// renders as a system block; a prompt/skill command's expanded text starts a
// run; a hybrid (plugin) command shows its notifications then runs its prompt.
// An unknown command surfaces the resolver error as a system block.
func (m Model) runSlash(line string) (tea.Model, tea.Cmd) {
	m.invalidatePrediction()
	return m.execSlash(line, true)
}

func (m Model) execSlash(line string, clearComposer bool) (tea.Model, tea.Cmd) {
	clearIfInteractive := func() {
		if clearComposer {
			m.input.Clear()
			m.input.setShellMode(shellModeNone)
			m.menu.close()
			m.fileMenu.close()
			m.syncStatusHint()
		}
	}
	if strings.TrimSpace(line) == "/swarm board" {
		clearIfInteractive()
		return m.runSwarmBoardCommand(line)
	}
	if line == "/swarm" || strings.HasPrefix(line, "/swarm ") {
		if m.session != nil && m.session.work.Plan {
			sub := strings.TrimSpace(strings.TrimPrefix(line, "/swarm"))
			if cmd, err := swarm.ParseCommand(sub); err == nil && cmd.Kind == swarm.CmdLaunch {
				clearIfInteractive()
				m.transcript.addSystem("/swarm launch disabled in read-only plan mode")
				m.relayout()
				return m, nil
			}
		}
	}
	if name := cli.ReviewCommand(line); name != "" {
		clearIfInteractive()
		m.transcript.addUser(line)
		if m.session == nil || m.running || m.shellRunning || m.rebuilding {
			m.transcript.addSystem(name + " requires an idle session")
			m.relayout()
			return m, nil
		}
		engine := m.session.acceptEngine
		if name == "/verify" && engine == nil {
			m.transcript.addSystem("Verification unavailable: no active session.")
			m.relayout()
			return m, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		m.verifyCancel = cancel
		m.running = true
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Verifying project changes")
		m.relayout()
		session := m.session
		planActive := session.work.Plan
		return m, tea.Batch(func() tea.Msg { return verifyDoneMsg(cli.RunReview(ctx, session, engine, line, planActive)) }, m.tickSpinner(), m.workingStatus("Verifying project changes"))
	}
	if line == "/btw" || strings.HasPrefix(line, "/btw ") {
		return m.runBtwCommand(line)
	}
	if goal.IsCommand(line) && m.session != nil {
		clearIfInteractive()
		return m.runGoalOrPlanCommand(line)
	}
	if cli.IsSteer(line) {
		clearIfInteractive()
		m.handleSteer(line)
		return m, nil
	}
	// /exit and /quit terminate the TUI, mirroring the REPL loop which intercepts
	// them before slash resolution. They register only as no-op /help builtins, so
	// without this the registry would resolve them to an empty action.
	if line == "/exit" || line == "/quit" {
		m.shutdownForExit()
		m.quitting = true
		return m, m.quitWithStatusClear()
	}
	// /branch forks from the active leaf after flushing pending messages.
	if line == "/branch" || strings.HasPrefix(line, "/branch ") {
		clearIfInteractive()
		if m.session == nil || m.session.store == nil {
			m.transcript.addSystem("No active session")
			return m, nil
		}
		if err := m.session.persist(); err != nil {
			m.transcript.addSystem("Session save failed: " + err.Error())
			return m, nil
		}
		if m.session.curLeaf == "" && (m.session.agentCtx == nil || len(m.session.agentCtx.Messages) == 0) {
			m.transcript.addSystem("nothing to branch yet — send a message first")
			m.relayout()
			return m, nil
		}
		fork, err := m.session.store.Public().Fork(m.session.header.ID, m.session.curLeaf, pubsession.ForkOptions{Title: cli.PathCommandArg(line, "/branch"), Cwd: m.cwd})
		if err != nil {
			m.transcript.addSystem("Branch failed: " + err.Error())
			return m, nil
		}
		return m.applyResumeSession(fork.ID)
	}
	if line == "/clear" || strings.HasPrefix(line, "/clear ") || line == "/new" {
		clearIfInteractive()
		if m.session == nil {
			m.resetTranscriptForSession()
			m.statusBar.ResetContext()
			m.transcript.addSystem("(cleared transcript; no active session)")
			m.relayout()
			return m, nil
		}
		if name := cli.PathCommandArg(line, "/clear"); name != "" {
			if err := m.session.persist(); err != nil {
				m.transcript.addSystem("Session save failed: " + err.Error())
				return m, nil
			}
			if err := cli.TitleBeforeClear(m.session.store, m.session.header, name); err != nil {
				m.transcript.addSystem("Rename failed: " + err.Error())
				return m, nil
			}
		}
		oldID := m.session.header.ID
		prevWindow := 0
		if m.live != nil {
			prevWindow = m.live.ContextWindow
		}
		newID, persistErr := m.session.clear()
		m.syncLiveAfterSlash(prevWindow)
		m.statusLine.foldMetrics(nil)
		m.cleanupStaleStatusLineMirror(oldID)
		m.resetTranscriptForSession()
		m.statusBar.ResetContext()
		if persistErr != nil {
			m.transcript.addSystem("Previous session save failed: " + persistErr.Error())
		}
		m.transcript.addSystem("Started new session " + newID)
		m.relayout()
		return m, nil
	}
	// /resume opens the interactive session picker (or switches directly when the
	// argument resolves to a single session).
	if line == "/resume" || strings.HasPrefix(line, "/resume ") {
		clearIfInteractive()
		if m.session == nil || m.session.store == nil {
			m.transcript.addUser(line)
			m.transcript.addSystem("(resume unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		if err := m.session.persist(); err != nil {
			m.transcript.addSystem("Session save failed: " + err.Error())
		}
		arg := strings.TrimSpace(strings.TrimPrefix(line, "/resume"))
		if arg == "" || arg == "--all" || arg == "-a" {
			includeAll := arg == "--all" || arg == "-a"
			items, showingAll, err := cli.ListSessionSummaries(m.session.store, m.cwd, includeAll)
			if err != nil {
				m.transcript.addUser(line)
				m.transcript.addSystem("resume failed: " + err.Error())
				m.relayout()
				return m, nil
			}
			if len(items) == 0 {
				m.transcript.addUser(line)
				m.transcript.addSystem("no saved sessions yet")
				m.relayout()
				return m, nil
			}
			m.sessionPicker.open(items, m.session.header.ID, m.cwd, showingAll, "")
			m.syncStatusHint()
			m.relayout()
			return m, nil
		}
		target, matches, matched, err := cli.ResolveSessionTarget(m.session.store, m.cwd, m.session.header.ID, arg)
		if err != nil {
			m.transcript.addUser(line)
			m.transcript.addSystem("resume failed: " + err.Error())
			m.relayout()
			return m, nil
		}
		if matched {
			return m.applyResumeSession(target.ID)
		}
		if len(matches) > 1 {
			items, showingAll, listErr := cli.ListSessionSummaries(m.session.store, m.cwd, true)
			if listErr != nil {
				m.transcript.addUser(line)
				m.transcript.addSystem("resume failed: " + listErr.Error())
				m.relayout()
				return m, nil
			}
			m.sessionPicker.open(items, m.session.header.ID, m.cwd, showingAll, arg)
			m.syncStatusHint()
			m.relayout()
			return m, nil
		}
		m.transcript.addUser(line)
		m.transcript.addSystem(fmt.Sprintf("no session matching %q", arg))
		m.relayout()
		return m, nil
	}
	// /rename views or updates the active session's title.
	if line == "/rename" || strings.HasPrefix(line, "/rename ") {
		m.transcript.addUser(line)
		clearIfInteractive()
		if m.session == nil {
			m.transcript.addSystem("(rename unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		title := strings.TrimSpace(strings.TrimPrefix(line, "/rename"))
		if title == "" {
			if m.session.header.Title != "" {
				m.transcript.addSystem("session title: " + m.session.header.Title + "\nusage: /rename <title>")
			} else {
				m.transcript.addSystem("usage: /rename <title>")
			}
			m.relayout()
			return m, nil
		}
		if err := m.session.rename(title); err != nil {
			m.transcript.addSystem("rename failed: " + err.Error())
		} else {
			m.transcript.addSystem("session renamed to: " + title)
		}
		m.relayout()
		return m, nil
	}
	// /compact runs manual compaction off the tea loop with a pinned spinner.
	if line == "/compact" {
		m.transcript.addUser(line)
		clearIfInteractive()
		if m.session == nil {
			m.transcript.addSystem("(compact unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		m.invalidateRecap()
		m.invalidatePrediction()
		m.invalidateScheduleTimer()
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Compacting conversation")
		m.running = true
		m.rebuilding = true
		m.relayout()
		return m, tea.Batch(m.session.compactCmd(), m.tickSpinner(), m.workingStatus("Compacting conversation"))
	}
	// /copy copies the most recent assistant reply to the clipboard.
	if line == "/copy" {
		m.transcript.addUser(line)
		clearIfInteractive()
		if m.session == nil || m.session.agentCtx == nil {
			m.transcript.addSystem("(copy unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		text := ""
		for i := len(m.session.agentCtx.Messages) - 1; i >= 0; i-- {
			if a, ok := m.session.agentCtx.Messages[i].(agentcore.AssistantMessage); ok {
				if t := strings.TrimSpace(agentcore.ContentToText(a.Content)); t != "" {
					text = t
					break
				}
			}
		}
		if text == "" {
			m.transcript.addSystem("nothing to copy — no assistant reply yet")
			m.relayout()
			return m, nil
		}
		cmd := m.copyToClipboard(text)
		m.transcript.addSystem(fmt.Sprintf("copied last reply to clipboard (%d chars)", len(text)))
		m.relayout()
		return m, cmd
	}
	// /export persists the live turn and exports the session to JSONL or HTML.
	if line == "/export" || strings.HasPrefix(line, "/export ") {
		m.transcript.addUser(line)
		clearIfInteractive()
		if m.session == nil || m.session.store == nil {
			m.transcript.addSystem("(export unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		if err := m.session.persist(); err != nil {
			m.transcript.addSystem("Session save failed: " + err.Error())
		}
		path := cli.PathCommandArg(line, "/export")
		if path == "" {
			path = m.session.header.ID + ".jsonl"
		}
		n, err := m.session.store.Export(m.session.header.ID, path)
		if err != nil {
			m.transcript.addSystem("export failed: " + err.Error())
		} else {
			m.transcript.addSystem(fmt.Sprintf("exported %d entries to %s", n, path))
		}
		m.relayout()
		return m, nil
	}
	// /config is intercepted before registry resolution: it reads/writes the
	// user config.toml and applies live settings to the model.
	if line == "/config" || strings.HasPrefix(line, "/config ") {
		return m.runConfigCommand(line)
	}
	if line == "/theme" || strings.HasPrefix(line, "/theme ") {
		return m.runThemeCommand(line)
	}
	// /dream is intercepted before registry resolution (like /memory): manual,
	// dry-run, and status run via dreamcmd without touching main context.
	if line == "/dream" || strings.HasPrefix(line, "/dream ") {
		clearIfInteractive()
		return m.runDreamCommand(line)
	}
	// /memory is intercepted before registry resolution (like /rebuild): it
	// prints the persistent-memory + infinite-context report, reading the live
	// memory store, memory root, session id, and messages that a slash Action
	// closure (string→string) cannot reach.
	if line == "/memory" || strings.HasPrefix(line, "/memory ") {
		m.transcript.addUser(line)
		clearIfInteractive()
		var buf bytes.Buffer
		var store *memory.Store
		var memoryRoot, sessionID string
		var msgs agentcore.MessageList
		window := m.live.ContextWindow
		settings := m.live.CompactionSettings()
		if m.session != nil {
			store = m.session.memstore
			memoryRoot = m.session.memoryRoot
			sessionID = m.session.header.ID
			msgs = m.session.agentCtx.Messages
		}
		memstatus.RunMemoryWithSettings(&buf, store, memoryRoot, sessionID, msgs, window, settings, m.dreamConfig())
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}
	// /status is intercepted before registry resolution (like /memory): it prints
	// the shared runtime/context/project/credentials/telemetry report, which reads
	// the session's live collaborators (live config, trust manager, telemetry
	// holder, slash registry) that a slash Action closure (string→string) cannot
	// reach. The rendering lives in the shared status package so the TUI and the
	// REPL produce byte-identical output.
	if line == "/status" || strings.HasPrefix(line, "/status ") {
		m.transcript.addUser(line)
		clearIfInteractive()
		if m.session == nil {
			m.transcript.addSystem("(status unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		var buf bytes.Buffer
		status.RunStatus(&buf, m.session)
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}
	// /session is intercepted before registry resolution (like /memory): it prints
	// the conversation summary (session id, message count, estimated tokens, model/
	// provider, created time, compaction count) from the live context — state a
	// slash Action closure cannot reach. The rendering is shared with the REPL.
	if line == "/session" {
		m.transcript.addUser(line)
		clearIfInteractive()
		if m.session == nil {
			m.transcript.addSystem("(session unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		var buf bytes.Buffer
		m.session.renderSession(&buf)
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}
	// /recap is intercepted before registry resolution (like /session): it reads
	// the live conversation and runs an isolated request without mutating or
	// persisting the session. The space-prefix guard routes "/recap <args>" to
	// the same handler (which answers with a usage note) instead of letting it
	// fall through to the registry's no-op placeholder.
	if line == "/recap" || strings.HasPrefix(line, "/recap ") {
		return m.runRecapCommand(line)
	}
	// /rebuild is intercepted before registry resolution (like /exit): it
	// reconstructs the shared context from a persisted checkpoint (or falls back
	// to compaction) and replaces the message list in place — work a slash Action
	// closure cannot do. It reuses the compacting-indicator: the spinner is armed
	// and pinned to "Preparing conversation context…" while the rebuild runs off
	// the tea loop, and rebuildDoneMsg clears it and reports the result.
	if line == "/rebuild" {
		m.transcript.addUser(line)
		clearIfInteractive()
		if m.session == nil {
			m.transcript.addSystem("(rebuild unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		m.invalidateRecap()
		m.invalidatePrediction()
		m.invalidateScheduleTimer()
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Preparing conversation context")
		m.running = true
		m.rebuilding = true
		m.relayout()
		return m, tea.Batch(m.session.rebuildCmd(), m.tickSpinner())
	}
	// /remote-control is intercepted before registry resolution (like /rebuild):
	// it starts/stops the LAN mirror server, which owns state (server, bridge,
	// listener Cmd) a string→string slash Action cannot hold.
	if line == "/remote-control" || strings.HasPrefix(line, "/remote-control ") {
		return m.runRemoteControlWithClear(line, clearComposer)
	}
	// Bare `/model` opens the interactive picker overlay in the TUI when
	// `[[models]]` entries are configured in config.toml.
	if line == "/model" && m.live != nil && len(m.live.ConfiguredModels) > 0 {
		clearIfInteractive()
		m.picker.open(prompts.BuildModelChoices(m.live, m.creds), m.defaultModel)
		m.syncStatusHint()
		m.relayout()
		return m, nil
	}
	m.transcript.addUser(line)
	clearIfInteractive()
	m.relayout()
	if m.slash == nil {
		m.transcript.addSystem("Slash commands unavailable")
		return m, nil
	}
	prevWindow := 0
	var prevModel, prevProv string
	var prevThinking agentcore.ThinkingLevel
	var prevOverrideModel, prevOverrideThink bool
	if m.live != nil {
		prevWindow = m.live.ContextWindow
		prevModel = m.live.Model
		prevProv = m.live.ProviderName
		prevThinking = m.live.ThinkingLevel
		if m.live.PrePlanHeader != nil {
			prevOverrideModel = m.live.PrePlanHeader.OverrideModel
			prevOverrideThink = m.live.PrePlanHeader.OverrideThink
		}
	}
	outcome, err := m.slash.ResolveOutcome(line)
	if err != nil {
		m.transcript.addSystem(err.Error())
		return m, nil
	}
	if outcome.Message != "" {
		m.transcript.addSystem(outcome.Message)
	}
	if m.live != nil && m.session != nil && m.session.work.Plan {
		modelChanged := m.live.Model != prevModel || m.live.ProviderName != prevProv ||
			(!prevOverrideModel && m.live.PrePlanHeader != nil && m.live.PrePlanHeader.OverrideModel)
		thinkingChanged := m.live.ThinkingLevel != prevThinking ||
			(!prevOverrideThink && m.live.PrePlanHeader != nil && m.live.PrePlanHeader.OverrideThink)
		if m.live.PrePlanHeader != nil {
			if modelChanged {
				m.live.PrePlanHeader.OverrideModel = true
			}
			if thinkingChanged {
				m.live.PrePlanHeader.OverrideThink = true
			}
		}
		if m.session.work.MarkUserOverride(modelChanged, thinkingChanged) {
			_ = m.session.persistPlanState()
		}
	}
	// A live-state command (/model, /think) may have mutated m.live; sync the
	// status bar so the model/thinking/context segments reflect the switch immediately.
	m.syncLiveAfterSlash(prevWindow)
	// An action command is complete once its status is shown; a hybrid with no
	// prompt (notifications only) likewise starts no run.
	if outcome.Kind == runtime.SlashAction || outcome.Prompt == "" {
		return m, nil
	}
	if trimmed := strings.TrimSpace(line); trimmed == "/swarm" || strings.HasPrefix(trimmed, "/swarm ") {
		m.session.ensureSwarmTool()
	}
	return m.startPrompt(outcome.Prompt)
}

// syncLiveAfterSlash refreshes the status bar segments that mirror mutable
// live config after a /model or /think style command mutated m.live.
func (m *Model) syncLiveAfterSlash(prevWindow int) {
	if m.live == nil {
		return
	}
	m.statusBar.SetModel(m.live.Model)
	m.statusBar.SetThinking(string(m.live.ThinkingLevel))
	if m.live.ContextWindow != prevWindow {
		tokens := 0
		if m.session != nil && m.session.agentCtx != nil && len(m.session.agentCtx.Messages) > 0 {
			tokens = compaction.EstimateContextTokens(m.session.agentCtx.Messages).Tokens
		}
		m.statusBar.RefreshContextWindow(m.live.ContextWindow, tokens)
	}
}

// applyModelChoice switches the live config to id for the current session.
// It mirrors a typed `/model <id>` invocation (echoing the command and syncing
// the status bar) and reports whether the switch succeeded.
func (m Model) applyModelChoice(id string) (Model, tea.Cmd, bool) {
	prevWindow := 0
	var prevThinking agentcore.ThinkingLevel
	if m.live != nil {
		prevWindow = m.live.ContextWindow
		prevThinking = m.live.ThinkingLevel
	}
	m.transcript.addUser("/model " + id)
	m.relayout()
	msg, ok := prompts.SwitchModel(m.live, m.creds, id)
	if msg != "" {
		m.transcript.addSystem(msg)
	}
	if ok && m.live != nil && m.session != nil && m.session.work.Plan {
		modelChanged := true
		thinkingChanged := m.live.ThinkingLevel != prevThinking
		if m.live.PrePlanHeader != nil {
			m.live.PrePlanHeader.OverrideModel = true
			if thinkingChanged {
				m.live.PrePlanHeader.OverrideThink = true
			}
		}
		if m.session.work.MarkUserOverride(modelChanged, thinkingChanged) {
			_ = m.session.persistPlanState()
		}
	}
	m.relayout()
	m.syncLiveAfterSlash(prevWindow)
	return m, nil, ok
}

// selectAndSetDefaultModel implements the picker's Ctrl+S action: it selects
// the highlighted model for the current session and persists it as the startup
// default in config.toml (mirroring Pi's "Ctrl+S to set as default"). If the
// switch itself fails (e.g. a missing credential) nothing is persisted.
func (m Model) selectAndSetDefaultModel(id string) (Model, tea.Cmd) {
	next, cmd, ok := m.applyModelChoice(id)
	m = next
	if !ok {
		return m, cmd
	}
	path := config.FileConfigPath()
	if err := config.SetDefaultModel(path, id); err != nil {
		m.transcript.addSystem(fmt.Sprintf("default model: %v", err))
		m.relayout()
		return m, cmd
	}
	m.defaultModel = id
	if m.live != nil {
		m.live.DefaultModel = id
	}
	m.transcript.addSystem(fmt.Sprintf("default model set to %s (saved to %s)", id, path))
	m.relayout()
	return m, cmd
}

func (m *Model) cancelBtwRun() {
	m.btwSeq++
	if m.btwCancel != nil {
		m.btwCancel()
		m.btwCancel = nil
	}
}

// runBtwCommand opens an isolated bottom panel without changing the main
// conversation or persisted session.
func (m Model) runBtwCommand(line string) (tea.Model, tea.Cmd) {
	question := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "/btw"))
	m.cancelBtwRun()
	m.input.Clear()
	m.menu.close()
	m.fileMenu.close()
	if m.session != nil && m.session.work.Plan {
		m.transcript.addSystem("/btw disabled in read-only plan mode")
		m.relayout()
		return m, nil
	}
	m.input.Blur()
	if m.session == nil {
		m.btw.openStatic(question, "", "", "(btw unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if question == "" {
		if m.session.lastBtw == nil {
			m.btw.openStatic("", "Usage: /btw <question> — ask a quick side question without touching the main conversation.", "", "")
			m.relayout()
			return m, nil
		}
		base := m.session.lastBtwBase
		if base > len(m.session.lastBtw.Messages) {
			base = len(m.session.lastBtw.Messages)
		}
		var prevQ string
		var answerParts []string
		for _, msg := range m.session.lastBtw.Messages[base:] {
			switch item := msg.(type) {
			case agentcore.UserMessage:
				if q := strings.TrimSpace(agentcore.ContentToText(item.Content)); q != "" {
					prevQ = q
				}
			case agentcore.AssistantMessage:
				if body := strings.TrimSpace(agentcore.ContentToText(item.Content)); body != "" {
					answerParts = append(answerParts, body)
				}
			}
		}
		m.btw.openStatic(prevQ, strings.Join(answerParts, "\n\n"), "", "")
		m.relayout()
		return m, nil
	}
	m.btwSeq++
	ctx, cancel := context.WithTimeout(context.Background(), btwRequestTimeout)
	m.btwCancel = cancel
	m.btw.openLoading(question, m.btwSeq)
	m.relayout()
	return m, m.session.btwCmd(ctx, question, m.running, m.btwSeq)
}

// submitWhileRunning dispatches composer input when a run is in flight. /btw
// opens its isolated side panel immediately without interrupting the main run;
// other input is queued as a mid-run follow-up.
func (m Model) submitWhileRunning() (tea.Model, tea.Cmd) {
	raw := strings.TrimSpace(m.input.Value())
	if raw == "/btw" || strings.HasPrefix(raw, "/btw ") {
		return m.runBtwCommand(raw)
	}
	return m.enqueueFromComposer()
}

func (m Model) handleBtwPanelKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.cancelBtwRun()
		m.btw.close()
		focus := m.input.Focus()
		m.relayout()
		return withScheduleTimer(m, focus)
	case "c":
		if text := m.btw.copyableText(); text != "" {
			m.btw.copied = true
			return m, m.copyBtwText(text)
		}
	case "up", "k":
		m.btw.scrollBy(-1, m.theme, m.width, m.btwMaxHeight())
	case "down", "j":
		m.btw.scrollBy(1, m.theme, m.width, m.btwMaxHeight())
	case "pgup":
		m.btw.scrollBy(-5, m.theme, m.width, m.btwMaxHeight())
	case "pgdown":
		m.btw.scrollBy(5, m.theme, m.width, m.btwMaxHeight())
	case "ctrl+c":
		if !m.sel.empty() {
			text := m.selectedText()
			m.sel = selection{}
			if text != "" {
				return m, tea.SetClipboard(text)
			}
			return m, nil
		}
		return m.handleCtrlC()
	}
	return m, nil
}

func (m Model) copyBtwText(text string) tea.Cmd {
	if m.btwCopyFn != nil {
		return m.btwCopyFn(text)
	}
	return tea.Batch(tea.SetClipboard(text), func() tea.Msg {
		_ = clipboard.Copy(text)
		return nil
	})
}

func (m Model) btwMaxHeight() int { return m.btwMaxHeightFor(m.width, m.height) }

func (m Model) btwMaxHeightFor(width, height int) int {
	if height <= 0 {
		height = 24
	}
	avail := height - 1 - m.queuedRows()
	if m.running {
		avail -= 3 + m.subagents.lineCount(width)
	}
	if avail < 1 {
		return 1
	}
	maxH := height * 45 / 100
	if maxH < 8 {
		maxH = 8
	}
	if avail >= 9 && avail-3 < maxH {
		maxH = avail - 3
	}
	if maxH > avail {
		maxH = avail
	}
	minH := 6
	if minH > avail {
		minH = avail
	}
	if maxH < minH {
		maxH = minH
	}
	return maxH
}

// finishPickerChoice closes the /model picker, applies the highlighted choice
// (optionally persisting it as the startup default), and resumes any remaining
// queued inputs once idle.
func (m Model) finishPickerChoice(setDefault bool) (tea.Model, tea.Cmd) {
	c, ok := m.picker.current()
	m.picker.close()
	m.syncStatusHint()
	m.relayout()
	var cmd tea.Cmd
	if ok {
		if setDefault {
			m, cmd = m.selectAndSetDefaultModel(c.ID)
		} else {
			m, cmd, _ = m.applyModelChoice(c.ID)
		}
	}
	if !m.running && !m.quitting && !m.hasModalPicker() && !m.quitArmed && len(m.queued) > 0 {
		next, qCmd := m.dispatchQueued()
		return next, tea.Batch(cmd, qCmd)
	}
	return m, cmd
}

func (m Model) hasModalPicker() bool {
	return m.swarmBoard.active || m.themePicker.active || m.configPicker.active || m.picker.active || m.sessionPicker.active || m.ask.active || m.planModal.active
}

func (m Model) runGoalOrPlanCommand(line string) (tea.Model, tea.Cmd) {
	prevPlan := m.session.work.Plan
	prevState := m.session.work.PersistedState()
	prevWindow := 0
	if m.live != nil {
		prevWindow = m.live.ContextWindow
	}
	oldID := m.session.header.ID
	cmd, args, _ := strings.Cut(line, " ")
	args = strings.TrimSpace(args)
	if cmd == "/plan" {
		switch args {
		case "proceed":
			return m.approvePlanWithProfile(line, goal.ActionApproveKeep, false, prevState, prevWindow, oldID)
		case "proceed fresh", "fresh":
			return m.approvePlanWithProfile(line, goal.ActionApproveFresh, false, prevState, prevWindow, oldID)
		case "goal":
			return m.approvePlanWithProfile(line, goal.ActionApproveGoal, false, prevState, prevWindow, oldID)
		}
	}
	res := m.session.work.ExecuteCommand(line)
	return m.applyGoalCommandResult(line, prevPlan, prevState, prevWindow, oldID, res)
}

func (m Model) confirmPlanModalChoice(choice int) (tea.Model, tea.Cmd) {
	if m.session == nil {
		return m, nil
	}
	prevState := m.session.work.PersistedState()
	prevWindow := 0
	if m.live != nil {
		prevWindow = m.live.ContextWindow
	}
	oldID := m.session.header.ID
	switch choice {
	case 0:
		return m.approvePlanWithProfile("/plan proceed", goal.ActionApproveKeep, true, prevState, prevWindow, oldID)
	case 1:
		return m.approvePlanWithProfile("/plan proceed fresh", goal.ActionApproveFresh, true, prevState, prevWindow, oldID)
	case 2:
		return m.approvePlanWithProfile("/plan goal", goal.ActionApproveGoal, true, prevState, prevWindow, oldID)
	default:
		// Keep planning: stay in Plan mode and preserve unsent composer draft.
		m.relayout()
		return m, nil
	}
}

func (m Model) approvePlanWithProfile(line string, action goal.CommandAction, allowStale bool, prevState internalplan.PersistedState, prevWindow int, oldID string) (tea.Model, tea.Cmd) {
	if msg, ok := m.session.work.CanApprove(line, allowStale); !ok {
		m.transcript.addSystem(msg)
		m.relayout()
		return m, nil
	}
	rollback := m.session.planProfile.CaptureRollback(m.live, m.creds)
	// Apply and validate exec profile BEFORE mutating Plan/Goal/draftStale state
	// so failures stay completely atomic.
	if _, err := m.session.planProfile.ApplyPlanApprove(m.live, m.creds, prevState.UserOverrodeModel, prevState.UserOverrodeThinking); err != nil {
		m.transcript.addSystem("Plan approve failed: " + err.Error())
		m.relayout()
		return m, nil
	}
	var res goal.CommandResult
	switch action {
	case goal.ActionApproveFresh:
		res = m.session.work.ApproveFreshSession(oldID, true)
	case goal.ActionApproveGoal:
		res = m.session.work.ApproveGoal(true)
	default:
		res = m.session.work.ApproveKeepContext(true)
	}
	m.session.work.ClearUserOverrides()

	if action == goal.ActionApproveFresh {
		planMsg := internalplan.FormatApprovedPlanMessage(prevState.Draft, oldID)
		newID, err := m.session.startFreshPlanSession(oldID)
		if err != nil {
			m.session.work.RestorePersistedState(prevState)
			m.session.planProfile.RestoreRollback(m.live, m.creds, rollback)
			m.syncLiveAfterSlash(prevWindow)
			m.transcript.addSystem("Fresh session failed: " + err.Error())
			m.relayout()
			return m, nil
		}
		m.resetTranscriptForSession()
		m.statusBar.ResetContext()
		m.syncLiveAfterSlash(prevWindow)
		m.transcript.addSystem(fmt.Sprintf("Started fresh session %s from plan (%s)", newID, oldID))
		m.transcript.addUser(planMsg)
		m.relayout()
		return m.startPrompt(planMsg)
	}

	m.syncLiveAfterSlash(prevWindow)
	if err := m.session.persistPlanState(); err != nil {
		m.transcript.addSystem("Plan state save failed: " + err.Error())
	}
	m.transcript.addSystem(res.Notice)
	m.transcript.addUser(line)
	m.relayout()
	return m.startPrompt(res.Prompt)
}

func (m Model) applyGoalCommandResult(line string, prevPlan bool, prevState internalplan.PersistedState, prevWindow int, oldID string, res goal.CommandResult) (tea.Model, tea.Cmd) {
	if res.ModeChanged && m.session.work.Plan && !prevPlan {
		if _, err := m.session.planProfile.ApplyPlanEnter(m.live, m.creds, prevState.UserOverrodeModel, prevState.UserOverrodeThinking); err != nil {
			m.session.work.RestorePersistedState(prevState)
			m.transcript.addSystem("Plan mode switch failed: " + err.Error())
			m.relayout()
			return m, nil
		}
		m.syncLiveAfterSlash(prevWindow)
	} else if res.ModeChanged && !m.session.work.Plan && prevPlan {
		m.session.planProfile.ApplyPlanExit(m.live, m.creds, prevState.UserOverrodeModel, prevState.UserOverrodeThinking)
		m.session.work.ClearUserOverrides()
		m.syncLiveAfterSlash(prevWindow)
	}
	if res.StateChanged {
		if err := m.session.persistPlanState(); err != nil {
			m.transcript.addSystem("Plan state save failed: " + err.Error())
		}
	}
	if res.Notice != "" {
		m.transcript.addSystem(res.Notice)
	}
	m.relayout()
	if res.Prompt != "" {
		m.transcript.addUser(line)
		return m.startPrompt(res.Prompt)
	}
	return m, nil
}

func (m Model) bannerOptions() Options {
	opts := m.opts
	if m.live != nil {
		if m.live.Model != "" {
			opts.Model = m.live.Model
		}
		if m.live.ProviderName != "" {
			opts.ProviderName = m.live.ProviderName
			opts.ProviderExplicit = m.live.ProviderExplicit
		}
		if m.live.Protocol != "" {
			opts.Protocol = m.live.Protocol
		}
		opts.ThinkingLevel = m.live.ThinkingLevel
	}
	return opts
}

func (m *Model) resetTranscriptForSession() {
	m.swarmBoard.close()
	m.statusLine.resetSession()
	m.invalidateRecap()
	m.invalidatePrediction()
	m.resetScheduleTimer()
	m.prediction.prefill = ""
	m.recap.lastAutoRev = -1
	m.cancelBtwRun()
	m.toolCards = make(map[string]*toolCard)
	m.lastToolCard = nil
	m.fileIndexLoaded = false
	m.absDirCache = nil
	m.transcript.reset()
	// Keep the startup-banner pin in sync: a session switch resets the transcript
	// but must not release the wait for the terminal background probe early.
	m.transcript.bannerPinned = m.awaitingBackground
	m.transcript.addBanner(renderBanner(m.theme, m.bannerOptions(), m.cwd))
	m.resetInlineForRebuild()
}

func (m Model) applyResumeSession(targetID string) (tea.Model, tea.Cmd) {
	if m.session == nil {
		m.transcript.addSystem("(resume unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if targetID == m.session.header.ID {
		m.transcript.addSystem("already in session " + targetID)
		m.relayout()
		return m, nil
	}
	oldID := m.session.header.ID
	h, msgs, err := m.session.resume(targetID)
	if err != nil {
		m.transcript.addSystem("resume failed: " + err.Error())
		m.relayout()
		return m, nil
	}
	m.cleanupStaleStatusLineMirror(oldID)
	m.statusLine.foldMetrics(msgs)
	m.resetTranscriptForSession()
	m.syncLiveAfterSlash(0)
	seedTranscript(&m.transcript, msgs)
	if m.live != nil && m.live.ContextWindow > 0 && len(msgs) > 0 {
		tokens := compaction.EstimateContextTokens(msgs).Tokens
		m.statusBar.SetTelemetry(telemetryEventView{
			util:   float64(tokens) / float64(m.live.ContextWindow),
			window: m.live.ContextWindow,
			tokens: tokens,
		})
	} else {
		m.statusBar.ResetContext()
	}
	label := h.ID
	if h.Title != "" {
		label = fmt.Sprintf("%s (%s)", h.ID, h.Title)
	}
	m.transcript.addSystem(fmt.Sprintf("resumed session %s (%d messages)", label, len(msgs)))
	m.relayout()
	return m, nil
}

func (m Model) finishSessionPickerChoice() (tea.Model, tea.Cmd) {
	s, ok := m.sessionPicker.current()
	m.sessionPicker.close()
	m.syncStatusHint()
	m.relayout()
	var cmd tea.Cmd
	if ok {
		var next tea.Model
		next, cmd = m.applyResumeSession(s.ID)
		m = next.(Model)
	}
	if !m.running && !m.quitting && !m.hasModalPicker() && !m.quitArmed && len(m.queued) > 0 {
		next, qCmd := m.dispatchQueued()
		return next, tea.Batch(cmd, qCmd)
	}
	return m, cmd
}

func (m *Model) toggleSessionPickerScope() {
	if m.session == nil || m.session.store == nil {
		return
	}
	wantAll := !m.sessionPicker.showAll
	items, showingAll, err := cli.ListSessionSummaries(m.session.store, m.cwd, wantAll)
	if err != nil {
		return
	}
	m.sessionPicker.setItems(items, showingAll)
}

// recordHistory appends an submitted input to the browse history (skipping a
// consecutive duplicate, like a shell) and resets the browse cursor to the live
// draft, so the next ↑ starts from the most recent entry and any stashed draft is
// dropped. A blank entry is never stored.
func (m *Model) recordHistory(entry string) {
	entry = strings.TrimSpace(entry)
	if entry != "" && (len(m.history) == 0 || m.history[len(m.history)-1] != entry) {
		m.history = append(m.history, entry)
	}
	m.histIdx = len(m.history)
	m.histDraft = ""
}

// historyPrev recalls the previous submitted input into the composer, but only
// when the caret is on the first line — otherwise ↑ moves the caret within a
// multi-line draft. The first recall stashes the live draft so historyNext can
// restore it, and the cursor lands past the newest entry (len(history)) initially.
func (m Model) historyPrev(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if len(m.history) == 0 || m.input.Line() != 0 {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.syncShellMode()
		m.menu.refresh(m.input.Value(), m.slash)
		m.fileMenu.close()
		m.relayout()
		return m, cmd
	}
	if m.histIdx == len(m.history) {
		m.histDraft = m.input.Value()
	}
	if m.histIdx > 0 {
		m.histIdx--
	}
	m.input.SetValue(m.history[m.histIdx])
	m.syncShellMode()
	m.menu.refresh(m.input.Value(), m.slash)
	m.fileMenu.close()
	m.relayout()
	return m, nil
}

// historyNext walks forward toward more recent inputs — restoring the stashed
// draft once it steps past the newest entry — but only while browsing and with
// the caret on the last line; otherwise ↓ moves the caret within a multi-line
// draft.
func (m Model) historyNext(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.histIdx >= len(m.history) || m.input.Line() != m.input.LineCount()-1 {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.syncShellMode()
		m.menu.refresh(m.input.Value(), m.slash)
		m.fileMenu.close()
		m.relayout()
		return m, cmd
	}
	m.histIdx++
	if m.histIdx == len(m.history) {
		m.input.SetValue(m.histDraft)
	} else {
		m.input.SetValue(m.history[m.histIdx])
	}
	m.syncShellMode()
	m.menu.refresh(m.input.Value(), m.slash)
	m.fileMenu.close()
	m.relayout()
	return m, nil
}

// startPrompt launches an agent run for prompt and flips to running when a run
// starter is wired, keeping the composer focused so follow-up messages can be
// composed mid-run. With no starter (pre-session model / tests) it records the
// pre-#392 system note and stays idle. It is shared by a plain submit and by a
// slash prompt/skill command.
func (m Model) startPrompt(prompt string) (tea.Model, tea.Cmd) {
	return m.startPromptWithMode(prompt, false)
}

func (m Model) startReminderPrompt(prompt string) (tea.Model, tea.Cmd) {
	return m.startPromptWithMode(prompt, true)
}

func (m Model) startPromptWithMode(prompt string, reminder bool) (tea.Model, tea.Cmd) {
	starter := m.startRunFn
	if reminder && m.startReminderRunFn != nil {
		starter = m.startReminderRunFn
	}
	if starter == nil {
		m.transcript.addSystem("(run not wired up: see session assembly in #392)")
		return m, nil
	}
	m.invalidateRecap()
	m.invalidatePrediction()
	m.invalidateScheduleTimer()
	m.prediction.prefill = ""
	ch, cmd := starter(prompt)
	m.runInterrupted = false
	m.runCh = ch
	m.running = true
	m.spinner.begin(time.Now(), m.thinkingLabel())
	m.relayout()
	return m, tea.Batch(cmd, m.tickSpinner(), m.workingStatus("Running"))
}

// thinkingLabel returns the current thinking-effort label for the spinner stats
// (e.g. "medium"), or "" when no thinking level is configured so the stat is
// omitted. It reads the live config the /model command mutates, falling back to
// the launch Options.
func (m Model) thinkingLabel() string {
	if m.live != nil && m.live.ThinkingLevel != "" {
		return string(m.live.ThinkingLevel)
	}
	return string(m.opts.ThinkingLevel)
}

// taskDescription pulls the human-readable "description" out of a `task` tool
// call's decoded arguments for the sub-agent panel's row label. It returns ""
// when absent or non-string (the description field is optional in the schema),
// in which case the panel row leads with the activity instead.
func taskDescription(input map[string]any) string {
	if s, ok := input["description"].(string); ok {
		return s
	}
	return ""
}

// tickSpinner schedules the next spinner animation frame. The model re-issues it
// on each spinnerTickMsg while running, so the animation self-sustains until the
// run ends (the tick is simply not re-issued once idle).
func (m Model) tickSpinner() tea.Cmd {
	return tea.Tick(spinnerInterval, func(t time.Time) tea.Msg {
		return spinnerTickMsg(t)
	})
}

func (m Model) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

func (m Model) isQuitArmed() bool {
	return m.quitArmed && m.now().Sub(m.quitArmedAt) < quitConfirmWindow
}

func (m Model) effectiveStatusHint() string {
	switch {
	case m.isQuitArmed():
		return quitConfirmHint
	case m.copyHintActive:
		return copyHintText
	case m.picker.active:
		return modelPickerHint
	case m.sessionPicker.active:
		return sessionPickerHint
	case m.input.shellMode == shellModeContext:
		return "Shell mode (output added to context)"
	case m.input.shellMode == shellModeLocal:
		return "Shell mode (local only, not sent to model)"
	default:
		return ""
	}
}

func (m *Model) syncStatusHint() {
	m.statusBar.SetHint(m.effectiveStatusHint())
}

func (m *Model) armQuit() tea.Cmd {
	m.quitArmSeq++
	seq := m.quitArmSeq
	m.quitArmed = true
	m.quitArmedAt = m.now()
	m.syncStatusHint()
	return tea.Tick(quitConfirmWindow, func(time.Time) tea.Msg {
		return quitArmExpireMsg{seq: seq}
	})
}

func (m *Model) disarmQuit() {
	m.quitArmed = false
	m.quitArmedAt = time.Time{}
	m.syncStatusHint()
}

func (m *Model) copyToClipboard(text string) tea.Cmd {
	if text == "" {
		return nil
	}
	nativeFn := m.copyNativeFn
	if nativeFn == nil {
		nativeFn = clipboard.Copy
	}
	m.copyHintSeq++
	seq := m.copyHintSeq
	m.copyHintActive = true
	m.syncStatusHint()
	return tea.Batch(
		tea.SetClipboard(text),
		func() tea.Msg {
			_ = nativeFn(text)
			return nil
		},
		tea.Tick(copyHintDuration, func(time.Time) tea.Msg {
			return copyHintExpireMsg{seq: seq}
		}),
	)
}

// handleEsc cancels contextual overlays/selections or interrupts an in-flight
// run, restoring any queued follow-ups back into the composer instead of
// running them automatically.
func (m Model) handleEsc() (tea.Model, tea.Cmd) {
	if !m.sel.empty() {
		m.sel = selection{}
		return m, nil
	}
	if m.running {
		if m.verifyCancel != nil {
			m.verifyCancel()
			return m, nil
		}
		if m.dreamCancel != nil {
			m.dreamCancel()
			if len(m.queued) > 0 {
				m.restoreQueuedToComposer(m.queued)
				m.queued = nil
				m.transcript.addSystem("(canceling dream consolidation; queued input restored to composer)")
				m.relayout()
				return m, nil
			}
			m.transcript.addSystem("(canceling dream consolidation…)")
			m.relayout()
			return m, nil
		}
		if m.rebuilding {
			return m, nil
		}
		if m.shellRunning {
			if m.shellCancel != nil {
				m.shellCancel()
			}
			if len(m.queued) > 0 {
				m.restoreQueuedToComposer(m.queued)
				m.queued = nil
				m.transcript.addSystem("(canceling shell command; queued input restored to composer)")
				m.relayout()
				return m, nil
			}
			m.transcript.addSystem("(canceling shell command…)")
			return m, nil
		}
		m.redirectQueued = false
		m.runInterrupted = true
		if m.interruptFn != nil {
			m.interruptFn()
		}
		if len(m.queued) > 0 {
			m.restoreQueuedToComposer(m.queued)
			m.queued = nil
			m.transcript.addSystem("(interrupting the current run; queued input restored to composer)")
			m.relayout()
			return m, nil
		}
		m.transcript.addSystem("(interrupting the current run…)")
		return m, nil
	}
	return m, nil
}

// handleCtrlC copies any active mouse selection, otherwise enforces two-press
// confirmation to quit (clearing any idle draft first, or interrupting a live
// run on the first press while arming the confirmation window).
func (m Model) handleCtrlC() (tea.Model, tea.Cmd) {
	if !m.sel.empty() {
		text := m.selectedText()
		m.sel = selection{}
		m.disarmQuit()
		if text != "" {
			return m, m.copyToClipboard(text)
		}
		return m, nil
	}
	if m.isQuitArmed() {
		m.shutdownForExit()
		m.quitting = true
		return m, m.quitWithStatusClear()
	}
	if m.running {
		m.redirectQueued = false
		if m.verifyCancel != nil {
			m.verifyCancel()
			return m, m.armQuit()
		}
		if m.dreamCancel != nil {
			m.dreamCancel()
			m.transcript.addSystem("(canceling dream consolidation…)")
			return m, m.armQuit()
		}
		if m.rebuilding {
			m.transcript.addSystem("(rebuild in progress; press Ctrl+C again to exit)")
			return m, m.armQuit()
		}
		if m.shellRunning {
			if m.shellCancel != nil {
				m.shellCancel()
			}
			m.transcript.addSystem("(canceling shell command…)")
			return m, m.armQuit()
		}
		m.runInterrupted = true
		if m.interruptFn != nil {
			m.interruptFn()
		}
		m.transcript.addSystem("(interrupting the current run…)")
		return m, m.armQuit()
	}
	if m.picker.active {
		m.picker.close()
		if len(m.queued) > 0 {
			m.restoreQueuedToComposer(m.queued)
			m.queued = nil
		}
		m.syncStatusHint()
		m.relayout()
		return m, nil
	}
	if m.sessionPicker.active {
		m.sessionPicker.close()
		if len(m.queued) > 0 {
			m.restoreQueuedToComposer(m.queued)
			m.queued = nil
		}
		m.syncStatusHint()
		m.relayout()
		return m, nil
	}
	if m.input.Value() != "" {
		m.input.Clear()
		m.input.setShellMode(shellModeNone)
		m.pastes = make(map[int]string)
		m.images = make(map[int]string)
		m.menu.close()
		m.fileMenu.close()
		m.syncStatusHint()
		m.histIdx = len(m.history)
		m.histDraft = ""
		if len(m.queued) > 0 {
			m.restoreQueuedToComposer(m.queued)
			m.queued = nil
		}
		m.relayout()
		return m, nil
	}
	return m, m.armQuit()
}

// shutdownForExit cancels shell work and stops remote control on all quit paths.
func (m Model) shutdownForExit() {
	m.cleanupCurrentStatusLineMirror()
	if m.dreamCancel != nil {
		m.dreamCancel()
	}
	if m.verifyCancel != nil {
		m.verifyCancel()
	}
	if m.shellExit != nil {
		m.shellExit()
	}
	if m.shellCancel != nil {
		m.shellCancel()
	}
	if m.session != nil {
		m.session.stopRemote()
		if m.session.swarmMgr != nil {
			m.session.swarmMgr.Close()
		}
	}
}

// feedInput forwards a message (a paste payload) to the editor, then refreshes
// the slash menu and re-lays out because inserted text can add lines (growing
// the editor) or begin a "/name". It is the shared tail of the paste handlers.
func (m Model) feedInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.syncShellMode()
	m.menu.refresh(m.input.Value(), m.slash)
	m.fileMenu.close()
	m.relayout()
	return m, cmd
}

// pastePlaceholderRe matches the "[Pasted text #N +M lines]" tokens handlePaste
// leaves in the composer, capturing the id so expandPastes can swap the stored
// body back in at submit.
var pastePlaceholderRe = regexp.MustCompile(`\[Pasted text #(\d+) \+\d+ lines\]`)

// handlePaste inserts a pasted payload into the editor. A multi-line paste is
// collapsed to a compact "[Pasted text #N +M lines]" placeholder (the full body
// stashed in m.pastes for expansion at submit), so a large paste does not flood
// the composer — mirroring Claude Code. A single-line paste is inserted verbatim.
func (m Model) handlePaste(content string) (tea.Model, tea.Cmd) {
	if content == "" {
		return m, nil
	}
	if strings.Contains(content, "\n") {
		if m.pastes == nil {
			m.pastes = make(map[int]string)
		}
		m.pasteSeq++
		id := m.pasteSeq
		m.pastes[id] = content
		lines := strings.Count(content, "\n") + 1
		placeholder := fmt.Sprintf("[Pasted text #%d +%d lines]", id, lines)
		return m.feedInput(tea.PasteMsg{Content: placeholder})
	}
	return m.feedInput(tea.PasteMsg{Content: content})
}

// expandPastes replaces every paste placeholder in s with its stored body, so
// the submitted prompt carries the real pasted text rather than the compact
// token the user saw in the composer. An unknown id (e.g. the user edited the
// token) is left as-is. It returns s unchanged when no pastes are stashed.
func (m Model) expandPastes(s string) string {
	if len(m.pastes) == 0 {
		return s
	}
	return pastePlaceholderRe.ReplaceAllStringFunc(s, func(tok string) string {
		sm := pastePlaceholderRe.FindStringSubmatch(tok)
		id, err := strconv.Atoi(sm[1])
		if err != nil {
			return tok
		}
		if body, ok := m.pastes[id]; ok {
			return body
		}
		return tok
	})
}

// handleImagePaste stashes a pasted image (already saved to a temp PNG at path)
// and drops a compact "[Image #N]" placeholder into the composer, mirroring the
// text-paste placeholder. submit expands it into an "@image:<path>" reference so
// BuildUserContent attaches the image as multimodal content. An empty path falls
// back to a plain text read.
func (m Model) handleImagePaste(path string) (tea.Model, tea.Cmd) {
	if path == "" {
		return m, tea.ReadClipboard
	}
	if m.images == nil {
		m.images = make(map[int]string)
	}
	m.imageSeq++
	id := m.imageSeq
	m.images[id] = path
	placeholder := fmt.Sprintf("[Image #%d]", id)
	return m.feedInput(tea.PasteMsg{Content: placeholder})
}

// imagePlaceholderRe matches the "[Image #N]" tokens handleImagePaste leaves in
// the composer, capturing the id so expandImages can swap the stored temp path
// back in as an "@image:<path>" reference at submit.
var imagePlaceholderRe = regexp.MustCompile(`\[Image #(\d+)\]`)

// expandImages replaces every image placeholder in s with an "@image:<path>"
// reference so BuildUserContent reads and attaches the pasted image. An unknown id
// (e.g. the user edited the token) is left as-is. It returns s unchanged when no
// images are stashed.
func (m Model) expandImages(s string) string {
	if len(m.images) == 0 {
		return s
	}
	return imagePlaceholderRe.ReplaceAllStringFunc(s, func(tok string) string {
		sm := imagePlaceholderRe.FindStringSubmatch(tok)
		id, err := strconv.Atoi(sm[1])
		if err != nil {
			return tok
		}
		if p, ok := m.images[id]; ok {
			return "@image:" + p
		}
		return tok
	})
}

// pumpNext re-issues waitForEvent for the in-flight run so the next bridged msg
// is pulled. It returns nil once the run has ended (runCh cleared), stopping the
// pump.
func (m Model) pumpNext() tea.Cmd {
	if m.running && m.runCh != nil {
		return waitForEvent(m.runCh)
	}
	return nil
}

// View implements tea.Model. By default it renders the shell on the alt-screen
// (transcript viewport, autocomplete popup, input editor, status bar). When
// inline_scroll is enabled it renders on the primary screen (AltScreen false,
// MouseModeNone so the terminal handles native scrollback and selection) and
// only switches to AltScreen for full-screen modals (/theme, /config). Setting
// AltScreen on the returned View is how Bubble Tea v2 enters/leaves the
// alternate screen buffer.
func (m Model) View() tea.View {
	if m.quitting {
		if m.inlineMode {
			return tea.View{}
		}
		return tea.View{AltScreen: true}
	}
	if m.inlineMode {
		mouseMode := tea.MouseModeNone
		if m.inlineModalActive() {
			mouseMode = tea.MouseModeCellMotion
		}
		return tea.View{
			Content:   m.renderContent(),
			AltScreen: m.inlineModalActive(),
			MouseMode: mouseMode,
		}
	}

	content := m.applySelection(m.renderContent())

	// MouseModeCellMotion enables click/release/wheel events. Without it the
	// alt-screen swallows the wheel (no native scrollback), so history could only
	// be reached via PgUp/PgDn; enabling it lets the wheel scroll the transcript
	// and drives both scrollbar drag and mouse text selection.
	return tea.View{Content: content, AltScreen: true, MouseMode: tea.MouseModeCellMotion}
}

// renderContent builds the full-screen shell string (transcript, autocomplete
// popup, input editor, status bar) without any selection overlay. View wraps it
// with applySelection for display, and selectedText reuses it to extract the
// copied text from the exact rows the user sees.
func (m Model) renderContent() string {
	if m.ask.active {
		return m.renderAskDialogContent()
	}
	if m.planModal.active {
		return m.renderPlanModalContent()
	}
	if m.swarmBoard.active {
		return m.renderSwarmBoardContent()
	}
	if m.themePicker.active {
		return m.renderThemePickerContent()
	}
	if m.configPicker.active {
		return m.renderConfigPickerContent()
	}
	if m.inlineMode {
		return m.renderInlineContent()
	}
	width := m.width
	if width <= 0 {
		width = 80
	}
	height := m.height
	if height <= 0 {
		height = 24
	}

	statusBar := m.statusBar
	statusBar.SetHint(m.effectiveStatusHint())
	status := statusBar.Render(width)
	if m.statusLine.enabled() && len(m.statusLine.lines) > 0 {
		status = m.renderExternalStatusLines(width)
	}

	// The input editor renders its own prompt column and cursor across as many
	// rows as the buffer currently spans (up to maxInputRows).
	input := m.input.View()
	var btwView string
	if m.btw.active {
		btwView, _, _, _ = m.btw.layout(m.theme, width, m.btwMaxHeightFor(width, height))
	}

	// Fallback transcript rows before the first size message; once sized the
	// viewport is pre-sized by relayout and pads its own content.
	rows := transcriptHeight(height)
	sized := m.width > 0 && m.height > 0

	var b strings.Builder
	if sized {
		// The viewport pads its content to exactly the rows relayout reserved.
		b.WriteString(m.transcript.view())
		b.WriteByte('\n')
	} else {
		for i := 0; i < rows; i++ {
			b.WriteByte('\n')
		}
	}
	// The working spinner sits on its own row just above the input while a run is
	// in flight (relayout reserves the row so the transcript shrinks to fit). The
	// sub-agent status panel, when any `task` sub-agents are live, renders on the
	// rows just ABOVE the spinner: one line each, elapsed refreshed every tick.
	if m.running {
		// Leave one blank row between the transcript and the working area so the
		// spinner line does not butt up against the last transcript row.
		b.WriteByte('\n')
		if panel := m.subagents.view(m.theme, width, time.Now()); panel != "" {
			b.WriteString(panel)
			b.WriteByte('\n')
		}
		if line := m.spinner.viewWithHint(width, m.spinnerHint()); line != "" {
			b.WriteString(line)
			b.WriteByte('\n')
		}
		// Keep the working area separated from the composer below as well.
		b.WriteByte('\n')
	}
	for _, qline := range m.queuedPreviewLines(width) {
		b.WriteString(qline)
		b.WriteByte('\n')
	}
	if m.btw.active {
		b.WriteString(btwView)
		b.WriteByte('\n')
	} else {
		// The autocomplete popup or picker overlay, when open, renders just above the
		// input line (contributing no rows while idle).
		if picker := m.picker.view(width); picker != "" {
			b.WriteString(picker)
			b.WriteByte('\n')
		} else if spicker := m.sessionPicker.view(width); spicker != "" {
			b.WriteString(spicker)
			b.WriteByte('\n')
		} else if menu := m.menu.view(width); menu != "" {
			b.WriteString(menu)
			b.WriteByte('\n')
		} else if fmenu := m.fileMenu.view(width); fmenu != "" {
			b.WriteString(fmenu)
			b.WriteByte('\n')
		}
		b.WriteString(input)
		b.WriteByte('\n')
	}
	// The status bar is the final line, pinned to the very bottom of the shell
	// below the input editor.
	b.WriteString(status)
	return b.String()
}

// applySelection overlays the mouse selection highlight onto the rendered
// content, inverting the selected cells like a terminal's own selection. Only
// rows the selection intersects are rewritten (as plain text with the span
// inverted); untouched rows keep their original coloring. It is a no-op when the
// selection is empty.
func (m Model) applySelection(content string) string {
	if m.sel.empty() {
		return content
	}
	start, end := m.sel.ordered()
	hi := lipgloss.NewStyle().Reverse(true)
	rows := strings.Split(content, "\n")
	for y := start.y; y <= end.y && y < len(rows); y++ {
		if y < 0 {
			continue
		}
		c0, c1, ok := rowRange(start, end, y)
		if !ok {
			continue
		}
		rows[y], _ = selectRow(rows[y], c0, c1, hi)
	}
	return strings.Join(rows, "\n")
}

// selectedText extracts the plain text under the current selection from the rows
// the user sees, joining rows with newlines and trimming each row's trailing
// padding so copied text has no ragged whitespace tail. It returns "" when the
// selection is empty.
func (m Model) selectedText() string {
	if m.sel.empty() {
		return ""
	}
	start, end := m.sel.ordered()
	rows := strings.Split(m.renderContent(), "\n")
	var b strings.Builder
	wrote := false
	for y := start.y; y <= end.y && y < len(rows); y++ {
		if y < 0 {
			continue
		}
		c0, c1, ok := rowRange(start, end, y)
		if !ok {
			continue
		}
		_, text := selectRow(rows[y], c0, c1, lipgloss.Style{})
		if wrote {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimRight(text, " "))
		wrote = true
	}
	return b.String()
}

// relayout re-sizes the transcript to the rows left after reserving the status
// bar (1 row), the current input editor height, and any open autocomplete popup.
// It hands the transcript the full width; the transcript itself spends one column
// on the scrollbar only while its content overflows (see transcript.reflow), so a
// short conversation uses the whole width and shows no bar, while a scrolling one
// reserves the gutter — and that decision re-runs on every streamed line, not just
// on resize. It is called on every resize and after any edit that changes the
// input height or menu row count.
func (m *Model) relayout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	m.input.SetWidth(m.width)
	rows := m.height - m.statusLineHeight() - m.queuedRows()
	if m.btw.active {
		rows -= m.btw.panelHeight(m.theme, m.width, m.btwMaxHeight())
	} else {
		overlayRows := m.picker.rows()
		if overlayRows == 0 {
			overlayRows = m.sessionPicker.rows()
		}
		if overlayRows == 0 {
			overlayRows = m.menu.rows()
		}
		if overlayRows == 0 {
			overlayRows = m.fileMenu.rows()
		}
		rows -= m.input.Height() + overlayRows
	}
	if m.running {
		rows -= 3 // blank rows around + the working spinner row above the input
		// The sub-agent panel reserves one status row per live sub-agent, plus the
		// wrapped output lines of the expanded row (if any); an empty panel reserves
		// nothing so the single-run layout is unchanged.
		rows -= m.subagents.lineCount(m.width)
	}
	if rows < 0 {
		rows = 0
	}
	m.transcript.setSize(m.width, rows)
}

// onScrollbar reports whether the terminal cell (x, y) is the transcript's
// scrollbar: the rightmost column (relayout reserves m.width-1 for content, so
// the bar sits at column m.width-1) within the transcript's visible rows, which
// start at the top of the screen (row 0). It gates click-to-drag so presses in
// the body or on other chrome are left alone. When the content fits there is no
// bar (relayout reclaims the column), so it always returns false.
func (m Model) onScrollbar(x, y int) bool {
	if m.width <= 0 || !m.transcript.overflowing() {
		return false
	}
	h := m.transcript.viewportHeight()
	return x == m.width-1 && y >= 0 && y < h
}

// transcriptHeight returns the fallback number of rows for the transcript before
// the first size message arrives: the total minus the status bar and a single
// input row, floored at zero so tiny terminals never produce a negative extent.
func transcriptHeight(total int) int {
	h := total - 2
	if h < 0 {
		h = 0
	}
	return h
}

// spinnerHint returns the contextual shortcut hint appended to the spinner row
// while a run is in flight. Once items are queued, the queue preview owns the
// hint so the shortcuts are never repeated twice.
func (m Model) spinnerHint() string {
	if !m.running {
		return ""
	}
	if m.dreamCancel != nil {
		if strings.TrimSpace(m.input.Value()) != "" {
			return "Enter queue · Esc cancel"
		}
		return "Esc cancel dream"
	}
	if m.rebuilding {
		if strings.TrimSpace(m.input.Value()) != "" {
			return "Enter queue"
		}
		return ""
	}
	if m.shellRunning {
		if m.fileMenu.active {
			return "Tab/Enter select file"
		}
		if strings.TrimSpace(m.input.Value()) != "" {
			return "Enter queue · Esc cancel"
		}
		return "Esc cancel command"
	}
	if m.redirectQueued || len(m.queued) > 0 {
		return ""
	}
	if m.menu.active {
		return "Tab complete · Enter queue"
	}
	if m.fileMenu.active {
		return "Tab/Enter select file · Enter queue"
	}
	if strings.TrimSpace(m.input.Value()) != "" {
		return "Enter queue · Tab interrupt & send"
	}
	return "Esc interrupt"
}

type verifyDoneMsg string
