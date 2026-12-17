package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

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

	// Esc closes without switching.
	m, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	gm = m.(Model)
	if gm.picker.active {
		t.Fatal("Esc should close model picker")
	}
	if gm.live.Model != "glm-5.4" {
		t.Fatalf("model changed on Esc: got %q, want glm-5.4", gm.live.Model)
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
