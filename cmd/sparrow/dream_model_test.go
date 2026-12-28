package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
)

func TestResolveDreamModelSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".credentials.yaml"), []byte("east-key: sk-east-secret\nwest-key: sk-west-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	base := cliOptions{
		model:           "parent-model",
		baseURL:         "https://parent.example.com/v1",
		protocol:        "openai",
		provider:        "openai",
		apiKey:          "sk-parent",
		apiKeySource:    "config api_key",
		defaultBaseURL:  "https://parent.example.com/v1",
		defaultProtocol: "openai",
		connectionConfig: pubconfig.Config{
			Connections: map[string]pubconfig.Connection{
				"east": {BaseURL: "https://east.example.com/v1", Protocol: "openai", Credential: "east-key"},
				"west": {BaseURL: "https://west.example.com/v1", Protocol: "openai", Credential: "west-key"},
			},
		},
	}
	ctx := context.Background()

	inherit, err := resolveDreamModelSettings(ctx, base, agentcore.ThinkingMedium)
	if err != nil {
		t.Fatal(err)
	}
	if inherit.model != "parent-model" || inherit.baseURL != "https://parent.example.com/v1" || inherit.apiKey != "sk-parent" {
		t.Fatalf("empty dream.model should inherit parent tuple, got %+v", inherit)
	}

	for _, tc := range []struct {
		sel     string
		wantURL string
		wantKey string
	}{
		{"east:shared", "https://east.example.com/v1", "sk-east-secret"},
		{"west:shared", "https://west.example.com/v1", "sk-west-secret"},
	} {
		opts := base
		opts.dreamCfg = dream.NewConfig(nil, 0, 0).WithModel(tc.sel)
		got, err := resolveDreamModelSettings(ctx, opts, agentcore.ThinkingMedium)
		if err != nil {
			t.Fatalf("resolve %s: %v", tc.sel, err)
		}
		if got.baseURL != tc.wantURL || got.apiKey != tc.wantKey {
			t.Fatalf("resolve %s: url=%q key=%q, want url=%q key=%q", tc.sel, got.baseURL, got.apiKey, tc.wantURL, tc.wantKey)
		}
		if got.model == "parent-model" {
			t.Fatalf("resolve %s did not switch model: %+v", tc.sel, got)
		}
	}

	// Missing named credential surfaces a clear [dream].model error rather than
	// silently borrowing the parent's API key.
	bad := base
	bad.connectionConfig.Connections = map[string]pubconfig.Connection{
		"east": {BaseURL: "https://east.example.com/v1", Protocol: "openai", Credential: "missing-cred"},
	}
	bad.dreamCfg = dream.NewConfig(nil, 0, 0).WithModel("east:shared")
	_, err = resolveDreamModelSettings(ctx, bad, agentcore.ThinkingMedium)
	if err == nil || !strings.Contains(err.Error(), "[dream].model") || !strings.Contains(err.Error(), "missing-cred") {
		t.Fatalf("expected missing credential error for [dream].model, got %v", err)
	}
}
