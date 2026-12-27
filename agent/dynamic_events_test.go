package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestEventsV2SubscribeAndCacheTokensAnthropic(t *testing.T) {
	hermetic(t)

	var (
		mu       sync.Mutex
		requests []map[string]any
		turn     int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		turn++
		cur := turn
		requests = append(requests, req)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		send := func(event string, payload any) {
			b, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
			if flusher != nil {
				flusher.Flush()
			}
		}

		if cur == 1 {
			send("message_start", map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id":    "msg_ant_1",
					"model": "claude-sonnet-4-6",
					"usage": map[string]any{
						"input_tokens":                100,
						"output_tokens":               1,
						"cache_read_input_tokens":     80,
						"cache_creation_input_tokens": 20,
					},
				},
			})
			send("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         0,
				"content_block": map[string]any{"type": "thinking", "thinking": ""},
			})
			send("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{"type": "thinking_delta", "thinking": "deep thought"},
			})
			send("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{"type": "signature_delta", "signature": "sig-ant-1"},
			})
			send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
			send("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         1,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
			send("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": 1,
				"delta": map[string]any{"type": "text_delta", "text": "hello from claude"},
			})
			send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 1})
			send("message_delta", map[string]any{
				"type":  "message_delta",
				"delta": map[string]any{"stop_reason": "end_turn"},
				"usage": map[string]any{"output_tokens": 25},
			})
			send("message_stop", map[string]any{"type": "message_stop"})
			return
		}

		if cur == 2 {
			// Same-model Turn 2: return plain text; test asserts Turn 1's thinking block was preserved!
			send("message_start", map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id":    "msg_ant_same",
					"model": "claude-sonnet-4-6",
					"usage": map[string]any{"input_tokens": 60, "output_tokens": 1},
				},
			})
			send("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         0,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
			send("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{"type": "text_delta", "text": "same model ok"},
			})
			send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
			send("message_delta", map[string]any{
				"type":  "message_delta",
				"delta": map[string]any{"stop_reason": "end_turn"},
				"usage": map[string]any{"output_tokens": 10},
			})
			send("message_stop", map[string]any{"type": "message_stop"})
			return
		}

		// Turn 3 after SetModel: return plain text.
		send("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":    "msg_ant_2",
				"model": "claude-opus-4-8",
				"usage": map[string]any{"input_tokens": 50, "output_tokens": 1},
			},
		})
		send("content_block_start", map[string]any{
			"type":          "content_block_start",
			"index":         0,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		send("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": 0,
			"delta": map[string]any{"type": "text_delta", "text": "switched ok"},
		})
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		send("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn"},
			"usage": map[string]any{"output_tokens": 10},
		})
		send("message_stop", map[string]any{"type": "message_stop"})
	}))
	defer srv.Close()

	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := agent.New(
		agent.WithModel("claude-sonnet-4-6"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("anthropic"),
		agent.WithAPIKey("test-key"),
		agent.WithContextWindow(100000),
		agent.WithoutTools(),
		agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	defer sess.Close()

	// Panicking subscriber must be isolated and not disrupt other listeners or settle.
	unsubPanic := sess.Subscribe(func(agent.Event) {
		panic("subscriber panic should be isolated")
	})
	defer unsubPanic()

	var (
		evMu          sync.Mutex
		subEvents     []agent.Event
		settledIsIdle bool
	)
	unsub := sess.Subscribe(func(ev agent.Event) {
		evMu.Lock()
		subEvents = append(subEvents, ev)
		if _, ok := ev.(agent.AgentSettledEvent); ok {
			settledIsIdle = !sess.IsRunning()
		}
		evMu.Unlock()
	})

	reply, err := sess.Prompt(context.Background(), "turn 1")
	if err != nil {
		t.Fatalf("Prompt turn 1: %v", err)
	}
	if reply != "hello from claude" {
		t.Fatalf("reply = %q, want hello from claude", reply)
	}

	evMu.Lock()
	evs := append([]agent.Event(nil), subEvents...)
	wasIdleOnSettled := settledIsIdle
	evMu.Unlock()

	if !wasIdleOnSettled {
		t.Fatal("IsRunning() must be false by the time AgentSettledEvent is emitted")
	}

	var (
		sawStart   bool
		sawEnd     bool
		sawSettled bool
		sawUsage   *agent.UsageEvent
		turnID     string
		msgID      string
	)
	for _, ev := range evs {
		switch e := ev.(type) {
		case agent.AgentStartEvent:
			sawStart = true
		case agent.MessageDeltaEvent:
			if e.TurnID == "" || e.MessageID == "" {
				t.Fatalf("MessageDeltaEvent missing TurnID/MessageID: %+v", e)
			}
			turnID = e.TurnID
			msgID = e.MessageID
		case agent.UsageEvent:
			cp := e
			sawUsage = &cp
		case agent.AgentEndEvent:
			sawEnd = true
		case agent.AgentSettledEvent:
			sawSettled = true
			if e.Reason != "completed" || e.FinalText != "hello from claude" || e.TurnCount != 1 {
				t.Fatalf("unexpected AgentSettledEvent: %+v", e)
			}
			if e.Usage.CacheReadTokens != 80 || e.Usage.CacheWriteTokens != 20 {
				t.Fatalf("AgentSettledEvent usage missing cache tokens: %+v", e.Usage)
			}
		}
	}
	if !sawStart || !sawEnd || !sawSettled || sawUsage == nil {
		t.Fatalf("missing lifecycle events: start=%v end=%v settled=%v usage=%v", sawStart, sawEnd, sawSettled, sawUsage != nil)
	}
	if sawUsage.TurnID != turnID || sawUsage.MessageID != msgID {
		t.Fatalf("UsageEvent IDs (%q,%q) != delta IDs (%q,%q)", sawUsage.TurnID, sawUsage.MessageID, turnID, msgID)
	}
	if sawUsage.Usage.CacheReadTokens != 80 || sawUsage.Usage.CacheWriteTokens != 20 || sawUsage.Usage.ContextWindowTokens != 100000 {
		t.Fatalf("UsageEvent cache/window mismatch: %+v", sawUsage.Usage)
	}

	// Unsubscribe stops further delivery.
	unsub()
	countBefore := len(evs)

	// Same-model Turn 2: thinking block + signature MUST be preserved verbatim.
	replySame, err := sess.Prompt(context.Background(), "turn 2 same model")
	if err != nil {
		t.Fatalf("Prompt turn 2 same model: %v", err)
	}
	if replySame != "same model ok" {
		t.Fatalf("replySame = %q, want same model ok", replySame)
	}
	mu.Lock()
	reqSameBytes, _ := json.Marshal(requests[1])
	mu.Unlock()
	if !strings.Contains(string(reqSameBytes), "deep thought") {
		t.Fatalf("same-model turn unexpectedly stripped thinking block: %s", reqSameBytes)
	}

	// Switch model + thinking level and run turn 3: Clean Model Switching must
	// strip turn 1's thinking block from outbound request while keeping disk intact.
	if err := sess.SetModel("claude-opus-4-8", agent.WithModelBaseURL(srv.URL, "anthropic")); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if err := sess.SetThinkingLevel("high"); err != nil {
		t.Fatalf("SetThinkingLevel: %v", err)
	}
	if sess.Model() != "claude-opus-4-8" || sess.ThinkingLevel() != "high" {
		t.Fatalf("after switch: model=%q thinking=%q", sess.Model(), sess.ThinkingLevel())
	}

	reply2, err := sess.Prompt(context.Background(), "turn 3 switched")
	if err != nil {
		t.Fatalf("Prompt turn 3: %v", err)
	}
	if reply2 != "switched ok" {
		t.Fatalf("reply2 = %q, want switched ok", reply2)
	}

	evMu.Lock()
	if len(subEvents) != countBefore {
		evMu.Unlock()
		t.Fatalf("unsubscribed listener still received events: %d -> %d", countBefore, len(subEvents))
	}
	evMu.Unlock()

	// Verify outbound request 3 stripped the previous model's thinking block.
	mu.Lock()
	req3Bytes, _ := json.Marshal(requests[2])
	mu.Unlock()
	if strings.Contains(string(req3Bytes), "deep thought") {
		t.Fatalf("Clean Model Switching failed to strip prior model's thinking block: %s", req3Bytes)
	}

	// Verify disk JSONL kept original thinking block, cache usage, model_change, and thinking_level_change.
	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatal(err)
	}
	var sawDiskThinking, sawDiskCache, sawModelChange, sawThinkingChange bool
	for _, e := range tr.Entries {
		switch e.Type {
		case session.EntryTypeMessage:
			if e.Message != nil {
				for _, b := range e.Message.Content {
					if b.Type == session.ContentTypeThinking && b.Thinking == "deep thought" {
						sawDiskThinking = true
					}
				}
				if e.Message.Usage != nil && e.Message.Usage.CacheReadTokens == 80 && e.Message.Usage.CacheWriteTokens == 20 {
					sawDiskCache = true
				}
			}
		case session.EntryTypeModelChange:
			if e.ModelChange != nil && e.ModelChange.Model == "claude-opus-4-8" {
				sawModelChange = true
			}
		case session.EntryTypeThinkingLevelChange:
			if e.ThinkingLevelChange != nil && e.ThinkingLevelChange.Level == "high" {
				sawThinkingChange = true
			}
		}
	}
	if !sawDiskThinking || !sawDiskCache || !sawModelChange || !sawThinkingChange {
		t.Fatalf("disk persistence mismatch: thinking=%v cache=%v modelChange=%v thinkingChange=%v",
			sawDiskThinking, sawDiskCache, sawModelChange, sawThinkingChange)
	}
}

