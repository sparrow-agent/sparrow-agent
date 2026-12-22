package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/session"
)

type openaiMessage struct {
	Role       string `json:"role"`
	Content    any    `json:"content"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls,omitempty"`
}

type openaiRequest struct {
	Model    string          `json:"model"`
	Messages []openaiMessage `json:"messages"`
}

// stripSystemReminders filters out ephemeral <system-reminder> user messages
// (e.g. DateReminderProvider) so tests can assert against the conversation
// messages directly.
func stripSystemReminders(msgs []openaiMessage) []openaiMessage {
	out := make([]openaiMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "user" && strings.Contains(contentAsString(m.Content), "<system-reminder>") {
			continue
		}
		out = append(out, m)
	}
	return out
}

// validateOpenAIToolPairs enforces the strict LLM wire contract: every
// assistant message with tool_calls must be immediately followed by tool
// messages covering every tool_call id.
func validateOpenAIToolPairs(msgs []openaiMessage) error {
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role != "assistant" || len(msgs[i].ToolCalls) == 0 {
			continue
		}
		answered := make(map[string]bool, len(msgs[i].ToolCalls))
		j := i + 1
		for j < len(msgs) && msgs[j].Role == "tool" {
			answered[msgs[j].ToolCallID] = true
			j++
		}
		for _, tc := range msgs[i].ToolCalls {
			if !answered[tc.ID] {
				return fmt.Errorf("message[%d] has unclosed tool_call %q (%s)", i, tc.ID, tc.Function.Name)
			}
		}
		i = j - 1
	}
	return nil
}

func writeSSE(w http.ResponseWriter, flusher http.Flusher, payload any) {
	b, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	if flusher != nil {
		flusher.Flush()
	}
}

