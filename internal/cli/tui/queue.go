package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
)

// queuedInput holds a composer entry queued while an agent run or /rebuild is
// in flight, keeping both raw text (with placeholders, for ↑/Esc restoration)
// and expanded text (for dispatch).
type queuedInput struct {
	raw      string
	expanded string
	pastes   map[int]string
	images   map[int]string
	// reminder marks a prompt originating from a schedule reminder rather
	// than user input: dispatch it as a plain model prompt even if it starts
	// with "/" or "!".
	reminder bool
}

// consumeComposer snapshots the current composer draft (raw + expanded text and
// any stashed paste/image attachments), records it to browse history, and
// clears the editor. Returns false when the expanded input is blank.
func (m *Model) consumeComposer() (queuedInput, bool) {
	raw := strings.TrimSpace(m.input.Value())
	expanded := strings.TrimSpace(m.expandImages(m.expandPastes(m.input.Value())))
	if expanded == "" {
		return queuedInput{}, false
	}
	m.recordHistory(raw)
	var pastesCopy map[int]string
	if len(m.pastes) > 0 {
		pastesCopy = make(map[int]string, len(m.pastes))
		for k, v := range m.pastes {
			pastesCopy[k] = v
		}
	}
	var imagesCopy map[int]string
	if len(m.images) > 0 {
		imagesCopy = make(map[int]string, len(m.images))
		for k, v := range m.images {
			imagesCopy[k] = v
		}
	}
	m.input.Clear()
	m.input.setShellMode(shellModeNone)
	m.pastes = make(map[int]string)
	m.images = make(map[int]string)
	m.menu.close()
	m.fileMenu.close()
	m.syncStatusHint()
	return queuedInput{
		raw:      raw,
		expanded: expanded,
		pastes:   pastesCopy,
		images:   imagesCopy,
	}, true
}

// restoreQueuedToComposer pushes items back into the composer along with their
// stashed paste/image maps, preserving any draft already in the editor.
func (m *Model) restoreQueuedToComposer(items []queuedInput) {
	if len(items) == 0 {
		return
	}
	if m.pastes == nil {
		m.pastes = make(map[int]string)
	}
	if m.images == nil {
		m.images = make(map[int]string)
	}
	parts := make([]string, 0, len(items)+1)
	for _, it := range items {
		for k, v := range it.pastes {
			m.pastes[k] = v
		}
		for k, v := range it.images {
			m.images[k] = v
		}
		if it.raw != "" {
			parts = append(parts, it.raw)
		}
	}
	if cur := strings.TrimSpace(m.input.Value()); cur != "" {
		parts = append(parts, cur)
	}
	m.input.SetValue(strings.Join(parts, "\n\n"))
	m.syncShellMode()
	m.menu.refresh(m.input.Value(), m.slash)
	m.fileMenu.close()
}

// enqueueFromComposer appends the current composer contents to the mid-run
// follow-up queue, or quits immediately if the user typed /exit or /quit.
func (m Model) enqueueFromComposer() (tea.Model, tea.Cmd) {
	item, ok := m.consumeComposer()
	if !ok {
		return m, nil
	}
	if m.session != nil && m.session.work.Interrupt(item.expanded) {
		m.session.interrupt()
		return m, nil
	}
	if cli.IsSteer(item.expanded) {
		m.handleSteer(item.expanded)
		return m, nil
	}
	if item.expanded == "/exit" || item.expanded == "/quit" {
		m.redirectQueued = false
		if m.interruptFn != nil {
			m.interruptFn()
		}
		m.shutdownForExit()
		m.quitting = true
		return m, m.quitWithStatusClear()
	}
	m.queued = append(m.queued, item)
	m.relayout()
	return m, nil
}

// triggerInterruptAndRedirect consumes any draft in the composer (unless empty),
// interrupts the active run, and marks the run to immediately dispatch the
// queued input as soon as cancellation completes.
func (m Model) triggerInterruptAndRedirect() (tea.Model, tea.Cmd) {
	if !m.running || m.rebuilding || m.shellRunning || m.dreamCancel != nil {
		return m, nil
	}
	if item, ok := m.consumeComposer(); ok {
		if m.session != nil && m.session.work.Interrupt(item.expanded) {
			m.session.interrupt()
			return m, nil
		}
		if cli.IsSteer(item.expanded) {
			m.handleSteer(item.expanded)
			return m, nil
		}
		if item.expanded == "/exit" || item.expanded == "/quit" {
			m.redirectQueued = false
			if m.interruptFn != nil {
				m.interruptFn()
			}
			m.shutdownForExit()
			m.quitting = true
			return m, m.quitWithStatusClear()
		}
		m.queued = append([]queuedInput{item}, m.queued...)
	}
	if len(m.queued) == 0 {
		return m, nil
	}
	if !m.redirectQueued {
		m.redirectQueued = true
		m.runInterrupted = true
		if m.interruptFn != nil {
			m.interruptFn()
		}
		m.transcript.addSystem("(interrupting current run to handle new message…)")
		m.spinner.pin("Switching to new message")
	}
	m.relayout()
	return m, nil
}

