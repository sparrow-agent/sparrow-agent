// This file implements credential resolution (US-012): API key lookup from
// environment variables and a config file (per provider), plus an OAuth token
// source that refreshes short-lived tokens on expiry. The resolver satisfies
// the LoopConfig.GetAPIKey shape (func(ctx, provider) string) so the agent loop
// can obtain a fresh key per request.
//
// Security (FR: secret values are not written to logs): secret values are never logged or embedded in
// error messages. Errors and String()/redaction helpers reference credentials
// by key name / provider only.
package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// APIKeyConfig is the on-disk config-file shape: a map of provider name to API
// key. It is parsed from JSON and holds only static keys (OAuth lives in
// TokenSource). Values are secrets and must not be logged.
type APIKeyConfig struct {
	// Keys maps provider name → API key.
	Keys map[string]string `json:"keys"`
}

// LoadAPIKeyConfig parses an APIKeyConfig from JSON bytes (e.g. a config file).
func LoadAPIKeyConfig(data []byte) (*APIKeyConfig, error) {
	var cfg APIKeyConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("auth: parse api key config: %w", err)
	}
	if cfg.Keys == nil {
		cfg.Keys = make(map[string]string)
	}
	return &cfg, nil
}

// LoadAPIKeyConfigFile reads and parses an APIKeyConfig from a file path. A
// missing file is not an error — it returns an empty config so env/OAuth can
// still resolve keys.
func LoadAPIKeyConfigFile(path string) (*APIKeyConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &APIKeyConfig{Keys: make(map[string]string)}, nil
		}
		return nil, fmt.Errorf("auth: read api key config %q: %w", path, err)
	}
	return LoadAPIKeyConfig(data)
}

// envAPIKey returns the API key for a provider from the environment. It derives
// the candidate variable names from the provider registry (the single source of
// truth: LookupProviderSpec(provider).EnvVars, in precedence order), then falls
// back to a generic <PROVIDER>_API_KEY when the provider is unknown or none of
// its registered vars are set. Returns "" when no value is present.
func envAPIKey(provider string) string {
	val, _ := envAPIKeyWithSource(provider, os.Getenv)
	return val
}

func envAPIKeyWithSource(provider string, env func(string) string) (val, varName string) {
	if env == nil {
		env = os.Getenv
	}
	if spec, ok := LookupProviderSpec(provider); ok {
		for _, name := range spec.EnvVars {
			if v := strings.TrimSpace(env(name)); v != "" {
				return v, name
			}
		}
	}
	// Generic fallback for unknown providers or when no registered var is set.
	generic := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(provider), "-", "_")) + "_API_KEY"
	if v := strings.TrimSpace(env(generic)); v != "" {
		return v, generic
	}
	return "", ""
}

// MaskAPIKey returns a masked hint of an API key showing only the last 4 runes
// (e.g. "••••abcd"). Keys of 4 runes or fewer are masked completely so a short
// secret is never leaked. Empty input returns "".
func MaskAPIKey(key string) string {
	const tail = 4
	r := []rune(key)
	if len(r) <= tail {
		return strings.Repeat("•", len(r))
	}
	return strings.Repeat("•", tail) + string(r[len(r)-tail:])
}

// CredentialInfo summarizes credential readiness, non-secret source, and the
// masked key suffix for display in /models and /status. It never holds a
// plaintext secret.
type CredentialInfo struct {
	Set       bool
	NotNeeded bool
	Source    string
	MaskedKey string
}

// TokenSource yields an access token, refreshing it when expired. It models an
// OAuth credential whose access token is short-lived (FR-15: getApiKey refreshes
// on expiry). It is safe for concurrent use.
type TokenSource struct {
	mu           sync.Mutex
	accessToken  string
	expiry       time.Time
	refreshToken string
	// Refresh exchanges the current refresh token for a new access token. It
	// returns the new access token, its expiry, and (optionally) a rotated
	// refresh token. Required for a TokenSource to refresh; nil means the token
	// is static and never refreshed.
	Refresh func(ctx context.Context, refreshToken string) (OAuthToken, error)
	// Now is injectable for testing; defaults to time.Now.
	Now func() time.Time
	// Leeway refreshes the token this long before its actual expiry to avoid
	// racing the boundary. Defaults to 30s.
	Leeway time.Duration
}

// OAuthToken is the result of an OAuth exchange/refresh. Values are secrets.
type OAuthToken struct {
	AccessToken  string
	RefreshToken string
	Expiry       time.Time
}

