package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// predictionState tracks the async next-prompt prediction lifecycle. A result
// is prefilled into an empty composer only when its request generation is still
// current, and it is never auto-submitted.
type predictionState struct {
	enabled        bool
	historyEnabled bool
	seq            int
	prefill        string
}

func newPredictionState(enabled, historyEnabled bool) predictionState {
	return predictionState{enabled: enabled, historyEnabled: historyEnabled}
}

type predictionDoneMsg struct {
	text string
	err  error
	seq  int
}

func (m *Model) invalidatePrediction() {
	m.prediction.seq++
}

// clearPrefilledPrediction removes composer text only when the user has not
// edited the untouched prefilled prediction.
func (m *Model) clearPrefilledPrediction() {
	if m.prediction.prefill != "" && m.input.Value() == m.prediction.prefill {
		m.input.Clear()
		m.menu.refresh("", m.slash)
		m.relayout()
	}
	m.prediction.prefill = ""
}

func (m *Model) schedulePromptPrediction() tea.Cmd {
	if !m.prediction.enabled || m.running || m.quitting || m.session == nil || m.startPredictFn == nil {
		return nil
	}
	if m.session.work.Plan || goalActive(m) || len(m.session.agentCtx.Messages) == 0 || len(m.queued) > 0 {
		return nil
	}
	m.prediction.seq++
	seq := m.prediction.seq
	history := m.prediction.historyEnabled
	return m.startPredictFn(seq, history)
}

func goalActive(m *Model) bool {
	return m != nil && m.session != nil && m.session.work.State != nil &&
		m.session.work.State.Snapshot().Status == agenttool.GoalActive
}

func (m Model) handlePredictionDone(msg predictionDoneMsg) (tea.Model, tea.Cmd) {
	if msg.seq != m.prediction.seq || !m.prediction.enabled || msg.err != nil {
		return m, nil
	}
	text := strings.TrimSpace(msg.text)
	if text == "" || m.running || m.quitting || m.session == nil || m.input.Value() != "" || len(m.queued) > 0 {
		return m, nil
	}
	m.input.SetValue(text)
	m.prediction.prefill = text
	m.menu.refresh(m.input.Value(), m.slash)
	m.fileMenu.close()
	m.relayout()
	return m, nil
}
