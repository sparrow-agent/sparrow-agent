package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// EventType is the stable discriminant for structured Session events.
type EventType string

const (
	// v1 events (preserved with additive TurnID/MessageID fields)
	EventMessageDelta        EventType = "message_delta"
	EventMessageEnd          EventType = "message_end"
	EventThinkingDelta       EventType = "thinking_delta"
	EventToolExecutionStart  EventType = "tool_execution_start"
	EventToolExecutionUpdate EventType = "tool_execution_update"
	EventToolExecutionEnd    EventType = "tool_execution_end"
	EventUsage               EventType = "usage"

	// v2 events
	EventAgentStart               EventType = "agent_start"
	EventAgentEnd                 EventType = "agent_end"
	EventAgentSettled             EventType = "agent_settled"
	EventQueueUpdate              EventType = "queue_update"
	EventApprovalRequired         EventType = "approval_required"
	EventApprovalResolved         EventType = "approval_resolved"
	EventCompactionStart          EventType = "compaction_start"
	EventCompactionEnd            EventType = "compaction_end"
	EventSubagentUpdate           EventType = "subagent_update"
	EventReminderUpdate           EventType = "reminder_update"
	EventCollaborationModeChanged EventType = "collaboration_mode_changed"
	EventPlanDraftUpdated         EventType = "plan_draft_updated"
	EventGoalStateChanged         EventType = "goal_state_changed"
	EventModelConfigChanged       EventType = "model_config_changed"
	EventUserInputRequest         EventType = "user_input_request"
	EventUserInputResolved        EventType = "user_input_resolved"
	EventError                    EventType = "error"
)

// Event is the sealed interface implemented by the public structured event
// types emitted by StreamEvents, StreamContent, and Subscribe.
type Event interface {
	EventType() EventType
	isEvent()
}

// MessageDeltaEvent carries only newly appended assistant text. Deltas are
// best-effort appends: if a provider replaces already-streamed text, the
// replacement is re-emitted in full as a new delta, so concatenating deltas
// can repeat text. Treat [MessageEndEvent.Text] as authoritative for the
// complete message text.
type MessageDeltaEvent struct {
	TurnID    string `json:"turnId,omitempty"`
	MessageID string `json:"messageId,omitempty"`
	Text      string `json:"text"`
}

// MessageEndEvent carries the complete text of one finished assistant message.
type MessageEndEvent struct {
	TurnID    string `json:"turnId,omitempty"`
	MessageID string `json:"messageId,omitempty"`
	Text      string `json:"text"`
}

// ThinkingDeltaEvent carries only newly appended assistant reasoning text.
type ThinkingDeltaEvent struct {
	TurnID    string `json:"turnId,omitempty"`
	MessageID string `json:"messageId,omitempty"`
	Text      string `json:"text"`
}

// ToolExecutionStartEvent is emitted immediately before a tool invocation.
type ToolExecutionStartEvent struct {
	TurnID     string          `json:"turnId,omitempty"`
	MessageID  string          `json:"messageId,omitempty"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Arguments  json.RawMessage `json:"arguments"`
}

// ToolExecutionUpdateEvent carries a partial tool result published while a
// tool runs.
type ToolExecutionUpdateEvent struct {
	TurnID     string     `json:"turnId,omitempty"`
	MessageID  string     `json:"messageId,omitempty"`
	ToolCallID string     `json:"toolCallId"`
	ToolName   string     `json:"toolName"`
	Result     ToolResult `json:"result"`
}

// ToolExecutionEndEvent carries the final tool result and its error status.
type ToolExecutionEndEvent struct {
	TurnID     string     `json:"turnId,omitempty"`
	MessageID  string     `json:"messageId,omitempty"`
	ToolCallID string     `json:"toolCallId"`
	ToolName   string     `json:"toolName"`
	Result     ToolResult `json:"result"`
	IsError    bool       `json:"isError"`
}

// Usage is provider-reported token and cost accounting for one assistant
// message or run.
type Usage struct {
	InputTokens         int     `json:"inputTokens"`
	OutputTokens        int     `json:"outputTokens"`
	CacheReadTokens     int     `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens    int     `json:"cacheWriteTokens,omitempty"`
	EstimatedCostUSD    float64 `json:"estimatedCostUsd,omitempty"`
	ContextUsedTokens   int     `json:"contextUsedTokens,omitempty"`
	ContextWindowTokens int     `json:"contextWindowTokens,omitempty"`
}

