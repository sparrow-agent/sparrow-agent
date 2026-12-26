package config

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCredentialManager_FileSetDeletePermissionsAndRedaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".credentials.yaml")
	cm := NewCredentialManager(path)

	secret := "sk-my-very-secret-key-9876"
	if err := cm.Set("main", secret); err != nil {
		t.Fatalf("Set: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}

	st := cm.Status("main")
	if !st.Configured || st.Source != SourceFile || st.MaskedKey != "••••9876" || st.Warning != "" {
		t.Fatalf("Status(main) = %+v", st)
	}
	jb, _ := json.Marshal(st)
	if strings.Contains(string(jb), secret) {
		t.Fatalf("plaintext secret leaked in Status JSON: %s", jb)
	}

	// Short key fully masked.
	if err := cm.Set("short", "abc"); err != nil {
		t.Fatal(err)
	}
	if got := cm.Status("short").MaskedKey; got != "•••" {
		t.Errorf("short MaskedKey = %q, want •••", got)
	}

	// Loose permissions trigger warning.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if w := cm.Status("main").Warning; w == "" {
		t.Error("expected insecure permissions warning for mode 0644")
	}

	// Delete missing is no-op; delete existing removes it.
	if err := cm.Delete("nonexistent"); err != nil {
		t.Fatalf("Delete missing: %v", err)
	}
	if err := cm.Delete("short"); err != nil {
		t.Fatalf("Delete short: %v", err)
	}
	if list := cm.List(); len(list) != 1 || list[0].Name != "main" {
		t.Fatalf("List after delete = %+v, want [main]", list)
	}
}

