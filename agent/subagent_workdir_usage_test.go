package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/session"
)

type sseToolCall struct {
	ID   string
	Name string
	Args string
}

type sseReply struct {
	StatusCode       int
	ErrBody          string
	Text             string
	ToolCalls        []sseToolCall
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	BlockUntilCancel bool
	OnEntered        func()
}

type subagentTestRequest struct {
	SystemPrompt string
	UserText     string
	LastRole     string
	HasToolRole  bool
	ToolCount    int
}

func newSubagentMockServer(t *testing.T, handler func(req subagentTestRequest) sseReply) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
			Tools []any `json:"tools"`
		}
		_ = json.Unmarshal(raw, &body)

		var req subagentTestRequest
		req.ToolCount = len(body.Tools)
		for _, m := range body.Messages {
			req.LastRole = m.Role
			txt := contentAsString(m.Content)
			switch m.Role {
			case "system":
				if req.SystemPrompt == "" {
					req.SystemPrompt = txt
				} else {
					req.SystemPrompt += "\n" + txt
				}
			case "user":
				req.UserText += txt + "\n"
			case "tool":
				req.HasToolRole = true
			}
		}

		reply := handler(req)
		if reply.OnEntered != nil {
			reply.OnEntered()
		}
		if reply.StatusCode >= 400 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(reply.StatusCode)
			_, _ = io.WriteString(w, reply.ErrBody)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		model := body.Model
		if model == "" {
			model = "mock-model"
		}
		writeChunk := func(payload any) {
			b, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			if flusher != nil {
				flusher.Flush()
			}
		}
		writeChunk(map[string]any{
			"id":      "chatcmpl-sa",
			"model":   model,
			"choices": []any{map[string]any{"delta": map[string]any{"role": "assistant"}}},
		})
		if reply.BlockUntilCancel {
			<-r.Context().Done()
			return
		}
		if len(reply.ToolCalls) > 0 {
			tcs := make([]any, 0, len(reply.ToolCalls))
			for i, tc := range reply.ToolCalls {
				tcs = append(tcs, map[string]any{
					"index": i,
					"id":    tc.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": tc.Args,
					},
				})
			}
			writeChunk(map[string]any{
				"id":      "chatcmpl-sa",
				"model":   model,
				"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": tcs}}},
			})
			writeChunk(map[string]any{
				"id":      "chatcmpl-sa",
				"model":   model,
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}},
			})
		} else {
			if reply.Text != "" {
				writeChunk(map[string]any{
					"id":      "chatcmpl-sa",
					"model":   model,
					"choices": []any{map[string]any{"delta": map[string]any{"content": reply.Text}}},
				})
			}
			writeChunk(map[string]any{
				"id":      "chatcmpl-sa",
				"model":   model,
				"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
			})
		}
		usage := map[string]any{
			"prompt_tokens":     reply.InputTokens,
			"completion_tokens": reply.OutputTokens,
		}
		if reply.CacheReadTokens > 0 {
			usage["prompt_tokens_details"] = map[string]any{"cached_tokens": reply.CacheReadTokens}
		}
		writeChunk(map[string]any{
			"id":      "chatcmpl-sa",
			"model":   model,
			"choices": []any{},
			"usage":   usage,
		})
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func isChildRequest(req subagentTestRequest) bool {
	return strings.Contains(req.SystemPrompt, "focused sub-agent")
}

