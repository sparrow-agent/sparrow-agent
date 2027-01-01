package provider

import (
	"encoding/json"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// TestEncodeOpenAIMessageSkipsEmptyAssistant verifies assistant turns that
// would serialize as {"role":"assistant","content":""} without tool_calls are
// omitted (or given a non-empty placeholder when they still carry content such
// as an image) so strict gateways like Kimi/Moonshot do not reject the whole
// conversation with "role 'assistant' must not be empty" (#297).
func TestEncodeOpenAIMessageSkipsEmptyAssistant(t *testing.T) {
	cases := []struct {
		name    string
		msg     agentcore.AssistantMessage
		wantLen int
	}{
		{
			name: "thinking-only aborted mid-history",
			msg: agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				Content:    agentcore.ContentList{agentcore.NewThinkingContent("halfway through a thought")},
				StopReason: agentcore.StopReasonAborted,
			},
			wantLen: 0,
		},
		{
			name: "length-truncated thinking-only turn",
			msg: agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				Content:    agentcore.ContentList{agentcore.NewThinkingContent("planning...")},
				StopReason: agentcore.StopReasonLength,
			},
			wantLen: 0,
		},
		{
			name:    "completely empty content error turn",
			msg:     agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonError},
			wantLen: 0,
		},
		{
			name: "empty-string text block",
			msg: agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				Content:    agentcore.ContentList{agentcore.NewTextContent("")},
				StopReason: agentcore.StopReasonEndTurn,
			},
			wantLen: 0,
		},
		{
			name: "image-only assistant gets placeholder text",
			msg: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content:   agentcore.ContentList{agentcore.NewImageContent("QQ==", "image/png")},
			},
			wantLen: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := encodeOpenAIMessage(tc.msg)
			if len(got) != tc.wantLen {
				t.Fatalf("encodeOpenAIMessage returned %d entries, want %d: %+v", len(got), tc.wantLen, got)
			}
			if len(got) == 1 {
				s, ok := got[0].Content.(string)
				if !ok || s == "" {
					t.Fatalf("content = %#v, want non-empty string", got[0].Content)
				}
			}
		})
	}
}

// TestEncodeOpenAIRequestMidHistoryThinkingOnlyAssistant verifies a thinking-
// only aborted assistant followed by later user turns is dropped from the wire
// messages array rather than emitted as an empty assistant message (#297).
func TestEncodeOpenAIRequestMidHistoryThinkingOnlyAssistant(t *testing.T) {
	req := CompletionRequest{
		Model: "k3.2-flash",
		Context: LlmContext{
			SystemPrompt: "you are helpful",
			Messages: agentcore.MessageList{
				agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("first")}},
				agentcore.AssistantMessage{
					RoleField:  agentcore.RoleAssistant,
					Content:    agentcore.ContentList{agentcore.NewThinkingContent("cut off mid-thought")},
					StopReason: agentcore.StopReasonAborted,
				},
				agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("continue")}},
			},
		},
	}

	body, err := encodeOpenAIRequest(req)
	if err != nil {
		t.Fatalf("encodeOpenAIRequest: %v", err)
	}
	var decoded struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	// system + first user + continue user = 3 messages; the thinking-only
	// aborted assistant must not be present.
	if len(decoded.Messages) != 3 {
		t.Fatalf("messages = %+v, want 3 entries (empty assistant dropped)", decoded.Messages)
	}
	for i, m := range decoded.Messages {
		if m.Role == "assistant" {
			t.Errorf("messages[%d] is unexpected assistant with content %s", i, string(m.Content))
		}
	}
}
