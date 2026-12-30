package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/agent"
	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/prompts"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// newTestStore opens a session store rooted at a temp dir so persistence/resume
// can be exercised without touching ~/.sparrow.
func newTestStore(t *testing.T) *session.Store {
	t.Helper()
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return store
}

// saveSession writes a linear session with the given messages and returns its id.
func saveSession(t *testing.T, store *session.Store, msgs agentcore.MessageList) string {
	t.Helper()
	now := time.Now().UTC()
	header := session.SessionHeader{
		ID:        session.NewID(now),
		CreatedAt: now,
		UpdatedAt: now,
		Model:     "test-model",
		Provider:  "test-provider",
	}
	if err := store.Save(header, msgs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return header.ID
}

// TestResumeSeedsTranscript constructs a session with a few messages, resumes it
// through newRunSessionWithStore, seeds a transcript with the returned history,
// and asserts the initial transcript blocks carry those messages (FR-16 resume).
func TestResumeSeedsTranscript(t *testing.T) {
	store := newTestStore(t)
	id := saveSession(t, store, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hello, world")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("hello back")}},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("second question")}},
	})

	s, history, err := newRunSessionWithStore(store, Options{ResumeID: id})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	if len(history) != 3 {
		t.Fatalf("history len = %d, want 3", len(history))
	}
	// The persisted cursor must cover the full resumed history so the first new
	// turn appends only fresh messages, not a re-save of history.
	if s.persisted != 3 {
		t.Errorf("persisted = %d, want 3", s.persisted)
	}
	if s.curLeaf == "" {
		t.Error("curLeaf should be the resumed leaf, got empty")
	}

	tr := newTranscript(DefaultTheme())
	seedTranscript(&tr, history)

	wantTexts := []string{"hello, world", "hello back", "second question"}
	if len(tr.blocks) != len(wantTexts) {
		t.Fatalf("transcript blocks = %d, want %d", len(tr.blocks), len(wantTexts))
	}
	for i, want := range wantTexts {
		if tr.blocks[i].text != want {
			t.Errorf("block[%d] = %q, want %q", i, tr.blocks[i].text, want)
		}
	}
}

// TestBuildConfigAssembly asserts the run-config assembly maps the live config
// onto RunConfig without a live provider: the model/provider/thinking/window
// fields flow through, compaction is enabled, and the tool registry is wired.
func TestBuildConfigAssembly(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{
		Model:         "opus-test",
		ProviderName:  "anthropic",
		ThinkingLevel: agentcore.ThinkingLevel("high"),
	})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}

	cfg := s.buildConfig()
	if cfg.Model != "opus-test" {
		t.Errorf("cfg.Model = %q, want opus-test", cfg.Model)
	}
	if cfg.Provider != "anthropic" {
		t.Errorf("cfg.Provider = %q, want anthropic", cfg.Provider)
	}
	if cfg.ThinkingLevel != agentcore.ThinkingLevel("high") {
		t.Errorf("cfg.ThinkingLevel = %q, want high", cfg.ThinkingLevel)
	}
	if cfg.ContextWindow <= 0 {
		t.Errorf("cfg.ContextWindow = %d, want a positive default", cfg.ContextWindow)
	}
	if !cfg.Compaction.Enabled {
		t.Error("cfg.Compaction.Enabled = false, want true (DefaultCompactionSettings)")
	}
	if cfg.Batch.Registry == nil {
		t.Error("cfg.Batch.Registry is nil, want the assembled tool registry")
	}
	if cfg.Stream == nil {
		t.Error("cfg.Stream is nil, want a stream fn derived from the provider")
	}
}

