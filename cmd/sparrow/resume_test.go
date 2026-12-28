package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/headless"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/prompts"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

func TestResumeOptionsAndLiveConnection(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "")
	base := cliOptions{model: "default", defaultBaseURL: "https://other.example", apiKey: "unrelated", models: []config.ModelConfig{{ID: "catalog", BaseURL: "https://target.example", Protocol: "openai", ThinkingLevel: "low"}}}
	h := session.SessionHeader{ID: "s", Model: "wire", Connection: "catalog", Provider: "openai", BaseURL: "https://target.example", Protocol: "openai/resp_api", ThinkingLevel: "high"}
	unchanged := func(string) bool { return false }
	live := &cli.LiveConfig{ProviderName: "openai", BaseURL: "https://other.example"}
	creds := cli.NewCredentialStore("openai", "old", "config api_key", "")
	restore := resumeLive(base, unchanged, io.Discard)
	if err := restore(h, live, creds); err != nil {
		t.Fatal(err)
	}
	if live.Model != "catalog" || live.ProviderName != "openai" || live.Protocol != h.Protocol || live.BaseURL != h.BaseURL || live.ThinkingLevel != "high" || creds.GetAPIKey(t.Context(), "openai") != "" {
		t.Fatal("incorrect route or leaked key")
	}
	h.BaseURL = "https://unexpected.example"
	if err := restore(h, live, creds); err == nil || live.BaseURL != "https://target.example" {
		t.Fatal("unverified session changed live route")
	}
	base.model, base.thinkingLevel, base.baseURL = "explicit", "off", "https://explicit.example"
	o, err := resolveSessionOptions(base, h, func(k string) bool { return k == "model" || k == "thinking-level" || k == "base-url" }, io.Discard)
	if err != nil || o.model != "explicit" || o.thinkingLevel != "off" || o.baseURL != base.baseURL || o.apiKey != "" {
		t.Fatal("CLI precedence", err)
	}
}

func TestResumeConfiguredGatewayWithoutNamedCredential(t *testing.T) {
	const endpoint = "https://configured.example/v1"
	h := session.SessionHeader{ID: "saved", Model: "custom", Provider: "openai", BaseURL: endpoint, Protocol: "openai"}
	base := cliOptions{model: "claude-opus-4-8", models: []config.ModelConfig{{ID: "custom", BaseURL: endpoint, Protocol: "openai"}}}
	unchanged := func(string) bool { return false }
	for _, key := range []string{"", "from-config"} {
		t.Setenv("OPENAI_API_KEY", "from-env")
		base.apiKey = key
		creds := cli.NewCredentialStore("openai", "prior", "", "")
		live := &cli.LiveConfig{}
		if err := resumeLive(base, unchanged, io.Discard)(h, live, creds); err != nil {
			t.Fatal(err)
		}
		want := key
		if want == "" {
			want = "from-env"
		}
		if live.BaseURL != endpoint || creds.GetAPIKey(t.Context(), "openai") != want {
			t.Fatal("lost configured credential")
		}
	}
	base.baseURL = "https://different.example"
	if _, err := resolveSessionOptions(base, h, func(k string) bool { return k == "base-url" }, io.Discard); err == nil {
		t.Fatal("forwarded environment credential to override")
	}
}