// UsageEvent carries token accounting for one completed assistant message or
// non-message usage record.
type UsageEvent struct {
	TurnID    string `json:"turnId,omitempty"`
	MessageID string `json:"messageId,omitempty"`
	Source    string `json:"source,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
	Usage     Usage  `json:"usage"`
}

// AgentStartEvent signals the start of an agent loop run.
type AgentStartEvent struct {
	SessionID string `json:"sessionId,omitempty"`
}

// AgentEndEvent signals the end of the inner agent loop run.
type AgentEndEvent struct {
	TurnCount int    `json:"turnCount"`
	Reason    string `json:"reason"` // "completed" | "aborted" | "error"
}

// AgentSettledEvent is guaranteed to be emitted exactly once at the end of a
// run after repair, persistence, queue cleanup, and return to idle state.
type AgentSettledEvent struct {
	TurnCount int    `json:"turnCount"`
	Reason    string `json:"reason"` // "completed" | "aborted" | "error"
	Error     string `json:"error,omitempty"`
	FinalText string `json:"finalText,omitempty"`
	Usage     Usage  `json:"usage"`
}

// QueueUpdateEvent reports changes to the steer or follow-up message queues.
type QueueUpdateEvent struct {
	Kind          string `json:"kind"`   // "steer" | "follow_up"
	Action        string `json:"action"` // "enqueued" | "dequeued" | "cleared"
	SteerCount    int    `json:"steerCount"`
	FollowUpCount int    `json:"followUpCount"`
}

// ApprovalRequiredEvent signals that a gated tool call is waiting on approval.
type ApprovalRequiredEvent struct {
	ApprovalID string          `json:"approvalId"`
	TurnID     string          `json:"turnId,omitempty"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Summary    string          `json:"summary"`
	Arguments  json.RawMessage `json:"arguments"`
	WorkingDir string          `json:"workingDir"`
}

// ApprovalResolvedEvent reports the outcome of a tool approval decision.
type ApprovalResolvedEvent struct {
	ApprovalID string        `json:"approvalId"`
	TurnID     string        `json:"turnId,omitempty"`
	ToolCallID string        `json:"toolCallId"`
	ToolName   string        `json:"toolName"`
	Allowed    bool          `json:"allowed"`
	Scope      ApprovalScope `json:"scope,omitempty"`
	Reason     string        `json:"reason,omitempty"`
}

// CompactionStartEvent signals that context compaction has started.
type CompactionStartEvent struct {
	Reason       string `json:"reason"` // "manual" | "threshold" | "overflow"
	TokensBefore int    `json:"tokensBefore"`
}

// CompactionEndEvent reports the outcome of a context compaction pass.
type CompactionEndEvent struct {
	Reason          string `json:"reason"`
	TokensBefore    int    `json:"tokensBefore"`
	TokensAfter     int    `json:"tokensAfter"`
	SummarizedCount int    `json:"summarizedCount"`
	KeptCount       int    `json:"keptCount"`
	ErrorMessage    string `json:"errorMessage,omitempty"`
}

// SubagentUpdateEvent carries progress reported by a dispatched sub-agent.
type SubagentUpdateEvent struct {
	TurnID      string `json:"turnId,omitempty"`
	ToolCallID  string `json:"toolCallId"`
	Description string `json:"description,omitempty"`
	Model       string `json:"model,omitempty"`
	Activity    string `json:"activity"`
	Tokens      int    `json:"tokens,omitempty"`
	Done        bool   `json:"done,omitempty"`
}

// ReminderUpdateEvent reports changes to the session's in-memory reminders
// (via schedule_create, schedule_delete, busy follow-up delivery,
// ClaimDueReminders, Reset, or ResetReminders). Hosts driving idle reminder
// wakeup can subscribe to reschedule their timer immediately without polling.
type ReminderUpdateEvent struct {
	Action       string    `json:"action"` // "created" | "deleted" | "claimed" | "cleared"
	ReminderID   string    `json:"reminderId,omitempty"`
	PendingCount int       `json:"pendingCount"`
	NextFireAt   time.Time `json:"nextFireAt,omitzero"`
}

// CollaborationModeChangedEvent reports a transition between collaboration
// modes (e.g. default <-> plan).
type CollaborationModeChangedEvent struct {
	Old CollaborationMode `json:"old"`
	New CollaborationMode `json:"new"`
}

// PlanDraftUpdatedEvent reports an update to the session's plan draft or its
// stale flag after a Plan mode run finishes.
type PlanDraftUpdatedEvent struct {
	Draft      string `json:"draft"`
	Stale      bool   `json:"stale"`
	ToolCallID string `json:"toolCallId,omitempty"`
}