// TestFreshSessionPersists starts a fresh session, appends a turn to the context,
// persists it, and confirms it round-trips back through the store (FR-16 persist).
func TestFreshSessionPersists(t *testing.T) {
	store := newTestStore(t)
	s, history, err := newRunSessionWithStore(store, Options{Model: "m", ProviderName: "p"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	if history != nil {
		t.Fatalf("fresh session history = %v, want nil", history)
	}

	s.agentCtx.Messages = append(s.agentCtx.Messages,
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("yo")}},
	)
	if err := s.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if s.persisted != 2 {
		t.Errorf("persisted = %d, want 2", s.persisted)
	}

	_, msgs, err := store.Load(s.header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("persisted messages = %d, want 2", len(msgs))
	}

	// A second persist with no new messages is a no-op.
	before := s.curLeaf
	if err := s.persist(); err != nil {
		t.Fatalf("persist (no-op): %v", err)
	}
	if s.curLeaf != before {
		t.Errorf("curLeaf changed on no-op persist: %q -> %q", before, s.curLeaf)
	}
}

// TestPersistAfterCompaction reproduces the crash where an automatic compaction
// shrinks agentCtx.Messages below the persisted cursor: an incremental
// Messages[persisted:] would panic with a slice-bounds error. persist() must
// instead re-save the flattened context and reset the cursor to the new length.
func TestPersistAfterCompaction(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{Model: "m", ProviderName: "p"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}

	// Persist a few turns so the cursor advances past what compaction will keep.
	for i := 0; i < 4; i++ {
		s.agentCtx.Messages = append(s.agentCtx.Messages,
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("q")}},
			agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("a")}},
		)
	}
	if err := s.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if s.persisted != 8 {
		t.Fatalf("persisted = %d, want 8 before compaction", s.persisted)
	}

	// Simulate the run loop compacting: Messages is rewritten to a shorter
	// summary + tail (here just a 2-message tail), and the loop signalled it via
	// compactionMsg (which sets s.compacted).
	s.agentCtx.Messages = agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("recent q")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("recent a")}},
	}
	s.compacted = true

	if err := s.persist(); err != nil {
		t.Fatalf("persist after compaction: %v", err)
	}
	if s.compacted {
		t.Error("compacted flag should be cleared after persist")
	}
	if s.persisted != 2 {
		t.Errorf("persisted = %d, want 2 (the compacted length)", s.persisted)
	}

	_, msgs, err := store.Load(s.header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("persisted messages = %d, want 2 (flattened compacted context)", len(msgs))
	}
}

func TestBuildConfigResolvesContextWindowAndMaxContext(t *testing.T) {
	store := newTestStore(t)
	mc, err := config.ParseMaxContext("50%")
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := newRunSessionWithStore(store, Options{
		Model:        "gemini-4-neon",
		ProviderName: "google",
		MaxContext:   mc,
	})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	cfg := s.buildConfig()
	if cfg.ContextWindow != 1_000_000 {
		t.Errorf("cfg.ContextWindow = %d, want 1000000", cfg.ContextWindow)
	}
	if cfg.Compaction.MaxContext != 500_000 {
		t.Errorf("cfg.Compaction.MaxContext = %d, want 500000", cfg.Compaction.MaxContext)
	}
}

func TestSanitizeInterruptedMessages(t *testing.T) {
	user := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent("hi")},
	}
	tc1 := agentcore.ToolCallContent{Type: agentcore.ContentTypeToolCall, ID: "call_1", Name: "bash"}
	tc2 := agentcore.ToolCallContent{Type: agentcore.ContentTypeToolCall, ID: "call_2", Name: "read_file"}

	// Case 1: Assistant message with only a dangling tool call -> dropped entirely.
	onlyDangling := agentcore.MessageList{
		user,
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{tc1},
		},
	}
	got1 := sanitizeInterruptedMessages(onlyDangling)
	if len(got1) != 1 {
		t.Fatalf("onlyDangling len = %d, want 1", len(got1))
	}

	// Case 2: Assistant message with text + dangling tool call -> text kept, tool call stripped.
	mixed := agentcore.MessageList{
		user,
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewTextContent("partial"), tc1},
		},
	}
	got2 := sanitizeInterruptedMessages(mixed)
	if len(got2) != 2 {
		t.Fatalf("mixed len = %d, want 2", len(got2))
	}
	asst2 := got2[1].(agentcore.AssistantMessage)
	if len(asst2.Content) != 1 || agentcore.ContentToText(asst2.Content) != "partial" {
		t.Fatalf("mixed sanitized content = %+v, want single partial text", asst2.Content)
	}

	// Case 3: Partial batch where call_1 has a ToolResultMessage and call_2 is dangling -> keep call_1, drop call_2.
	partialBatch := agentcore.MessageList{
		user,
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{tc1, tc2},
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call_1",
			ToolName:   "bash",
		},
	}
	got3 := sanitizeInterruptedMessages(partialBatch)
	if len(got3) != 3 {
		t.Fatalf("partialBatch len = %d, want 3", len(got3))
	}
	asst3 := got3[1].(agentcore.AssistantMessage)
	if len(asst3.Content) != 1 || asst3.ToolCalls()[0].ID != "call_1" {
		t.Fatalf("partialBatch sanitized tool calls = %+v, want only call_1", asst3.Content)
	}

	// Case 4: Completed tool turn -> preserved untouched.
	complete := agentcore.MessageList{
		user,
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{tc1},
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call_1",
			ToolName:   "bash",
		},
	}
	got4 := sanitizeInterruptedMessages(complete)
	if len(got4) != 3 || len(got4[1].(agentcore.AssistantMessage).ToolCalls()) != 1 {
		t.Fatalf("complete turn should remain untouched, got %+v", got4)
	}
}

