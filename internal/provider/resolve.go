package provider

// Provider resolution moved here from cmd/sparrow (US-004, #361): mapping a model
// id / --provider / --protocol selection to a concrete wire driver, plus the
// base-url override precedence. Environment lookups are injected as an
// env func(string) string so callers (and tests) control the environment
// instead of reaching into the process env directly.

import (
	"fmt"
	"strings"
)

// GenericBaseURLEnvVar derives the generic base-url override env var name for a
// provider: uppercased with hyphens rewritten to underscores, suffixed with
// _BASE_URL (e.g. "zai-coding-cn" -> "ZAI_CODING_CN_BASE_URL").
func GenericBaseURLEnvVar(providerName string) string {
	n := strings.TrimSpace(providerName)
	if n == "" {
		return ""
	}
	n = strings.ReplaceAll(n, "-", "_")
	return strings.ToUpper(n) + "_BASE_URL"
}

// ResolveProvider maps a model id to a built-in provider. An explicit
// --provider name wins over every other rule: it selects a built-in provider
// from the registry and constructs the matching wire driver (see
// ResolveNamedProvider). When provider is empty, protocol and model-id
// heuristics apply as before.
//
// When protocol is a non-empty explicit selection ("openai" or "anthropic") it
// wins over the model-id heuristics: the provider is built directly for that
// wire format against baseURL, which is how a user points sparrow at a self-hosted
// or third-party endpoint and says which protocol it speaks. An "anthropic"
// selection with no baseURL targets the public Anthropic API.
//
// When protocol is empty, resolution falls back to model-id heuristics:
//
//  1. A bare provider name (e.g. "zai") is canonicalized to that provider's
//     first preset model id (see CanonicalizeModel, issue #564).
//  2. If the id is in the preset catalog, use its declared provider (this is how
//     OpenRouter/NVIDIA/Ollama presets pick the right gateway).
//  3. An "ollama/" prefix (or a base URL on the Ollama port) → local Ollama.
//  4. An "nvidia/" prefix → NVIDIA NIM (strips the prefix for the wire id).
//  5. Model-name inference: with no --base-url, a well-known model-name prefix
//     (e.g. "claude-*", "deepseek-*") selects its first-party built-in provider
//     via ResolveNamedProvider (see InferProviderFromModel).
//  6. A bare provider name with no preset models is an error naming the
//     mismatch, rather than a silent OpenRouter fallback that fails later with
//     a misleading missing-API-key error.
//  7. Everything else → OpenRouter, the reference OpenAI-compatible gateway.
//
// An unknown protocol value is an error, surfaced to the caller for exit-code
// mapping rather than silently falling back.
func ResolveProvider(model, baseURL, protocol, providerName string, env func(string) string) (Provider, string, error) {
	// Explicit --provider selects a built-in provider from the registry and
	// wins over both --protocol inference and model-id heuristics.
	if strings.TrimSpace(providerName) != "" {
		return ResolveNamedProvider(providerName, model, baseURL, protocol, env)
	}

	// 0. Explicit protocol selection wins over every heuristic. Normalize the
	// surface value first so "openai" and "openai/chat" collapse to the same
	// Chat Completions selector and "openai/resp_api" routes to the Responses
	// driver; an unknown value surfaces as an error for exit-code mapping.
	canonical, err := NormalizeProtocol(protocol)
	if err != nil {
		return nil, "", err
	}
	switch canonical {
	case ProtocolOpenAI:
		if strings.TrimSpace(baseURL) == "" {
			return nil, "", fmt.Errorf("--protocol openai requires --base-url")
		}
		return NewOpenAICompatibleProvider(baseURL, []Model{{Provider: "openai", ID: model, SupportsImages: true}}), "openai", nil
	case ProtocolOpenAIResponses:
		// The Responses driver has no public default endpoint here: unlike the
		// anthropic path (which targets the public API), resp_api mirrors the
		// Chat Completions requirement and demands an explicit --base-url.
		if strings.TrimSpace(baseURL) == "" {
			return nil, "", fmt.Errorf("--protocol openai/resp_api requires --base-url")
		}
		return NewOpenAIResponsesProvider("openai", baseURL, []Model{{Provider: "openai", ID: model, SupportsImages: true}}), "openai", nil
	case ProtocolAnthropic:
		return NewAnthropicProvider(baseURL, []Model{{Provider: "anthropic", ID: model, SupportsImages: true}}), "anthropic", nil
	case "":
		// fall through to heuristic resolution
	}

	// 0.5 A bare provider name (e.g. "zai", "minimax-cn", "deepseek") is a
	//     common shorthand for "that provider's default model" (issue #564).
	//     Resolve it directly via buildPresetProvider BEFORE LookupPresetForEnv
	//     so provider-specific CN variants like "minimax-cn" and "zai-coding-cn"
	//     preserve their explicit provider identity even when both international
	//     and CN credentials are configured, while "openrouter"/"nvidia" retain
	//     their dedicated constructors.
	if bare := strings.ToLower(strings.TrimSpace(model)); IsProviderName(bare) {
		if presets := PresetsByProvider(bare); len(presets) > 0 {
			return buildPresetProvider(bare, presets[0].ID, baseURL, protocol, env)
		}
		return nil, "", fmt.Errorf("%q names a provider, not a model id; pass a model id (see /models) or select it with --provider %s", model, bare)
	}

	// 1. Preset catalog wins: a curated id knows its own provider. When multiple
	//    providers share an id (e.g. minimax vs minimax-cn), prefer the one with
	//    configured credentials in env.
	if p, ok := LookupPresetForEnv(model, env); ok {
		return buildPresetProvider(p.Provider, model, baseURL, protocol, env)
	}

	// 1.5 Explicit "<provider>/<model-id>" shorthand (mirrors pi's
	//     provider/model syntax, e.g. "minimax-cn/MiniMax-M3.1-Flash" or
	//     "zai-coding-cn/glm-5.4"). Only split when the prefix names a built-in
	//     provider and either it is a non-OpenRouter-vendor provider (like
	//     minimax-cn, zai-coding-cn, moonshotai-cn) or the suffix matches one of
	//     that provider's own presets, so OpenRouter's "vendor/model" ids (such
	//     as "openai/gpt-4o" and "openrouter/free") continue to fall through to
	//     OpenRouter intact.
	if provName, modelID, ok := splitProviderPrefix(model, env); ok {
		return buildPresetProvider(provName, modelID, baseURL, protocol, env)
	}

	// 2. Local Ollama by prefix or port.
	if strings.HasPrefix(model, "ollama/") || strings.Contains(baseURL, "11434") {
		id := strings.TrimPrefix(model, "ollama/")
		return NewOllamaProvider(baseURL, []Model{{Provider: "ollama", ID: id, SupportsImages: true}}), "ollama", nil
	}
	// 3. NVIDIA NIM by prefix.
	if strings.HasPrefix(model, "nvidia/") {
		id := strings.TrimPrefix(model, "nvidia/")
		return NewNvidiaProvider(baseURL, []Model{{Provider: "nvidia", ID: id, SupportsImages: true}}), "nvidia", nil
	}
	// 4. Model-name inference: with no --provider/--protocol (both empty here) and
	//    no --base-url, guess the provider from the model name's well-known prefix
	//    (e.g. "claude-*" → anthropic, "deepseek-*" → deepseek). A confident hit is
	//    routed through ResolveNamedProvider so the provider's registry protocol,
	//    default base URL, and API-key env var are used. A --base-url is treated as
	//    a custom-endpoint signal that should not be second-guessed, so inference is
	//    skipped when one is given. Ambiguous/unknown names fall through to (5).
	if strings.TrimSpace(baseURL) == "" {
		if name, ok := InferProviderFromModel(model); ok {
			return ResolveNamedProvider(name, model, baseURL, protocol, env)
		}
	}
	// 5. Default: OpenRouter — but a bare built-in provider name that reached this
	//    point names a provider with no preset models (e.g. a special-auth
	//    gateway). Silently routing it to OpenRouter would fail later with a
	//    confusing missing-API-key error, so surface the mismatch instead.
	if name := strings.ToLower(strings.TrimSpace(model)); IsProviderName(name) {
		return nil, "", fmt.Errorf("%q names a provider, not a model id; pass a model id (see /models) or select it with --provider %s", model, name)
	}
	return NewOpenRouterProvider(baseURL, []Model{{Provider: "openrouter", ID: model, SupportsImages: true}}), "openrouter", nil
}

