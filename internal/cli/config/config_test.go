package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestFileConfigPath_XDGOverride(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/tmp/xdgroot")
	got := FileConfigPath()
	want := filepath.Join("/tmp/xdgroot", "sparrow", "config.toml")
	if got != want {
		t.Fatalf("FileConfigPath() = %q, want %q", got, want)
	}
}

func TestFileConfigPath_DefaultHome(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	got := FileConfigPath()
	want := filepath.Join(home, ".config", "sparrow", "config.toml")
	if got != want {
		t.Fatalf("FileConfigPath() = %q, want %q", got, want)
	}
}

func TestLoadFileConfig_Missing(t *testing.T) {
	cfg, err := LoadFileConfig(filepath.Join(t.TempDir(), "does-not-exist.toml"))
	if err != nil {
		t.Fatalf("missing file should not error, got %v", err)
	}
	if !reflect.DeepEqual(cfg, FileConfig{}) {
		t.Fatalf("missing file should yield zero config, got %+v", cfg)
	}
}

func TestLoadFileConfig_EmptyPath(t *testing.T) {
	cfg, err := LoadFileConfig("")
	if err != nil {
		t.Fatalf("empty path should not error, got %v", err)
	}
	if !reflect.DeepEqual(cfg, FileConfig{}) {
		t.Fatalf("empty path should yield zero config, got %+v", cfg)
	}
}

func TestLoadFileConfig_Valid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := `
model = "claude-opus-4-8"
base_url = "https://example.com"
api_key = "sk-test"
protocol = "anthropic"
provider = "deepseek"
thinking_level = "high"
output_format = "stream-json"
no_tools = true
no_skills = true
approve = true
system_prompt = "be terse"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("valid file should parse, got %v", err)
	}
	want := FileConfig{
		Model:         "claude-opus-4-8",
		BaseURL:       "https://example.com",
		APIKey:        "sk-test",
		Protocol:      "anthropic",
		Provider:      "deepseek",
		ThinkingLevel: "high",
		OutputFormat:  "stream-json",
		NoTools:       true,
		NoSkills:      true,
		Approve:       true,
		SystemPrompt:  "be terse",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("parsed config = %+v, want %+v", cfg, want)
	}
}

func TestLoadFileConfig_Malformed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.toml")
	if err := os.WriteFile(path, []byte("model = = ="), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFileConfig(path); err == nil {
		t.Fatal("malformed file should error")
	}
}

func TestLoadFileConfigPromptsArray(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "prompts = [\"./my-prompts\", \"/abs/x.md\"]\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if len(cfg.Prompts) != 2 || cfg.Prompts[0] != "./my-prompts" || cfg.Prompts[1] != "/abs/x.md" {
		t.Errorf("Prompts = %v, want [./my-prompts /abs/x.md]", cfg.Prompts)
	}
}

// TestGenericBaseURLEnvVar verifies the <PROVIDER>_BASE_URL name derivation,
// especially the hyphen→underscore conversion and uppercasing.
func TestGenericBaseURLEnvVar(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"deepseek", "DEEPSEEK_BASE_URL"},
		{"zai-coding-cn", "ZAI_CODING_CN_BASE_URL"},
		{"vercel-ai-gateway", "VERCEL_AI_GATEWAY_BASE_URL"},
		{"", ""},
	}
	for _, c := range cases {
		if got := GenericBaseURLEnvVar(c.name); got != c.want {
			t.Errorf("GenericBaseURLEnvVar(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestLoadFileConfig_DreamTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := `
[dream]
enabled = false
interval_days = 14
recent_sessions = 50
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.Dream.Enabled == nil || *cfg.Dream.Enabled {
		t.Errorf("Dream.Enabled = %v, want explicit false", cfg.Dream.Enabled)
	}
	if cfg.Dream.IntervalDays != 14 {
		t.Errorf("Dream.IntervalDays = %d, want 14", cfg.Dream.IntervalDays)
	}
	if cfg.Dream.RecentSessions != 50 {
		t.Errorf("Dream.RecentSessions = %d, want 50", cfg.Dream.RecentSessions)
	}
}

