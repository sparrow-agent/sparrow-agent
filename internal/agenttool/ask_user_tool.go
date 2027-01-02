package agenttool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// DefaultUserInputTimeout caps how long ask_user waits for a response when no
// explicit timeout is configured.
const DefaultUserInputTimeout = 5 * time.Minute

const (
	askUserMinQuestions = 1
	askUserMaxQuestions = 3
	askUserMinOptions   = 2
	askUserMaxOptions   = 4
)

// ErrUserInputUnavailable signals that no interactive handler or event consumer
// is attached to answer an ask_user request.
var ErrUserInputUnavailable = errors.New("user input unavailable")

var askUserReqSeq atomic.Uint64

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

// UserInputRequest is passed to a UserInputAskFunc handler or emitted as a
// session event when the model invokes ask_user.
type UserInputRequest struct {
	RequestID  string
	ToolCallID string
	Questions  []UserInputQuestion
}

// UserInputAnswer captures the user's answer for one question ID.
type UserInputAnswer struct {
	ID        string `json:"id"`
	Selected  string `json:"selected,omitempty"`
	OtherText string `json:"other_text,omitempty"`
}

// UserInputResponse is returned by a UserInputAskFunc handler.
type UserInputResponse struct {
	Answers   []UserInputAnswer
	Cancelled bool
	Reason    string
}

// UserInputAskFunc handles an interactive ask_user request.
type UserInputAskFunc func(ctx context.Context, req UserInputRequest) (UserInputResponse, error)

var askUserSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"questions": {
			"type": "array",
			"minItems": 1,
			"maxItems": 3,
			"description": "1 to 3 concise clarifying questions whose answers materially affect the implementation plan",
			"items": {
				"type": "object",
				"properties": {
					"id": {
						"type": "string",
						"description": "Short unique identifier for this question"
					},
					"question": {
						"type": "string",
						"description": "Clear question text"
					},
					"options": {
						"type": "array",
						"minItems": 2,
						"maxItems": 4,
						"items": {
							"type": "object",
							"properties": {
								"label": {
									"type": "string",
									"description": "Concise choice label"
								},
								"description": {
									"type": "string",
									"description": "Optional trade-off or impact note"
								}
							},
							"required": ["label"],
							"additionalProperties": false
						}
					},
					"allow_other": {
						"type": "boolean",
						"description": "Allow the user to enter custom free-text instead of selecting a listed option"
					}
				},
				"required": ["id", "question", "options"],
				"additionalProperties": false
			}
		}
	},
	"required": ["questions"],
	"additionalProperties": false
}`)

type askUserArgs struct {
	Questions []UserInputQuestion `json:"questions"`
}

type askUserResultPayload struct {
	Status  string            `json:"status"`
	Reason  string            `json:"reason,omitempty"`
	Answers []UserInputAnswer `json:"answers,omitempty"`
}

// AskUserTool lets the model ask 1-3 structured clarifying questions (similar
// to Codex request_user_input). It is intentionally NOT marked
// ReadOnlySemantic() or RetrySafe(); Plan mode explicitly allowlists the
// concrete *AskUserTool type so custom plugins named "ask_user" stay blocked.
type AskUserTool struct {
	mu      sync.RWMutex
	handler UserInputAskFunc
	timeout time.Duration
}

// SetHandler installs (or clears when nil) the interactive handler backing this tool.
func (t *AskUserTool) SetHandler(fn UserInputAskFunc) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.handler = fn
	t.mu.Unlock()
}

// Handler returns the currently installed interactive handler.
func (t *AskUserTool) Handler() UserInputAskFunc {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.handler
}

// SetTimeout sets the per-request wait timeout. Zero resets to DefaultUserInputTimeout.
func (t *AskUserTool) SetTimeout(d time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.timeout = d
	t.mu.Unlock()
}

// Timeout returns the effective wait timeout.
func (t *AskUserTool) Timeout() time.Duration {
	if t == nil {
		return DefaultUserInputTimeout
	}
	t.mu.RLock()
	d := t.timeout
	t.mu.RUnlock()
	if d <= 0 {
		return DefaultUserInputTimeout
	}
	return d
}

// AskUserToolFromTools returns the concrete *AskUserTool inside tools, or nil.
// It matches strictly on *AskUserTool so a custom plugin named "ask_user" is
// never mistaken for the built-in tool.
func AskUserToolFromTools(tools []agentcore.AgentTool) *AskUserTool {
	for _, tool := range tools {
		if at, ok := tool.(*AskUserTool); ok && at != nil {
			return at
		}
	}
	return nil
}

// SetAskUserHandler installs fn on every concrete *AskUserTool in tools.
func SetAskUserHandler(tools []agentcore.AgentTool, fn UserInputAskFunc, timeout time.Duration) {
	for _, tool := range tools {
		if at, ok := tool.(*AskUserTool); ok && at != nil {
			at.SetHandler(fn)
			if timeout > 0 {
				at.SetTimeout(timeout)
			}
		}
	}
}

// Name implements agentcore.AgentTool.
func (t *AskUserTool) Name() string { return "ask_user" }

// Description implements agentcore.AgentTool.
func (t *AskUserTool) Description() string {
	return "Ask the user 1 to 3 concise multiple-choice clarifying questions (similar to Codex request_user_input) when key requirement ambiguity would materially change the plan or implementation. Returns structured answers or a cancelled/unavailable status."
}

// ExecutionMode implements agentcore.AgentTool. Sequential execution guarantees
// at most one pending interactive prompt exists at a time.
func (t *AskUserTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

// Schema implements agentcore.AgentTool.
func (t *AskUserTool) Schema() json.RawMessage { return askUserSchema }

// Execute implements agentcore.AgentTool.
func (t *AskUserTool) Execute(ctx context.Context, toolCallID string, rawArgs json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	questions, err := decodeAndValidateAskUserArgs(rawArgs)
	if err != nil {
		return errorResult("ask_user: " + err.Error()), nil
	}

	handler := t.Handler()
	if handler == nil {
		return marshalAskUserPayload(askUserResultPayload{
			Status: "unavailable",
			Reason: "non-interactive session",
		}), nil
	}

	timeout := t.Timeout()
	callCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	req := UserInputRequest{
		RequestID:  fmt.Sprintf("uiq_%d", askUserReqSeq.Add(1)),
		ToolCallID: toolCallID,
		Questions:  cloneUserInputQuestions(questions),
	}

	resp, callErr := handler(callCtx, req)
	if callErr != nil {
		if errors.Is(callErr, ErrUserInputUnavailable) {
			reason := strings.TrimSpace(callErr.Error())
			if reason == "" {
				reason = "non-interactive session"
			}
			return marshalAskUserPayload(askUserResultPayload{
				Status: "unavailable",
				Reason: reason,
			}), nil
		}
		if callCtx.Err() != nil {
			if errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				return marshalAskUserPayload(askUserResultPayload{
					Status: "cancelled",
					Reason: "timeout",
				}), nil
			}
			return marshalAskUserPayload(askUserResultPayload{
				Status: "cancelled",
				Reason: "cancelled",
			}), nil
		}
		return marshalAskUserPayload(askUserResultPayload{
			Status: "cancelled",
			Reason: callErr.Error(),
		}), nil
	}
	if callCtx.Err() != nil && !resp.Cancelled {
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return marshalAskUserPayload(askUserResultPayload{
				Status: "cancelled",
				Reason: "timeout",
			}), nil
		}
		return marshalAskUserPayload(askUserResultPayload{
			Status: "cancelled",
			Reason: "cancelled",
		}), nil
	}
	if resp.Cancelled {
		reason := strings.TrimSpace(resp.Reason)
		if reason == "" {
			reason = "user_cancelled"
		}
		return marshalAskUserPayload(askUserResultPayload{
			Status: "cancelled",
			Reason: reason,
		}), nil
	}

	answers := make([]UserInputAnswer, len(resp.Answers))
	copy(answers, resp.Answers)
	return marshalAskUserPayload(askUserResultPayload{
		Status:  "answered",
		Answers: answers,
	}), nil
}

func decodeAndValidateAskUserArgs(raw json.RawMessage) ([]UserInputQuestion, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("missing JSON arguments")
	}
	var args askUserArgs
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("invalid arguments: unexpected trailing data")
	}
	if len(args.Questions) < askUserMinQuestions || len(args.Questions) > askUserMaxQuestions {
		return nil, fmt.Errorf("questions must contain between %d and %d items", askUserMinQuestions, askUserMaxQuestions)
	}
	seenIDs := make(map[string]struct{}, len(args.Questions))
	out := make([]UserInputQuestion, len(args.Questions))
	for i, q := range args.Questions {
		id := strings.TrimSpace(q.ID)
		if id == "" {
			return nil, fmt.Errorf("questions[%d].id must be non-empty", i)
		}
		if _, dup := seenIDs[id]; dup {
			return nil, fmt.Errorf("duplicate question id %q", id)
		}
		seenIDs[id] = struct{}{}

		text := strings.TrimSpace(q.Question)
		if text == "" {
			return nil, fmt.Errorf("questions[%d].question must be non-empty", i)
		}
		if len(q.Options) < askUserMinOptions || len(q.Options) > askUserMaxOptions {
			return nil, fmt.Errorf("questions[%d].options must contain between %d and %d items", i, askUserMinOptions, askUserMaxOptions)
		}
		opts := make([]UserInputOption, len(q.Options))
		for j, opt := range q.Options {
			label := strings.TrimSpace(opt.Label)
			if label == "" {
				return nil, fmt.Errorf("questions[%d].options[%d].label must be non-empty", i, j)
			}
			opts[j] = UserInputOption{
				Label:       label,
				Description: strings.TrimSpace(opt.Description),
			}
		}
		out[i] = UserInputQuestion{
			ID:         id,
			Question:   text,
			Options:    opts,
			AllowOther: q.AllowOther,
		}
	}
	return out, nil
}

func cloneUserInputQuestions(src []UserInputQuestion) []UserInputQuestion {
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

func marshalAskUserPayload(payload askUserResultPayload) agentcore.AgentToolResult {
	b, err := json.Marshal(payload)
	if err != nil {
		return textResult(`{"status":"cancelled","reason":"marshal_error"}`)
	}
	return textResult(string(b))
}
