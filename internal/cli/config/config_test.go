package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFileConfigPath_XDGOverride(t *testing.T) {
	t.Setenv("SPARROW_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "/tmp/xdgroot")
	got := FileConfigPath()
	want := filepath.Join("/tmp/xdgroot", "sparrow", "config.toml")
	if got != want {
		t.Fatalf("FileConfigPath() = %q, want %q", got, want)
	}
}

func TestFileConfigPath_DefaultHome(t *testing.T) {
	t.Setenv("SPARROW_HOME", "")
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
		{ID: "a", ThinkingLevel: " high ", ContextWindow: IntOrString{Set: true, Str: " 200K "}},
		{ID: "b", ThinkingLevel: "   ", ContextWindow: IntOrString{Set: true, Str: "   "}},
	}
	got := NormalizeModels(in)
	if got[0].ThinkingLevel != "high" {
		t.Errorf("got[0].ThinkingLevel = %q, want high", got[0].ThinkingLevel)
	}
	if got[1].ThinkingLevel != "" {
		t.Errorf("got[1].ThinkingLevel = %q, want empty", got[1].ThinkingLevel)
	}
	if got[0].ContextWindow.Str != "200K" || !got[0].ContextWindow.Set {
		t.Errorf("got[0].ContextWindow = %+v, want trimmed 200K", got[0].ContextWindow)
	}
	if got[1].ContextWindow.Set || got[1].ContextWindow.Str != "" {
		t.Errorf("got[1].ContextWindow = %+v, want zeroed", got[1].ContextWindow)
	}
}

func TestParseThinkingLevel(t *testing.T) {
	for _, valid := range []string{"off", "minimal", "low", "medium", "high", "xhigh", "max", " high "} {
		got, err := ParseThinkingLevel(valid)
		if err != nil {
			t.Errorf("ParseThinkingLevel(%q) unexpected error: %v", valid, err)
		}
		if got != strings.TrimSpace(valid) {
			t.Errorf("ParseThinkingLevel(%q) = %q, want %q", valid, got, strings.TrimSpace(valid))
		}
	}
	for _, empty := range []string{"", "   "} {
		if got, err := ParseThinkingLevel(empty); err != nil || got != "" {
			t.Errorf("ParseThinkingLevel(%q) = (%q, %v), want (\"\", nil)", empty, got, err)
		}
	}
	for _, bad := range []string{"ultra", "HIGH"} {
		if _, err := ParseThinkingLevel(bad); err == nil {
			t.Errorf("ParseThinkingLevel(%q) expected error, got nil", bad)
		}
	}
}

