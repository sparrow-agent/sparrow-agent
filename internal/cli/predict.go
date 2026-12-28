package cli

import (
	"context"

	"github.com/sparrow-agent/sparrow-agent/internal/memory"
	"github.com/sparrow-agent/sparrow-agent/internal/predict"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

// BuildPredictConfig adapts the live session configuration into the isolated
// request settings used for next-prompt prediction (mirrors BuildRecapConfig).
func BuildPredictConfig(ctx context.Context, live *LiveConfig, creds *provider.CredentialStore) predict.Config {
	if live == nil {
		return predict.Config{}
	}
	var getKey func(context.Context, string) string
	if creds != nil {
		getKey = creds.GetAPIKey
	}
	apiKey, oauth := provider.StreamKey(ctx, live.ProviderName, "", getKey)
	cfg := predict.Config{
		Provider: live.Provider,
		Model:    live.Model,
		APIKey:   apiKey,
		OAuth:    oauth,
	}
	if live.ActiveModelEntry != nil {
		cfg.MaxOutputTokens = live.ActiveModelEntry.MaxOutputTokens
		cfg.ServiceTier = live.ActiveModelEntry.ServiceTier
	}
	return cfg
}

// PredictStyleSources assembles optional historical sources for tone sampling,
// omitting nil stores rather than passing typed-nil interfaces.
func PredictStyleSources(mem *memory.Store, sessions *session.Store, projectDir, sessionID string) predict.StyleSources {
	src := predict.StyleSources{ProjectDir: projectDir, CurrentSessionID: sessionID}
	if mem != nil {
		src.Memory = mem
	}
	if sessions != nil {
		src.Sessions = sessions
	}
	return src
}