func TestTUIResumeSDKBranchedSessionUsesActiveBranchOnly(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC()
	if _, err := store.Public().Create(pubsession.Header{
		Version: pubsession.SchemaVersion, ID: "sdk-branched", CreatedAt: now, UpdatedAt: now, Model: "m", Provider: "p",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Public().Append("sdk-branched",
		pubsession.Entry{ID: "u1", ParentID: "", Timestamp: now, Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "root msg"}}}},
		pubsession.Entry{ID: "a_old", ParentID: "u1", Timestamp: now.Add(time.Second), Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleAssistant, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "abandoned branch reply"}}}},
		pubsession.Entry{ID: "u_new", ParentID: "u1", Timestamp: now.Add(2 * time.Second), Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "active follow-up"}}}},
	); err != nil {
		t.Fatal(err)
	}

	s, history, err := newRunSessionWithStore(store, Options{ResumeID: "sdk-branched"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("TUI resumed history len = %d, want 2 (active branch only)", len(history))
	}
	if s.curLeaf != "u_new" {
		t.Errorf("curLeaf = %q, want u_new", s.curLeaf)
	}
	//Verify SDK Resume can read it consistently too.
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("SPARROW_HOME", t.TempDir())
	sdkSess, err := agent.Resume(context.Background(), store.Public(), "sdk-branched", agent.WithoutTools())
	if err != nil {
		t.Fatalf("agent.Resume: %v", err)
	}
	defer sdkSess.Close()
	if sdkSess.LeafID() != "u_new" {
		t.Errorf("SDK LeafID = %q, want u_new", sdkSess.LeafID())
	}
}

func TestTUIAutoCompactionNonDestructivePreservesBranches(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{Model: "m", ProviderName: "p"})
	if err != nil {
		t.Fatal(err)
	}

	s.agentCtx.Messages = agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("root")}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("side-branch")}},
	}
	if err := s.persist(); err != nil {
		t.Fatal(err)
	}
	sideLeaf := s.curLeaf

	// Reset cursor to first entry and continue on main branch.
	rootID := s.msgEntryIDs[0]
	s.curLeaf = rootID
	s.msgEntryIDs = s.msgEntryIDs[:1]
	s.persisted = 1
	s.agentCtx.Messages = agentcore.MessageList{
		s.agentCtx.Messages[0],
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("main-1")}},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("main-2-unsaved")}},
	}

	res := &compaction.CompactionResult{
		Summary:        "tui-compacted-summary",
		FirstKeptIndex: 2,
		TokensBefore:   10000,
	}
	now := time.Now().UTC().UnixMilli()
	s.handleCompacted(s.agentCtx.Messages, res, now)
	s.agentCtx.Messages = res.RebuildContext(s.agentCtx.Messages, now)

	// Run persist() after compaction; it must be a no-op and NOT overwrite the file.
	if err := s.persist(); err != nil {
		t.Fatalf("persist after handleCompacted: %v", err)
	}

	tr, err := store.Public().Get(s.header.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawSide, sawComp bool
	for _, e := range tr.Entries {
		if e.ID == sideLeaf {
			sawSide = true
		}
		if e.Type == pubsession.EntryTypeCompaction && e.Compaction != nil && strings.Contains(e.Compaction.Summary, "tui-compacted-summary") {
			sawComp = true
		}
	}
	if !sawSide || !sawComp {
		t.Errorf("expected non-destructive compaction (%v) and preserved side branch (%v)", sawComp, sawSide)
	}
}

