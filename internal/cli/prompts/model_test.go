package prompts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// TestModelCommandSwitchesToBareProviderName verifies /model zai selects the
// zai provider's default model (issue #564): live.Model carries the concrete
// preset id so the next turn's wire request targets a real model instead of
// sending the literal provider name to OpenRouter.
func TestModelCommandSwitchesToBareProviderName(t *testing.T) {
	live := &cli.LiveConfig{Model: "openrouter/free", ProviderName: "openrouter"}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, provider.NewCredentialStore(nil))

	out, err := reg.ResolveOutcome("/model zai")
	if err != nil {
		t.Fatalf("ResolveOutcome /model zai: %v", err)
	}
	if live.Model != "glm-5.4" {
		t.Errorf("live.Model = %q, want glm-5.4", live.Model)
	}
	if live.ProviderName != "zai" {
		t.Errorf("live.ProviderName = %q, want zai", live.ProviderName)
	}
	if !strings.Contains(out.Message, "glm-5.4") || !strings.Contains(out.Message, "zai") {
		t.Errorf("message = %q, want it to mention glm-5.4 (zai)", out.Message)
	}
}

// TestModelCommandConcreteIdUnchanged verifies a concrete model id switches
// verbatim, and a bare provider name without preset models reports the
// mismatch instead of silently falling back to OpenRouter.
func TestModelCommandConcreteIdUnchanged(t *testing.T) {
	live := &cli.LiveConfig{Model: "openrouter/free", ProviderName: "openrouter"}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, provider.NewCredentialStore(nil))

	out, err := reg.ResolveOutcome("/model glm-5.2")
	if err != nil {
		t.Fatalf("ResolveOutcome /model glm-5.2: %v", err)
	}
	if live.Model != "glm-5.2" || live.ProviderName != "zai" {
		t.Errorf("live = (%q, %q), want (glm-5.2, zai)", live.Model, live.ProviderName)
	}
	if !strings.Contains(out.Message, "glm-5.2") {
		t.Errorf("message = %q, want it to mention glm-5.2", out.Message)
	}

	// A concrete id for another provider switches verbatim as before.
	out, err = reg.ResolveOutcome("/model deepseek-v4-pro")
	if err != nil {
		t.Fatalf("ResolveOutcome /model deepseek-v4-pro: %v", err)
	}
	if live.Model != "deepseek-v4-pro" || live.ProviderName != "deepseek" {
		t.Errorf("live = (%q, %q), want (deepseek-v4-pro, deepseek)", live.Model, live.ProviderName)
	}
}

// TestModelsFetchCommandAndSwitch drives "/models fetch" against an
// httptest endpoint (issue #566): the catalog lands on live.FetchedModels,
// and switching to a fetched id stays on the gateway that served it instead
// of falling through the heuristic chain.
func TestModelsFetchCommandAndSwitch(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data":[{"id":"m-b"},{"id":"m-a"},{"id":"m-b"}]}`))
	}))
	defer srv.Close()

	live := &cli.LiveConfig{Model: "openrouter/free", ProviderName: "openai", BaseURL: srv.URL + "/v1"}
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride("openai", "test-key")
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, creds)

	out, err := reg.ResolveOutcome("/models fetch")
	if err != nil {
		t.Fatalf("ResolveOutcome /models fetch: %v", err)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("Authorization = %q, want Bearer test-key", gotAuth)
	}
	if len(live.FetchedModels) != 2 || live.FetchedModels[0] != "m-a" || live.FetchedModels[1] != "m-b" {
		t.Fatalf("live.FetchedModels = %v, want [m-a m-b]", live.FetchedModels)
	}
	if live.FetchedAt.IsZero() {
		t.Error("FetchedAt not stamped")
	}
	if !strings.Contains(out.Message, "2 models") {
		t.Errorf("message = %q, want it to mention 2 models", out.Message)
	}

	// Switching to a fetched id pins the live provider.
	out, err = reg.ResolveOutcome("/model m-b")
	if err != nil {
		t.Fatalf("ResolveOutcome /model m-b: %v", err)
	}
	if live.Model != "m-b" || live.ProviderName != "openai" {
		t.Fatalf("live = (%q, %q), want (m-b, openai)", live.Model, live.ProviderName)
	}
	if models := live.Provider.Models(); len(models) != 1 || models[0].ID != "m-b" || models[0].Provider != "openai" {
		t.Fatalf("wire models = %+v, want one openai/m-b entry", models)
	}
	if !strings.Contains(out.Message, "fetched catalog") {
		t.Errorf("message = %q, want the fetched-catalog note", out.Message)
	}
}

