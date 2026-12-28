package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateTheme_CreatesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "config.toml")
	if err := UpdateTheme(path, "light"); err != nil {
		t.Fatalf("UpdateTheme: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "theme = \"light\"\n" {
		t.Fatalf("created config = %q", data)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.Theme != "light" {
		t.Fatalf("cfg.Theme = %q, want light", cfg.Theme)
	}
}

func TestUpdateTheme_ReplacesExistingKeyAndPreservesContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "# keep this comment\nmodel = \"m\"\ntheme = \"dark\"\n\n[connections.x]\nprovider = \"openai\"\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateTheme(path, "light"); err != nil {
		t.Fatalf("UpdateTheme: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "# keep this comment") {
		t.Errorf("comment was dropped:\n%s", got)
	}
	if strings.Contains(got, `theme = "dark"`) {
		t.Errorf("old theme value remained:\n%s", got)
	}
	if strings.Count(got, `theme = "light"`) != 1 {
		t.Errorf("want exactly one theme assignment:\n%s", got)
	}
	if !strings.Contains(got, "[connections.x]") || !strings.Contains(got, `provider = "openai"`) {
		t.Errorf("table content was altered:\n%s", got)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Theme != "light" || cfg.Model != "m" {
		t.Fatalf("parsed cfg = %+v", cfg)
	}
}

func TestUpdateTheme_InsertsBeforeFirstTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "model = \"m\"\n\n[memory]\nenabled = false\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateTheme(path, "dark"); err != nil {
		t.Fatalf("UpdateTheme: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	themePos := strings.Index(got, `theme = "dark"`)
	memoryPos := strings.Index(got, "[memory]")
	if themePos < 0 || memoryPos < 0 || themePos > memoryPos {
		t.Fatalf("theme must be inserted at top level before tables:\n%s", got)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Theme != "dark" || cfg.Model != "m" {
		t.Fatalf("parsed cfg = %+v", cfg)
	}
}

func TestUpdateTheme_IgnoresNestedThemeKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "[some]\ntheme = \"nested\"\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateTheme(path, "light"); err != nil {
		t.Fatalf("UpdateTheme: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "theme = \"nested\"") {
		t.Errorf("nested key should be untouched:\n%s", got)
	}
	if strings.Index(got, `theme = "light"`) > strings.Index(got, "[some]") {
		t.Errorf("new theme should be placed at top level:\n%s", got)
	}
}

func TestUpdateTheme_RejectsMalformedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "model = = =\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateTheme(path, "light"); err == nil {
		t.Fatal("UpdateTheme should reject malformed TOML")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != original {
		t.Fatalf("malformed config was modified: %q", data)
	}
}

func TestUpdateBool_TopLevelAndPreservesContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "# keep\nmodel = \"m\"\nno_tools = false\n\n[recap]\nenabled = true\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateBool(path, "no_tools", true); err != nil {
		t.Fatalf("UpdateBool: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "# keep") || !strings.Contains(got, "no_tools = true") || strings.Contains(got, "no_tools = false") {
		t.Errorf("top-level update wrong:\n%s", got)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.NoTools || cfg.Model != "m" || !cfg.Recap.IsEnabled() {
		t.Errorf("parsed cfg = %+v", cfg)
	}
}

func TestUpdateBool_ReplacesNestedTableKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "[recap]\nenabled = true # keep me\n\n[memory]\nenabled = true\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateBool(path, "recap.enabled", false); err != nil {
		t.Fatalf("UpdateBool: %v", err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Recap.IsEnabled() {
		t.Error("recap.enabled should now be false")
	}
	if got := cfg.Memory.Resolve().Enabled; !got {
		t.Error("memory.enabled should stay true")
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "[memory]") {
		t.Errorf("unrelated table lost:\n%s", data)
	}
}

func TestUpdateBool_InsertsMissingKeyAndTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("model = \"m\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateBool(path, "memory.cc_index", true); err != nil {
		t.Fatalf("UpdateBool: %v", err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Memory.CCIndex {
		t.Error("memory.cc_index should be true")
	}

	// Insert another key into the now-existing table.
	if err := UpdateBool(path, "memory.reconcile_on_search", false); err != nil {
		t.Fatalf("UpdateBool second: %v", err)
	}
	cfg, err = LoadFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Memory.Resolve().ReconcileOnSearch {
		t.Error("memory.reconcile_on_search should be false")
	}
	if cfg.Memory.Resolve().Enabled != DefaultMemoryEnabled {
		t.Error("memory.enabled default should be unchanged")
	}
}

func TestUpdateBool_MissingFileCreates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := UpdateBool(path, "dream.enabled", false); err != nil {
		t.Fatalf("UpdateBool: %v", err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "[dream]\nenabled = false\n" {
		t.Errorf("created config = %q", data)
	}
	if err := UpdateBool(path, "bad key", true); err == nil {
		t.Error("invalid key should fail")
	}
}

func TestUpdateBool_RejectsMalformed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "model = = =\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateBool(path, "no_tools", true); err == nil {
		t.Fatal("malformed config should be rejected")
	}
	data, _ := os.ReadFile(path)
	if string(data) != original {
		t.Error("malformed config was modified")
	}
}

func TestShowThinkingDefault(t *testing.T) {
	var cfg FileConfig
	if !cfg.IsShowThinking() {
		t.Error("absent show_thinking should default to true")
	}
	f := false
	cfg.ShowThinking = &f
	if cfg.IsShowThinking() {
		t.Error("explicit show_thinking=false should be false")
	}
}

func TestUpdateTheme_QuotedKeysAndComments(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"basic quoted", "# top\n\"theme\" = \"dark\"\n\n[some]\ntheme = \"nested\"\n"},
		{"literal quoted", "'theme' = 'dark' # keep\n[some]\ntheme = \"nested\"\n"},
		{"bare key trailing comment", "theme = \"dark\" # keep\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.input), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := UpdateTheme(path, "light"); err != nil {
				t.Fatalf("UpdateTheme: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			got := string(data)
			cfg, err := LoadFileConfig(path)
			if err != nil {
				t.Fatalf("LoadFileConfig after update: %v\n%s", err, got)
			}
			if cfg.Theme != "light" {
				t.Fatalf("Theme = %q, want light\n%s", cfg.Theme, got)
			}
			if strings.Contains(got, `"dark"`) || strings.Contains(got, `'dark'`) {
				t.Errorf("old root theme remained:\n%s", got)
			}
			if strings.Contains(tc.input, "[some]") && !strings.Contains(got, "theme = \"nested\"") {
				t.Errorf("nested theme modified:\n%s", got)
			}
			if strings.Contains(tc.input, "# keep") && !strings.Contains(got, "# keep") {
				t.Errorf("trailing comment lost:\n%s", got)
			}
		})
	}
}

func TestUpdateBool_TableHeaderWithTrailingComment(t *testing.T) {
	for _, header := range []string{"[recap] # auto", "  [recap]\t# auto", "[\"recap\"] # auto"} {
		t.Run(header, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			original := header + "\n\"enabled\" = true # keep me\n\n[memory]\nenabled = true\n"
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := UpdateBool(path, "recap.enabled", false); err != nil {
				t.Fatalf("UpdateBool: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			got := string(data)
			cfg, err := LoadFileConfig(path)
			if err != nil {
				t.Fatalf("LoadFileConfig after update: %v\n%s", err, got)
			}
			if cfg.Recap.IsEnabled() {
				t.Errorf("recap.enabled should be false:\n%s", got)
			}
			if !cfg.Memory.Resolve().Enabled {
				t.Errorf("memory.enabled should stay true:\n%s", got)
			}
			if strings.Count(got, "[memory]") != 1 || strings.Count(got, "# auto") != 1 || !strings.Contains(got, "# keep me") {
				t.Errorf("comments or tables not preserved:\n%s", got)
			}
			if strings.Count(got, "# auto") != 1 || strings.Contains(got, "\n[recap]\n") {
				t.Errorf("duplicate recap table appended:\n%s", got)
			}
		})
	}
}