type capturingTUIProvider struct {
	lastReq provider.CompletionRequest
}

func (c *capturingTUIProvider) Name() string             { return "openai" }
func (c *capturingTUIProvider) Models() []provider.Model { return nil }
func (c *capturingTUIProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	c.lastReq = req
	s := provider.NewAssistantMessageEventStream(0)
	msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn}
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s, nil
}

func TestTUIBuildConfigModelParamsAndImageLimits(t *testing.T) {
	f64 := func(v float64) *float64 { return &v }
	store := newTestStore(t)
	prov := &capturingTUIProvider{}
	entry := &config.ModelConfig{
		ID:            "gw-vision",
		BaseURL:       "https://gw.example/v1",
		Protocol:      "openai",
		ThinkingLevel: "off",
		SamplingParamsByThinkingLevel: map[string]pubconfig.SamplingParams{
			"off":  {Temperature: f64(0.15), TopP: f64(0.9)},
			"high": {Temperature: f64(0.7)},
		},
		Compaction: &pubconfig.CompactionBudget{
			MaxContext: pubconfig.IntVal(75_000),
			Reserved:   pubconfig.StringVal("10%"),
		},
		ImageLimits: &pubconfig.ImageInputLimits{MaxWidthPx: 80},
	}
	s, _, err := newRunSessionWithStore(store, Options{
		Model:              "gw-vision",
		ProviderName:       "openai",
		Provider:           prov,
		BaseURL:            "https://gw.example/v1",
		Protocol:           "openai",
		DefaultBaseURL:     "https://gw.example/v1",
		DefaultProtocol:    "openai",
		Models:             []config.ModelConfig{*entry},
		ActiveModelEntry:   entry,
		ContextWindow:      100_000,
		CheckpointReserved: pubconfig.IntVal(20_000),
		ThinkingLevel:      agentcore.ThinkingOff,
	})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}

	cfg := s.buildConfig()
	if cfg.Temperature == nil || *cfg.Temperature != 0.15 || cfg.TopP == nil || *cfg.TopP != 0.9 {
		t.Fatalf("initial sampling = (%v, %v), want (0.15, 0.9)", cfg.Temperature, cfg.TopP)
	}
	if cfg.Compaction.MaxContext != 75_000 || cfg.Compaction.ReserveTokens != 10_000 {
		t.Fatalf("compaction = %+v, want (max=75000, res=10000)", cfg.Compaction)
	}

	// Outbound image scaling must leave s.agentCtx.Messages and persisted .jsonl untouched.
	img := image.NewRGBA(image.Rect(0, 0, 240, 120))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	origB64 := base64.StdEncoding.EncodeToString(buf.Bytes())
	s.agentCtx.Messages = agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content: agentcore.ContentList{
				agentcore.ImageContent{Type: agentcore.ContentTypeImage, Data: origB64, MimeType: "image/png"},
			},
		},
	}
	if err := s.persist(); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Stream(context.Background(), s.live.Model, provider.LlmContext{Messages: s.agentCtx.Messages}, provider.StreamConfig{}); err != nil {
		t.Fatalf("cfg.Stream: %v", err)
	}
	sentB64 := prov.lastReq.Context.Messages[0].(agentcore.UserMessage).Content[0].(agentcore.ImageContent).Data
	if sentB64 == origB64 {
		t.Fatal("expected outbound TUI image to be downscaled")
	}
	if got := s.agentCtx.Messages[0].(agentcore.UserMessage).Content[0].(agentcore.ImageContent).Data; got != origB64 {
		t.Fatal("TUI agentCtx image was mutated")
	}
	_, loaded, err := store.Load(s.header.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded[0].(agentcore.UserMessage).Content[0].(agentcore.ImageContent).Data; got != origB64 {
		t.Fatal("persisted TUI JSONL image was mutated")
	}

	// /think updates next buildConfig sampling params.
	s.live.ThinkingLevel = agentcore.ThinkingHigh
	cfg2 := s.buildConfig()
	if cfg2.Temperature == nil || *cfg2.Temperature != 0.7 || cfg2.TopP != nil {
		t.Fatalf("after think=high sampling = (%v, %v), want (0.7, nil)", cfg2.Temperature, cfg2.TopP)
	}

	// Switching to a heuristic model clears model-level overrides and keeps global CheckpointReserved.
	if _, ok := prompts.SwitchModel(s.live, s.creds, "deepseek-flash"); !ok {
		t.Fatal("SwitchModel(deepseek-flash) failed")
	}
	cfg3 := s.buildConfig()
	if cfg3.Temperature != nil || cfg3.TopP != nil {
		t.Fatalf("after heuristic switch sampling = (%v, %v), want (nil, nil)", cfg3.Temperature, cfg3.TopP)
	}
	if cfg3.Compaction.ReserveTokens != 20_000 {
		t.Fatalf("after heuristic switch reserve = %d, want global 20000", cfg3.Compaction.ReserveTokens)
	}
}

