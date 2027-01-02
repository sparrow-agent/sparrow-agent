package agent

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/session"
)

func TestPlanDualProfilesEnterApproveAndNoConfigMutation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	cfgPath := filepath.Join(home, "config.toml")
	origTOML := []byte("model = \"openrouter/free\"\nthinking_level = \"low\"\n")
	if err := os.WriteFile(cfgPath, origTOML, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	store := session.NewMemoryStore()
	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithSessionStore(store),
		WithPlanProfiles(PlanProfileOptions{
			PlanProfile: ModelProfile{Model: "claude-opus-4-8", ThinkingLevel: "high"},
			ExecProfile: ModelProfile{Model: "gpt-4o", ThinkingLevel: "medium"},
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	var (
		mu       sync.Mutex
		modelEvs []ModelConfigChangedEvent
	)
	unsub := s.Subscribe(func(ev Event) {
		if me, ok := ev.(ModelConfigChangedEvent); ok {
			mu.Lock()
			modelEvs = append(modelEvs, me)
			mu.Unlock()
		}
	})
	defer unsub()

	origDefaultThinking := s.defaultThinking
	// Enter Plan mode -> switches in memory to claude-opus-4-8 / high.
	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatalf("SetCollaborationMode(plan): %v", err)
	}
	if s.Model() != "claude-opus-4-8" || s.Provider() != "anthropic" || s.ThinkingLevel() != "high" {
		t.Fatalf("after enter plan: model=%q prov=%q think=%q", s.Model(), s.Provider(), s.ThinkingLevel())
	}
	if s.defaultThinking != origDefaultThinking {
		t.Fatalf("defaultThinking mutated during plan enter: got %q want %q", s.defaultThinking, origDefaultThinking)
	}

	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("dual profile plan")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "design"); err != nil {
		t.Fatalf("RequestPlan: %v", err)
	}

	// Approve (KeepContext) -> switches to ExecProfile gpt-4o / medium without persisting model_change/thinking_level_change.
	handoff, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalKeepContext})
	if err != nil {
		t.Fatalf("ApprovePlan: %v", err)
	}
	if handoff.Session.Model() != "gpt-4o" || handoff.Session.Provider() != "openai" || handoff.Session.ThinkingLevel() != "medium" {
		t.Fatalf("after approve: model=%q prov=%q think=%q", handoff.Session.Model(), handoff.Session.Provider(), handoff.Session.ThinkingLevel())
	}
	if s.defaultThinking != origDefaultThinking {
		t.Fatalf("defaultThinking mutated during approve: got %q want %q", s.defaultThinking, origDefaultThinking)
	}

	// Verify no model_change or thinking_level_change entries were persisted.
	tr, err := store.Get(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range tr.Entries {
		if e.Type == session.EntryTypeModelChange || e.Type == session.EntryTypeThinkingLevelChange {
			t.Fatalf("automatic Plan/Exec switch must not persist %s entry: %+v", e.Type, e)
		}
	}

	// Verify config.toml bytes are untouched.
	afterTOML, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(origTOML, afterTOML) {
		t.Fatalf("config.toml mutated:\ngot:  %q\nwant: %q", afterTOML, origTOML)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(modelEvs) != 2 || modelEvs[0].Reason != "plan_enter" || modelEvs[1].Reason != "plan_approve" {
		t.Fatalf("unexpected ModelConfigChangedEvents: %+v", modelEvs)
	}
}

func TestPlanSnapshotRestoreAndManualOverridePerDimension(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	store := session.NewMemoryStore()
	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithSessionStore(store),
		WithConfig(config.Config{
			Plan: config.PlanSettings{
				Model:         "claude-opus-4-8",
				ThinkingLevel: "high",
			},
		}, nil),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	// 1. Enter Plan and exit without approval or manual override -> restores snapshot.
	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	if s.Model() != "claude-opus-4-8" || s.ThinkingLevel() != "high" {
		t.Fatalf("plan profile not applied: model=%q think=%q", s.Model(), s.ThinkingLevel())
	}
	if err := s.SetCollaborationMode(context.Background(), ModeDefault); err != nil {
		t.Fatal(err)
	}
	if s.Model() != "gpt-4o-mini" || s.ThinkingLevel() != "low" {
		t.Fatalf("snapshot not restored on exit: model=%q think=%q", s.Model(), s.ThinkingLevel())
	}

	// 2. Enter Plan, manually override ONLY model -> approve keeps manual model C, restores thinking to low.
	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel("gpt-4o"); err != nil {
		t.Fatal(err)
	}
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("override plan")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "draft"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalKeepContext}); err != nil {
		t.Fatal(err)
	}
	if s.Model() != "gpt-4o" {
		t.Fatalf("manual model override must be preserved, got %q", s.Model())
	}
	if s.ThinkingLevel() != "low" {
		t.Fatalf("unmodified thinking dimension must restore to low, got %q", s.ThinkingLevel())
	}

	// 3. FreshSession respects snapshot restore on child and parent when ExecProfile is empty.
	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("fresh snapshot plan")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "fresh snapshot draft"); err != nil {
		t.Fatal(err)
	}
	fh, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalFreshSession})
	if err != nil {
		t.Fatalf("ApprovePlan(FreshSession): %v", err)
	}
	defer func() { _ = fh.Session.Close() }()
	if fh.Session.Model() != "gpt-4o" || fh.Session.ThinkingLevel() != "low" {
		t.Fatalf("fresh session expected restored gpt-4o/low, got %q/%q", fh.Session.Model(), fh.Session.ThinkingLevel())
	}
	if s.Model() != "gpt-4o" || s.ThinkingLevel() != "low" {
		t.Fatalf("parent session expected restored gpt-4o/low, got %q/%q", s.Model(), s.ThinkingLevel())
	}
}

func TestPlanProfileFailuresStayAtomic(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithPlanProfiles(PlanProfileOptions{
			PlanProfile: ModelProfile{ThinkingLevel: "invalid-effort"},
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.SetCollaborationMode(context.Background(), ModePlan); err == nil {
		t.Fatal("expected error for invalid PlanProfile thinking level")
	}
	if s.PlanState().Mode != ModeDefault || s.Model() != "gpt-4o-mini" || s.ThinkingLevel() != "low" {
		t.Fatalf("failed enter must stay in ModeDefault with original settings: mode=%s model=%q think=%q",
			s.PlanState().Mode, s.Model(), s.ThinkingLevel())
	}
}
