package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDefaultPath(t *testing.T) {
	sparrowHome := t.TempDir()
	xdgHome := t.TempDir()

	// SPARROW_HOME set, but config.toml absent -> falls back to XDG.
	t.Setenv("SPARROW_HOME", sparrowHome)
	t.Setenv("XDG_CONFIG_HOME", xdgHome)
	wantXDG := filepath.Join(xdgHome, "sparrow", "config.toml")
	if got := DefaultPath(); got != wantXDG {
		t.Fatalf("without $SPARROW_HOME/config.toml: got %q, want %q", got, wantXDG)
	}

	// SPARROW_HOME/config.toml exists -> preferred.
	sparrowCfg := filepath.Join(sparrowHome, "config.toml")
	if err := os.WriteFile(sparrowCfg, []byte("model = \"a\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := DefaultPath(); got != sparrowCfg {
		t.Fatalf("with $SPARROW_HOME/config.toml: got %q, want %q", got, sparrowCfg)
	}

	// XDG_CONFIG_HOME unset and SPARROW_HOME unset -> ~/.config/sparrow/config.toml.
	t.Setenv("SPARROW_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	wantDefault := filepath.Join(home, ".config", "sparrow", "config.toml")
	if got := DefaultPath(); got != wantDefault {
		t.Fatalf("default home: got %q, want %q", got, wantDefault)
	}
}

func TestStore_ExplicitPathAndUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SPARROW_HOME", dir)
	path := filepath.Join(dir, "custom", "my.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := `
thinking_levl = "high"
unknown_foo = 123
model = "claude-sonnet-5-5"
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	s := NewStore(path)
	res, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if res.Path != path || res.Config.Model != "claude-sonnet-5-5" {
		t.Fatalf("unexpected load result: %+v", res)
	}
	foundSuggestion := false
	for _, d := range res.Diagnostics {
		if d.Severity == SeverityWarning && d.Field == "thinking_levl" && strings.Contains(d.Message, "thinking_level") {
			foundSuggestion = true
		}
	}
	if !foundSuggestion {
		t.Fatalf("expected spell-check suggestion for thinking_levl, got %+v", res.Diagnostics)
	}
}

func TestStore_SavePermissionsAndRejectError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	s := NewStore(path)

	// Invalid config rejected before touching disk.
	diags, err := s.Save(Config{ThinkingLevel: "bogus"})
	if err == nil {
		t.Fatal("expected error for invalid thinking_level")
	}
	if len(diags) == 0 {
		t.Fatal("expected error diagnostic")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatal("file must not be created when validation fails")
	}

	// Non-empty APIKey forces 0o600.
	diags, err = s.Save(Config{Model: "m1", APIKey: "sk-secret"})
	if err != nil {
		t.Fatalf("Save with APIKey: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %o, want 600", info.Mode().Perm())
	}
	hasWarn := false
	for _, d := range diags {
		if d.Severity == SeverityWarning && d.Field == "api_key" {
			hasWarn = true
		}
	}
	if !hasWarn {
		t.Fatalf("expected plaintext api_key warning, got %+v", diags)
	}
}

func TestStore_SetDefaultModelPreservesCommentsAndUnknownKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	raw := `# header comment
model = "old-model"
custom_unknown = "keep-me"

[[models]]
id = "m1"
label = "Model One"
`
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewStore(path)
	if err := s.SetDefaultModel("new-model"); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(updated)
	for _, want := range []string{"# header comment", `model = "new-model"`, `custom_unknown = "keep-me"`, `label = "Model One"`} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in updated config:\n%s", want, text)
		}
	}
}

func TestStore_ConcurrentLoadSaveUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	s := NewStore(path)
	if _, err := s.Save(Config{Model: "init"}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := s.Update(func(c *Config) error {
					c.Model = fmt.Sprintf("m-%d-%d", id, j)
					return nil
				}); err != nil {
					t.Errorf("Update: %v", err)
				}
				if _, err := s.Load(); err != nil {
					t.Errorf("Load: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()

	res, err := s.Load()
	if err != nil {
		t.Fatalf("final Load: %v", err)
	}
	if !strings.HasPrefix(res.Config.Model, "m-") {
		t.Fatalf("unexpected final model: %q", res.Config.Model)
	}
}

func TestMemoryStore_UpdateAndSetDefaultModel(t *testing.T) {
	ms := NewMemoryStore(Config{Model: "initial", AllowedTools: []string{"read"}})
	if _, err := ms.Update(func(c *Config) error {
		c.AllowedTools = append(c.AllowedTools, "grep")
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := ms.SetDefaultModel("switched"); err != nil {
		t.Fatalf("SetDefaultModel: %v", err)
	}
	res, err := ms.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if res.Config.Model != "switched" || len(res.Config.AllowedTools) != 2 {
		t.Fatalf("unexpected config: %+v", res.Config)
	}
	// Mutating returned slice must not affect store.
	res.Config.AllowedTools[0] = "mutated"
	res2, _ := ms.Load()
	if res2.Config.AllowedTools[0] != "read" {
		t.Fatal("Load must return a defensive copy")
	}
}
