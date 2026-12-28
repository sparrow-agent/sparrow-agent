package cli

import (
	"context"

	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/recap"
)

// BuildRecapConfig adapts the live session configuration into the isolated
// request settings used by the /recap and automatic recap paths.
func BuildRecapConfig(ctx context.Context, live *LiveConfig, creds *provider.CredentialStore) recap.Config {
	if live == nil {
		return recap.Config{}
	}
	var getKey func(context.Context, string) string
	if creds != nil {
		getKey = creds.GetAPIKey
	}
	apiKey, oauth := provider.StreamKey(ctx, live.ProviderName, "", getKey)
	cfg := recap.Config{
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
