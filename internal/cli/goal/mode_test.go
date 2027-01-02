package goal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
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
	gotTools := map[string]bool{}
	for _, tl := range ac.Tools {
		gotTools[tl.Name()] = true
	}
	if len(gotTools) != 2 || !gotTools["read"] || !gotTools["submit_plan"] {
		t.Fatalf("unexpected Plan tools: %v", ac.Tools)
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

func TestPlanStaleDraftRequiresConfirmationAfterFailedRevision(t *testing.T) {
	for _, stop := range []string{agentcore.StopReasonAborted, agentcore.StopReasonError, agentcore.StopReasonLength, "no-turn"} {
		t.Run(stop, func(t *testing.T) {
			var m Mode
			m.Command("/plan on")
			var cfg runtime.RunConfig
			ac := &agentcore.AgentContext{}
			m.Configure(&cfg, ac)
			cfg.OnTurnEnd(agentcore.TurnEndEvent{Message: agentcore.AssistantMessage{
				Content:    agentcore.ContentList{agentcore.NewTextContent("draft A step 1")},
				StopReason: agentcore.StopReasonEndTurn,
			}})
			if notice := m.Finish(); !strings.Contains(notice, "draft updated") || m.draftStale {
				t.Fatalf("first draft Finish = %q stale=%v", notice, m.draftStale)
			}

			m.Configure(&cfg, ac)
			if stop != "no-turn" {
				cfg.OnTurnEnd(agentcore.TurnEndEvent{Message: agentcore.AssistantMessage{
					Content:    agentcore.ContentList{agentcore.NewTextContent("partial draft B")},
					StopReason: stop,
				}})
			}
			if notice := m.Finish(); !strings.Contains(notice, "previous draft retained") || !m.draftStale {
				t.Fatalf("stale Finish = %q stale=%v", notice, m.draftStale)
			}

			// An unrelated command between warning and confirmation resets confirmation.
			notice, prompt := m.Command("/plan proceed")
			if prompt != "" || !m.Plan || !strings.Contains(notice, "previous version") {
				t.Fatalf("first proceed should warn and stay in plan mode: notice=%q prompt=%q plan=%v", notice, prompt, m.Plan)
			}
			m.Command("/plan status")
			notice, prompt = m.Command("/plan proceed")
			if prompt != "" || !m.Plan {
				t.Fatalf("proceed after status should re-ask confirmation: %q %q", notice, prompt)
			}
			notice, prompt = m.Command("/plan proceed")
			if prompt == "" || m.Plan || m.draftStale {
				t.Fatalf("second proceed should approve previous draft: %q %q plan=%v", notice, prompt, m.Plan)
			}
			m.Configure(&cfg, ac)
			msgs := cfg.TransformContext(t.Context(), nil)
			if !strings.Contains(agentcore.ContentToText(msgs[len(msgs)-1].(agentcore.UserMessage).Content), "draft A step 1") {
				t.Fatalf("approved instruction did not use draft A: %v", msgs)
			}
			m.Finish()

			// /plan goal also requires confirmation when draft is stale.
			m.Plan = true
			m.Command("/plan off")
			m.draftStale = true
			m.Plan = true
			_, prompt = m.Command("/plan goal")
			if prompt != "" || m.State.Snapshot().Status == agenttool.GoalActive {
				t.Fatal("stale /plan goal must not start goal before confirmation")
			}
			_, prompt = m.Command("/plan goal")
			if prompt == "" || !strings.Contains(m.State.Snapshot().Objective, "draft A step 1") {
				t.Fatalf("confirmed /plan goal should start goal with draft A: %q", prompt)
			}
			m.State.Clear()
			m.Plan = true

			// Normal /plan off still shows retained draft, and a later successful revision clears stale.
			m.Command("/plan off")
			if status, _ := m.Command("/plan status"); !strings.Contains(status, "draft A step 1") {
				t.Fatalf("plan status after off should include draft: %q", status)
			}
			m.Command("/plan on")
			m.Configure(&cfg, ac)
			cfg.OnTurnEnd(agentcore.TurnEndEvent{Message: agentcore.AssistantMessage{
				Content:    agentcore.ContentList{agentcore.NewTextContent("fresh draft B")},
				StopReason: agentcore.StopReasonEndTurn,
			}})
			if notice := m.Finish(); !strings.Contains(notice, "draft updated") || m.draftStale {
				t.Fatalf("successful revision should clear stale state: %q", notice)
			}
			if _, prompt := m.Command("/plan proceed"); prompt == "" || !strings.Contains(m.approved, "fresh draft B") {
				t.Fatalf("fresh draft should approve without double confirmation: prompt=%q approved=%q", prompt, m.approved)
			}
		})
	}
}

func TestPlanSubmitPlanPreservesStructuredDraftAcrossPlainTextQA(t *testing.T) {
	var m Mode
	var cfg runtime.RunConfig
	base := agenttool.NewToolRegistry()
	_ = base.Register(&agenttool.ReadTool{Root: t.TempDir()})
	cfg.Batch.Registry = base
	ac := &agentcore.AgentContext{Tools: base.List()}

	m.Command("/plan on")
	m.Configure(&cfg, ac)
	res, stop := agenttool.ExecuteToolCalls(t.Context(), cfg.Batch, []agentcore.AgentToolCall{{
		ID:        "sp-1",
		Name:      internalplan.SubmitPlanToolName,
		Arguments: []byte(`{"plan":"## Structured Plan\n- keep me"}`),
	}}, func(context.Context, agentcore.AgentEvent) error { return nil })
	if !stop || res[0].IsError {
		t.Fatalf("submit_plan failed: stop=%v res=%+v", stop, res)
	}
	if notice := m.Finish(); !strings.Contains(notice, "/plan proceed fresh") || !m.DraftStructured() || m.DraftStale() {
		t.Fatalf("unexpected submit_plan Finish: notice=%q struct=%v stale=%v", notice, m.DraftStructured(), m.DraftStale())
	}

	// Subsequent plain-text Q&A reply must NOT overwrite or mark the structured draft stale.
	m.Configure(&cfg, ac)
	cfg.OnTurnEnd(agentcore.TurnEndEvent{Message: agentcore.AssistantMessage{
		Content:    agentcore.ContentList{agentcore.NewTextContent("Here is a clarifying answer.")},
		StopReason: agentcore.StopReasonEndTurn,
	}})
	m.Finish()
	if !strings.Contains(m.Draft(), "Structured Plan") || m.DraftStale() || !m.DraftStructured() {
		t.Fatalf("plain-text Q&A clobbered structured draft: draft=%q stale=%v struct=%v", m.Draft(), m.DraftStale(), m.DraftStructured())
	}

	// Interrupting before OnTurnEnd fires (lastStop == "") must mark structured draft stale.
	m.Configure(&cfg, ac)
	m.Finish()
	if !m.DraftStale() || !strings.Contains(m.Draft(), "Structured Plan") {
		t.Fatalf("early abort without OnTurnEnd must mark structured draft stale: draft=%q stale=%v", m.Draft(), m.DraftStale())
	}
}
