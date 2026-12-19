package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/trust"
)

// Hooks defines optional in-process lifecycle callbacks aligned with pi's
// extension hooks. Nil fields are no-ops.
type Hooks struct {
	// BeforeAgentStart runs at the start of each Session Prompt/Stream/StreamContent
	// invocation before the user message is persisted or sent to the LLM.
	BeforeAgentStart func(ctx context.Context, ev *BeforeAgentStartEvent) (*BeforeAgentStartResult, error)

	// OnContext runs before each LLM turn (after ephemeral reminders, if any)
	// and may transform or filter the outbound message/system prompt view without
	// mutating persisted session history.
	OnContext func(ctx context.Context, ev *ContextEvent) (*ContextResult, error)

	// OnToolCall runs before each tool executes (after JSON schema validation,
	// before approval gating). It may block execution or rewrite arguments.
	OnToolCall func(ctx context.Context, ev *ToolCallEvent) (*ToolCallDecision, error)

	// OnToolResult runs after each tool finishes (or is short-circuited) and may
	// adjust the result blocks, error flag, details, or terminate flag.
	OnToolResult func(ctx context.Context, ev *ToolResultEvent) (*ToolResultOverride, error)

	// BeforeCompact runs immediately before auto or manual compaction executes.
	// It may cancel compaction or append/override summarization instructions.
	BeforeCompact func(ctx context.Context, ev *BeforeCompactEvent) (*BeforeCompactResult, error)

	// OnProjectTrust runs when project trust changes during the session (e.g.
	// via ApprovalScopeDirectory).
	OnProjectTrust func(ctx context.Context, ev *ProjectTrustEvent) error
}

// BeforeAgentStartEvent carries run metadata and user input passed to
// Hooks.BeforeAgentStart.
type BeforeAgentStartEvent struct {
	SessionID  string        `json:"sessionId,omitempty"`
	WorkingDir string        `json:"workingDir"`
	Model      string        `json:"model"`
	Provider   string        `json:"provider"`
	Prompt     []ContentPart `json:"prompt"`
}

// BeforeAgentStartResult optionally appends ephemeral system-prompt text for
// the current run or cancels starting the run.
type BeforeAgentStartResult struct {
	AppendSystemPrompt string `json:"appendSystemPrompt,omitempty"`
	Cancel             bool   `json:"cancel,omitempty"`
	CancelReason       string `json:"cancelReason,omitempty"`
}

// ContextMessage is the read/transform view of a conversation message exposed
// to Hooks.OnContext.
type ContextMessage struct {
	Role       string        `json:"role"` // "user" | "assistant" | "toolResult" | "compaction"
	Content    []ContentPart `json:"content,omitempty"`
	Model      string        `json:"model,omitempty"`
	Provider   string        `json:"provider,omitempty"`
	ToolCallID string        `json:"toolCallId,omitempty"`
	ToolName   string        `json:"toolName,omitempty"`
	IsError    bool          `json:"isError,omitempty"`

	// origIdxPlusOne records 1-based origin index in the turn's input slice so
	// untouched messages keep their original Thinking/ToolCall/Usage metadata.
	origIdxPlusOne int
}

// ContextEvent carries the outbound system prompt and messages for one LLM turn.
type ContextEvent struct {
	SessionID    string           `json:"sessionId,omitempty"`
	WorkingDir   string           `json:"workingDir"`
	Model        string           `json:"model"`
	Provider     string           `json:"provider"`
	SystemPrompt string           `json:"systemPrompt"`
	Messages     []ContextMessage `json:"messages"`
}

// ContextResult optionally overrides the outbound system prompt and/or message
// slice for the current LLM turn.
type ContextResult struct {
	SystemPrompt *string          `json:"systemPrompt,omitempty"`
	Messages     []ContextMessage `json:"messages,omitempty"`
}

// ToolCallEvent describes a validated tool invocation passed to Hooks.OnToolCall.
type ToolCallEvent struct {
	SessionID  string          `json:"sessionId,omitempty"`
	TurnID     string          `json:"turnId,omitempty"`
	WorkingDir string          `json:"workingDir"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Arguments  json.RawMessage `json:"arguments"`
}

// ToolCallDecision lets Hooks.OnToolCall block a tool call or rewrite its JSON
// arguments.
type ToolCallDecision struct {
	Block       bool            `json:"block,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	UpdatedArgs json.RawMessage `json:"updatedArgs,omitempty"`
}

