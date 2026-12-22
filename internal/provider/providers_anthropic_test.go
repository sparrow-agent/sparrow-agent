// Tests for the Anthropic-Messages-protocol built-in providers (US-006, node
// #187): anthropic, minimax, minimax-cn. They assert the registry metadata
// (base_url, protocol, key env var) and that the constructed anthropic-compat
// driver attaches the auth header dictated by the provider's AuthScheme.
//
// No real network calls are made: the auth header is exercised by invoking the
// driver's authHeader func against a dummy *http.Request and inspecting the
// resulting headers (the same package can reach the unexported driver fields).
package provider

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// TestAnthropicProtocolProviderRegistrySpecs asserts the registry metadata for
// each Anthropic-Messages-protocol built-in: default base URL, wire protocol,
// and the key env var (via envAPIKey + t.Setenv).
func TestAnthropicProtocolProviderRegistrySpecs(t *testing.T) {
	cases := []struct {
		name        string
		wantBaseURL string
		wantEnv     string
	}{
		{"anthropic", "https://api.anthropic.com/v1", "ANTHROPIC_API_KEY"},
		{"minimax", "https://api.minimax.io/anthropic/v1", "MINIMAX_API_KEY"},
		{"minimax-cn", "https://api.minimaxi.com/anthropic/v1", "MINIMAX_CN_API_KEY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, ok := LookupProviderSpec(tc.name)
			if !ok {
				t.Fatalf("provider %q not found in registry", tc.name)
			}
			if spec.Protocol != ProtocolAnthropic {
				t.Errorf("protocol = %q, want %q", spec.Protocol, ProtocolAnthropic)
			}
			if spec.DefaultBaseURL != tc.wantBaseURL {
				t.Errorf("base_url = %q, want %q", spec.DefaultBaseURL, tc.wantBaseURL)
			}
			// Key resolution: the provider's key comes from tc.wantEnv.
			t.Setenv(tc.wantEnv, "SEKRET-"+tc.name)
			if got := envAPIKey(tc.name); got != "SEKRET-"+tc.name {
				t.Errorf("envAPIKey(%q) = %q, want key resolved from %s", tc.name, got, tc.wantEnv)
			}
		})
	}
}

// TestAnthropicProtocolProviderAuthHeader verifies that the driver built for
// each provider (the way resolveNamedProvider builds it: name + resolved
// base_url + spec.AuthScheme) targets the provider's base URL and sets the auth
// header matching its AuthScheme. anthropic/minimax/minimax-cn are all
// x-api-key + anthropic-version per pi's convention.
func TestAnthropicProtocolProviderAuthHeader(t *testing.T) {
	for _, name := range []string{"anthropic", "minimax", "minimax-cn"} {
		t.Run(name, func(t *testing.T) {
			spec, ok := LookupProviderSpec(name)
			if !ok {
				t.Fatalf("provider %q not found in registry", name)
			}
			p := NewAnthropicProtocolProvider(spec.Name, spec.DefaultBaseURL, spec.AuthScheme, nil)
			d, ok := p.(*anthropicCompatDriver)
			if !ok {
				t.Fatalf("provider %q is not an *anthropicCompatDriver", name)
			}
			if d.baseURL != spec.DefaultBaseURL {
				t.Errorf("baseURL = %q, want %q", d.baseURL, spec.DefaultBaseURL)
			}
			req, err := http.NewRequest(http.MethodPost, d.baseURL+"/messages", nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			d.authHeader(req, "SEKRET")
			assertAuthHeaderForScheme(t, req, spec.AuthScheme)
			if got := req.Header.Get("Authorization"); got != "" && spec.AuthScheme != AuthBearer {
				t.Errorf("unexpected Authorization header %q for x-api-key scheme", got)
			}
		})
	}
}

// TestAnthropicAuthSchemeSelection proves the auth-header mechanism itself:
// AuthBearer yields Authorization: Bearer, AuthXAPIKey yields x-api-key plus the
// anthropic-version header. This guarantees an anthropic-protocol provider can
// select either header shape from its registry AuthScheme.
func TestAnthropicAuthSchemeSelection(t *testing.T) {
	t.Run("bearer", func(t *testing.T) {
		p := NewAnthropicProtocolProvider("gw", "https://example.test/anthropic", AuthBearer, nil)
		req := newDummyReq(t)
		p.(*anthropicCompatDriver).authHeader(req, "SEKRET")
		if got := req.Header.Get("Authorization"); got != "Bearer SEKRET" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer SEKRET")
		}
		if got := req.Header.Get("x-api-key"); got != "" {
			t.Errorf("x-api-key = %q, want empty for bearer scheme", got)
		}
	})
	t.Run("x-api-key", func(t *testing.T) {
		p := NewAnthropicProtocolProvider("anthropic", "", AuthXAPIKey, nil)
		req := newDummyReq(t)
		p.(*anthropicCompatDriver).authHeader(req, "SEKRET")
		if got := req.Header.Get("x-api-key"); got != "SEKRET" {
			t.Errorf("x-api-key = %q, want %q", got, "SEKRET")
		}
		if got := req.Header.Get("anthropic-version"); got != anthropicAPIVersion {
			t.Errorf("anthropic-version = %q, want %q", got, anthropicAPIVersion)
		}
	})
	// A non-crashing fallback for unwired schemes (e.g. Bedrock's AuthAWS): must
	// not panic and defaults to the x-api-key convention.
	t.Run("fallback", func(t *testing.T) {
		p := NewAnthropicProtocolProvider("bedrock", "", AuthAWS, nil)
		req := newDummyReq(t)
		p.(*anthropicCompatDriver).authHeader(req, "SEKRET")
		if got := req.Header.Get("x-api-key"); got != "SEKRET" {
			t.Errorf("fallback x-api-key = %q, want %q", got, "SEKRET")
		}
	})
}

