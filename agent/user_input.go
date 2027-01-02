package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

var (
	// ErrNoPendingUserInput is returned by [Session.RespondUserInput] and
	// [Session.CancelUserInput] when no ask_user prompt is currently awaiting a reply.
	ErrNoPendingUserInput = errors.New("agent: no pending user input request")

	// ErrUserInputMismatch is returned when requestID is empty or does not match
	// the currently pending ask_user request.
	ErrUserInputMismatch = errors.New("agent: user input request ID mismatch")
)

// UserInputOption is one selectable choice for an ask_user question.
type UserInputOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// UserInputQuestion describes one structured clarifying question.
type UserInputQuestion struct {
	ID         string            `json:"id"`
	Question   string            `json:"question"`
	Options    []UserInputOption `json:"options"`
	AllowOther bool              `json:"allow_other,omitempty"`
}

// UserInputRequest is delivered to a [UserInputHandler] when the model invokes ask_user.
type UserInputRequest struct {
	RequestID  string              `json:"requestId"`
	TurnID     string              `json:"turnId,omitempty"`
	ToolCallID string              `json:"toolCallId"`
	Questions  []UserInputQuestion `json:"questions"`
}

// UserInputAnswer captures the user's answer for one question ID.
type UserInputAnswer struct {
	ID        string `json:"id"`
	Selected  string `json:"selected,omitempty"`
	OtherText string `json:"other_text,omitempty"`
}

// UserInputResponse is returned by a [UserInputHandler].
type UserInputResponse struct {
	Answers   []UserInputAnswer `json:"answers,omitempty"`
	Cancelled bool              `json:"cancelled,omitempty"`
	Reason    string            `json:"reason,omitempty"`
}

// UserInputHandler handles an interactive ask_user request directly without
// emitting [UserInputRequestEvent].
type UserInputHandler func(ctx context.Context, req UserInputRequest) (UserInputResponse, error)

type pendingUserInput struct {
	requestID  string
	turnID     string
	toolCallID string
	replyCh    chan UserInputResponse
}

// RespondUserInput delivers structured answers to the currently pending
// event-driven ask_user request. Duplicate, late, or mismatched requestID calls
// fail safely without affecting future prompts.
func (s *Session) RespondUserInput(requestID string, answers []UserInputAnswer) error {
	return s.resolvePendingUserInput(requestID, UserInputResponse{
		Answers: clonePublicUserInputAnswers(answers),
	})
}

// CancelUserInput cancels the currently pending event-driven ask_user request.
// Duplicate, late, or mismatched requestID calls fail safely.
func (s *Session) CancelUserInput(requestID string) error {
	return s.resolvePendingUserInput(requestID, UserInputResponse{
		Cancelled: true,
		Reason:    "user_cancelled",
	})
}

func (s *Session) resolvePendingUserInput(requestID string, resp UserInputResponse) error {
	id := strings.TrimSpace(requestID)
	s.userInputMu.Lock()
	pending := s.pendingUserInput
	if pending == nil {
		s.userInputMu.Unlock()
		return ErrNoPendingUserInput
	}
	if id == "" || pending.requestID != id {
		s.userInputMu.Unlock()
		return ErrUserInputMismatch
	}
	s.pendingUserInput = nil
	s.userInputMu.Unlock()

	select {
	case pending.replyCh <- resp:
	default:
	}
	return nil
}

func (s *Session) cancelPendingUserInput(reason string) {
	s.userInputMu.Lock()
	pending := s.pendingUserInput
	s.pendingUserInput = nil
	s.userInputMu.Unlock()
	if pending == nil {
		return
	}
	select {
	case pending.replyCh <- UserInputResponse{Cancelled: true, Reason: reason}:
	default:
	}
}

func (s *Session) effectiveUserInputTimeout() time.Duration {
	if s.userInputTimeout > 0 {
		return s.userInputTimeout
	}
	return agenttool.DefaultUserInputTimeout
}

func (s *Session) wireAskUserTools(tools ...agentcore.AgentTool) {
	agenttool.SetAskUserHandler(tools, s.handleAskUser, s.effectiveUserInputTimeout())
}

