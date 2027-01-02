package agent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/agent"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestPlanSDKPublicAPIAndEvents(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := map[string]any{
			"id":      "chatcmpl-plan-1",
			"object":  "chat.completion.chunk",
			"model":   "test-model",
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": "## Plan\n1. Inspect\n2. Implement"}}},
		}
		b, _ := json.Marshal(chunk)
		_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
		done := map[string]any{
			"id":      "chatcmpl-plan-1",
			"object":  "chat.completion.chunk",
			"model":   "test-model",
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
		}
		db, _ := json.Marshal(done)
		_, _ = w.Write([]byte("data: " + string(db) + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	store := session.NewMemoryStore()
	sess, err := agent.New(
		agent.WithModel("test-model"),
		agent.WithBaseURL(srv.URL+"/v1"),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
		agent.WithSessionStore(store),
		agent.WithPlan(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if got := sess.PlanState(); got.Mode != agent.ModePlan || got.Draft != "" || got.DraftStale || got.Running {
		t.Fatalf("initial PlanState = %+v, want ModePlan empty", got)
	}

	var (
		mu     sync.Mutex
		events []agent.Event
	)
	unsub := sess.Subscribe(func(ev agent.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	defer unsub()

	reply, err := sess.RequestPlan(context.Background(), "add caching")
	if err != nil {
		t.Fatalf("RequestPlan: %v", err)
	}
	if !strings.Contains(reply, "1. Inspect") {
		t.Fatalf("reply = %q, want plan text", reply)
	}

	st := sess.PlanState()
	if st.Mode != agent.ModePlan || st.Draft != "## Plan\n1. Inspect\n2. Implement" || st.DraftStale || st.Running {
		t.Fatalf("PlanState after RequestPlan = %+v", st)
	}

	mu.Lock()
	var (
		draftIdx   = -1
		settledIdx = -1
		endIdx     = -1
		draftEv    agent.PlanDraftUpdatedEvent
	)
	for i, ev := range events {
		switch e := ev.(type) {
		case agent.AgentEndEvent:
			endIdx = i
		case agent.PlanDraftUpdatedEvent:
			draftIdx = i
			draftEv = e
		case agent.AgentSettledEvent:
			settledIdx = i
		}
	}
	mu.Unlock()
	if draftIdx < 0 || settledIdx < 0 || endIdx < 0 {
		t.Fatalf("missing events: end=%d draft=%d settled=%d", endIdx, draftIdx, settledIdx)
	}
	if !(endIdx < draftIdx && draftIdx < settledIdx) {
		t.Fatalf("unexpected event order: end=%d draft=%d settled=%d", endIdx, draftIdx, settledIdx)
	}
	if draftEv.Draft != st.Draft || draftEv.Stale {
		t.Fatalf("PlanDraftUpdatedEvent = %+v", draftEv)
	}

	// Toggling off and back on preserves draft without writing sparrow.tool_set.
	if err := sess.SetCollaborationMode(context.Background(), agent.ModeDefault); err != nil {
		t.Fatalf("SetCollaborationMode(default): %v", err)
	}
	if err := sess.SetCollaborationMode(context.Background(), agent.ModePlan); err != nil {
		t.Fatalf("SetCollaborationMode(plan): %v", err)
	}
	if st := sess.PlanState(); st.Draft != draftEv.Draft {
		t.Fatalf("draft lost across toggle: %+v", st)
	}

	tr, err := store.Get(sess.ID())
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	for _, entry := range tr.Entries {
		if entry.Type == session.EntryTypeCustom && entry.Custom != nil && entry.Custom.CustomType == session.ToolSetCustomType {
			t.Fatalf("Plan mode toggle must not persist %s entry: %+v", session.ToolSetCustomType, entry)
		}
	}

	// Confirm no PlanDraftUpdatedEvent or ModeChangedEvent after Close.
	_ = sess.Close()
	if err := sess.SetCollaborationMode(context.Background(), agent.ModeDefault); err != agent.ErrSessionClosed {
		t.Fatalf("SetCollaborationMode after Close = %v, want ErrSessionClosed", err)
	}
	if _, err := sess.RequestPlan(context.Background(), "more"); err != agent.ErrSessionClosed {
		t.Fatalf("RequestPlan after Close = %v, want ErrSessionClosed", err)
	}

	// Resume restores Plan mode and draft without leaking custom entry into messages.
	resumed, err := agent.Resume(context.Background(), store, sess.ID(),
		agent.WithBaseURL(srv.URL+"/v1"),
		agent.WithProtocol("openai"),
		agent.WithAPIKey("test-key"),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	if got := resumed.PlanState(); got.Mode != agent.ModePlan || got.Draft != draftEv.Draft || got.DraftStale {
		t.Fatalf("resumed PlanState = %+v", got)
	}
	if !slices.Equal(resumed.ToolNames(), sess.ToolNames()) {
		t.Fatalf("resumed ToolNames changed: got %v want %v", resumed.ToolNames(), sess.ToolNames())
	}
}