// TestModelsFetchDegrades verifies a failing endpoint degrades gracefully:
// the error is reported and the static preset listing still works.
func TestModelsFetchDegrades(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	live := &cli.LiveConfig{Model: "openrouter/free", ProviderName: "openai", BaseURL: srv.URL}
	creds := provider.NewCredentialStore(nil)
	creds.SetOverride("openai", "test-key")
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, creds)

	out, err := reg.ResolveOutcome("/models fetch")
	if err != nil {
		t.Fatalf("ResolveOutcome /models fetch: %v", err)
	}
	if live.FetchedModels != nil {
		t.Errorf("live.FetchedModels = %v, want nil after failed fetch", live.FetchedModels)
	}
	if !strings.Contains(out.Message, "fetch failed") {
		t.Errorf("message = %q, want the fetch-failed note", out.Message)
	}
	if live.Model != "openrouter/free" {
		t.Errorf("live.Model = %q, want unchanged", live.Model)
	}
}

func TestModelCommandConfiguredListAndPriority(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("OPENAI_API_KEY", "sk-openai-env")
	t.Setenv("ZAI_API_KEY", "sk-zai-env")
	if err := os.WriteFile(filepath.Join(home, ".credentials.yaml"), []byte("gw-a: sk-gw-a\ngw-b: sk-gw-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	live := &cli.LiveConfig{
		Model:        "glm-5.4",
		ProviderName: "zai",
		ConfiguredModels: []config.ModelConfig{
			{ID: "glm-5.4", Label: "GLM 5.4"},
			{ID: "deepseek-flash", Provider: "deepseek"},
			{ID: "my-model", Label: "My Gateway", BaseURL: "https://gw-a.example/v1", Protocol: "openai", Credential: "gw-a"},
			{ID: "my-ant", Label: "My Ant Gateway", BaseURL: "https://gw-b.example/v1", Protocol: "anthropic", Credential: "gw-b"},
			{ID: "broken-cred", BaseURL: "https://gw-c.example/v1", Protocol: "openai", Credential: "does-not-exist"},
		},
		EntryScoped: true,
	}
	creds := provider.NewCredentialStore(nil)
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, creds)

	// Bare /model lists configured models with active marker.
	out, err := reg.ResolveOutcome("/model")
	if err != nil {
		t.Fatalf("ResolveOutcome /model: %v", err)
	}
	if !strings.Contains(out.Message, "* GLM 5.4 (glm-5.4)") || !strings.Contains(out.Message, "My Gateway (my-model)") {
		t.Fatalf("unexpected bare /model listing:\n%s", out.Message)
	}

	// Switch to custom gateway entry: must route to custom base_url and bind gw-a credential.
	out, err = reg.ResolveOutcome("/model my-model")
	if err != nil {
		t.Fatalf("ResolveOutcome /model my-model: %v", err)
	}
	if live.Model != "my-model" || live.ProviderName != "openai" || live.BaseURL != "https://gw-a.example/v1" {
		t.Fatalf("live after my-model = (%q, %q, %q)", live.Model, live.ProviderName, live.BaseURL)
	}
	if got := creds.GetAPIKey(context.Background(), "openai"); got != "sk-gw-a" {
		t.Fatalf("GetAPIKey(openai) = %q, want sk-gw-a", got)
	}

	// Missing credential must fail without mutating live or active override.
	out, err = reg.ResolveOutcome("/model broken-cred")
	if err != nil {
		t.Fatalf("ResolveOutcome /model broken-cred: %v", err)
	}
	if !strings.Contains(out.Message, "cannot switch") || live.Model != "my-model" {
		t.Fatalf("broken-cred should fail cleanly leaving live unchanged; msg=%q model=%q", out.Message, live.Model)
	}

	// Switch to second gateway using anthropic + gw-b credential.
	_, err = reg.ResolveOutcome("/model my-ant")
	if err != nil {
		t.Fatalf("ResolveOutcome /model my-ant: %v", err)
	}
	if live.ProviderName != "anthropic" || live.BaseURL != "https://gw-b.example/v1" {
		t.Fatalf("live after my-ant = (%q, %q)", live.ProviderName, live.BaseURL)
	}
	if got := creds.GetAPIKey(context.Background(), "openai"); got != "sk-openai-env" {
		t.Fatalf("openai key leaked after switching away: got %q, want sk-openai-env", got)
	}
	if got := creds.GetAPIKey(context.Background(), "anthropic"); got != "sk-gw-b" {
		t.Fatalf("GetAPIKey(anthropic) = %q, want sk-gw-b", got)
	}

	// Switch to a non-configured heuristic preset: must clear custom gateway URL/protocol and active credential.
	out, err = reg.ResolveOutcome("/model glm-5.3")
	if err != nil {
		t.Fatalf("ResolveOutcome /model glm-5.3: %v", err)
	}
	if live.Model != "glm-5.3" || live.ProviderName != "zai" || live.BaseURL != "" || live.Protocol != "" {
		t.Fatalf("live after heuristic switch = (%q, %q, %q, %q)", live.Model, live.ProviderName, live.BaseURL, live.Protocol)
	}
	if live.EntryScoped || live.ActiveCredential != "" {
		t.Fatalf("entry-scoped state not cleared: %+v", live)
	}
}