func TestSubagentWorkingDirIsolationAndResume(t *testing.T) {
	hermetic(t)
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	projA := filepath.Join(t.TempDir(), "projA")
	projB := filepath.Join(t.TempDir(), "projB")
	projC := filepath.Join(t.TempDir(), "projC")
	for dir, marker := range map[string]string{
		projA: "AGENT_MARKER_ALPHA",
		projB: "AGENT_MARKER_BETA",
		projC: "AGENT_MARKER_GAMMA",
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(marker), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	childPrompts := make(map[string]string)
	dispatched := make(map[string]bool)

	srv := newSubagentMockServer(t, func(req subagentTestRequest) sseReply {
		if isChildRequest(req) {
			mu.Lock()
			switch {
			case strings.Contains(req.UserText, "CHILD_A"):
				childPrompts["A"] = req.SystemPrompt
			case strings.Contains(req.UserText, "CHILD_B"):
				childPrompts["B"] = req.SystemPrompt
			case strings.Contains(req.UserText, "CHILD_CONT"):
				childPrompts["CONT"] = req.SystemPrompt
			case strings.Contains(req.UserText, "CHILD_FORK"):
				childPrompts["FORK"] = req.SystemPrompt
			}
			mu.Unlock()
			return sseReply{Text: "child done", InputTokens: 11, OutputTokens: 3}
		}
		tag := "CHILD_A"
		switch {
		case strings.Contains(req.UserText, "RUN_FORK"):
			tag = "CHILD_FORK"
		case strings.Contains(req.UserText, "RUN_CONT"):
			tag = "CHILD_CONT"
		case strings.Contains(req.UserText, "RUN_B"):
			tag = "CHILD_B"
		}
		mu.Lock()
		already := dispatched[tag]
		dispatched[tag] = true
		mu.Unlock()
		if already {
			return sseReply{Text: "parent done", InputTokens: 5, OutputTokens: 2}
		}
		return sseReply{
			ToolCalls: []sseToolCall{{
				ID:   "tc-" + tag,
				Name: "task",
				Args: fmt.Sprintf(`{"description":"%s","prompt":"%s"}`, tag, tag),
			}},
			InputTokens:  8,
			OutputTokens: 4,
		}
	})

	sessA, err := agent.New(agent.WithModel("mock"), agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"), agent.WithWorkingDir(projA))
	if err != nil {
		t.Fatal(err)
	}
	defer sessA.Close()
	sessB, err := agent.New(agent.WithModel("mock"), agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"), agent.WithWorkingDir(projB))
	if err != nil {
		t.Fatal(err)
	}
	defer sessB.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, e := sessA.Prompt(context.Background(), "RUN_A")
		errs <- e
	}()
	go func() {
		defer wg.Done()
		_, e := sessB.Prompt(context.Background(), "RUN_B")
		errs <- e
	}()
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent Prompt failed: %v", e)
		}
	}

	mu.Lock()
	promptA, promptB := childPrompts["A"], childPrompts["B"]
	mu.Unlock()
	if !strings.Contains(promptA, "Working directory: "+sessA.WorkingDir()) || !strings.Contains(promptA, "AGENT_MARKER_ALPHA") || strings.Contains(promptA, "AGENT_MARKER_BETA") {
		t.Fatalf("child A prompt isolation failed: %q", promptA)
	}
	if !strings.Contains(promptB, "Working directory: "+sessB.WorkingDir()) || !strings.Contains(promptB, "AGENT_MARKER_BETA") || strings.Contains(promptB, "AGENT_MARKER_ALPHA") {
		t.Fatalf("child B prompt isolation failed: %q", promptB)
	}
	if curWd, _ := os.Getwd(); curWd != origWd {
		t.Fatalf("process cwd mutated from %q to %q", origWd, curWd)
	}

	// Resume with MissingCwdContinue and MissingCwdFork switching to projC.
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	vanishing := filepath.Join(t.TempDir(), "gone")
	if err := os.MkdirAll(vanishing, 0o755); err != nil {
		t.Fatal(err)
	}
	origSess, err := agent.New(
		agent.WithModel("mock"), agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"),
		agent.WithWorkingDir(vanishing), agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatal(err)
	}
	sessID := origSess.ID()
	_ = origSess.Close()
	if err := os.RemoveAll(vanishing); err != nil {
		t.Fatal(err)
	}

	contSess, err := agent.Resume(context.Background(), store, sessID,
		agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"),
		agent.WithMissingCwdPolicy(session.MissingCwdContinue), agent.WithWorkingDir(projC),
	)
	if err != nil {
		t.Fatalf("Resume MissingCwdContinue: %v", err)
	}
	defer contSess.Close()
	if _, err := contSess.Prompt(context.Background(), "RUN_CONT"); err != nil {
		t.Fatalf("contSess Prompt: %v", err)
	}

	forkSess, err := agent.Resume(context.Background(), store, sessID,
		agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"),
		agent.WithMissingCwdPolicy(session.MissingCwdFork), agent.WithWorkingDir(projC),
	)
	if err != nil {
		t.Fatalf("Resume MissingCwdFork: %v", err)
	}
	defer forkSess.Close()
	if _, err := forkSess.Prompt(context.Background(), "RUN_FORK"); err != nil {
		t.Fatalf("forkSess Prompt: %v", err)
	}

	mu.Lock()
	pCont, pFork := childPrompts["CONT"], childPrompts["FORK"]
	mu.Unlock()
	if !strings.Contains(pCont, "Working directory: "+contSess.WorkingDir()) || !strings.Contains(pCont, "AGENT_MARKER_GAMMA") {
		t.Fatalf("MissingCwdContinue child prompt = %q", pCont)
	}
	if !strings.Contains(pFork, "Working directory: "+forkSess.WorkingDir()) || !strings.Contains(pFork, "AGENT_MARKER_GAMMA") {
		t.Fatalf("MissingCwdFork child prompt = %q", pFork)
	}
}

