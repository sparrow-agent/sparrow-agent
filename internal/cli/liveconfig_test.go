package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

func TestResolveContextWindowPrecedence(t *testing.T) {
	// 1. CLI override beats everything (including [[models]] and preset).
	if got := ResolveContextWindow(500_000, 300_000, "google", "gemini-4-neon", 256_000); got != 500_000 {
		t.Errorf("CLI override = %d, want 500000", got)
	}
	// 2. [[models]].context_window beats built-in preset and top-level default.
	if got := ResolveContextWindow(0, 300_000, "google", "gemini-4-neon", 256_000); got != 300_000 {
		t.Errorf("entry window = %d, want 300000", got)
	}
	// 3. Built-in preset beats top-level config default (prevents 1M custom top-level
	// from overriding a 128K built-in model like deepseek-flash).
	if got := ResolveContextWindow(0, 0, "deepseek", "deepseek-flash", 1_000_000); got != 128_000 {
		t.Errorf("preset vs top-level = %d, want 128000", got)
	}
	if got := ResolveContextWindow(0, 0, "kimi-coding", "k3.1-pro", 1_000_000); got != 256_000 {
		t.Errorf("kimi preset = %d, want 256000", got)
	}
	// 4. Unknown/custom model uses top-level config default when set.
	if got := ResolveContextWindow(0, 0, "openai", "custom-unknown-model", 1_000_000); got != 1_000_000 {
		t.Errorf("top-level fallback = %d, want 1000000", got)
	}
	// 5. Fallback to DefaultContextWindow (128000).
	if got := ResolveContextWindow(0, 0, "openai", "custom-unknown-model", 0); got != DefaultContextWindow {
		t.Errorf("default fallback = %d, want %d", got, DefaultContextWindow)
	}
}

func TestEffectiveCompactionSettingsAndLiveConfig(t *testing.T) {
	// Unset max_context keeps MaxContext = 0.
	s0 := EffectiveCompactionSettings(200_000, config.MaxContext{})
	if s0 != compaction.DefaultCompactionSettings {
		t.Errorf("unset MaxContext = %+v, want DefaultCompactionSettings", s0)
	}

	// Percentage resolves against current window.
	mcPct, err := config.ParseMaxContext("50%")
	if err != nil {
		t.Fatal(err)
	}
	live := &LiveConfig{ContextWindow: 1_000_000, MaxContext: mcPct}
	if s := live.CompactionSettings(); s.MaxContext != 500_000 {
		t.Errorf("50%% of 1M = %d, want 500000", s.MaxContext)
	}
	// Changing ContextWindow dynamically updates resolved MaxContext.
	live.ContextWindow = 200_000
	if s := live.CompactionSettings(); s.MaxContext != 100_000 {
		t.Errorf("50%% of 200K = %d, want 100000", s.MaxContext)
	}

	// Absolute cap resolves verbatim (consumer/EffectiveThreshold clamps to window-reserve).
	mcAbs, err := config.ParseMaxContext("300K")
	if err != nil {
		t.Fatal(err)
	}
	if s := EffectiveCompactionSettings(200_000, mcAbs); s.MaxContext != 300_000 {
		t.Errorf("300K MaxContext = %d, want 300000", s.MaxContext)
	}

	// Nil receiver is safe.
	var nilLive *LiveConfig
	if s := nilLive.CompactionSettings(); s != compaction.DefaultCompactionSettings {
		t.Errorf("nil LiveConfig.CompactionSettings = %+v", s)
	}
}