func TestHeadlessContinueRestoresRouteAndExplicitPrompt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Chdir(t.TempDir())
	const key = "test-key-never-persist"
	requests := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("wrong authorization")
		}
		requests <- string(body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	store, err := headless.SessionStore()
	if err != nil {
		t.Fatal(err)
	}
	cwd, _ := os.Getwd()
	h := session.SessionHeader{ID: "saved", CreatedAt: time.Now(), Cwd: cwd, Model: "saved-model", Provider: "openai", Protocol: "openai", BaseURL: srv.URL, ThinkingLevel: "low", SystemPrompt: "saved prompt"}
	if err := store.Save(h, nil); err != nil {
		t.Fatal(err)
	}
	for _, explicit := range []bool{false, true} {
		var out, diag bytes.Buffer
		o := cliOptions{model: "default", continueLast: true, prompt: "question", outputFmt: "text", baseURL: srv.URL, defaultBaseURL: srv.URL, protocol: "openai", defaultProtocol: "openai", apiKey: key, systemPrompt: "replacement", noTools: true, noSkills: true, changed: func(k string) bool { return k == "system-prompt" && explicit }}
		if code := dispatch(t.Context(), o, &out, &diag); code != 0 {
			t.Fatalf("exit %d: %s", code, diag.String())
		}
		select {
		case body := <-requests:
			if !strings.Contains(body, "saved-model") || strings.Contains(body, "saved prompt") == explicit || strings.Contains(body, "replacement") != explicit {
				t.Fatal("wrong model or system prompt")
			}
		default:
			t.Fatal("no request")
		}
	}
	raw, err := os.ReadFile(filepath.Join(store.Dir(), session.FileName(h.ID)))
	if err != nil || bytes.Contains(raw, []byte(key)) {
		t.Fatal("invalid transcript or stored key", err)
	}
	saved, _, _, err := store.LoadActiveBranch(h.ID, "")
	if err != nil || saved.ThinkingLevel != "low" || saved.BaseURL != srv.URL || saved.Protocol != "openai" || !strings.Contains(saved.SystemPrompt, "replacement") {
		t.Fatal("lost route", err)
	}
}

func TestSessionOmitsURLSecrets(t *testing.T) {
	var h session.SessionHeader
	for _, endpoint := range []string{"https://secret@host/v1", "https://host/v1?key=secret", "https://host/#secret"} {
		cli.SyncSession(&h, &cli.LiveConfig{BaseURL: endpoint, ActiveCredential: "secret"}, "")
		raw, _ := json.Marshal(h)
		if bytes.Contains(raw, []byte("secret")) {
			t.Fatal("stored credentials")
		}
	}
}