func TestSessionStateMachineAndSentinels(t *testing.T) {
	hermetic(t)

	inRequest := make(chan struct{})
	releaseRequest := make(chan struct{})
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(inRequest)
			select {
			case <-releaseRequest:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		writeSSE(w, flusher, map[string]any{
			"id":      "chatcmpl-1",
			"model":   "mock-model",
			"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": "done"}}},
		})
		writeSSE(w, flusher, map[string]any{
			"id":      "chatcmpl-1",
			"model":   "mock-model",
			"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
		})
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer func() {
		close(releaseRequest)
		srv.CloseClientConnections()
		srv.Close()
	}()

	store := session.NewMemoryStore()
	sess, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	// Idle state checks.
	if sess.IsRunning() {
		t.Fatal("fresh session should not be running")
	}
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := sess.WaitForIdle(canceledCtx); err != nil {
		t.Fatalf("WaitForIdle on idle session with canceled ctx = %v, want nil", err)
	}
	sess.Abort() // no-op when idle
	if err := sess.Steer(context.Background(), "hi"); !errors.Is(err, agent.ErrSessionIdle) {
		t.Fatalf("Steer while idle = %v, want ErrSessionIdle", err)
	}
	if err := sess.FollowUp(context.Background(), "hi"); !errors.Is(err, agent.ErrSessionIdle) {
		t.Fatalf("FollowUp while idle = %v, want ErrSessionIdle", err)
	}

	// Start active run.
	runDone := make(chan error, 1)
	go func() {
		_, err := sess.Prompt(context.Background(), "hello")
		runDone <- err
	}()

	<-inRequest
	if !sess.IsRunning() {
		t.Fatal("session should report IsRunning() == true during active prompt")
	}

	// Concurrent Prompt / Stream / StreamEvents / SwitchLeaf must fail fast with ErrSessionBusy.
	if _, err := sess.Prompt(context.Background(), "concurrent"); !errors.Is(err, agent.ErrSessionBusy) {
		t.Fatalf("concurrent Prompt = %v, want ErrSessionBusy", err)
	}
	if _, err := sess.Stream(context.Background(), "concurrent", nil); !errors.Is(err, agent.ErrSessionBusy) {
		t.Fatalf("concurrent Stream = %v, want ErrSessionBusy", err)
	}
	if _, err := sess.StreamEvents(context.Background(), "concurrent", nil); !errors.Is(err, agent.ErrSessionBusy) {
		t.Fatalf("concurrent StreamEvents = %v, want ErrSessionBusy", err)
	}
	if err := sess.SwitchLeaf(context.Background(), ""); !errors.Is(err, agent.ErrSessionBusy) {
		t.Fatalf("concurrent SwitchLeaf = %v, want ErrSessionBusy", err)
	}

	// WaitForIdle times out cleanly while still running.
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelShort()
	if err := sess.WaitForIdle(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitForIdle timeout = %v, want DeadlineExceeded", err)
	}

	// ContentPart validation while running.
	if err := sess.SteerContent(context.Background(), nil); err == nil {
		t.Fatal("SteerContent(nil) should fail validation")
	}
	if err := sess.SteerContent(context.Background(), []agent.ContentPart{agent.TextPart("   ")}); err == nil {
		t.Fatal("SteerContent(whitespace) should fail validation")
	}
	if err := sess.SteerContent(context.Background(), []agent.ContentPart{agent.ImagePart("", "image/png")}); err == nil {
		t.Fatal("SteerContent(empty image data) should fail validation")
	}
	if err := sess.SteerContent(context.Background(), []agent.ContentPart{agent.ImagePart("abc", "text/plain")}); err == nil {
		t.Fatal("SteerContent(non-image mime) should fail validation")
	}
	if err := sess.SteerContent(context.Background(), []agent.ContentPart{{Type: "audio"}}); err == nil {
		t.Fatal("SteerContent(unknown type) should fail validation")
	}

	// Enqueue unconsumed messages then Abort; they must be cleared and not persisted.
	if err := sess.Steer(context.Background(), "should-be-cleared-steer"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if err := sess.FollowUp(context.Background(), "should-be-cleared-followup"); err != nil {
		t.Fatalf("FollowUp: %v", err)
	}

	sess.Abort()
	if err := sess.WaitForIdle(context.Background()); err != nil {
		t.Fatalf("WaitForIdle after Abort = %v, want nil", err)
	}
	if sess.IsRunning() {
		t.Fatal("session should be idle after WaitForIdle returns")
	}
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("aborted Prompt err = %v, want context.Canceled", err)
	}

	// Verify cleared queue items were NOT persisted.
	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	for _, e := range tr.Entries {
		if e.Message != nil {
			txt := e.Message.Text()
			if strings.Contains(txt, "should-be-cleared") {
				t.Fatalf("aborted queued message leaked to disk: %q", txt)
			}
		}
	}

	// Close() during an active run must abort and wait for settle before returning.
	inReq2 := make(chan struct{})
	stopSrv2 := make(chan struct{})
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inReq2)
		select {
		case <-r.Context().Done():
		case <-stopSrv2:
		}
	}))
	defer func() {
		close(stopSrv2)
		srv2.CloseClientConnections()
		srv2.Close()
	}()

	sess2, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv2.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
	)
	if err != nil {
		t.Fatalf("agent.New sess2: %v", err)
	}
	run2Done := make(chan error, 1)
	go func() {
		_, err := sess2.Prompt(context.Background(), "block forever")
		run2Done <- err
	}()
	<-inReq2
	if err := sess2.Close(); err != nil {
		t.Fatalf("Close during run: %v", err)
	}
	if sess2.IsRunning() {
		t.Fatal("sess2 must not be running after Close returns")
	}
	if err := <-run2Done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run2 err = %v, want context.Canceled", err)
	}
	// Idempotent second Close.
	if err := sess2.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	// Closed session rejects all operations with ErrSessionClosed.
	if _, err := sess2.Prompt(context.Background(), "after close"); !errors.Is(err, agent.ErrSessionClosed) {
		t.Fatalf("Prompt after Close = %v, want ErrSessionClosed", err)
	}
	if err := sess2.Steer(context.Background(), "after close"); !errors.Is(err, agent.ErrSessionClosed) {
		t.Fatalf("Steer after Close = %v, want ErrSessionClosed", err)
	}
	if err := sess2.FollowUp(context.Background(), "after close"); !errors.Is(err, agent.ErrSessionClosed) {
		t.Fatalf("FollowUp after Close = %v, want ErrSessionClosed", err)
	}
	if err := sess2.SwitchLeaf(context.Background(), ""); !errors.Is(err, agent.ErrSessionClosed) {
		t.Fatalf("SwitchLeaf after Close = %v, want ErrSessionClosed", err)
	}
	if err := sess2.WaitForIdle(context.Background()); err != nil {
		t.Fatalf("WaitForIdle after Close = %v, want nil", err)
	}

	_ = sess.Close()
}