func TestLoadFileConfig_DreamTableAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("model = \"foo\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	// Absent [dream] table: Enabled pointer nil (→ default true downstream),
	// ints zero (→ defaults downstream). Parsing must not error.
	if cfg.Dream.Enabled != nil || cfg.Dream.IntervalDays != 0 || cfg.Dream.RecentSessions != 0 {
		t.Errorf("absent dream table = %+v, want zero-value", cfg.Dream)
	}
}

func TestLoadFileConfig_ModelsArray(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := `
[[models]]
id = "glm-5.4"
label = "GLM 5.4"

[[models]]
id = "deepseek-flash"
provider = "deepseek"

[[models]]
id = "my-model"
label = "My Gateway Model"
base_url = "https://my-gateway.example.com/v1"
protocol = "openai"
credential = "my-gateway-main"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	want := []ModelConfig{
		{ID: "glm-5.4", Label: "GLM 5.4"},
		{ID: "deepseek-flash", Provider: "deepseek"},
		{
			ID:         "my-model",
			Label:      "My Gateway Model",
			BaseURL:    "https://my-gateway.example.com/v1",
			Protocol:   "openai",
			Credential: "my-gateway-main",
		},
	}
	if !reflect.DeepEqual(cfg.Models, want) {
		t.Fatalf("Models = %+v, want %+v", cfg.Models, want)
	}
}

func TestNormalizeAndLookupModels(t *testing.T) {
	in := []ModelConfig{
		{ID: "  "},
		{ID: " glm-5.4 ", Label: " GLM 5.4 "},
		{ID: "glm-5.4", Label: "Duplicate"},
		{ID: "my-gw", BaseURL: " https://gw.example/v1 ", Protocol: " openai ", Credential: " gw-key "},
	}
	got := NormalizeModels(in)
	want := []ModelConfig{
		{ID: "glm-5.4", Label: "GLM 5.4"},
		{ID: "my-gw", BaseURL: "https://gw.example/v1", Protocol: "openai", Credential: "gw-key"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeModels = %+v, want %+v", got, want)
	}

	if m, ok := LookupModel(got, " my-gw "); !ok || m.Credential != "gw-key" {
		t.Fatalf("LookupModel(my-gw) = (%+v, %v), want credential gw-key", m, ok)
	}
	if _, ok := LookupModel(got, "missing"); ok {
		t.Fatal("LookupModel(missing) should return false")
	}
	if NormalizeModels([]ModelConfig{{ID: ""}}) != nil {
		t.Fatal("NormalizeModels with only empty IDs should return nil")
	}
}

func TestLoadFileConfig_ContextWindowTopLevelAndModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := `
context_window = "256K"

[[models]]
id = "custom-int"
context_window = 200000

[[models]]
id = "custom-str"
context_window = "1M"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	topW, err := cfg.ContextWindow.ResolveContextWindow()
	if err != nil || topW != 256000 {
		t.Fatalf("top-level ContextWindow = (%d, %v), want (256000, nil)", topW, err)
	}
	norm := NormalizeModels(cfg.Models)
	if len(norm) != 2 {
		t.Fatalf("NormalizeModels len = %d, want 2", len(norm))
	}
	if w, err := norm[0].ContextWindow.ResolveContextWindow(); err != nil || w != 200000 {
		t.Errorf("models[0] ContextWindow = (%d, %v), want (200000, nil)", w, err)
	}
	if w, err := norm[1].ContextWindow.ResolveContextWindow(); err != nil || w != 1000000 {
		t.Errorf("models[1] ContextWindow = (%d, %v), want (1000000, nil)", w, err)
	}
}

func TestNormalizeModels_PreservesAndTrimsContextWindow(t *testing.T) {
	in := []ModelConfig{
		{ID: "a", ContextWindow: IntOrString{Set: true, Str: " 200K "}},
		{ID: "b", ContextWindow: IntOrString{Set: true, Str: "   "}},
	}
	got := NormalizeModels(in)
	if got[0].ContextWindow.Str != "200K" || !got[0].ContextWindow.Set {
		t.Errorf("got[0].ContextWindow = %+v, want trimmed 200K", got[0].ContextWindow)
	}
	if got[1].ContextWindow.Set || got[1].ContextWindow.Str != "" {
		t.Errorf("got[1].ContextWindow = %+v, want zeroed", got[1].ContextWindow)
	}
}