func TestNamedConnectionsWireAndResume(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Chdir(t.TempDir())
	t.Setenv("OPENAI_API_KEY", "ambient")
	if err := os.WriteFile(provider.CredentialFilePath(), []byte("east: key-east\nwest: key-west\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := pubconfig.Config{Model: "shared", Connection: "east", APIKey: "unrelated", Connections: map[string]pubconfig.Connection{}}
	hits := make(chan string, 5)
	for i, name := range []string{"east", "west"} {
		tier := []string{"flex", "priority"}[i]
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var b map[string]any
			if json.NewDecoder(r.Body).Decode(&b) != nil || b["model"] != "shared" || b["service_tier"] != tier || b["max_completion_tokens"] != float64(300+i) || r.Header.Get("Authorization") != "Bearer key-"+name {
				t.Errorf("incorrect request for %s", name)
			}
			hits <- name
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()
		cfg.Connections[name] = pubconfig.Connection{BaseURL: srv.URL, Credential: name}
		cfg.Models = append(cfg.Models, pubconfig.ModelEntry{ID: "shared", Connection: name, MaxOutputTokens: 300 + i, ServiceTier: tier, ThinkingLevel: "off"})
	}
	changed := func(string) bool { return false }
	o := cliOptions{prompt: "q", noSkills: true, noTools: true, outputFmt: "text", changed: changed}
	applyFileConfig(&o, cfg, changed)
	for _, name := range []string{"east", "west", "west"} {
		var errOut bytes.Buffer
		if code := dispatch(t.Context(), o, io.Discard, &errOut); code != 0 {
			t.Fatalf("%d: %s", code, errOut.String())
		}
		select {
		case got := <-hits:
			if got != name {
				t.Fatal(got, name)
			}
		default:
			t.Fatal("no request")
		}
		if name == "east" {
			o.connection = "west"
		} else {
			o.connection = ""
			o.continueLast = true
		}
	}
	resolved, err := resolveSessionOptions(o, session.SessionHeader{}, changed, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	live := &cli.LiveConfig{ConfiguredModels: resolved.models}
	creds := provider.NewCredentialStore(nil)
	for _, name := range []string{"west", "east"} {
		if msg, ok := prompts.SwitchModel(live, creds, name+":shared"); !ok || live.Model != "shared" || creds.GetAPIKey(t.Context(), "openai") != "key-"+name || live.ActiveModelEntry.Connection != name {
			t.Fatal(msg)
		}
	}
	h := session.SessionHeader{ID: "session", Connection: "east:shared", Model: "shared", Provider: "openai", BaseURL: live.BaseURL, Protocol: live.Protocol}
	for _, field := range []string{"url", "provider", "protocol"} {
		old := h
		switch field {
		case "url":
			old.BaseURL = ""
		case "provider":
			old.Provider = "anthropic"
		case "protocol":
			old.Protocol = "openai/resp_api"
		}
		if _, err := resolveSessionOptions(o, old, changed, io.Discard); err == nil || !strings.Contains(err.Error(), "--connection") {
			t.Fatalf("%s: %v", field, err)
		}
	}
	next := *live.ActiveModelEntry
	next.ID = "east:next"
	next.Credential = "missing"
	live.ConfiguredModels = append(live.ConfiguredModels, next)
	creds.SetActiveOverride("openai", "explicit", "cli --api-key")
	other := next
	other.Connection, other.ID, other.Credential = "other", "other:next", ""
	live.ConfiguredModels = append(live.ConfiguredModels, other)
	choices := prompts.BuildModelChoices(live, creds)
	if choices[len(choices)-2].CredStatus != "set" || choices[len(choices)-1].CredStatus != "not set" {
		t.Fatal("wrong scoped credential status", choices)
	}
	if _, ok := prompts.SwitchModel(live, creds, other.ID); ok {
		t.Fatal("ambient key should not be inherited")
	}
	for _, id := range []string{"east:next", "east:shared", "west:shared"} {
		expected := "explicit"
		if id == "west:shared" {
			expected = "key-west"
		}
		if msg, ok := prompts.SwitchModel(live, creds, id); !ok || creds.GetAPIKey(t.Context(), "openai") != expected {
			t.Fatal(msg)
		}
	}
	o.connection = "unknown"
	if _, err := resolveSessionOptions(o, session.SessionHeader{}, changed, io.Discard); err == nil {
		t.Fatal("unknown connection")
	}
	o.connection = "east"
	cfg.Connections["east"] = pubconfig.Connection{BaseURL: "https://other.invalid"}
	if _, err := resolveSessionOptions(o, session.SessionHeader{}, changed, io.Discard); err == nil {
		t.Fatal("ambient key could leak")
	}
}

func TestDefaultModelUpdatesRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	data := `model = "east:shared#v1" # startup
connection = "east" # route
[connections.east]
base_url = "https://east.invalid"
[connections.west]
base_url = "https://west.invalid"
model = "other"
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	store := pubconfig.NewStore(path)
	if err := store.SetDefaultModel("west:shared"); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if saved.Config.Connection != "west" || !strings.Contains(string(raw), "# route") || !strings.Contains(string(raw), "# startup") || strings.Contains(string(raw), "#v1") {
		t.Fatal(string(raw))
	}
	changed := func(string) bool { return false }
	var o cliOptions
	applyFileConfig(&o, saved.Config, changed)
	if err := selectConnection(&o, session.SessionHeader{}, changed); err != nil || o.model != "west:shared" {
		t.Fatal(o.model, err)
	}
	o.connectionConfig.Connection = "east"
	found := false
	for _, d := range pubconfig.Validate(o.connectionConfig) {
		if d.Field == "connection" && d.Severity == pubconfig.SeverityError {
			found = true
		}
	}
	if !found {
		t.Fatal("doctor missed conflicting selectors")
	}
	o.connection = ""
	if err := selectConnection(&o, session.SessionHeader{}, changed); err == nil {
		t.Fatal("conflicting config accepted")
	}
	for model, want := range map[string]string{"shared": "west:shared", "": "west:other"} {
		o = cliOptions{}
		saved.Config.Model = model
		applyFileConfig(&o, saved.Config, changed)
		if err := selectConnection(&o, session.SessionHeader{}, changed); err != nil || o.model != want {
			t.Fatal(model, o.model, err)
		}
	}
}

func TestSessionProviderSource(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		base := cliOptions{model: "gpt-4o"}
		if explicit {
			base.provider = "openrouter"
		}
		got, err := resolveSessionOptions(base, session.SessionHeader{Model: "gpt-4o", Provider: "openrouter"}, func(name string) bool { return explicit && name == "provider" }, io.Discard)
		if err != nil || got.provider != "openrouter" || got.providerExplicit != explicit {
			t.Fatalf("provider=%q explicit=%v, want explicit=%v, err=%v", got.provider, got.providerExplicit, explicit, err)
		}
	}
}
