package tui

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
)

const maxShellPreviewBytes = 256 * 1024

func (m Model) startShell(rawLine, command string, exclude bool) (tea.Model, tea.Cmd) {
	if m.session != nil && m.session.work.Plan {
		m.transcript.addSystem("shell disabled in read-only plan mode")
		m.relayout()
		return m, nil
	}
	m.shellSeq++
	id := fmt.Sprintf("shell-%d", m.shellSeq)
	name := "!"
	if exclude {
		name = "!!"
	}

	m.transcript.addUser(rawLine)
	m.remoteEcho("\n> " + rawLine + "\n")

	card := &toolCard{
		id:       id,
		name:     name,
		input:    map[string]any{"command": command},
		state:    cardRunning,
		expanded: true,
	}
	m.transcript.addToolCard(card)
	m.lastToolCard = card
	m.shellCard = card
	m.shellOutput = ""

	exit, stop := context.WithCancel(context.Background())
	m.shellExit = stop
	ctx, cancel := context.WithCancel(exit)
	m.shellCancel = cancel

	ch := newEventChan()
	runFn := m.shellRunFn
	cwd := m.cwd
	go func() {
		defer cancel()
		defer stop()
		if runFn != nil {
			runFn(ctx, cwd, command, exclude, ch)
			return
		}
		res := agenttool.RunShellCommand(ctx, cwd, "", command, 0, func(chunk string) {
			select {
			case ch <- shellChunkMsg{id: id, chunk: chunk}:
			case <-ctx.Done():
			}
		})
		select {
		case ch <- shellDoneMsg{id: id, res: res, exclude: exclude}:
		case <-exit.Done():
		}
	}()

	m.invalidateScheduleTimer()
	m.runCh = ch
	m.running = true
	m.shellRunning = true
	m.spinner.begin(m.now(), "")
	m.spinner.pin("Running shell command")
	m.relayout()
	return m, tea.Batch(waitForEvent(ch), m.tickSpinner())
}

func (m Model) handleShellChunk(msg shellChunkMsg) (tea.Model, tea.Cmd) {
	if msg.chunk != "" {
		m.shellOutput += msg.chunk
		if len(m.shellOutput) > maxShellPreviewBytes {
			cut := len(m.shellOutput) - maxShellPreviewBytes
			for cut < len(m.shellOutput) && !utf8.RuneStart(m.shellOutput[cut]) {
				cut++
			}
			m.shellOutput = m.shellOutput[cut:]
		}
		if m.shellCard != nil && (msg.id == "" || m.shellCard.id == msg.id) {
			m.shellCard.response = parseToolResultFor(m.shellCard.name, m.shellOutput)
			m.transcript.reflow()
		}
	}
	return m, m.pumpNext()
}

func (m Model) handleShellDone(msg shellDoneMsg) (tea.Model, tea.Cmd) {
	m.running = false
	m.shellRunning = false
	m.runCh = nil
	m.shellCancel = nil
	m.shellExit = nil
	m.spinner.unpin()
	m.spinner.stop()
	m.fileIndexLoaded = false
	m.absDirCache = nil

	if m.shellCard != nil && (msg.id == "" || m.shellCard.id == msg.id) {
		if msg.res.ExitCode == 0 && !msg.res.Canceled && !msg.res.TimedOut && msg.res.Err == nil {
			m.shellCard.state = cardSuccess
		} else {
			m.shellCard.state = cardWarn
		}
		m.shellCard.response = parseToolResultFor(m.shellCard.name, formatShellCardResult(msg.res, msg.exclude))
		m.transcript.reflow()
	}
	m.shellCard = nil
	m.shellOutput = ""

	if !msg.exclude && m.session != nil {
		m.session.agentCtx.Messages = append(m.session.agentCtx.Messages, cli.ShellContextUserMessage(msg.res))
		if err := m.session.persist(); err != nil {
			m.transcript.addSystem("Session save failed: " + err.Error())
		}
	}

	focus := m.input.Focus()
	if len(m.queued) > 0 && !m.quitting && !m.quitArmed && !msg.res.Canceled {
		next, qCmd := m.dispatchQueued()
		return next, tea.Batch(focus, fetchGitCmd(m.cwd), qCmd)
	}
	if len(m.queued) > 0 && !m.quitting {
		m.restoreQueuedToComposer(m.queued)
		m.queued = nil
	}
	m.relayout()
	return m, tea.Batch(focus, fetchGitCmd(m.cwd))
}

func formatShellCardResult(res agenttool.ShellCommandResult, exclude bool) string {
	out := strings.TrimRight(res.Output, "\r\n")
	if out == "" {
		if res.Err != nil && !res.Canceled && !res.TimedOut && res.ExitCode < 0 {
			out = res.Err.Error()
		} else {
			out = "(no output)"
		}
	}

	var tags []string
	switch {
	case res.Canceled:
		tags = append(tags, "[canceled]")
	case res.TimedOut:
		tags = append(tags, "[timed out]")
	case res.ExitCode > 0:
		tags = append(tags, fmt.Sprintf("[exit code %d]", res.ExitCode))
	}
	if exclude {
		tags = append(tags, "(excluded from context)")
	}
	if len(tags) > 0 {
		out += "\n" + strings.Join(tags, " ")
	}
	return out
}