func TestCredentialManager_EnvAndCommandReferences(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "should-not-exist")
	cm := NewMemoryCredentialManager()
	t.Setenv("SPARROW_TEST_API_KEY", "env-secret-4321")

	if err := cm.Set("from-env", "env:SPARROW_TEST_API_KEY"); err != nil {
		t.Fatal(err)
	}
	if err := cm.Set("from-cmd", "!sh -c 'touch "+marker+" && echo cmd-secret-5555'"); err != nil {
		t.Fatal(err)
	}

	// Status/List must NOT execute !command.
	cmdStatus := cm.Status("from-cmd")
	if !cmdStatus.Configured || cmdStatus.Source != SourceCommand || cmdStatus.MaskedKey != "" {
		t.Fatalf("Status(from-cmd) = %+v", cmdStatus)
	}
	_ = cm.List()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("Status/List must never execute !command references")
	}

	// Resolve env:
	val, src, err := cm.Resolve(context.Background(), "from-env")
	if err != nil || src != SourceEnv || val != "env-secret-4321" {
		t.Fatalf("Resolve(from-env) = (%q, %s, %v)", val, src, err)
	}

	// Resolve !command succeeds and trims stdout.
	val, src, err = cm.Resolve(context.Background(), "from-cmd")
	if err != nil || src != SourceCommand || val != "cmd-secret-5555" {
		t.Fatalf("Resolve(from-cmd) = (%q, %s, %v)", val, src, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("expected command to run on Resolve")
	}

	// Failing command must NOT echo stdout in error message.
	leakedStdout := "DO_NOT_ECHO_THIS_SECRET"
	if err := cm.Set("fail-cmd", "!sh -c 'echo "+leakedStdout+" && exit 1'"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cm.Resolve(context.Background(), "fail-cmd"); err == nil {
		t.Fatal("expected error from failing command")
	} else if strings.Contains(err.Error(), leakedStdout) {
		t.Fatalf("stdout leaked in error: %v", err)
	}
}

func TestCredentialManager_CommandTimeout(t *testing.T) {
	cm := NewMemoryCredentialManager()
	if err := cm.Set("slow", "!sleep 10"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, _, err := cm.Resolve(ctx, "slow")
	if err == nil {
		t.Fatal("expected timeout error")
	}
}

func TestCredentialManager_ProviderStatusesPrecedence(t *testing.T) {
	cm := NewMemoryCredentialManager()
	if err := cm.Set("my-cred", "cred-file-8888"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "env-openai-1111")
	t.Setenv("CUSTOM_GW_API_KEY", "env-custom-2222")

	cfg := Config{
		Provider: "anthropic",
		APIKey:   "cfg-ant-9999",
		Models: []ModelEntry{
			{ID: "m1", Provider: "deepseek", Credential: "my-cred"},
			{ID: "m2", Provider: "custom-gw"},
		},
	}

	rows := cm.ProviderStatuses(cfg)
	byProv := make(map[string]ProviderCredentialStatus, len(rows))
	for _, r := range rows {
		byProv[r.Provider] = r
	}

	if r := byProv["anthropic"]; !r.Configured || r.Source != SourceConfig || r.MaskedKey != "••••9999" {
		t.Errorf("anthropic status = %+v", r)
	}
	if r := byProv["deepseek"]; !r.Configured || r.Source != SourceFile || r.MaskedKey != "••••8888" {
		t.Errorf("deepseek status = %+v", r)
	}
	if r := byProv["openai"]; !r.Configured || r.Source != SourceEnv || r.MaskedKey != "••••1111" {
		t.Errorf("openai status = %+v", r)
	}
	if r := byProv["custom-gw"]; !r.Configured || r.Source != SourceEnv || r.MaskedKey != "••••2222" {
		t.Errorf("custom-gw status = %+v", r)
	}
	if r := byProv["ollama"]; !r.NotNeeded || r.Configured || r.Source != SourceNotNeeded {
		t.Errorf("ollama status = %+v", r)
	}
}

func TestCredentialManager_CommandEnvScrubbedAndWarningFallback(t *testing.T) {
	// !command must not inherit *_API_KEY, *_TOKEN, or SPARROW_* env vars.
	t.Setenv("OPENAI_API_KEY", "leak-openai")
	t.Setenv("MY_SECRET_TOKEN", "leak-token")
	t.Setenv("SPARROW_INTERNAL", "leak-internal")
	cm := NewMemoryCredentialManager()
	if err := cm.Set("envcheck", `!sh -c 'echo "${OPENAI_API_KEY:-none}|${MY_SECRET_TOKEN:-none}|${SPARROW_INTERNAL:-none}"'`); err != nil {
		t.Fatal(err)
	}
	val, src, err := cm.Resolve(context.Background(), "envcheck")
	if err != nil || src != SourceCommand || val != "none|none|none" {
		t.Fatalf("Resolve(envcheck) = (%q, %s, %v), want none|none|none", val, src, err)
	}

	// Loose file permissions + missing named credential must still fall back to
	// env var while preserving Warning.
	credPath := filepath.Join(t.TempDir(), ".credentials.yaml")
	if err := os.WriteFile(credPath, []byte("other: sk-other-1234\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileCM := NewCredentialManager(credPath)
	t.Setenv("DEEPSEEK_API_KEY", "ds-env-5678")
	rows := fileCM.ProviderStatuses(Config{
		Models: []ModelEntry{{ID: "ds", Provider: "deepseek", Credential: "missing-ref"}},
	})
	var ds ProviderCredentialStatus
	for _, r := range rows {
		if r.Provider == "deepseek" {
			ds = r
			break
		}
	}
	if !ds.Configured || ds.Source != SourceEnv || ds.MaskedKey != "••••5678" || ds.Warning == "" {
		t.Fatalf("deepseek status = %+v, want env fallback with Warning preserved", ds)
	}

	// Nil receiver safety.
	var nilCM *CredentialManager
	if nilRows := nilCM.ProviderStatuses(Config{}); len(nilRows) == 0 {
		t.Fatal("expected built-in provider rows from nil CredentialManager")
	}
}

func TestSetAfterEmptyCredentialDocument(t *testing.T) {
	for _, raw := range []string{"null", "~", "---", "", "# comment\n"} {
		t.Run(raw, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".credentials.yaml")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if err := NewCredentialManager(path).Set("testkey", "example"); err != nil {
				t.Fatal(err)
			}
			if st := NewCredentialManager(path).Status("testkey"); !st.Configured || st.Source != SourceFile {
				t.Fatalf("not persisted: %+v", st)
			}
		})
	}
}
