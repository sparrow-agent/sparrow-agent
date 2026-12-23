package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
)

func TestModelPickerOpensNavigationCancelAndSwitch(t *testing.T) {
	opts := Options{
		Model:        "glm-5.4",
		ProviderName: "zai",
		Models: []config.ModelConfig{
			{ID: "glm-5.4", Label: "GLM 5.4"},
			{ID: "deepseek-flash", Provider: "deepseek"},
			{ID: "my-model", Label: "My Gateway", BaseURL: "https://gw.example/v1", Protocol: "openai"},
		},
	}
	var m tea.Model = apply(t, NewModel(opts), tea.WindowSizeMsg{Width: 80, Height: 24})

	// Typing "/model" and pressing Enter opens the picker on the active model (index 0).
	m = typeInto(t, m, "/model")
	// Close autocomplete menu or submit via Enter; menu highlights /model first.
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	gm := m.(Model)
	if !gm.picker.active {
		t.Fatalf("expected model picker to open on bare /model")
	}
	if gm.picker.selected != 0 {
		t.Fatalf("picker.selected = %d, want 0 (active model)", gm.picker.selected)
	}
	view := gm.View()
	if gotRows := strings.Count(view.Content, "\n"); gotRows != 23 {
		t.Fatalf("view newline count with picker open = %d, want 23 (24 rows)", gotRows)
	}
	if !strings.Contains(view.Content, "Select model") || !strings.Contains(view.Content, "My Gateway") {
		t.Fatalf("picker view missing header or item:\n%s", view.Content)
	}
	if !strings.Contains(view.Content, "Enter select") || !strings.Contains(view.Content, "Ctrl+S set default") {
		t.Fatalf("status bar hint missing while picker is open:\n%s", view.Content)
	}

	// Esc closes without switching and removes the picker hint.
	m, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	gm = m.(Model)
	if gm.picker.active {
		t.Fatal("Esc should close model picker")
	}
	if gm.live.Model != "glm-5.4" {
		t.Fatalf("model changed on Esc: got %q, want glm-5.4", gm.live.Model)
	}
	if strings.Contains(gm.View().Content, modelPickerHint) {
		t.Fatalf("picker hint should disappear after Esc:\n%s", gm.View().Content)
	}

	// Re-open with /model, wrap Up from 0 -> 2 ("my-model"), and press Enter to switch.
	m, _ = gm.runSlash("/model")
	m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	gm = m.(Model)
	if gm.picker.selected != 2 {
		t.Fatalf("Up from 0 should wrap to 2, got %d", gm.picker.selected)
	}
	// Down wraps 2 -> 0, then 'j' moves 0 -> 1, then 'j' moves 1 -> 2.
	m, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m, _ = m.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	m, _ = m.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	gm = m.(Model)
	if gm.picker.selected != 2 {
		t.Fatalf("navigation resulted in selected = %d, want 2", gm.picker.selected)
	}

	m, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	gm = m.(Model)
	if gm.picker.active {
		t.Fatal("Enter should close picker after switch")
	}
	if gm.live.Model != "my-model" || gm.live.ProviderName != "openai" || gm.live.BaseURL != "https://gw.example/v1" {
		t.Fatalf("live after switch = (%q, %q, %q)", gm.live.Model, gm.live.ProviderName, gm.live.BaseURL)
	}
	if !strings.Contains(gm.statusBar.Render(80), "my-model") {
		t.Fatalf("status bar did not update to my-model: %q", gm.statusBar.Render(80))
	}
	joined := strings.Join(blockTexts(gm.transcript), "\n")
	if !strings.Contains(joined, "model switched to my-model") {
		t.Fatalf("transcript missing switch message:\n%s", joined)
	}
}

func TestModelPickerEmptyConfigFallsBackToStatusMessage(t *testing.T) {
	m := NewModel(Options{Model: "openrouter/free", ProviderName: "openrouter"})
	next, _ := m.runSlash("/model")
	gm := next.(Model)
	if gm.picker.active {
		t.Fatal("picker must not open when ConfiguredModels is empty")
	}
	joined := strings.Join(blockTexts(gm.transcript), "\n")
	if !strings.Contains(joined, "model: openrouter/free (provider: openrouter)") {
		t.Fatalf("unexpected transcript message:\n%s", joined)
	}
}

