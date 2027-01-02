package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	inttrust "github.com/sparrow-agent/sparrow-agent/internal/trust"
	"github.com/sparrow-agent/sparrow-agent/trust"
)

// ApprovalScope selects how broadly an approval decision applies.
type ApprovalScope string

const (
	// ApprovalScopeOnce allows only this single tool call.
	ApprovalScopeOnce ApprovalScope = "once"
	// ApprovalScopeSession trusts gated tools for the lifetime of this Session
	// instance only (in-memory, isolated per Session, never persisted to disk).
	ApprovalScopeSession ApprovalScope = "session"
	// ApprovalScopeDirectory persists trust for Session.WorkingDir via the
	// configured trust.Manager (if nil, falls back to ApprovalScopeSession).
	ApprovalScopeDirectory ApprovalScope = "directory"
)

// ApprovalRequest describes a gated tool invocation awaiting approval.
type ApprovalRequest struct {
	ID         string          `json:"id"`
	TurnID     string          `json:"turnId,omitempty"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Summary    string          `json:"summary"`
	Arguments  json.RawMessage `json:"arguments"`
	WorkingDir string          `json:"workingDir"`
}

// ApprovalDecision is the caller's response to an ApprovalRequest.
type ApprovalDecision struct {
	Allow  bool          `json:"allow"`
	Scope  ApprovalScope `json:"scope,omitempty"`
	Reason string        `json:"reason,omitempty"`
}

// ApprovalHandler blocks until a human or policy decides whether the tool call
// may proceed, or until ctx is canceled (e.g. via Session.Abort).
type ApprovalHandler func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)

var approvalReqSeq atomic.Uint64

func defaultApprovalTools() map[string]bool {
	return map[string]bool{
		"bash":  true,
		"write": true,
		"edit":  true,
	}
}

func buildApprovalToolsSet(set bool, names []string, tools []agentcore.AgentTool) (map[string]bool, error) {
	if !set {
		return defaultApprovalTools(), nil
	}
	known := make(map[string]bool, len(tools))
	for _, t := range tools {
		known[strings.ToLower(t.Name())] = true
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		trimmed := strings.ToLower(strings.TrimSpace(n))
		if trimmed == "" {
			continue
		}
		if !known[trimmed] {
			return nil, fmt.Errorf("agent: WithApprovalTools: unknown tool %q", n)
		}
		out[trimmed] = true
	}
	return out, nil
}

func (s *Session) installHooksAndApproval() {
	hasOnToolCall := false
	hasOnToolResult := false
	hasBeforeCompact := false
	for _, h := range s.hooks {
		if h.OnToolCall != nil {
			hasOnToolCall = true
		}
		if h.OnToolResult != nil {
			hasOnToolResult = true
		}
		if h.BeforeCompact != nil {
			hasBeforeCompact = true
		}
	}

	if hasOnToolCall || s.approvalHandler != nil {
		baseBefore := s.runCfg.Batch.BeforeToolCall
		s.runCfg.Batch.BeforeToolCall = func(ctx context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
			args := append(json.RawMessage(nil), call.Arguments...)
			argsRewritten := false

			if baseBefore != nil {
				if dec := baseBefore(ctx, call); dec != nil {
					if dec.Block {
						return dec
					}
					if len(dec.UpdatedInput) > 0 {
						args = append(json.RawMessage(nil), dec.UpdatedInput...)
						call.Arguments = args
						argsRewritten = true
					}
				}
			}

			// 1. Run OnToolCall hooks in registration order.
			for _, h := range s.hooks {
				if h.OnToolCall == nil {
					continue
				}
				ev := &ToolCallEvent{
					SessionID:  s.id,
					TurnID:     s.currentTurnID(),
					WorkingDir: s.WorkingDir(),
					ToolCallID: call.ID,
					ToolName:   call.Name,
					Arguments:  append(json.RawMessage(nil), args...),
				}
				dec, err := h.OnToolCall(ctx, ev)
				if err != nil {
					return blockToolDecision(fmt.Sprintf("tool %q blocked by OnToolCall hook: %v", call.Name, err))
				}
				if dec == nil {
					continue
				}
				if dec.Block {
					reason := strings.TrimSpace(dec.Reason)
					if reason == "" {
						reason = fmt.Sprintf("tool %q blocked by OnToolCall hook", call.Name)
					}
					return blockToolDecision(reason)
				}
				if len(dec.UpdatedArgs) > 0 {
					args = append(json.RawMessage(nil), dec.UpdatedArgs...)
					call.Arguments = args
					argsRewritten = true
					if reg := s.currentBatchRegistry(); reg != nil {
						if errs := reg.Validate(call.Name, args); len(errs) > 0 {
							vr := agenttool.ValidationErrorResult(call.Name, errs)
							return &agentcore.BeforeToolCallDecision{
								Block:   true,
								Content: &vr.Content,
							}
						}
					}
				}
			}

			// 2. Approval gate (only active when WithApprovalHandler is configured).
			if s.approvalHandler != nil && s.approvalTools[strings.ToLower(call.Name)] {
				if dec := s.checkToolApproval(ctx, call); dec != nil {
					return dec
				}
			}

			if argsRewritten {
				return &agentcore.BeforeToolCallDecision{UpdatedInput: args}
			}
			return nil
		}
	}

	if hasOnToolResult {
		baseAfter := s.runCfg.Batch.AfterToolCall
		s.runCfg.Batch.AfterToolCall = func(ctx context.Context, call agentcore.AgentToolCall, result agentcore.AgentToolResult, isError bool) *agentcore.AfterToolCallResult {
			cur := result
			curErr := isError
			changed := false

			if baseAfter != nil {
				if ov := baseAfter(ctx, call, cur, curErr); ov != nil {
					changed = true
					if ov.Content != nil {
						cur.Content = *ov.Content
					}
					if ov.Details != nil {
						cur.Details = *ov.Details
					}
					if ov.Terminate != nil {
						cur.Terminate = ov.Terminate
					}
					if ov.IsError != nil {
						curErr = *ov.IsError
					}
				}
			}

			for _, h := range s.hooks {
				if h.OnToolResult == nil {
					continue
				}
				ev := &ToolResultEvent{
					SessionID:  s.id,
					TurnID:     s.currentTurnID(),
					ToolCallID: call.ID,
					ToolName:   call.Name,
					Result:     toolResultFromInternal(cur),
					IsError:    curErr,
				}
				ov, err := h.OnToolResult(ctx, ev)
				if err != nil || ov == nil {
					continue
				}
				changed = true
				if ov.Content != nil {
					cl, cErr := toolResultContentToInternal(*ov.Content)
					if cErr == nil {
						cur.Content = cl
					}
				}
				if ov.Details != nil {
					cur.Details = *ov.Details
				}
				if ov.Terminate != nil {
					t := *ov.Terminate
					cur.Terminate = &t
				}
				if ov.IsError != nil {
					curErr = *ov.IsError
				}
			}

			if !changed {
				return nil
			}
			return &agentcore.AfterToolCallResult{
				Content:   &cur.Content,
				Details:   &cur.Details,
				Terminate: cur.Terminate,
				IsError:   &curErr,
			}
		}
	}

	if hasBeforeCompact {
		s.runCfg.BeforeCompact = s.runBeforeCompactHooks
	}
	if s.runCfg.Batch.BeforeToolCall != nil || s.runCfg.Batch.AfterToolCall != nil {
		s.env.SetSubagentToolHooks(s.runCfg.Batch.BeforeToolCall, s.runCfg.Batch.AfterToolCall)
	}
}

func (s *Session) checkToolApproval(ctx context.Context, call agentcore.AgentToolCall) *agentcore.BeforeToolCallDecision {
	s.approvalMu.Lock()
	if ctx.Err() != nil {
		s.approvalMu.Unlock()
		return blockToolDecision(fmt.Sprintf("tool %q aborted before approval", call.Name))
	}
	if s.sessionTrusted || (s.trustMgr != nil && s.trustMgr.IsTrusted(s.WorkingDir())) {
		s.approvalMu.Unlock()
		return nil
	}

	turnID := s.currentTurnID()
	req := ApprovalRequest{
		ID:         fmt.Sprintf("apr_%d", approvalReqSeq.Add(1)),
		TurnID:     turnID,
		ToolCallID: call.ID,
		ToolName:   call.Name,
		Summary:    inttrust.ToolCallSummary(call),
		Arguments:  append(json.RawMessage(nil), call.Arguments...),
		WorkingDir: s.WorkingDir(),
	}

	s.emitEvent(ApprovalRequiredEvent{
		ApprovalID: req.ID,
		TurnID:     req.TurnID,
		ToolCallID: req.ToolCallID,
		ToolName:   req.ToolName,
		Summary:    req.Summary,
		Arguments:  append(json.RawMessage(nil), req.Arguments...),
		WorkingDir: req.WorkingDir,
	})

	dec, err := s.approvalHandler(ctx, req)
	if ctx.Err() != nil {
		s.approvalMu.Unlock()
		s.emitEvent(ApprovalResolvedEvent{
			ApprovalID: req.ID,
			TurnID:     req.TurnID,
			ToolCallID: req.ToolCallID,
			ToolName:   req.ToolName,
			Allowed:    false,
			Reason:     "aborted",
		})
		return blockToolDecision(fmt.Sprintf("tool %q aborted during approval", call.Name))
	}
	if err != nil {
		s.approvalMu.Unlock()
		s.emitEvent(ApprovalResolvedEvent{
			ApprovalID: req.ID,
			TurnID:     req.TurnID,
			ToolCallID: req.ToolCallID,
			ToolName:   req.ToolName,
			Allowed:    false,
			Reason:     err.Error(),
		})
		return blockToolDecision(fmt.Sprintf("tool %q approval failed: %v", call.Name, err))
	}
	if !dec.Allow {
		s.approvalMu.Unlock()
		reason := strings.TrimSpace(dec.Reason)
		if reason == "" {
			reason = fmt.Sprintf("tool %q denied by approval policy", call.Name)
		}
		s.emitEvent(ApprovalResolvedEvent{
			ApprovalID: req.ID,
			TurnID:     req.TurnID,
			ToolCallID: req.ToolCallID,
			ToolName:   req.ToolName,
			Allowed:    false,
			Reason:     reason,
		})
		return blockToolDecision(reason)
	}

	fireProjectTrust := false
	effectiveScope := ApprovalScopeOnce
	switch dec.Scope {
	case ApprovalScopeSession:
		s.sessionTrusted = true
		effectiveScope = ApprovalScopeSession
	case ApprovalScopeDirectory:
		if s.trustMgr != nil {
			if saveErr := s.trustMgr.SetDecision(s.WorkingDir(), trust.Trusted); saveErr == nil {
				fireProjectTrust = true
				effectiveScope = ApprovalScopeDirectory
			} else {
				// Fallback to session-scoped trust if disk persistence fails.
				s.sessionTrusted = true
				effectiveScope = ApprovalScopeSession
			}
		} else {
			s.sessionTrusted = true
			effectiveScope = ApprovalScopeSession
		}
	case "", ApprovalScopeOnce:
		effectiveScope = ApprovalScopeOnce
	}
	s.approvalMu.Unlock()

	if fireProjectTrust {
		s.runOnProjectTrustHooks(ctx, trust.Trusted, "approval_handler")
	}
	s.emitEvent(ApprovalResolvedEvent{
		ApprovalID: req.ID,
		TurnID:     req.TurnID,
		ToolCallID: req.ToolCallID,
		ToolName:   req.ToolName,
		Allowed:    true,
		Scope:      effectiveScope,
		Reason:     dec.Reason,
	})
	return nil
}

func blockToolDecision(msg string) *agentcore.BeforeToolCallDecision {
	cl := agentcore.ContentList{agentcore.NewTextContent(msg)}
	return &agentcore.BeforeToolCallDecision{
		Block:   true,
		Content: &cl,
	}
}

func toolResultContentToInternal(blocks []ToolResultContent) (agentcore.ContentList, error) {
	out := make(agentcore.ContentList, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case ToolResultContentImage:
			out = append(out, agentcore.NewImageContent(b.Data, b.MIMEType))
		default:
			out = append(out, agentcore.NewTextContent(b.Text))
		}
	}
	return out, nil
}