// GoalStateChangedEvent reports a transition or counter update in the
// session's autonomous goal state.
type GoalStateChangedEvent struct {
	State GoalState `json:"state"`
}

// ModelConfigChangedEvent reports an effective runtime model or thinking-level
// change (such as automatic Plan/Exec profile transitions).
type ModelConfigChangedEvent struct {
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model"`
	ThinkingLevel string `json:"thinkingLevel"`
	Reason        string `json:"reason,omitempty"`
}

// UserInputRequestEvent is emitted when ask_user waits for a host response via
// [Session.RespondUserInput] or [Session.CancelUserInput]. It is not emitted
// when [WithUserInputHandler] handles requests directly.
type UserInputRequestEvent struct {
	RequestID  string              `json:"requestId"`
	TurnID     string              `json:"turnId,omitempty"`
	ToolCallID string              `json:"toolCallId"`
	Questions  []UserInputQuestion `json:"questions"`
}

// UserInputResolvedEvent reports the outcome of an event-driven ask_user prompt.
type UserInputResolvedEvent struct {
	RequestID  string `json:"requestId"`
	TurnID     string `json:"turnId,omitempty"`
	ToolCallID string `json:"toolCallId"`
	Cancelled  bool   `json:"cancelled"`
	Reason     string `json:"reason,omitempty"`
}

// ErrorEvent reports a recoverable or terminal runtime/hook error.
type ErrorEvent struct {
	TurnID      string `json:"turnId,omitempty"`
	Code        string `json:"code,omitempty"`
	Message     string `json:"message"`
	Recoverable bool   `json:"recoverable"`
}

func (MessageDeltaEvent) isEvent()             {}
func (MessageEndEvent) isEvent()               {}
func (ThinkingDeltaEvent) isEvent()            {}
func (ToolExecutionStartEvent) isEvent()       {}
func (ToolExecutionUpdateEvent) isEvent()      {}
func (ToolExecutionEndEvent) isEvent()         {}
func (UsageEvent) isEvent()                    {}
func (AgentStartEvent) isEvent()               {}
func (AgentEndEvent) isEvent()                 {}
func (AgentSettledEvent) isEvent()             {}
func (QueueUpdateEvent) isEvent()              {}
func (ApprovalRequiredEvent) isEvent()         {}
func (ApprovalResolvedEvent) isEvent()         {}
func (CompactionStartEvent) isEvent()          {}
func (CompactionEndEvent) isEvent()            {}
func (SubagentUpdateEvent) isEvent()           {}
func (ReminderUpdateEvent) isEvent()           {}
func (CollaborationModeChangedEvent) isEvent() {}
func (PlanDraftUpdatedEvent) isEvent()         {}
func (GoalStateChangedEvent) isEvent()         {}
func (ModelConfigChangedEvent) isEvent()       {}
func (UserInputRequestEvent) isEvent()         {}
func (UserInputResolvedEvent) isEvent()        {}
func (ErrorEvent) isEvent()                    {}

func (MessageDeltaEvent) EventType() EventType             { return EventMessageDelta }
func (MessageEndEvent) EventType() EventType               { return EventMessageEnd }
func (ThinkingDeltaEvent) EventType() EventType            { return EventThinkingDelta }
func (ToolExecutionStartEvent) EventType() EventType       { return EventToolExecutionStart }
func (ToolExecutionUpdateEvent) EventType() EventType      { return EventToolExecutionUpdate }
func (ToolExecutionEndEvent) EventType() EventType         { return EventToolExecutionEnd }
func (UsageEvent) EventType() EventType                    { return EventUsage }
func (AgentStartEvent) EventType() EventType               { return EventAgentStart }
func (AgentEndEvent) EventType() EventType                 { return EventAgentEnd }
func (AgentSettledEvent) EventType() EventType             { return EventAgentSettled }
func (QueueUpdateEvent) EventType() EventType              { return EventQueueUpdate }
func (ApprovalRequiredEvent) EventType() EventType         { return EventApprovalRequired }
func (ApprovalResolvedEvent) EventType() EventType         { return EventApprovalResolved }
func (CompactionStartEvent) EventType() EventType          { return EventCompactionStart }
func (CompactionEndEvent) EventType() EventType            { return EventCompactionEnd }
func (SubagentUpdateEvent) EventType() EventType           { return EventSubagentUpdate }
func (ReminderUpdateEvent) EventType() EventType           { return EventReminderUpdate }
func (CollaborationModeChangedEvent) EventType() EventType { return EventCollaborationModeChanged }
func (PlanDraftUpdatedEvent) EventType() EventType         { return EventPlanDraftUpdated }
func (GoalStateChangedEvent) EventType() EventType         { return EventGoalStateChanged }
func (ModelConfigChangedEvent) EventType() EventType       { return EventModelConfigChanged }
func (UserInputRequestEvent) EventType() EventType         { return EventUserInputRequest }
func (UserInputResolvedEvent) EventType() EventType        { return EventUserInputResolved }
func (ErrorEvent) EventType() EventType                    { return EventError }