func TestModelPickerScrollWindow(t *testing.T) {
	var models []config.ModelConfig
	for i := 0; i < 15; i++ {
		models = append(models, config.ModelConfig{
			ID:       fmt.Sprintf("model-%02d", i),
			BaseURL:  "https://gw.example/v1",
			Protocol: "openai",
		})
	}
	m := NewModel(Options{Model: "model-00", ProviderName: "openai", Models: models})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	next, _ = next.(Model).runSlash("/model")
	gm := next.(Model)

	if got := gm.picker.rows(); got != maxPickerRows+1 {
		t.Fatalf("picker.rows() = %d, want %d", got, maxPickerRows+1)
	}
	// Move down past the visible window (to index 12).
	for i := 0; i < 12; i++ {
		next, _ = next.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	gm = next.(Model)
	if gm.picker.selected != 12 {
		t.Fatalf("selected = %d, want 12", gm.picker.selected)
	}
	rendered := gm.picker.view(80)
	if !strings.Contains(rendered, "model-12") {
		t.Fatalf("scrolled view should contain model-12:\n%s", rendered)
	}
	if strings.Contains(rendered, "model-00") {
		t.Fatalf("scrolled view should have scrolled past model-00:\n%s", rendered)
	}
}

func TestModelPickerShowsCredentialReadinessWithoutLeakingSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	const rawZai = "sk-zai-never-leak-1111"
	const rawGw = "sk-gw-never-leak-2222"
	t.Setenv("ZAI_API_KEY", rawZai)
	if err := os.WriteFile(filepath.Join(home, ".credentials.yaml"), []byte("gw-ready: "+rawGw+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		Model:        "glm-5.4",
		ProviderName: "zai",
		Models: []config.ModelConfig{
			{ID: "glm-5.4", Label: "GLM 5.4"},
			{ID: "gw-ready", BaseURL: "https://gw.example/v1", Protocol: "openai", Credential: "gw-ready"},
			{ID: "gw-missing", BaseURL: "https://gw2.example/v1", Protocol: "openai", Credential: "missing-cred"},
		},
	}
	m := NewModel(opts)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	next, _ = next.(Model).runSlash("/model")
	rendered := next.(Model).picker.view(100)

	if !strings.Contains(rendered, "key: set") || !strings.Contains(rendered, "key: not set") {
		t.Fatalf("expected credential readiness badges in picker:\n%s", rendered)
	}
	if strings.Contains(rendered, rawZai) || strings.Contains(rendered, rawGw) {
		t.Fatal("raw secret leaked in picker view")
	}
}

func TestRunSlashModelSwitchImmediatelyUpdatesStatusBarContext(t *testing.T) {
	m := NewModel(Options{
		Model:        "deepseek-flash",
		ProviderName: "deepseek",
	})
	m.statusBar.SetTelemetry(telemetryEventView{util: 0.50, window: 128_000, tokens: 64_000})

	next, _ := m.runSlash("/model gemini-4-neon")
	gm := next.(Model)
	if gm.live.ContextWindow != 1_000_000 {
		t.Fatalf("live.ContextWindow = %d, want 1000000", gm.live.ContextWindow)
	}
	if gm.statusBar.contextPct != 6 {
		t.Fatalf("statusBar.contextPct = %d, want 6", gm.statusBar.contextPct)
	}
}

func TestModelPickerCtrlSSetsDefault(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	configPath := filepath.Join(xdg, "sparrow", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "# keep comment\n\n[[models]]\nid = \"glm-5.4\"\nlabel = \"GLM 5.4\"\n\n[[models]]\nid = \"deepseek-flash\"\nprovider = \"deepseek\"\n"
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		Model:        "glm-5.4",
		ProviderName: "zai",
		DefaultModel: "glm-5.4",
		Models: []config.ModelConfig{
			{ID: "glm-5.4", Label: "GLM 5.4"},
			{ID: "deepseek-flash", Provider: "deepseek"},
		},
	}
	m := NewModel(opts)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	next, _ = next.(Model).runSlash("/model")
	gm := next.(Model)
	if !gm.picker.active {
		t.Fatal("expected model picker to open on bare /model")
	}
	view := gm.View().Content
	if !strings.Contains(view, "Enter select") || !strings.Contains(view, "Ctrl+S set default") {
		t.Fatalf("status bar hint missing while picker is open:\n%s", view)
	}
	rendered := gm.picker.view(100)
	if !strings.Contains(rendered, "· default") {
		t.Fatalf("picker should mark the configured default model:\n%s", rendered)
	}

	// Move to deepseek-flash and press Ctrl+S to select and persist it as default.
	next, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	next, _ = next.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	gm = next.(Model)
	if gm.picker.active {
		t.Fatal("Ctrl+S should close the picker")
	}
	if strings.Contains(gm.View().Content, modelPickerHint) {
		t.Fatalf("picker hint should disappear after Ctrl+S:\n%s", gm.View().Content)
	}
	if gm.live.Model != "deepseek-flash" || gm.live.ProviderName != "deepseek" {
		t.Fatalf("live after Ctrl+S = (%q, %q), want (deepseek-flash, deepseek)", gm.live.Model, gm.live.ProviderName)
	}
	if gm.defaultModel != "deepseek-flash" {
		t.Fatalf("defaultModel = %q, want deepseek-flash", gm.defaultModel)
	}
	if !strings.Contains(gm.statusBar.Render(100), "deepseek-flash") {
		t.Fatalf("status bar did not update: %q", gm.statusBar.Render(100))
	}

	cfg, err := config.LoadFileConfig(configPath)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.Model != "deepseek-flash" {
		t.Fatalf("config model = %q, want deepseek-flash", cfg.Model)
	}
	if len(cfg.Models) != 2 {
		t.Fatalf("config models len = %d, want 2", len(cfg.Models))
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "# keep comment") {
		t.Fatalf("config comment lost:\n%s", data)
	}
	if got := strings.Count(string(data), "model = \""); got != 1 {
		t.Fatalf("config model key count = %d, want 1:\n%s", got, data)
	}

	joined := strings.Join(blockTexts(gm.transcript), "\n")
	if !strings.Contains(joined, "model switched to deepseek-flash") {
		t.Fatalf("transcript missing switch message:\n%s", joined)
	}
	if !strings.Contains(joined, "default model set to deepseek-flash") {
		t.Fatalf("transcript missing default confirmation:\n%s", joined)
	}

	// Reopening the picker marks the newly persisted default.
	next, _ = gm.runSlash("/model")
	gm = next.(Model)
	var deepseekLine, glmLine string
	for _, line := range strings.Split(gm.picker.view(120), "\n") {
		switch {
		case strings.Contains(line, "deepseek-flash"):
			deepseekLine = line
		case strings.Contains(line, "GLM 5.4"):
			glmLine = line
		}
	}
	if !strings.Contains(deepseekLine, "· default") {
		t.Fatalf("new default not marked on reopen; deepseek line = %q", deepseekLine)
	}
	if strings.Contains(glmLine, "· default") {
		t.Fatalf("old default still marked; glm line = %q", glmLine)
	}
}

func TestModelPickerCtrlSDoesNotPersistWhenSwitchFails(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	configPath := filepath.Join(xdg, "sparrow", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "[[models]]\nid = \"glm-5.4\"\nlabel = \"GLM 5.4\"\n\n[[models]]\nid = \"broken\"\nbase_url = \"https://gw.example/v1\"\nprotocol = \"openai\"\ncredential = \"missing-ref\"\n"
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		Model:        "glm-5.4",
		ProviderName: "zai",
		DefaultModel: "glm-5.4",
		Models: []config.ModelConfig{
			{ID: "glm-5.4", Label: "GLM 5.4"},
			{ID: "broken", BaseURL: "https://gw.example/v1", Protocol: "openai", Credential: "missing-ref"},
		},
	}
	m := NewModel(opts)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	next, _ = next.(Model).runSlash("/model")
	next, _ = next.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	next, _ = next.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	gm := next.(Model)

	if gm.live.Model != "glm-5.4" {
		t.Fatalf("failed switch mutated live.Model = %q", gm.live.Model)
	}
	if gm.defaultModel != "glm-5.4" {
		t.Fatalf("failed switch changed defaultModel = %q", gm.defaultModel)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != content {
		t.Fatalf("failed switch modified config:\n%s", data)
	}
	joined := strings.Join(blockTexts(gm.transcript), "\n")
	if !strings.Contains(joined, "cannot switch") {
		t.Fatalf("transcript missing switch failure:\n%s", joined)
	}
	if strings.Contains(joined, "default model set to") {
		t.Fatalf("failed switch should not report default persisted:\n%s", joined)
	}
}

func TestModelPickerStatusHintAndDefaultMarkerAtNarrowWidth(t *testing.T) {
	opts := Options{
		Model:        "my-model",
		ProviderName: "openai",
		DefaultModel: "my-model",
		Models: []config.ModelConfig{
			{ID: "my-model", Label: "My Gateway", BaseURL: "https://very-long-gateway.example/v1", Protocol: "openai"},
		},
	}
	m := NewModel(opts)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 60, Height: 20})
	next, _ = next.(Model).runSlash("/model")
	gm := next.(Model)
	if !gm.picker.active {
		t.Fatal("expected model picker to open on bare /model")
	}
	view := gm.View().Content
	if !strings.Contains(view, "Enter select") || !strings.Contains(view, "Ctrl+S set default") {
		t.Fatalf("status bar hint should survive narrow width:\n%s", view)
	}
	if rendered := gm.picker.view(40); !strings.Contains(rendered, "· default") {
		t.Fatalf("default marker should appear before meta and survive truncation:\n%s", rendered)
	}
}

