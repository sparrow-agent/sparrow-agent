package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func f64(v float64) *float64 { return &v }

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(7))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8(rng.Intn(256)),
				G: uint8(rng.Intn(256)),
				B: uint8(rng.Intn(256)),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(11))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8(rng.Intn(256)),
				G: uint8(rng.Intn(256)),
				B: uint8(rng.Intn(256)),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestWithModelConfigAndCompactionPrecedence(t *testing.T) {
	appCfg := config.Config{
		Model:         "gpt-6.3-astra",
		Provider:      "openai",
		ThinkingLevel: "off",
		Compaction:    config.CompactionSettings{MaxContext: config.StringVal("50%")},
		Checkpoint:    config.CheckpointSettings{Reserved: config.IntVal(4096)},
	}
	entry := config.ModelEntry{
		ID:            "gpt-6.3-astra",
		Provider:      "openai",
		ContextWindow: config.IntVal(100_000),
		SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
			"off":  {Temperature: f64(0.0), TopP: f64(0.8)},
			"high": {Temperature: f64(0.3)},
		},
		Compaction: &config.CompactionBudget{
			MaxContext: config.IntVal(60_000),
			Reserved:   config.StringVal("10%"),
		},
		ImageLimits: &config.ImageInputLimits{MaxWidthPx: 200},
	}

	sess, err := New(
		WithConfig(appCfg, nil),
		WithModelConfig(entry),
		WithAPIKey("sk-test"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()

	if sess.runCfg.ContextWindow != 100_000 {
		t.Errorf("ContextWindow = %d, want 100000", sess.runCfg.ContextWindow)
	}
	if sess.runCfg.Compaction.MaxContext != 60_000 || sess.runCfg.Compaction.ReserveTokens != 10_000 {
		t.Errorf("Compaction = %+v, want MaxContext=60000 ReserveTokens=10000", sess.runCfg.Compaction)
	}
	if sess.runCfg.Temperature == nil || *sess.runCfg.Temperature != 0.0 {
		t.Errorf("Temperature = %v, want 0.0", sess.runCfg.Temperature)
	}
	if sess.runCfg.TopP == nil || *sess.runCfg.TopP != 0.8 {
		t.Errorf("TopP = %v, want 0.8", sess.runCfg.TopP)
	}

	// Explicit WithContextWindow overrides entry.ContextWindow while entry.Compaction
	// still overrides global [compaction]/[checkpoint].
	sess2, err := New(
		WithConfig(appCfg, nil),
		WithModelConfig(entry),
		WithContextWindow(200_000),
		WithAPIKey("sk-test"),
	)
	if err != nil {
		t.Fatalf("New with explicit context window: %v", err)
	}
	defer sess2.Close()
	if sess2.runCfg.ContextWindow != 200_000 || sess2.runCfg.Compaction.ReserveTokens != 20_000 {
		t.Errorf("sess2 window/reserve = (%d, %d), want (200000, 20000)", sess2.runCfg.ContextWindow, sess2.runCfg.Compaction.ReserveTokens)
	}
}

func TestWithConfig_SetModelAndSetThinkingLevelHotSwitch(t *testing.T) {
	appCfg := config.Config{
		ThinkingLevel: "off",
		Compaction:    config.CompactionSettings{MaxContext: config.IntVal(50_000)},
		Models: []config.ModelEntry{
			{
				ID:            "gpt-6.3-astra",
				Provider:      "openai",
				ContextWindow: config.IntVal(120_000),
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"off":  {Temperature: f64(0.1), TopP: f64(0.9)},
					"high": {Temperature: f64(0.4)},
				},
				ImageLimits: &config.ImageInputLimits{MaxWidthPx: 300},
			},
			{
				ID:            "claude-sonnet-5-5",
				Provider:      "anthropic",
				ThinkingLevel: "low",
				ContextWindow: config.IntVal(200_000),
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"low":    {Temperature: f64(0.6), TopP: f64(0.7)},
					"medium": {Temperature: f64(0.5)},
				},
				Compaction: &config.CompactionBudget{
					MaxContext: config.IntVal(80_000),
					Reserved:   config.IntVal(8_000),
				},
				ImageLimits: &config.ImageInputLimits{MaxWidthPx: 640},
			},
		},
	}

	cat := config.NewCatalog(appCfg.Models)
	sess, err := New(WithConfig(appCfg, cat), WithAPIKey("sk-test"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()

	if sess.Model() != "gpt-6.3-astra" || sess.runCfg.ContextWindow != 120_000 || sess.runCfg.Compaction.MaxContext != 50_000 {
		t.Fatalf("initial state mismatch: model=%s window=%d comp=%+v", sess.Model(), sess.runCfg.ContextWindow, sess.runCfg.Compaction)
	}
	if sess.runCfg.Temperature == nil || *sess.runCfg.Temperature != 0.1 {
		t.Fatalf("initial temp = %v, want 0.1", sess.runCfg.Temperature)
	}

	// Switch to claude-sonnet-5-5: updates ThinkingLevel, ContextWindow, Compaction, SamplingParams, ImageLimits.
	if err := sess.SetModel("claude-sonnet-5-5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if sess.ThinkingLevel() != "low" || sess.runCfg.ContextWindow != 200_000 {
		t.Fatalf("after switch: thinking=%s window=%d", sess.ThinkingLevel(), sess.runCfg.ContextWindow)
	}
	if sess.runCfg.Compaction.MaxContext != 80_000 || sess.runCfg.Compaction.ReserveTokens != 8_000 {
		t.Fatalf("after switch compaction = %+v", sess.runCfg.Compaction)
	}
	if sess.runCfg.Temperature == nil || *sess.runCfg.Temperature != 0.6 || sess.runCfg.TopP == nil || *sess.runCfg.TopP != 0.7 {
		t.Fatalf("after switch sampling = (%v, %v), want (0.6, 0.7)", sess.runCfg.Temperature, sess.runCfg.TopP)
	}
	if sess.activeImageLimits == nil || sess.activeImageLimits.MaxWidthPx != 640 {
		t.Fatalf("after switch imageLimits = %+v, want MaxWidthPx=640", sess.activeImageLimits)
	}

	// Explicit SetThinkingLevel updates baseline and re-resolves sampling params.
	if err := sess.SetThinkingLevel("medium"); err != nil {
		t.Fatalf("SetThinkingLevel: %v", err)
	}
	if sess.runCfg.Temperature == nil || *sess.runCfg.Temperature != 0.5 || sess.runCfg.TopP != nil {
		t.Fatalf("after SetThinkingLevel(medium) sampling = (%v, %v), want (0.5, nil)", sess.runCfg.Temperature, sess.runCfg.TopP)
	}

	// Switching back to model without explicit ThinkingLevel keeps session baseline "medium".
	if err := sess.SetModel("gpt-6.3-astra"); err != nil {
		t.Fatalf("SetModel back: %v", err)
	}
	if sess.ThinkingLevel() != "medium" {
		t.Fatalf("expected baseline thinking=medium, got %s", sess.ThinkingLevel())
	}
}

func TestImageLimits_ScalesOutboundWithoutMutatingJSONL(t *testing.T) {
	dir := t.TempDir()
	store, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	origJPEG := makeTestJPEG(t, 400, 200)
	origJPEG64 := base64.StdEncoding.EncodeToString(origJPEG)
	origPNG := makeTestPNG(t, 300, 200)
	origPNG64 := base64.StdEncoding.EncodeToString(origPNG)

	var seenImages []agentcore.ImageContent
	entry := config.ModelEntry{
		ID:          "gpt-6.3-astra",
		Provider:    "openai",
		ImageLimits: &config.ImageInputLimits{MaxWidthPx: 150, MaxBytes: 15_000},
	}

	sess, err := New(
		WithModel("gpt-6.3-astra"),
		WithModelConfig(entry),
		WithSessionStore(store),
		WithSessionID("img-test"),
		WithAPIKey("sk-test"),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	sess.runCfg.Stream = func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		seenImages = nil
		for _, m := range llm.Messages {
			if um, ok := m.(agentcore.UserMessage); ok {
				for _, b := range um.Content {
					if img, ok := b.(agentcore.ImageContent); ok {
						seenImages = append(seenImages, img)
					}
				}
			}
		}
		s := provider.NewAssistantMessageEventStream(0)
		go func() {
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				Content:    agentcore.ContentList{agentcore.NewTextContent("ok")},
				StopReason: agentcore.StopReasonEndTurn,
			}})
			s.Close()
		}()
		return s, nil
	}

	_, err = sess.StreamContent(context.Background(), []ContentPart{
		TextPart("check these"),
		ImagePart(origJPEG64, "image/jpeg"),
		ImagePart(origPNG64, "image/png"),
	}, nil)
	if err != nil {
		t.Fatalf("StreamContent: %v", err)
	}
	if len(seenImages) != 2 {
		t.Fatalf("seenImages = %d, want 2", len(seenImages))
	}
	for i, img := range seenImages {
		raw, dErr := base64.StdEncoding.DecodeString(img.Data)
		if dErr != nil {
			t.Fatalf("decode seen[%d]: %v", i, dErr)
		}
		if len(raw) > 15_000 {
			t.Errorf("seen[%d] len = %d > MaxBytes 15000", i, len(raw))
		}
		cfg, _, cErr := image.DecodeConfig(bytes.NewReader(raw))
		if cErr != nil {
			t.Fatalf("decode config seen[%d]: %v", i, cErr)
		}
		if cfg.Width > 150 {
			t.Errorf("seen[%d] width = %d > MaxWidthPx 150", i, cfg.Width)
		}
	}

	// Verify persisted JSONL contains exact original unmodified base64 strings.
	jsonlBytes, err := os.ReadFile(filepath.Join(dir, "img-test.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	jsonl := string(jsonlBytes)
	if !strings.Contains(jsonl, origJPEG64) || !strings.Contains(jsonl, origPNG64) {
		t.Fatal("persisted JSONL image bytes were mutated!")
	}
}

func TestImageLimits_OversizedGIFReturnsError(t *testing.T) {
	var gbuf bytes.Buffer
	gimg := image.NewPaletted(image.Rect(0, 0, 200, 200), color.Palette{color.Black, color.White})
	if err := gif.Encode(&gbuf, gimg, nil); err != nil {
		t.Fatal(err)
	}
	g64 := base64.StdEncoding.EncodeToString(gbuf.Bytes())

	providerCalled := false
	sess, err := New(
		WithModel("gpt-6.3-astra"),
		WithModelConfig(config.ModelEntry{
			ID:          "gpt-6.3-astra",
			Provider:    "openai",
			ImageLimits: &config.ImageInputLimits{MaxWidthPx: 100},
		}),
		WithAPIKey("sk-test"),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sess.runCfg.Stream = func(ctx context.Context, model string, llm provider.LlmContext, cfg provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		providerCalled = true
		return nil, nil
	}

	var settledErr string
	_, err = sess.StreamContent(context.Background(), []ContentPart{
		ImagePart(g64, "image/gif"),
	}, func(ev Event) {
		if se, ok := ev.(AgentSettledEvent); ok {
			settledErr = se.Error
		}
	})
	if err == nil && settledErr == "" {
		t.Fatal("expected error for oversized GIF")
	}
	if err != nil && !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("unexpected error for oversized GIF: %v", err)
	}
	if err == nil && !strings.Contains(settledErr, "exceed") {
		t.Fatalf("unexpected settled error for oversized GIF: %q", settledErr)
	}
	if providerCalled {
		t.Fatal("provider must not be called when GIF exceeds ImageLimits")
	}
}

func TestWithConfig_CustomEndpointInNewResumeAndSwitchLeaf(t *testing.T) {
	dir := t.TempDir()
	store, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Top-level provider is "openai", while custom model omits Provider but sets
	// BaseURL, Protocol, and ThinkingLevel. applyConfigDefaults must still match it.
	appCfg := config.Config{
		Model:    "custom-gw-model",
		Provider: "openai",
		APIKey:   "sk-cfg-key",
		Models: []config.ModelEntry{
			{
				ID:            "custom-gw-model",
				BaseURL:       "https://gw-one.example/v1",
				Protocol:      "anthropic",
				ThinkingLevel: "low",
				ContextWindow: config.IntVal(150_000),
			},
			{
				ID:            "other-gw-model",
				Provider:      "openai",
				BaseURL:       "https://gw-two.example/v1",
				Protocol:      "openai",
				ThinkingLevel: "high",
				ContextWindow: config.IntVal(200_000),
			},
		},
	}
	cat := config.NewCatalog(appCfg.Models)

	sess, err := New(WithConfig(appCfg, cat), WithSessionStore(store), WithSessionID("resume-gw"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if sess.baseURL != "https://gw-one.example/v1" || sess.protocol != "anthropic" || sess.ThinkingLevel() != "low" {
		t.Fatalf("New routing/thinking = (%q, %q, %q), want (https://gw-one.example/v1, anthropic, low)",
			sess.baseURL, sess.protocol, sess.ThinkingLevel())
	}
	rootLeaf := sess.LeafID()

	// Switch to second custom endpoint model so a model_change entry is persisted.
	if err := sess.SetModel("other-gw-model"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}

	// Resume must restore the custom endpoint and API key from WithConfig.
	resumed, err := Resume(context.Background(), store, "resume-gw", WithConfig(appCfg, cat))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer resumed.Close()
	if resumed.baseURL != "https://gw-two.example/v1" || resumed.protocol != "openai" || resumed.apiKey != "sk-cfg-key" {
		t.Fatalf("Resume routing/key = (%q, %q, %q), want (https://gw-two.example/v1, openai, sk-cfg-key)",
			resumed.baseURL, resumed.protocol, resumed.apiKey)
	}
	if resumed.runCfg.ContextWindow != 200_000 {
		t.Fatalf("Resume ContextWindow = %d, want 200000", resumed.runCfg.ContextWindow)
	}

	// SwitchLeaf back to root (custom-gw-model) must rebuild provider with gw-one endpoint.
	prevProv := resumed.env.Provider
	if err := resumed.SwitchLeaf(context.Background(), rootLeaf); err != nil {
		t.Fatalf("SwitchLeaf(root): %v", err)
	}
	if resumed.env.Provider == prevProv {
		t.Fatal("SwitchLeaf to model with different custom BaseURL must rebuild Provider")
	}
	if resumed.baseURL != "https://gw-one.example/v1" || resumed.protocol != "anthropic" {
		t.Fatalf("after SwitchLeaf(root) endpoint = (%q, %q), want (https://gw-one.example/v1, anthropic)", resumed.baseURL, resumed.protocol)
	}
	if resumed.Model() != "custom-gw-model" || resumed.runCfg.ContextWindow != 150_000 {
		t.Fatalf("after SwitchLeaf(root): model=%s window=%d", resumed.Model(), resumed.runCfg.ContextWindow)
	}

	// Switching from custom-endpoint model to a non-custom built-in model must
	// clear the stale custom baseURL/protocol back to defaultBaseURL/defaultProtocol.
	if err := resumed.SetModel("claude-sonnet-5-5"); err != nil {
		t.Fatalf("SetModel(claude-sonnet-5-5): %v", err)
	}
	if resumed.baseURL != "" || resumed.protocol != "" {
		t.Fatalf("after SetModel(claude-sonnet-5-5) endpoint = (%q, %q), want empty defaults", resumed.baseURL, resumed.protocol)
	}

	// resolveActiveModelEntry must not leak an explicit WithModelConfig entry onto a different model id.
	explicit := &config.ModelEntry{ID: "custom-gw-model", ContextWindow: config.IntVal(99_000)}
	if got := resolveActiveModelEntry(explicit, nil, "anthropic", "unknown-other-model"); got != nil {
		t.Fatalf("expected nil when explicit ID mismatches model, got %+v", got)
	}
}

func TestWithConfig_EntryRoutingOverridesTopLevelAndExplicitModelPersists(t *testing.T) {
	// Top-level BaseURL/Protocol set to an OpenAI gateway.
	// - custom-override specifies its own BaseURL/Protocol (must win over top-level).
	// - claude-sonnet-5-5 specifies Provider="anthropic" without BaseURL/Protocol
	//   (must NOT inherit top-level OpenAI gateway/protocol).
	appCfg := config.Config{
		Model:    "custom-override",
		BaseURL:  "https://top.example/v1",
		Protocol: "openai",
		APIKey:   "sk-top",
		Models: []config.ModelEntry{
			{
				ID:            "custom-override",
				BaseURL:       "https://entry.example/v1",
				Protocol:      "anthropic",
				ContextWindow: config.IntVal(160_000),
			},
			{
				ID:       "claude-sonnet-5-5",
				Provider: "anthropic",
			},
		},
	}

	sess, err := New(WithConfig(appCfg, nil))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()
	if sess.baseURL != "https://entry.example/v1" || sess.protocol != "anthropic" {
		t.Fatalf("New endpoint = (%q, %q), want (https://entry.example/v1, anthropic)", sess.baseURL, sess.protocol)
	}

	// Switching to explicit Provider="anthropic" must clear top-level OpenAI BaseURL/Protocol.
	if err := sess.SetModel("claude-sonnet-5-5"); err != nil {
		t.Fatalf("SetModel(claude-sonnet-5-5): %v", err)
	}
	if sess.baseURL != "" || sess.protocol != "" || sess.env.ProviderName != "anthropic" {
		t.Fatalf("after SetModel(claude-sonnet-5-5): prov=%q baseURL=%q protocol=%q",
			sess.env.ProviderName, sess.baseURL, sess.protocol)
	}

	// Switching back to custom-override must restore entry BaseURL/Protocol.
	if err := sess.SetModel("custom-override"); err != nil {
		t.Fatalf("SetModel(custom-override): %v", err)
	}
	if sess.baseURL != "https://entry.example/v1" || sess.protocol != "anthropic" {
		t.Fatalf("after switch back: endpoint=(%q, %q), want (https://entry.example/v1, anthropic)", sess.baseURL, sess.protocol)
	}

	// Reset (in-memory, no store) must preserve the session's initial custom endpoint.
	sess.Reset()
	if sess.baseURL != "https://entry.example/v1" || sess.protocol != "anthropic" {
		t.Fatalf("after Reset: endpoint=(%q, %q), want (https://entry.example/v1, anthropic)", sess.baseURL, sess.protocol)
	}

	// Explicit WithModelConfig entry must survive switching away and back.
	explicit := config.ModelEntry{
		ID:            "explicit-gw",
		BaseURL:       "https://explicit.example/v1",
		Protocol:      "openai",
		ContextWindow: config.IntVal(77_000),
		ImageLimits:   &config.ImageInputLimits{MaxWidthPx: 256},
	}
	sessExp, err := New(WithModel("explicit-gw"), WithModelConfig(explicit), WithAPIKey("sk-exp"))
	if err != nil {
		t.Fatalf("New explicit: %v", err)
	}
	defer sessExp.Close()
	if err := sessExp.SetModel("claude-sonnet-5-5"); err != nil {
		t.Fatalf("SetModel away: %v", err)
	}
	if err := sessExp.SetModel("explicit-gw"); err != nil {
		t.Fatalf("SetModel back to explicit-gw: %v", err)
	}
	if sessExp.baseURL != "https://explicit.example/v1" || sessExp.runCfg.ContextWindow != 77_000 {
		t.Fatalf("after return to explicit-gw: baseURL=%q window=%d", sessExp.baseURL, sessExp.runCfg.ContextWindow)
	}
	if sessExp.activeImageLimits == nil || sessExp.activeImageLimits.MaxWidthPx != 256 {
		t.Fatalf("after return to explicit-gw: imageLimits=%+v, want MaxWidthPx=256", sessExp.activeImageLimits)
	}
}

func TestWithConfig_BuiltinPresetDoesNotOverrideTopLevelGateway(t *testing.T) {
	dir := t.TempDir()
	store, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Top-level gateway configured, and user selects built-in preset IDs (glm-5.4,
	// claude-sonnet-5-5) that are NOT declared in cfg.Models. Catalog hits the
	// built-in preset, but routing must preserve the top-level gateway!
	appCfg := config.Config{
		Model:    "glm-5.4",
		BaseURL:  "https://my-corp-gw.example/v1",
		Protocol: "openai",
		APIKey:   "sk-corp",
	}

	sess, err := New(WithConfig(appCfg, nil), WithSessionStore(store), WithSessionID("corp-gw"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if sess.baseURL != "https://my-corp-gw.example/v1" || sess.protocol != "openai" {
		t.Fatalf("New preset through gateway = (%q, %q), want (https://my-corp-gw.example/v1, openai)", sess.baseURL, sess.protocol)
	}
	rootLeaf := sess.LeafID()

	// Switching to another built-in preset not in cfg.Models must keep the top-level gateway.
	if err := sess.SetModel("claude-sonnet-5-5"); err != nil {
		t.Fatalf("SetModel(claude-sonnet-5-5): %v", err)
	}
	if sess.baseURL != "https://my-corp-gw.example/v1" || sess.protocol != "openai" {
		t.Fatalf("SetModel preset through gateway = (%q, %q), want (https://my-corp-gw.example/v1, openai)", sess.baseURL, sess.protocol)
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}

	resumed, err := Resume(context.Background(), store, "corp-gw", WithConfig(appCfg, nil))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer resumed.Close()
	if resumed.baseURL != "https://my-corp-gw.example/v1" || resumed.protocol != "openai" {
		t.Fatalf("Resume preset through gateway = (%q, %q), want (https://my-corp-gw.example/v1, openai)", resumed.baseURL, resumed.protocol)
	}
	if err := resumed.SwitchLeaf(context.Background(), rootLeaf); err != nil {
		t.Fatalf("SwitchLeaf(root): %v", err)
	}
	if resumed.baseURL != "https://my-corp-gw.example/v1" || resumed.protocol != "openai" {
		t.Fatalf("SwitchLeaf preset through gateway = (%q, %q), want (https://my-corp-gw.example/v1, openai)", resumed.baseURL, resumed.protocol)
	}
}

func TestWithModelConfig_PartialOverlayPreservesGatewayAndResumePolicy(t *testing.T) {
	dir := t.TempDir()
	store, err := session.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	appCfg := config.Config{
		Model:           "corp-model",
		BaseURL:         "https://top-gw.example/v1",
		Protocol:        "openai",
		APIKey:          "sk-corp",
		DisallowedTools: []string{"bash"},
		Models: []config.ModelEntry{
			{
				ID:       "corp-model",
				BaseURL:  "https://model-gw.example/v1",
				Protocol: "anthropic",
			},
		},
	}
	// Explicit WithModelConfig carries only ContextWindow/SamplingParams/ImageLimits
	// (no Provider/BaseURL/Protocol): must merge with appCfg.Models routing rather
	// than shadowing it.
	overlay := config.ModelEntry{
		ID:            "corp-model",
		ContextWindow: config.IntVal(140_000),
		SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
			"off": {Temperature: f64(0.2)},
		},
		ImageLimits: &config.ImageInputLimits{MaxWidthPx: 512},
	}

	sess, err := New(
		WithConfig(appCfg, nil),
		WithModelConfig(overlay),
		WithThinkingLevel("off"),
		WithSessionStore(store),
		WithSessionID("merge-overlay"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if sess.baseURL != "https://model-gw.example/v1" || sess.protocol != "anthropic" {
		t.Fatalf("New merged routing = (%q, %q), want (https://model-gw.example/v1, anthropic)", sess.baseURL, sess.protocol)
	}
	if sess.runCfg.ContextWindow != 140_000 || sess.runCfg.Temperature == nil || *sess.runCfg.Temperature != 0.2 {
		t.Fatalf("New overlay not applied: window=%d temp=%v", sess.runCfg.ContextWindow, sess.runCfg.Temperature)
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}

	// Resume must preserve merged gateway routing AND enforce appCfg.DisallowedTools.
	resumed, err := Resume(context.Background(), store, "merge-overlay", WithConfig(appCfg, nil), WithModelConfig(overlay))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer resumed.Close()
	if resumed.baseURL != "https://model-gw.example/v1" || resumed.protocol != "anthropic" {
		t.Fatalf("Resume merged routing = (%q, %q), want (https://model-gw.example/v1, anthropic)", resumed.baseURL, resumed.protocol)
	}
	for _, name := range resumed.ToolNames() {
		if strings.EqualFold(name, "bash") {
			t.Fatalf("Resume should enforce appCfg.DisallowedTools (bash present in %v)", resumed.ToolNames())
		}
	}

	// Explicit WithModelConfig without routing and WITHOUT matching appCfg.Models
	// must NOT clobber top-level gateway BaseURL/Protocol.
	topOverlay := config.ModelEntry{
		ID:            "glm-5.4",
		ContextWindow: config.IntVal(90_000),
	}
	sessTop, err := New(WithConfig(appCfg, nil), WithModel("glm-5.4"), WithModelConfig(topOverlay))
	if err != nil {
		t.Fatalf("New topOverlay: %v", err)
	}
	defer sessTop.Close()
	if sessTop.baseURL != "https://top-gw.example/v1" || sessTop.protocol != "openai" || sessTop.runCfg.ContextWindow != 90_000 {
		t.Fatalf("topOverlay = (%q, %q, %d), want (https://top-gw.example/v1, openai, 90000)",
			sessTop.baseURL, sessTop.protocol, sessTop.runCfg.ContextWindow)
	}

	// Raw model ID lookup in New when ResolvedModelID normalizes bare provider name.
	rawEntry := config.ModelEntry{
		ID:            "anthropic",
		ContextWindow: config.IntVal(111_000),
	}
	sessRaw, err := New(WithModel("anthropic"), WithModelConfig(rawEntry), WithAPIKey("sk-ant"))
	if err != nil {
		t.Fatalf("New raw ID: %v", err)
	}
	defer sessRaw.Close()
	if sessRaw.runCfg.ContextWindow != 111_000 {
		t.Fatalf("raw model ID lookup ContextWindow = %d, want 111000", sessRaw.runCfg.ContextWindow)
	}
}

func TestWithConfig_DisabledPluginsSkipped(t *testing.T) {
	home := t.TempDir()
	pluginsDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("SPARROW_SKILLS_DIR", t.TempDir())

	src := `package main
import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)
func main() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var r struct {
			ID     *json.RawMessage ` + "`json:\"id\"`" + `
			Method string           ` + "`json:\"method\"`" + `
		}
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		if r.Method == "initialize" && r.ID != nil {
			fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"name\":\"demo\",\"tools\":[{\"name\":\"demo_tool\",\"description\":\"demo\",\"schema\":{\"type\":\"object\"}}]}}\n", string(*r.ID))
			_ = os.Stdout.Sync()
		}
		if r.Method == "shutdown" {
			return
		}
	}
}
`
	srcFile := filepath.Join(t.TempDir(), "demo.go")
	if err := os.WriteFile(srcFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	pluginName := "demo-plugin"
	if runtime.GOOS == "windows" {
		pluginName += ".exe"
	}
	pluginPath := filepath.Join(pluginsDir, pluginName)
	cmd := exec.Command("go", "build", "-o", pluginPath, srcFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build demo plugin: %v\n%s", err, out)
	}

	// Enabled: plugin tool is registered.
	enabledSess, err := New(WithModel("openrouter/free"))
	if err != nil {
		t.Fatalf("New enabled: %v", err)
	}
	foundEnabled := false
	for _, n := range enabledSess.ToolNames() {
		if n == "demo_tool" {
			foundEnabled = true
		}
	}
	_ = enabledSess.Close()
	if !foundEnabled {
		t.Fatalf("expected demo_tool when plugin is enabled, tools=%v", enabledSess.ToolNames())
	}

	// Disabled via config.DisabledPlugins: plugin tool is skipped.
	cfg := config.Config{
		Model:           "openrouter/free",
		DisabledPlugins: []string{pluginName},
	}
	disabledSess, err := New(WithConfig(cfg, nil))
	if err != nil {
		t.Fatalf("New disabled: %v", err)
	}
	defer disabledSess.Close()
	for _, n := range disabledSess.ToolNames() {
		if n == "demo_tool" {
			t.Fatalf("expected demo_tool to be skipped when plugin is disabled, tools=%v", disabledSess.ToolNames())
		}
	}
}

func TestWithConfig_OmitsOutOfRangeSamplingParams(t *testing.T) {
	cfg := config.Config{
		Model:         "custom-sampling",
		BaseURL:       "https://gw.example/v1",
		Protocol:      "openai",
		ThinkingLevel: "off",
		Models: []config.ModelEntry{
			{
				ID: "custom-sampling",
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"off":    {Temperature: f64(3.0), TopP: f64(0.8)},
					"low":    {Temperature: f64(0.25), TopP: f64(0)},
					"medium": {Temperature: f64(-0.1), TopP: f64(1.5)},
				},
			},
		},
	}

	sess, err := New(WithConfig(cfg, nil), WithAPIKey("sk-test"), WithoutTools())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()

	// Initial "off": out-of-range Temperature omitted, valid TopP kept.
	if sess.runCfg.Temperature != nil || sess.runCfg.TopP == nil || *sess.runCfg.TopP != 0.8 {
		t.Fatalf("initial off sampling = (%v, %v), want (nil, 0.8)", sess.runCfg.Temperature, sess.runCfg.TopP)
	}

	// SetThinkingLevel("low"): valid Temperature kept, out-of-range TopP omitted.
	if err := sess.SetThinkingLevel("low"); err != nil {
		t.Fatalf("SetThinkingLevel(low): %v", err)
	}
	if sess.runCfg.Temperature == nil || *sess.runCfg.Temperature != 0.25 || sess.runCfg.TopP != nil {
		t.Fatalf("low sampling = (%v, %v), want (0.25, nil)", sess.runCfg.Temperature, sess.runCfg.TopP)
	}

	// SetThinkingLevel("medium"): both out-of-range omitted.
	if err := sess.SetThinkingLevel("medium"); err != nil {
		t.Fatalf("SetThinkingLevel(medium): %v", err)
	}
	if sess.runCfg.Temperature != nil || sess.runCfg.TopP != nil {
		t.Fatalf("medium sampling = (%v, %v), want (nil, nil)", sess.runCfg.Temperature, sess.runCfg.TopP)
	}
}

type staticImageTool struct {
	dataB64 string
}

func (s *staticImageTool) Name() string            { return "emit_img" }
func (s *staticImageTool) Description() string     { return "returns an image" }
func (s *staticImageTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s *staticImageTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (s *staticImageTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{
			agentcore.ImageContent{Type: agentcore.ContentTypeImage, Data: s.dataB64, MimeType: "image/png"},
		},
	}, nil
}

func TestWithConfig_SubagentInheritsSamplingAndImageLimits(t *testing.T) {
	origPNG := makeTestPNG(t, 240, 120)
	origB64 := base64.StdEncoding.EncodeToString(origPNG)

	type capturedReq struct {
		Model string   `json:"model"`
		Temp  *float64 `json:"temperature"`
		TopP  *float64 `json:"top_p"`
		Body  string
	}
	var (
		mu   sync.Mutex
		reqs []capturedReq
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var parsed struct {
			Model string   `json:"model"`
			Temp  *float64 `json:"temperature"`
			TopP  *float64 `json:"top_p"`
		}
		_ = json.Unmarshal(raw, &parsed)
		mu.Lock()
		reqs = append(reqs, capturedReq{Model: parsed.Model, Temp: parsed.Temp, TopP: parsed.TopP, Body: string(raw)})
		callIdx := len(reqs)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		write := func(payload any) {
			b, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			if flusher != nil {
				flusher.Flush()
			}
		}
		write(map[string]any{"id": "c1", "model": parsed.Model, "choices": []any{map[string]any{"delta": map[string]any{"role": "assistant"}}}})
		if callIdx == 1 {
			// First call in New: trigger emit_img so the second call checks image downscaling.
			write(map[string]any{"id": "c1", "model": parsed.Model, "choices": []any{map[string]any{"delta": map[string]any{
				"tool_calls": []any{map[string]any{"index": 0, "id": "tc1", "type": "function", "function": map[string]any{"name": "emit_img", "arguments": "{}"}}},
			}}}})
			write(map[string]any{"id": "c1", "model": parsed.Model, "choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}}})
		} else {
			write(map[string]any{"id": "c1", "model": parsed.Model, "choices": []any{map[string]any{"delta": map[string]any{"content": "ok"}}}})
			write(map[string]any{"id": "c1", "model": parsed.Model, "choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}})
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	cfg := config.Config{
		Model:         "sa-m1",
		BaseURL:       srv.URL,
		Protocol:      "openai",
		ThinkingLevel: "off",
		Models: []config.ModelEntry{
			{
				ID:            "sa-m1",
				BaseURL:       srv.URL,
				Protocol:      "openai",
				ThinkingLevel: "off",
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"off": {Temperature: f64(0.15), TopP: f64(0.85)},
				},
				ImageLimits: &config.ImageInputLimits{MaxWidthPx: 80},
			},
			{
				ID:            "sa-m2",
				BaseURL:       srv.URL,
				Protocol:      "openai",
				ThinkingLevel: "off",
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"off": {Temperature: f64(0.45), TopP: f64(0.7)},
				},
			},
		},
	}

	sess, err := New(WithConfig(cfg, nil), WithAPIKey("sk-test"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()
	sess.env.SetSubagentTools([]agentcore.AgentTool{&staticImageTool{dataB64: origB64}})

	var taskTool agentcore.AgentTool
	for _, tool := range sess.env.Tools {
		if tool.Name() == "task" {
			taskTool = tool
			break
		}
	}
	if taskTool == nil {
		t.Fatal("task tool not found")
	}

	runTask := func() {
		t.Helper()
		rawArgs, _ := json.Marshal(map[string]any{"description": "check", "prompt": "run"})
		if _, err := taskTool.Execute(context.Background(), "call-task", rawArgs, nil); err != nil {
			t.Fatalf("task.Execute: %v", err)
		}
	}

	// 1. After New: subagent gets sa-m1 sampling (0.15, 0.85) and downscales outbound tool-result image.
	runTask()
	mu.Lock()
	if len(reqs) < 2 {
		mu.Unlock()
		t.Fatalf("expected >= 2 subagent requests on first task, got %d", len(reqs))
	}
	r0, r1 := reqs[0], reqs[1]
	mu.Unlock()
	if r0.Temp == nil || *r0.Temp != 0.15 || r0.TopP == nil || *r0.TopP != 0.85 {
		t.Fatalf("New subagent sampling = (%v, %v), want (0.15, 0.85)", r0.Temp, r0.TopP)
	}
	if strings.Contains(r1.Body, origB64) {
		t.Fatal("expected subagent outbound image to be downscaled by ImageLimits")
	}

	// 2. After SetThinkingLevel("low"): sa-m1 has no "low" entry -> sampling cleared for subagent.
	if err := sess.SetThinkingLevel("low"); err != nil {
		t.Fatalf("SetThinkingLevel(low): %v", err)
	}
	runTask()
	mu.Lock()
	r2 := reqs[len(reqs)-1]
	mu.Unlock()
	if r2.Temp != nil || r2.TopP != nil {
		t.Fatalf("after SetThinkingLevel(low) subagent sampling = (%v, %v), want (nil, nil)", r2.Temp, r2.TopP)
	}

	// 3. After SetModel("sa-m2"): subagent switches to sa-m2 sampling (0.45, 0.7).
	if err := sess.SetModel("sa-m2"); err != nil {
		t.Fatalf("SetModel(sa-m2): %v", err)
	}
	runTask()
	mu.Lock()
	r3 := reqs[len(reqs)-1]
	mu.Unlock()
	if r3.Model != "sa-m2" || r3.Temp == nil || *r3.Temp != 0.45 || r3.TopP == nil || *r3.TopP != 0.7 {
		t.Fatalf("after SetModel(sa-m2) subagent = (model=%s, temp=%v, topP=%v), want (sa-m2, 0.45, 0.7)", r3.Model, r3.Temp, r3.TopP)
	}
}

func TestWithModelConfigAloneSelectsEntry(t *testing.T) {
	entry := config.ModelEntry{ID: "entry-model", Provider: "openai", ContextWindow: config.IntVal(89000)}
	s, err := New(WithModelConfig(entry), WithAPIKey("test"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.model != entry.ID || s.env.ProviderName != entry.Provider || s.runCfg.ContextWindow != 89000 {
		t.Errorf("got %s/%s window %d", s.env.ProviderName, s.model, s.runCfg.ContextWindow)
	}
}
