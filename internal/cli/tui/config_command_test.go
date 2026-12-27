package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
)

func TestSlashConfigOpensPicker(t *testing.T) {
	m := NewModel(Options{})
	m.configPath = filepath.Join(t.TempDir(), "config.toml")
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	next, _ := m.runSlash("/config")
	got := next.(Model)
	if !got.configPicker.active {
		t.Fatal("bare /config should open the interactive config picker")
	}
	view := stripANSI(got.View().Content)
	for _, want := range []string{
		"Settings", "Status", "Config", "Usage", "Stats",
		"Search settings…",
		"Show thinking",
		"Show tool calls",
		"Disable built-in tools",
		"Persistent memory",
		"on", "off",
		"↑/↓ to navigate",
		"space to toggle",
		"/ to search",
		"esc to close",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("config picker missing %q:\n%s", want, view)
		}
	}
	if _, err := os.Stat(m.configPath); !os.IsNotExist(err) {
		t.Errorf("opening config picker should not create config, stat err = %v", err)
	}
}

func TestConfigPickerTogglePersistsAndAppliesLive(t *testing.T) {
	m := NewModel(Options{})
	m.configPath = filepath.Join(t.TempDir(), "config.toml")
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	next, _ := m.runSlash("/config")
	m = next.(Model)
	if !m.configPicker.entries[0].value {
		t.Fatal("show_thinking should start true")
	}

	// Space toggles the highlighted (first) setting and saves immediately.
	m = apply(t, m, keyPress("space"))
	if m.configPicker.entries[0].value || m.transcript.showThinking {
		t.Error("space should toggle show_thinking off and apply it live")
	}
	cfg, err := config.LoadFileConfig(m.configPath)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.IsShowThinking() {
		t.Error("show_thinking=false was not persisted")
	}
	data, _ := os.ReadFile(m.configPath)
	if !strings.Contains(string(data), "show_thinking = false") {
		t.Errorf("saved config = %q", data)
	}

	// Esc closes the modal without reverting persisted toggles.
	m = apply(t, m, keyPress("esc"))
	if m.configPicker.active {
		t.Error("config picker should close on Esc")
	}
}

func TestSlashConfigDirectSetListAndToggle(t *testing.T) {
	m := NewModel(Options{})
	m.configPath = filepath.Join(t.TempDir(), "config.toml")

	next, _ := m.runSlash("/config no_tools on")
	m = next.(Model)
	cfg, err := config.LoadFileConfig(m.configPath)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if !cfg.NoTools {
		t.Error("/config no_tools on did not persist")
	}
	if joined := strings.Join(blockTexts(m.transcript), "\n"); !strings.Contains(joined, "no_tools = true") {
		t.Errorf("missing direct-set confirmation:\n%s", joined)
	}

	// Bare key toggles from the current persisted value.
	next, _ = m.runSlash("/config memory.cc_index")
	m = next.(Model)
	cfg, err = config.LoadFileConfig(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Memory.CCIndex {
		t.Error("/config memory.cc_index toggle did not persist true")
	}

	// Explicit off works with true/false/on/off synonyms.
	next, _ = m.runSlash("/config memory.cc_index off")
	m = next.(Model)
	cfg, _ = config.LoadFileConfig(m.configPath)
	if cfg.Memory.CCIndex {
		t.Error("/config memory.cc_index off did not persist false")
	}

	next, _ = m.runSlash("/config list")
	m = next.(Model)
	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "no_tools") || !strings.Contains(joined, "= true") {
		t.Errorf("/config list missing setting state:\n%s", joined)
	}

	before, _ := os.ReadFile(m.configPath)
	next, _ = m.runSlash("/config not_a_key on")
	m = next.(Model)
	joined = strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, `unknown config key "not_a_key"`) {
		t.Errorf("expected unknown key error:\n%s", joined)
	}
	after, _ := os.ReadFile(m.configPath)
	if string(after) != string(before) {
		t.Error("invalid key should not modify config")
	}
}