func TestModelPickerSwitchUpdatesThinkingLevelAndStatusBar(t *testing.T) {
	opts := Options{
		Model:                "plain",
		ProviderName:         "openai",
		BaseURL:              "https://gw.example/v1",
		Protocol:             "openai",
		DefaultBaseURL:       "https://gw.example/v1",
		DefaultProtocol:      "openai",
		ThinkingLevel:        agentcore.ThinkingLow,
		DefaultThinkingLevel: agentcore.ThinkingLow,
		Models: []config.ModelConfig{
			{ID: "plain", BaseURL: "https://gw.example/v1", Protocol: "openai"},
			{ID: "deep", BaseURL: "https://gw.example/v1", Protocol: "openai", ThinkingLevel: "high"},
		},
	}
	m := NewModel(opts)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	next, _ = next.(Model).runSlash("/model")
	next, _ = next.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	next, _ = next.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	gm := next.(Model)

	if gm.live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Fatalf("after switching to deep: live.ThinkingLevel = %q, want high", gm.live.ThinkingLevel)
	}
	if bar := gm.statusBar.Render(100); !strings.Contains(bar, "high") {
		t.Fatalf("status bar did not update to high: %q", bar)
	}
	if joined := strings.Join(blockTexts(gm.transcript), "\n"); !strings.Contains(joined, "thinking: high") {
		t.Fatalf("transcript missing thinking: high:\n%s", joined)
	}

	next, _ = gm.runSlash("/model plain")
	gm = next.(Model)
	if gm.live.ThinkingLevel != agentcore.ThinkingLow {
		t.Fatalf("after switching back to plain: live.ThinkingLevel = %q, want low", gm.live.ThinkingLevel)
	}
	if bar := gm.statusBar.Render(100); !strings.Contains(bar, "low") {
		t.Fatalf("status bar did not restore low: %q", bar)
	}
	if joined := strings.Join(blockTexts(gm.transcript), "\n"); !strings.Contains(joined, "thinking: low") {
		t.Fatalf("transcript missing thinking: low:\n%s", joined)
	}
}
