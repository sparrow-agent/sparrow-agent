// This file implements the session-local reminder scheduler (issue #565,
// ported from dsh's "Schedule session-local reminders"): three model-invocable
// tools (schedule_create / schedule_list / schedule_delete) over an in-memory
// store bound to one session, plus the delivery seam that turns due reminders
// into follow-up user turns.
//
// It delegates storage, due-ness calculation, and strict time parsing to the
// public github.com/sparrow-agent/sparrow-agent/schedule package while keeping
// the existing tool names, JSON schemas, and reminder view methods compatible.
package agenttool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/schedule"
)

// minScheduleIntervalSeconds is the floor for a fixed-rate interval, matching
// dsh's schedule overlay: fine-grained timers belong to cron, not the agent.
const minScheduleIntervalSeconds = int(schedule.MinIntervalSeconds)

// ScheduleReminder is one session-local reminder. Exactly one of the one-shot
// (At) and repeating (Interval) shapes is set.
type ScheduleReminder struct {
	ID        string        `json:"id"`
	Prompt    string        `json:"prompt"`
	OneShot   bool          `json:"oneShot"`
	At        time.Time     `json:"at,omitempty"`              // UTC; one-shot only
	Interval  time.Duration `json:"intervalSeconds,omitempty"` // > 0 repeating only
	CreatedAt time.Time     `json:"createdAt"`                 // UTC
	LastFired time.Time     `json:"lastFired,omitempty"`       // UTC; zero = never
	Delivered bool          `json:"delivered"`                 // one-shot only
}

func reminderFromJob(j schedule.Job) ScheduleReminder {
	return ScheduleReminder{
		ID:        j.ID,
		Prompt:    j.Prompt,
		OneShot:   j.Kind == schedule.KindOneShot,
		At:        j.At,
		Interval:  j.IntervalDuration(),
		CreatedAt: j.CreatedAt,
		LastFired: j.LastFired,
		Delivered: j.Delivered,
	}
}

// Status computes the reminder's delivery status for schedule_list: scheduled
// (in the future), overdue (target passed, not yet delivered), delivered
// (one-shot fired), or repeating.
func (r ScheduleReminder) Status(now time.Time) string {
	switch {
	case r.OneShot && r.Delivered:
		return "delivered"
	case r.OneShot && !r.At.After(now):
		return "overdue"
	case !r.OneShot:
		return "repeating"
	default:
		return "scheduled"
	}
}

// NextFire returns the reminder's next fire instant (UTC), or the zero time
// when nothing will fire again (a delivered one-shot).
func (r ScheduleReminder) NextFire() time.Time {
	if r.OneShot {
		if r.Delivered {
			return time.Time{}
		}
		return r.At
	}
	base := r.LastFired
	if base.IsZero() {
		base = r.CreatedAt
	}
	return base.Add(r.Interval)
}

// ScheduleToolNames lists the built-in session-local reminder tool names.
var ScheduleToolNames = []string{"schedule_create", "schedule_list", "schedule_delete"}

// ScheduleChange describes a mutation to the session-local reminder store.
type ScheduleChange struct {
	Action       string // "created" | "deleted" | "claimed" | "cleared"
	ReminderID   string // set for "created" and "deleted"
	PendingCount int
	NextFireAt   time.Time // UTC; zero when no reminder is pending
}

// Schedule is the in-memory store of session-local reminders backed by
// schedule.MemoryStore. It is safe for concurrent use: the loop may check delivery
// while tools are running. Schedule writes force sequential batch execution.
type Schedule struct {
	// Now is the clock consulted for due-ness and creation stamps. It is a
	// field rather than a hidden func so tests can pin it (mirrors
	// TokenSource.Now); nil falls back to the wall clock.
	Now func() time.Time

	mu            sync.Mutex // serializes mutations with pendingSummary/hadAny/pendingNotify
	storeOnce     sync.Once
	store         *schedule.MemoryStore
	idleWakeup    atomic.Bool
	pendingNotify []ScheduleChange
	notifyRunning bool

	onChangeMu sync.RWMutex
	onChange   func(ScheduleChange)
}

// SetIdleWakeup records whether the hosting front-end drives idle reminder
// wakeup (affecting the description and result text shown to the model). A nil
// receiver is a safe no-op.
func (s *Schedule) SetIdleWakeup(enabled bool) {
	if s == nil {
		return
	}
	s.idleWakeup.Store(enabled)
}

