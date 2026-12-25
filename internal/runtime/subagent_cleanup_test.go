package runtime

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func TestSubAgentToolInvokesRunConfigCleanup(t *testing.T) {
	var cleaned atomic.Int32
	tool := NewSubAgentTool(SubAgentSpec{
		Name:         "worker",
		Description:  "test worker",
		SystemPrompt: "sys",
		Schema:       json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string"}},"required":["prompt"]}`),
		NewRunConfig: func() RunConfig {
			return RunConfig{
				LoopConfig: LoopConfig{
					Model:    "mock",
					Provider: "mock",
					Stream: func(_ context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
						s := provider.NewAssistantMessageEventStream(1)
						go func() {
							s.SetResult(agentcore.AssistantMessage{
								RoleField:  agentcore.RoleAssistant,
								Model:      model,
								Content:    agentcore.ContentList{agentcore.NewTextContent("done")},
								StopReason: agentcore.StopReasonEndTurn,
							})
							s.Close()
						}()
						return s, nil
					},
				},
				Cleanup: func() { cleaned.Add(1) },
			}
		},
	})
	_, err := tool.Execute(context.Background(), "call-1", json.RawMessage(`{"prompt":"hi"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if cleaned.Load() != 1 {
		t.Fatalf("Cleanup called %d times, want 1", cleaned.Load())
	}
}
