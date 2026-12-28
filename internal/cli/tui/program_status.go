package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/programstatus"
)

// statusCmd encodes an OSC 7501 report as a Bubble Tea raw-output command. It
// is nil when status reporting is disabled (tests or non-terminal output).
func (m Model) statusCmd(rep programstatus.Report) tea.Cmd {
	if !m.statusEnabled {
		return nil
	}
	seq := programstatus.Sequence(rep)
	if seq == "" {
		return nil
	}
	return tea.Raw(seq)
}

func (m Model) workingStatus(msg string) tea.Cmd {
	return m.statusCmd(programstatus.Root(programstatus.StateWorking, msg))
}

func (m Model) runEndReport(err error) programstatus.Report {
	switch {
	case m.runInterrupted:
		return programstatus.Root(programstatus.StateIdle, "Interrupted")
	case err != nil:
		return programstatus.Root(programstatus.StateError, err.Error())
	default:
		return programstatus.Root(programstatus.StateDone, "Done")
	}
}

// quitWithStatusClear clears the terminal OSC 7501 record before quitting when
// status reporting is active, and otherwise returns plain tea.Quit.
func (m Model) quitWithStatusClear() tea.Cmd {
	clear := m.statusCmd(programstatus.Root(programstatus.StateClear, ""))
	if clear == nil {
		return tea.Quit
	}
	return tea.Sequence(clear, tea.Quit)
}

func (m Model) cleanupStaleStatusLineMirror(oldSessionID string) {
	if !m.statusLine.mirrorTranscript || oldSessionID == "" {
		return
	}
	if m.session != nil && m.session.header.ID == oldSessionID {
		return
	}
	root := statusLineMirrorRoot()
	path := mirrorSessionPath(root, oldSessionID)
	if path == "" {
		return
	}
	statusLineMirror{root: root, path: path, sessionID: oldSessionID}.remove()
}

func (m Model) cleanupCurrentStatusLineMirror() {
	if !m.statusLine.mirrorTranscript || m.session == nil {
		return
	}
	root := statusLineMirrorRoot()
	path := mirrorSessionPath(root, m.session.header.ID)
	if path == "" {
		return
	}
	statusLineMirror{root: root, path: path, sessionID: m.session.header.ID}.remove()
}
