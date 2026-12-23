package provider

import (
	"encoding/json"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

func float64Ptr(v float64) *float64 { return &v }

func TestSamplingParams_AllDriversMatrix(t *testing.T) {
	zero := 0.0
	topP := 0.85

	makeReq := func(thinking agentcore.ThinkingLevel, temp, tp *float64) CompletionRequest {
		return CompletionRequest{
			Model: "test-model",
			Context: LlmContext{
				Messages: agentcore.MessageList{
					agentcore.UserMessage{
						RoleField: agentcore.RoleUser,
						Content:   agentcore.ContentList{agentcore.NewTextContent("hi")},
					},
				},
			},
			Config: StreamConfig{
				APIKey:        "sk-test",
				ThinkingLevel: thinking,
				Temperature:   temp,
				TopP:          tp,
			},
		}
	}

	assertWire := func(t *testing.T, raw []byte, wantTemp *float64, wantTopP *float64) {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal payload: %v (%s)", err, raw)
		}
		gotT, hasT := m["temperature"]
		gotP, hasP := m["top_p"]
		if wantTemp == nil {
			if hasT {
				t.Errorf("temperature should be omitted, got %v (%s)", gotT, raw)
			}
		} else {
			if !hasT || gotT.(float64) != *wantTemp {
				t.Errorf("temperature = (%v, present=%v), want %v (%s)", gotT, hasT, *wantTemp, raw)
			}
		}
		if wantTopP == nil {
			if hasP {
				t.Errorf("top_p should be omitted, got %v (%s)", gotP, raw)
			}
		} else {
			if !hasP || gotP.(float64) != *wantTopP {
				t.Errorf("top_p = (%v, present=%v), want %v (%s)", gotP, hasP, *wantTopP, raw)
			}
		}
	}

	drivers := []struct {
		name   string
		encode func(CompletionRequest) ([]byte, error)
	}{
		{
			name: "openai-chat",
			encode: func(r CompletionRequest) ([]byte, error) {
				return encodeOpenAIRequest(r)
			},
		},
		{
			name: "openai-responses",
			encode: func(r CompletionRequest) ([]byte, error) {
				p := buildResponsesParams(r)
				return json.Marshal(p)
			},
		},
		{
			name: "anthropic",
			encode: func(r CompletionRequest) ([]byte, error) {
				return encodeAnthropicRequest(r, nil)
			},
		},
	}

	for _, drv := range drivers {
		t.Run(drv.name, func(t *testing.T) {
			// ThinkingOff emits explicit temperature=0.0 and top_p.
			rawOff, err := drv.encode(makeReq(agentcore.ThinkingOff, &zero, &topP))
			if err != nil {
				t.Fatal(err)
			}
			assertWire(t, rawOff, &zero, &topP)

			// Unset thinking emits temperature and top_p.
			rawUnset, err := drv.encode(makeReq("", float64Ptr(0.7), &topP))
			if err != nil {
				t.Fatal(err)
			}
			assertWire(t, rawUnset, float64Ptr(0.7), &topP)

			// ThinkingMedium skips temperature/top_p to avoid 400 conflict.
			rawMed, err := drv.encode(makeReq(agentcore.ThinkingMedium, &zero, &topP))
			if err != nil {
				t.Fatal(err)
			}
			assertWire(t, rawMed, nil, nil)

			// ThinkingHigh skips temperature/top_p.
			rawHigh, err := drv.encode(makeReq(agentcore.ThinkingHigh, float64Ptr(0.5), float64Ptr(0.9)))
			if err != nil {
				t.Fatal(err)
			}
			assertWire(t, rawHigh, nil, nil)

			// Nil params omitted even when thinking is off.
			rawNil, err := drv.encode(makeReq(agentcore.ThinkingOff, nil, nil))
			if err != nil {
				t.Fatal(err)
			}
			assertWire(t, rawNil, nil, nil)
		})
	}
}