// dispatchQueued drains queued items in FIFO order while idle, stopping as soon
// as an item starts a new run, opens the model picker, or triggers exit.
func (m Model) dispatchQueued() (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	for len(m.queued) > 0 && !m.running && !m.quitting && !m.hasModalPicker() {
		item := m.queued[0]
		m.queued = m.queued[1:]
		var next tea.Model = m
		var cmd tea.Cmd
		if item.reminder {
			m.transcript.addUser(item.expanded)
			m.remoteEcho("\n> " + item.expanded + "\n")
			next, cmd = m.startPrompt(item.expanded)
		} else if strings.HasPrefix(item.expanded, "/") {
			next, cmd = m.execSlash(item.expanded, false)
		} else if shellCmd, exclude, isShell := cli.ParseShellCommand(item.expanded); isShell {
			if shellCmd == "" {
				m.transcript.addSystem(cli.ShellCommandUsage)
				next = m
			} else {
				next, cmd = m.startShell(item.expanded, shellCmd, exclude)
			}
		} else {
			m.transcript.addUser(item.expanded)
			m.remoteEcho("\n> " + item.expanded + "\n")
			next, cmd = m.startPrompt(item.expanded)
		}
		m = next.(Model)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	m.relayout()
	return m, tea.Batch(cmds...)
}

// queuedRows reports how many terminal rows the queued-input preview occupies
// so relayout and renderContent stay in sync.
func (m Model) queuedRows() int {
	n := len(m.queued)
	switch {
	case n == 0:
		return 0
	case n == 1:
		return 1
	case n == 2:
		return 3
	default:
		return 4
	}
}

// queuedPreviewLines renders a compact preview of queued follow-up inputs along
// with contextual action hints. Width truncation runs on plain text before
// styling so ANSI sequences are never sliced.
func (m Model) queuedPreviewLines(width int) []string {
	if len(m.queued) == 0 || width <= 0 {
		return nil
	}
	canRecall := m.input.Value() == "" && !m.menu.active && !m.fileMenu.active && !m.hasModalPicker() && !(m.running && m.subagents.active() > 0 && m.subagents.hasSelection())
	hint := "(queued)"
	if canRecall {
		hint = "(↑ edit)"
	}
	switch {
	case m.redirectQueued:
		hint = "(switching now…)"
	case m.rebuilding:
		if canRecall {
			hint = "(runs after rebuild · ↑ edit)"
		} else {
			hint = "(runs after rebuild)"
		}
	case m.shellRunning:
		if canRecall {
			hint = "(runs after shell · ↑ edit)"
		} else {
			hint = "(runs after shell)"
		}
	case m.picker.active:
		hint = "(runs after model selection)"
	case m.sessionPicker.active:
		hint = "(runs after session selection)"
	case m.running:
		switch {
		case m.menu.active:
			hint = "(Tab complete · Enter queue)"
		case m.fileMenu.active:
			hint = "(Tab/Enter select file · Enter queue)"
		case canRecall:
			hint = "(Tab interrupt & send · ↑ edit)"
		case m.subagents.active() > 0 && m.input.Value() == "" && m.subagents.hasSelection():
			hint = "(Tab interrupt & send · Esc panel)"
		default:
			hint = "(Tab interrupt & send · Enter queue)"
		}
	}

	if len(m.queued) == 1 {
		const prefix = "↳ Queued: "
		summary := singleLinePreview(m.queued[0].raw)
		if summary == "" {
			summary = singleLinePreview(m.queued[0].expanded)
		}
		suffix := "  " + hint
		avail := width - ui.Width(prefix) - ui.Width(suffix)
		if avail >= 12 {
			summary = TruncateToWidth(summary, avail)
		}
		line := TruncateToWidth(prefix+summary+suffix, width)
		return []string{m.theme.System.Render(line)}
	}

	lines := make([]string, 0, 4)
	header := TruncateToWidth(fmt.Sprintf("↳ Queued (%d)  %s", len(m.queued), hint), width)
	lines = append(lines, m.theme.System.Render(header))
	limit := 2
	if len(m.queued) < limit {
		limit = len(m.queued)
	}
	for i := 0; i < limit; i++ {
		summary := singleLinePreview(m.queued[i].raw)
		if summary == "" {
			summary = singleLinePreview(m.queued[i].expanded)
		}
		item := TruncateToWidth(fmt.Sprintf("  %d. %s", i+1, summary), width)
		lines = append(lines, m.theme.System.Render(item))
	}
	if len(m.queued) > 2 {
		more := TruncateToWidth(fmt.Sprintf("  … +%d more", len(m.queued)-2), width)
		lines = append(lines, m.theme.System.Render(more))
	}
	return lines
}

func singleLinePreview(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func (m *Model) handleSteer(text string) {
	var q *cli.Steering
	if m.session != nil && m.running {
		q = m.session.steering
	}
	msg := q.Submit(text)
	m.transcript.addSystem(msg)
	m.remoteEcho("\n" + msg + "\n")
	m.relayout()
}