// ToolResultEvent carries a tool's execution result passed to Hooks.OnToolResult.
type ToolResultEvent struct {
	SessionID  string     `json:"sessionId,omitempty"`
	TurnID     string     `json:"turnId,omitempty"`
	ToolCallID string     `json:"toolCallId"`
	ToolName   string     `json:"toolName"`
	Result     ToolResult `json:"result"`
	IsError    bool       `json:"isError"`
}

// ToolResultOverride applies field-level overrides to a tool result.
type ToolResultOverride struct {
	Content   *[]ToolResultContent `json:"content,omitempty"`
	Details   *any                 `json:"details,omitempty"`
	IsError   *bool                `json:"isError,omitempty"`
	Terminate *bool                `json:"terminate,omitempty"`
}

// BeforeCompactEvent describes an imminent auto or manual compaction.
type BeforeCompactEvent struct {
	SessionID    string `json:"sessionId,omitempty"`
	Reason       string `json:"reason"` // "manual" | "threshold" | "overflow"
	TokensBefore int    `json:"tokensBefore"`
	Instructions string `json:"instructions,omitempty"`
}

// BeforeCompactResult lets Hooks.BeforeCompact cancel compaction or override
// the summarization focus instructions.
type BeforeCompactResult struct {
	Cancel       bool    `json:"cancel,omitempty"`
	CancelReason string  `json:"cancelReason,omitempty"`
	Instructions *string `json:"instructions,omitempty"`
}

// ProjectTrustEvent notifies Hooks.OnProjectTrust when project trust changes.
type ProjectTrustEvent struct {
	SessionID  string         `json:"sessionId,omitempty"`
	WorkingDir string         `json:"workingDir"`
	Decision   trust.Decision `json:"decision"`
	Source     string         `json:"source"`
}

// Extension is a named modular plugin that can contribute Hooks and custom
// Tools to a Session.
type Extension interface {
	Name() string
	Register(r *ExtensionRegistry) error
}

// ExtensionRegistry collects Hooks and custom Tools contributed by Extensions.
type ExtensionRegistry struct {
	hooks []Hooks
	tools []Tool
}

// AddHooks registers one Hooks bundle with the session.
func (r *ExtensionRegistry) AddHooks(h Hooks) {
	r.hooks = append(r.hooks, h)
}

// AddTools registers one or more custom Tools with the session.
func (r *ExtensionRegistry) AddTools(tools ...Tool) {
	r.tools = append(r.tools, tools...)
}

func resolveExtensions(exts []Extension) ([]Hooks, []Tool, error) {
	if len(exts) == 0 {
		return nil, nil, nil
	}
	reg := &ExtensionRegistry{}
	seen := make(map[string]bool, len(exts))
	for i, ext := range exts {
		if ext == nil || isNilInterfaceValue(ext) {
			return nil, nil, fmt.Errorf("agent: extension[%d] is nil", i)
		}
		name := strings.TrimSpace(ext.Name())
		if name == "" {
			return nil, nil, fmt.Errorf("agent: extension[%d] has empty name", i)
		}
		if seen[name] {
			return nil, nil, fmt.Errorf("agent: duplicate extension %q", name)
		}
		seen[name] = true
		if err := ext.Register(reg); err != nil {
			return nil, nil, fmt.Errorf("agent: register extension %q: %w", name, err)
		}
	}
	return reg.hooks, reg.tools, nil
}

func isNilInterfaceValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

func contentListToParts(cl agentcore.ContentList) []ContentPart {
	if len(cl) == 0 {
		return nil
	}
	out := make([]ContentPart, 0, len(cl))
	for _, b := range cl {
		switch v := b.(type) {
		case agentcore.TextContent:
			out = append(out, TextPart(v.Text))
		case agentcore.ImageContent:
			out = append(out, ImagePart(v.Data, v.MimeType))
		}
	}
	return out
}

func partsToContentList(parts []ContentPart) agentcore.ContentList {
	if len(parts) == 0 {
		return nil
	}
	out := make(agentcore.ContentList, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case ContentPartImage:
			out = append(out, agentcore.NewImageContent(p.Data, p.MIMEType))
		default:
			out = append(out, agentcore.NewTextContent(p.Text))
		}
	}
	return out
}