// IdleWakeup reports whether the hosting front-end drives idle reminder wakeup.
// A nil receiver reports false.
func (s *Schedule) IdleWakeup() bool {
	if s == nil {
		return false
	}
	return s.idleWakeup.Load()
}

// SetOnChange registers a callback invoked outside all internal locks whenever
// reminders are created, deleted, claimed, or cleared. Notifications are
// delivered strictly in mutation order. Passing nil detaches the callback and
// drops any buffered notifications. A nil receiver is a safe no-op.
func (s *Schedule) SetOnChange(fn func(ScheduleChange)) {
	if s == nil {
		return
	}
	s.onChangeMu.Lock()
	s.onChange = fn
	s.onChangeMu.Unlock()
	if fn == nil {
		s.mu.Lock()
		s.pendingNotify = nil
		s.mu.Unlock()
	}
}

// Clock returns the current instant from the injected or wall clock. A nil
// receiver falls back to time.Now.
func (s *Schedule) Clock() time.Time {
	if s == nil {
		return time.Now()
	}
	return s.clock()
}

func (s *Schedule) hasOnChange() bool {
	s.onChangeMu.RLock()
	has := s.onChange != nil
	s.onChangeMu.RUnlock()
	return has
}

func (s *Schedule) enqueueChangeLocked(ch ScheduleChange) {
	if !s.hasOnChange() {
		return
	}
	s.pendingNotify = append(s.pendingNotify, ch)
}

// FlushNotifications delivers any buffered change notifications strictly in
// mutation order, outside s.mu and MemoryStore locks. Re-entrant mutations
// triggered by a callback are appended and drained by the active flusher so
// callbacks never deadlock. A nil receiver is a safe no-op.
func (s *Schedule) FlushNotifications() {
	if s == nil {
		return
	}
	for {
		s.mu.Lock()
		if s.notifyRunning || len(s.pendingNotify) == 0 {
			s.mu.Unlock()
			return
		}
		batch := s.pendingNotify
		s.pendingNotify = nil
		s.notifyRunning = true
		s.mu.Unlock()

		s.onChangeMu.RLock()
		fn := s.onChange
		s.onChangeMu.RUnlock()
		if fn != nil {
			for _, ch := range batch {
				fn(ch)
			}
		}

		s.mu.Lock()
		s.notifyRunning = false
		more := len(s.pendingNotify) > 0
		s.mu.Unlock()
		if !more {
			return
		}
	}
}

func (s *Schedule) pendingSummary() (time.Time, int) {
	if s == nil {
		return time.Time{}, 0
	}
	jobs := s.ensureStore().List()
	var next time.Time
	count := 0
	for _, j := range jobs {
		if !j.Enabled || j.NextFireAt.IsZero() {
			continue
		}
		count++
		if next.IsZero() || j.NextFireAt.Before(next) {
			next = j.NextFireAt
		}
	}
	return next, count
}

// NewSchedule builds an empty scheduler using the wall clock. Tests inject a
// fixed clock through the Now field.
func NewSchedule() *Schedule {
	s := &Schedule{Now: time.Now}
	s.ensureStore()
	return s
}

func (s *Schedule) ensureStore() *schedule.MemoryStore {
	s.storeOnce.Do(func() {
		st := schedule.NewMemoryStore()
		st.Now = func() time.Time { return s.clock() }
		s.store = st
	})
	return s.store
}

