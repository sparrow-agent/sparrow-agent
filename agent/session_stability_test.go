package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/session"
)

type rejectEntry struct{ session.Store }

func (r rejectEntry) Append(id string, entries ...session.Entry) ([]session.Entry, error) {
	for _, e := range entries {
		if e.Type == session.EntryTypeThinkingLevelChange || e.Type == session.EntryTypeUsage {
			return nil, errors.New("rejected")
		}
	}
	return r.Store.Append(id, entries...)
}

func TestSessionFailedChanges(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	s, err := New(WithModel("openrouter/free"), WithAPIKey("test"), WithoutTools(), WithSessionStore(rejectEntry{session.NewMemoryStore()}), WithThinkingLevel("low"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before, override := s.defaultThinking, s.thinkingOverride
	if err := s.SetThinkingLevel("high"); err == nil || s.defaultThinking != before || s.thinkingOverride != override {
		t.Error("failed change modified thinking")
	}
	for range 5 {
		s.agentCtx.Messages = append(s.agentCtx.Messages, agentcore.UserMessage{RoleField: "user", Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("a", 30000))}})
	}
	s.runCfg.Stream = func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		stream := provider.NewAssistantMessageEventStream(1)
		stream.SetResult(agentcore.AssistantMessage{StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("summary")}, Usage: &agentcore.Usage{InputTokens: 10}})
		stream.Close()
		return stream, nil
	}
	start, end := 0, 0
	s.Subscribe(func(ev Event) {
		switch e := ev.(type) {
		case CompactionStartEvent:
			start++
		case CompactionEndEvent:
			if e.ErrorMessage == "rejected" {
				end++
			}
		}
	})
	if _, err := s.Compact(t.Context()); err == nil || start != 1 || end != 1 {
		t.Errorf("compact: %v starts=%d ends=%d", err, start, end)
	}
}

func TestCloseWaitsForIdleOperation(t *testing.T) {
	s := &Session{}
	release, err := s.acquireIdleOp()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- s.Close() }()
	}
	select {
	case <-done:
		release()
		t.Fatal("early close")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("close blocked")
		}
	}
}

func TestBranchSummaryConcurrentUsage(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	store := session.NewMemoryStore()
	s, err := New(WithModel("openrouter/free"), WithAPIKey("test"), WithoutTools(), WithSessionStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AppendUsage(UsageRecord{Source: "initial"}); err != nil {
		t.Fatal(err)
	}
	from := s.leafID
	err = s.SwitchLeaf(t.Context(), "", WithBranchSummarizer(func(context.Context, []session.Entry) (string, error) {
		done := make(chan error, 1)
		go func() { done <- s.AppendUsage(UsageRecord{Source: "concurrent"}) }()
		return "summary", <-done
	}))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := store.Get(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	last := tree.Entries[len(tree.Entries)-1]
	if last.BranchSummary == nil || last.BranchSummary.FromID != from {
		t.Fatalf("summary source changed: %+v", last)
	}
}
