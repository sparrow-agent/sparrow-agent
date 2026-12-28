package runtime

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/subagentstatus"
)

func TestTaskResolveRunConfigAndProgressModelDone(t *testing.T) {
	child := &fauxProvider{
		name:   "faux-child",
		models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns:  []fauxTurn{toolCallTurn("t1", "read", `{}`), textTurn("done report")},
	}
	readTool := execTool{
		name: "read",
		run: func(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
			return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("body")}}, nil
		},
	}
	var gotReq SubAgentModelRequest
	resolver := func(req SubAgentModelRequest) (RunConfig, error) {
		gotReq = req
		reg := agenttool.NewToolRegistry()
		_ = reg.Register(readTool)
		return RunConfig{
			LoopConfig: LoopConfig{Model: req.Model, Provider: "faux-child", Stream: provider.StreamFnFromProvider(child)},
			Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
		}, nil
	}
	tool := NewTaskToolWithOptions(func() RunConfig { return RunConfig{} }, nil, TaskToolOptions{ResolveRunConfig: resolver})

	tracker := subagentstatus.NewWithOptions(subagentstatus.Options{Path: t.TempDir() + "/snap.json", Session: "s1", PID: 12345})
	defer tracker.Close()

	var mu sync.Mutex
	var events []agentcore.SubAgentProgressEvent
	ctx := agentcore.WithProgressEmitter(context.Background(), func(_ context.Context, ev agentcore.AgentEvent) error {
		if p, ok := ev.(agentcore.SubAgentProgressEvent); ok {
			mu.Lock()
			events = append(events, p)
			mu.Unlock()
		}
		return nil
	})
	ctx = subagentstatus.WithTracker(ctx, tracker)

	res, err := tool.Execute(ctx, "call-xyz", json.RawMessage(`{"prompt":"go","model":"other-model@high","thinking_level":"low"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if agentcore.ContentToText(res.Content) != "done report" {
		t.Fatalf("result = %q", agentcore.ContentToText(res.Content))
	}
	if gotReq.Model != "other-model@high" || gotReq.ThinkingLevel != "low" {
		t.Fatalf("resolver request = %+v", gotReq)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 2 {
		t.Fatalf("expected progress events, got %d", len(events))
	}
	var sawDone bool
	for _, ev := range events {
		if ev.Model != "other-model@high" {
			t.Errorf("progress event missing model: %+v", ev)
		}
		if ev.Done {
			sawDone = true
			if ev.Activity == "" {
				t.Errorf("Done event has empty Activity: %+v", ev)
			}
		}
	}
	if !sawDone {
		t.Fatal("no terminal Done progress event emitted")
	}

	snap := tracker.Snapshot()
	if len(snap.Subagents) != 1 || snap.Subagents[0].State != subagentstatus.StateDone || snap.Subagents[0].Model != "other-model@high" || snap.Subagents[0].End == 0 {
		t.Fatalf("tracker snapshot = %+v", snap.Subagents)
	}
}

func TestTaskTrackerMarksFailure(t *testing.T) {
	child := &fauxProvider{
		name:   "faux-child",
		models: []provider.Model{{Provider: "faux-child", ID: "child"}},
		turns:  []fauxTurn{textTurn("")},
	}
	// Drive a cancelled context so child run aborts.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tracker := subagentstatus.NewWithOptions(subagentstatus.Options{Path: t.TempDir() + "/s.json", Session: "s2", PID: 12346})
	defer tracker.Close()
	ctx = subagentstatus.WithTracker(ctx, tracker)

	tool := NewTaskToolWithOptions(func() RunConfig {
		return RunConfig{LoopConfig: LoopConfig{Model: "child", Stream: provider.StreamFnFromProvider(child)}}
	}, nil, TaskToolOptions{})
	_, err := tool.Execute(ctx, "c-fail", json.RawMessage(`{"prompt":"x"}`), nil)
	if err == nil && ctx.Err() == nil {
		t.Fatal("expected error on cancelled context")
	}
	snap := tracker.Snapshot()
	if len(snap.Subagents) != 1 || snap.Subagents[0].State != subagentstatus.StateFailed {
		t.Fatalf("tracker state = %+v, want failed", snap.Subagents)
	}

}
