package run

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetupFailureClosesMemory(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	_, err := SetupEnvWithDisabledPlugins("m", "https://example.invalid", "openai", "", "", false, true, "", nil, true, ToolPolicy{Allow: []string{"nonexistent_tool"}}, t.TempDir(), nil)
	if err == nil {
		t.Fatal("expected invalid policy")
	}
	path := filepath.Join(MemoryDir(), "index.db")
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); !os.IsNotExist(err) {
		t.Errorf("SQLite WAL still open: %v", err)
	}
}
