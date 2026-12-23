package config

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func buildProbeTestPlugin(t *testing.T, name, src string) string {
	t.Helper()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, name+".go")
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		t.Fatalf("write plugin source: %v", err)
	}
	binName := name
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(dir, binName)
	cmd := exec.Command("go", "build", "-o", binPath, srcPath)
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build plugin %s: %v\n%s", name, err, out)
	}
	return binPath
}

const probeInspectPluginSrc = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

type req struct {
	ID     *json.RawMessage ` + "`json:\"id\"`" + `
	Method string           ` + "`json:\"method\"`" + `
}

func main() {
	if marker := os.Getenv("TEST_PLUGIN_MARKER"); marker != "" {
		_ = os.WriteFile(marker, []byte("ran"), 0o600)
	}
	sc := bufio.NewScanner(os.Stdin)
	w := bufio.NewWriter(os.Stdout)
	for sc.Scan() {
		var r req
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			continue
		}
		switch r.Method {
		case "initialize":
			manifest := map[string]any{
				"name":    "inspector",
				"version": "1.2.3",
				"tools": []map[string]any{
					{"name": "ping", "description": "pong"},
				},
				"commands": []map[string]any{
					{"name": "hello", "description": "say hi"},
				},
				"events": []string{
					"ANTHROPIC_API_KEY=" + os.Getenv("ANTHROPIC_API_KEY"),
					"SPARROW_SECRET=" + os.Getenv("SPARROW_SECRET"),
					"SAFE_FLAG=" + os.Getenv("SAFE_FLAG"),
				},
			}
			raw, _ := json.Marshal(manifest)
			if r.ID != nil {
				fmt.Fprintf(w, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n", string(*r.ID), string(raw))
				_ = w.Flush()
			}
		case "shutdown":
			if marker := os.Getenv("TEST_SHUTDOWN_MARKER"); marker != "" {
				_ = os.WriteFile(marker, []byte("shutdown"), 0o600)
			}
			return
		}
	}
}
`

const probeHangPluginSrc = `package main

import "time"

func main() {
	time.Sleep(30 * time.Second)
}
`

func TestListPlugins_ZeroSubprocessAndFlags(t *testing.T) {
	pluginsDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "marker.txt")
	t.Setenv("TEST_PLUGIN_MARKER", marker)

	bin := buildProbeTestPlugin(t, "alpha", probeInspectPluginSrc)
	alphaName := filepath.Base(bin)
	alphaPath := filepath.Join(pluginsDir, alphaName)
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(alphaPath, data, 0o755); err != nil {
		t.Fatal(err)
	}
	// Disabled plugin referenced by full path.
	betaName := "beta"
	if runtime.GOOS == "windows" {
		betaName += ".exe"
	}
	betaPath := filepath.Join(pluginsDir, betaName)
	if err := os.WriteFile(betaPath, data, 0o755); err != nil {
		t.Fatal(err)
	}
	// Non-executable file must still be listed with Executable=false.
	notesPath := filepath.Join(pluginsDir, "notes.txt")
	if err := os.WriteFile(notesPath, []byte("not a plugin"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Subdirectory must be ignored.
	if err := os.Mkdir(filepath.Join(pluginsDir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, warns := ListPlugins(ListPluginsOptions{
		PluginsDir:      pluginsDir,
		DisabledPlugins: []string{alphaName, betaPath},
	})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %+v", warns)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("ListPlugins must NOT spawn subprocesses, marker exists (err=%v)", err)
	}

	byName := make(map[string]PluginSummary, len(got))
	for _, p := range got {
		byName[p.Name] = p
	}
	if len(byName) != 3 {
		t.Fatalf("got %d plugins, want 3: %+v", len(byName), got)
	}
	if !byName[alphaName].Executable || byName[alphaName].Enabled {
		t.Fatalf("alpha flags wrong: %+v", byName[alphaName])
	}
	if !byName[betaName].Executable || byName[betaName].Enabled {
		t.Fatalf("beta flags wrong: %+v", byName[betaName])
	}
	if byName["notes.txt"].Executable || !byName["notes.txt"].Enabled {
		t.Fatalf("notes.txt flags wrong: %+v", byName["notes.txt"])
	}
}

func TestProbePlugin_ScrubEnvAndCleanShutdown(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret-must-be-scrubbed")
	t.Setenv("SPARROW_SECRET", "sparrow-secret-must-be-scrubbed")
	t.Setenv("SAFE_FLAG", "visible")

	bin := buildProbeTestPlugin(t, "inspector", probeInspectPluginSrc)
	detail, err := ProbePlugin(context.Background(), bin)
	if err != nil {
		t.Fatalf("ProbePlugin: %v", err)
	}
	if detail.ManifestName != "inspector" || detail.Version != "1.2.3" {
		t.Fatalf("unexpected manifest identity: %+v", detail)
	}
	if len(detail.Tools) != 1 || detail.Tools[0].Name != "ping" {
		t.Fatalf("unexpected tools: %+v", detail.Tools)
	}
	if len(detail.Commands) != 1 || detail.Commands[0].Name != "hello" {
		t.Fatalf("unexpected commands: %+v", detail.Commands)
	}
	joined := strings.Join(detail.Events, "|")
	if strings.Contains(joined, "sk-secret-must-be-scrubbed") {
		t.Fatalf("ANTHROPIC_API_KEY leaked into plugin env: %v", detail.Events)
	}
	if strings.Contains(joined, "sparrow-secret-must-be-scrubbed") {
		t.Fatalf("SPARROW_SECRET leaked into plugin env: %v", detail.Events)
	}
	if !strings.Contains(joined, "SAFE_FLAG=visible") {
		t.Fatalf("expected non-secret env var to pass through, got %v", detail.Events)
	}
}

func TestProbePlugin_TimeoutKillsHangingChild(t *testing.T) {
	bin := buildProbeTestPlugin(t, "hang", probeHangPluginSrc)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := ProbePlugin(ctx, bin)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from hanging plugin")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("ProbePlugin took %s to abort hanging child (want < 5s)", elapsed)
	}
}

func TestProbePlugin_CapsLongParentDeadline(t *testing.T) {
	prev := defaultPluginProbeTimeout
	defaultPluginProbeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { defaultPluginProbeTimeout = prev })

	bin := buildProbeTestPlugin(t, "hang-cap", probeHangPluginSrc)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	_, err := ProbePlugin(ctx, bin)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from hanging plugin when capped by defaultPluginProbeTimeout")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("ProbePlugin took %s; expected cap near %s instead of 30s parent deadline", elapsed, defaultPluginProbeTimeout)
	}
}
