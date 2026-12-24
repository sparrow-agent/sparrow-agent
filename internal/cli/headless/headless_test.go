package headless

// Tests for the headless run driver's flag parsing. The run lifecycle (Run) is
// exercised via session/subagent tests here and provider-backed tests in
// internal/runtime; ParseOutputMode is pure and pinned directly.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
	"time"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/run"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

type fakeHeadlessProvider struct {
	calls   int
	lastReq provider.CompletionRequest
}

func (f *fakeHeadlessProvider) Name() string { return "fake" }

func (f *fakeHeadlessProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "fake", ID: "fake-model"}}
}

func (f *fakeHeadlessProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	f.calls++
	f.lastReq = req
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

func TestHeadlessRunModelParamsAndImageLimits(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	f64 := func(v float64) *float64 { return &v }
	fp := &fakeHeadlessProvider{}
	entry := &config.ModelConfig{
		ID: "fake-model",
		SamplingParamsByThinkingLevel: map[string]pubconfig.SamplingParams{
			"off": {Temperature: f64(0.3), TopP: f64(0.8)},
		},
		Compaction: &pubconfig.CompactionBudget{
			MaxContext: pubconfig.IntVal(100_000),
			Reserved:   pubconfig.IntVal(12_000),
		},
		ImageLimits: &pubconfig.ImageInputLimits{MaxWidthPx: 64},
	}

	// Seed a session with an oversized PNG so headless resumes it.
	store, err := SessionStore()
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 200, 100))
	img.Set(1, 1, color.RGBA{G: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	origB64 := base64.StdEncoding.EncodeToString(buf.Bytes())
	sid := "sess-img-test"
	now := time.Now().UTC()
	if _, err := store.AppendBranch(
		session.SessionHeader{ID: sid, CreatedAt: now, UpdatedAt: now, Model: "fake-model", Provider: "fake"},
		"",
		agentcore.MessageList{
			agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content: agentcore.ContentList{
					agentcore.ImageContent{Type: agentcore.ContentTypeImage, Data: origB64, MimeType: "image/png"},
				},
			},
		},
	); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := Run(context.Background(), RunParams{
		Mode: runtime.PrintMode,
		Env: run.Env{
			Cwd:          t.TempDir(),
			Provider:     fp,
			ProviderName: "fake",
			SysPrompt:    "sys",
		},
		Prompt:             "describe",
		Model:              "fake-model",
		ThinkingLevel:      "off",
		ResumeID:           sid,
		ContextWindow:      200_000,
		CheckpointReserved: pubconfig.IntVal(25_000),
		ActiveModelEntry:   entry,
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("Run exit = %d, stderr=%s", code, errOut.String())
	}
	if fp.lastReq.Config.Temperature == nil || *fp.lastReq.Config.Temperature != 0.3 {
		t.Fatalf("Temperature = %v, want 0.3", fp.lastReq.Config.Temperature)
	}
	if fp.lastReq.Config.TopP == nil || *fp.lastReq.Config.TopP != 0.8 {
		t.Fatalf("TopP = %v, want 0.8", fp.lastReq.Config.TopP)
	}
	sentB64 := fp.lastReq.Context.Messages[0].(agentcore.UserMessage).Content[0].(agentcore.ImageContent).Data
	if sentB64 == origB64 {
		t.Fatal("expected headless outbound image to be downscaled")
	}
	_, loaded, err := store.Load(sid)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded[0].(agentcore.UserMessage).Content[0].(agentcore.ImageContent).Data; got != origB64 {
		t.Fatal("persisted headless JSONL image was mutated")
	}
}