type eventMapper struct {
	previousText     string
	previousThinking string
	emit             func(Event)
	contextWindow    int
	onTurnChange     func(turnID string)
	ctxErr           func() error

	turnSeq        int
	msgSeq         int
	turnID         string
	messageID      string
	lastStopReason string
	totalUsage     Usage
}

func (m *eventMapper) handle(event agentcore.AgentEvent) {
	switch value := event.(type) {
	case agentcore.AgentStartEvent:
		m.emitEvent(AgentStartEvent{SessionID: value.SessionID})
	case agentcore.TurnStartEvent:
		m.turnSeq++
		m.turnID = fmt.Sprintf("turn-%d", m.turnSeq)
		m.messageID = ""
		if m.onTurnChange != nil {
			m.onTurnChange(m.turnID)
		}
	case agentcore.MessageStartEvent:
		if _, ok := value.Message.(agentcore.AssistantMessage); ok {
			m.msgSeq++
			m.messageID = fmt.Sprintf("msg-%d", m.msgSeq)
		}
	case agentcore.MessageUpdateEvent:
		message, ok := value.Message.(agentcore.AssistantMessage)
		if !ok {
			return
		}
		if m.turnID != "" && m.messageID == "" {
			m.msgSeq++
			m.messageID = fmt.Sprintf("msg-%d", m.msgSeq)
		}
		m.handleMessageUpdate(message)
	case agentcore.MessageEndEvent:
		message, ok := value.Message.(agentcore.AssistantMessage)
		if !ok {
			return
		}
		if m.turnID != "" && m.messageID == "" {
			m.msgSeq++
			m.messageID = fmt.Sprintf("msg-%d", m.msgSeq)
		}
		m.emitEvent(MessageEndEvent{
			TurnID:    m.turnID,
			MessageID: m.messageID,
			Text:      agentcore.ContentToText(message.Content),
		})
		if message.Usage != nil {
			u := Usage{
				InputTokens:         message.Usage.InputTokens,
				OutputTokens:        message.Usage.OutputTokens,
				CacheReadTokens:     message.Usage.CacheReadTokens,
				CacheWriteTokens:    message.Usage.CacheWriteTokens,
				EstimatedCostUSD:    message.Usage.EstimatedCostUSD,
				ContextWindowTokens: m.contextWindow,
			}
			if m.contextWindow > 0 || u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 || m.turnID != "" {
				// Anthropic's input_tokens excludes cache read/write tokens,
				// whereas OpenAI/Responses prompt_tokens already includes cached_tokens.
				isAnthropicAPI := strings.EqualFold(message.API, "anthropic") ||
					(message.API == "" && strings.EqualFold(message.Provider, "anthropic")) ||
					u.CacheWriteTokens > 0
				if isAnthropicAPI {
					u.ContextUsedTokens = u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens
				} else {
					u.ContextUsedTokens = u.InputTokens + u.OutputTokens
				}
			}
			m.totalUsage.InputTokens += u.InputTokens
			m.totalUsage.OutputTokens += u.OutputTokens
			m.totalUsage.CacheReadTokens += u.CacheReadTokens
			m.totalUsage.CacheWriteTokens += u.CacheWriteTokens
			m.totalUsage.EstimatedCostUSD += u.EstimatedCostUSD
			m.totalUsage.ContextUsedTokens = u.ContextUsedTokens
			m.totalUsage.ContextWindowTokens = u.ContextWindowTokens
			m.emitEvent(UsageEvent{
				TurnID:    m.turnID,
				MessageID: m.messageID,
				Provider:  message.Provider,
				Model:     message.Model,
				Usage:     u,
			})
		}
		m.previousText = ""
		m.previousThinking = ""
	case agentcore.ToolExecutionStartEvent:
		arguments, err := json.Marshal(value.Args)
		if err != nil {
			arguments = []byte("null")
		}
		m.emitEvent(ToolExecutionStartEvent{
			TurnID:     m.turnID,
			MessageID:  m.messageID,
			ToolCallID: value.ToolCallID,
			ToolName:   value.ToolName,
			Arguments:  append(json.RawMessage(nil), arguments...),
		})
	case agentcore.ToolExecutionUpdateEvent:
		m.emitEvent(ToolExecutionUpdateEvent{
			TurnID:     m.turnID,
			MessageID:  m.messageID,
			ToolCallID: value.ToolCallID,
			ToolName:   value.ToolName,
			Result:     toolResultFromInternal(value.PartialResult),
		})
	case agentcore.ToolExecutionEndEvent:
		m.emitEvent(ToolExecutionEndEvent{
			TurnID:     m.turnID,
			MessageID:  m.messageID,
			ToolCallID: value.ToolCallID,
			ToolName:   value.ToolName,
			Result:     toolResultFromInternal(value.Result),
			IsError:    value.IsError,
		})
	case agentcore.CompactionStartEvent:
		m.emitEvent(CompactionStartEvent{
			Reason:       value.Reason,
			TokensBefore: value.TokensBefore,
		})
	case agentcore.CompactionEvent:
		m.emitEvent(CompactionEndEvent{
			Reason:          value.Reason,
			TokensBefore:    value.TokensBefore,
			TokensAfter:     value.TokensAfter,
			SummarizedCount: value.SummarizedCount,
			KeptCount:       value.KeptCount,
			ErrorMessage:    value.ErrorMessage,
		})
	case agentcore.SubAgentProgressEvent:
		m.emitEvent(SubagentUpdateEvent{
			TurnID:      m.turnID,
			ToolCallID:  value.ToolCallID,
			Description: value.Description,
			Model:       value.Model,
			Activity:    value.Activity,
			Tokens:      value.Tokens,
			Done:        value.Done,
		})
	case agentcore.TurnEndEvent:
		if value.Message.StopReason != "" {
			m.lastStopReason = value.Message.StopReason
		}
	case agentcore.AgentEndEvent:
		reason := "completed"
		stopReason := m.lastStopReason
		if stopReason == "" {
			if last := agentcore.LastAssistantOf(value.Messages); last != nil {
				stopReason = last.StopReason
			}
		}
		switch stopReason {
		case agentcore.StopReasonAborted:
			reason = "aborted"
		case agentcore.StopReasonError:
			reason = "error"
		default:
			if m.ctxErr != nil && m.ctxErr() != nil {
				reason = "aborted"
			}
		}
		m.emitEvent(AgentEndEvent{
			TurnCount: m.turnSeq,
			Reason:    reason,
		})
	}
}

