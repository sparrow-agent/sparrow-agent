package main

// Tests for the thin CLI entry point: the dispatch seam (options+writers →
// exit code), the config.toml overlay (applyFileConfig precedence), and the
// settings-tier prompts pass-through. These exercise the branching without
// spawning a provider or re-parsing the global flag set.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
)

// --- help output ---

// TestWriteUsageListsSubcommands guards the top-level help contract: the
// positional subcommands are dispatched before pflag parsing, so they must be
// advertised in --help explicitly alongside the flag block.
func TestWriteUsageListsSubcommands(t *testing.T) {
	var buf bytes.Buffer
	writeUsage(&buf, "spw", func() { fmt.Fprintln(&buf, "  -p, --print string  prompt") })
	out := buf.String()
	for _, want := range []string{
		"Usage of spw:",
		"spw [flags]",
		"spw <command> [args]",
		"Commands:",
		"install <pkg>...",
		"install packages from npm: sources",
		"list installed packages",
		"uninstall <pkg>...",
		"uninstall installed packages",
		"update",
		"self-update the sparrow binary to the latest GitHub release",
		"update <pkg>...",
		"update installed packages to their latest versions",
		"session export <session-id>",
		"export a session as md, json, or html",
		"session list",
		"list stored interactive sessions",
		"subagents [--json] [--all]",
		"show sub-agent snapshots",
		"workspace apply <bundle.json>",
		"verify",
		"behavior diff",
		"Flags:",
		"-p, --print string",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage output missing %q:\n%s", want, out)
		}
	}
}

// --- dispatch seam ---

// TestDispatchListSessionsEmpty verifies --list-sessions is a standalone action
// that succeeds (exit 0) and prints the empty-store message, using an isolated
// SPARROW_HOME so it never touches the real session store.
func TestDispatchListSessionsEmpty(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	code := dispatch(context.Background(), cliOptions{listSessions: true}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (errOut=%q)", code, errOut.String())
	}
	if !strings.Contains(out.String(), "no sessions") {
		t.Errorf("out = %q, want the empty-store message", out.String())
	}
}

// TestDispatchContinueNoSessions verifies --continue with an empty store is an
// error (exit 1) that says there is nothing to continue, rather than starting a
// blank REPL.
func TestDispatchContinueNoSessions(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	// Ensure a non-terminal path is not taken before the continue guard: continue
	// resolves the id first and errors when the store is empty.
	var out, errOut bytes.Buffer
	code := dispatch(context.Background(), cliOptions{continueLast: true}, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (errOut=%q)", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "no sessions to continue") {
		t.Errorf("errOut = %q, want the no-sessions-to-continue message", errOut.String())
	}
}

// TestDispatchNoPromptNonTerminal verifies the CI/pipe guard: no prompt, no
// resume, and a non-terminal stdout is a usage error (exit 2) with a diagnostic
// on errOut — reachable now that dispatch takes its writers as parameters.
func TestDispatchNoPromptNonTerminal(t *testing.T) {
	var out, errOut bytes.Buffer
	code := dispatch(context.Background(), cliOptions{}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "no prompt") {
		t.Errorf("errOut = %q, want it to mention the missing prompt", errOut.String())
	}
}

// TestDispatchBadOutputFormat verifies an unknown --output-format is rejected
// (exit 2) before any provider work, naming the offending value.
func TestDispatchBadOutputFormat(t *testing.T) {
	var out, errOut bytes.Buffer
	code := dispatch(context.Background(), cliOptions{prompt: "hi", outputFmt: "yaml"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "yaml") {
		t.Errorf("errOut = %q, want it to name the bad format", errOut.String())
	}
}

// TestDispatchTUIGating verifies the pure entry-gating predicate shouldUseTUI
// (US-001, SPEC 4.2/5.2) that dispatch uses to choose the full-screen TUI vs the
// line-based REPL on the no-prompt path. The decision is tested directly so it
// needs no real TTY and never spawns Bubble Tea: TUI only when stdout is a TTY
// and --no-tui is unset; --no-tui or a non-terminal stdout always forces REPL.
func TestDispatchTUIGating(t *testing.T) {
	tests := []struct {
		name  string
		opts  cliOptions
		isTTY bool
		want  bool
	}{
		{name: "TTY and no flag uses TUI", opts: cliOptions{}, isTTY: true, want: true},
		{name: "--no-tui forces REPL on a TTY", opts: cliOptions{noTUI: true}, isTTY: true, want: false},
		{name: "non-TTY never uses TUI", opts: cliOptions{}, isTTY: false, want: false},
		{name: "non-TTY with --no-tui stays REPL", opts: cliOptions{noTUI: true}, isTTY: false, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldUseTUI(tt.opts, tt.isTTY); got != tt.want {
				t.Errorf("shouldUseTUI(%+v, %v) = %v, want %v", tt.opts, tt.isTTY, got, tt.want)
			}
		})
	}
}

// TestCwdChdirRootsEnv verifies the guarantee --cwd relies on: after the
// process working directory is switched (what the --cwd flag does via os.Chdir),
// run.SetupEnv roots the run — and thus the built-in file tools — at that
// directory. This is the contract that lets sparrow be pointed at an arbitrary
// project root as an SDK backend. It exercises the downstream effect rather than
// re-parsing flags, since the chdir itself lives in main().
func TestCwdChdirRootsEnv(t *testing.T) {
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	// macOS temp dirs are symlinks (/tmp → /private/tmp); os.Getwd resolves them,
	// so compare against the resolved form.
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	env, err := run.SetupEnv("openrouter/free", "", "", "", "", true /*noTools*/, true /*noSkills*/, "", nil, false /*memEnabled*/, run.ToolPolicy{}, "")
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	if env.Cwd != want {
		t.Errorf("env.Cwd = %q, want %q (the chdir'd directory)", env.Cwd, want)
	}
}