func TestModelCommandCLIKeyWinsOverEntryCredential(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	live := &cli.LiveConfig{
		Model:        "glm-5.4",
		ProviderName: "zai",
		ConfiguredModels: []config.ModelConfig{
			// Even with a missing credential ref, CLI --api-key for openai must win and succeed.
			{ID: "my-model", BaseURL: "https://gw.example/v1", Protocol: "openai", Credential: "missing-ref"},
		},
	}
	creds := provider.NewCredentialStore(nil)
	creds.SetOverrideWithSource("openai", "sk-cli-override", "cli --api-key")
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, creds)

	out, err := reg.ResolveOutcome("/model my-model")
	if err != nil {
		t.Fatalf("ResolveOutcome /model my-model: %v", err)
	}
	if live.Model != "my-model" || live.ProviderName != "openai" {
		t.Fatalf("live = (%q, %q), want (my-model, openai): msg=%q", live.Model, live.ProviderName, out.Message)
	}
	if got := creds.GetAPIKey(context.Background(), "openai"); got != "sk-cli-override" {
		t.Fatalf("GetAPIKey(openai) = %q, want sk-cli-override", got)
	}
}

func TestModelCommandBareEmptyConfiguredFallsBack(t *testing.T) {
	live := &cli.LiveConfig{Model: "openrouter/free", ProviderName: "openrouter"}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, provider.NewCredentialStore(nil))

	out, err := reg.ResolveOutcome("/model")
	if err != nil {
		t.Fatalf("ResolveOutcome /model: %v", err)
	}
	if !strings.Contains(out.Message, "model: openrouter/free (provider: openrouter)") {
		t.Fatalf("unexpected fallback message: %q", out.Message)
	}
}