func TestSteerAndFollowUpSemantics(t *testing.T) {
	hermetic(t)

	var (
		mu       sync.Mutex
		requests []openaiRequest
	)
	turn := 0
	secondTurnStarted := make(chan struct{})
	releaseSecondTurn := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req openaiRequest
		_ = json.Unmarshal(raw, &req)

		mu.Lock()
		turn++
		cur := turn
		requests = append(requests, req)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		switch cur {
		case 1:
			// Turn 1: emit a tool call so Steer can be injected during tool execution.
			writeSSE(w, flusher, map[string]any{
				"id":    "chatcmpl-1",
				"model": "mock-model",
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    "tc_steer_1",
							"type":  "function",
							"function": map[string]any{
								"name":      "trigger_steer",
								"arguments": `{}`,
							},
						}},
					},
				}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "chatcmpl-1",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}},
			})
		case 2:
			// Turn 2: wait so test can enqueue FollowUp before this turn finishes.
			close(secondTurnStarted)
			<-releaseSecondTurn
			writeSSE(w, flusher, map[string]any{
				"id":      "chatcmpl-2",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": "steered-reply"}}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "chatcmpl-2",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
			})
		default:
			// Turn 3: answers the FollowUp.
			writeSSE(w, flusher, map[string]any{
				"id":      "chatcmpl-3",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": "followup-final"}}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "chatcmpl-3",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
			})
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	var sess *agent.Session
	steerTool := agent.Tool{
		Name:        "trigger_steer",
		Description: "enqueues a steer message while running",
		Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
		Execute: func(ctx context.Context, _ agent.ToolCall, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			if err := sess.Steer(ctx, "pivot to plan B"); err != nil {
				return agent.ToolResult{}, err
			}
			return agent.ToolResult{
				Content: []agent.ToolResultContent{{Type: agent.ToolResultContentText, Text: "tool-ok"}},
			}, nil
		},
	}

	sess, err = agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithCustomTools(steerTool),
		agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	defer sess.Close()

	type promptRes struct {
		text string
		err  error
	}
	done := make(chan promptRes, 1)
	go func() {
		text, err := sess.Prompt(context.Background(), "start task")
		done <- promptRes{text: text, err: err}
	}()

	// Wait until turn 2 is in flight, then enqueue a multimodal FollowUp.
	<-secondTurnStarted
	if err := sess.FollowUpContent(context.Background(), []agent.ContentPart{
		agent.TextPart("and summarize this image"),
		agent.ImagePart("iVBORw0KGgo=", "image/png"),
	}); err != nil {
		t.Fatalf("FollowUpContent: %v", err)
	}
	close(releaseSecondTurn)

	res := <-done
	if res.err != nil {
		t.Fatalf("Prompt: %v", res.err)
	}
	if res.text != "followup-final" {
		t.Fatalf("final text = %q, want followup-final", res.text)
	}

	mu.Lock()
	reqs := append([]openaiRequest(nil), requests...)
	mu.Unlock()

	if len(reqs) != 3 {
		t.Fatalf("request count = %d, want 3", len(reqs))
	}

	// Request 2 must have: user("start task") -> assistant(tool_call) -> tool("tool-ok") -> user("pivot to plan B").
	req2 := reqs[1]
	if err := validateOpenAIToolPairs(req2.Messages); err != nil {
		t.Fatalf("req2 invalid tool pairs: %v", err)
	}
	msgs2 := stripSystemReminders(req2.Messages)
	last2 := msgs2[len(msgs2)-1]
	if last2.Role != "user" || !strings.Contains(contentAsString(last2.Content), "pivot to plan B") {
		t.Fatalf("req2 last message = %+v, want steer user message", last2)
	}

	// Request 3 must end with the FollowUp message.
	req3 := reqs[2]
	msgs3 := stripSystemReminders(req3.Messages)
	last3 := msgs3[len(msgs3)-1]
	if last3.Role != "user" || !strings.Contains(contentAsString(last3.Content), "and summarize this image") {
		t.Fatalf("req3 last message = %+v, want follow-up user message", last3)
	}

	// Verify both Steer and FollowUp messages are persisted on disk.
	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	var sawSteer, sawFollowUp bool
	for _, e := range tr.Entries {
		if e.Message != nil {
			txt := e.Message.Text()
			if strings.Contains(txt, "pivot to plan B") {
				sawSteer = true
			}
			if strings.Contains(txt, "and summarize this image") {
				sawFollowUp = true
			}
		}
	}
	if !sawSteer || !sawFollowUp {
		t.Fatalf("disk persistence missing queued messages: steer=%v followUp=%v", sawSteer, sawFollowUp)
	}
}