func (s *Session) runBeforeAgentStartHooks(ctx context.Context, content agentcore.ContentList) (string, error) {
	if len(s.hooks) == 0 {
		return "", nil
	}
	ev := &BeforeAgentStartEvent{
		SessionID:  s.id,
		WorkingDir: s.WorkingDir(),
		Model:      s.model,
		Provider:   s.env.ProviderName,
		Prompt:     contentListToParts(content),
	}
	var appended []string
	for _, h := range s.hooks {
		if h.BeforeAgentStart == nil {
			continue
		}
		res, err := h.BeforeAgentStart(ctx, ev)
		if err != nil {
			return "", err
		}
		if res == nil {
			continue
		}
		if res.Cancel {
			reason := strings.TrimSpace(res.CancelReason)
			if reason == "" {
				reason = "canceled by BeforeAgentStart hook"
			}
			return "", errors.New(reason)
		}
		if res.AppendSystemPrompt != "" {
			appended = append(appended, res.AppendSystemPrompt)
		}
	}
	return strings.Join(appended, "\n\n"), nil
}

func (s *Session) hasOnContextHooks() bool {
	for _, h := range s.hooks {
		if h.OnContext != nil {
			return true
		}
	}
	return false
}

func (s *Session) runOnContextHooks(ctx context.Context, sysPrompt string, msgs agentcore.MessageList) (string, agentcore.MessageList) {
	if !s.hasOnContextHooks() {
		return sysPrompt, msgs
	}

	curSys := sysPrompt
	curOrig := msgs
	curView := messagesToContextView(curOrig)

	for _, h := range s.hooks {
		if h.OnContext == nil {
			continue
		}
		ev := &ContextEvent{
			SessionID:    s.id,
			WorkingDir:   s.WorkingDir(),
			Model:        s.model,
			Provider:     s.env.ProviderName,
			SystemPrompt: curSys,
			Messages:     cloneContextMessages(curView),
		}
		res, err := h.OnContext(ctx, ev)
		if err != nil {
			// Hook errors are recoverable in OnContext: surface via EventError,
			// skip this hook, and keep the previous view (Spec 2B §3.4).
			s.emitEvent(ErrorEvent{
				TurnID:      s.currentTurnID(),
				Code:        "hook_on_context_error",
				Message:     err.Error(),
				Recoverable: true,
			})
			continue
		}
		if res == nil {
			continue
		}
		if res.SystemPrompt != nil {
			curSys = *res.SystemPrompt
		}
		if res.Messages != nil {
			curOrig = materializeContextMessages(res.Messages, curOrig, curView)
			curView = messagesToContextView(curOrig)
		}
	}
	return curSys, curOrig
}

func messagesToContextView(msgs agentcore.MessageList) []ContextMessage {
	out := make([]ContextMessage, len(msgs))
	for i, m := range msgs {
		cm := ContextMessage{
			Role:           m.Role(),
			origIdxPlusOne: i + 1,
		}
		switch v := m.(type) {
		case agentcore.UserMessage:
			cm.Content = contentListToParts(v.Content)
		case agentcore.AssistantMessage:
			cm.Content = contentListToParts(v.Content)
			cm.Model = v.Model
			cm.Provider = v.Provider
		case agentcore.ToolResultMessage:
			cm.Content = contentListToParts(v.Content)
			cm.ToolCallID = v.ToolCallID
			cm.ToolName = v.ToolName
			cm.IsError = v.IsError
		case agentcore.CompactionMessage:
			cm.Content = []ContentPart{TextPart(v.Summary)}
		}
		out[i] = cm
	}
	return out
}

func cloneContextMessages(in []ContextMessage) []ContextMessage {
	out := make([]ContextMessage, len(in))
	for i, m := range in {
		cp := m
		if len(m.Content) > 0 {
			cp.Content = append([]ContentPart(nil), m.Content...)
		}
		out[i] = cp
	}
	return out
}