func TestLoadFileConfig_PerModelThinkingLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := `
thinking_level = "low"

[[models]]
id = "k3.2-flash"
label = "K3.2 Flash"
provider = "kimi-coding"
thinking_level = "high"
context_window = "500K"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.ThinkingLevel != "low" {
		t.Fatalf("top-level ThinkingLevel = %q, want low", cfg.ThinkingLevel)
	}
	norm := NormalizeModels(cfg.Models)
	if len(norm) != 1 || norm[0].ThinkingLevel != "high" {
		t.Fatalf("norm = %+v, want ThinkingLevel=high", norm)
	}
}

func TestFileConfigDefaultModelID(t *testing.T) {
	cfg := FileConfig{Model: " explicit ", Models: []ModelConfig{{ID: "fallback"}}}
	if got := cfg.DefaultModelID(); got != "explicit" {
		t.Fatalf("DefaultModelID() = %q, want explicit", got)
	}
	cfg = FileConfig{Models: []ModelConfig{{ID: "  first  "}, {ID: "second"}}}
	if got := cfg.DefaultModelID(); got != "first" {
		t.Fatalf("DefaultModelID() fallback = %q, want first", got)
	}
	if got := (FileConfig{}).DefaultModelID(); got != "" {
		t.Fatalf("DefaultModelID() empty = %q, want empty", got)
	}
}

func TestSetDefaultModel_ReplacesTopLevelPreservingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "# keep comment\n" +
		"provider = \"openai\"\n" +
		"model = \"old\"\n" +
		"\n" +
		"[[models]]\n" +
		"id = \"glm-5.4\"\n" +
		"label = \"GLM 5.4\"\n" +
		"\n" +
		"[[models]]\n" +
		"id = \"deepseek-flash\"\n" +
		"provider = \"deepseek\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetDefaultModel(path, "deepseek-flash"); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{"# keep comment", "provider = \"openai\"", "label = \"GLM 5.4\"", "[[models]]"} {
		if !strings.Contains(got, want) {
			t.Errorf("updated config lost %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\"old\"") {
		t.Errorf("updated config still has old model:\n%s", got)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.Model != "deepseek-flash" {
		t.Errorf("cfg.Model = %q, want deepseek-flash", cfg.Model)
	}
	if len(cfg.Models) != 2 {
		t.Errorf("cfg.Models len = %d, want 2", len(cfg.Models))
	}
	if info, err := os.Stat(path); err == nil && info.Mode().Perm() != 0o600 {
		t.Errorf("config mode = %o, want 600", info.Mode().Perm())
	}
}

func TestSetDefaultModel_InsertsBeforeFirstTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "# top comment\n\n[compaction]\nmax_context = \"50%\"\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetDefaultModel(path, "my-model"); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "# top comment") {
		t.Errorf("comment lost:\n%s", got)
	}
	modelAt := strings.Index(got, "model = \"my-model\"")
	tableAt := strings.Index(got, "[compaction]")
	if modelAt < 0 || tableAt < 0 || modelAt > tableAt {
		t.Fatalf("model key must be inserted in the top-level section before [compaction]:\n%s", got)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.Model != "my-model" {
		t.Errorf("cfg.Model = %q, want my-model", cfg.Model)
	}
	if cfg.Compaction.MaxContext.String() != "50%" {
		t.Errorf("compaction.max_context = %q, want 50%%", cfg.Compaction.MaxContext.String())
	}
	// A second write replaces the inserted key rather than duplicating it.
	if err := SetDefaultModel(path, "other-model"); err != nil {
		t.Fatalf("second SetDefaultModel: %v", err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "model = \""); got != 1 {
		t.Errorf("model key count = %d, want 1:\n%s", got, data)
	}
}

func TestSetDefaultModel_CreatesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "sparrow", "config.toml")
	if err := SetDefaultModel(path, "glm-5.4"); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.Model != "glm-5.4" {
		t.Errorf("cfg.Model = %q, want glm-5.4", cfg.Model)
	}
}

func TestSetDefaultModel_RejectsMalformedAndEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "model = \n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetDefaultModel(path, "m"); err == nil {
		t.Fatal("SetDefaultModel on malformed config should error")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != content {
		t.Errorf("malformed config was modified:\n%s", data)
	}
	if err := SetDefaultModel(path, "  "); err == nil {
		t.Fatal("SetDefaultModel with empty model should error")
	}
	if err := SetDefaultModel("", "m"); err == nil {
		t.Fatal("SetDefaultModel with empty path should error")
	}
}

func TestSetDefaultModel_PreservesCRLFAndEscapes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "model = \"old\"\r\n[[models]]\r\nid = \"m\"\r\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	weird := "we\"ird"
	if err := SetDefaultModel(path, weird); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\r\n") || strings.Contains(strings.ReplaceAll(string(data), "\r\n", ""), "\n") {
		t.Errorf("CRLF line endings not preserved:\n%q", data)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.Model != weird {
		t.Errorf("cfg.Model = %q, want %q", cfg.Model, weird)
	}
}

func TestSetDefaultModel_TopLevelMultilineStringsArraysAndQuotedKeys(t *testing.T) {
	// Multi-line top-level array and multi-line string containing "[" lines must
	// not be mistaken for a table header when replacing or inserting `model`.
	path := filepath.Join(t.TempDir(), "config.toml")
	content := `prompts = [
"[not-a-table]",
"./p.md",
]
system_prompt = """
[still-not-a-table]
"""
"model" = "old-model"

[[models]]
id = "new-model"
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetDefaultModel(path, "new-model"); err != nil {
		t.Fatalf("SetDefaultModel(quoted key): %v", err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.Model != "new-model" {
		t.Errorf("cfg.Model = %q, want new-model", cfg.Model)
	}

	// Now test insertion before [[models]] when no top-level model key exists,
	// after multi-line array + literal string containing "[".
	path2 := filepath.Join(t.TempDir(), "config2.toml")
	content2 := `prompts = [
"[ignored]"
]
system_prompt = '''
[also-ignored]
'''

[[models]]
id = "m2"
`
	if err := os.WriteFile(path2, []byte(content2), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetDefaultModel(path2, "m2"); err != nil {
		t.Fatalf("SetDefaultModel(insert after multiline): %v", err)
	}
	cfg2, err := LoadFileConfig(path2)
	if err != nil {
		t.Fatalf("LoadFileConfig2: %v", err)
	}
	if cfg2.Model != "m2" {
		t.Errorf("cfg2.Model = %q, want m2", cfg2.Model)
	}
}