// openRouterVendorPrefixes are built-in provider names that also appear as
// upstream vendor prefixes in OpenRouter model ids (e.g. "openai/gpt-4o").
// For these, "<prefix>/<rest>" only splits to the first-party provider when
// <rest> is a curated preset of that provider.
var openRouterVendorPrefixes = map[string]bool{
	"anthropic":  true,
	"deepseek":   true,
	"google":     true,
	"minimax":    true,
	"mistral":    true,
	"moonshotai": true,
	"openai":     true,
	"xiaomi":     true,
}

func buildPresetProvider(providerName, model, baseURL, protocol string, env func(string) string) (Provider, string, error) {
	if providerName == "" {
		providerName = "openrouter"
	}
	if providerName == "openrouter" || providerName == "nvidia" {
		spec, _ := LookupProviderSpec(providerName)
		baseURL = ResolveBaseURL(spec, baseURL, env)
	}
	switch providerName {
	case "nvidia":
		return NewNvidiaProvider(baseURL, []Model{{Provider: "nvidia", ID: model, SupportsImages: true}}), "nvidia", nil
	case "ollama":
		id := strings.TrimPrefix(model, "ollama/")
		return NewOllamaProvider(baseURL, []Model{{Provider: "ollama", ID: id, SupportsImages: true}}), "ollama", nil
	case "", "openrouter":
		return NewOpenRouterProvider(baseURL, []Model{{Provider: "openrouter", ID: model, SupportsImages: true}}), "openrouter", nil
	default:
		// Any other preset provider is a named built-in (e.g. deepseek,
		// qianfan, dashscope): build it from the registry so the correct
		// base URL, protocol, and API-key env var are used — not OpenRouter's.
		return ResolveNamedProvider(providerName, model, baseURL, protocol, env)
	}
}