func TestModelCommandUpdatesContextWindowAcrossAllBranches(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	live := &cli.LiveConfig{
		Model:                "custom-1m",
		ProviderName:         "openai",
		DefaultContextWindow: 1_000_000,
		ConfiguredModels: []config.ModelConfig{
			{ID: "custom-entry", BaseURL: "https://gw.example/v1", Protocol: "openai", ContextWindow: config.IntOrString{Set: true, Str: "300K"}},
			{ID: "gemini-4-neon"},
		},
		FetchedModels: []string{"kimi-for-coding", "unlisted-fetched"},
		ContextWindow: 1_000_000,
	}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, provider.NewCredentialStore(nil))

	// Branch 1: [[models]] entry with explicit context_window (300K).
	if _, err := reg.ResolveOutcome("/model custom-entry"); err != nil {
		t.Fatal(err)
	}
	if live.ContextWindow != 300_000 {
		t.Errorf("branch 1 entry window = %d, want 300000", live.ContextWindow)
	}

	// Branch 1: [[models]] entry without explicit context_window uses preset (1M).
	if _, err := reg.ResolveOutcome("/model gemini-4-neon"); err != nil {
		t.Fatal(err)
	}
	if live.ContextWindow != 1_000_000 {
		t.Errorf("branch 1 preset window = %d, want 1000000", live.ContextWindow)
	}

	// Branch 2: fetched catalog unlisted model falls back to DefaultContextWindow (1M).
	if _, err := reg.ResolveOutcome("/model unlisted-fetched"); err != nil {
		t.Fatal(err)
	}
	if live.ContextWindow != 1_000_000 {
		t.Errorf("branch 2 top-level fallback = %d, want 1000000", live.ContextWindow)
	}

	// Branch 3: switching to built-in 128K preset must NOT inherit top-level 1M!
	if _, err := reg.ResolveOutcome("/model deepseek-flash"); err != nil {
		t.Fatal(err)
	}
	if live.ContextWindow != 128_000 {
		t.Errorf("branch 3 deepseek-flash = %d, want 128000 (must not inherit top-level 1M)", live.ContextWindow)
	}

	// Branch 3: switching to kimi-coding preset picks 256K.
	if _, err := reg.ResolveOutcome("/model k3.1-pro"); err != nil {
		t.Fatal(err)
	}
	if live.ContextWindow != 256_000 {
		t.Errorf("branch 3 k3.1-pro = %d, want 256000", live.ContextWindow)
	}

	// CLI override wins across all branches.
	live.ContextWindowOverride = 500_000
	if _, err := reg.ResolveOutcome("/model custom-entry"); err != nil {
		t.Fatal(err)
	}
	if live.ContextWindow != 500_000 {
		t.Errorf("CLI override = %d, want 500000", live.ContextWindow)
	}
}

