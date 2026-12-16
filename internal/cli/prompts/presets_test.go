package prompts

// Tests for the /models preset listing. presetListing renders the curated
// catalog for the REPL /models command. Provider-resolution tests moved to
// internal/provider with the resolution logic itself (US-004, #361).

import (
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// TestPresetListingGroupsAndFilters verifies /models lists all providers by
// default and filters to one provider when given an argument.
func TestPresetListingGroupsAndFilters(t *testing.T) {
	all := presetListing("")
	for _, want := range []string{"openrouter", "nvidia", "ollama"} {
		if !strings.Contains(all, want) {
			t.Errorf("full listing missing provider %q:\n%s", want, all)
		}
	}
	// Filter to nvidia only: openrouter must not appear.
	nv := presetListing("nvidia")
	if !strings.Contains(nv, "nvidia") {
		t.Errorf("filtered listing missing nvidia:\n%s", nv)
	}
	if strings.Contains(nv, "openrouter") {
		t.Errorf("nvidia filter must not include openrouter:\n%s", nv)
	}
	// Unknown filter yields a helpful message, not a crash.
	if got := presetListing("bogus"); !strings.Contains(got, "no preset provider") {
		t.Errorf("unknown filter = %q, want a not-found message", got)
	}
}

func TestModelsCommandEndpointAndCredentialVisibility(t *testing.T) {
	const rawZaiSecret = "sk-raw-zai-secret-9876"
	const rawDeepSeekSecret = "sk-raw-ds-secret-4321"
	t.Setenv("ZAI_API_KEY", rawZaiSecret)
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("NVIDIA_API_KEY", "")
	t.Setenv("ZAI_BASE_URL", "")

	live := &cli.LiveConfig{
		Model:        "deepseek-flash",
		ProviderName: "deepseek",
		BaseURL:      "https://proxy.deepseek.example/v1",
		Protocol:     "openai/chat",
	}
	creds := provider.NewCredentialStore(nil)
	creds.SetOverrideWithSource("deepseek", rawDeepSeekSecret, `config credential "ds-main"`)

	reg := runtime.NewSlashRegistry()
	RegisterLiveCommands(reg, live, creds)

	// Default /models stays concise with [set]/[not set] and never leaks full secrets or verbose base URL lines.
	conciseOut, err := reg.ResolveOutcome("/models")
	if err != nil {
		t.Fatalf("/models: %v", err)
	}
	msg := conciseOut.Message
	if !strings.Contains(msg, "zai (API key: $ZAI_API_KEY) [set]") {
		t.Errorf("expected zai [set] in concise /models:\n%s", msg)
	}
	if !strings.Contains(msg, "nvidia (API key: $NVIDIA_API_KEY) [not set]") {
		t.Errorf("expected nvidia [not set] in concise /models:\n%s", msg)
	}
	if !strings.Contains(msg, "ollama (local, no API key)") {
		t.Errorf("expected ollama local label in concise /models:\n%s", msg)
	}
	if strings.Contains(msg, "base URL:") {
		t.Errorf("concise /models should omit verbose base URL lines:\n%s", msg)
	}
	if strings.Contains(msg, rawZaiSecret) || strings.Contains(msg, rawDeepSeekSecret) {
		t.Fatal("raw API key leaked in concise /models output")
	}

	// /models -v expands resolved base URL, protocol, and credential source+mask,
	// scoping live.BaseURL override ONLY to live.ProviderName ("deepseek").
	verboseOut, err := reg.ResolveOutcome("/models -v")
	if err != nil {
		t.Fatalf("/models -v: %v", err)
	}
	vmsg := verboseOut.Message
	if !strings.Contains(vmsg, "https://proxy.deepseek.example/v1") {
		t.Errorf("expected live override URL for deepseek in /models -v:\n%s", vmsg)
	}
	if strings.Count(vmsg, "https://proxy.deepseek.example/v1") != 1 {
		t.Errorf("live override URL must apply only to live.ProviderName, got:\n%s", vmsg)
	}
	if !strings.Contains(vmsg, "https://api.z.ai/api/coding/paas/v4") {
		t.Errorf("expected zai built-in default URL:\n%s", vmsg)
	}
	if !strings.Contains(vmsg, "api key: set (env ZAI_API_KEY, ••••9876)") {
		t.Errorf("expected zai masked key + source:\n%s", vmsg)
	}
	if !strings.Contains(vmsg, `api key: set (config credential "ds-main", ••••4321)`) {
		t.Errorf("expected deepseek masked key + source:\n%s", vmsg)
	}
	if !strings.Contains(vmsg, "http://localhost:11434/v1") || !strings.Contains(vmsg, "api key: local, no API key") {
		t.Errorf("expected ollama resolved URL and local key status:\n%s", vmsg)
	}
	if strings.Contains(vmsg, rawZaiSecret) || strings.Contains(vmsg, rawDeepSeekSecret) {
		t.Fatal("raw API key leaked in /models -v output")
	}

	// /models <provider> shows verbose details for that provider, including non-preset built-in providers.
	providerOut, err := reg.ResolveOutcome("/models zai")
	if err != nil {
		t.Fatalf("/models zai: %v", err)
	}
	if !strings.Contains(providerOut.Message, "https://api.z.ai/api/coding/paas/v4") || strings.Contains(providerOut.Message, "deepseek") {
		t.Errorf("unexpected /models zai output:\n%s", providerOut.Message)
	}
	nonPresetOut, err := reg.ResolveOutcome("/models opencode")
	if err != nil {
		t.Fatalf("/models opencode: %v", err)
	}
	if !strings.Contains(nonPresetOut.Message, "https://opencode.ai/zen") || !strings.Contains(nonPresetOut.Message, "no built-in preset models") {
		t.Errorf("unexpected /models opencode output:\n%s", nonPresetOut.Message)
	}

	// An active [[models]] entry credential on "openai" must not mark built-in openai presets [set].
	t.Setenv("OPENAI_API_KEY", "")
	creds.SetActiveOverride("openai", "sk-gw-only-secret-0000", `config credential "gw-only"`)
	openaiOut, err := reg.ResolveOutcome("/models openai")
	if err != nil {
		t.Fatalf("/models openai: %v", err)
	}
	if !strings.Contains(openaiOut.Message, "api key: not set") {
		t.Errorf("active entry override must not leak into built-in /models openai:\n%s", openaiOut.Message)
	}
}
