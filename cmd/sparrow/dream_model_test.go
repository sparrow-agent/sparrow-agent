package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/dreamcmd"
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

func TestDreamInheritsParentEnvModelAndIsolatesCredentials(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".credentials.yaml"), []byte("east-key: sk-east-secret\nwest-key: sk-west-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Child starts from config.toml defaults which differ from the live session.
	base := cliOptions{
		model:           "config-default-model",
		baseURL:         "https://config.example.com/v1",
		protocol:        "openai",
		provider:        "openai",
		apiKey:          "sk-config-key",
		apiKeySource:    "config api_key",
		defaultBaseURL:  "https://config.example.com/v1",
		defaultProtocol: "openai",
		connectionConfig: pubconfig.Config{
			Connections: map[string]pubconfig.Connection{
				"east": {BaseURL: "https://east.example.com/v1", Protocol: "openai", Credential: "east-key"},
				"west": {BaseURL: "https://west.example.com/v1", Protocol: "openai", Credential: "west-key"},
			},
		},
	}
	parent := dreamcmd.ParentModel{
		Model: "live-switched-model", BaseURL: "https://live.example.com/v1", Protocol: "openai",
		Provider: "openai", APIKey: "sk-live-key", APIKeySource: "parent session",
		ThinkingLevel: "high", DefaultBaseURL: "https://config.example.com/v1", DefaultProtocol: "openai",
	}
	envMap := map[string]string{}
	for _, kv := range parent.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	getenv := func(k string) string { return envMap[k] }

	opts := base
	thinking := agentcore.ThinkingMedium
	if err := applyDreamParentFromEnv(&opts, &thinking, getenv); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Empty [dream].model inherits the live tuple, not config.toml default.
	inherit, err := resolveDreamModelSettings(ctx, opts, thinking)
	if err != nil {
		t.Fatal(err)
	}
	if inherit.model != "live-switched-model" || inherit.baseURL != "https://live.example.com/v1" || inherit.apiKey != "sk-live-key" || inherit.thinking != agentcore.ThinkingHigh {
		t.Fatalf("live model tuple not inherited: %+v", inherit)
	}

	// 2. Non-empty [dream].model switches on top of live baseline and uses target credential.
	optsNamed := opts
	optsNamed.dreamCfg = dream.NewConfig(nil, 0, 0).WithModel("east:shared")
	named, err := resolveDreamModelSettings(ctx, optsNamed, thinking)
	if err != nil {
		t.Fatal(err)
	}
	if named.baseURL != "https://east.example.com/v1" || named.apiKey != "sk-east-secret" {
		t.Fatalf("[dream].model should resolve its own credential, got %+v", named)
	}

	// 3. Active parent entry key is not reused when [dream].model targets another entry on the same provider.
	entryParent := parent
	entryParent.ActiveCredential = "live-entry-cred"
	entryParent.APIKeySource = "config credential \"live-entry-cred\""
	for _, kv := range entryParent.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	optsEntry := base
	optsEntry.apiKey = "sk-config-key"
	optsEntry.activeCredential = ""
	if err := applyDreamParentFromEnv(&optsEntry, &thinking, getenv); err != nil {
		t.Fatal(err)
	}
	optsEntry.dreamCfg = dream.NewConfig(nil, 0, 0).WithModel("west:shared")
	west, err := resolveDreamModelSettings(ctx, optsEntry, thinking)
	if err != nil {
		t.Fatal(err)
	}
	if west.apiKey != "sk-west-secret" {
		t.Fatalf("parent active entry key leaked into west target: %+v", west)
	}

	// 4. Invalid parent thinking level is rejected.
	envMap["SPARROW_DREAM_PARENT_THINKING_LEVEL"] = "bogus-level"
	if err := applyDreamParentFromEnv(&optsEntry, &thinking, getenv); err == nil {
		t.Fatal("expected invalid parent thinking level error")
	}
}

func TestDreamParentEntryScopedHeuristicRestoresDefaultURL(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	opts := cliOptions{
		model: "config-model", baseURL: "https://config.example.com/v1", protocol: "openai", provider: "openai",
		defaultBaseURL: "https://config.example.com/v1", defaultProtocol: "openai", entryScoped: false,
	}
	parent := dreamcmd.ParentModel{
		Model: "conn-entry-model", BaseURL: "https://conn-b.example.com/v1", Protocol: "openai",
		Provider: "openai", APIKey: "sk-conn-b", APIKeySource: "parent session",
		EntryScoped: true, DefaultBaseURL: "https://config.example.com/v1", DefaultProtocol: "openai",
	}
	envMap := map[string]string{}
	for _, kv := range parent.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	thinking := agentcore.ThinkingMedium
	if err := applyDreamParentFromEnv(&opts, &thinking, func(k string) string { return envMap[k] }); err != nil {
		t.Fatal(err)
	}
	if !opts.entryScoped {
		t.Fatal("expected entryScoped to be synced from parent")
	}
	// Non-empty [dream].model with a built-in heuristic model id must leave the
	// connection URL and use the startup DefaultBaseURL just like /model.
	opts.dreamCfg = dream.NewConfig(nil, 0, 0).WithModel("gpt-4o-mini")
	got, err := resolveDreamModelSettings(context.Background(), opts, thinking)
	if err != nil {
		t.Fatal(err)
	}
	if got.baseURL != "https://config.example.com/v1" {
		t.Fatalf("heuristic [dream].model should use DefaultBaseURL when leaving entry-scoped model, got %s", got.baseURL)
	}
}
