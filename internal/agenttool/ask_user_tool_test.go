package agenttool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

func runAskUser(t *testing.T, tool *AskUserTool, ctx context.Context, payload any) (askUserResultPayload, string, bool) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(ctx, "tc-1", raw, nil)
	if err != nil {
		t.Fatalf("Execute returned unexpected error: %v", err)
	}
	text := agentcore.ContentToText(res.Content)
	if res.IsError {
		return askUserResultPayload{}, text, true
	}
	var out askUserResultPayload
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("expected valid JSON result, got %q: %v", text, err)
	}
	return out, text, false
}

func TestAskUserMetadataNotReadOnlyAndSequential(t *testing.T) {
	tool := &AskUserTool{}
	if tool.Name() != "ask_user" {
		t.Fatalf("Name() = %q, want ask_user", tool.Name())
	}
	if tool.ExecutionMode() != agentcore.ToolExecutionSequential {
		t.Fatalf("ExecutionMode() = %q, want sequential", tool.ExecutionMode())
	}
	if ro, ok := any(tool).(interface{ ReadOnlySemantic() bool }); ok && ro.ReadOnlySemantic() {
		t.Fatal("AskUserTool must NOT implement ReadOnlySemantic() == true")
	}
	if rs, ok := any(tool).(interface{ RetrySafe() bool }); ok && rs.RetrySafe() {
		t.Fatal("AskUserTool must NOT implement RetrySafe() == true")
	}
}

func TestAskUserValidation(t *testing.T) {
	tool := &AskUserTool{}
	cases := []struct {
		name string
		arg  map[string]any
	}{
		{"empty questions", map[string]any{"questions": []any{}}},
		{"four questions", map[string]any{"questions": []any{
			map[string]any{"id": "1", "question": "q1", "options": []any{map[string]any{"label": "a"}, map[string]any{"label": "b"}}},
			map[string]any{"id": "2", "question": "q2", "options": []any{map[string]any{"label": "a"}, map[string]any{"label": "b"}}},
			map[string]any{"id": "3", "question": "q3", "options": []any{map[string]any{"label": "a"}, map[string]any{"label": "b"}}},
			map[string]any{"id": "4", "question": "q4", "options": []any{map[string]any{"label": "a"}, map[string]any{"label": "b"}}},
		}}},
		{"duplicate id", map[string]any{"questions": []any{
			map[string]any{"id": "dup", "question": "q1", "options": []any{map[string]any{"label": "a"}, map[string]any{"label": "b"}}},
			map[string]any{"id": "dup", "question": "q2", "options": []any{map[string]any{"label": "a"}, map[string]any{"label": "b"}}},
		}}},
		{"one option", map[string]any{"questions": []any{
			map[string]any{"id": "1", "question": "q1", "options": []any{map[string]any{"label": "only"}}},
		}}},
		{"five options", map[string]any{"questions": []any{
			map[string]any{"id": "1", "question": "q1", "options": []any{
				map[string]any{"label": "1"}, map[string]any{"label": "2"}, map[string]any{"label": "3"}, map[string]any{"label": "4"}, map[string]any{"label": "5"},
			}},
		}}},
		{"unknown field", map[string]any{"extra": true, "questions": []any{
			map[string]any{"id": "1", "question": "q1", "options": []any{map[string]any{"label": "a"}, map[string]any{"label": "b"}}},
		}}},
		{"empty label", map[string]any{"questions": []any{
			map[string]any{"id": "1", "question": "q1", "options": []any{map[string]any{"label": " "}, map[string]any{"label": "b"}}},
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, text, isErr := runAskUser(t, tool, context.Background(), tc.arg)
			if !isErr {
				t.Fatalf("expected error for %s, got %q", tc.name, text)
			}
		})
	}
}

func TestAskUserOutcomes(t *testing.T) {
	valid := map[string]any{
		"questions": []any{
			map[string]any{
				"id":          "auth",
				"question":    "Auth mechanism?",
				"options":     []any{map[string]any{"label": "JWT"}, map[string]any{"label": "Session"}},
				"allow_other": true,
			},
		},
	}

	// nil handler -> unavailable
	tool := &AskUserTool{}
	got, _, isErr := runAskUser(t, tool, context.Background(), valid)
	if isErr || got.Status != "unavailable" {
		t.Fatalf("nil handler got isErr=%v payload=%+v", isErr, got)
	}

	// ErrUserInputUnavailable -> unavailable
	tool.SetHandler(func(context.Context, UserInputRequest) (UserInputResponse, error) {
		return UserInputResponse{}, ErrUserInputUnavailable
	})
	got, _, isErr = runAskUser(t, tool, context.Background(), valid)
	if isErr || got.Status != "unavailable" {
		t.Fatalf("unavailable err got isErr=%v payload=%+v", isErr, got)
	}

	// answered
	tool.SetHandler(func(_ context.Context, req UserInputRequest) (UserInputResponse, error) {
		if req.RequestID == "" || req.ToolCallID != "tc-1" || len(req.Questions) != 1 || !req.Questions[0].AllowOther {
			t.Fatalf("unexpected request: %+v", req)
		}
		return UserInputResponse{Answers: []UserInputAnswer{{ID: "auth", Selected: "JWT"}}}, nil
	})
	got, _, isErr = runAskUser(t, tool, context.Background(), valid)
	if isErr || got.Status != "answered" || len(got.Answers) != 1 || got.Answers[0].Selected != "JWT" {
		t.Fatalf("answered got isErr=%v payload=%+v", isErr, got)
	}

	// user cancelled
	tool.SetHandler(func(context.Context, UserInputRequest) (UserInputResponse, error) {
		return UserInputResponse{Cancelled: true}, nil
	})
	got, _, isErr = runAskUser(t, tool, context.Background(), valid)
	if isErr || got.Status != "cancelled" || !strings.Contains(got.Reason, "user_cancelled") {
		t.Fatalf("cancelled got isErr=%v payload=%+v", isErr, got)
	}

	// timeout
	tool.SetTimeout(25 * time.Millisecond)
	tool.SetHandler(func(ctx context.Context, _ UserInputRequest) (UserInputResponse, error) {
		<-ctx.Done()
		return UserInputResponse{}, ctx.Err()
	})
	got, _, isErr = runAskUser(t, tool, context.Background(), valid)
	if isErr || got.Status != "cancelled" || got.Reason != "timeout" {
		t.Fatalf("timeout got isErr=%v payload=%+v", isErr, got)
	}

	// parent context cancellation
	tool.SetTimeout(2 * time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, _, isErr = runAskUser(t, tool, ctx, valid)
	if isErr || got.Status != "cancelled" || got.Reason != "cancelled" {
		t.Fatalf("parent cancel got isErr=%v payload=%+v", isErr, got)
	}
}
