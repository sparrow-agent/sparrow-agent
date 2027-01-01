package swarm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func dummyStream(ctx context.Context, model string, lc provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
	return nil, nil
}

func TestLLMResolverInheritAndEffort(t *testing.T) {
	parentStream := provider.StreamFn(dummyStream)
	p := &ParentLLM{
		Model: "parent-m", ProviderName: "openai", BaseURL: "https://parent.example/v1", Protocol: "openai",
		ThinkingLevel: agentcore.ThinkingLow, ContextWindow: 90000, Stream: parentStream,
		GetAPIKey: func(context.Context, string) string { return "parent-key" },
	}
	r := NewLLMResolver(func() ParentLLM { return *p }, pubconfig.Config{}, func(string) string { return "" })

	res, err := r.Resolve(ModelRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != "inherit" || res.Model != "parent-m" || res.ThinkingLevel != agentcore.ThinkingLow || res.Stream == nil {
		t.Fatalf("inherit resolve = %+v", res)
	}
	if key := res.GetAPIKey(t.Context(), "openai"); key != "parent-key" {
		t.Fatalf("inherit key = %q", key)
	}

	res, err = r.Resolve(ModelRequest{Model: "inherit @high"})
	if err != nil || res.Model != "parent-m" || res.ThinkingLevel != agentcore.ThinkingHigh {
		t.Fatalf("inherit @high = (%+v, %v)", res, err)
	}

	// Live parent switch reflected on next Resolve.
	p.Model = "parent-m2"
	res, _ = r.Resolve(ModelRequest{})
	if res.Model != "parent-m2" {
		t.Fatalf("live parent switch not seen: %q", res.Model)
	}

	if _, err := r.Resolve(ModelRequest{Model: "inherit@bogus"}); err == nil {
		t.Fatal("expected error for invalid @effort level")
	}
	if _, err := r.Resolve(ModelRequest{Model: "m@low", ThinkingLevel: "bogus"}); err == nil {
		t.Fatal("expected error for invalid explicit thinking_level")
	}
}

func TestLLMResolverAliasAndConnectionModelSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	credYAML := "cred-a: secret-A\ncred-b: secret-B\n"
	if err := os.WriteFile(filepath.Join(home, ".credentials.yaml"), []byte(credYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := pubconfig.Config{
		Swarm: pubconfig.SwarmSettings{
			Models: map[string]string{
				"fast":   "gw-a:model-x @low",
				"cycle1": "cycle2",
				"cycle2": "cycle1",
			},
		},
		Connections: map[string]pubconfig.Connection{
			"gw-a": {Provider: "openai", BaseURL: "https://a.example/v1", Credential: "cred-a", Model: "model-x"},
			"gw-b": {Provider: "openai", BaseURL: "https://b.example/v1", Credential: "cred-b", Model: "model-x"},
		},
		Models: []pubconfig.ModelEntry{
			{ID: "model-x", Connection: "gw-a", MaxOutputTokens: 2048, ServiceTier: "flex", ContextWindow: pubconfig.IntOrString{Set: true, IsInt: true}},
		},
	}
	r := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "main-m", ProviderName: "openai", ProviderExplicit: true, ThinkingLevel: agentcore.ThinkingMedium, GetAPIKey: func(context.Context, string) string { return "PARENT-SECRET" }}
	}, cfg, func(string) string { return "" })
	r.SetStreamOverrideForTest(func(res ResolvedLLM) provider.StreamFn {
		return func(context.Context, string, provider.LlmContext, provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			return nil, nil
		}
	})

	res, err := r.Resolve(ModelRequest{Model: "fast @high"})
	if err != nil {
		t.Fatalf("alias resolve err = %v", err)
	}
	if res.Connection != "gw-a" || res.Model != "model-x" || res.ThinkingLevel != agentcore.ThinkingHigh || res.Source != "alias:fast" {
		t.Fatalf("alias resolve = %+v", res)
	}
	// Alias's own @low applies when request has no explicit effort.
	resDefault, err := r.Resolve(ModelRequest{Model: "fast"})
	if err != nil || resDefault.ThinkingLevel != agentcore.ThinkingLow {
		t.Fatalf("alias @low = (%v, %v)", resDefault.ThinkingLevel, err)
	}

	// Same provider on two connections: model id strips connection prefix and
	// each call binds its own credential (never parent active override).
	resA, err := r.Resolve(ModelRequest{Model: "gw-a:model-x"})
	if err != nil {
		t.Fatal(err)
	}
	resB, err := r.Resolve(ModelRequest{Model: "model-x", Connection: "gw-b"})
	if err != nil {
		t.Fatal(err)
	}
	if resA.Model != "model-x" || resB.Model != "model-x" {
		t.Fatalf("wire model ids = %q, %q (must not include connection prefix)", resA.Model, resB.Model)
	}
	if k := resA.GetAPIKey(t.Context(), "openai"); k != "secret-A" {
		t.Fatalf("conn A key = %q, want secret-A", k)
	}
	if k := resB.GetAPIKey(t.Context(), "openai"); k != "secret-B" {
		t.Fatalf("conn B key = %q, want secret-B", k)
	}
	if resA.MaxOutputTokens != 2048 || resA.ServiceTier != "flex" {
		t.Fatalf("connection model output settings = %d, %q", resA.MaxOutputTokens, resA.ServiceTier)
	}

	// Cycle detection.
	if _, err := r.Resolve(ModelRequest{Model: "cycle1"}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected alias cycle error, got %v", err)
	}
	// Unknown connection and model error surfaces.
	if _, err := r.Resolve(ModelRequest{Connection: "nope"}); err == nil {
		t.Fatal("expected unknown connection error")
	}
	if _, err := r.Resolve(ModelRequest{Connection: "gw-b", Model: "gw-a:model-x"}); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("expected conflicting connection selector error, got %v", err)
	}
}

