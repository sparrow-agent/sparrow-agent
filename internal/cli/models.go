package cli

import (
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// ConfiguredModelResolution is the resolved runtime routing for one
// `[[models]]` entry.
type ConfiguredModelResolution struct {
	Provider     provider.Provider
	ProviderName string
	ModelID      string
	BaseURL      string
	Protocol     string
}

// EffectiveEntryRouting computes the explicit (provider, baseURL, protocol)
// inputs to pass to provider.ResolveProvider for a configured `[[models]]`
// entry, applying the fallback rules:
//
//   - When entry.Provider is set, its explicit BaseURL/Protocol are used directly
//     without inheriting unrelated top-level defaults (avoiding protocol
//     conflicts against built-in providers such as deepseek or anthropic).
//   - When entry.BaseURL or entry.Protocol is set (custom endpoint), missing
//     BaseURL/Protocol fields fall back to defaultBaseURL/defaultProtocol.
//   - When only entry.ID is set, built-in model IDs (presets, bare provider
//     names, <provider>/<model>, ollama/, nvidia/, known prefixes) use their
//     built-in provider defaults; other IDs fall back to defaultBaseURL and
//     defaultProtocol so custom gateway IDs route to the top-level gateway.
func EffectiveEntryRouting(entry config.ModelConfig, defaultBaseURL, defaultProtocol string, env func(string) string) (providerName, baseURL, protocol string) {
	if entry.Connection != "" {
		return entry.Provider, entry.BaseURL, entry.Protocol
	}
	if p := strings.TrimSpace(entry.Provider); p != "" {
		return p, strings.TrimSpace(entry.BaseURL), strings.TrimSpace(entry.Protocol)
	}
	if strings.TrimSpace(entry.BaseURL) != "" || strings.TrimSpace(entry.Protocol) != "" {
		return "", firstNonEmptyTrimmed(entry.BaseURL, defaultBaseURL), firstNonEmptyTrimmed(entry.Protocol, defaultProtocol)
	}
	if provider.IsBuiltinModelID(entry.ID, env) {
		return "", "", ""
	}
	return "", strings.TrimSpace(defaultBaseURL), strings.TrimSpace(defaultProtocol)
}

// ResolveConfiguredModel builds the concrete Provider and normalized wire model
// ID for a configured `[[models]]` entry.
func ResolveConfiguredModel(entry config.ModelConfig, defaultBaseURL, defaultProtocol string, env func(string) string) (ConfiguredModelResolution, error) {
	explicitProv, baseURL, protocol := EffectiveEntryRouting(entry, defaultBaseURL, defaultProtocol, env)
	prov, resolvedName, err := provider.ResolveProvider(entry.RequestModel(), baseURL, protocol, explicitProv, env)
	if err != nil {
		return ConfiguredModelResolution{}, err
	}
	modelID := provider.ResolvedModelID(prov, resolvedName, provider.CanonicalizeModel(entry.RequestModel()))
	return ConfiguredModelResolution{
		Provider:     prov,
		ProviderName: resolvedName,
		ModelID:      modelID,
		BaseURL:      baseURL,
		Protocol:     protocol,
	}, nil
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
