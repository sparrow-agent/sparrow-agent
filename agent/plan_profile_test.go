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
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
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

func TestPlanManualOverridePreservedAcrossDraftUpdateAndResume(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	store := session.NewMemoryStore()
	planOpts := WithPlanProfiles(PlanProfileOptions{
		PlanProfile: ModelProfile{Model: "claude-opus-4-8", ThinkingLevel: "high"},
	})
	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithSessionStore(store),
		planOpts,
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	id := s.ID()

	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel("gpt-4o"); err != nil {
		t.Fatal(err)
	}
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("draft after manual model override")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "revise plan"); err != nil {
		t.Fatal(err)
	}
	// Run a second turn without calling submit_plan so stale-marking path also runs.
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			StopReason:   agentcore.StopReasonError,
			ErrorMessage: "interrupted",
		})
	}
	_, _ = s.RequestPlan(context.Background(), "revise again")

	tr, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	resolved, ok := internalplan.ResolveFromPath(tr.Entries)
	if !ok || !resolved.UserOverrodeModel || resolved.UserOverrodeThinking {
		t.Fatalf("persisted override flags lost after draft/stale updates: ok=%v state=%+v", ok, resolved)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	resumed, err := Resume(context.Background(), store, id, planOpts)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	if resumed.Model() != "gpt-4o" {
		t.Fatalf("Resume overwrote manual model override: got %q want gpt-4o", resumed.Model())
	}
	if resumed.ThinkingLevel() != "high" {
		t.Fatalf("Resume should still apply unmodified Plan thinking_level=high, got %q", resumed.ThinkingLevel())
	}
}