// TestUpdateIsSelfUpdate verifies the US-003 `sparrow update` routing classifier:
// no positional package name (including flags-only invocations like
// `sparrow update --check`) routes to binary self-update (true); any positional
// package name routes to pkgmgr package-update (false). Tested directly so the
// dispatch split needs no argv parsing or spawning either update path.
func TestUpdateIsSelfUpdate(t *testing.T) {
	tests := []struct {
		name string
		rest []string
		want bool
	}{
		{name: "no args is self-update", rest: nil, want: true},
		{name: "empty slice is self-update", rest: []string{}, want: true},
		{name: "flags-only is self-update", rest: []string{"--check"}, want: true},
		{name: "multiple flags is self-update", rest: []string{"--check", "-v"}, want: true},
		{name: "single package name is package-update", rest: []string{"pi-mcp-adapter"}, want: false},
		{name: "multiple package names is package-update", rest: []string{"a", "b"}, want: false},
		{name: "flag then package name is package-update", rest: []string{"--check", "pkg"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := updateIsSelfUpdate(tt.rest); got != tt.want {
				t.Errorf("updateIsSelfUpdate(%v) = %v, want %v", tt.rest, got, tt.want)
			}
		})
	}
}

func TestHasHelpFlagAndWriteUpdateUsage(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{args: nil, want: false},
		{args: []string{"-h"}, want: true},
		{args: []string{"--help"}, want: true},
		{args: []string{"pkg", "-h"}, want: true},
		{args: []string{"--", "-h"}, want: false},
		{args: []string{"pi-mcp-adapter"}, want: false},
	}
	for _, tt := range tests {
		if got := hasHelpFlag(tt.args); got != tt.want {
			t.Errorf("hasHelpFlag(%v) = %v, want %v", tt.args, got, tt.want)
		}
	}

	var buf bytes.Buffer
	writeUpdateUsage(&buf, "sparrow")
	out := buf.String()
	for _, want := range []string{
		"sparrow update",
		"self-update the sparrow binary",
		"sparrow update <pkg>...",
		"update installed packages",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("update usage missing %q:\n%s", want, out)
		}
	}
}

// --- config.toml overlay ---

// changedSet turns a set of flag names into a lookup func for applyFileConfig.
func changedSet(names ...string) func(string) bool {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return func(name string) bool { return set[name] }
}