// clock returns the current instant from the injected or wall clock.
func (s *Schedule) clock() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Create adds a reminder. One-shot: at non-nil. Repeating: interval >= 300s.
// The prompt must be non-empty. Exactly one shape applies.
func (s *Schedule) Create(prompt string, at *time.Time, interval time.Duration) (*ScheduleReminder, error) {
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("prompt must be non-empty")
	}
	if at != nil && interval != 0 {
		return nil, fmt.Errorf("choose either an absolute at target or every_seconds, not both")
	}
	if at == nil && interval == 0 {
		return nil, fmt.Errorf("one of at or every_seconds is required")
	}
	if interval != 0 && interval < time.Duration(minScheduleIntervalSeconds)*time.Second {
		return nil, fmt.Errorf("every_seconds must be >= %d", minScheduleIntervalSeconds)
	}

	in := schedule.CreateJobInput{Prompt: prompt}
	if at != nil {
		t := at.UTC()
		in.Kind = schedule.KindOneShot
		in.At = &t
	} else {
		in.Kind = schedule.KindInterval
		in.IntervalSeconds = int64(interval / time.Second)
	}
	s.mu.Lock()
	j, err := s.ensureStore().Create(in)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	r := reminderFromJob(*j)
	next, count := s.pendingSummary()
	s.enqueueChangeLocked(ScheduleChange{
		Action:       "created",
		ReminderID:   r.ID,
		PendingCount: count,
		NextFireAt:   next,
	})
	s.mu.Unlock()
	s.FlushNotifications()
	return &r, nil
}

// Delete removes the reminder with the given id, reporting whether it existed.
func (s *Schedule) Delete(id string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	ok := s.ensureStore().Delete(id)
	if ok {
		next, count := s.pendingSummary()
		s.enqueueChangeLocked(ScheduleChange{
			Action:       "deleted",
			ReminderID:   id,
			PendingCount: count,
			NextFireAt:   next,
		})
	}
	s.mu.Unlock()
	if ok {
		s.FlushNotifications()
	}
	return ok
}

// ResetSilent drops all session-local reminders and queues a "cleared"
// notification (if any reminder existed) without flushing callbacks. Callers
// that hold an outer lock should call FlushNotifications after releasing it.
// Job IDs remain monotonic across resets. A nil schedule is a safe no-op
// returning false.
func (s *Schedule) ResetSilent() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	st := s.ensureStore()
	hadAny := len(st.List()) > 0
	st.Reset()
	if hadAny {
		s.enqueueChangeLocked(ScheduleChange{
			Action:       "cleared",
			PendingCount: 0,
		})
	}
	s.mu.Unlock()
	return hadAny
}

// Reset drops all session-local reminders while keeping job IDs monotonic so
// IDs are never reused across Reset. A nil schedule is a no-op.
func (s *Schedule) Reset() {
	if s.ResetSilent() {
		s.FlushNotifications()
	}
}

// List returns a snapshot of the reminders in creation order.
func (s *Schedule) List() []ScheduleReminder {
	jobs := s.ensureStore().List()
	out := make([]ScheduleReminder, len(jobs))
	for i, j := range jobs {
		out[i] = reminderFromJob(j)
	}
	return out
}

// FollowUpMessages implements the RunConfig.GetFollowUpMessages delivery seam:
// when the run is about to settle, every due reminder is returned as one normal
// user turn (in creation order) and marked delivered. A nil result means
// nothing is due (or the run context is already canceled), so reminders are
// never swallowed on an aborted run.
func (s *Schedule) FollowUpMessages(ctx context.Context, _ *agentcore.AgentContext) []agentcore.AgentMessage {
	if s == nil || (ctx != nil && ctx.Err() != nil) {
		return nil
	}
	s.mu.Lock()
	due := s.ensureStore().DrainDue(s.clock().UTC(), false)
	if len(due) == 0 {
		s.mu.Unlock()
		return nil
	}
	msgs := make([]agentcore.AgentMessage, len(due))
	for i, j := range due {
		msgs[i] = agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(j.Prompt)},
		}
	}
	next, count := s.pendingSummary()
	s.enqueueChangeLocked(ScheduleChange{
		Action:       "claimed",
		PendingCount: count,
		NextFireAt:   next,
	})
	s.mu.Unlock()
	s.FlushNotifications()
	return msgs
}

// NextFire returns the earliest next fire time (UTC) among pending reminders,
// or the zero time when no reminder is pending. It is read-only: it never
// consumes or advances reminders.
func (s *Schedule) NextFire() time.Time {
	next, _ := s.pendingSummary()
	return next
}

