package tui

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// scheduleRetryInterval is how soon to re-check when an idle reminder timer
// fires while a modal overlay, quit confirmation, user draft, completion menu,
// or user-queued input is blocking delivery.
const scheduleRetryInterval = 2 * time.Second

// scheduleTimerState owns the session-local reminder idle timer generation and
// any already-claimed reminders waiting to run one at a time. Keeping pending
// reminders separate from m.queued ensures errors, Esc interrupts, Ctrl+C, or
// Up-arrow recall never push system reminders into the user's composer.
type scheduleTimerState struct {
	seq     int
	pending []string
}

// scheduleTickMsg fires at the next scheduled reminder time (or a short retry
// when the UI is not cleanly idle).
type scheduleTickMsg struct {
	seq int
}

// invalidateScheduleTimer drops any pending reminder tick (e.g. when a run or
// background task starts) while preserving already-claimed pending reminders.
func (m *Model) invalidateScheduleTimer() {
	m.scheduleTimer.seq++
}

// resetScheduleTimer invalidates any pending tick and drops unclaimed-to-UI
// reminders when switching or clearing sessions.
func (m *Model) resetScheduleTimer() {
	m.scheduleTimer.seq++
	m.scheduleTimer.pending = nil
}

func (m Model) canFireIdleReminder() bool {
	if m.hasModalPicker() || m.btw.active || m.quitArmed {
		return false
	}
	if m.menu.active || m.fileMenu.active {
		return false
	}
	if strings.TrimSpace(m.input.Value()) != "" || len(m.pastes) > 0 || len(m.images) > 0 {
		return false
	}
	if len(m.queued) > 0 {
		return false
	}
	return true
}

// armScheduleTimer arms a one-shot tick at the next pending reminder. It only
// arms while the session is idle; busy runs and active follow-up seams own
// delivery until they return to idle and re-arm via withScheduleTimer.
func (m *Model) armScheduleTimer() tea.Cmd {
	m.scheduleTimer.seq++
	seq := m.scheduleTimer.seq
	if m.running || m.quitting || m.session == nil || m.session.schedule == nil {
		return nil
	}
	if len(m.scheduleTimer.pending) > 0 {
		return tea.Tick(0, func(time.Time) tea.Msg {
			return scheduleTickMsg{seq: seq}
		})
	}
	next := m.session.schedule.NextFire()
	if next.IsZero() {
		return nil
	}
	delay := next.Sub(m.now())
	if delay < 0 {
		delay = 0
	}
	return tea.Tick(delay, func(time.Time) tea.Msg {
		return scheduleTickMsg{seq: seq}
	})
}

// armScheduleRetryTimer re-arms a short retry without claiming reminders.
func (m *Model) armScheduleRetryTimer() tea.Cmd {
	m.scheduleTimer.seq++
	seq := m.scheduleTimer.seq
	return tea.Tick(scheduleRetryInterval, func(time.Time) tea.Msg {
		return scheduleTickMsg{seq: seq}
	})
}

func (m Model) handleScheduleTick(msg scheduleTickMsg) (tea.Model, tea.Cmd) {
	if msg.seq != m.scheduleTimer.seq || m.session == nil || m.session.schedule == nil {
		return m, nil
	}
	if m.running || m.quitting {
		// Run completion handlers re-arm the timer when returning to idle.
		return m, nil
	}
	if !m.canFireIdleReminder() {
		return m, m.armScheduleRetryTimer()
	}
	if prompts := m.session.schedule.ClaimDue(m.now()); len(prompts) > 0 {
		m.scheduleTimer.pending = append(m.scheduleTimer.pending, prompts...)
	}
	if len(m.scheduleTimer.pending) > 0 {
		prompt := m.scheduleTimer.pending[0]
		m.scheduleTimer.pending = m.scheduleTimer.pending[1:]
		m.transcript.addUser(prompt)
		m.remoteEcho("\n> " + prompt + "\n")
		next, cmd := m.startReminderPrompt(prompt)
		return withScheduleTimer(next, cmd)
	}
	return withScheduleTimer(m, nil)
}

// withScheduleTimer wraps a model update result to (re)arm the reminder timer
// when the returned model is idle. It is safe on every return from run/compact/
// rebuild/shell/dream completion handlers, including ones that immediately
// dispatch queued work and start another run.
func withScheduleTimer(next tea.Model, cmd tea.Cmd) (tea.Model, tea.Cmd) {
	m, ok := next.(Model)
	if !ok {
		return next, cmd
	}
	tick := m.armScheduleTimer()
	if tick == nil {
		return m, cmd
	}
	return m, tea.Batch(cmd, tick)
}
