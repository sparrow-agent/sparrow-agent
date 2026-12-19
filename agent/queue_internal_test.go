package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func TestRepairResumedMessagesAlignment(t *testing.T) {
	t.Run("trailing empty aborted assistant rewinds leafID", func(t *testing.T) {
		msgs := agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("u1")}},
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonAborted},
		}
		ids := []string{"e1", "e2"}
		gotMsgs, gotIDs, gotLeaf := repairResumedMessages(msgs, ids, "e2", 100)
		if len(gotMsgs) != 1 || len(gotIDs) != 1 || gotIDs[0] != "e1" || gotLeaf != "e1" {
			t.Fatalf("got len(msgs)=%d ids=%v leaf=%q, want 1 [e1] e1", len(gotMsgs), gotIDs, gotLeaf)
		}
	})

	t.Run("mid-history synthetic tool result shifts subsequent entryIDs", func(t *testing.T) {
		msgs := agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("u1")}},
			agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content: agentcore.ContentList{
					agentcore.NewToolCallContent("tc1", "alpha", json.RawMessage(`{}`)),
					agentcore.NewToolCallContent("tc2", "beta", json.RawMessage(`{}`)),
				},
			},
			agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "tc1", ToolName: "alpha"},
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("u2")}},
		}
		ids := []string{"e1", "e2", "e3", "e4"}
		gotMsgs, gotIDs, gotLeaf := repairResumedMessages(msgs, ids, "e4", 200)
		if len(gotMsgs) != 5 {
			t.Fatalf("len(gotMsgs) = %d, want 5", len(gotMsgs))
		}
		wantIDs := []string{"e1", "e2", "e3", "", "e4"}
		if len(gotIDs) != len(wantIDs) {
			t.Fatalf("gotIDs = %v, want %v", gotIDs, wantIDs)
		}
		for i := range wantIDs {
			if gotIDs[i] != wantIDs[i] {
				t.Fatalf("gotIDs[%d] = %q, want %q (all=%v)", i, gotIDs[i], wantIDs[i], gotIDs)
			}
		}
		if gotLeaf != "e4" {
			t.Fatalf("gotLeaf = %q, want e4", gotLeaf)
		}
	})

	t.Run("tail synthetic tool result stays beyond entryIDs for persistence", func(t *testing.T) {
		msgs := agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("u1")}},
			agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content: agentcore.ContentList{
					agentcore.NewToolCallContent("tc1", "alpha", json.RawMessage(`{}`)),
				},
			},
		}
		ids := []string{"e1", "e2"}
		gotMsgs, gotIDs, gotLeaf := repairResumedMessages(msgs, ids, "e2", 300)
		if len(gotMsgs) != 3 {
			t.Fatalf("len(gotMsgs) = %d, want 3", len(gotMsgs))
		}
		if len(gotIDs) != 2 || gotIDs[0] != "e1" || gotIDs[1] != "e2" || gotLeaf != "e2" {
			t.Fatalf("gotIDs=%v leaf=%q, want [e1 e2] e2", gotIDs, gotLeaf)
		}
	})
}

func TestRunPreservesBaseFollowUpHook(t *testing.T) {
	sess, err := New(WithModel("mock-model"), WithoutTools())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()

	turn := 0
	sess.runCfg.Stream = func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		turn++
		text := "first"
		if turn == 2 {
			text = "from-scheduler-followup"
		}
		s := provider.NewAssistantMessageEventStream(0)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{
				Message: agentcore.AssistantMessage{
					RoleField:  agentcore.RoleAssistant,
					Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
					StopReason: agentcore.StopReasonEndTurn,
				},
			})
			s.Close()
		}()
		return s, nil
	}

	delivered := false
	sess.runCfg.GetFollowUpMessages = func(_ context.Context, _ *agentcore.AgentContext) []agentcore.AgentMessage {
		if delivered {
			return nil
		}
		delivered = true
		return []agentcore.AgentMessage{
			agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   agentcore.ContentList{agentcore.NewTextContent("scheduled reminder")},
			},
		}
	}

	got, err := sess.Prompt(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if got != "from-scheduler-followup" {
		t.Fatalf("got = %q, want from-scheduler-followup", got)
	}
	if turn != 2 {
		t.Fatalf("turn = %d, want 2", turn)
	}
}