func TestSetToolsIncrementalPersistenceAndResume(t *testing.T) {
	hermetic(t)

	srv := newMockLLMServer(t, func(_ recordedRequest) mockLLMResponse {
		return mockLLMResponse{Text: "ok"}
	})
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithTools("read", "grep", "bash"),
		agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	if _, err := sess.Prompt(context.Background(), "turn 1"); err != nil {
		t.Fatal(err)
	}
	leafBeforeToolChange := sess.LeafID()

	// Invalid tool name must fail and leave active tools intact.
	if err := sess.SetTools("+no_such_tool"); err == nil {
		t.Fatal("SetTools with unknown tool should error")
	}
	if !slices.Contains(sess.ToolNames(), "bash") {
		t.Fatalf("failed SetTools mutated active tools: %v", sess.ToolNames())
	}

	// Incremental disable "-bash".
	if err := sess.SetTools("-bash"); err != nil {
		t.Fatalf("SetTools(-bash): %v", err)
	}
	if slices.Contains(sess.ToolNames(), "bash") || !slices.Contains(sess.ToolNames(), "read") {
		t.Fatalf("after -bash: %v", sess.ToolNames())
	}

	// Enable all built-ins with "*", then remove bash & write.
	if err := sess.SetTools("*", "-bash", "-write"); err != nil {
		t.Fatalf("SetTools(*,-bash,-write): %v", err)
	}
	if slices.Contains(sess.ToolNames(), "bash") || slices.Contains(sess.ToolNames(), "write") || !slices.Contains(sess.ToolNames(), "edit") {
		t.Fatalf("after *,-bash,-write: %v", sess.ToolNames())
	}

	// Incremental add "+bash".
	if err := sess.SetTools("+bash"); err != nil {
		t.Fatalf("SetTools(+bash): %v", err)
	}
	if !slices.Contains(sess.ToolNames(), "bash") {
		t.Fatalf("after +bash: %v", sess.ToolNames())
	}

	// Restrict to read,grep and verify Resume restores exact tool set.
	if err := sess.SetTools("read", "grep"); err != nil {
		t.Fatalf("SetTools(read,grep): %v", err)
	}
	sessID := sess.ID()

	// SwitchLeaf back to leafBeforeToolChange restores original [read, grep, bash].
	if err := sess.SwitchLeaf(context.Background(), leafBeforeToolChange); err != nil {
		t.Fatalf("SwitchLeaf: %v", err)
	}
	if !slices.Contains(sess.ToolNames(), "bash") {
		t.Fatalf("SwitchLeaf did not restore earlier branch tools: %v", sess.ToolNames())
	}
	_ = sess.Close()

	// Resume at latest leaf (which has [read, grep]) without tool options.
	resumed, err := agent.Resume(context.Background(), store, sessID,
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer resumed.Close()

	gotNames := resumed.ToolNames()
	if len(gotNames) != 2 || !slices.Contains(gotNames, "read") || !slices.Contains(gotNames, "grep") {
		t.Fatalf("Resumed ToolNames = %v, want [read grep]", gotNames)
	}

	// Resume with explicit WithTools("read") must enforce it as an upper bound even after SwitchLeaf.
	resumedRestricted, err := agent.Resume(context.Background(), store, sessID,
		agent.WithBaseURL(srv.srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithTools("read"),
	)
	if err != nil {
		t.Fatalf("Resume(WithTools): %v", err)
	}
	defer resumedRestricted.Close()
	if err := resumedRestricted.SwitchLeaf(context.Background(), leafBeforeToolChange); err != nil {
		t.Fatalf("SwitchLeaf on restricted session: %v", err)
	}
	if slices.Contains(resumedRestricted.ToolNames(), "bash") || !slices.Contains(resumedRestricted.ToolNames(), "read") {
		t.Fatalf("SwitchLeaf widened Resume WithTools upper bound: %v", resumedRestricted.ToolNames())
	}
}

func TestStreamContentCompactAndConcurrentAppendUsage(t *testing.T) {
	hermetic(t)

	inFlight := make(chan struct{})
	releaseFlight := make(chan struct{})
	stopSrv := make(chan struct{})
	var (
		mu             sync.Mutex
		sawImagePart   bool
		summaryPrompts []string
		callCount      atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "data:image/png;base64,iVBORw0KGgo=") {
			mu.Lock()
			sawImagePart = true
			mu.Unlock()
		}
		var req openaiRequest
		_ = json.Unmarshal(raw, &req)

		isSummary := false
		for _, m := range req.Messages {
			txt := contentAsString(m.Content)
			if strings.Contains(txt, "<conversation>") {
				isSummary = true
				mu.Lock()
				summaryPrompts = append(summaryPrompts, txt)
				mu.Unlock()
			}
		}

		if callCount.Add(1) == 1 {
			close(inFlight)
			select {
			case <-releaseFlight:
			case <-r.Context().Done():
				return
			case <-stopSrv:
				return
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		reply := "ack " + strings.Repeat("z", 1200)
		if isSummary {
			reply = "manual compacted summary"
			var body map[string]any
			if json.Unmarshal(raw, &body) != nil || body["service_tier"] != "priority" || body["max_completion_tokens"] != float64(256) {
				t.Error("manual summary missing model settings")
			}
		}
		writeSSE(w, flusher, map[string]any{
			"id":      "c1",
			"model":   "mock-model",
			"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": reply}}},
		})
		writeSSE(w, flusher, map[string]any{
			"id":      "c1",
			"model":   "mock-model",
			"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
		})
		writeSSE(w, flusher, map[string]any{
			"id":      "c1",
			"model":   "mock-model",
			"choices": []any{},
			"usage": map[string]any{
				"prompt_tokens":     40,
				"completion_tokens": 12,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": 15,
				},
			},
		})
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer func() {
		close(stopSrv)
		srv.CloseClientConnections()
		srv.Close()
	}()

	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	var beforeCompactCalled atomic.Bool
	sess, err := agent.New(
		agent.WithModelConfig(config.ModelEntry{ID: "mock-model", MaxOutputTokens: 256, ServiceTier: "priority"}),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithContextWindow(0), // disable auto-compact so manual Compact runs deterministically
		agent.WithSessionStore(store),
		agent.WithHooks(agent.Hooks{
			BeforeCompact: func(_ context.Context, ev *agent.BeforeCompactEvent) (*agent.BeforeCompactResult, error) {
				if ev.Reason == "manual" && strings.Contains(ev.Instructions, "保留 API 签名") {
					beforeCompactCalled.Store(true)
				}
				return nil, nil
			},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	var (
		subMu          sync.Mutex
		usageEvents    []agent.UsageEvent
		compactStarted bool
		compactEnded   bool
	)
	sess.Subscribe(func(ev agent.Event) {
		subMu.Lock()
		defer subMu.Unlock()
		switch e := ev.(type) {
		case agent.UsageEvent:
			usageEvents = append(usageEvents, e)
		case agent.CompactionStartEvent:
			if e.Reason == "manual" {
				compactStarted = true
			}
		case agent.CompactionEndEvent:
			if e.Reason == "manual" && e.ErrorMessage == "" {
				compactEnded = true
			}
		}
	})

	// Launch StreamContent with image+text.
	runDone := make(chan error, 1)
	go func() {
		_, err := sess.StreamContent(context.Background(), []agent.ContentPart{
			agent.TextPart("inspect this " + strings.Repeat("m", 35000)),
			agent.ImagePart("iVBORw0KGgo=", "image/png"),
		}, nil)
		runDone <- err
	}()

	<-inFlight
	// While running: SetModel, SetThinkingLevel, SetTools, Compact must fail with ErrSessionBusy.
	if err := sess.SetModel("mock-model-2"); !errors.Is(err, agent.ErrSessionBusy) {
		t.Fatalf("SetModel while busy = %v, want ErrSessionBusy", err)
	}
	if err := sess.SetThinkingLevel("high"); !errors.Is(err, agent.ErrSessionBusy) {
		t.Fatalf("SetThinkingLevel while busy = %v, want ErrSessionBusy", err)
	}
	if err := sess.SetTools("*"); !errors.Is(err, agent.ErrSessionBusy) {
		t.Fatalf("SetTools while busy = %v, want ErrSessionBusy", err)
	}
	if _, err := sess.Compact(context.Background()); !errors.Is(err, agent.ErrSessionBusy) {
		t.Fatalf("Compact while busy = %v, want ErrSessionBusy", err)
	}
	// While running: AppendUsage MUST succeed concurrently without deadlock or ErrSessionBusy!
	if err := sess.AppendUsage(agent.UsageRecord{
		Source:          "subagent",
		InputTokens:     11,
		OutputTokens:    7,
		CacheReadTokens: 3,
		Metadata:        map[string]any{"task": "bg"},
	}); err != nil {
		t.Fatalf("AppendUsage while running: %v", err)
	}
	close(releaseFlight)
	if err := <-runDone; err != nil {
		t.Fatalf("StreamContent: %v", err)
	}

	mu.Lock()
	imgSeen := sawImagePart
	mu.Unlock()
	if !imgSeen {
		t.Fatal("mock provider did not receive ImagePart from StreamContent")
	}

	// Add more turns so manual Compact has messages older than KeepRecentTokens.
	for i := 0; i < 3; i++ {
		if _, err := sess.Prompt(context.Background(), strings.Repeat("k", 35000)); err != nil {
			t.Fatalf("Prompt %d: %v", i, err)
		}
	}

	compRes, err := sess.Compact(context.Background(), agent.WithCompactInstructions("保留 API 签名"))
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !beforeCompactCalled.Load() {
		t.Fatal("BeforeCompact hook was not called for manual Compact")
	}
	if !strings.Contains(compRes.Summary, "manual compacted summary") {
		t.Fatalf("Compact summary = %q, want manual compacted summary", compRes.Summary)
	}
	if compRes.Usage.InputTokens != 40 || compRes.Usage.CacheReadTokens != 15 {
		t.Fatalf("Compact usage mismatch: %+v", compRes.Usage)
	}

	subMu.Lock()
	cStart, cEnd := compactStarted, compactEnded
	uEvs := append([]agent.UsageEvent(nil), usageEvents...)
	subMu.Unlock()
	if !cStart || !cEnd {
		t.Fatalf("manual compaction events missing: start=%v end=%v", cStart, cEnd)
	}
	var sawSubagentUsage, sawCompactionUsage bool
	for _, ue := range uEvs {
		if ue.Source == "subagent" && ue.Usage.InputTokens == 11 {
			sawSubagentUsage = true
		}
		if ue.Source == "compaction" && ue.Usage.CacheReadTokens == 15 {
			sawCompactionUsage = true
		}
	}
	if !sawSubagentUsage || !sawCompactionUsage {
		t.Fatalf("UsageEvent sources missing: subagent=%v compaction=%v", sawSubagentUsage, sawCompactionUsage)
	}

	// Verify disk entries contain compaction, usage(subagent), usage(compaction), and image block.
	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatal(err)
	}
	var sawDiskCompaction, sawDiskSubUsage, sawDiskCompUsage, sawDiskImg bool
	for _, e := range tr.Entries {
		switch e.Type {
		case session.EntryTypeCompaction:
			sawDiskCompaction = true
		case session.EntryTypeUsage:
			if e.Usage != nil && e.Usage.Source == "subagent" {
				sawDiskSubUsage = true
			}
			if e.Usage != nil && e.Usage.Source == "compaction" {
				sawDiskCompUsage = true
			}
		case session.EntryTypeMessage:
			if e.Message != nil {
				for _, b := range e.Message.Content {
					if b.Type == session.ContentTypeImage && b.Data == "iVBORw0KGgo=" {
						sawDiskImg = true
					}
				}
			}
		}
	}
	if !sawDiskCompaction || !sawDiskSubUsage || !sawDiskCompUsage || !sawDiskImg {
		t.Fatalf("disk entries missing: compaction=%v subUsage=%v compUsage=%v img=%v",
			sawDiskCompaction, sawDiskSubUsage, sawDiskCompUsage, sawDiskImg)
	}
	_ = sess.Close()
}
