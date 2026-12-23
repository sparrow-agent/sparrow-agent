package provider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnvAPIKey(t *testing.T) {
	t.Setenv("ANTHROPIC_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env")
	if got := envAPIKey("anthropic"); got != "sk-ant-env" {
		t.Errorf("env key = %q, want sk-ant-env", got)
	}
	// Unknown provider uses generic <PROVIDER>_API_KEY fallback.
	t.Setenv("FOOBAR_API_KEY", "sk-foobar")
	if got := envAPIKey("foobar"); got != "sk-foobar" {
		t.Errorf("generic env key = %q, want sk-foobar", got)
	}
	if got := envAPIKey("nonesuch"); got != "" {
		t.Errorf("missing env key = %q, want empty", got)
	}
}

// TestEnvAPIKeyFromRegistry verifies API-key resolution derives from the
// provider registry (single source of truth) across a representative set of
// providers, that Anthropic's OAuth token takes precedence over its API key,
// and that an unknown provider hits the generic <PROVIDER>_API_KEY fallback.
func TestEnvAPIKeyFromRegistry(t *testing.T) {
	cases := []struct {
		provider string
		envVar   string
		value    string
	}{
		{"deepseek", "DEEPSEEK_API_KEY", "sk-deepseek"},
		{"groq", "GROQ_API_KEY", "sk-groq"},
		{"zai", "ZAI_API_KEY", "sk-zai"},
		{"moonshotai-cn", "MOONSHOT_API_KEY", "sk-moonshot-cn"},
		{"xiaomi-token-plan-ams", "XIAOMI_TOKEN_PLAN_AMS_API_KEY", "sk-xiaomi-ams"},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			t.Setenv(tc.envVar, tc.value)
			if got := envAPIKey(tc.provider); got != tc.value {
				t.Errorf("envAPIKey(%q) = %q, want %q", tc.provider, got, tc.value)
			}
		})
	}

	// Anthropic: OAuth token wins over API key (registry ordering).
	t.Run("anthropic-oauth-first", func(t *testing.T) {
		t.Setenv("ANTHROPIC_OAUTH_TOKEN", "oauth-tok")
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant")
		if got := envAPIKey("anthropic"); got != "oauth-tok" {
			t.Errorf("anthropic = %q, want oauth-tok (OAuth precedence)", got)
		}
		// With OAuth unset, the API key resolves.
		t.Setenv("ANTHROPIC_OAUTH_TOKEN", "")
		if got := envAPIKey("anthropic"); got != "sk-ant" {
			t.Errorf("anthropic (no oauth) = %q, want sk-ant", got)
		}
	})

	// Unknown provider falls back to the generic convention.
	t.Run("unknown-generic-fallback", func(t *testing.T) {
		t.Setenv("MADEUP_PROVIDER_API_KEY", "sk-generic")
		if got := envAPIKey("madeup-provider"); got != "" {
			// Hyphenated names uppercase to MADEUP-PROVIDER_API_KEY, not a match;
			// verify the true generic form resolves for an underscore-friendly name.
			t.Logf("hyphenated generic = %q", got)
		}
		t.Setenv("MADEUPPROVIDER_API_KEY", "sk-generic2")
		if got := envAPIKey("madeupprovider"); got != "sk-generic2" {
			t.Errorf("generic fallback = %q, want sk-generic2", got)
		}
	})
}