func TestSwitchModelResolvesThinkingLevelPrecedence(t *testing.T) {
	live := &cli.LiveConfig{
		Model:                "start",
		ProviderName:         "openai",
		BaseURL:              "https://gw.example/v1",
		Protocol:             "openai",
		DefaultBaseURL:       "https://gw.example/v1",
		DefaultProtocol:      "openai",
		ThinkingLevel:        agentcore.ThinkingLow,
		DefaultThinkingLevel: agentcore.ThinkingLow,
		ConfiguredModels: []config.ModelConfig{
			{ID: "high-entry", BaseURL: "https://gw.example/v1", Protocol: "openai", ThinkingLevel: "high"},
			{ID: "plain-entry", BaseURL: "https://gw.example/v1", Protocol: "openai"},
			{ID: "bad-entry", BaseURL: "https://gw.example/v1", Protocol: "openai", ThinkingLevel: "ultra"},
		},
		FetchedModels: []string{"fetched-model"},
	}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, provider.NewCredentialStore(nil))

	// Branch 1: [[models]] entry with explicit thinking_level applies it and reports the change.
	out, err := reg.ResolveOutcome("/model high-entry")
	if err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("branch 1 high-entry = %q, want high", live.ThinkingLevel)
	}
	if !strings.Contains(out.Message, "thinking: high") {
		t.Errorf("high-entry switch message = %q, want thinking: high", out.Message)
	}

	// Switching to the same thinking level omits the redundant thinking notice.
	out, err = reg.ResolveOutcome("/model high-entry")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.Message, "thinking:") {
		t.Errorf("unchanged thinking switch message = %q, must omit thinking:", out.Message)
	}

	// Branch 1: [[models]] entry without thinking_level restores default and reports it.
	out, err = reg.ResolveOutcome("/model plain-entry")
	if err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevel != agentcore.ThinkingLow {
		t.Errorf("branch 1 plain-entry = %q, want low", live.ThinkingLevel)
	}
	if !strings.Contains(out.Message, "thinking: low") {
		t.Errorf("plain-entry switch message = %q, want thinking: low", out.Message)
	}

	// Branch 1: invalid per-model thinking_level falls back to default.
	if _, err := reg.ResolveOutcome("/model high-entry"); err != nil {
		t.Fatal(err)
	}
	out, err = reg.ResolveOutcome("/model bad-entry")
	if err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevel != agentcore.ThinkingLow {
		t.Errorf("branch 1 bad-entry = %q, want low", live.ThinkingLevel)
	}
	if !strings.Contains(out.Message, "thinking: low") {
		t.Errorf("bad-entry switch message = %q, want thinking: low", out.Message)
	}

	// Branch 2: fetched catalog restores default.
	if _, err := reg.ResolveOutcome("/model high-entry"); err != nil {
		t.Fatal(err)
	}
	out, err = reg.ResolveOutcome("/model fetched-model")
	if err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevel != agentcore.ThinkingLow {
		t.Errorf("branch 2 fetched-model = %q, want low", live.ThinkingLevel)
	}
	if !strings.Contains(out.Message, "from fetched catalog, thinking: low") {
		t.Errorf("fetched-model switch message = %q, want fetched catalog + thinking: low", out.Message)
	}

	// Branch 3: heuristic switch restores default.
	if _, err := reg.ResolveOutcome("/model high-entry"); err != nil {
		t.Fatal(err)
	}
	out, err = reg.ResolveOutcome("/model deepseek-flash")
	if err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevel != agentcore.ThinkingLow {
		t.Errorf("branch 3 deepseek-flash = %q, want low", live.ThinkingLevel)
	}
	if !strings.Contains(out.Message, "thinking: low") {
		t.Errorf("deepseek-flash switch message = %q, want thinking: low", out.Message)
	}

	// CLI override wins across all switches.
	live.ThinkingLevelOverride = agentcore.ThinkingXHigh
	if _, err := reg.ResolveOutcome("/model high-entry"); err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevel != agentcore.ThinkingXHigh {
		t.Errorf("CLI override = %q, want xhigh", live.ThinkingLevel)
	}

	// Legacy callers without DefaultThinkingLevel or override keep current level.
	legacy := &cli.LiveConfig{
		Model:         "start",
		ProviderName:  "openai",
		ThinkingLevel: agentcore.ThinkingMedium,
		ConfiguredModels: []config.ModelConfig{
			{ID: "plain-entry", BaseURL: "https://gw.example/v1", Protocol: "openai"},
		},
	}
	legacyReg := runtime.NewSlashRegistry()
	RegisterLiveCommands(legacyReg, legacy, provider.NewCredentialStore(nil))
	out, err = legacyReg.ResolveOutcome("/model plain-entry")
	if err != nil {
		t.Fatal(err)
	}
	if legacy.ThinkingLevel != agentcore.ThinkingMedium {
		t.Errorf("legacy plain-entry = %q, want medium (preserved)", legacy.ThinkingLevel)
	}
	if strings.Contains(out.Message, "thinking:") {
		t.Errorf("legacy unchanged message = %q, must omit thinking:", out.Message)
	}
}