func TestFormatTokenCount(t *testing.T) {
	cases := []struct {
		in   int
		want string
	}{
		{0, "0"},
		{1_000_000, "1M"},
		{1_500_000, "1.5M"},
		{256_000, "256K"},
		{200_000, "200K"},
		{128_000, "128K"},
		{12345, "12345"},
	}
	for _, tc := range cases {
		if got := FormatTokenCount(tc.in); got != tc.want {
			t.Errorf("FormatTokenCount(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveModelThinkingLevelPrecedence(t *testing.T) {
	if got := ResolveModelThinkingLevel(agentcore.ThinkingXHigh, agentcore.ThinkingHigh, agentcore.ThinkingLow); got != agentcore.ThinkingXHigh {
		t.Errorf("CLI override = %q, want xhigh", got)
	}
	if got := ResolveModelThinkingLevel("", agentcore.ThinkingHigh, agentcore.ThinkingLow); got != agentcore.ThinkingHigh {
		t.Errorf("entry override = %q, want high", got)
	}
	if got := ResolveModelThinkingLevel("", "", agentcore.ThinkingLow); got != agentcore.ThinkingLow {
		t.Errorf("default fallback = %q, want low", got)
	}
	if got := ResolveModelThinkingLevel("", "", ""); got != "" {
		t.Errorf("all empty = %q, want empty", got)
	}
}

func TestNewLiveConfigResolvesThinkingLevel(t *testing.T) {
	models := []config.ModelConfig{
		{ID: "high-entry", ThinkingLevel: "high"},
		{ID: "bad-entry", ThinkingLevel: "ultra"},
	}

	// Explicit ThinkingLevel is preserved verbatim.
	explicit := NewLiveConfig(LiveConfigParams{
		Model:                 "high-entry",
		Models:                models,
		ThinkingLevel:         agentcore.ThinkingMinimal,
		ThinkingLevelOverride: agentcore.ThinkingXHigh,
		DefaultThinkingLevel:  agentcore.ThinkingLow,
	})
	if explicit.ThinkingLevel != agentcore.ThinkingMinimal {
		t.Errorf("explicit ThinkingLevel = %q, want minimal", explicit.ThinkingLevel)
	}

	// Empty ThinkingLevel resolves CLI override > entry > default.
	fromCLI := NewLiveConfig(LiveConfigParams{
		Model:                 "high-entry",
		Models:                models,
		ThinkingLevelOverride: agentcore.ThinkingXHigh,
		DefaultThinkingLevel:  agentcore.ThinkingLow,
	})
	if fromCLI.ThinkingLevel != agentcore.ThinkingXHigh {
		t.Errorf("CLI override ThinkingLevel = %q, want xhigh", fromCLI.ThinkingLevel)
	}

	fromEntry := NewLiveConfig(LiveConfigParams{
		Model:                "high-entry",
		Models:               models,
		DefaultThinkingLevel: agentcore.ThinkingLow,
	})
	if fromEntry.ThinkingLevel != agentcore.ThinkingHigh {
		t.Errorf("entry ThinkingLevel = %q, want high", fromEntry.ThinkingLevel)
	}

	// Invalid entry thinking_level falls back to DefaultThinkingLevel.
	fromBadEntry := NewLiveConfig(LiveConfigParams{
		Model:                "bad-entry",
		Models:               models,
		DefaultThinkingLevel: agentcore.ThinkingLow,
	})
	if fromBadEntry.ThinkingLevel != agentcore.ThinkingLow {
		t.Errorf("bad entry ThinkingLevel = %q, want low", fromBadEntry.ThinkingLevel)
	}
}

func testFloatPtr(v float64) *float64 { return &v }

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 7) % 256), G: uint8((y * 11) % 256), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White}
	img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestResolveCompactionSettingsPrecedence(t *testing.T) {
	globalMC, err := config.ParseMaxContext("60%")
	if err != nil {
		t.Fatal(err)
	}
	globalReserved := pubconfig.StringVal("10%")

	// Unknown window returns DefaultCompactionSettings unchanged.
	if got := ResolveCompactionSettings(0, globalMC, globalReserved, &pubconfig.CompactionBudget{
		MaxContext: pubconfig.IntVal(50_000),
		Reserved:   pubconfig.IntVal(5_000),
	}); got != compaction.DefaultCompactionSettings {
		t.Fatalf("window=0 got %+v, want default", got)
	}

	// Global layer applies when model entry is nil.
	gotGlobal := ResolveCompactionSettings(200_000, globalMC, globalReserved, nil)
	if gotGlobal.MaxContext != 120_000 || gotGlobal.ReserveTokens != 20_000 {
		t.Fatalf("global got (max=%d, res=%d), want (120000, 20000)", gotGlobal.MaxContext, gotGlobal.ReserveTokens)
	}

	// Per-model entry partially overrides max_context while inheriting global reserved.
	gotPartial := ResolveCompactionSettings(200_000, globalMC, globalReserved, &pubconfig.CompactionBudget{
		MaxContext: pubconfig.StringVal("80K"),
	})
	if gotPartial.MaxContext != 80_000 || gotPartial.ReserveTokens != 20_000 {
		t.Fatalf("partial got (max=%d, res=%d), want (80000, 20000)", gotPartial.MaxContext, gotPartial.ReserveTokens)
	}

	// Per-model entry overrides both max_context and reserved; invalid values are ignored.
	gotBoth := ResolveCompactionSettings(200_000, globalMC, globalReserved, &pubconfig.CompactionBudget{
		MaxContext: pubconfig.StringVal("50%"),
		Reserved:   pubconfig.IntVal(12_345),
	})
	if gotBoth.MaxContext != 100_000 || gotBoth.ReserveTokens != 12_345 {
		t.Fatalf("both got (max=%d, res=%d), want (100000, 12345)", gotBoth.MaxContext, gotBoth.ReserveTokens)
	}

	gotInvalid := ResolveCompactionSettings(200_000, globalMC, globalReserved, &pubconfig.CompactionBudget{
		MaxContext: pubconfig.StringVal("bogus"),
		Reserved:   pubconfig.IntVal(-5),
	})
	if gotInvalid.MaxContext != 120_000 || gotInvalid.ReserveTokens != 20_000 {
		t.Fatalf("invalid ignored got (max=%d, res=%d), want (120000, 20000)", gotInvalid.MaxContext, gotInvalid.ReserveTokens)
	}
}

