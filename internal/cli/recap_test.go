package cli

import (
	"context"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/recap"
)

type recapTestProvider struct{}

func (recapTestProvider) Name() string             { return "recap-test" }
func (recapTestProvider) Models() []provider.Model { return nil }
func (recapTestProvider) StreamCompletion(context.Context, provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	return nil, nil
}

func TestBuildRecapConfig(t *testing.T) {
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride("recap-test", "sk-test")
	live := &LiveConfig{
		Model:            "recap-model",
		ProviderName:     "recap-test",
		Provider:         recapTestProvider{},
		ActiveModelEntry: &pubconfig.ModelEntry{MaxOutputTokens: 1024, ServiceTier: "fast"},
	}

	got := BuildRecapConfig(context.Background(), live, creds)
	if got.Model != "recap-model" || got.APIKey != "sk-test" {
		t.Fatalf("recap config = %+v", got)
	}
	if got.Provider == nil || got.MaxOutputTokens != 1024 || got.ServiceTier != "fast" {
		t.Fatalf("recap config lost live settings: %+v", got)
	}
	if zero := BuildRecapConfig(context.Background(), nil, creds); zero != (recap.Config{}) {
		t.Fatalf("nil live config = %+v, want zero", zero)
	}
}