func TestThinkCommandUpdatesBaselineAcrossModelSwitches(t *testing.T) {
	live := &cli.LiveConfig{
		Model:                 "start",
		ProviderName:          "openai",
		BaseURL:               "https://gw.example/v1",
		Protocol:              "openai",
		DefaultBaseURL:        "https://gw.example/v1",
		DefaultProtocol:       "openai",
		ThinkingLevel:         agentcore.ThinkingXHigh,
		ThinkingLevelOverride: agentcore.ThinkingXHigh,
		DefaultThinkingLevel:  agentcore.ThinkingLow,
		ConfiguredModels: []config.ModelConfig{
			{ID: "high-entry", BaseURL: "https://gw.example/v1", Protocol: "openai", ThinkingLevel: "high"},
			{ID: "plain-entry", BaseURL: "https://gw.example/v1", Protocol: "openai"},
		},
		FetchedModels: []string{"fetched-model"},
	}
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, provider.NewCredentialStore(nil))

	// /think clears the stale CLI override and updates the session baseline.
	if _, err := reg.ResolveOutcome("/think max"); err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevelOverride != "" || live.DefaultThinkingLevel != agentcore.ThinkingMax {
		t.Fatalf("after /think max: override=%q default=%q, want (\"\", max)", live.ThinkingLevelOverride, live.DefaultThinkingLevel)
	}

	// Switching to plain, fetched, and heuristic models preserves /think max.
	for _, cmd := range []string{"/model plain-entry", "/model fetched-model", "/model deepseek-flash"} {
		if _, err := reg.ResolveOutcome(cmd); err != nil {
			t.Fatal(err)
		}
		if live.ThinkingLevel != agentcore.ThinkingMax {
			t.Errorf("after %s: ThinkingLevel = %q, want max", cmd, live.ThinkingLevel)
		}
	}

	// Switching to an entry with explicit thinking_level applies it, then switching away restores /think max.
	if _, err := reg.ResolveOutcome("/model high-entry"); err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("after high-entry: ThinkingLevel = %q, want high", live.ThinkingLevel)
	}
	if _, err := reg.ResolveOutcome("/model plain-entry"); err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevel != agentcore.ThinkingMax {
		t.Errorf("after returning to plain-entry: ThinkingLevel = %q, want max", live.ThinkingLevel)
	}

	// /effort alias behaves the same way.
	if _, err := reg.ResolveOutcome("/effort low"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.ResolveOutcome("/model plain-entry"); err != nil {
		t.Fatal(err)
	}
	if live.ThinkingLevel != agentcore.ThinkingLow {
		t.Errorf("after /effort low + /model plain-entry: ThinkingLevel = %q, want low", live.ThinkingLevel)
	}
}

func TestBuildModelChoicesIncludesThinkingLevel(t *testing.T) {
	live := &cli.LiveConfig{
		Model: "high-entry",
		ConfiguredModels: []config.ModelConfig{
			{ID: "high-entry", Provider: "kimi-coding", ThinkingLevel: "high"},
			{ID: "bad-entry", Provider: "kimi-coding", ThinkingLevel: "ultra"},
		},
	}
	choices := BuildModelChoices(live, provider.NewCredentialStore(nil))
	if len(choices) != 2 {
		t.Fatalf("choices len = %d, want 2", len(choices))
	}
	if choices[0].ThinkingLevel != "high" {
		t.Errorf("choices[0].ThinkingLevel = %q, want high", choices[0].ThinkingLevel)
	}
	if !strings.Contains(choices[0].FormatMeta(), "think: high") {
		t.Errorf("choices[0].FormatMeta() = %q, want think: high", choices[0].FormatMeta())
	}
	if choices[1].ThinkingLevel != "" || strings.Contains(choices[1].FormatMeta(), "think:") {
		t.Errorf("choices[1] invalid thinking leaked: %+v (%q)", choices[1].ThinkingLevel, choices[1].FormatMeta())
	}

	// When CLI --thinking-level override is active, choices show the effective override.
	live.ThinkingLevelOverride = agentcore.ThinkingXHigh
	choices = BuildModelChoices(live, provider.NewCredentialStore(nil))
	for i, c := range choices {
		if c.ThinkingLevel != "xhigh" || !strings.Contains(c.FormatMeta(), "think: xhigh") {
			t.Errorf("CLI override choices[%d] = (%q, %q), want xhigh / think: xhigh", i, c.ThinkingLevel, c.FormatMeta())
		}
	}
}