// TestNewAnthropicProviderUnchanged guards against regressing the direct
// Anthropic constructor: it must still default to the public endpoint and use
// x-api-key + anthropic-version.
func TestNewAnthropicProviderUnchanged(t *testing.T) {
	d, ok := NewAnthropicProvider("", nil).(*anthropicCompatDriver)
	if !ok {
		t.Fatal("NewAnthropicProvider did not return *anthropicCompatDriver")
	}
	if d.baseURL != anthropicBaseURL {
		t.Errorf("baseURL = %q, want %q", d.baseURL, anthropicBaseURL)
	}
	req := newDummyReq(t)
	d.authHeader(req, "SEKRET")
	if got := req.Header.Get("x-api-key"); got != "SEKRET" {
		t.Errorf("x-api-key = %q, want %q", got, "SEKRET")
	}
	if got := req.Header.Get("anthropic-version"); got != anthropicAPIVersion {
		t.Errorf("anthropic-version = %q, want %q", got, anthropicAPIVersion)
	}
}

func newDummyReq(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://example.test/messages", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	return req
}

func assertAuthHeaderForScheme(t *testing.T, req *http.Request, scheme string) {
	t.Helper()
	if scheme == AuthBearer {
		if got := req.Header.Get("Authorization"); got != "Bearer SEKRET" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer SEKRET")
		}
		return
	}
	if got := req.Header.Get("x-api-key"); got != "SEKRET" {
		t.Errorf("x-api-key = %q, want %q", got, "SEKRET")
	}
	if got := req.Header.Get("anthropic-version"); got != anthropicAPIVersion {
		t.Errorf("anthropic-version = %q, want %q", got, anthropicAPIVersion)
	}
}