// ClaimDueSilent atomically claims every reminder due at or before now (falling
// back to s.Clock() when now is zero) and queues a "claimed" notification
// without flushing callbacks. Callers that hold an outer lock should call
// FlushNotifications after releasing it. It returns the claimed prompts in
// creation order along with the updated next fire instant and pending count.
// Returns nil prompts when nothing is due.
func (s *Schedule) ClaimDueSilent(now time.Time) (prompts []string, nextFire time.Time, pendingCount int) {
	if s == nil {
		return nil, time.Time{}, 0
	}
	if now.IsZero() {
		now = s.clock()
	}
	s.mu.Lock()
	jobs := s.ensureStore().DrainDue(now.UTC(), false)
	if len(jobs) == 0 {
		s.mu.Unlock()
		return nil, time.Time{}, 0
	}
	prompts = make([]string, len(jobs))
	for i, j := range jobs {
		prompts[i] = j.Prompt
	}
	nextFire, pendingCount = s.pendingSummary()
	s.enqueueChangeLocked(ScheduleChange{
		Action:       "claimed",
		PendingCount: pendingCount,
		NextFireAt:   nextFire,
	})
	s.mu.Unlock()
	return prompts, nextFire, pendingCount
}

// ClaimDue atomically claims every reminder due at or before now (marking
// one-shot reminders delivered and advancing interval reminders) and returns
// their prompts in creation order. Returns nil when nothing is due.
func (s *Schedule) ClaimDue(now time.Time) []string {
	prompts, _, _ := s.ClaimDueSilent(now)
	if len(prompts) > 0 {
		s.FlushNotifications()
	}
	return prompts
}

// textResult builds a success AgentToolResult carrying a single text block.
func textResult(msg string) agentcore.AgentToolResult {
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(msg)}}
}

// ScheduleFromTools returns the Schedule store backing the schedule_create
// tool in tools, or nil when the scheduler is not wired in (e.g. --no-tools).
// It mirrors MemoryStoreFromTools: front-ends extract the store from the
// assembled tool set to wire delivery, instead of threading it separately.
func ScheduleFromTools(tools []agentcore.AgentTool) *Schedule {
	for _, t := range tools {
		if ct, ok := t.(*scheduleCreateTool); ok {
			return ct.sched
		}
	}
	return nil
}

// ScheduleTools returns the three model-invocable schedule tools sharing s.
func ScheduleTools(s *Schedule) []agentcore.AgentTool {
	return []agentcore.AgentTool{
		&scheduleCreateTool{sched: s},
		&scheduleListTool{sched: s},
		&scheduleDeleteTool{sched: s},
	}
}

type scheduleCreateTool struct{ sched *Schedule }

func (t *scheduleCreateTool) Name() string { return "schedule_create" }

func (t *scheduleCreateTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

func (t *scheduleCreateTool) Description() string {
	if t.sched.IdleWakeup() {
		return "Create a session-local reminder (not persisted) using `at`, `date`+`time`+`time_zone`, or `every_seconds` (>=300). Fires automatically when the session is idle at the due time (or at turn settle if due during a run); does not survive session close or process exit."
	}
	return "Create a session-local reminder (not persisted) using `at`, `date`+`time`+`time_zone`, or `every_seconds` (>=300). NOTE: this host does not automatically wake up while idle; reminders only fire if due before the current active run finishes, and do not survive session close or process exit. Do not promise automatic follow-up after ending your turn."
}

func (t *scheduleCreateTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "prompt": {"type": "string", "description": "Reminder text."},
    "at": {"type": "string", "description": "RFC 3339 instant with Z/offset."},
    "date": {"type": "string", "description": "YYYY-MM-DD (with time+time_zone)."},
    "time": {"type": "string", "description": "HH:MM:SS (with date+time_zone)."},
    "time_zone": {"type": "string", "description": "UTC or IANA zone."},
    "every_seconds": {"type": "integer", "description": "Interval seconds (>=300)."}
  },
  "required": ["prompt"]
}`)
}

// scheduleCreateArgs is the decoded argument shape for schedule_create.
type scheduleCreateArgs struct {
	Prompt       string `json:"prompt"`
	At           string `json:"at"`
	Date         string `json:"date"`
	Time         string `json:"time"`
	TimeZone     string `json:"time_zone"`
	EverySeconds int    `json:"every_seconds"`
}

func (t *scheduleCreateTool) Execute(_ context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	if t.sched == nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("scheduler unavailable")
	}
	var a scheduleCreateArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("invalid arguments: %w", err)
	}
	at, interval, err := parseScheduleTarget(a.At, a.Date, a.Time, a.TimeZone, a.EverySeconds)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	r, err := t.sched.Create(a.Prompt, at, interval)
	if err != nil {
		return agentcore.AgentToolResult{}, err
	}
	var body string
	scope := "session-local"
	if !t.sched.IdleWakeup() {
		scope = "session-local, active-run only; no idle wakeup"
	}
	if r.OneShot {
		body = fmt.Sprintf("scheduled %s (%s): fires at %s", r.ID, scope, r.At.Format(time.RFC3339))
	} else {
		body = fmt.Sprintf("scheduled %s (%s): fires every %s starting %s", r.ID, scope, r.Interval, r.NextFire().Format(time.RFC3339))
	}
	return textResult(body), nil
}

type scheduleListTool struct{ sched *Schedule }

func (t *scheduleListTool) Name() string { return "schedule_list" }

func (t *scheduleListTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}

func (t *scheduleListTool) Description() string {
	return "List this session's non-persistent reminders."
}

func (t *scheduleListTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}

func (t *scheduleListTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	if t.sched == nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("scheduler unavailable")
	}
	reminders := t.sched.List()
	if len(reminders) == 0 {
		return textResult("no session-local reminders"), nil
	}
	now := t.sched.clock()
	var b strings.Builder
	for _, r := range reminders {
		fmt.Fprintf(&b, "%s  %s  %s  next %s  prompt: %s\n",
			r.ID, r.Status(now), r.describeCadence(), r.NextFire().Format(time.RFC3339), r.Prompt)
	}
	return textResult(b.String()), nil
}

type scheduleDeleteTool struct{ sched *Schedule }

func (t *scheduleDeleteTool) Name() string { return "schedule_delete" }

func (t *scheduleDeleteTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

func (t *scheduleDeleteTool) Description() string {
	return "Delete a session-local reminder by id."
}

func (t *scheduleDeleteTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {"id": {"type": "string", "description": "Reminder id."}},
  "required": ["id"]
}`)
}

