package provider

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRoutingDefaults(t *testing.T) {
	for name, want := range map[string]string{"google": "/v1beta/openai", "mistral": "/v1", "fireworks": "/inference/v1", "vercel-ai-gateway": "/v1", "opencode": "/zen/v1"} {
		spec := specFor(t, name)
		if !strings.HasSuffix(spec.DefaultBaseURL, want) {
			t.Error(name, spec.DefaultBaseURL)
		}
	}
	for _, name := range []string{"nvidia", "openrouter"} {
		p, _, err := buildPresetProvider(name, "m", "", "", envFrom(map[string]string{strings.ToUpper(name) + "_BASE_URL": " https://custom/v1/ "}))
		if err != nil || baseURLOf(t, p) != "https://custom/v1" {
			t.Error(name, err)
		}
	}
	if key, _ := envAPIKeyWithSource("anthropic", envFrom(map[string]string{"ANTHROPIC_OAUTH_TOKEN": " ", "ANTHROPIC_API_KEY": " k\n"})); key != "k" {
		t.Error("blank key shadowed fallback")
	}
	if _, name, err := ResolveNamedProvider(" Mistral ", "m", "", "", nil); err != nil || name != "mistral" {
		t.Error(name, err)
	}
}
func TestSpecialRequests(t *testing.T) {
	env := envFrom(map[string]string{"AZURE_OPENAI_API_KEY": "k", "AZURE_OPENAI_API_VERSION": "2024-10-21", "AZURE_OPENAI_DEPLOYMENT_NAME_MAP": "m=prod", "GOOGLE_CLOUD_PROJECT": "p", "GOOGLE_CLOUD_LOCATION": "us", "GOOGLE_CLOUD_API_KEY": "k", "AWS_BEARER_TOKEN_BEDROCK": "k", "CLOUDFLARE_API_KEY": "k", "CLOUDFLARE_ACCOUNT_ID": "a", "CLOUDFLARE_GATEWAY_ID": "g"})
	for _, tt := range []struct{ name, path, header, value string }{
		{"azure-openai-responses", "/openai/deployments/prod/chat/completions?api-version=2024-10-21", "api-key", "k"},
		{"amazon-bedrock", "/anthropic/v1/messages", "Authorization", "Bearer k"},
		{"google-vertex", "/chat/completions", "Authorization", "Bearer k"},
		{"cloudflare-workers-ai", "/chat/completions", "Authorization", "Bearer k"},
		{"cloudflare-ai-gateway", "/messages", "x-api-key", "k"},
		{"anthropic", "/messages", "Authorization", "Bearer sk-ant-oat-test"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI != tt.path || r.Header.Get(tt.header) != tt.value {
					t.Errorf("request %s %v", r.RequestURI, r.Header)
				}
				if strings.HasSuffix(tt.path, "/messages") && r.Header.Get("anthropic-version") == "" {
					t.Error("missing version")
				}
			}))
			defer srv.Close()
			p, _, err := ResolveNamedProvider(tt.name, "m", srv.URL+"///", "", env)
			if err != nil {
				t.Fatal(err)
			}
			if p.Name() != tt.name {
				t.Errorf("name %q", p.Name())
			}
			key := " k\n"
			if tt.name == "anthropic" {
				key = " sk-ant-oat-test "
			}
			s, err := p.StreamCompletion(t.Context(), CompletionRequest{Model: "m", Config: StreamConfig{APIKey: key}})
			if err != nil {
				t.Fatal(err)
			}
			for range s.Events() {
			}
		})
	}
}

func TestAnthropicOAuthSource(t *testing.T) {
	t.Setenv("ANTHROPIC_OAUTH_TOKEN", "env-token")
	store := NewCredentialStore(nil)
	store.RegisterOAuth("anthropic", NewTokenSource(OAuthToken{AccessToken: " opaque "}, nil))
	key, oauth := StreamKey(t.Context(), "anthropic", "", store.GetAPIKey)
	if !oauth || key != "opaque" {
		t.Fatal("lost registered token source")
	}
	for _, cfg := range []StreamConfig{{APIKey: key, OAuth: oauth}, {APIKey: "env-token"}} {
		cs := newCaptureServer(t, anthropicToolUseSSE)
		stream, err := NewAnthropicProvider(cs.srv.URL, nil).StreamCompletion(t.Context(), CompletionRequest{Model: "test", Config: cfg})
		if err != nil {
			t.Fatal(err)
		}
		drainStream(t, stream)
		if cs.headers.Get("Authorization") != "Bearer "+cfg.APIKey || cs.headers.Get("x-api-key") != "" || cs.headers.Get("anthropic-version") == "" {
			t.Fatal("unexpected OAuth headers")
		}
	}
}

func TestVertexRejectsUntrustedADC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adc.json")
	if err := os.WriteFile(path, []byte(`{"type":"authorized_user","token_uri":"https://invalid.example/token","refresh_token":"secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := vertexToken(t.Context(), path); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("expected safe rejection")
	}
}

func TestFallbackGatewayURLs(t *testing.T) {
	for model, name := range map[string]string{"nvidia/vendor/m": "nvidia", "vendor/other": "openrouter"} {
		p, got, err := ResolveProvider(model, "", "", "", envFrom(map[string]string{strings.ToUpper(name) + "_BASE_URL": "https://custom/v1"}))
		if err != nil || got != name || baseURLOf(t, p) != "https://custom/v1" {
			t.Errorf("%s: %s %v", model, got, err)
		}
	}
}
