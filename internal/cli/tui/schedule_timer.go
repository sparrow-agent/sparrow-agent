package tui

import (
	"time"

	tea "charm.land/bubbletea/v2"
)

// scheduleRetryInterval is how soon to re-check when an idle reminder timer
// fires while a modal overlay or quit confirmation is on screen.
const scheduleRetryInterval = 2 * time.Second

// scheduleTimerState owns the session-local reminder idle timer generation so
// superseded or pre-reset ticks are ignored.
type scheduleTimerState struct {
	seq int
}

// scheduleTickMsg fires at the next scheduled reminder time (or a short retry
// when a modal overlay is blocking delivery).
type scheduleTickMsg struct {
	seq int
}

// invalidateScheduleTimer drops any pending reminder tick (e.g. when a run
// starts or the session is cleared/switched).
func (m *Model) invalidateScheduleTimer() {
	m.scheduleTimer.seq++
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
	if m.hasModalPicker() || m.btw.active || m.quitArmed {
		return m, m.armScheduleRetryTimer()
	}
	if prompts := m.session.schedule.ClaimDue(m.now()); len(prompts) > 0 {
		// Route through m.queued so multiple due reminders (and any user-queued
		// items) execute sequentially as full runs with hooks and persistence.
		for _, p := range prompts {
			m.queued = append(m.queued, queuedInput{raw: p, expanded: p, reminder: true})
		}
	}
	next, cmd := m.dispatchQueued()
	return withScheduleTimer(next, cmd)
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