func splitProviderPrefix(model string, env func(string) string) (providerName, modelID string, ok bool) {
	slash := strings.IndexByte(model, '/')
	if slash <= 0 || slash == len(model)-1 {
		return "", "", false
	}
	prefix := strings.ToLower(strings.TrimSpace(model[:slash]))
	rest := strings.TrimSpace(model[slash+1:])
	if rest == "" || prefix == "ollama" || prefix == "nvidia" {
		return "", "", false
	}
	if !IsProviderName(prefix) {
		return "", "", false
	}
	if prefix == "openrouter" {
		// Keep OpenRouter meta-routes like "openrouter/free" and "openrouter/auto"
		// intact; only strip "openrouter/" when wrapping a "<vendor>/<model>" id.
		if !strings.Contains(rest, "/") {
			return "", "", false
		}
		return prefix, rest, true
	}
	if openRouterVendorPrefixes[prefix] {
		// If the user has OPENROUTER_API_KEY configured but NOT the first-party
		// provider's key, keep OpenRouter "<vendor>/<model>" ids (such as
		// "google/gemini-4-carbon") routed to OpenRouter rather than hijacking
		// them to an unconfigured direct provider.
		if env != nil && !hasProviderAPIKey(prefix, env) && hasProviderAPIKey("openrouter", env) {
			return "", "", false
		}
		for _, p := range PresetsByProvider(prefix) {
			if p.ID == rest {
				return prefix, rest, true
			}
		}
		return "", "", false
	}
	return prefix, rest, true
}

// ResolvedModelID returns the canonical wire model id produced by ResolveProvider
// (stripping "<provider>/" prefixes such as "minimax-cn/MiniMax-M3.1-Flash" and
// resolving bare provider names to their default model), while preserving
// "ollama/<model>" display ids expected by the Ollama/REPL layer.
func ResolvedModelID(prov Provider, providerName, fallback string) string {
	if providerName == "ollama" || prov == nil {
		return fallback
	}
	if ms := prov.Models(); len(ms) > 0 && ms[0].ID != "" {
		return ms[0].ID
	}
	return fallback
}

// CanonicalizeModel maps a bare built-in provider name (e.g. "zai", "DEEPSEEK")
// to that provider's first preset model id (e.g. "glm-4.7"), so a user who
// types the provider alone gets its default model instead of the literal id
// being sent to OpenRouter (issue #564). Any other id — a real preset id, an
// unknown name, a "provider/model" routed id — is returned unchanged.
//
// The mapping is exact-match on the trimmed, lowercased id against the built-in
// provider registry; a model id that happens to equal a provider name is not a
// meaningful OpenRouter id, so the ambiguity is harmless.
func CanonicalizeModel(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return model
	}
	spec, ok := LookupProviderSpec(name)
	if !ok {
		return model
	}
	if presets := PresetsByProvider(spec.Name); len(presets) > 0 {
		return presets[0].ID
	}
	return model
}