func TestSwitchModelInvokesOnModelSwitchOnlyOnSuccess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)

	var switched []string
	live := &cli.LiveConfig{
		Model:        "openrouter/free",
		ProviderName: "openrouter",
		ConfiguredModels: []config.ModelConfig{
			{ID: "gw-entry", BaseURL: "https://gw.example/v1", Protocol: "openai"},
			{ID: "broken-cred", BaseURL: "https://gw.example/v1", Protocol: "openai", Credential: "missing-cred"},
		},
		FetchedModels: []string{"fetched-model"},
		OnModelSwitch: func(l *cli.LiveConfig, _ *provider.CredentialStore) {
			switched = append(switched, l.Model+":"+l.ProviderName)
		},
	}
	creds := provider.NewCredentialStore(nil)

	// 1. Configured [[models]] entry succeeds -> callback invoked.
	if _, ok := SwitchModel(live, creds, "gw-entry"); !ok {
		t.Fatal("SwitchModel(gw-entry) failed")
	}
	if live.FetchedModels != nil {
		t.Fatal("previous gateway catalog survived switch")
	}
	// Simulate a fresh fetch from gw-entry.
	live.FetchedModels = []string{"fetched-model"}
	// 2. Failed switch (missing credential) -> callback NOT invoked.
	if _, ok := SwitchModel(live, creds, "broken-cred"); ok {
		t.Fatal("SwitchModel(broken-cred) unexpectedly succeeded")
	}
	// 3. Fetched catalog switch succeeds -> callback invoked.
	if _, ok := SwitchModel(live, creds, "fetched-model"); !ok {
		t.Fatal("SwitchModel(fetched-model) failed")
	}
	// 4. Heuristic switch succeeds -> callback invoked.
	if _, ok := SwitchModel(live, creds, "deepseek-flash"); !ok {
		t.Fatal("SwitchModel(deepseek-flash) failed")
	}

	if len(switched) != 3 {
		t.Fatalf("OnModelSwitch call count = %d, want 3 (%v)", len(switched), switched)
	}
	if switched[0] != "gw-entry:openai" || switched[1] != "fetched-model:openai" || switched[2] != "deepseek-flash:deepseek" {
		t.Fatalf("OnModelSwitch trace = %v", switched)
	}
}

func TestFormatModelListMarksDefaultModel(t *testing.T) {
	live := &cli.LiveConfig{
		Model:        "deepseek-flash",
		ProviderName: "deepseek",
		DefaultModel: "glm-5.4",
		ConfiguredModels: []config.ModelConfig{
			{ID: "glm-5.4", Label: "GLM 5.4"},
			{ID: "deepseek-flash", Provider: "deepseek"},
		},
	}
	out := FormatModelList(live, provider.NewCredentialStore(nil))
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "glm-5.4") && !strings.Contains(line, "· default") {
			t.Errorf("expected default marker on glm-5.4 line: %q", line)
		}
		if strings.Contains(line, "deepseek-flash") && strings.Contains(line, "· default") {
			t.Errorf("unexpected default marker on deepseek-flash line: %q", line)
		}
	}
}