func (m *eventMapper) handleMessageUpdate(message agentcore.AssistantMessage) {
	currentText, currentThinking := assistantStreams(message.Content)
	textSkip := sharedPrefixLength(m.previousText, currentText)
	thinkingSkip := sharedPrefixLength(m.previousThinking, currentThinking)

	for _, block := range message.Content {
		switch value := block.(type) {
		case agentcore.TextContent:
			delta, remaining := contentBlockDelta(value.Text, textSkip)
			textSkip = remaining
			if delta != "" {
				m.emitEvent(MessageDeltaEvent{
					TurnID:    m.turnID,
					MessageID: m.messageID,
					Text:      delta,
				})
			}
		case agentcore.ThinkingContent:
			delta, remaining := contentBlockDelta(value.Thinking, thinkingSkip)
			thinkingSkip = remaining
			if delta != "" {
				m.emitEvent(ThinkingDeltaEvent{
					TurnID:    m.turnID,
					MessageID: m.messageID,
					Text:      delta,
				})
			}
		}
	}

	m.previousText = currentText
	m.previousThinking = currentThinking
}

func assistantStreams(content agentcore.ContentList) (string, string) {
	var text strings.Builder
	var thinking strings.Builder
	for _, block := range content {
		switch value := block.(type) {
		case agentcore.TextContent:
			text.WriteString(value.Text)
		case agentcore.ThinkingContent:
			thinking.WriteString(value.Thinking)
		}
	}
	return text.String(), thinking.String()
}

func sharedPrefixLength(previous, current string) int {
	if previous != "" && strings.HasPrefix(current, previous) {
		return len(previous)
	}
	return 0
}

func contentBlockDelta(content string, skip int) (string, int) {
	if skip >= len(content) {
		return "", skip - len(content)
	}
	return content[skip:], 0
}

func (m *eventMapper) emitEvent(event Event) {
	if m.emit != nil {
		m.emit(event)
	}
}
