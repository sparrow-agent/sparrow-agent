package swarm

import (
	"context"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func TestLLMResolverCustomParentGatewayKeyNotSentToDefaultEndpoint(t *testing.T) {
	cfg := pubconfig.Config{
		Models: []pubconfig.ModelEntry{
			// Unconnected entry with explicit builtin provider: entryRouting gives
			// baseURL="" (official default endpoint), unlike parent custom gateway.
			{ID: "official-model", Provider: "openai"},
		},
	}
	envMap := map[string]string{"OPENAI_API_KEY": "env-official-key"}
	parent := ParentLLM{
		Model: "m-parent", ProviderName: "openai", BaseURL: "https://gw.example/v1", Protocol: "openai",
		Stream: func(context.Context, string, provider.LlmContext, provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			return nil, nil
		},
		GetAPIKey: func(context.Context, string) string { return "PARENT-GATEWAY-KEY" },
	}
	r := NewLLMResolver(func() ParentLLM { return parent }, cfg, func(k string) string { return envMap[k] })
	r.SetStreamOverrideForTest(func(res ResolvedLLM) provider.StreamFn {
		return func(context.Context, string, provider.LlmContext, provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			return nil, nil
		}
	})

	// Override to unconnected [[models]] entry resolves baseURL="" -> must NOT
	// reuse parent's custom-gateway key.
	res, err := r.Resolve(ModelRequest{Model: "official-model"})
	if err != nil {
		t.Fatal(err)
	}
	if res.BaseURL != "" {
		t.Fatalf("expected official default endpoint (baseURL empty), got %q", res.BaseURL)
	}
	if got := res.GetAPIKey(t.Context(), res.ProviderName); got == "PARENT-GATEWAY-KEY" {
		t.Fatal("parent custom gateway key leaked to official default endpoint")
	} else if got != "env-official-key" {
		t.Fatalf("expected provider env key on official endpoint, got %q", got)
	}

	// Without provider env key, key must be empty rather than borrowed parent key.
	delete(envMap, "OPENAI_API_KEY")
	res2, err := r.Resolve(ModelRequest{Model: "official-model"})
	if err != nil {
		t.Fatal(err)
	}
	if got := res2.GetAPIKey(t.Context(), res2.ProviderName); got != "" {
		t.Fatalf("expected empty key without borrowing, got %q", got)
	}

	// Inherit still uses parent custom gateway + parent key.
	inherit, err := r.Resolve(ModelRequest{})
	if err != nil || inherit.GetAPIKey(t.Context(), "openai") != "PARENT-GATEWAY-KEY" {
		t.Fatalf("inherit should still use parent gateway key: %+v %v", inherit, err)
	}
}