func TestAbortMidToolBatchRepairsAndResumesCleanly(t *testing.T) {
	hermetic(t)

	var (
		mu             sync.Mutex
		turn           int
		validationErrs []error
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req openaiRequest
		_ = json.Unmarshal(raw, &req)

		mu.Lock()
		turn++
		cur := turn
		if err := validateOpenAIToolPairs(req.Messages); err != nil {
			validationErrs = append(validationErrs, fmt.Errorf("req %d: %w", cur, err))
			mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if cur == 1 {
			// Emit two sequential tool calls: tc_1 and tc_2.
			writeSSE(w, flusher, map[string]any{
				"id":    "chatcmpl-batch",
				"model": "mock-model",
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{
								"index": 0,
								"id":    "tc_1",
								"type":  "function",
								"function": map[string]any{
									"name":      "step_abort",
									"arguments": `{"step":1}`,
								},
							},
							map[string]any{
								"index": 1,
								"id":    "tc_2",
								"type":  "function",
								"function": map[string]any{
									"name":      "step_second",
									"arguments": `{"step":2}`,
								},
							},
						},
					},
				}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "chatcmpl-batch",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}},
			})
		} else {
			writeSSE(w, flusher, map[string]any{
				"id":      "chatcmpl-ok",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": "continued-ok"}}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":      "chatcmpl-ok",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
			})
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	var sess *agent.Session
	var secondRan atomic.Bool
	stepAbort := agent.Tool{
		Name:          "step_abort",
		Description:   "runs first and aborts the session",
		Schema:        json.RawMessage(`{"type":"object","properties":{"step":{"type":"integer"}}}`),
		ExecutionMode: agent.ToolExecutionSequential,
		Execute: func(_ context.Context, _ agent.ToolCall, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			sess.Abort()
			return agent.ToolResult{
				Content: []agent.ToolResultContent{{Type: agent.ToolResultContentText, Text: "step1-done"}},
			}, nil
		},
	}
	stepSecond := agent.Tool{
		Name:          "step_second",
		Description:   "should be aborted before running",
		Schema:        json.RawMessage(`{"type":"object","properties":{"step":{"type":"integer"}}}`),
		ExecutionMode: agent.ToolExecutionSequential,
		Execute: func(_ context.Context, _ agent.ToolCall, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			secondRan.Store(true)
			return agent.ToolResult{
				Content: []agent.ToolResultContent{{Type: agent.ToolResultContentText, Text: "step2-done"}},
			}, nil
		},
	}

	sess, err = agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithCustomTools(stepAbort, stepSecond),
		agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	_, err = sess.Prompt(context.Background(), "run two steps")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("aborted batch Prompt err = %v, want context.Canceled", err)
	}
	if secondRan.Load() {
		t.Fatal("second tool should not have executed after Abort")
	}

	// Verify disk transcript has tool_result entries for both tc_1 and tc_2.
	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	resultsByID := map[string]*session.Message{}
	for _, e := range tr.Entries {
		if e.Type == session.EntryTypeMessage && e.Message != nil && e.Message.Role == session.RoleToolResult {
			resultsByID[e.Message.ToolCallID] = e.Message
		}
	}
	if resultsByID["tc_1"] == nil {
		t.Fatal("missing persisted toolResult for tc_1")
	}
	if resultsByID["tc_2"] == nil || !resultsByID["tc_2"].IsError {
		t.Fatalf("missing or non-error persisted toolResult for tc_2: %+v", resultsByID["tc_2"])
	}

	// Follow-up Prompt on the SAME session must succeed with valid tool pairs.
	reply, err := sess.Prompt(context.Background(), "continue on same session")
	if err != nil {
		t.Fatalf("Prompt after abort: %v", err)
	}
	if reply != "continued-ok" {
		t.Fatalf("reply = %q, want continued-ok", reply)
	}
	sessID := sess.ID()
	_ = sess.Close()

	// Resume from disk and Prompt again — must also pass strict validation.
	resumed, err := agent.Resume(context.Background(), store, sessID,
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithCustomTools(stepAbort, stepSecond),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer resumed.Close()

	reply2, err := resumed.Prompt(context.Background(), "continue after resume")
	if err != nil {
		t.Fatalf("Prompt after Resume: %v", err)
	}
	if reply2 != "continued-ok" {
		t.Fatalf("reply2 = %q, want continued-ok", reply2)
	}

	mu.Lock()
	errs := append([]error(nil), validationErrs...)
	mu.Unlock()
	if len(errs) > 0 {
		t.Fatalf("mock server detected invalid tool pairs: %v", errs)
	}
}