// TestEncodeAnthropicRequestIncludesModel guards a required field of the
// Anthropic Messages API: the request body must carry the "model" id. Omitting
// it makes the public API return 400 and OpenAI-compatible gateways return an
// empty/error response, which the SSE decoder silently turns into an empty
// assistant turn — a confusing "no output, no error" failure.
func TestEncodeAnthropicRequestIncludesModel(t *testing.T) {
	req := CompletionRequest{
		Model: "claude-opus-4-8",
	}
	body, err := encodeAnthropicRequest(req, nil)
	if err != nil {
		t.Fatalf("encodeAnthropicRequest: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if got, ok := decoded["model"]; !ok {
		t.Fatalf("request body missing required \"model\" field; keys=%v", keysOf(decoded))
	} else if got != "claude-opus-4-8" {
		t.Errorf("model = %v, want claude-opus-4-8", got)
	}
}

func keysOf(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// TestEncodeAnthropicMessageToolUseInputAlwaysObject verifies that replaying
// AssistantMessage ToolCallContent blocks via encodeAnthropicRequest always
// emits a JSON object for tool_use.input (never null, string, array, or scalar),
// even when Arguments came from a truncated/malformed stream or a reloaded
// session where ToolCallContent.MarshalJSON wrapped invalid bytes in a string.
func TestEncodeAnthropicMessageToolUseInputAlwaysObject(t *testing.T) {
	cases := []struct {
		name     string
		args     json.RawMessage
		wantJSON string
	}{
		{
			name:     "valid object",
			args:     json.RawMessage(`{"command":"ls -la"}`),
			wantJSON: `{"command":"ls -la"}`,
		},
		{
			name:     "empty object",
			args:     json.RawMessage(`{}`),
			wantJSON: `{}`,
		},
		{
			name:     "nil arguments",
			args:     nil,
			wantJSON: `{}`,
		},
		{
			name:     "whitespace arguments",
			args:     json.RawMessage("  \n\t "),
			wantJSON: `{}`,
		},
		{
			name:     "truncated JSON",
			args:     json.RawMessage(`{"command":"ls`),
			wantJSON: `{}`,
		},
		{
			name:     "malformed trailing tokens",
			args:     json.RawMessage(`{"a":1} trailing`),
			wantJSON: `{}`,
		},
		{
			name:     "json null",
			args:     json.RawMessage(`null`),
			wantJSON: `{}`,
		},
		{
			name:     "reloaded invalid string",
			args:     json.RawMessage(`"{\"broken"`),
			wantJSON: `{}`,
		},
		{
			name:     "json array",
			args:     json.RawMessage(`[1,2]`),
			wantJSON: `{}`,
		},
		{
			name:     "json number",
			args:     json.RawMessage(`42`),
			wantJSON: `{}`,
		},
		{
			name:     "json boolean",
			args:     json.RawMessage(`true`),
			wantJSON: `{}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := CompletionRequest{
				Model: "claude-sonnet-4-5",
				Context: LlmContext{
					Messages: agentcore.MessageList{
						agentcore.AssistantMessage{
							RoleField: agentcore.RoleAssistant,
							Content: agentcore.ContentList{
								agentcore.NewToolCallContent("call_1", "bash", tc.args),
							},
						},
					},
				},
			}
			body, err := encodeAnthropicRequest(req, nil)
			if err != nil {
				t.Fatalf("encodeAnthropicRequest: %v", err)
			}

			var wire struct {
				Messages []struct {
					Role    string `json:"role"`
					Content []struct {
						Type  string          `json:"type"`
						ID    string          `json:"id"`
						Name  string          `json:"name"`
						Input json.RawMessage `json:"input"`
					} `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &wire); err != nil {
				t.Fatalf("unmarshal wire body: %v\nbody=%s", err, body)
			}
			if len(wire.Messages) != 1 || len(wire.Messages[0].Content) != 1 {
				t.Fatalf("unexpected encoded message shape: %s", body)
			}
			block := wire.Messages[0].Content[0]
			if block.Type != "tool_use" {
				t.Fatalf("block.Type = %q, want tool_use", block.Type)
			}
			if string(block.Input) != tc.wantJSON {
				t.Errorf("tool_use.input = %s, want %s", block.Input, tc.wantJSON)
			}
			var obj map[string]any
			if err := json.Unmarshal(block.Input, &obj); err != nil || obj == nil {
				t.Errorf("tool_use.input %s is not a JSON object (err=%v)", block.Input, err)
			}
		})
	}
}

func TestEncodeAnthropicParallelToolResultsAndError(t *testing.T) {
	req := CompletionRequest{
		Model: "claude-opus-4-8",
		Context: LlmContext{
			Messages: []agentcore.Message{
				agentcore.UserMessage{
					RoleField: agentcore.RoleUser,
					Content:   agentcore.ContentList{agentcore.NewTextContent("run tools")},
				},
				agentcore.AssistantMessage{
					RoleField: agentcore.RoleAssistant,
					Content: agentcore.ContentList{
						agentcore.NewToolCallContent("c1", "read", json.RawMessage(`{"path":"a"`)),
						agentcore.NewToolCallContent("c2", "bash", json.RawMessage(`{"command":"false"}`)),
					},
				},
				agentcore.ToolResultMessage{
					RoleField:  agentcore.RoleToolResult,
					ToolCallID: "c1",
					ToolName:   "read",
					Content:    agentcore.ContentList{agentcore.NewTextContent("missing")},
					IsError:    true,
				},
				agentcore.ToolResultMessage{
					RoleField:  agentcore.RoleToolResult,
					ToolCallID: "c2",
					ToolName:   "bash",
					Content:    agentcore.ContentList{agentcore.NewTextContent("ok")},
				},
			},
		},
	}
	body, err := encodeAnthropicRequest(req, nil)
	if err != nil {
		t.Fatalf("encodeAnthropicRequest: %v", err)
	}
	var generic struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &generic); err != nil {
		t.Fatalf("unmarshal generic: %v", err)
	}
	if len(generic.Messages) != 3 {
		t.Fatalf("got %d messages, want 3 (user, assistant, coalesced tool_results): %s", len(generic.Messages), body)
	}
	resultBlocks := generic.Messages[2].Content.([]any)
	if len(resultBlocks) != 2 {
		t.Fatalf("expected 2 coalesced tool_result blocks, got %d", len(resultBlocks))
	}
	firstRes := resultBlocks[0].(map[string]any)
	if firstRes["is_error"] != true {
		t.Fatalf("first tool_result is_error = %#v, want true", firstRes["is_error"])
	}
	secondRes := resultBlocks[1].(map[string]any)
	if _, hasErr := secondRes["is_error"]; hasErr {
		t.Fatalf("second tool_result unexpectedly set is_error = %#v", secondRes["is_error"])
	}
}
