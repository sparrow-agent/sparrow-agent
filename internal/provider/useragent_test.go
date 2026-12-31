// Tests for the User-Agent sparrow sends. Gateways in front of providers tell
// callers apart by it, so it has to be present on every request shape sparrow
// makes, not just one.
package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

func TestSetVersionFillsUserAgent(t *testing.T) {
	t.Cleanup(func() { SetVersion("dev") })

	if got := UserAgent(); got != "sparrow/dev" {
		t.Errorf("default UserAgent = %q, want sparrow/dev", got)
	}
	SetVersion("0.5.0")
	if got := UserAgent(); got != "sparrow/0.5.0" {
		t.Errorf("UserAgent = %q, want sparrow/0.5.0", got)
	}
	// A source build reports version "dev" rather than an empty "sparrow/".
	for _, v := range []string{"", "   "} {
		SetVersion(v)
		if got := UserAgent(); got != "sparrow/dev" {
			t.Errorf("SetVersion(%q) -> UserAgent %q, want sparrow/dev", v, got)
		}
	}
}

func TestChatCompletionsSendsUserAgent(t *testing.T) {
	t.Cleanup(func() { SetVersion("dev") })
	SetVersion("0.5.0")
	cs := newCaptureServer(t, openaiToolCallSSE)
	p := NewOpenRouterProvider(cs.srv.URL, []Model{{Provider: "openrouter", ID: "openai/gpt-4o"}})

	stream, err := p.StreamCompletion(context.Background(), CompletionRequest{
		Model: "openai/gpt-4o",
		Context: LlmContext{Messages: agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
		}},
		Config: StreamConfig{APIKey: "sk-test"},
	})
	if err != nil {
		t.Fatalf("StreamCompletion: %v", err)
	}
	drainStream(t, stream)

	if got := cs.headers.Get("User-Agent"); got != "sparrow/0.5.0" {
		t.Errorf("User-Agent = %q, want sparrow/0.5.0", got)
	}
}

func TestAnthropicMessagesSendsUserAgent(t *testing.T) {
	t.Cleanup(func() { SetVersion("dev") })
	SetVersion("0.5.0")
	cs := newCaptureServer(t, "")
	p := NewAnthropicProvider(cs.srv.URL, nil)

	stream, err := p.StreamCompletion(context.Background(), CompletionRequest{
		Model: "claude-sonnet-4",
		Context: LlmContext{Messages: agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
		}},
		Config: StreamConfig{APIKey: "sk-ant-test"},
	})
	if err != nil {
		t.Fatalf("StreamCompletion: %v", err)
	}
	drainStream(t, stream)

	if cs.path != "/messages" {
		t.Errorf("path = %q, want /messages", cs.path)
	}
	if got := cs.headers.Get("User-Agent"); got != "sparrow/0.5.0" {
		t.Errorf("User-Agent = %q, want sparrow/0.5.0", got)
	}
}

func TestResponsesSendsUserAgent(t *testing.T) {
	t.Cleanup(func() { SetVersion("dev") })
	SetVersion("0.5.0")
	var gotUA string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotUA = r.Header.Get("User-Agent")
		return sseResponse(completedFrame("ok", "resp_1", "gpt-5", 1, 1)), nil
	})
	d := newResponsesTestDriver("https://api.openai.test/v1", rt)

	stream, err := d.StreamCompletion(context.Background(), CompletionRequest{
		Model:   "gpt-5",
		Context: LlmContext{Messages: agentcore.MessageList{userMsg("hi")}},
		Config:  StreamConfig{APIKey: "sk-test"},
	})
	if err != nil {
		t.Fatalf("StreamCompletion: %v", err)
	}
	drain(t, stream)

	// The SDK sends "OpenAI/Go <version>" unless overridden; sparrow's own must win.
	if gotUA != "sparrow/0.5.0" {
		t.Errorf("User-Agent = %q, want sparrow/0.5.0", gotUA)
	}
}

func TestModelDiscoverySendsUserAgent(t *testing.T) {
	t.Cleanup(func() { SetVersion("dev") })
	SetVersion("0.5.0")
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.3"}]}`))
	}))
	defer srv.Close()

	if _, err := FetchRemoteModels(context.Background(), srv.URL+"/v1", "openai", "test-key"); err != nil {
		t.Fatalf("FetchRemoteModels: %v", err)
	}
	if gotUA != "sparrow/0.5.0" {
		t.Errorf("User-Agent = %q, want sparrow/0.5.0", gotUA)
	}
}