func TestPlanInitialModeHeaderBaselineAndResumeExit(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	store := session.NewMemoryStore()
	planOpts := WithPlanProfiles(PlanProfileOptions{
		PlanProfile: ModelProfile{Model: "claude-opus-4-8", ThinkingLevel: "high"},
	})
	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithPlan(WithInitialMode(ModePlan)),
		WithSessionStore(store),
		planOpts,
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	id := s.ID()
	if s.Model() != "claude-opus-4-8" || s.Provider() != "anthropic" || s.ThinkingLevel() != "high" {
		t.Fatalf("initial plan runtime mismatch: model=%q prov=%q think=%q", s.Model(), s.Provider(), s.ThinkingLevel())
	}
	tr, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Header.Model != "gpt-4o-mini" || tr.Header.Provider != "openai" || tr.Header.ThinkingLevel != "low" {
		t.Fatalf("header must store consistent pre-plan baseline, got model=%q prov=%q think=%q",
			tr.Header.Model, tr.Header.Provider, tr.Header.ThinkingLevel)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	resumed, err := Resume(context.Background(), store, id, planOpts)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	if resumed.Model() != "claude-opus-4-8" || resumed.Provider() != "anthropic" || resumed.ThinkingLevel() != "high" {
		t.Fatalf("resumed plan runtime mismatch: model=%q prov=%q think=%q", resumed.Model(), resumed.Provider(), resumed.ThinkingLevel())
	}
	if err := resumed.SetCollaborationMode(context.Background(), ModeDefault); err != nil {
		t.Fatal(err)
	}
	if resumed.Model() != "gpt-4o-mini" || resumed.Provider() != "openai" || resumed.ThinkingLevel() != "low" {
		t.Fatalf("exiting resumed plan did not restore baseline: model=%q prov=%q think=%q",
			resumed.Model(), resumed.Provider(), resumed.ThinkingLevel())
	}
}

func TestPlanSamplingParamsRecomputedWhenModelUnchanged(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	tempLow := 0.2
	tempHigh := 0.9
	topPLow := 0.5
	topPHigh := 0.95
	entry := config.ModelEntry{
		ID: "gpt-4o-mini",
		SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
			"low":  {Temperature: &tempLow, TopP: &topPLow},
			"high": {Temperature: &tempHigh, TopP: &topPHigh},
		},
	}

	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithModelConfig(entry),
		WithPlanProfiles(PlanProfileOptions{
			PlanProfile: ModelProfile{Model: "gpt-4o-mini", ThinkingLevel: "high"},
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	if s.runCfg.Temperature == nil || *s.runCfg.Temperature != tempLow || s.runCfg.TopP == nil || *s.runCfg.TopP != topPLow {
		t.Fatalf("initial sampling params mismatch: temp=%v topP=%v", s.runCfg.Temperature, s.runCfg.TopP)
	}
	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	if s.runCfg.Temperature == nil || *s.runCfg.Temperature != tempHigh || s.runCfg.TopP == nil || *s.runCfg.TopP != topPHigh {
		t.Fatalf("enter plan sampling params not recomputed: temp=%v topP=%v", s.runCfg.Temperature, s.runCfg.TopP)
	}
	if err := s.SetCollaborationMode(context.Background(), ModeDefault); err != nil {
		t.Fatal(err)
	}
	if s.runCfg.Temperature == nil || *s.runCfg.Temperature != tempLow || s.runCfg.TopP == nil || *s.runCfg.TopP != topPLow {
		t.Fatalf("exit plan sampling params not recomputed: temp=%v topP=%v", s.runCfg.Temperature, s.runCfg.TopP)
	}
}

func TestResumeExplicitModelOverridesPlanProfile(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	store := session.NewMemoryStore()
	planOpts := WithPlanProfiles(PlanProfileOptions{
		PlanProfile: ModelProfile{Model: "claude-opus-4-8", ThinkingLevel: "high"},
	})
	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithPlan(WithInitialMode(ModePlan)),
		WithSessionStore(store),
		planOpts,
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	id := s.ID()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	resumed, err := Resume(context.Background(), store, id,
		WithModel("gpt-4o"),
		planOpts,
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	if resumed.Model() != "gpt-4o" {
		t.Fatalf("Resume explicit WithModel must beat PlanProfile.Model, got %q", resumed.Model())
	}
	if resumed.ThinkingLevel() != "high" {
		t.Fatalf("Resume unmodified thinking should still use PlanProfile.ThinkingLevel=high, got %q", resumed.ThinkingLevel())
	}
	tr, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	resolved, ok := internalplan.ResolveFromPath(tr.Entries)
	if !ok || !resolved.UserOverrodeModel || resolved.UserOverrodeThinking {
		t.Fatalf("expected persisted UserOverrodeModel=true, UserOverrodeThinking=false, got ok=%v state=%+v", ok, resolved)
	}
}

func TestPlanRestoreModelOnlyRecomputesSamplingParamsForManualThinking(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	tempLow := 0.2
	tempMax := 0.85
	topPLow := 0.4
	topPMax := 0.92
	entry := config.ModelEntry{
		ID: "gpt-4o-mini",
		SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
			"low": {Temperature: &tempLow, TopP: &topPLow},
			"max": {Temperature: &tempMax, TopP: &topPMax},
		},
	}

	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithModelConfig(entry),
		WithPlanProfiles(PlanProfileOptions{
			PlanProfile: ModelProfile{Model: "claude-opus-4-8", ThinkingLevel: "high"},
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	if err := s.SetThinkingLevel("max"); err != nil {
		t.Fatal(err)
	}
	// Exit Plan mode: restores baseline model gpt-4o-mini, keeps manual thinking=max.
	if err := s.SetCollaborationMode(context.Background(), ModeDefault); err != nil {
		t.Fatal(err)
	}
	if s.Model() != "gpt-4o-mini" || s.ThinkingLevel() != "max" {
		t.Fatalf("unexpected model/thinking after exit: model=%q think=%q", s.Model(), s.ThinkingLevel())
	}
	if s.runCfg.Temperature == nil || *s.runCfg.Temperature != tempMax || s.runCfg.TopP == nil || *s.runCfg.TopP != topPMax {
		t.Fatalf("sampling params must reflect manual thinking=max after model restore: temp=%v topP=%v",
			s.runCfg.Temperature, s.runCfg.TopP)
	}
}

func TestPlanFreshSessionFactoryRuntimeProfileNoPersistence(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	store := session.NewMemoryStore()
	var factoryDefaultThinking agentcore.ThinkingLevel
	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithSessionStore(store),
		WithPlanProfiles(PlanProfileOptions{
			PlanProfile: ModelProfile{Model: "claude-opus-4-8", ThinkingLevel: "high"},
			ExecProfile: ModelProfile{ThinkingLevel: "medium"},
		}),
		WithPlanSessionFactory(func(_ context.Context, _ *Session) (*Session, error) {
			f, err := New(
				WithModel("gpt-4o"),
				WithThinkingLevel("low"),
				WithSessionStore(store),
			)
			if err == nil {
				factoryDefaultThinking = f.defaultThinking
			}
			return f, err
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("factory plan")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "factory draft"); err != nil {
		t.Fatal(err)
	}
	fh, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalFreshSession})
	if err != nil {
		t.Fatalf("ApprovePlan(FreshSession): %v", err)
	}
	defer func() { _ = fh.Session.Close() }()

	// Model dimension was empty in ExecProfile -> restored from parent pre-plan snapshot (gpt-4o-mini).
	// Thinking dimension was medium -> applied in memory without mutating defaultThinking or persisting entries.
	if fh.Session.Model() != "gpt-4o-mini" || fh.Session.ThinkingLevel() != "medium" {
		t.Fatalf("factory fresh session mismatch: model=%q think=%q", fh.Session.Model(), fh.Session.ThinkingLevel())
	}
	if fh.Session.defaultThinking != factoryDefaultThinking {
		t.Fatalf("factory fresh defaultThinking mutated: got %q want %q", fh.Session.defaultThinking, factoryDefaultThinking)
	}
	tr, err := store.Get(fh.Session.ID())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range tr.Entries {
		if e.Type == session.EntryTypeModelChange || e.Type == session.EntryTypeThinkingLevelChange {
			t.Fatalf("factory fresh ExecProfile must not persist %s entry: %+v", e.Type, e)
		}
	}
}

func TestPlanSetModelEndpointAndThinkingOverridePreservedOnExit(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	store := session.NewMemoryStore()
	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithSessionStore(store),
		WithPlanProfiles(PlanProfileOptions{
			PlanProfile: ModelProfile{Model: "claude-opus-4-8", ThinkingLevel: "high"},
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	// Change only endpoint/baseURL on the active model in Plan mode.
	customURL := "http://127.0.0.1:2"
	if err := s.SetModel("claude-opus-4-8", WithModelBaseURL(customURL, "anthropic")); err != nil {
		t.Fatalf("SetModel with custom baseURL: %v", err)
	}
	if s.baseURL != customURL {
		t.Fatalf("expected baseURL=%q, got %q", customURL, s.baseURL)
	}

	// Verify persisted override flag captured the endpoint change.
	tr, err := store.Get(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	resolved, ok := internalplan.ResolveFromPath(tr.Entries)
	if !ok || !resolved.UserOverrodeModel {
		t.Fatalf("endpoint change via SetModel must set UserOverrodeModel: ok=%v state=%+v", ok, resolved)
	}

	// Exit Plan mode: manual endpoint/model override must be kept, unmodified thinking restored.
	if err := s.SetCollaborationMode(context.Background(), ModeDefault); err != nil {
		t.Fatal(err)
	}
	if s.baseURL != customURL || s.Model() != "claude-opus-4-8" {
		t.Fatalf("exit plan dropped manual SetModel endpoint override: model=%q baseURL=%q", s.Model(), s.baseURL)
	}
	if s.ThinkingLevel() != "low" {
		t.Fatalf("unmodified thinking must restore to low, got %q", s.ThinkingLevel())
	}
}

func TestSwitchLeafToPlanFailsClosedOnInvalidProfile(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	store := session.NewMemoryStore()
	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithSessionStore(store),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	// Create a branch leaf that is in ModePlan.
	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	planLeafID := s.LeafID()

	// Create a sibling branch back in ModeDefault.
	if err := s.SetCollaborationMode(context.Background(), ModeDefault); err != nil {
		t.Fatal(err)
	}
	defaultLeafID := s.LeafID()

	// Inject an invalid PlanProfile so switching back onto planLeafID fails validation.
	s.planProfiles.PlanProfile = ModelProfile{ThinkingLevel: "invalid-effort"}

	if err := s.SwitchLeaf(context.Background(), planLeafID); err == nil {
		t.Fatal("expected SwitchLeaf to Plan branch to fail closed on invalid PlanProfile")
	}
	if s.LeafID() != defaultLeafID || s.PlanState().Mode != ModeDefault || s.Model() != "gpt-4o-mini" || s.ThinkingLevel() != "low" {
		t.Fatalf("failed SwitchLeaf mutated session state: leaf=%q mode=%s model=%q think=%q",
			s.LeafID(), s.PlanState().Mode, s.Model(), s.ThinkingLevel())
	}
}

func TestPlanApproveExecModelOnlyUsesRestoredThinkingSamplingParams(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")
	t.Setenv("OPENAI_API_KEY", "test-openai-key")

	tempLow := 0.15
	tempHigh := 0.85
	topPLow := 0.45
	topPHigh := 0.95
	appCfg := config.Config{
		Models: []config.ModelEntry{
			{
				ID:       "gpt-4o",
				Provider: "openai",
				SamplingParamsByThinkingLevel: map[string]config.SamplingParams{
					"low":  {Temperature: &tempLow, TopP: &topPLow},
					"high": {Temperature: &tempHigh, TopP: &topPHigh},
				},
			},
		},
		Plan: config.PlanSettings{
			Model:         "claude-opus-4-8",
			ThinkingLevel: "high",
			ExecModel:     "gpt-4o",
		},
	}

	s, err := New(
		WithModel("gpt-4o-mini"),
		WithThinkingLevel("low"),
		WithConfig(appCfg, nil),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.SetCollaborationMode(context.Background(), ModePlan); err != nil {
		t.Fatal(err)
	}
	s.runCfg.Stream = func(ctx context.Context, model string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		return emitScriptedStream(ctx, model, agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("exec model only plan")},
		})
	}
	if _, err := s.RequestPlan(context.Background(), "draft"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApprovePlan(context.Background(), ApprovePlanOptions{Target: ApprovalKeepContext}); err != nil {
		t.Fatalf("ApprovePlan: %v", err)
	}
	if s.Model() != "gpt-4o" || s.ThinkingLevel() != "low" {
		t.Fatalf("expected exec model gpt-4o with restored thinking=low, got model=%q think=%q", s.Model(), s.ThinkingLevel())
	}
	if s.runCfg.Temperature == nil || *s.runCfg.Temperature != tempLow || s.runCfg.TopP == nil || *s.runCfg.TopP != topPLow {
		t.Fatalf("expected sampling params for restored thinking=low (%v/%v), got %v/%v",
			tempLow, topPLow, s.runCfg.Temperature, s.runCfg.TopP)
	}
}
