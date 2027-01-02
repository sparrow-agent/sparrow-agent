package tui

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// Inline (primary-screen native scrollback) mode is opt-in via inline_scroll;
// default TUI mode remains full-screen AltScreen. Committed transcript blocks
// are emitted via tea.Println into terminal scrollback, while the live frame
// holds only unflushed tail content and bottom chrome. Full-screen pickers
// (theme/config) temporarily switch to AltScreen and restore inline on close.

const scrollbackDeferDelay = 35 * time.Millisecond

type flushScrollbackMsg struct{}

func (m Model) inlineModalActive() bool {
	return m.swarmBoard.active || m.themePicker.active || m.configPicker.active || m.ask.active || m.planModal.active
}

func batchInlineCmds(a, b tea.Cmd) tea.Cmd {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	default:
		return tea.Batch(a, b)
	}
}

func deferInlineScrollbackCmd() tea.Cmd {
	return tea.Tick(scrollbackDeferDelay, func(time.Time) tea.Msg {
		return flushScrollbackMsg{}
	})
}

func splitInlineScrollbackChunks(chunk string, maxLines int) []string {
	if chunk == "" {
		return nil
	}
	// Strip a single trailing newline element so tea.Println (which appends its
	// own newline) never emits an extra blank line per chunk.
	body := strings.TrimSuffix(chunk, "\n")
	lines := strings.Split(body, "\n")
	if maxLines <= 0 || len(lines) <= maxLines {
		return []string{body}
	}
	var out []string
	for i := 0; i < len(lines); i += maxLines {
		end := i + maxLines
		if end > len(lines) {
			end = len(lines)
		}
		part := strings.Join(lines[i:end], "\n")
		if part == "" {
			part = " "
		}
		out = append(out, part)
	}
	return out
}

func (m Model) maxInlineScrollbackChunkLines() int {
	if m.height <= 0 {
		return 0
	}
	frameH := strings.Count(m.renderContent(), "\n") + 1
	if m.lastFrameHeight > frameH {
		frameH = m.lastFrameHeight
	}
	avail := m.height - frameH - 1
	if avail < 1 {
		return 1
	}
	return avail
}

func (m Model) inlinePrintCommands() []tea.Cmd {
	if len(m.pendingPrint) == 0 {
		return nil
	}
	chunks := m.pendingPrint
	maxLines := m.maxInlineScrollbackChunkLines()
	var seq []tea.Cmd
	for _, chunk := range chunks {
		for _, part := range splitInlineScrollbackChunks(chunk, maxLines) {
			seq = append(seq, tea.Println(part))
		}
	}
	return seq
}

// inlineFlushCmd emits pendingClearScreen (if requested) and buffered scrollback
// prints as an ordered sequence, clearing buffer state on the model.
func (m *Model) inlineFlushCmd() tea.Cmd {
	var seq []tea.Cmd
	if m.pendingClearScreen {
		m.pendingClearScreen = false
		seq = append(seq, func() tea.Msg { return tea.ClearScreen() })
	}
	if len(m.pendingPrint) > 0 {
		m.scrollbackPrinted = true
	}
	seq = append(seq, m.inlinePrintCommands()...)
	m.pendingPrint = nil
	switch len(seq) {
	case 0:
		return nil
	case 1:
		return seq[0]
	default:
		return tea.Sequence(seq...)
	}
}

// inlineFlushPrintOnlyCmd flushes buffered prints without clearing the screen,
// used on quit so the user keeps the final visible screen plus its history.
func (m *Model) inlineFlushPrintOnlyCmd() tea.Cmd {
	if len(m.pendingPrint) > 0 {
		m.scrollbackPrinted = true
	}
	seq := m.inlinePrintCommands()
	m.pendingPrint = nil
	m.pendingClearScreen = false
	switch len(seq) {
	case 0:
		return nil
	case 1:
		return seq[0]
	default:
		return tea.Sequence(seq...)
	}
}

// wrapInlineUpdate delegates to update and then buffers/flushes finalized
// transcript blocks into native scrollback. Default full-screen mode delegates
// straight to update with no extra work or state changes.
func (m Model) wrapInlineUpdate(msg tea.Msg) (tea.Model, tea.Cmd) {
	if !m.inlineMode {
		return m.update(msg)
	}
	wasModal := m.inlineModalActive()
	hadLive := m.liveWasVisible
	prevFrameH := m.lastFrameHeight
	_, isFlush := msg.(flushScrollbackMsg)
	next, cmd := m.update(msg)
	nm, ok := next.(Model)
	if !ok || nm.width <= 0 || nm.inlineModalActive() {
		return next, cmd
	}
	if nm.quitting {
		if chunk := nm.transcript.drainCommitted(); chunk != "" {
			nm.pendingPrint = append(nm.pendingPrint, chunk)
		}
		// Do not erase the user's final screen on quit; only flush pending prints.
		flushCmd := nm.inlineFlushPrintOnlyCmd()
		if flushCmd != nil {
			return nm, tea.Sequence(flushCmd, cmd)
		}
		return nm, cmd
	}
	if wasModal && (nm.transcript.hasCommitted() || nm.transcript.hasUnflushedActivity() || len(nm.pendingPrint) > 0 || nm.pendingClearScreen) {
		nm.printDeferred = true
		nm.lastFrameHeight = 0
		return nm, batchInlineCmds(cmd, deferInlineScrollbackCmd())
	}
	if chunk := nm.transcript.drainCommitted(); chunk != "" {
		nm.pendingPrint = append(nm.pendingPrint, chunk)
	}
	// A live activity group taller than the inline frame is clipped at the top by
	// liveView, which would hide its summary line and all but the last few cards.
	// Print the group's finished prefix into scrollback instead so nothing is
	// hidden (an expanded group of many tool calls no longer collapses to a
	// handful of visible cards).
	if nm.transcript.hasUnflushedActivity() {
		if chunk := nm.transcript.spillLiveOverflow(nm.liveRowBudget()); chunk != "" {
			nm.pendingPrint = append(nm.pendingPrint, chunk)
		}
	}
	nm.liveWasVisible = nm.transcript.hasLiveContent()
	newFrameH := strings.Count(nm.renderContent(), "\n") + 1
	nm.lastFrameHeight = newFrameH
	if len(nm.pendingPrint) == 0 && !nm.pendingClearScreen {
		return nm, cmd
	}
	shrank := prevFrameH > 0 && newFrameH < prevFrameH
	if (hadLive || shrank) && !isFlush && !nm.printDeferred {
		nm.printDeferred = true
		return nm, batchInlineCmds(cmd, deferInlineScrollbackCmd())
	}
	if nm.printDeferred {
		return nm, cmd
	}
	flushCmd := nm.inlineFlushCmd()
	return nm, batchInlineCmds(flushCmd, cmd)
}

