package agentcore

import (
	"encoding/json"
	"testing"
)

func TestRepairUnclosedToolCalls(t *testing.T) {
	t.Run("empty list unchanged", func(t *testing.T) {
		if got := RepairUnclosedToolCalls(nil, 100); got != nil {
			t.Fatalf("got %+v, want nil", got)
		}
	})

	t.Run("trims trailing empty aborted assistant message", func(t *testing.T) {
		msgs := MessageList{
			UserMessage{RoleField: RoleUser, Content: ContentList{NewTextContent("hi")}},
			AssistantMessage{RoleField: RoleAssistant, StopReason: StopReasonAborted},
		}
		got := RepairUnclosedToolCalls(msgs, 123)
		if len(got) != 1 {
			t.Fatalf("len = %d, want 1: %+v", len(got), got)
		}
		if got[0].Role() != RoleUser {
			t.Fatalf("got[0].Role() = %q, want user", got[0].Role())
		}
	})

	t.Run("preserves trailing aborted assistant message with partial text", func(t *testing.T) {
		msgs := MessageList{
			UserMessage{RoleField: RoleUser, Content: ContentList{NewTextContent("hi")}},
			AssistantMessage{
				RoleField:  RoleAssistant,
				Content:    ContentList{NewTextContent("partial")},
				StopReason: StopReasonAborted,
			},
		}
		got := RepairUnclosedToolCalls(msgs, 123)
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2: %+v", len(got), got)
		}
	})

	t.Run("fills missing tool results in call order and is idempotent", func(t *testing.T) {
		msgs := MessageList{
			UserMessage{RoleField: RoleUser, Content: ContentList{NewTextContent("run tools")}},
			AssistantMessage{
				RoleField: RoleAssistant,
				Content: ContentList{
					NewToolCallContent("tc_1", "alpha", json.RawMessage(`{}`)),
					NewToolCallContent("tc_2", "beta", json.RawMessage(`{}`)),
					NewToolCallContent("tc_3", "gamma", json.RawMessage(`{}`)),
				},
				StopReason: StopReasonToolUse,
			},
			ToolResultMessage{
				RoleField:  RoleToolResult,
				ToolCallID: "tc_1",
				ToolName:   "alpha",
				Content:    ContentList{NewTextContent("ok")},
			},
			UserMessage{RoleField: RoleUser, Content: ContentList{NewTextContent("next")}},
		}

		repaired := RepairUnclosedToolCalls(msgs, 999)
		if len(repaired) != 6 {
			t.Fatalf("len = %d, want 6: %+v", len(repaired), repaired)
		}
		// Expected order: user, assistant, tc_1, tc_2(aborted), tc_3(aborted), user("next").
		tr2, ok := repaired[3].(ToolResultMessage)
		if !ok || tr2.ToolCallID != "tc_2" || tr2.ToolName != "beta" || !tr2.IsError || tr2.Timestamp != 999 {
			t.Fatalf("repaired[3] = %+v, want aborted ToolResult for tc_2", repaired[3])
		}
		tr3, ok := repaired[4].(ToolResultMessage)
		if !ok || tr3.ToolCallID != "tc_3" || tr3.ToolName != "gamma" || !tr3.IsError || tr3.Timestamp != 999 {
			t.Fatalf("repaired[4] = %+v, want aborted ToolResult for tc_3", repaired[4])
		}
		if repaired[5].Role() != RoleUser {
			t.Fatalf("repaired[5].Role() = %q, want user", repaired[5].Role())
		}

		// Second call must be a no-op.
		again := RepairUnclosedToolCalls(repaired, 1000)
		if len(again) != len(repaired) {
			t.Fatalf("not idempotent: len %d != %d", len(again), len(repaired))
		}
	})
}