func TestConfigShowThinkingTogglesTranscriptVisibility(t *testing.T) {
	m := NewModel(Options{})
	m.configPath = filepath.Join(t.TempDir(), "config.toml")
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.transcript.addThought("secret reasoning line")
	m.transcript.startActivity()
	m.transcript.addToolCard(&toolCard{name: "bash", input: map[string]any{"command": "echo hi"}, response: []respNode{{text: "hi"}}, state: cardSuccess})
	m.transcript.finalizeActivity(2*time.Second, "activity secret thought")
	m.transcript.finalizeTurn(agentcore.AssistantMessage{})

	before := stripANSI(m.transcript.renderAll())
	if !strings.Contains(before, "secret reasoning line") || !strings.Contains(before, "activity secret thought") || !strings.Contains(before, "Thought for 2s") {
		t.Fatalf("thinking should be visible by default:\n%s", before)
	}

	next, _ := m.runSlash("/config show_thinking off")
	m = next.(Model)
	after := stripANSI(m.transcript.renderAll())
	for _, hidden := range []string{"secret reasoning line", "activity secret thought", "Thought for"} {
		if strings.Contains(after, hidden) {
			t.Errorf("show_thinking=false should hide %q:\n%s", hidden, after)
		}
	}
	if !strings.Contains(after, "bash(echo hi)") {
		t.Errorf("tool card should remain visible when thinking is hidden:\n%s", after)
	}
	cfg, err := config.LoadFileConfig(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IsShowThinking() {
		t.Error("show_thinking=false was not persisted")
	}

	next, _ = m.runSlash("/config show_thinking on")
	m = next.(Model)
	again := stripANSI(m.transcript.renderAll())
	if !strings.Contains(again, "secret reasoning line") || !strings.Contains(again, "activity secret thought") {
		t.Errorf("show_thinking=true should show thinking again:\n%s", again)
	}
}

func TestConfigShowToolCallsTogglesTranscriptVisibility(t *testing.T) {
	m := NewModel(Options{})
	m.configPath = filepath.Join(t.TempDir(), "config.toml")
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.transcript.startActivity()
	m.transcript.addToolCard(&toolCard{name: "bash", input: map[string]any{"command": "echo hi"}, response: []respNode{{text: "hi"}}, state: cardSuccess})
	m.transcript.finalizeActivity(2*time.Second, "visible reasoning")

	next, _ := m.runSlash("/config show_tool_calls off")
	m = next.(Model)
	after := stripANSI(m.transcript.renderAll())
	if strings.Contains(after, "bash(echo hi)") || strings.Contains(after, "shell command") {
		t.Fatalf("show_tool_calls=false should hide tool cards and counts:\n%s", after)
	}
	if !strings.Contains(after, "Thought for 2s") {
		t.Fatalf("hiding tools should not hide thinking:\n%s", after)
	}
	cfg, err := config.LoadFileConfig(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IsShowToolCalls() {
		t.Fatal("show_tool_calls=false was not persisted")
	}

	next, _ = m.runSlash("/config show_tool_calls on")
	m = next.(Model)
	if shown := stripANSI(m.transcript.renderAll()); !strings.Contains(shown, "bash(echo hi)") {
		t.Fatalf("show_tool_calls=true should restore tool cards:\n%s", shown)
	}
}

func TestConfigPickerTabsSearchAndScroll(t *testing.T) {
	m := NewModel(Options{})
	m.configPath = filepath.Join(t.TempDir(), "config.toml")
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	next, _ := m.runSlash("/config")
	m = next.(Model)
	if m.configPicker.tab != configTabConfig {
		t.Fatalf("default tab = %d, want Config", m.configPicker.tab)
	}

	// Right/left switch tabs and show each tab's content.
	m = apply(t, m, keyPress("right"))
	if m.configPicker.tab != configTabUsage {
		t.Fatalf("after right tab = %d, want Usage", m.configPicker.tab)
	}
	if view := stripANSI(m.renderContent()); !strings.Contains(view, "Context window") {
		t.Errorf("Usage tab missing context info:\n%s", view)
	}
	m = apply(t, m, keyPress("left"))
	if m.configPicker.tab != configTabConfig {
		t.Fatalf("after left tab = %d, want Config", m.configPicker.tab)
	}

	// '/' focuses search; typing filters the list.
	m = apply(t, m, keyPress("/"))
	if !m.configPicker.searching {
		t.Fatal("/ should focus the settings search")
	}
	for _, r := range "thinking" {
		m = apply(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	filtered := stripANSI(m.renderContent())
	if !strings.Contains(filtered, "Show thinking") || strings.Contains(filtered, "Auto recap") {
		t.Errorf("search filtering wrong:\n%s", filtered)
	}
	if m.configPicker.selected != 0 {
		t.Fatalf("filtered selection = %d, want show_thinking index 0", m.configPicker.selected)
	}
	// Enter leaves search mode keeping the filter; space toggles the result.
	m = apply(t, m, keyPress("enter"))
	if m.configPicker.searching {
		t.Error("enter should leave search input mode")
	}
	m = apply(t, m, keyPress("space"))
	cfg, err := config.LoadFileConfig(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IsShowThinking() {
		t.Error("toggling filtered Show thinking did not persist false")
	}
	// Esc clears the query first, then closes on the next press.
	m = apply(t, m, keyPress("esc"))
	if m.configPicker.query != "" || !m.configPicker.active {
		t.Errorf("first esc should clear search query; active=%v query=%q", m.configPicker.active, m.configPicker.query)
	}
	m = apply(t, m, keyPress("esc"))
	if m.configPicker.active {
		t.Error("second esc should close the picker")
	}

	// Small height shows the "N more" scroll indicators.
	small := NewModel(Options{})
	small.configPath = filepath.Join(t.TempDir(), "config.toml")
	small = apply(t, small, tea.WindowSizeMsg{Width: 80, Height: 12})
	next, _ = small.runSlash("/config")
	small = next.(Model)
	view := stripANSI(small.renderContent())
	if !strings.Contains(view, "↓ ") || !strings.Contains(view, " more") {
		t.Errorf("small config picker should show more-below indicator:\n%s", view)
	}
}