func TestLiveConfigSamplingParamsAndImageLimits(t *testing.T) {
	live := &LiveConfig{
		ThinkingLevel: agentcore.ThinkingOff,
		ActiveModelEntry: &config.ModelConfig{
			ID: "vision-m",
			SamplingParamsByThinkingLevel: map[string]pubconfig.SamplingParams{
				"OFF":  {Temperature: testFloatPtr(0.25), TopP: testFloatPtr(0.85)},
				"high": {Temperature: testFloatPtr(3.0), TopP: testFloatPtr(0.0)}, // out-of-range -> omitted
			},
			ImageLimits: &pubconfig.ImageInputLimits{MaxWidthPx: 120, MaxHeightPx: 120},
		},
	}

	temp, topP := live.SamplingParams()
	if temp == nil || *temp != 0.25 || topP == nil || *topP != 0.85 {
		t.Fatalf("OFF sampling = (%v, %v), want (0.25, 0.85)", temp, topP)
	}
	*temp = 1.9 // mutating returned copy must not affect live config
	temp2, _ := live.SamplingParams()
	if temp2 == nil || *temp2 != 0.25 {
		t.Fatalf("mutating returned temp corrupted entry: %v", temp2)
	}

	live.ThinkingLevel = agentcore.ThinkingHigh
	if tHigh, pHigh := live.SamplingParams(); tHigh != nil || pHigh != nil {
		t.Fatalf("out-of-range HIGH sampling should be omitted, got (%v, %v)", tHigh, pHigh)
	}

	limits := live.ImageLimits()
	if limits == nil || limits.MaxWidthPx != 120 {
		t.Fatalf("ImageLimits = %+v, want MaxWidthPx=120", limits)
	}
	limits.MaxWidthPx = 999
	if live.ImageLimits().MaxWidthPx != 120 {
		t.Fatal("mutating returned ImageLimits corrupted entry")
	}

	// WrapStreamWithImageLimits scales oversized PNG without mutating input messages.
	rawPNG := makeTestPNG(t, 400, 200)
	encoded := base64.StdEncoding.EncodeToString(rawPNG)
	msgs := agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content: agentcore.ContentList{
				agentcore.ImageContent{Type: agentcore.ContentTypeImage, Data: encoded, MimeType: "image/png"},
			},
		},
	}
	var seenImg agentcore.ImageContent
	base := func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		seenImg = llm.Messages[0].(agentcore.UserMessage).Content[0].(agentcore.ImageContent)
		s := provider.NewAssistantMessageEventStream(0)
		s.Close()
		return s, nil
	}
	wrapped := WrapStreamWithImageLimits(base, &pubconfig.ImageInputLimits{MaxWidthPx: 100})
	if _, err := wrapped(context.Background(), "vision-m", provider.LlmContext{Messages: msgs}, provider.StreamConfig{}); err != nil {
		t.Fatalf("wrapped stream: %v", err)
	}
	if seenImg.Data == encoded {
		t.Fatal("expected outbound image to be downscaled")
	}
	origAfter := msgs[0].(agentcore.UserMessage).Content[0].(agentcore.ImageContent).Data
	if origAfter != encoded {
		t.Fatal("original message image was mutated")
	}

	// Oversized GIF returns explicit error.
	rawGIF := makeTestGIF(t, 300, 300)
	gifMsgs := agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content: agentcore.ContentList{
				agentcore.ImageContent{Type: agentcore.ContentTypeImage, Data: base64.StdEncoding.EncodeToString(rawGIF), MimeType: "image/gif"},
			},
		},
	}
	if _, err := wrapped(context.Background(), "vision-m", provider.LlmContext{Messages: gifMsgs}, provider.StreamConfig{}); err == nil {
		t.Fatal("expected error for oversized GIF")
	}
}