// NewTokenSource builds a TokenSource seeded with an initial token and a refresh
// function. refresh may be nil for a static (never-expiring) token.
func NewTokenSource(initial OAuthToken, refresh func(ctx context.Context, refreshToken string) (OAuthToken, error)) *TokenSource {
	return &TokenSource{
		accessToken:  initial.AccessToken,
		expiry:       initial.Expiry,
		refreshToken: initial.RefreshToken,
		Refresh:      refresh,
	}
}

func (t *TokenSource) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// defaultTokenLeeway is how far before an OAuth token's expiry it is treated as
// already expired, so a refresh happens before a request rather than mid-flight.
const defaultTokenLeeway = 30 * time.Second

func (t *TokenSource) leeway() time.Duration {
	if t.Leeway > 0 {
		return t.Leeway
	}
	return defaultTokenLeeway
}

// expired reports whether the access token is missing or within leeway of its
// expiry. A zero expiry means "never expires" (static token).
func (t *TokenSource) expired() bool {
	if t.accessToken == "" {
		return true
	}
	if t.expiry.IsZero() {
		return false
	}
	return !t.now().Before(t.expiry.Add(-t.leeway()))
}

// Token returns a valid access token, refreshing it when expired. It errors if
// a refresh is needed but no Refresh func is set, or if Refresh fails. The
// returned error never contains the token value.
func (t *TokenSource) Token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.expired() {
		return t.accessToken, nil
	}
	if t.Refresh == nil {
		return "", fmt.Errorf("auth: token expired and no refresh function configured")
	}
	tok, err := t.Refresh(ctx, t.refreshToken)
	if err != nil {
		return "", fmt.Errorf("auth: token refresh failed: %w", err)
	}
	t.accessToken = tok.AccessToken
	t.expiry = tok.Expiry
	if tok.RefreshToken != "" {
		t.refreshToken = tok.RefreshToken
	}
	return t.accessToken, nil
}

// CredentialStore resolves API keys per provider from four layers, in order:
// OAuth token source (if registered), active model-entry override, startup/global
// override, environment variable, config file. It implements the
// LoopConfig.GetAPIKey shape via GetAPIKey.
//
// It is safe for concurrent use.
type CredentialStore struct {
	mu              sync.RWMutex
	config          *APIKeyConfig
	sources         map[string]*TokenSource // provider → OAuth token source
	overrides       map[string]string       // provider → explicit key (startup/global)
	overrideSources map[string]string       // provider → source label (e.g. "cli --api-key")
	activeProvider  string
	activeKey       string
	activeSource    string
}

// NewCredentialStore builds a store over an optional config file. A nil config
// is treated as empty.
func NewCredentialStore(config *APIKeyConfig) *CredentialStore {
	if config == nil {
		config = &APIKeyConfig{Keys: make(map[string]string)}
	}
	return &CredentialStore{
		config:          config,
		sources:         make(map[string]*TokenSource),
		overrides:       make(map[string]string),
		overrideSources: make(map[string]string),
	}
}