// IsProviderName reports whether id is exactly a built-in provider name
// (case-insensitive, surrounding whitespace tolerated).
func IsProviderName(id string) bool {
	name := strings.ToLower(strings.TrimSpace(id))
	if name == "" {
		return false
	}
	_, ok := LookupProviderSpec(name)
	return ok
}

// IsBuiltinModelID reports whether id resolves to a built-in provider target
// without falling through to the generic OpenRouter default: a bare provider
// name, a curated preset catalog entry, an explicit "<provider>/<model>"
// built-in prefix (or "openrouter/" prefix), an "ollama/" or "nvidia/" prefix,
// or a confident InferProviderFromModel prefix.
func IsBuiltinModelID(id string, env func(string) string) bool {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if IsProviderName(lower) {
		return true
	}
	if _, ok := LookupPresetForEnv(trimmed, env); ok {
		return true
	}
	if strings.HasPrefix(lower, "openrouter/") || strings.HasPrefix(trimmed, "ollama/") || strings.HasPrefix(trimmed, "nvidia/") {
		return true
	}
	if _, _, ok := splitProviderPrefix(trimmed, env); ok {
		return true
	}
	_, ok := InferProviderFromModel(trimmed)
	return ok
}

// ResolveNamedProvider builds the driver for an explicit --provider selection.
// It looks the name up in the built-in registry and constructs the wire driver
// matching the spec's Protocol: "openai" → an OpenAI-compatible (Bearer) driver,
// "anthropic" → an Anthropic-Messages driver. The base URL follows the override
// precedence in ResolveBaseURL (--base-url > provider-specific env > generic
// <PROVIDER>_BASE_URL > spec default). The returned provider-name string is the
// spec name, so downstream API-key resolution reads the provider's own env var
// (spec.EnvVars).
//
// Special providers with bespoke auth (azure/bedrock/vertex/cloudflare —
// AuthScheme aws/azure/special, or the cloudflare-* names) are routed to
// ResolveSpecialProvider, which validates their required env vars and composes
// the concrete endpoint (node #188).
func ResolveNamedProvider(name, model, baseURL, protocol string, env func(string) string) (Provider, string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	spec, ok := LookupProviderSpec(name)
	if !ok {
		return nil, "", fmt.Errorf("unknown --provider %q (available: %s)", name, strings.Join(ProviderNames(), ", "))
	}
	// A concurrently-set --protocol must agree with the provider's own protocol;
	// an incompatible pair is a user error naming both flags. Normalize the raw
	// value first so aliases (e.g. "openai/chat" for an "openai" spec) don't
	// falsely conflict, and a genuine typo surfaces as a clear "unknown --protocol"
	// error rather than a misleading conflict message.
	if strings.TrimSpace(protocol) != "" {
		canonical, err := NormalizeProtocol(protocol)
		if err != nil {
			return nil, "", err
		}
		if canonical != spec.Protocol {
			return nil, "", fmt.Errorf("--provider %q speaks the %q protocol, which conflicts with --protocol %q; drop --protocol or set it to %q", name, spec.Protocol, protocol, spec.Protocol)
		}
	}
	// Special-auth providers (Azure / Bedrock / Vertex / Cloudflare) compose
	// their endpoint from several env vars and/or need non-standard credential
	// validation, so route them to the dedicated resolver (US-007 / node #188).
	// It performs its own base-URL composition (honoring the --base-url override)
	// and returns a clear error naming any absent required env var.
	if IsSpecialAuthProvider(spec) {
		p, err := ResolveSpecialProvider(spec, model, baseURL, env)
		if err != nil {
			return nil, "", err
		}
		return p, spec.Name, nil
	}
	// Base-URL precedence (US-004 / FR-8, FR-9): --base-url flag > provider-
	// specific base-url env var(s) > generic <PROVIDER>_BASE_URL > spec default.
	url := ResolveBaseURL(spec, baseURL, env)
	models := []Model{{Provider: spec.Name, ID: model, SupportsImages: true}}
	// Note: spec.ExtraHeaders would be attached here, but the exported generic
	// constructors do not yet accept custom headers; all built-in specs currently
	// carry no ExtraHeaders, so this is a no-op today (refined alongside #188).
	switch spec.Protocol {
	case ProtocolAnthropic:
		// Auth header follows the spec's AuthScheme (x-api-key + anthropic-version
		// for anthropic/minimax/minimax-cn; Bearer for any anthropic-protocol
		// gateway that authenticates with a plain bearer token). The driver name is
		// the spec name so errors reference the selected provider.
		return NewAnthropicProtocolProvider(spec.Name, url, spec.AuthScheme, models), spec.Name, nil
	case ProtocolOpenAI:
		return NewNamedOpenAICompatibleProvider(spec.Name, url, models), spec.Name, nil
	case ProtocolOpenAIResponses:
		return NewOpenAIResponsesProvider(spec.Name, url, models), spec.Name, nil
	default:
		// The registry only ever stores openai/openai-resp/anthropic; guard anyway
		// so an unexpected value is a clear error rather than a nil provider.
		return nil, "", fmt.Errorf("--provider %q has unsupported protocol %q", name, spec.Protocol)
	}
}