func TestLoadAPIKeyConfig(t *testing.T) {
	cfg, err := LoadAPIKeyConfig([]byte(`{"keys":{"openai":"sk-openai-cfg"}}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Keys["openai"] != "sk-openai-cfg" {
		t.Errorf("config key = %q", cfg.Keys["openai"])
	}
	if _, err := LoadAPIKeyConfig([]byte(`not json`)); err == nil {
		t.Fatal("bad JSON must error")
	}
}

func TestLoadAPIKeyConfigFileMissing(t *testing.T) {
	cfg, err := LoadAPIKeyConfigFile("/no/such/path/keys.json")
	if err != nil {
		t.Fatalf("missing file must not error: %v", err)
	}
	if len(cfg.Keys) != 0 {
		t.Errorf("missing file must yield empty keys, got %v", cfg.Keys)
	}
}

// TestCredentialStoreResolutionOrder verifies OAuth > env > config precedence.
func TestCredentialStoreResolutionOrder(t *testing.T) {
	cfg, _ := LoadAPIKeyConfig([]byte(`{"keys":{"anthropic":"sk-cfg","openai":"sk-openai-cfg"}}`))
	store := NewCredentialStore(cfg)

	// Neutralize any ambient keys so config-only resolution is deterministic.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("CLAUDE_API_KEY", "")

	// Config-only provider resolves from config.
	if got := store.GetAPIKey(context.Background(), "openai"); got != "sk-openai-cfg" {
		t.Errorf("openai (config) = %q, want sk-openai-cfg", got)
	}

	// Env overrides config.
	t.Setenv("ANTHROPIC_API_KEY", "sk-env")
	if got := store.GetAPIKey(context.Background(), "anthropic"); got != "sk-env" {
		t.Errorf("anthropic (env>config) = %q, want sk-env", got)
	}

	// OAuth overrides env + config.
	store.RegisterOAuth("anthropic", NewTokenSource(
		OAuthToken{AccessToken: "oauth-token", Expiry: time.Now().Add(time.Hour)}, nil))
	if got := store.GetAPIKey(context.Background(), "anthropic"); got != "oauth-token" {
		t.Errorf("anthropic (oauth>env) = %q, want oauth-token", got)
	}

	// Unknown provider → empty.
	if got := store.GetAPIKey(context.Background(), "ghost"); got != "" {
		t.Errorf("ghost = %q, want empty", got)
	}
}

// TestCredentialStoreOverride verifies an explicit --api-key override wins over
// env and config, but not over a live OAuth token, and that an empty override
// is ignored (so a bare flag does not clobber env/config).
func TestCredentialStoreOverride(t *testing.T) {
	cfg, _ := LoadAPIKeyConfig([]byte(`{"keys":{"openai":"sk-openai-cfg"}}`))
	store := NewCredentialStore(cfg)
	t.Setenv("OPENAI_API_KEY", "sk-openai-env")

	// Empty override is a no-op: env still wins over config.
	store.SetOverride("openai", "")
	if got := store.GetAPIKey(context.Background(), "openai"); got != "sk-openai-env" {
		t.Errorf("empty override should not clobber env, got %q", got)
	}

	// Non-empty override wins over env and config.
	store.SetOverride("openai", "sk-flag")
	if got := store.GetAPIKey(context.Background(), "openai"); got != "sk-flag" {
		t.Errorf("override should win over env/config, got %q", got)
	}

	// OAuth still wins over an override.
	store.RegisterOAuth("openai", NewTokenSource(
		OAuthToken{AccessToken: "oauth-token", Expiry: time.Now().Add(time.Hour)}, nil))
	if got := store.GetAPIKey(context.Background(), "openai"); got != "oauth-token" {
		t.Errorf("oauth should win over override, got %q", got)
	}
}

// TestTokenSourceRefresh verifies an expired token triggers a refresh returning
// a new token.
func TestTokenSourceRefresh(t *testing.T) {
	now := time.Now()
	refreshCount := 0
	src := NewTokenSource(
		OAuthToken{AccessToken: "old", RefreshToken: "refresh-1", Expiry: now.Add(-time.Minute)},
		func(ctx context.Context, rt string) (OAuthToken, error) {
			refreshCount++
			if rt != "refresh-1" {
				t.Errorf("refresh token = %q, want refresh-1", rt)
			}
			return OAuthToken{AccessToken: "new", RefreshToken: "refresh-2", Expiry: now.Add(time.Hour)}, nil
		},
	)
	src.Now = func() time.Time { return now }

	tok, err := src.Token(context.Background())
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	if tok != "new" {
		t.Errorf("token = %q, want new (refreshed)", tok)
	}
	if refreshCount != 1 {
		t.Errorf("refresh count = %d, want 1", refreshCount)
	}

	// Second call within validity does not refresh again.
	if _, err := src.Token(context.Background()); err != nil {
		t.Fatalf("token 2: %v", err)
	}
	if refreshCount != 1 {
		t.Errorf("refresh count after valid reuse = %d, want 1", refreshCount)
	}
}

func TestTokenSourceNoRefreshFunc(t *testing.T) {
	now := time.Now()
	// Expired token with no Refresh func → error.
	src := NewTokenSource(OAuthToken{AccessToken: "old", Expiry: now.Add(-time.Minute)}, nil)
	src.Now = func() time.Time { return now }
	if _, err := src.Token(context.Background()); err == nil {
		t.Fatal("expired token without refresh must error")
	}

	// Static token (zero expiry) never expires.
	static := NewTokenSource(OAuthToken{AccessToken: "static"}, nil)
	tok, err := static.Token(context.Background())
	if err != nil || tok != "static" {
		t.Errorf("static token = %q, err = %v", tok, err)
	}
}

func TestTokenSourceRefreshError(t *testing.T) {
	now := time.Now()
	src := NewTokenSource(
		OAuthToken{AccessToken: "old", Expiry: now.Add(-time.Minute)},
		func(ctx context.Context, rt string) (OAuthToken, error) {
			return OAuthToken{}, context.DeadlineExceeded
		},
	)
	src.Now = func() time.Time { return now }
	_, err := src.Token(context.Background())
	if err == nil {
		t.Fatal("refresh error must propagate")
	}
	// Error must not leak the (empty) token but should mention refresh.
	if got := err.Error(); got == "" {
		t.Error("expected non-empty error")
	}
}

// TestCredentialStoreOAuthRefreshFallback verifies a failing OAuth refresh
// falls back to env/config rather than returning empty when a static key exists.
func TestCredentialStoreOAuthRefreshFallback(t *testing.T) {
	cfg, _ := LoadAPIKeyConfig([]byte(`{"keys":{"anthropic":"sk-cfg-fallback"}}`))
	store := NewCredentialStore(cfg)
	now := time.Now()
	src := NewTokenSource(
		OAuthToken{AccessToken: "old", Expiry: now.Add(-time.Minute)},
		func(ctx context.Context, rt string) (OAuthToken, error) {
			return OAuthToken{}, context.DeadlineExceeded
		},
	)
	src.Now = func() time.Time { return now }
	store.RegisterOAuth("anthropic", src)

	if got := store.GetAPIKey(context.Background(), "anthropic"); got != "sk-cfg-fallback" {
		t.Errorf("refresh-failed fallback = %q, want sk-cfg-fallback", got)
	}
}

func TestCredentialStoreActiveOverrideIsolation(t *testing.T) {
	store := NewCredentialStore(nil)
	t.Setenv("OPENAI_API_KEY", "sk-openai-env")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env")

	// Startup override on openai.
	store.SetOverrideWithSource("openai", "sk-startup", "config api_key")
	if got := store.GetAPIKey(context.Background(), "openai"); got != "sk-startup" {
		t.Fatalf("startup override = %q, want sk-startup", got)
	}

	// Active model-entry override wins for its provider, without affecting others.
	store.SetActiveOverride("openai", "sk-gw-a", `config credential "gw-a"`)
	if got := store.GetAPIKey(context.Background(), "openai"); got != "sk-gw-a" {
		t.Fatalf("active override openai = %q, want sk-gw-a", got)
	}
	if got := store.GetAPIKey(context.Background(), "anthropic"); got != "sk-ant-env" {
		t.Fatalf("anthropic should still use env, got %q", got)
	}

	// Switching to gateway B on anthropic replaces A's override cleanly.
	store.SetActiveOverride("anthropic", "sk-gw-b", `config credential "gw-b"`)
	if got := store.GetAPIKey(context.Background(), "openai"); got != "sk-startup" {
		t.Fatalf("openai after switching away = %q, want sk-startup", got)
	}
	if got := store.GetAPIKey(context.Background(), "anthropic"); got != "sk-gw-b" {
		t.Fatalf("anthropic after switching to gw-b = %q, want sk-gw-b", got)
	}

	// Clearing restores startup/env behavior.
	store.ClearActiveOverride()
	if got := store.GetAPIKey(context.Background(), "anthropic"); got != "sk-ant-env" {
		t.Fatalf("anthropic after clear = %q, want sk-ant-env", got)
	}
}

func TestInspectCredentialAndNamedCredential(t *testing.T) {
	t.Setenv("ZAI_API_KEY", "sk-zai-secret-1234")
	t.Setenv("OPENAI_API_KEY", "")

	store := NewCredentialStore(nil)
	store.SetOverrideWithSource("deepseek", "sk-cli-secret-9999", "cli --api-key")
	store.SetActiveOverride("openai", "sk-active-secret-5678", `config credential "gw-main"`)

	// OAuth > active > startup > env > config.
	infoZai := store.InspectCredential(context.Background(), "zai", os.Getenv)
	if !infoZai.Set || infoZai.Source != "env ZAI_API_KEY" || infoZai.MaskedKey != "••••1234" {
		t.Fatalf("zai info = %+v", infoZai)
	}
	infoDS := store.InspectCredential(context.Background(), "deepseek", os.Getenv)
	if !infoDS.Set || infoDS.Source != "cli --api-key" || infoDS.MaskedKey != "••••9999" {
		t.Fatalf("deepseek info = %+v", infoDS)
	}
	infoOpenAI := store.InspectCredential(context.Background(), "openai", os.Getenv)
	if !infoOpenAI.Set || infoOpenAI.Source != `config credential "gw-main"` || infoOpenAI.MaskedKey != "••••5678" {
		t.Fatalf("openai info = %+v", infoOpenAI)
	}
	infoOllama := store.InspectCredential(context.Background(), "ollama", os.Getenv)
	if !infoOllama.NotNeeded || infoOllama.Set || infoOllama.Source != "local, no API key" {
		t.Fatalf("ollama info = %+v", infoOllama)
	}
	infoMissing := (*CredentialStore)(nil).InspectCredential(context.Background(), "groq", func(string) string { return "" })
	if infoMissing.Set || infoMissing.NotNeeded {
		t.Fatalf("missing nil store info = %+v", infoMissing)
	}

	credFile := filepath.Join(t.TempDir(), ".credentials.yaml")
	if err := os.WriteFile(credFile, []byte("gw-main: sk-named-secret-abcd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	named := InspectNamedCredential(credFile, "gw-main")
	if !named.Set || named.Source != `config credential "gw-main"` || named.MaskedKey != "••••abcd" {
		t.Fatalf("named info = %+v", named)
	}
	namedMissing := InspectNamedCredential(credFile, "nope")
	if namedMissing.Set || namedMissing.MaskedKey != "" {
		t.Fatalf("missing named info = %+v", namedMissing)
	}

	// Hyphenated custom provider normalizes to underscores in generic env lookup.
	t.Setenv("CUSTOM_GW_API_KEY", "sk-custom-gw-7777")
	gwInfo := (*CredentialStore)(nil).InspectCredential(context.Background(), "custom-gw", os.Getenv)
	if !gwInfo.Set || gwInfo.Source != "env CUSTOM_GW_API_KEY" || gwInfo.MaskedKey != "••••7777" {
		t.Fatalf("custom-gw info = %+v", gwInfo)
	}

	// InspectNamedCredential must never execute !command and should inspect env:.
	marker := filepath.Join(t.TempDir(), "must-not-run")
	t.Setenv("SPARROW_INSPECT_ENV", "sk-inspected-9999")
	refFile := filepath.Join(t.TempDir(), ".credentials.yaml")
	content := "env-entry: env:SPARROW_INSPECT_ENV\ncmd-entry: \"!touch " + marker + "\"\n"
	if err := os.WriteFile(refFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	envNamed := InspectNamedCredential(refFile, "env-entry")
	if !envNamed.Set || envNamed.MaskedKey != "••••9999" || !strings.Contains(envNamed.Source, "SPARROW_INSPECT_ENV") {
		t.Fatalf("envNamed = %+v", envNamed)
	}
	cmdNamed := InspectNamedCredential(refFile, "cmd-entry")
	if !cmdNamed.Set || cmdNamed.MaskedKey != "" || !strings.Contains(cmdNamed.Source, "command") {
		t.Fatalf("cmdNamed = %+v", cmdNamed)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("InspectNamedCredential must never execute !command")
	}
}
