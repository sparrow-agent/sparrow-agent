package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

func writeLayerFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveHookLayersAndMergeOrder(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

	writeLayerFile(t, filepath.Join(home, "config.json"), `{"hooks":{"PreToolUse":[{"matcher":"bash","hooks":[{"command":"echo json"}]}]}}`)
	writeLayerFile(t, filepath.Join(home, "config.toml"), "[hooks]\n[[hooks.PreToolUse]]\nmatcher = \"bash\"\n[[hooks.PreToolUse.hooks]]\ntype = \"prompt\"\nprompt = \"toml rule\"\n")
	writeLayerFile(t, filepath.Join(project, ".sparrow", "config.json"), `{"hooks":{"PreToolUse":[{"matcher":"bash","hooks":[{"command":"echo project"}]}]}}`)

	untrusted, err := ResolveHookSet(project, false)
	if err != nil {
		t.Fatal(err)
	}
	got := untrusted.MatchHooks("PreToolUse", "bash", nil)
	if len(got) != 2 || got[0].Command != "echo json" || got[1].Prompt != "toml rule" {
		t.Fatalf("untrusted hooks order = %+v", got)
	}

	trusted, err := ResolveHookSet(project, true)
	if err != nil {
		t.Fatal(err)
	}
	got = trusted.MatchHooks("PreToolUse", "bash", nil)
	if len(got) != 3 || got[2].Command != "echo project" {
		t.Fatalf("trusted hooks order = %+v", got)
	}

	report := FormatHooksReport(project, false, "preToolUse")
	if strings.Contains(report, "echo project") || !strings.Contains(report, "from global config.json") || !strings.Contains(report, "from global config.toml") || !strings.Contains(report, "prompt (60s)") {
		t.Fatalf("untrusted /hooks report:\n%s", report)
	}
	report = FormatHooksReport(project, true, "toml")
	if strings.Contains(report, "echo json") || !strings.Contains(report, "toml rule") {
		t.Fatalf("filtered /hooks report:\n%s", report)
	}
	if got := FormatHooksReport(project, true, "no-such-text"); !strings.Contains(got, "No hooks match") {
		t.Fatalf("no-match report = %q", got)
	}
}

func TestHooksCommandDynamicTrust(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	writeLayerFile(t, filepath.Join(project, ".sparrow", "config.json"), `{"hooks":{"Stop":[{"hooks":[{"command":"echo project-stop"}]}]}}`)

	trusted := false
	reg := runtime.NewSlashRegistry()
	RegisterHooksCommand(reg, project, func() bool { return trusted })
	cmd, ok := reg.Lookup("hooks")
	if !ok || cmd.Action == nil || cmd.Source != runtime.SourceBuiltin {
		t.Fatalf("hooks builtin not registered: %+v %v", cmd, ok)
	}
	if out := cmd.Action(""); !strings.Contains(out, "No hooks configured") {
		t.Fatalf("untrusted output: %s", out)
	}
	trusted = true
	if out := cmd.Action(""); !strings.Contains(out, "project-stop") || !strings.Contains(out, "project config.json") {
		t.Fatalf("trusted output after /trust flip: %s", out)
	}
}