// resetInlineForRebuild flags primary-screen clear and re-flush after session
// reset (/clear, /new, /resume, /branch) in inline mode.
func (m *Model) resetInlineForRebuild() {
	if !m.inlineMode {
		return
	}
	m.pendingClearScreen = true
	m.pendingPrint = nil
	m.printDeferred = false
	m.scrollbackPrinted = false
	m.liveWasVisible = false
	m.lastFrameHeight = 0
}

// resetInlineFlushedForRedraw re-renders already-flushed blocks after fold/theme
// or visibility changes: those blocks are already in terminal scrollback so we
// clear the visible primary screen and re-print from block 0 cleanly, dropping
// any not-yet-printed buffered chunks from the old presentation.
func (m *Model) resetInlineFlushedForRedraw() {
	if !m.inlineMode {
		return
	}
	if m.transcript.hasPrinted() {
		m.transcript.resetFlush()
		m.pendingClearScreen = true
	} else {
		m.transcript.resetSpill()
	}
	m.pendingPrint = nil
	m.printDeferred = false
	m.scrollbackPrinted = false
	m.liveWasVisible = false
	m.lastFrameHeight = 0
}

// inlineChromeLayout computes the running indicator block, bottom chrome block,
// and remaining vertical row budget for the live inline transcript region.
// Sharing this helper keeps liveRowBudget and renderInlineContent in lockstep.
func (m Model) inlineChromeLayout() (runningStr, bottomStr string, maxLive int) {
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

	input := m.input.View()
	var btwView string
	if m.btw.active {
		btwView, _, _, _ = m.btw.layout(m.theme, width, m.btwMaxHeightFor(width, height))
	}

	var bottomB strings.Builder
	for _, qline := range m.queuedPreviewLines(width) {
		bottomB.WriteString(qline)
		bottomB.WriteByte('\n')
	}
	if m.btw.active {
		bottomB.WriteString(btwView)
		bottomB.WriteByte('\n')
	} else {
		if picker := m.picker.view(width); picker != "" {
			bottomB.WriteString(picker)
			bottomB.WriteByte('\n')
		} else if spicker := m.sessionPicker.view(width); spicker != "" {
			bottomB.WriteString(spicker)
			bottomB.WriteByte('\n')
		} else if menu := m.menu.view(width); menu != "" {
			bottomB.WriteString(menu)
			bottomB.WriteByte('\n')
		} else if fmenu := m.fileMenu.view(width); fmenu != "" {
			bottomB.WriteString(fmenu)
			bottomB.WriteByte('\n')
		}
		bottomB.WriteString(input)
		bottomB.WriteByte('\n')
	}
	bottomB.WriteString(status)
	bottomStr = bottomB.String()
	bottomH := strings.Count(bottomStr, "\n") + 1

	var runningB strings.Builder
	if m.running {
		runningB.WriteByte('\n')
		if panel := m.subagents.view(m.theme, width, time.Now()); panel != "" {
			runningB.WriteString(panel)
			runningB.WriteByte('\n')
		}
		if line := m.spinner.viewWithHint(width, m.spinnerHint()); line != "" {
			runningB.WriteString(line)
			runningB.WriteByte('\n')
		}
		runningB.WriteByte('\n')
	}
	runningStr = runningB.String()
	runningH := strings.Count(runningStr, "\n")

	extraSep := 1
	if !m.running {
		extraSep = 2
	}
	maxLive = height - bottomH - runningH - extraSep
	if maxLive < 0 {
		maxLive = 0
	}
	return runningStr, bottomStr, maxLive
}

// liveRowBudget returns the number of rows renderInlineContent may spend on the
// live transcript region so spillLiveOverflow and renderInlineContent agree on
// the exact budget.
func (m Model) liveRowBudget() int {
	_, _, maxLive := m.inlineChromeLayout()
	return maxLive
}

// renderInlineContent builds the inline bottom region: unflushed live tail (capped
// to fit the terminal height), running spinner/subagents, queued preview, and
// bottom chrome (btw panel or overlay menus + composer + status line). Modals
// (theme/config picker) are rendered by renderContent before this is called.
func (m Model) renderInlineContent() string {
	runningStr, bottomStr, maxLive := m.inlineChromeLayout()
	live := ""
	if maxLive > 0 {
		live = m.transcript.liveView(maxLive)
	}

	var b strings.Builder
	if live != "" {
		b.WriteString(live)
		b.WriteByte('\n')
		if !m.running {
			b.WriteByte('\n')
		}
	}
	b.WriteString(runningStr)
	b.WriteString(bottomStr)
	return b.String()
}
