package goal

import (
	"context"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

type unknownTool struct {
	*agenttool.WriteTool
	name string
}

func (t unknownTool) Name() string { return t.name }

func TestPlanBoundariesAndApproval(t *testing.T) {
	var m Mode
	var cfg runtime.RunConfig
	base := agenttool.NewToolRegistry()
	cfg.Batch.Registry = base
	for _, tool := range []agentcore.AgentTool{&agenttool.ReadTool{}, &agenttool.WriteTool{}, &agenttool.BashTool{}, unknownTool{&agenttool.WriteTool{}, "semantic_edit"}, unknownTool{&agenttool.WriteTool{}, "task"}, unknownTool{&agenttool.WriteTool{}, "schedule_create"}} {
		if err := base.Register(tool); err != nil {
			t.Fatal(err)
		}
	}
	ac := &agentcore.AgentContext{Tools: base.List()}
	m.Command("/plan on")
	if _, prompt := m.Command("/plan proceed"); prompt != "" || !m.Plan {
		t.Fatal("no draft")
	}
	if _, prompt := m.Command("/goal skip"); prompt != "" {
		t.Fatal("goal escaped plan")
	}
	m.Configure(&cfg, ac)
	if len(ac.Tools) != 1 || ac.Tools[0].Name() != "read" {
		t.Fatal(ac.Tools)
	}
	for _, tool := range base.List() {
		if tool.Name() == "read" {
			continue
		}
		if _, ok := cfg.Batch.Registry.Get(tool.Name()); ok {
			t.Fatal(tool.Name())
		}
		results, _ := agenttool.ExecuteToolCalls(t.Context(), cfg.Batch, []agentcore.AgentToolCall{{ID: "x", Name: tool.Name(), Arguments: []byte("{}")}}, func(context.Context, agentcore.AgentEvent) error { return nil })
		if !results[0].IsError {
			t.Fatalf("executed %s", tool.Name())
		}
	}
	const draft = "!do not parse @file"
	cfg.OnTurnEnd(agentcore.TurnEndEvent{Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent(draft)}}})
	m.Finish()
	if len(ac.Tools) != len(base.List()) {
		t.Fatal("lost original tools")
	}
	m.Command("/plan off")
	if status, _ := m.Command("/plan status"); !strings.Contains(status, draft) {
		t.Fatal(status)
	}
	if _, p := m.Command("/plan proceed"); p == "" || strings.Contains(p, draft) || m.Plan {
		t.Fatal(p)
	}
	var next runtime.RunConfig
	m.Configure(&next, ac)
	msgs := next.TransformContext(t.Context(), nil)
	if !strings.Contains(agentcore.ContentToText(msgs[0].(agentcore.UserMessage).Content), draft) {
		t.Fatal(msgs)
	}
	m.Finish()
	if _, p := m.Command("/plan goal"); p == "" || !strings.Contains(m.State.Snapshot().Objective, draft) {
		t.Fatal(p)
	}
}

func TestGoalEvidence(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		fail, stale, mixed, want bool
	}{
		{"success", false, false, false, true}, {"failed", true, false, false, false}, {"stale", false, true, false, false}, {"mixed", false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m Mode
			m.Command("/goal fix")
			var cfg runtime.RunConfig
			ac := &agentcore.AgentContext{}
			m.Configure(&cfg, ac)
			cfg.OnTurnEnd(agentcore.TurnEndEvent{ToolResults: []agentcore.ToolResultMessage{{ToolName: "bash", IsError: tc.fail, Content: agentcore.ContentList{agentcore.NewTextContent("PASS checks")}}}})
			if tc.stale {
				cfg.OnTurnEnd(agentcore.TurnEndEvent{ToolResults: []agentcore.ToolResultMessage{{ToolName: "write"}}})
			}
			for _, bad := range []string{`{"summary":"ok"}`, `{"summary":"ok","evidence":"x"}`} {
				if cfg.Batch.Registry.Validate("goal_complete", []byte(bad)) == nil {
					t.Fatal("schema accepted missing or short evidence")
				}
			}
			args := []byte(`{"summary":"verified","evidence":"PASS"}`)
			msg := agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewToolCallContent("id", "goal_complete", args)}}
			if tc.mixed {
				msg.Content = append(msg.Content, agentcore.NewToolCallContent("id2", "write", nil))
			}
			ac.Messages = append(ac.Messages, msg)
			results, end := agenttool.ExecuteToolCalls(t.Context(), cfg.Batch, []agentcore.AgentToolCall{{ID: "id", Name: "goal_complete", Arguments: args}}, func(context.Context, agentcore.AgentEvent) error { return nil })
			if end != tc.want || (m.State.Snapshot().Status == agenttool.GoalComplete) != tc.want {
				t.Fatal(results, m.State.Snapshot())
			}
			m.Finish()
		})
	}
}

