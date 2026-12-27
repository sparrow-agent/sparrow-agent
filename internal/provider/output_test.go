package provider

import (
	"encoding/json"
	"testing"
)

func TestOutputParametersByProtocol(t *testing.T) {
	req := CompletionRequest{Model: "m", Config: StreamConfig{MaxOutputTokens: 2048, ServiceTier: "priority", ThinkingLevel: "high"}}
	req.Config.Extra = map[string]any{"max_tokens": 4096}
	if maxOutputTokensFor(req) != 2048 {
		t.Fatal("larger request hint superseded model limit")
	}
	req.Config.Extra["max_tokens"] = float64(1536)
	a, err := encodeAnthropicRequest(req, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := encodeOpenAIRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	r, err := json.Marshal(buildResponsesParams(req))
	if err != nil {
		t.Fatal(err)
	}
	for key, body := range map[string][]byte{"max_tokens": a, "max_completion_tokens": c, "max_output_tokens": r} {
		var obj map[string]any
		if json.Unmarshal(body, &obj) != nil || obj[key] != float64(1536) {
			t.Fatal(key, string(body))
		}
		if key == "max_tokens" {
			if obj["service_tier"] != nil || obj["thinking"].(map[string]any)["budget_tokens"].(float64) >= 1536 {
				t.Fatal(string(body))
			}
		} else if obj["service_tier"] != "priority" {
			t.Fatal(key, string(body))
		}
	}
}
