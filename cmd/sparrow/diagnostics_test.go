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