func TestGoalGuardsAcrossToolTurns(t *testing.T) {
	var m Mode
	m.Command("/goal --tokens 9 test")
	var cfg runtime.RunConfig
	ac := &agentcore.AgentContext{}
	m.Configure(&cfg, ac)
	turn := agentcore.TurnEndEvent{Message: agentcore.AssistantMessage{Usage: &agentcore.Usage{OutputTokens: 5}}, ToolResults: []agentcore.ToolResultMessage{{ToolName: "read"}}}
	cfg.OnTurnEnd(turn)
	if cfg.ShouldStopAfterTurn(t.Context(), ac) {
		t.Fatal("too early")
	}
	cfg.OnTurnEnd(turn)
	if !cfg.ShouldStopAfterTurn(t.Context(), ac) || m.State.Snapshot().Status != agenttool.GoalBudgetLimited {
		t.Fatal(m.State.Snapshot())
	}
	m.Finish()
	m.Command("/goal resume")
	if m.State.Snapshot().TokensUsed != 0 || !m.Interrupt("/goal pause") {
		t.Fatal(m.State.Snapshot())
	}
	m.Command("/goal resume")
	if !m.Interrupt("/goal cancel") {
		t.Fatal("cancel failed")
	}
	m.State.MarkComplete("late")
	if _, p := m.Command("/goal resume"); p != "" || m.State.Snapshot().Status != agenttool.GoalCanceled {
		t.Fatal(m.State.Snapshot())
	}
	if _, err := parseTokenBudget("9223372036854775807m"); err == nil {
		t.Fatal("budget overflow")
	}
}

func TestGoalRuntimeRequiresFreshEvidence(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "result.txt"), []byte("verified result"), 0600); err != nil {
		t.Fatal(err)
	}
	var m Mode
	_, prompt := m.Command("/goal verify file")
	ac := &agentcore.AgentContext{Messages: agentcore.MessageList{message(prompt)}}
	var cfg runtime.RunConfig
	cfg.Batch.Registry = agenttool.NewToolRegistry()
	if err := cfg.Batch.Registry.Register(&agenttool.ReadTool{Root: dir}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	cfg.Stream = func(ctx context.Context, model string, llm provider.LlmContext, settings provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		calls++
		if len(llm.Tools) != 3 {
			t.Errorf("unexpected tools: %v", llm.Tools)
		}
		tc := agentcore.NewToolCallContent("complete", "goal_complete", []byte(`{"summary":"verified file","evidence":"verified result"}`))
		if calls == 1 {
			tc.ID = "premature"
		}
		if calls == 2 {
			tc = agentcore.NewToolCallContent("check", "read", []byte(`{"path":"result.txt"}`))
		}
		msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonToolUse, Content: agentcore.ContentList{tc}}
		s := provider.NewAssistantMessageEventStream(1)
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
		return s, nil
	}
	m.Configure(&cfg, ac)
	stream := runtime.StartRun(t.Context(), ac, cfg)
	if _, err := runtime.DrainStream(t.Context(), stream, runtime.StreamHandler{}); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || m.State.Snapshot().Status != agenttool.GoalComplete {
		t.Fatal(calls, m.State.Snapshot(), ac.Messages)
	}
	m.Finish()
	if len(ac.Tools) != 0 {
		t.Fatal(ac.Tools)
	}
}