func TestLLMResolverCustomGatewayNeverBorrowsParentKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	cfg := pubconfig.Config{
		Connections: map[string]pubconfig.Connection{
			"custom": {BaseURL: "https://custom.example/v1", Protocol: "openai", Model: "cm"},
		},
	}
	r := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "m", ProviderName: "openai", GetAPIKey: func(context.Context, string) string { return "PARENT-KEY" }}
	}, cfg, func(string) string { return "" })
	r.SetStreamOverrideForTest(func(res ResolvedLLM) provider.StreamFn {
		return func(context.Context, string, provider.LlmContext, provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
			return nil, nil
		}
	})
	res, err := r.Resolve(ModelRequest{Model: "custom:cm"})
	if err != nil {
		t.Fatalf("resolve custom conn: %v", err)
	}
	if k := res.GetAPIKey(t.Context(), res.ProviderName); k != "" {
		t.Fatalf("custom gateway received non-empty borrowed key %q", k)
	}
}

func TestLLMResolverGeneralProviderUsesOwnEnvKey(t *testing.T) {
	env := map[string]string{"ANTHROPIC_API_KEY": "env-ant-key"}
	r := NewLLMResolver(func() ParentLLM {
		return ParentLLM{Model: "gpt-4o", ProviderName: "openai", GetAPIKey: func(context.Context, string) string { return "PARENT-OAI-KEY" }}
	}, pubconfig.Config{}, func(k string) string { return env[k] })

	res, err := r.Resolve(ModelRequest{Provider: "anthropic", Model: "claude-sonnet-4-5"})
	if err != nil {
		t.Fatalf("resolve anthropic model: %v", err)
	}
	if res.ProviderName != "anthropic" {
		t.Fatalf("resolved provider = %q", res.ProviderName)
	}
	if key := res.GetAPIKey(t.Context(), res.ProviderName); key != "env-ant-key" {
		t.Fatalf("anthropic key = %q, want env-ant-key (never parent OpenAI key)", key)
	}

	// Without target env key and override, fails fast instead of borrowing.
	r2 := NewLLMResolver(r.parentFn, pubconfig.Config{}, func(string) string { return "" })
	if _, err := r2.Resolve(ModelRequest{Provider: "deepseek", Model: "deepseek-chat"}); err == nil {
		t.Fatal("expected missing API key error for provider without env key")
	}
}

func TestSettingsOnlyModelUsesLiveGateway(t *testing.T) {
	parent := ParentLLM{ProviderName: "openai", BaseURL: "https://custom.example/v1", GetAPIKey: func(context.Context, string) string { return "live" }}
	r := NewLLMResolver(func() ParentLLM { return parent }, pubconfig.Config{BaseURL: "https://old.example", Models: []pubconfig.ModelEntry{{ID: "X"}}}, func(string) string { return "" })
	res, err := r.Resolve(ModelRequest{Model: "X"})
	if err != nil || res.ProviderName != parent.ProviderName || res.BaseURL != parent.BaseURL || res.Protocol != parent.Protocol || res.GetAPIKey(t.Context(), "openai") != "live" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestOutputStreamKeepsSmallerCallerBudget(t *testing.T) {
	var seen provider.StreamConfig
	base := func(ctx context.Context, model string, lc provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		seen = cfg
		return nil, nil
	}
	stream := ResolvedLLM{MaxOutputTokens: 4096}.outputStream(base)
	// A caller-requested smaller budget wins over the connection's model cap.
	if _, err := stream(context.Background(), "m", provider.LlmContext{}, provider.StreamConfig{MaxOutputTokens: 1024}); err != nil {
		t.Fatal(err)
	}
	if seen.MaxOutputTokens != 1024 || seen.Extra["max_tokens"] != 1024 {
		t.Fatalf("smaller caller budget overwritten: %+v", seen)
	}
	// No caller budget: the connection's model cap applies.
	if _, err := stream(context.Background(), "m", provider.LlmContext{}, provider.StreamConfig{}); err != nil {
		t.Fatal(err)
	}
	if seen.MaxOutputTokens != 4096 || seen.Extra["max_tokens"] != 4096 {
		t.Fatalf("connection cap not applied: %+v", seen)
	}
	// A larger caller budget is capped by the connection.
	if _, err := stream(context.Background(), "m", provider.LlmContext{}, provider.StreamConfig{MaxOutputTokens: 9999}); err != nil {
		t.Fatal(err)
	}
	if seen.MaxOutputTokens != 4096 || seen.Extra["max_tokens"] != 4096 {
		t.Fatalf("connection cap not enforced: %+v", seen)
	}
}