func TestSubagentUsagePersistenceAndInMemoryBroadcast(t *testing.T) {
	hermetic(t)
	workDir := t.TempDir()

	// 3 concurrent child tasks, each running 1 turn with distinct token usage.
	srv := newSubagentMockServer(t, func(req subagentTestRequest) sseReply {
		if isChildRequest(req) {
			switch {
			case strings.Contains(req.UserText, "TASK_1"):
				return sseReply{Text: "r1", InputTokens: 100, OutputTokens: 10, CacheReadTokens: 15}
			case strings.Contains(req.UserText, "TASK_2"):
				return sseReply{Text: "r2", InputTokens: 200, OutputTokens: 20, CacheReadTokens: 25}
			default:
				return sseReply{Text: "r3", InputTokens: 300, OutputTokens: 30, CacheReadTokens: 35}
			}
		}
		if req.HasToolRole {
			return sseReply{Text: "all 3 done", InputTokens: 5, OutputTokens: 2}
		}
		return sseReply{
			ToolCalls: []sseToolCall{
				{ID: "tc-1", Name: "task", Args: `{"description":"d1","prompt":"TASK_1"}`},
				{ID: "tc-2", Name: "task", Args: `{"description":"d2","prompt":"TASK_2"}`},
				{ID: "tc-3", Name: "task", Args: `{"description":"d3","prompt":"TASK_3"}`},
			},
			InputTokens:  10,
			OutputTokens: 5,
		}
	})

	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := agent.New(
		agent.WithModel("mock"), agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"),
		agent.WithWorkingDir(workDir), agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	if _, err := sess.Prompt(context.Background(), "fan out"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatal(err)
	}
	var sumIn, sumOut, sumCR, count int
	for _, e := range tr.Entries {
		if e.Type == session.EntryTypeUsage && e.Usage != nil && e.Usage.Source == "subagent" {
			count++
			sumIn += e.Usage.InputTokens
			sumOut += e.Usage.OutputTokens
			sumCR += e.Usage.CacheReadTokens
			var meta map[string]any
			if err := json.Unmarshal(e.Usage.Metadata, &meta); err != nil {
				t.Fatalf("unmarshal metadata: %v", err)
			}
			if meta["status"] != "completed" || meta["workingDir"] != sess.WorkingDir() {
				t.Fatalf("unexpected usage metadata: %+v", meta)
			}
		}
	}
	if count != 3 {
		t.Fatalf("subagent usage entries = %d, want 3", count)
	}
	if sumIn != 600 || sumOut != 60 || sumCR != 75 {
		t.Fatalf("sum usage = (in=%d out=%d cr=%d), want (600, 60, 75)", sumIn, sumOut, sumCR)
	}

	// Pure in-memory session (no store) also broadcasts 3 UsageEvent records.
	memSess, err := agent.New(
		agent.WithModel("mock"), agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"),
		agent.WithWorkingDir(workDir),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer memSess.Close()
	var evMu sync.Mutex
	var subEvents []agent.UsageEvent
	unsub := memSess.Subscribe(func(ev agent.Event) {
		if ue, ok := ev.(agent.UsageEvent); ok && ue.Source == "subagent" {
			evMu.Lock()
			subEvents = append(subEvents, ue)
			evMu.Unlock()
		}
	})
	defer unsub()
	if _, err := memSess.Prompt(context.Background(), "fan out mem"); err != nil {
		t.Fatalf("memSess Prompt: %v", err)
	}
	evMu.Lock()
	defer evMu.Unlock()
	if len(subEvents) != 3 {
		t.Fatalf("in-memory UsageEvent(source=subagent) = %d, want 3", len(subEvents))
	}
}

func TestSubagentUsageErrorAbortedAndQueuedZeroSkip(t *testing.T) {
	hermetic(t)
	t.Run("error after partial turn records status=error", func(t *testing.T) {
		var childTurn atomic.Int32
		srv := newSubagentMockServer(t, func(req subagentTestRequest) sseReply {
			if isChildRequest(req) {
				if childTurn.Add(1) == 1 {
					return sseReply{
						ToolCalls:    []sseToolCall{{ID: "c-ls", Name: "find", Args: `{"pattern":"*.none"}`}},
						InputTokens:  40,
						OutputTokens: 12,
					}
				}
				return sseReply{StatusCode: 500, ErrBody: `{"error":{"message":"boom"}}`}
			}
			if req.HasToolRole {
				return sseReply{Text: "handled", InputTokens: 3, OutputTokens: 1}
			}
			return sseReply{
				ToolCalls:    []sseToolCall{{ID: "tc-err", Name: "task", Args: `{"description":"fail","prompt":"DO_ERR"}`}},
				InputTokens:  5,
				OutputTokens: 2,
			}
		})
		store, err := session.NewFileStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		sess, err := agent.New(
			agent.WithModel("mock"), agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"),
			agent.WithWorkingDir(t.TempDir()), agent.WithSessionStore(store),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		if _, err := sess.Prompt(context.Background(), "run failing child"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		tr, _ := store.Get(sess.ID())
		found := false
		for _, e := range tr.Entries {
			if e.Type == session.EntryTypeUsage && e.Usage != nil && e.Usage.Source == "subagent" {
				found = true
				var meta map[string]any
				_ = json.Unmarshal(e.Usage.Metadata, &meta)
				if meta["status"] != "error" || e.Usage.InputTokens != 40 || e.Usage.OutputTokens != 12 {
					t.Fatalf("unexpected error usage entry: usage=%+v meta=%+v", e.Usage, meta)
				}
			}
		}
		if !found {
			t.Fatal("expected subagent usage entry with status=error")
		}
	})

	t.Run("aborted records partial usage and queued zero-usage child writes nothing", func(t *testing.T) {
		t.Setenv("SPARROW_MAX_SUBAGENTS", "1")
		var childEntered atomic.Int32
		secondEntered := make(chan struct{})
		srv := newSubagentMockServer(t, func(req subagentTestRequest) sseReply {
			if isChildRequest(req) {
				if childEntered.Add(1) == 1 {
					return sseReply{
						ToolCalls:    []sseToolCall{{ID: "c-f", Name: "find", Args: `{"pattern":"*.none"}`}},
						InputTokens:  55,
						OutputTokens: 19,
					}
				}
				return sseReply{
					BlockUntilCancel: true,
					OnEntered:        func() { close(secondEntered) },
				}
			}
			return sseReply{
				ToolCalls: []sseToolCall{
					{ID: "tc-a1", Name: "task", Args: `{"description":"first","prompt":"FIRST"}`},
					{ID: "tc-a2", Name: "task", Args: `{"description":"queued","prompt":"SECOND"}`},
				},
				InputTokens:  5,
				OutputTokens: 2,
			}
		})
		store, err := session.NewFileStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		sess, err := agent.New(
			agent.WithModel("mock"), agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"),
			agent.WithWorkingDir(t.TempDir()), agent.WithSessionStore(store),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, e := sess.Prompt(ctx, "abort me")
			done <- e
		}()
		select {
		case <-secondEntered:
			cancel()
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("timed out waiting for child second turn")
		}
		<-done

		tr, _ := store.Get(sess.ID())
		var entries []session.Entry
		for _, e := range tr.Entries {
			if e.Type == session.EntryTypeUsage && e.Usage != nil && e.Usage.Source == "subagent" {
				entries = append(entries, e)
			}
		}
		if len(entries) != 1 {
			t.Fatalf("expected exactly 1 subagent usage entry (queued zero-usage skipped), got %d", len(entries))
		}
		var meta map[string]any
		_ = json.Unmarshal(entries[0].Usage.Metadata, &meta)
		if meta["status"] != "aborted" || entries[0].Usage.InputTokens != 55 || entries[0].Usage.OutputTokens != 19 {
			t.Fatalf("unexpected aborted usage entry: usage=%+v meta=%+v", entries[0].Usage, meta)
		}
	})
}

func TestSubagentUsagePersistedOnSessionClose(t *testing.T) {
	hermetic(t)
	t.Setenv("SPARROW_MAX_SUBAGENTS", "1")
	var childEntered atomic.Int32
	secondEntered := make(chan struct{})
	srv := newSubagentMockServer(t, func(req subagentTestRequest) sseReply {
		if isChildRequest(req) {
			if childEntered.Add(1) == 1 {
				return sseReply{
					ToolCalls:    []sseToolCall{{ID: "c-f", Name: "find", Args: `{"pattern":"*.none"}`}},
					InputTokens:  55,
					OutputTokens: 19,
				}
			}
			return sseReply{
				BlockUntilCancel: true,
				OnEntered:        func() { close(secondEntered) },
			}
		}
		return sseReply{
			ToolCalls: []sseToolCall{
				{ID: "tc-a1", Name: "task", Args: `{"description":"first","prompt":"FIRST"}`},
				{ID: "tc-a2", Name: "task", Args: `{"description":"queued","prompt":"SECOND"}`},
			},
			InputTokens:  5,
			OutputTokens: 2,
		}
	})
	store, err := session.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := agent.New(
		agent.WithModel("mock"), agent.WithBaseURL(srv.URL), agent.WithProtocol("openai"), agent.WithAPIKey("k"),
		agent.WithWorkingDir(t.TempDir()), agent.WithSessionStore(store),
	)
	if err != nil {
		t.Fatal(err)
	}

	var usageEvents []agent.UsageEvent
	var evMu sync.Mutex
	unsub := sess.Subscribe(func(ev agent.Event) {
		if ue, ok := ev.(agent.UsageEvent); ok && ue.Source == "subagent" {
			evMu.Lock()
			usageEvents = append(usageEvents, ue)
			evMu.Unlock()
		}
	})
	defer unsub()

	done := make(chan error, 1)
	go func() {
		_, e := sess.Prompt(context.Background(), "close me")
		done <- e
	}()
	select {
	case <-secondEntered:
		if err := sess.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = sess.Close()
		t.Fatal("timed out waiting for child second turn")
	}
	<-done

	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	var entries []session.Entry
	for _, e := range tr.Entries {
		if e.Type == session.EntryTypeUsage && e.Usage != nil && e.Usage.Source == "subagent" {
			entries = append(entries, e)
		}
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 subagent usage entry on Close, got %d", len(entries))
	}
	var meta map[string]any
	_ = json.Unmarshal(entries[0].Usage.Metadata, &meta)
	if meta["status"] != "aborted" || entries[0].Usage.InputTokens != 55 || entries[0].Usage.OutputTokens != 19 {
		t.Fatalf("unexpected aborted usage entry: usage=%+v meta=%+v", entries[0].Usage, meta)
	}
	evMu.Lock()
	defer evMu.Unlock()
	if len(usageEvents) != 1 || usageEvents[0].Usage.InputTokens != 55 || usageEvents[0].Usage.OutputTokens != 19 {
		t.Fatalf("unexpected UsageEvents = %+v", usageEvents)
	}
	if err := sess.AppendUsage(agent.UsageRecord{Source: "ext", InputTokens: 1}); err != agent.ErrSessionClosed {
		t.Fatalf("AppendUsage after Close err = %v, want ErrSessionClosed", err)
	}
}
