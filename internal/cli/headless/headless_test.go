package headless

// Tests for the headless run driver's flag parsing. The run lifecycle (Run) is
// exercised via session/subagent tests here and provider-backed tests in
// internal/runtime; ParseOutputMode is pure and pinned directly.

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

type fakeHeadlessProvider struct {
	calls int
}

func (f *fakeHeadlessProvider) Name() string { return "fake" }

func (f *fakeHeadlessProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "fake", ID: "fake-model"}}
}

func (f *fakeHeadlessProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	f.calls++
	s := provider.NewAssistantMessageEventStream(0)
	msg := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent("done")},
		StopReason: agentcore.StopReasonEndTurn,
		Usage:      &agentcore.Usage{InputTokens: 60000, OutputTokens: 100},
	}
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.SetResult(msg)
		s.Close()
	}()
	return s, nil
}

// TestParseOutputMode covers the three accepted spellings and one rejection,
// pinning the flag contract the headless driver depends on.
func TestParseOutputMode(t *testing.T) {
	cases := []struct {
		in      string
		want    runtime.HeadlessMode
		wantErr bool
	}{
		{"text", runtime.PrintMode, false},
		{"", runtime.PrintMode, false},
		{"stream-json", runtime.StreamJSONMode, false},
		{"yaml", 0, true},
	}
	for _, c := range cases {
		got, err := ParseOutputMode(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseOutputMode(%q): want error, got nil", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseOutputMode(%q): unexpected error %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("ParseOutputMode(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestHeadlessRunContextWindowAndMaxContextTelemetry(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	mc, err := config.ParseMaxContext("50%")
	if err != nil {
		t.Fatal(err)
	}
	fp := &fakeHeadlessProvider{}
	var out, errOut bytes.Buffer
	code := Run(context.Background(), RunParams{
		Mode: runtime.StreamJSONMode,
		Env: run.Env{
			Cwd:          t.TempDir(),
			Provider:     fp,
			ProviderName: "fake",
			SysPrompt:    "sys",
		},
		Prompt:        "hello",
		Model:         "fake-model",
		ContextWindow: 200_000,
		MaxContext:    mc,
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("Run exit = %d, stderr=%s", code, errOut.String())
	}
	var sawTelemetry bool
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev["type"] == "telemetry" {
			sawTelemetry = true
			if cw, ok := ev["contextWindow"].(float64); !ok || int(cw) != 200_000 {
				t.Errorf("telemetry contextWindow = %v, want 200000", ev["contextWindow"])
			}
		}
	}
	if !sawTelemetry {
		t.Fatalf("expected telemetry event in stream-json output:\n%s", out.String())
	}
}