func (s *Session) handleAskUser(ctx context.Context, req agenttool.UserInputRequest) (agenttool.UserInputResponse, error) {
	turnID := s.currentTurnID()
	pubReq := UserInputRequest{
		RequestID:  req.RequestID,
		TurnID:     turnID,
		ToolCallID: req.ToolCallID,
		Questions:  toPublicUserInputQuestions(req.Questions),
	}

	// Direct callback mode bypasses event emission entirely.
	if s.userInputHandler != nil {
		resp, err := s.userInputHandler(ctx, pubReq)
		if err != nil {
			return agenttool.UserInputResponse{}, err
		}
		return fromPublicUserInputResponse(resp), nil
	}

	// Unattended fast-fail: never block when nobody can answer.
	if !s.hasEventConsumer() {
		return agenttool.UserInputResponse{}, agenttool.ErrUserInputUnavailable
	}
	if s.isClosed() {
		return agenttool.UserInputResponse{Cancelled: true, Reason: "closed"}, nil
	}
	if ctx.Err() != nil {
		return agenttool.UserInputResponse{Cancelled: true, Reason: "cancelled"}, ctx.Err()
	}

	pending := &pendingUserInput{
		requestID:  req.RequestID,
		turnID:     turnID,
		toolCallID: req.ToolCallID,
		replyCh:    make(chan UserInputResponse, 1),
	}

	// Register BEFORE emitting UserInputRequestEvent and release userInputMu
	// BEFORE emitting so a synchronous RespondUserInput/CancelUserInput inside
	// a Subscribe listener never deadlocks.
	s.userInputMu.Lock()
	if s.isClosed() {
		s.userInputMu.Unlock()
		return agenttool.UserInputResponse{Cancelled: true, Reason: "closed"}, nil
	}
	s.pendingUserInput = pending
	s.userInputMu.Unlock()

	s.emitEvent(UserInputRequestEvent{
		RequestID:  pubReq.RequestID,
		TurnID:     pubReq.TurnID,
		ToolCallID: pubReq.ToolCallID,
		Questions:  clonePublicUserInputQuestions(pubReq.Questions),
	})

	var resp UserInputResponse
	var waitErr error
	select {
	case resp = <-pending.replyCh:
	case <-ctx.Done():
		reason := "cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = "timeout"
		}
		resp = UserInputResponse{Cancelled: true, Reason: reason}
		waitErr = ctx.Err()
	}

	s.userInputMu.Lock()
	if s.pendingUserInput == pending {
		s.pendingUserInput = nil
	}
	s.userInputMu.Unlock()

	s.emitEvent(UserInputResolvedEvent{
		RequestID:  pending.requestID,
		TurnID:     pending.turnID,
		ToolCallID: pending.toolCallID,
		Cancelled:  resp.Cancelled,
		Reason:     resp.Reason,
	})
	return fromPublicUserInputResponse(resp), waitErr
}

func toPublicUserInputQuestions(src []agenttool.UserInputQuestion) []UserInputQuestion {
	if len(src) == 0 {
		return nil
	}
	out := make([]UserInputQuestion, len(src))
	for i, q := range src {
		opts := make([]UserInputOption, len(q.Options))
		for j, o := range q.Options {
			opts[j] = UserInputOption{Label: o.Label, Description: o.Description}
		}
		out[i] = UserInputQuestion{
			ID:         q.ID,
			Question:   q.Question,
			Options:    opts,
			AllowOther: q.AllowOther,
		}
	}
	return out
}

func clonePublicUserInputQuestions(src []UserInputQuestion) []UserInputQuestion {
	if len(src) == 0 {
		return nil
	}
	out := make([]UserInputQuestion, len(src))
	for i, q := range src {
		opts := make([]UserInputOption, len(q.Options))
		copy(opts, q.Options)
		out[i] = UserInputQuestion{
			ID:         q.ID,
			Question:   q.Question,
			Options:    opts,
			AllowOther: q.AllowOther,
		}
	}
	return out
}

func clonePublicUserInputAnswers(src []UserInputAnswer) []UserInputAnswer {
	if len(src) == 0 {
		return nil
	}
	out := make([]UserInputAnswer, len(src))
	copy(out, src)
	return out
}

func fromPublicUserInputResponse(resp UserInputResponse) agenttool.UserInputResponse {
	out := agenttool.UserInputResponse{
		Cancelled: resp.Cancelled,
		Reason:    resp.Reason,
	}
	if len(resp.Answers) > 0 {
		out.Answers = make([]agenttool.UserInputAnswer, len(resp.Answers))
		for i, a := range resp.Answers {
			out.Answers[i] = agenttool.UserInputAnswer{
				ID:        a.ID,
				Selected:  a.Selected,
				OtherText: a.OtherText,
			}
		}
	}
	return out
}
