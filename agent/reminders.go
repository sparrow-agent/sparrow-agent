package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// SessionReminderMode controls how session-local reminders (schedule_create,
// schedule_list, schedule_delete) behave on an embedded Session.
type SessionReminderMode int

const (
	// SessionRemindersActiveRunOnly is the default SDK mode: the built-in
	// schedule_* tools remain available for backward compatibility, but
	// Session never spawns background model calls while idle and
	// schedule_create informs the model that reminders only fire if due
	// before the current active run finishes.
	SessionRemindersActiveRunOnly SessionReminderMode = iota

	// SessionRemindersHostWakeup declares that the embedding host drives
	// idle reminder wakeup using Session.NextReminderFire,
	// Session.ClaimDueReminders, and ReminderUpdateEvent. Session still
	// makes no hidden background model calls, but schedule_create informs
	// the model that idle reminders will fire automatically while the
	// session stays open.
	SessionRemindersHostWakeup

	// SessionRemindersDisabled structurally removes schedule_create,
	// schedule_list, and schedule_delete from the session's tool set and
	// leaves the in-memory reminder scheduler unwired. Recommended for
	// one-shot, batch, or external-scheduler (schedule.Runner) hosts.
	SessionRemindersDisabled
)

func validateSessionReminderMode(mode SessionReminderMode) error {
	switch mode {
	case SessionRemindersActiveRunOnly, SessionRemindersHostWakeup, SessionRemindersDisabled:
		return nil
	default:
		return fmt.Errorf("agent: unknown SessionReminderMode (%d)", mode)
	}
}

func mergeDisallowedTools(existing []string, extra ...string) []string {
	seen := make(map[string]bool, len(existing)+len(extra))
	out := make([]string, 0, len(existing)+len(extra))
	for _, raw := range existing {
		for _, part := range strings.Split(raw, ",") {
			norm := strings.ToLower(strings.TrimSpace(part))
			if norm == "" || seen[norm] {
				continue
			}
			seen[norm] = true
			out = append(out, strings.TrimSpace(part))
		}
	}
	for _, raw := range extra {
		norm := strings.ToLower(strings.TrimSpace(raw))
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, strings.TrimSpace(raw))
	}
	return out
}

func (s *Session) wireSchedule(mode SessionReminderMode) {
	if s.env.Schedule == nil {
		return
	}
	s.env.Schedule.SetIdleWakeup(mode == SessionRemindersHostWakeup)
	s.env.Schedule.SetOnChange(func(ch agenttool.ScheduleChange) {
		s.emitEvent(ReminderUpdateEvent{
			Action:       ch.Action,
			ReminderID:   ch.ReminderID,
			PendingCount: ch.PendingCount,
			NextFireAt:   ch.NextFireAt,
		})
	})
}

// NextReminderFire returns the earliest pending session-local reminder fire
// instant (UTC), or the zero time when no reminder is pending, reminders are
// disabled, or the session is closing/closed. It is read-only and safe to call
// concurrently from timer loops or idle-session reapers.
func (s *Session) NextReminderFire() time.Time {
	s.stateMu.Lock()
	if s.state == stateClosed || s.closing || s.env.Schedule == nil {
		s.stateMu.Unlock()
		return time.Time{}
	}
	sched := s.env.Schedule
	s.stateMu.Unlock()
	return sched.NextFire()
}

// ClaimDueReminders atomically claims every session-local reminder due at or
// before now (falling back to the scheduler's clock when now is zero) and
// returns their plain-text prompts in creation order.
//
// While a run or idle operation is active (or when closing/closed), it returns
// nil without consuming reminders so active runs retain exclusive delivery via
// GetFollowUpMessages. Emits [ReminderUpdateEvent] with action "claimed" when
// one or more reminders are claimed.
//
// Because ClaimDueReminders releases Session's lock before returning, it does
// not reserve the session for the subsequent [Session.Prompt], [Session.Stream],
// or [Session.StreamEvents] call. Hosts that start runs from multiple
// goroutines must serialize run initiation with ClaimDueReminders, or hold the
// returned prompts in a host-owned pending reminder queue (separate from user
// drafts/queues) and retry after [AgentSettledEvent] if starting the run
// returns [ErrSessionBusy].
//
// Security: claimed strings come from model-supplied tool arguments, not user
// input. Hosts should pass them directly to [Session.Prompt], [Session.Stream],
// or [Session.StreamEvents] without expanding @path/@image: references, slash
// commands, or shell escapes, and keep pending reminders separate from editable
// user drafts/queues.
func (s *Session) ClaimDueReminders(now time.Time) []string {
	s.stateMu.Lock()
	if s.state != stateIdle || s.opBusy || s.closing || s.env.Schedule == nil {
		s.stateMu.Unlock()
		return nil
	}
	sched := s.env.Schedule
	due, _, _ := sched.ClaimDueSilent(now)
	s.stateMu.Unlock()
	if len(due) > 0 {
		sched.FlushNotifications()
	}
	return due
}

// ResetReminders clears all session-local reminders without modifying the
// conversation history. Safe to call concurrently; a no-op when reminders are
// disabled, already empty, or the session is closing/closed. Emits
// [ReminderUpdateEvent] with action "cleared" if any reminder existed.
func (s *Session) ResetReminders() {
	s.stateMu.Lock()
	if s.state == stateClosed || s.closing || s.env.Schedule == nil {
		s.stateMu.Unlock()
		return
	}
	sched := s.env.Schedule
	cleared := sched.ResetSilent()
	s.stateMu.Unlock()
	if cleared {
		sched.FlushNotifications()
	}
}