func TestAbortMidStreamPartialToolCallRepairsAndResumesCleanly(t *testing.T) {
	hermetic(t)

	var (
		mu             sync.Mutex
		turn           int
		validationErrs []error
	)
	partialSent := make(chan struct{})
	stopPartialSrv := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req openaiRequest
		_ = json.Unmarshal(raw, &req)

		mu.Lock()
		turn++
		cur := turn
		if err := validateOpenAIToolPairs(req.Messages); err != nil {
			validationErrs = append(validationErrs, fmt.Errorf("req %d: %w", cur, err))
			mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if cur == 1 {
			// Stream partial text + partial truncated JSON tool call, then stall until canceled.
			writeSSE(w, flusher, map[string]any{
				"id":      "chatcmpl-partial",
				"model":   "mock-model",
				"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": "working on it..."}}},
			})
			writeSSE(w, flusher, map[string]any{
				"id":    "chatcmpl-partial",
				"model": "mock-model",
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    "tc_partial_1",
							"type":  "function",
							"function": map[string]any{
								"name":      "dummy_tool",
								"arguments": `{"path":`,
							},
						}},
					},
				}},
			})
			close(partialSent)
			select {
			case <-r.Context().Done():
			case <-stopPartialSrv:
			}
			return
		}

		writeSSE(w, flusher, map[string]any{
			"id":      "chatcmpl-recovered",
			"model":   "mock-model",
			"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant", "content": "recovered-ok"}}},
		})
		writeSSE(w, flusher, map[string]any{
			"id":      "chatcmpl-recovered",
			"model":   "mock-model",
			"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
		})
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer func() {
		close(stopPartialSrv)
		srv.CloseClientConnections()
		srv.Close()
	}()

	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	sess, err := agent.New(
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
		agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	runDone := make(chan error, 1)
	go func() {
		_, err := sess.Prompt(context.Background(), "stream partial tool")
		runDone <- err
	}()

	<-partialSent
	// Give the client decoder a moment to process the SSE frame before aborting.
	time.Sleep(40 * time.Millisecond)
	sess.Abort()

	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-stream abort err = %v, want context.Canceled", err)
	}

	// Disk transcript must be valid and have an aborted toolResult for tc_partial_1.
	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatalf("store.Get after mid-stream abort: %v", err)
	}
	sawPartialResult := false
	for _, e := range tr.Entries {
		if e.Type == session.EntryTypeMessage && e.Message != nil &&
			e.Message.Role == session.RoleToolResult && e.Message.ToolCallID == "tc_partial_1" && e.Message.IsError {
			sawPartialResult = true
		}
	}
	if !sawPartialResult {
		t.Fatalf("expected repaired error toolResult for tc_partial_1 on disk; entries=%d", len(tr.Entries))
	}

	// Same session continues cleanly without 400.
	reply, err := sess.Prompt(context.Background(), "try again")
	if err != nil {
		t.Fatalf("Prompt after mid-stream abort: %v", err)
	}
	if reply != "recovered-ok" {
		t.Fatalf("reply = %q, want recovered-ok", reply)
	}
	sessID := sess.ID()
	_ = sess.Close()

	// Resume from disk also continues cleanly.
	resumed, err := agent.Resume(context.Background(), store, sessID,
		agent.WithModel("mock-model"),
		agent.WithBaseURL(srv.URL),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithoutTools(),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer resumed.Close()

	reply2, err := resumed.Prompt(context.Background(), "and after resume")
	if err != nil {
		t.Fatalf("Prompt after Resume: %v", err)
	}
	if reply2 != "recovered-ok" {
		t.Fatalf("reply2 = %q, want recovered-ok", reply2)
	}

	mu.Lock()
	errs := append([]error(nil), validationErrs...)
	mu.Unlock()
	if len(errs) > 0 {
		t.Fatalf("mock server detected invalid tool pairs: %v", errs)
	}
}