func (t *scheduleDeleteTool) Execute(_ context.Context, _ string, args json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	if t.sched == nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("scheduler unavailable")
	}
	var a struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return agentcore.AgentToolResult{}, fmt.Errorf("invalid arguments: %w", err)
	}
	if !t.sched.Delete(a.ID) {
		return agentcore.AgentToolResult{}, fmt.Errorf("unknown reminder id %q", a.ID)
	}
	return textResult(fmt.Sprintf("deleted %s (session-local)", a.ID)), nil
}

// describeCadence renders the one-shot/repeating shape for list output.
func (r ScheduleReminder) describeCadence() string {
	if r.OneShot {
		return "one-shot"
	}
	return "every " + r.Interval.String()
}

// parseScheduleTarget validates and normalizes the create arguments into
// exactly one schedule shape, delegating time parsing to the public schedule
// package.
func parseScheduleTarget(at, date, timeStr, zone string, everySeconds int) (*time.Time, time.Duration, error) {
	hasAt := strings.TrimSpace(at) != ""
	hasTriple := date != "" || timeStr != "" || zone != ""
	hasInterval := everySeconds != 0

	switch {
	case hasAt && hasTriple || hasAt && hasInterval || hasTriple && hasInterval:
		return nil, 0, fmt.Errorf("choose exactly one of at, date+time+time_zone, or every_seconds")
	case hasTriple && (date == "" || timeStr == "" || zone == ""):
		return nil, 0, fmt.Errorf("date, time, and time_zone must be provided together")
	case !hasAt && !hasTriple && !hasInterval:
		return nil, 0, fmt.Errorf("one of at, date+time+time_zone, or every_seconds is required")
	}

	if hasInterval {
		if everySeconds < 0 {
			return nil, 0, fmt.Errorf("every_seconds must be positive")
		}
		if everySeconds < minScheduleIntervalSeconds {
			return nil, 0, fmt.Errorf("every_seconds must be >= %d", minScheduleIntervalSeconds)
		}
		return nil, time.Duration(everySeconds) * time.Second, nil
	}

	if hasAt {
		t, err := schedule.ParseRFC3339(at)
		if err != nil {
			return nil, 0, err
		}
		return &t, 0, nil
	}

	t, err := schedule.ParseTargetTime(date, timeStr, zone)
	if err != nil {
		return nil, 0, err
	}
	return &t, 0, nil
}
