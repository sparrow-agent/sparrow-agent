package hooks

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestHookConfigValidateTypes(t *testing.T) {
	cases := []struct {
		name string
		h    HookConfig
		ok   bool
	}{
		{"default command", HookConfig{Command: "true"}, true},
		{"explicit command", HookConfig{Type: "command", Command: "echo hi"}, true},
		{"command missing body", HookConfig{Type: "command"}, false},
		{"prompt valid", HookConfig{Type: "prompt", Prompt: "judge"}, true},
		{"prompt case and space", HookConfig{Type: " Prompt ", Prompt: "judge"}, true},
		{"prompt missing prompt", HookConfig{Type: "prompt"}, false},
		{"prompt with only command", HookConfig{Type: "prompt", Command: "true"}, false},
		{"agent valid", HookConfig{Type: "agent", Prompt: "inspect"}, true},
		{"agent missing prompt", HookConfig{Type: "agent"}, false},
		{"unknown type", HookConfig{Type: "shell", Command: "true"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.h.Validate(); (err == nil) != tc.ok {
				t.Fatalf("Validate() = %v, want ok=%v", err, tc.ok)
			}
		})
	}
	if got := (HookConfig{Type: " Prompt "}).EffectiveType(); got != PromptType {
		t.Fatalf("EffectiveType = %q", got)
	}
}

func TestParseModelOutput(t *testing.T) {
	cases := []struct {
		name string
		in   string
		ok   bool
		want string
	}{
		{"plain", `{"decision":"block","reason":"bad"}`, true, "bad"},
		{"fenced", "```json\n{\"decision\":\"block\",\"reason\":\"fenced\"}\n```", true, "fenced"},
		{"inline fenced", "```json {\"decision\":\"block\",\"reason\":\"inline\"}```", true, "inline"},
		{"prose with braces in string", `Here: {"reason":"brace { and } and \" escaped","decision":"approve"} done`, true, `brace { and } and " escaped`},
		{"two objects takes first", `{"decision":"block","reason":"first"} {"decision":"approve"}`, true, "first"},
		{"non json", "I would approve this change.", false, ""},
		{"unbalanced", `{"decision":"block"`, false, ""},
		{"empty", "", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, ok := ParseModelOutput(tc.in)
			if ok != tc.ok || (ok && out.Reason != tc.want) {
				t.Fatalf("ParseModelOutput(%q) = (%+v, %v), want reason %q ok=%v", tc.in, out, ok, tc.want, tc.ok)
			}
		})
	}
}

type stubEvaluator struct {
	calls []HookConfig
	fn    func(HookConfig) (HookOutput, error)
}

func (s *stubEvaluator) Evaluate(_ context.Context, h HookConfig, _ HookInput) (HookOutput, error) {
	s.calls = append(s.calls, h)
	return s.fn(h)
}

func TestDispatcherModelHooks(t *testing.T) {
	set := HookSet{
		"PreToolUse": {{Matcher: "bash", Hooks: []HookConfig{
			{Type: "prompt", Prompt: "check"},
			{Type: "command", Command: "echo '{\"additionalContext\":\"cmd-ran\"}'"},
		}}},
	}
	d := NewDispatcher(set, t.TempDir(), nil)
	ev := &stubEvaluator{fn: func(HookConfig) (HookOutput, error) {
		return HookOutput{Decision: "block", Reason: "model said no"}, nil
	}}
	d.SetEvaluator(ev)
	dec := d.Dispatch(context.Background(), "PreToolUse", "bash", HookInput{ToolInput: []byte(`{"command":"ls"}`)})
	if !dec.Block || dec.Reason != "model said no" || len(ev.calls) != 1 {
		t.Fatalf("model block = %+v calls=%d", dec, len(ev.calls))
	}

	// A command hook mixed before a failing model hook continues (fail-open).
	warn := &strings.Builder{}
	d2 := NewDispatcher(HookSet{"UserPromptSubmit": {{Hooks: []HookConfig{
		{Command: "echo '{\"additionalContext\":\"first\"}'"},
		{Type: "prompt", Prompt: "broken"},
		{Command: "echo '{\"additionalContext\":\"last\"}'"},
	}}}}, t.TempDir(), warn)
	d2.SetEvaluator(&stubEvaluator{fn: func(HookConfig) (HookOutput, error) {
		return HookOutput{}, errors.New("parse failure")
	}})
	dec2 := d2.Dispatch(context.Background(), "UserPromptSubmit", "", HookInput{})
	if dec2.Block || !strings.Contains(dec2.AdditionalContext, "first") || !strings.Contains(dec2.AdditionalContext, "last") {
		t.Fatalf("fail-open merge = %+v", dec2)
	}
	if !strings.Contains(warn.String(), "parse failure") {
		t.Fatalf("expected warning for evaluator failure, got %q", warn.String())
	}

	// Without an evaluator prompt hooks warn and skip rather than panic.
	warn3 := &strings.Builder{}
	d3 := NewDispatcher(HookSet{"UserPromptSubmit": {{Hooks: []HookConfig{{Type: "agent", Prompt: "x"}}}}}, t.TempDir(), warn3)
	dec3 := d3.Dispatch(context.Background(), "UserPromptSubmit", "", HookInput{})
	if dec3.Block || !strings.Contains(warn3.String(), "no model evaluator") {
		t.Fatalf("missing evaluator: dec=%+v warn=%q", dec3, warn3.String())
	}
}