// ForSideRun shares refreshable token sources and copies startup keys
// without inheriting the main session's active model credential.
func (c *CredentialStore) ForSideRun() *CredentialStore {
	if c == nil {
		return NewCredentialStore(nil)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return &CredentialStore{config: c.config, sources: maps.Clone(c.sources), overrides: maps.Clone(c.overrides), overrideSources: maps.Clone(c.overrideSources)}
}

// SetOverride records an explicit API key for a provider that wins over the
// environment variable and config file (but not a live OAuth token, which is
// auto-refreshed). It is the seam for a CLI --api-key flag: an empty key is
// ignored so a bare flag does not clobber env/config resolution.
func (c *CredentialStore) SetOverride(provider, key string) {
	c.SetOverrideWithSource(provider, key, "override")
}

// OverrideKey returns the explicit per-provider API key override recorded for
// providerName (if any), without consulting OAuth, env vars, or config files.
func (c *CredentialStore) OverrideKey(providerName string) string {
	if c == nil || providerName == "" {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.overrides[providerName]
}

// SetOverrideWithSource records an explicit API key for a provider together
// with a non-secret source label (e.g. "cli --api-key", "config api_key"). An
// empty key is ignored.
func (c *CredentialStore) SetOverrideWithSource(provider, key, source string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	if strings.TrimSpace(source) == "" {
		source = "override"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.overrideSources == nil {
		c.overrideSources = make(map[string]string)
	}
	c.overrides[provider] = key
	c.overrideSources[provider] = source
}

// SetActiveOverride sets a single active model-entry override (e.g. from a
// [[models]] entry's `credential` reference). Unlike SetOverride, switching to
// another entry replaces or clears it so keys never leak across models sharing
// the same provider name (such as multiple "openai" custom gateways).
func (c *CredentialStore) SetActiveOverride(provider, key, source string) {
	key = strings.TrimSpace(key)
	if key == "" {
		c.ClearActiveOverride()
		return
	}
	if strings.TrimSpace(source) == "" {
		source = "override"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activeProvider = provider
	c.activeKey = key
	c.activeSource = source
}

// ClearActiveOverride removes the active model-entry override.
func (c *CredentialStore) ClearActiveOverride() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activeProvider = ""
	c.activeKey = ""
	c.activeSource = ""
}

// HasActiveOverrideSource checks the current entry only, never the global fallback.
func (c *CredentialStore) HasActiveOverrideSource(provider, source string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.activeProvider == provider && c.activeKey != "" && c.activeSource == source
}

// HasOverrideSource reports whether provider has a startup/global override
// recorded with the given source label (for example "cli --api-key").
func (c *CredentialStore) HasOverrideSource(provider, source string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.overrides[provider] != "" && c.overrideSources[provider] == source
}

// RegisterOAuth registers an OAuth TokenSource for a provider. Once registered,
// GetAPIKey prefers the (auto-refreshing) OAuth token over static keys.
func (c *CredentialStore) RegisterOAuth(provider string, src *TokenSource) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sources[provider] = src
}

// GetAPIKey resolves the API key for a provider. Resolution order: OAuth token
// (refreshed on expiry) → active model-entry override → startup/global override
// (--api-key / config) → environment variable → config file. Returns "" when no
// credential is available. This matches LoopConfig.GetAPIKey so it can be
// assigned directly.
//
// On OAuth refresh failure it falls back to override/env/config rather than
// returning a secret-bearing error; the empty return lets the caller fall back
// to a static key. It never logs secret values.
func (c *CredentialStore) GetAPIKey(ctx context.Context, provider string) string {
	c.mu.RLock()
	src := c.sources[provider]
	activeKey := ""
	if c.activeProvider == provider {
		activeKey = c.activeKey
	}
	override := c.overrides[provider]
	cfgKey := ""
	if c.config != nil {
		cfgKey = c.config.Keys[provider]
	}
	c.mu.RUnlock()

	if src != nil {
		if tok, err := src.Token(ctx); err == nil && strings.TrimSpace(tok) != "" {
			if ctx != nil && provider == "anthropic" {
				if mark, ok := ctx.Value(oauthMarker{}).(*atomic.Pointer[string]); ok {
					trimmed := strings.TrimSpace(tok)
					mark.Store(&trimmed)
				}
			}
			return strings.TrimSpace(tok)
		}
		// Refresh failed → fall through to static layers.
	}
	if activeKey != "" {
		return activeKey
	}
	if override != "" {
		return override
	}
	if env := envAPIKey(provider); env != "" {
		return env
	}
	return strings.TrimSpace(cfgKey)
}

// HasCredential reports whether any credential (OAuth/env/config) is available
// for a provider, without exposing the value.
func (c *CredentialStore) HasCredential(ctx context.Context, provider string) bool {
	return c.GetAPIKey(ctx, provider) != ""
}

// InspectCredential returns the resolved credential readiness, source label,
// and masked suffix for providerName, mirroring GetAPIKey's exact resolution
// order without ever exposing the full API key. Safe to call on a nil store.
func (c *CredentialStore) InspectCredential(ctx context.Context, providerName string, env func(string) string) CredentialInfo {
	return c.inspectCredential(ctx, providerName, env, true)
}

// InspectBaseCredential mirrors InspectCredential but ignores any active
// single-entry override, checking only OAuth, startup/global override, env,
// and config file. Used when inspecting a non-credential [[models]] choice so
// another entry's active override does not falsely mark it ready.
func (c *CredentialStore) InspectBaseCredential(ctx context.Context, providerName string, env func(string) string) CredentialInfo {
	return c.inspectCredential(ctx, providerName, env, false)
}

func (c *CredentialStore) inspectCredential(ctx context.Context, providerName string, env func(string) string, includeActive bool) CredentialInfo {
	if ctx == nil {
		ctx = context.Background()
	}
	if env == nil {
		env = os.Getenv
	}
	if c != nil {
		c.mu.RLock()
		src := c.sources[providerName]
		var activeKey, activeSource string
		if includeActive && c.activeProvider == providerName {
			activeKey = c.activeKey
			activeSource = c.activeSource
		}
		override := c.overrides[providerName]
		overrideSource := c.overrideSources[providerName]
		cfgKey := ""
		if c.config != nil {
			cfgKey = c.config.Keys[providerName]
		}
		c.mu.RUnlock()

		if src != nil {
			if tok, err := src.Token(ctx); err == nil && tok != "" {
				return CredentialInfo{Set: true, Source: "oauth", MaskedKey: MaskAPIKey(tok)}
			}
		}
		if activeKey != "" {
			if activeSource == "" {
				activeSource = "override"
			}
			return CredentialInfo{Set: true, Source: activeSource, MaskedKey: MaskAPIKey(activeKey)}
		}
		if override != "" {
			if overrideSource == "" {
				overrideSource = "override"
			}
			return CredentialInfo{Set: true, Source: overrideSource, MaskedKey: MaskAPIKey(override)}
		}
		if val, varName := envAPIKeyWithSource(providerName, env); val != "" {
			return CredentialInfo{Set: true, Source: "env " + varName, MaskedKey: MaskAPIKey(val)}
		}
		if cfgKey != "" {
			return CredentialInfo{Set: true, Source: "config file", MaskedKey: MaskAPIKey(cfgKey)}
		}
	} else {
		if val, varName := envAPIKeyWithSource(providerName, env); val != "" {
			return CredentialInfo{Set: true, Source: "env " + varName, MaskedKey: MaskAPIKey(val)}
		}
	}

	if strings.EqualFold(strings.TrimSpace(providerName), "ollama") {
		return CredentialInfo{NotNeeded: true, Source: "local, no API key"}
	}
	return CredentialInfo{}
}

// InspectNamedCredential inspects a named credential reference inside
// .credentials.yaml (such as a [[models]] entry's `credential` field) and
// returns non-secret readiness + masked suffix metadata without executing any
// !command reference.
func InspectNamedCredential(path, name string) CredentialInfo {
	name = strings.TrimSpace(name)
	if name == "" {
		return CredentialInfo{}
	}
	creds, err := LoadCredentialFile(path)
	if err != nil {
		return CredentialInfo{
			Set:    false,
			Source: fmt.Sprintf("config credential %q (missing)", name),
		}
	}
	raw, ok := creds[name]
	if !ok || strings.TrimSpace(raw) == "" {
		return CredentialInfo{
			Set:    false,
			Source: fmt.Sprintf("config credential %q (missing)", name),
		}
	}
	switch {
	case strings.HasPrefix(raw, "env:"):
		varName := strings.TrimSpace(strings.TrimPrefix(raw, "env:"))
		if varName == "" {
			return CredentialInfo{
				Set:    false,
				Source: fmt.Sprintf("config credential %q (empty env ref)", name),
			}
		}
		if val := os.Getenv(varName); val != "" {
			return CredentialInfo{
				Set:       true,
				Source:    fmt.Sprintf("config credential %q (env %s)", name, varName),
				MaskedKey: MaskAPIKey(val),
			}
		}
		return CredentialInfo{
			Set:    false,
			Source: fmt.Sprintf("config credential %q (env %s unset)", name, varName),
		}
	case strings.HasPrefix(raw, "!"):
		cmdStr := strings.TrimSpace(strings.TrimPrefix(raw, "!"))
		return CredentialInfo{
			Set:    cmdStr != "",
			Source: fmt.Sprintf("config credential %q (command)", name),
		}
	default:
		return CredentialInfo{
			Set:       true,
			Source:    fmt.Sprintf("config credential %q", name),
			MaskedKey: MaskAPIKey(raw),
		}
	}
}

// StreamKey retains OAuth provenance through the existing string-only
// GetAPIKey callback without changing the returned key or sharing state
// across requests.
func StreamKey(ctx context.Context, name, fallback string, get func(context.Context, string) string) (string, bool) {
	if get != nil {
		var token atomic.Pointer[string]
		if name == "anthropic" {
			ctx = context.WithValue(ctx, oauthMarker{}, &token)
		}
		if key := strings.TrimSpace(get(ctx, name)); key != "" {
			marked := token.Load()
			return key, marked != nil && key == *marked
		}
	}
	return strings.TrimSpace(fallback), false
}

type oauthMarker struct{}

// ResetOverrides drops static keys bound to a prior CLI session. Callers keep
// the same store because model and status commands capture its address.
func (c *CredentialStore) ResetOverrides() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.overrides)
	clear(c.overrideSources)
	c.activeProvider, c.activeKey, c.activeSource = "", "", ""
}
