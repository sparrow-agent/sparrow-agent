package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func diagnosticHome(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("SPARROW_HOME", t.TempDir())
	return config.DefaultPath()
}

func diagnostics(t *testing.T, want int, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	code := configCommand(t.Context(), args, &out, &out)
	if code != want || strings.Contains(out.String(), "PRIVATE") {
		t.Fatalf("%v returned %d: %s", args, code, out.String())
	}
	return out.String()
}

func TestConfigMaintenance(t *testing.T) {
	path := diagnosticHome(t)
	diagnostics(t, 1, "doctor")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("doctor modified disk")
	}
	diagnostics(t, 0, "init", "--model", "first")
	raw := "# retained\nmodel = \"first\"\nunknown = 7\napi_key = \"PRIVATE\"\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	diagnostics(t, 0, "init")
	diagnostics(t, 0, "init", "--model", "second")
	backups, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "config.toml.bak-*"))
	if len(backups) != 1 {
		t.Fatal(backups)
	}
	backup, err := os.ReadFile(backups[0])
	if err != nil || string(backup) != raw {
		t.Fatal("backup mismatch")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != strings.Replace(raw, "first", "second", 1) {
		t.Fatal("unexpected config changes")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		diagnostics(t, 1, "doctor")
		diagnostics(t, 0, "doctor", "--fix")
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0600 {
			t.Fatal(info.Mode())
		}
	}
	if err := os.WriteFile(path, []byte("api_key = PRIVATE\n"), 0600); err != nil {
		t.Fatal(err)
	}
	diagnostics(t, 1, "doctor", "--fix")
	diagnostics(t, 1, "init", "--model", "third")
	data, _ = os.ReadFile(path)
	if string(data) != "api_key = PRIVATE\n" {
		t.Fatal("malformed config overwritten")
	}
}

func TestProviderCommandsOfflineAndExplicitCheck(t *testing.T) {
	path := diagnosticHome(t)
	diagnostics(t, 0, "doctor", "--fix")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer PRIVATE" || r.URL.Path != "/v1/models" {
			t.Error("wrong route or key")
		}
		fmt.Fprintln(w, `{"data":[{"id":"foo"}]}`)
	}))
	defer srv.Close()
	raw := fmt.Sprintf("connection='test'\n[connections.test]\nbase_url='%s/v1'\nmodel='foo'\ncredential='chosen'\n", srv.URL)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.DefaultCredentialsPath(), []byte("chosen: PRIVATE\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for action, want := range map[string]string{"list": "test", "status": "credential_set=true", "models": "foo"} {
		if got := diagnostics(t, 0, "provider", action); !strings.Contains(got, want) {
			t.Fatal(got)
		}
	}
	diagnostics(t, 0, "doctor")
	diagnostics(t, 1, "provider", "status", "--connection", "unknown")
	if requests.Load() != 0 {
		t.Fatal("offline command contacted provider")
	}
	diagnostics(t, 0, "provider", "check", "--connection", "test")
	if requests.Load() != 1 {
		t.Fatal(requests.Load())
	}
	if err := os.WriteFile(path, []byte(raw+"[[models]]\nid='foo'\nmax_output_tokens=-1\nservice_tier='PRIVATE'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	diagnostics(t, 1, "doctor")
}

func TestExplicitProviderStatus(t *testing.T) {
	path := diagnosticHome(t)
	diagnostics(t, 0, "init")
	t.Setenv("DEEPSEEK_API_KEY", "")
	for _, tc := range []struct {
		name, config, model string
		credential          bool
	}{
		{"empty", "", "", false},
		{"unrelated model", "provider='deepseek'\nmodel='openrouter/free'", "", false},
		{"different provider", "provider='openai'\nmodel='other'\napi_key='PRIVATE'", "", false},
		{"matching provider", "provider='deepseek'\nmodel='local-default'\napi_key='PRIVATE'", "local-default", true},
		{"no default", "provider='deepseek'\napi_key='PRIVATE'", "", true},
		{"named default", "provider='deepseek'\nconnection='east'\nmodel='shared'\napi_key='PRIVATE'\n[connections.east]\nprovider='openai'", "", false},
		{"model gateway", "provider='deepseek'\nmodel='custom'\n[[models]]\nid='custom'\nbase_url='https://gateway.invalid'\ncredential='private'", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			got := diagnostics(t, 0, "provider", "status", "deepseek")
			if !strings.Contains(got, `provider="deepseek"`) || !strings.Contains(got, fmt.Sprintf("model=%q credential_set=%t", tc.model, tc.credential)) {
				t.Fatal(got)
			}
		})
	}
	diagnostics(t, 1, "provider", "status", "unknown")
	diagnostics(t, 2, "provider", "check", "openai", "--connection", "east")
	diagnostics(t, 2, "provider", "status", "")
	if help := diagnostics(t, 0, "provider", "status", "--help"); !strings.Contains(help, `model=""`) || !strings.Contains(help, "--connection") {
		t.Fatal(help)
	}
}