// ResolveBaseURL determines the effective base URL for a selected provider,
// applying the base_url override precedence (US-004 / FR-8, FR-9). The first
// non-empty source wins, in this order:
//
//  1. flagBaseURL — the explicit --base-url/-u flag (highest).
//  2. provider-specific base-url env var(s) from spec.BaseURLEnvVars, in the
//     order the registry declares them (e.g. AZURE_OPENAI_BASE_URL).
//  3. the generic <PROVIDER>_BASE_URL env var, where <PROVIDER> is the provider
//     name uppercased with '-' rewritten to '_' (e.g. zai-coding-cn →
//     ZAI_CODING_CN_BASE_URL).
//  4. spec.DefaultBaseURL — the registry default (lowest).
//
// Values are trimmed of surrounding whitespace before the non-empty check, so a
// whitespace-only env var does not shadow a lower-precedence source. Environment
// lookups go through the injected env func so callers control the environment.
func ResolveBaseURL(spec ProviderSpec, flagBaseURL string, env func(string) string) string {
	if env == nil {
		env = func(string) string { return "" }
	}
	// 1. Explicit flag wins over every env-var convention.
	if v := strings.TrimSpace(flagBaseURL); v != "" {
		return v
	}
	// 2. Provider-specific override env vars, in registry precedence order.
	for _, name := range spec.BaseURLEnvVars {
		if v := strings.TrimSpace(env(name)); v != "" {
			return v
		}
	}
	// 3. Generic <PROVIDER>_BASE_URL convention.
	if envName := GenericBaseURLEnvVar(spec.Name); envName != "" {
		if v := strings.TrimSpace(env(envName)); v != "" {
			return v
		}
	}
	// 4. Registry default.
	return spec.DefaultBaseURL
}

// EffectiveEndpoint returns the read-only resolved base URL and display protocol
// label for providerName, honoring explicit CLI/config overrides, provider-
// specific / generic <PROVIDER>_BASE_URL env vars, and built-in defaults
// (including local Ollama).
func EffectiveEndpoint(providerName, explicitBaseURL, explicitProtocol string, env func(string) string) (baseURL, protocol string) {
	if env == nil {
		env = func(string) string { return "" }
	}
	name := strings.ToLower(strings.TrimSpace(providerName))
	explicitBaseURL = strings.TrimSpace(explicitBaseURL)
	explicitProtocol = strings.TrimSpace(explicitProtocol)

	if name == "ollama" {
		baseURL = explicitBaseURL
		if baseURL == "" {
			baseURL = ollamaBaseURL
		}
		proto := explicitProtocol
		if proto == "" {
			proto = ProtocolOpenAI
		}
		return baseURL, ProtocolLabel(proto)
	}

	if spec, ok := LookupProviderSpec(name); ok {
		baseURL = ResolveBaseURL(spec, explicitBaseURL, env)
		proto := explicitProtocol
		if proto == "" {
			proto = spec.Protocol
		}
		return baseURL, ProtocolLabel(proto)
	}

	baseURL = explicitBaseURL
	if baseURL == "" && name != "" {
		if envName := GenericBaseURLEnvVar(name); envName != "" {
			baseURL = strings.TrimSpace(env(envName))
		}
	}
	return baseURL, ProtocolLabel(explicitProtocol)
}