func materializeContextMessages(updated []ContextMessage, orig agentcore.MessageList, origView []ContextMessage) agentcore.MessageList {
	out := make(agentcore.MessageList, 0, len(updated))
	for _, cm := range updated {
		if cm.origIdxPlusOne > 0 && cm.origIdxPlusOne <= len(orig) {
			idx := cm.origIdxPlusOne - 1
			if contextMessageUnchanged(cm, origView[idx]) {
				out = append(out, orig[idx])
				continue
			}
			// If an assistant message kept its role and only its text/image
			// blocks changed, preserve its non-text blocks (thinking/toolCall).
			if am, ok := orig[idx].(agentcore.AssistantMessage); ok && cm.Role == agentcore.RoleAssistant {
				var rebuilt agentcore.ContentList
				for _, b := range am.Content {
					switch b.(type) {
					case agentcore.ThinkingContent, agentcore.ToolCallContent:
						rebuilt = append(rebuilt, b)
					}
				}
				rebuilt = append(rebuilt, partsToContentList(cm.Content)...)
				am.Content = rebuilt
				if cm.Model != "" {
					am.Model = cm.Model
				}
				if cm.Provider != "" {
					am.Provider = cm.Provider
				}
				out = append(out, am)
				continue
			}
		}
		switch cm.Role {
		case agentcore.RoleAssistant:
			out = append(out, agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content:   partsToContentList(cm.Content),
				Model:     cm.Model,
				Provider:  cm.Provider,
			})
		case agentcore.RoleToolResult:
			out = append(out, agentcore.ToolResultMessage{
				RoleField:  agentcore.RoleToolResult,
				ToolCallID: cm.ToolCallID,
				ToolName:   cm.ToolName,
				Content:    partsToContentList(cm.Content),
				IsError:    cm.IsError,
			})
		case agentcore.RoleCompaction:
			var sb strings.Builder
			for _, p := range cm.Content {
				if p.Type == ContentPartText {
					sb.WriteString(p.Text)
				}
			}
			out = append(out, agentcore.CompactionMessage{
				RoleField: agentcore.RoleCompaction,
				Summary:   sb.String(),
			})
		default:
			out = append(out, agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   partsToContentList(cm.Content),
			})
		}
	}
	return out
}

func contextMessageUnchanged(a, b ContextMessage) bool {
	return a.Role == b.Role &&
		a.Model == b.Model &&
		a.Provider == b.Provider &&
		a.ToolCallID == b.ToolCallID &&
		a.ToolName == b.ToolName &&
		a.IsError == b.IsError &&
		reflect.DeepEqual(a.Content, b.Content)
}

func (s *Session) runBeforeCompactHooks(ctx context.Context, reason string, tokensBefore int, instructions string) (bool, string, *string) {
	if len(s.hooks) == 0 {
		return false, "", nil
	}
	curInstr := instructions
	var overridden *string
	for _, h := range s.hooks {
		if h.BeforeCompact == nil {
			continue
		}
		ev := &BeforeCompactEvent{
			SessionID:    s.id,
			Reason:       reason,
			TokensBefore: tokensBefore,
			Instructions: curInstr,
		}
		res, err := h.BeforeCompact(ctx, ev)
		if err != nil {
			return true, err.Error(), nil
		}
		if res == nil {
			continue
		}
		if res.Cancel {
			cancelReason := strings.TrimSpace(res.CancelReason)
			if cancelReason == "" {
				cancelReason = "compaction canceled by BeforeCompact hook"
			}
			return true, cancelReason, nil
		}
		if res.Instructions != nil {
			val := *res.Instructions
			curInstr = val
			overridden = &val
		}
	}
	return false, "", overridden
}

func (s *Session) runOnProjectTrustHooks(ctx context.Context, decision trust.Decision, source string) {
	if len(s.hooks) == 0 {
		return
	}
	ev := &ProjectTrustEvent{
		SessionID:  s.id,
		WorkingDir: s.WorkingDir(),
		Decision:   decision,
		Source:     source,
	}
	for _, h := range s.hooks {
		if h.OnProjectTrust == nil {
			continue
		}
		if err := h.OnProjectTrust(ctx, ev); err != nil {
			s.emitEvent(ErrorEvent{
				TurnID:      s.currentTurnID(),
				Code:        "hook_on_project_trust_error",
				Message:     err.Error(),
				Recoverable: true,
			})
		}
	}
}