func TestProviderDiagnosticRoutes(t *testing.T) {
	path := diagnosticHome(t)
	diagnostics(t, 0, "init")
	gateway := func(key string) (string, *atomic.Int32) {
		var visits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			visits.Add(1)
			if r.Method != "GET" || r.URL.RequestURI() != "/v1/models" || r.Header.Get("Authorization") != "Bearer "+key {
				t.Error("unexpected catalog request or credential")
			}
			fmt.Fprintln(w, `{"data":[{"id":"shared"}]}`)
		}))
		t.Cleanup(srv.Close)
		return srv.URL + "/v1", &visits
	}
	builtin, first := gateway("PRIVATE-builtin")
	east, second := gateway("PRIVATE-east")
	t.Setenv("OPENAI_BASE_URL", builtin)
	t.Setenv("OPENAI_API_KEY", "PRIVATE-builtin")
	if err := os.WriteFile(config.DefaultCredentialsPath(), []byte("east-key: PRIVATE-east\n"), 0600); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`provider = "openai"
model = "east:shared"
[connections.east]
base_url = %q
credential = "east-key"
model = "shared"
`, east)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		args  []string
		named bool
	}{
		{"explicit provider", []string{"openai"}, false},
		{"explicit connection", []string{"--connection", "east"}, true},
		{"default", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := first.Load(), second.Load()
			run := func(action string) string {
				return diagnostics(t, 0, append([]string{"provider", action}, tc.args...)...)
			}
			status, models := run("status"), run("models")
			wantModel := `model=""`
			if tc.named {
				wantModel = `model="shared"`
			}
			if !strings.Contains(status, wantModel) || !strings.Contains(status, "credential_set=true") {
				t.Errorf("wrong selection: %s", status)
			}
			if tc.named {
				if strings.TrimSpace(models) != `"shared"` {
					t.Errorf("unexpected named models: %s", models)
				}
			} else if strings.Contains(models, `"shared"`) || strings.Count(models, "\n") != len(provider.PresetsByProvider("openai")) {
				t.Errorf("unexpected built-in models: %s", models)
			}
			if first.Load() != a || second.Load() != b {
				t.Fatal("offline action contacted gateway")
			}
			run("check")
			if tc.named {
				b++
			} else {
				a++
			}
			if first.Load() != a || second.Load() != b {
				t.Fatal("wrong catalog endpoint")
			}
		})
	}

	// A model-specific endpoint and key must not replace the matching
	// provider's own top-level settings, even if both speak OpenAI.
	raw = fmt.Sprintf(`provider = "openai"
model = "shared"
base_url = %q
api_key = "PRIVATE-builtin"
[[models]]
id = "shared"
base_url = %q
credential = "east-key"
`, builtin, east)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_BASE_URL", east)
	t.Setenv("OPENAI_API_KEY", "PRIVATE-wrong")
	a, b := first.Load(), second.Load()
	diagnostics(t, 0, "provider", "check", "openai")
	if first.Load() != a+1 || second.Load() != b {
		t.Fatal("model route overrode top-level provider")
	}
}

func TestDoctorValidatesToolProfile(t *testing.T) {
	path := diagnosticHome(t)
	diagnostics(t, 0, "init")
	if err := os.WriteFile(path, []byte("tool_profile = \"coding\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diagnostics(t, 0, "doctor")

	if err := os.WriteFile(path, []byte("tool_profile = \"bogus\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := diagnostics(t, 1, "doctor")
	if !strings.Contains(out, "tool_profile") {
		t.Fatalf("expected tool_profile diagnostic, got %q", out)
	}
}