func TestApproveIsSessionOnly(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	for _, approve := range []bool{true, false} {
		s, _, err := newRunSessionWithStore(newTestStore(t), Options{Model: "m", ProviderName: "p", Approve: approve})
		if err != nil {
			t.Fatal(err)
		}
		cmd, ok := s.slash.Lookup("trust")
		if !ok || s.trust.IsTrusted(s.cwd) != approve || strings.Contains(cmd.Action("status"), "trusted (this session only)") != approve {
			t.Fatal("inconsistent trust", approve)
		}
	}
}

func TestSeedTranscriptRebuildsToolCardsCollapsedByDefault(t *testing.T) {
	history := agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent("list files")},
		},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{
				agentcore.NewToolCallContent("c1", "bash", []byte(`{"command":"ls -la"}`)),
				agentcore.NewToolCallContent("c2", "read", []byte(`{"path":"missing.go"}`)),
			},
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "c1",
			ToolName:   "bash",
			Content:    agentcore.ContentList{agentcore.NewTextContent("a.go\nb.go")},
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "c2",
			ToolName:   "read",
			IsError:    true,
			Content:    agentcore.ContentList{agentcore.NewTextContent("not found")},
		},
	}

	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 30)
	seedTranscript(&tr, history)

	var cards []*toolCard
	for i := range tr.blocks {
		if tr.blocks[i].role == roleTool && tr.blocks[i].card != nil {
			cards = append(cards, tr.blocks[i].card)
		}
	}
	if len(cards) != 2 {
		t.Fatalf("replayed cards = %d, want 2", len(cards))
	}
	out := stripANSI(tr.renderAll())
	if !strings.Contains(out, "bash(ls -la)") {
		t.Errorf("rendered replay missing bash card header:\n%s", out)
	}
	if strings.Contains(out, "a.go") {
		t.Errorf("replayed success card should hide its output until expanded:\n%s", out)
	}
	if strings.Contains(out, "ctrl+o") {
		t.Errorf("replayed card should not carry a Ctrl+O hint row:\n%s", out)
	}
	// A failed card keeps the first row of its error visible while collapsed: the
	// colored marker alone is too little to act on.
	if !strings.Contains(out, "not found") {
		t.Errorf("replayed failed card should keep its error row visible:\n%s", out)
	}
	for _, card := range cards {
		card.expanded = true
	}
	tr.reflow()
	expanded := stripANSI(tr.renderAll())
	for _, want := range []string{"a.go", "not found"} {
		if !strings.Contains(expanded, want) {
			t.Errorf("expanded replay missing %q:\n%s", want, expanded)
		}
	}
}