func TestSwitchModelUpdatesActiveModelEntryAndParams(t *testing.T) {
	f64 := func(v float64) *float64 { return &v }
	globalMC, err := config.ParseMaxContext("70%")
	if err != nil {
		t.Fatal(err)
	}
	models := []config.ModelConfig{
		{
			ID:            "gw-a",
			BaseURL:       "https://gw-a.example/v1",
			Protocol:      "openai",
			ThinkingLevel: "off",
			SamplingParamsByThinkingLevel: map[string]pubconfig.SamplingParams{
				"off":  {Temperature: f64(0.1), TopP: f64(0.8)},
				"high": {Temperature: f64(0.6)},
			},
			Compaction: &pubconfig.CompactionBudget{
				MaxContext: pubconfig.IntVal(90_000),
				Reserved:   pubconfig.IntVal(8_000),
			},
			ImageLimits: &pubconfig.ImageInputLimits{MaxWidthPx: 512},
		},
		{
			ID:            "gw-b",
			BaseURL:       "https://gw-b.example/v1",
			Protocol:      "openai",
			ThinkingLevel: "low",
			SamplingParamsByThinkingLevel: map[string]pubconfig.SamplingParams{
				"low": {Temperature: f64(0.4)},
			},
			ImageLimits: &pubconfig.ImageInputLimits{MaxWidthPx: 1024},
		},
	}
	live := cli.NewLiveConfig(cli.LiveConfigParams{
		Model:                "gw-a",
		ProviderName:         "openai",
		BaseURL:              "https://gw-a.example/v1",
		Protocol:             "openai",
		DefaultBaseURL:       "https://gw-a.example/v1",
		DefaultProtocol:      "openai",
		Models:               models,
		DefaultContextWindow: 200_000,
		MaxContext:           globalMC,
	})
	creds := provider.NewCredentialStore(nil)
	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, creds)

	// Initial gw-a settings.
	tA, pA := live.SamplingParams()
	if tA == nil || *tA != 0.1 || pA == nil || *pA != 0.8 {
		t.Fatalf("gw-a sampling = (%v, %v), want (0.1, 0.8)", tA, pA)
	}
	if cs := live.CompactionSettings(); cs.MaxContext != 90_000 || cs.ReserveTokens != 8_000 {
		t.Fatalf("gw-a compaction = %+v, want (max=90000, res=8000)", cs)
	}
	if lim := live.ImageLimits(); lim == nil || lim.MaxWidthPx != 512 {
		t.Fatalf("gw-a image limits = %+v, want MaxWidthPx=512", lim)
	}

	// /think high updates sampling params on gw-a.
	if _, err := reg.ResolveOutcome("/think high"); err != nil {
		t.Fatal(err)
	}
	tHigh, pHigh := live.SamplingParams()
	if tHigh == nil || *tHigh != 0.6 || pHigh != nil {
		t.Fatalf("gw-a after /think high sampling = (%v, %v), want (0.6, nil)", tHigh, pHigh)
	}

	// Switch to gw-b updates ActiveModelEntry, sampling, compaction (falls back to global 70%), and image limits.
	if _, ok := SwitchModel(live, creds, "gw-b"); !ok {
		t.Fatal("SwitchModel(gw-b) failed")
	}
	if cs := live.CompactionSettings(); cs.MaxContext != 140_000 || cs.ReserveTokens != 16384 {
		t.Fatalf("gw-b compaction = %+v, want (max=140000, res=16384)", cs)
	}
	if lim := live.ImageLimits(); lim == nil || lim.MaxWidthPx != 1024 {
		t.Fatalf("gw-b image limits = %+v, want MaxWidthPx=1024", lim)
	}

	// Switch to heuristic preset clears ActiveModelEntry, sampling, and image limits.
	if _, ok := SwitchModel(live, creds, "deepseek-flash"); !ok {
		t.Fatal("SwitchModel(deepseek-flash) failed")
	}
	if live.ActiveModelEntry != nil {
		t.Fatalf("expected ActiveModelEntry=nil after heuristic switch, got %+v", live.ActiveModelEntry)
	}
	if tH, pH := live.SamplingParams(); tH != nil || pH != nil {
		t.Fatalf("expected nil sampling after heuristic switch, got (%v, %v)", tH, pH)
	}
	if live.ImageLimits() != nil {
		t.Fatalf("expected nil image limits after heuristic switch, got %+v", live.ImageLimits())
	}
}

func TestSwitchClearsFetchedCatalog(t *testing.T) {
	live := &cli.LiveConfig{ProviderName: "openrouter", FetchedModels: []string{"old"}}
	if msg, ok := SwitchModel(live, nil, "zai"); !ok || live.FetchedModels != nil {
		t.Fatalf("stale model catalog: %s", msg)
	}
}

func TestFetchedModelPreservesProviderSource(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		live := &cli.LiveConfig{Model: "gpt-4o", ProviderName: "openai", ProviderExplicit: explicit, FetchedModels: []string{"fetched-model"}}
		reg := runtime.NewSlashRegistry()
		RegisterLiveCommands(reg, live, provider.NewCredentialStore(nil))
		if _, err := reg.ResolveOutcome("/model fetched-model"); err != nil {
			t.Fatal(err)
		}
		if live.Model != "fetched-model" || live.ProviderName != "openai" || live.ProviderExplicit != explicit {
			t.Fatalf("model=%q provider=%q explicit=%v, want explicit=%v", live.Model, live.ProviderName, live.ProviderExplicit, explicit)
		}
	}
}