func TestApplyFileConfig_FillsUnsetFlags(t *testing.T) {
	opts := cliOptions{model: "openrouter/free", outputFmt: "text"}
	cfg := config.FileConfig{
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
	applyFileConfig(&opts, cfg, changedSet())

	if opts.model != "claude-opus-4-8" {
		t.Errorf("model = %q, want claude-opus-4-8", opts.model)
	}
	if opts.baseURL != "https://example.com" {
		t.Errorf("baseURL = %q", opts.baseURL)
	}
	if opts.apiKey != "sk-test" {
		t.Errorf("apiKey = %q", opts.apiKey)
	}
	if opts.protocol != "anthropic" {
		t.Errorf("protocol = %q", opts.protocol)
	}
	if opts.provider != "deepseek" {
		t.Errorf("provider = %q", opts.provider)
	}
	if opts.thinkingLevel != "" || opts.defaultThinkingLevel != "high" {
		t.Errorf("thinkingLevel = %q", opts.thinkingLevel)
	}
	if opts.outputFmt != "stream-json" {
		t.Errorf("outputFmt = %q", opts.outputFmt)
	}
	if !opts.noTools || !opts.noSkills || !opts.approve {
		t.Errorf("bool flags not applied: %+v", opts)
	}
	if opts.systemPrompt != "be terse" {
		t.Errorf("systemPrompt = %q", opts.systemPrompt)
	}
}

func TestApplyFileConfig_CLIWins(t *testing.T) {
	opts := cliOptions{model: "cli-model", outputFmt: "text"}
	cfg := config.FileConfig{Model: "config-model", OutputFormat: "stream-json"}
	// --model was set on the command line; --output-format was not.
	applyFileConfig(&opts, cfg, changedSet("model"))

	if opts.model != "cli-model" {
		t.Errorf("CLI model should win, got %q", opts.model)
	}
	if opts.outputFmt != "stream-json" {
		t.Errorf("unset output-format should take config value, got %q", opts.outputFmt)
	}
}

func TestApplyFileConfig_EmptyConfigNoChange(t *testing.T) {
	opts := cliOptions{model: "openrouter/free", outputFmt: "text"}
	applyFileConfig(&opts, config.FileConfig{}, changedSet())
	if opts.model != "openrouter/free" || opts.outputFmt != "text" {
		t.Fatalf("empty config should not change opts, got %+v", opts)
	}
	if opts.baseURL != "" || opts.provider != "" || opts.noTools {
		t.Fatalf("empty config should leave unset fields empty, got %+v", opts)
	}
}

func TestApplyFileConfigPrompts(t *testing.T) {
	var opts cliOptions
	cfg := config.FileConfig{Prompts: []string{"./my-prompts", "/abs/x.md"}}
	applyFileConfig(&opts, cfg, func(string) bool { return false })
	if len(opts.configPrompts) != 2 || opts.configPrompts[0] != "./my-prompts" || opts.configPrompts[1] != "/abs/x.md" {
		t.Errorf("opts.configPrompts = %v, want [./my-prompts /abs/x.md]", opts.configPrompts)
	}
}

func TestApplyFileConfig_RecapIdleSeconds(t *testing.T) {
	opts := cliOptions{}
	applyFileConfig(&opts, config.FileConfig{}, changedSet())
	if want := config.DefaultRecapIdleSeconds * time.Second; opts.autoRecapIdle != want {
		t.Fatalf("absent [recap] idle = %v, want %v", opts.autoRecapIdle, want)
	}
	secs := 45
	applyFileConfig(&opts, config.FileConfig{Recap: config.RecapConfig{IdleSeconds: &secs}}, changedSet())
	if opts.autoRecapIdle != 45*time.Second {
		t.Fatalf("[recap] idle_seconds = 45 resolved to %v, want 45s", opts.autoRecapIdle)
	}
	if !opts.autoRecap {
		t.Fatal("idle_seconds alone must leave auto recap enabled")
	}
}

// The tool boundary follows CLI > file > default like the other scalar flags,
// rather than the additive treatment `prompts` gets: merging would prevent a CLI
// flag from widening a boundary the config file narrowed.
func TestApplyFileConfigToolPolicy(t *testing.T) {
	t.Run("fills unset flags", func(t *testing.T) {
		var opts cliOptions
		cfg := config.FileConfig{
			AllowedTools:    []string{"read", "grep"},
			DisallowedTools: []string{"bash"},
		}
		applyFileConfig(&opts, cfg, changedSet())
		if len(opts.allowedTools) != 2 || opts.allowedTools[0] != "read" {
			t.Errorf("allowedTools = %v, want [read grep]", opts.allowedTools)
		}
		if len(opts.disallowedTools) != 1 || opts.disallowedTools[0] != "bash" {
			t.Errorf("disallowedTools = %v, want [bash]", opts.disallowedTools)
		}
	})

	t.Run("CLI replaces file value wholesale", func(t *testing.T) {
		opts := cliOptions{allowedTools: []string{"bash"}}
		cfg := config.FileConfig{AllowedTools: []string{"read"}, DisallowedTools: []string{"write"}}
		applyFileConfig(&opts, cfg, changedSet("allowed-tools"))
		if len(opts.allowedTools) != 1 || opts.allowedTools[0] != "bash" {
			t.Errorf("CLI --allowed-tools must win outright, got %v", opts.allowedTools)
		}
		if len(opts.disallowedTools) != 1 || opts.disallowedTools[0] != "write" {
			t.Errorf("unset --disallowed-tools should take the config value, got %v", opts.disallowedTools)
		}
	})

	t.Run("absent config leaves the boundary open", func(t *testing.T) {
		var opts cliOptions
		applyFileConfig(&opts, config.FileConfig{}, changedSet())
		if opts.allowedTools != nil || opts.disallowedTools != nil || opts.toolProfile != "" {
			t.Errorf("empty config must not constrain tools, got %q / %v / %v", opts.toolProfile, opts.allowedTools, opts.disallowedTools)
		}
	})

	t.Run("tool_profile config and CLI precedence", func(t *testing.T) {
		var opts cliOptions
		cfg := config.FileConfig{ToolProfile: "coding", AllowedTools: []string{"read"}}
		applyFileConfig(&opts, cfg, changedSet())
		if opts.toolProfile != "coding" || len(opts.allowedTools) != 1 {
			t.Fatalf("expected file tool_profile and allowed_tools, got %q / %v", opts.toolProfile, opts.allowedTools)
		}
		// CLI --tool-profile overrides file allowed_tools.
		opts = cliOptions{toolProfile: "bash-only"}
		applyFileConfig(&opts, cfg, changedSet("tool-profile"))
		if opts.toolProfile != "bash-only" || len(opts.allowedTools) != 0 {
			t.Fatalf("CLI --tool-profile must override file allowed_tools, got %q / %v", opts.toolProfile, opts.allowedTools)
		}
		pol, err := resolveEffectiveToolPolicy(opts)
		if err != nil || strings.Join(pol.Allow, ",") != "bash" {
			t.Fatalf("effective policy = %+v, err=%v; want allow=[bash]", pol, err)
		}
		// CLI --allowed-tools overrides profile allowlist; disallowed_tools still applies.
		opts.allowedTools = []string{"read", "bash"}
		opts.disallowedTools = []string{"bash"}
		pol, err = resolveEffectiveToolPolicy(opts)
		if err != nil || strings.Join(pol.Allow, ",") != "read,bash" || strings.Join(pol.Deny, ",") != "bash" {
			t.Fatalf("effective policy = %+v, err=%v", pol, err)
		}
		// Invalid profile fails cleanly.
		if _, err := resolveEffectiveToolPolicy(cliOptions{toolProfile: "nope"}); err == nil {
			t.Fatal("expected error for invalid tool profile")
		}
	})
}

// setupExitCode maps a bad tool policy to the usage exit code (2) and everything
// else to a runtime failure (1), so a typo is distinguishable from e.g. a
// provider-resolution error.
func TestSetupExitCode(t *testing.T) {
	if got := setupExitCode(&run.ToolPolicyError{UnknownAllowed: []string{"raed"}}); got != 2 {
		t.Errorf("setupExitCode(ToolPolicyError) = %d, want 2 (usage error)", got)
	}
	if got := setupExitCode(&run.ToolProfileError{Profile: "nope", Valid: run.ValidToolProfiles()}); got != 2 {
		t.Errorf("setupExitCode(ToolProfileError) = %d, want 2 (usage error)", got)
	}
	if got := setupExitCode(errors.New("provider boom")); got != 1 {
		t.Errorf("setupExitCode(generic) = %d, want 1", got)
	}
	if got := setupExitCode(fmt.Errorf("wrapped: %w", &run.ToolPolicyError{})); got != 2 {
		t.Errorf("setupExitCode must unwrap, got %d, want 2", got)
	}
}

// applyFileConfig always resolves the [memory]/[checkpoint]/[compaction] tables
// into opts.memory, applying defaults when they are absent.
func TestApplyFileConfig_MemoryDefaults(t *testing.T) {
	var opts cliOptions
	applyFileConfig(&opts, config.FileConfig{}, changedSet())
	if !opts.memory.Memory.Enabled || !opts.memory.Memory.ReconcileOnSearch {
		t.Errorf("memory defaults not applied: %+v", opts.memory.Memory)
	}
	if opts.memory.Memory.SearchScoreFloor != 0.15 {
		t.Errorf("search_score_floor default = %v, want 0.15", opts.memory.Memory.SearchScoreFloor)
	}
	if len(opts.memory.CheckpointThresholds) != 3 {
		t.Errorf("checkpoint thresholds default = %v, want 3 entries", opts.memory.CheckpointThresholds)
	}
	if opts.memory.MaxContext.IsSet() {
		t.Errorf("max_context should be unset by default")
	}
}

// A configured [memory]/[compaction] set overlays into opts.memory.
func TestApplyFileConfig_MemoryOverride(t *testing.T) {
	var opts cliOptions
	enabled := false
	cfg := config.FileConfig{
		Memory:     config.MemoryConfig{Enabled: &enabled},
		Compaction: config.CompactionConfig{MaxContext: config.IntOrString{Set: true, Str: "50%"}},
	}
	applyFileConfig(&opts, cfg, changedSet())
	if opts.memory.Memory.Enabled {
		t.Errorf("memory.enabled=false should overlay, got true")
	}
	if got := opts.memory.MaxContext.Resolve(200000); got != 100000 {
		t.Errorf("max_context 50%% of 200000 = %d, want 100000", got)
	}
}

func TestApplyFileConfig_ModelsDefaultFallback(t *testing.T) {
	opts := cliOptions{model: "openrouter/free", outputFmt: "text"}
	cfg := config.FileConfig{
		Models: []config.ModelConfig{
			{ID: "glm-5.4", Label: "GLM 5.4"},
			{ID: "my-gw", BaseURL: "https://gw.example/v1", Protocol: "openai"},
		},
	}
	applyFileConfig(&opts, cfg, changedSet())
	if opts.model != "glm-5.4" {
		t.Fatalf("default model fallback = %q, want glm-5.4 (first [[models]] entry)", opts.model)
	}
	if len(opts.models) != 2 {
		t.Fatalf("opts.models len = %d, want 2", len(opts.models))
	}

	// Explicit top-level model wins over [[models]][0].
	opts2 := cliOptions{model: "openrouter/free"}
	cfg2 := config.FileConfig{
		Model:  "deepseek-flash",
		Models: cfg.Models,
	}
	applyFileConfig(&opts2, cfg2, changedSet())
	if opts2.model != "deepseek-flash" {
		t.Fatalf("explicit top-level model = %q, want deepseek-flash", opts2.model)
	}

	// CLI --model wins over both.
	opts3 := cliOptions{model: "cli-model"}
	applyFileConfig(&opts3, cfg2, changedSet("model"))
	if opts3.model != "cli-model" {
		t.Fatalf("CLI model = %q, want cli-model", opts3.model)
	}
}

func TestApplySelectedModelConfigAndCredentials(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	credPath := filepath.Join(home, ".credentials.yaml")
	if err := os.WriteFile(credPath, []byte("top-ref: sk-top\ngw-ref: sk-gw\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.FileConfig{
		BaseURL:    "https://top-gateway.example/v1",
		Protocol:   "openai",
		Credential: "top-ref",
		Models: []config.ModelConfig{
			{ID: "glm-5.4"},
			{ID: "deepseek-flash", Provider: "deepseek"},
			{ID: "gw-only-id"},
			{ID: "gw-explicit", BaseURL: "https://custom.example/v1", Protocol: "anthropic", Credential: "gw-ref"},
		},
	}

	t.Run("built-in model ignores unrelated top-level base_url and protocol", func(t *testing.T) {
		opts := cliOptions{model: "openrouter/free"}
		applyFileConfig(&opts, cfg, changedSet())
		applySelectedModelConfig(&opts, changedSet(), os.Getenv)
		if opts.model != "glm-5.4" {
			t.Fatalf("model = %q, want glm-5.4", opts.model)
		}
		if opts.baseURL != "" || opts.protocol != "" {
			t.Fatalf("built-in model inherited top-level gateway: baseURL=%q protocol=%q", opts.baseURL, opts.protocol)
		}
		if opts.defaultBaseURL != "https://top-gateway.example/v1" || opts.defaultProtocol != "openai" {
			t.Fatalf("defaultBaseURL/defaultProtocol lost: %q / %q", opts.defaultBaseURL, opts.defaultProtocol)
		}
	})

	t.Run("explicit provider entry ignores unrelated top-level protocol", func(t *testing.T) {
		opts := cliOptions{model: "deepseek-flash"}
		applyFileConfig(&opts, cfg, changedSet("model"))
		applySelectedModelConfig(&opts, changedSet("model"), os.Getenv)
		if opts.provider != "deepseek" || opts.baseURL != "" || opts.protocol != "" {
			t.Fatalf("got provider=%q baseURL=%q protocol=%q, want deepseek / empty / empty", opts.provider, opts.baseURL, opts.protocol)
		}
	})

	t.Run("unknown custom model falls back to top-level base_url and protocol", func(t *testing.T) {
		opts := cliOptions{model: "gw-only-id"}
		applyFileConfig(&opts, cfg, changedSet("model"))
		applySelectedModelConfig(&opts, changedSet("model"), os.Getenv)
		if opts.baseURL != "https://top-gateway.example/v1" || opts.protocol != "openai" {
			t.Fatalf("got baseURL=%q protocol=%q, want top-level fallback", opts.baseURL, opts.protocol)
		}
	})

	t.Run("entry credential overrides top-level credential", func(t *testing.T) {
		opts := cliOptions{model: "gw-explicit"}
		applyFileConfig(&opts, cfg, changedSet("model"))
		applySelectedModelConfig(&opts, changedSet("model"), os.Getenv)
		var errBuf bytes.Buffer
		resolveStartupCredentials(&opts, changedSet("model"), &errBuf)
		if errBuf.Len() > 0 {
			t.Fatalf("unexpected stderr: %s", errBuf.String())
		}
		if opts.apiKey != "sk-gw" || opts.activeCredential != "gw-ref" {
			t.Fatalf("apiKey=%q activeCredential=%q, want sk-gw / gw-ref", opts.apiKey, opts.activeCredential)
		}
	})

	t.Run("CLI --api-key wins over entry credential", func(t *testing.T) {
		opts := cliOptions{model: "gw-explicit", apiKey: "sk-cli"}
		applyFileConfig(&opts, cfg, changedSet("model", "api-key"))
		applySelectedModelConfig(&opts, changedSet("model", "api-key"), os.Getenv)
		var errBuf bytes.Buffer
		resolveStartupCredentials(&opts, changedSet("model", "api-key"), &errBuf)
		if opts.apiKey != "sk-cli" || opts.activeCredential != "" {
			t.Fatalf("apiKey=%q activeCredential=%q, want sk-cli / empty", opts.apiKey, opts.activeCredential)
		}
	})

	t.Run("CLI --base-url and --protocol win over [[models]] entry", func(t *testing.T) {
		opts := cliOptions{model: "gw-explicit", baseURL: "https://cli.example/v1", protocol: "openai"}
		changed := changedSet("model", "base-url", "protocol")
		applyFileConfig(&opts, cfg, changed)
		applySelectedModelConfig(&opts, changed, os.Getenv)
		if opts.baseURL != "https://cli.example/v1" || opts.protocol != "openai" {
			t.Fatalf("CLI flags should win, got baseURL=%q protocol=%q", opts.baseURL, opts.protocol)
		}
	})

	t.Run("missing entry credential never falls back to top-level api_key or credential", func(t *testing.T) {
		cfgWithBroken := config.FileConfig{
			APIKey:     "sk-top-secret",
			Credential: "top-ref",
			Models: []config.ModelConfig{
				{ID: "gw-broken", BaseURL: "https://custom.example/v1", Protocol: "openai", Credential: "missing-ref"},
			},
		}
		opts := cliOptions{model: "gw-broken"}
		applyFileConfig(&opts, cfgWithBroken, changedSet("model"))
		applySelectedModelConfig(&opts, changedSet("model"), os.Getenv)
		var errBuf bytes.Buffer
		resolveStartupCredentials(&opts, changedSet("model"), &errBuf)
		if !strings.Contains(errBuf.String(), "missing-ref") {
			t.Fatalf("expected warning mentioning missing-ref, got %q", errBuf.String())
		}
		if opts.apiKey != "" || opts.credentialRef != "" || opts.activeCredential != "" {
			t.Fatalf("must not leak top-level key when entry credential fails: apiKey=%q credRef=%q activeCred=%q",
				opts.apiKey, opts.credentialRef, opts.activeCredential)
		}
	})

	t.Run("bare provider entry sets entryScoped even before ResolvedModelID rewrites opts.model", func(t *testing.T) {
		cfgBare := config.FileConfig{
			Models: []config.ModelConfig{
				{ID: "zai", BaseURL: "https://proxy.example/v4"},
			},
		}
		opts := cliOptions{model: "openrouter/free"}
		applyFileConfig(&opts, cfgBare, changedSet())
		applySelectedModelConfig(&opts, changedSet(), os.Getenv)
		if !opts.entryScoped || opts.baseURL != "https://proxy.example/v4" {
			t.Fatalf("entryScoped=%v baseURL=%q, want true / https://proxy.example/v4", opts.entryScoped, opts.baseURL)
		}
	})
}

func TestParseCLIContextWindowAndResolution(t *testing.T) {
	opts := cliOptions{contextWindowRaw: "1M"}
	if err := parseCLIContextWindow(&opts); err != nil {
		t.Fatalf("parseCLIContextWindow(1M): %v", err)
	}
	if opts.contextWindowOverride != 1_000_000 {
		t.Fatalf("contextWindowOverride = %d, want 1000000", opts.contextWindowOverride)
	}

	bad := cliOptions{contextWindowRaw: "50%"}
	if err := parseCLIContextWindow(&bad); err == nil {
		t.Fatal("parseCLIContextWindow(50%%) should fail")
	}

	cfg := config.FileConfig{
		ContextWindow: config.IntOrString{Set: true, Str: "512K"},
		Models: []config.ModelConfig{
			{ID: "my-custom", ContextWindow: config.IntOrString{Set: true, IsInt: true, Int: 300_000}},
			{ID: "deepseek-flash", Provider: "deepseek"},
		},
	}

	// CLI override > [[models]] > preset > top-level > 128K.
	o := cliOptions{model: "my-custom", contextWindowRaw: "200K"}
	if err := parseCLIContextWindow(&o); err != nil {
		t.Fatal(err)
	}
	applyFileConfig(&o, cfg, changedSet("model"))
	applySelectedModelConfig(&o, changedSet("model"), os.Getenv)
	if got := cli.ResolveContextWindow(o.contextWindowOverride, o.entryContextWindow, "openai", o.model, o.defaultContextWindow); got != 200_000 {
		t.Errorf("CLI override = %d, want 200000", got)
	}

	// Without CLI override, [[models]] wins.
	o2 := cliOptions{model: "my-custom"}
	applyFileConfig(&o2, cfg, changedSet("model"))
	applySelectedModelConfig(&o2, changedSet("model"), os.Getenv)
	if got := cli.ResolveContextWindow(o2.contextWindowOverride, o2.entryContextWindow, "openai", o2.model, o2.defaultContextWindow); got != 300_000 {
		t.Errorf("entry window = %d, want 300000", got)
	}

	// Built-in preset wins over top-level 512K.
	o3 := cliOptions{model: "deepseek-flash"}
	applyFileConfig(&o3, cfg, changedSet("model"))
	applySelectedModelConfig(&o3, changedSet("model"), os.Getenv)
	if got := cli.ResolveContextWindow(o3.contextWindowOverride, o3.entryContextWindow, "deepseek", o3.model, o3.defaultContextWindow); got != 128_000 {
		t.Errorf("preset window = %d, want 128000", got)
	}

	// Unknown model falls back to top-level 512K.
	o4 := cliOptions{model: "unlisted-custom"}
	applyFileConfig(&o4, cfg, changedSet("model"))
	applySelectedModelConfig(&o4, changedSet("model"), os.Getenv)
	if got := cli.ResolveContextWindow(o4.contextWindowOverride, o4.entryContextWindow, "openai", o4.model, o4.defaultContextWindow); got != 512_000 {
		t.Errorf("top-level fallback = %d, want 512000", got)
	}
}

func TestWarnInvalidContextConfig(t *testing.T) {
	cfg := config.FileConfig{
		ContextWindow: config.IntOrString{Set: true, Str: "50%"},
		Compaction:    config.CompactionConfig{MaxContext: config.IntOrString{Set: true, Str: "bogus"}},
		Models: []config.ModelConfig{
			{ID: "bad-model", ContextWindow: config.IntOrString{Set: true, IsInt: true, Int: -1}},
			{ID: "bad-think", ThinkingLevel: "ultra"},
		},
	}
	var buf bytes.Buffer
	warnInvalidContextConfig(cfg, &buf)
	out := buf.String()
	for _, want := range []string{"ignoring top-level context_window", "bad-model", "bad-think", "ignoring thinking_level", "ignoring compaction.max_context"} {
		if !strings.Contains(out, want) {
			t.Errorf("warnings missing %q:\n%s", want, out)
		}
	}
	if warns := collectContextConfigWarnings(cfg); len(warns) != 4 {
		t.Errorf("collectContextConfigWarnings len = %d, want 4 (%v)", len(warns), warns)
	}
}

func TestPerModelThinkingLevelPrecedence(t *testing.T) {
	cfg := config.FileConfig{
		ThinkingLevel: " low ",
		Models: []config.ModelConfig{
			{ID: "k3.2-flash", Provider: "kimi-coding", ThinkingLevel: "high"},
			{ID: "plain-model", Provider: "kimi-coding"},
			{ID: "invalid-think", Provider: "kimi-coding", ThinkingLevel: "ultra"},
		},
	}

	// CLI flag wins over [[models]].thinking_level and top-level thinking_level.
	o := cliOptions{model: "k3.2-flash", thinkingLevel: "xhigh"}
	applyFileConfig(&o, cfg, changedSet("model", "thinking-level"))
	applySelectedModelConfig(&o, changedSet("model", "thinking-level"), os.Getenv)
	if o.thinkingLevel != "xhigh" || o.thinkingLevelOverride != "xhigh" || o.defaultThinkingLevel != "low" {
		t.Errorf("CLI override = (%q, override=%q, default=%q), want (xhigh, xhigh, low)", o.thinkingLevel, o.thinkingLevelOverride, o.defaultThinkingLevel)
	}

	// Without CLI flag, [[models]].thinking_level wins while default preserves top-level.
	o2 := cliOptions{model: "k3.2-flash"}
	applyFileConfig(&o2, cfg, changedSet("model"))
	applySelectedModelConfig(&o2, changedSet("model"), os.Getenv)
	if o2.thinkingLevel != "high" || o2.thinkingLevelOverride != "" || o2.defaultThinkingLevel != "low" {
		t.Errorf("entry override = (%q, override=%q, default=%q), want (high, \"\", low)", o2.thinkingLevel, o2.thinkingLevelOverride, o2.defaultThinkingLevel)
	}

	// Model without thinking_level falls back to top-level thinking_level.
	o3 := cliOptions{model: "plain-model"}
	applyFileConfig(&o3, cfg, changedSet("model"))
	applySelectedModelConfig(&o3, changedSet("model"), os.Getenv)
	if o3.thinkingLevel != "" || o3.defaultThinkingLevel != "low" {
		t.Errorf("plain model = (%q, default=%q), want (unset, low)", o3.thinkingLevel, o3.defaultThinkingLevel)
	}

	// Invalid per-model thinking_level is ignored, keeping top-level.
	o4 := cliOptions{model: "invalid-think"}
	applyFileConfig(&o4, cfg, changedSet("model"))
	applySelectedModelConfig(&o4, changedSet("model"), os.Getenv)
	if o4.thinkingLevel != "" || o4.defaultThinkingLevel != "low" {
		t.Errorf("invalid-think model = (%q, default=%q), want (unset, low)", o4.thinkingLevel, o4.defaultThinkingLevel)
	}
}

func TestResolveInteractiveThinking(t *testing.T) {
	// Isolate from real ~/.sparrow/config.json and ./.sparrow/config.json.
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("SPARROW_THINKING_LEVEL", "")
	wd := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(wd); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()

	// Shadowed invalid top-level thinking_level warns and falls back (CLI override).
	o1 := cliOptions{thinkingLevel: "xhigh", thinkingLevelOverride: "xhigh", defaultThinkingLevel: "bogus"}
	th, def, ov, err := resolveInteractiveThinking(&o1)
	if err != nil {
		t.Fatalf("shadowed CLI override unexpected error: %v", err)
	}
	if th != "xhigh" || def != "medium" || ov != "xhigh" {
		t.Errorf("o1 = (%q, %q, %q), want (xhigh, medium, xhigh)", th, def, ov)
	}
	if len(o1.startupWarnings) != 1 || !strings.Contains(o1.startupWarnings[0], "ignoring top-level thinking_level") {
		t.Errorf("o1 warnings = %v, want ignoring top-level thinking_level", o1.startupWarnings)
	}

	// Shadowed invalid top-level thinking_level warns and falls back ([[models]].thinking_level).
	o2 := cliOptions{thinkingLevel: "high", defaultThinkingLevel: "bogus"}
	th, def, ov, err = resolveInteractiveThinking(&o2)
	if err != nil {
		t.Fatalf("shadowed model entry unexpected error: %v", err)
	}
	if th != "high" || def != "medium" || ov != "" {
		t.Errorf("o2 = (%q, %q, %q), want (high, medium, \"\")", th, def, ov)
	}
	if len(o2.startupWarnings) != 1 {
		t.Errorf("o2 warnings = %v, want 1 warning", o2.startupWarnings)
	}

	// Malformed project config.json layer must still hard-fail even with --thinking-level.
	if err := os.MkdirAll(filepath.Join(wd, ".sparrow"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, ".sparrow", "config.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	o3 := cliOptions{thinkingLevel: "xhigh", thinkingLevelOverride: "xhigh", defaultThinkingLevel: "bogus"}
	if _, _, _, err := resolveInteractiveThinking(&o3); err == nil {
		t.Fatal("malformed .sparrow/config.json was swallowed; expected error")
	}
}

func TestApplySelectedModelConfigCapturesActiveEntryAndWarnings(t *testing.T) {
	f64 := func(v float64) *float64 { return &v }
	cfg := config.FileConfig{
		Checkpoint: pubconfig.CheckpointSettings{Reserved: pubconfig.StringVal("bad")},
		Models: []config.ModelConfig{
			{
				ID:       "zai",
				Protocol: "openai",
				SamplingParamsByThinkingLevel: map[string]pubconfig.SamplingParams{
					"off": {Temperature: f64(0.15)},
				},
				Compaction:  &pubconfig.CompactionBudget{MaxContext: pubconfig.IntVal(64_000)},
				ImageLimits: &pubconfig.ImageInputLimits{MaxWidthPx: 800},
			},
			{
				ID: "bad-stage3",
				SamplingParamsByThinkingLevel: map[string]pubconfig.SamplingParams{
					"invalid": {Temperature: f64(3.0), TopP: f64(0)},
				},
				Compaction: &pubconfig.CompactionBudget{
					MaxContext: pubconfig.StringVal("nope"),
					Reserved:   pubconfig.IntVal(-10),
				},
				ImageLimits: &pubconfig.ImageInputLimits{MaxWidthPx: -1, MaxHeightPx: -2, MaxBytes: -3},
			},
		},
	}

	opts := cliOptions{model: "zai"}
	applyFileConfig(&opts, cfg, changedSet("model"))
	applySelectedModelConfig(&opts, changedSet("model"), os.Getenv)
	if opts.activeModelEntry == nil || opts.activeModelEntry.ID != "zai" {
		t.Fatalf("activeModelEntry = %+v, want ID=zai", opts.activeModelEntry)
	}
	if opts.activeModelEntry.ImageLimits == nil || opts.activeModelEntry.ImageLimits.MaxWidthPx != 800 {
		t.Fatalf("activeModelEntry.ImageLimits = %+v, want MaxWidthPx=800", opts.activeModelEntry.ImageLimits)
	}

	warns := strings.Join(collectContextConfigWarnings(cfg), "\n")
	for _, want := range []string{
		"ignoring checkpoint.reserved",
		"ignoring compaction.max_context",
		"ignoring compaction.reserved",
		"sampling_params_by_thinking_level.invalid",
		"out of range [0, 2]",
		"out of range (0, 1]",
		"image_limits.max_width_px",
		"image_limits.max_height_px",
		"image_limits.max_bytes",
	} {
		if !strings.Contains(warns, want) {
			t.Errorf("collectContextConfigWarnings missing %q:\n%s", want, warns)
		}
	}
}

func TestNewGitHubReviewServerWiresModelParams(t *testing.T) {
	f64 := func(v float64) *float64 { return &v }
	entry := &config.ModelConfig{
		ID:            "review-model",
		ThinkingLevel: "off",
		SamplingParamsByThinkingLevel: map[string]pubconfig.SamplingParams{
			"off": {Temperature: f64(0.15), TopP: f64(0.9)},
		},
		Compaction: &pubconfig.CompactionBudget{
			MaxContext: pubconfig.IntVal(90_000),
			Reserved:   pubconfig.IntVal(8_000),
		},
		ImageLimits: &pubconfig.ImageInputLimits{MaxWidthPx: 1024, MaxBytes: 1_048_576},
	}
	opts := cliOptions{
		model:            "review-model",
		activeModelEntry: entry,
	}
	comp := cli.ResolveCompactionSettings(200_000, opts.memory.MaxContext, opts.memory.CheckpointReserved, entryCompaction(opts.activeModelEntry))
	srv := newGitHubReviewServer(
		"secret",
		opts,
		run.Env{Cwd: "/tmp/ws", ProviderName: "openai", SysPrompt: "sys"},
		nil,
		agentcore.ThinkingOff,
		200_000,
		comp,
		&bytes.Buffer{},
	)
	if srv.ThinkingLevel != agentcore.ThinkingOff {
		t.Fatalf("ThinkingLevel = %q, want off", srv.ThinkingLevel)
	}
	if srv.Temperature == nil || *srv.Temperature != 0.15 || srv.TopP == nil || *srv.TopP != 0.9 {
		t.Fatalf("sampling = (%v, %v), want (0.15, 0.9)", srv.Temperature, srv.TopP)
	}
	if srv.Compaction.MaxContext != 90_000 || srv.Compaction.ReserveTokens != 8_000 {
		t.Fatalf("Compaction = %+v, want (max=90000, res=8000)", srv.Compaction)
	}
	if srv.ImageLimits == nil || srv.ImageLimits.MaxWidthPx != 1024 || srv.ImageLimits.MaxBytes != 1_048_576 {
		t.Fatalf("ImageLimits = %+v, want (MaxWidthPx=1024, MaxBytes=1048576)", srv.ImageLimits)
	}
	// Mutating original entry must not mutate webhook server copy.
	entry.ImageLimits.MaxWidthPx = 42
	if srv.ImageLimits.MaxWidthPx != 1024 {
		t.Fatal("mutating entry.ImageLimits mutated srv.ImageLimits")
	}
}

func TestThinkingGlobalLayer(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	if err := os.Mkdir(".sparrow", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".sparrow/config.json", []byte(`{"thinkingLevel":"high"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ env, flag, want, def string }{{"", "", "high", "high"}, {"medium", "", "medium", "medium"}, {"medium", "off", "off", "medium"}} {
		t.Setenv("SPARROW_THINKING_LEVEL", tc.env)
		opts := cliOptions{thinkingLevel: tc.flag}
		applyFileConfig(&opts, config.FileConfig{ThinkingLevel: "low"}, func(k string) bool { return k == "thinking-level" && tc.flag != "" })
		got, def, _, err := resolveInteractiveThinking(&opts)
		if err != nil || string(got) != tc.want || string(def) != tc.def {
			t.Errorf("%+v: %s/%s, %v", tc, got, def, err)
		}
	}
}

func TestReviewWebhookIgnoresWorkspaceMode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("TEST_SECRET", "local")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[workspace]\nmode = \"worktree\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := cliOptions{githubWebhookAddr: "127.0.0.1:0", githubWebhookSecretEnv: "TEST_SECRET", model: "gpt-4o", provider: "openai", apiKey: "test"}
	opts.connectionConfig.Workspace.Mode = "worktree"
	for _, repo := range []bool{false, true} {
		dir := t.TempDir()
		t.Chdir(dir)
		git := func(args ...string) string {
			out, err := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...).CombinedOutput()
			if err != nil {
				t.Fatal(err, string(out))
			}
			return string(out)
		}
		before := ""
		if repo {
			git("init")
			git("commit", "--allow-empty", "-m", "init")
			before = git("worktree", "list", "--porcelain")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var buf bytes.Buffer
		if code := runGitHubReview(ctx, opts, &buf); code != 0 || !strings.Contains(buf.String(), "webhook listening") {
			t.Fatal(code, buf.String())
		}
		if repo && git("worktree", "list", "--porcelain") != before {
			t.Fatal("leaked worktree")
		}
	}
}
