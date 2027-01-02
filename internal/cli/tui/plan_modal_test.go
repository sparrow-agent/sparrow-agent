package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/prompts"
	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

func newPlanModalTestModel(t *testing.T, planCfg pubconfig.PlanSettings) (Model, *session.Store, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	t.Setenv("OPENAI_API_KEY", "test-openai-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")

	store, err := session.NewStore(filepath.Join(home, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	live := cli.NewLiveConfig(cli.LiveConfigParams{
		Model:                "gpt-4o-mini",
		ProviderName:         "openai",
		ThinkingLevel:        agentcore.ThinkingLow,
		DefaultThinkingLevel: agentcore.ThinkingLow,
		Plan:                 planCfg,
	})
	creds := provider.NewCredentialStore(nil)
	m := NewModel(Options{Model: "gpt-4o-mini", ThinkingLevel: agentcore.ThinkingLow})
	m.live = live
	m.creds = creds
	m.statusBar.SetModel(live.Model)
	m.statusBar.SetThinking(string(live.ThinkingLevel))
	m.session = &runSession{
		store:    store,
		header:   session.SessionHeader{ID: "plan-origin-1", Model: "gpt-4o-mini", Provider: "openai"},
		agentCtx: &agentcore.AgentContext{},
		live:     live,
		creds:    creds,
		cwd:      home,
	}
	m.startRunFn = func(string) (chan tea.Msg, tea.Cmd) { return make(chan tea.Msg), nil }
	return m, store, home
}

func simulatePlanDraftRunEnd(t *testing.T, m Model, draft string) Model {
	t.Helper()
	m.session.work.Plan = true
	var cfg runtime.RunConfig
	m.session.work.Configure(&cfg, m.session.agentCtx)
	cfg.OnTurnEnd(agentcore.TurnEndEvent{Message: agentcore.AssistantMessage{
		Content:    agentcore.ContentList{agentcore.NewTextContent(draft)},
		StopReason: agentcore.StopReasonEndTurn,
	}})
	m.running = true
	m.spinner.begin(time.Now(), "")
	next, _ := m.Update(runEndMsg{})
	return next.(Model)
}

func TestPlanApprovalModalOpensAndEscKeepsDraft(t *testing.T) {
	m, _, _ := newPlanModalTestModel(t, pubconfig.PlanSettings{
		ExecModel:         "gpt-4o",
		ExecThinkingLevel: "medium",
	})
	m.input.SetValue("unsent note")
	m = simulatePlanDraftRunEnd(t, m, "## Plan A\n- step 1")

	if !m.planModal.active {
		t.Fatal("expected plan approval modal to open after successful plan draft turn")
	}
	if !strings.Contains(m.planModal.execHint, "gpt-4o") || !strings.Contains(m.planModal.execHint, "medium") {
		t.Fatalf("expected exec hint in modal, got %q", m.planModal.execHint)
	}
	rendered := m.renderContent()
	for _, label := range []string{"Implement in current context", "Clear context and implement", "Execute as autonomous Goal", "Keep planning"} {
		if !strings.Contains(rendered, label) {
			t.Fatalf("modal missing option %q:\n%s", label, rendered)
		}
	}

	// Esc dismisses modal (= Keep planning), preserves composer draft and Plan mode.
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if m.planModal.active || !m.session.work.Plan || m.input.Value() != "unsent note" {
		t.Fatalf("Esc did not keep planning/draft: active=%v plan=%v input=%q", m.planModal.active, m.session.work.Plan, m.input.Value())
	}

	// While running, modal must not open.
	m.running = true
	m.queued = []queuedInput{{raw: "next"}}
	m = simulatePlanDraftRunEnd(t, m, "## Plan B")
	if m.planModal.active {
		t.Fatal("plan modal must not open when queued input immediately starts another run")
	}
}

func TestPlanApprovalModalOptionsAndFreshSession(t *testing.T) {
	t.Run("keep context switches exec profile and syncs status bar", func(t *testing.T) {
		m, _, home := newPlanModalTestModel(t, pubconfig.PlanSettings{
			Model:             "claude-opus-4-8",
			ThinkingLevel:     "high",
			ExecModel:         "gpt-4o",
			ExecThinkingLevel: "medium",
		})
		cfgPath := filepath.Join(home, "config.toml")
		origTOML := []byte("model = \"gpt-4o-mini\"\nthinking_level = \"low\"\n")
		if err := os.WriteFile(cfgPath, origTOML, 0o644); err != nil {
			t.Fatal(err)
		}
		origDefaultThink := m.live.DefaultThinkingLevel

		next, _ := m.execSlash("/plan on", false)
		m = next.(Model)
		if m.live.Model != "claude-opus-4-8" || m.live.ThinkingLevel != agentcore.ThinkingHigh {
			t.Fatalf("plan enter did not switch live profile: %s/%s", m.live.Model, m.live.ThinkingLevel)
		}
		if m.statusBar.model != "claude-opus-4-8" || m.statusBar.thinking != "high" {
			t.Fatalf("status bar not synced on plan enter: %s/%s", m.statusBar.model, m.statusBar.thinking)
		}

		var gotPrompt string
		m.startRunFn = func(p string) (chan tea.Msg, tea.Cmd) {
			gotPrompt = p
			return make(chan tea.Msg), nil
		}
		m = simulatePlanDraftRunEnd(t, m, "## Keep Plan")
		next, _ = m.Update(tea.KeyPressMsg{Code: '1', Text: "1"})
		m = next.(Model)

		if m.session.work.Plan || m.planModal.active || gotPrompt == "" {
			t.Fatalf("option 1 failed: plan=%v modal=%v prompt=%q", m.session.work.Plan, m.planModal.active, gotPrompt)
		}
		if m.live.Model != "gpt-4o" || m.live.ThinkingLevel != agentcore.ThinkingMedium {
			t.Fatalf("option 1 did not switch to exec profile: %s/%s", m.live.Model, m.live.ThinkingLevel)
		}
		if m.statusBar.model != "gpt-4o" || m.statusBar.thinking != "medium" {
			t.Fatalf("status bar not synced on exec approve: %s/%s", m.statusBar.model, m.statusBar.thinking)
		}
		if m.live.DefaultThinkingLevel != origDefaultThink {
			t.Fatalf("DefaultThinkingLevel mutated: got %q want %q", m.live.DefaultThinkingLevel, origDefaultThink)
		}
		afterTOML, err := os.ReadFile(cfgPath)
		if err != nil || string(afterTOML) != string(origTOML) {
			t.Fatalf("config.toml mutated: %q (err=%v)", afterTOML, err)
		}
	})

	t.Run("fresh session links parent and keeps old session resumable", func(t *testing.T) {
		m, store, _ := newPlanModalTestModel(t, pubconfig.PlanSettings{})
		m.session.work.State = agenttool.NewGoalState()
		m.session.work.State.Start("old-goal", "old paused objective", 0)
		m.session.work.State.SetStatus(agenttool.GoalPaused)
		// Give old planning session persisted messages so it exists in store.
		m.session.agentCtx.Messages = agentcore.MessageList{
			agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("planning chatter")}},
		}
		if err := m.session.persist(); err != nil {
			t.Fatal(err)
		}
		oldID := m.session.header.ID

		var gotPrompt string
		m.startRunFn = func(p string) (chan tea.Msg, tea.Cmd) {
			gotPrompt = p
			return make(chan tea.Msg), nil
		}
		m = simulatePlanDraftRunEnd(t, m, "## Fresh Plan Body")
		next, _ := m.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
		m = next.(Model)

		if m.session.header.ID == oldID || m.session.header.ParentSession != oldID {
			t.Fatalf("fresh session header mismatch: id=%q parent=%q want parent=%q", m.session.header.ID, m.session.header.ParentSession, oldID)
		}
		if got := m.session.work.State.Snapshot(); got.Status != agenttool.GoalIdle || got.Objective != "" {
			t.Fatalf("fresh session leaked old goal state: %+v", got)
		}
		if !strings.Contains(gotPrompt, "Fresh Plan Body") || !strings.Contains(gotPrompt, oldID) {
			t.Fatalf("fresh prompt missing approved plan or oldID: %q", gotPrompt)
		}
		if len(m.session.agentCtx.Messages) != 1 || strings.Contains(agentcore.ContentToText(m.session.agentCtx.Messages[0].(agentcore.UserMessage).Content), "planning chatter") {
			// Note: startRunFn stub does not append the prompt; verify old planning chatter was cleared.
			if len(m.session.agentCtx.Messages) != 0 {
				t.Fatalf("fresh session retained old messages: %+v", m.session.agentCtx.Messages)
			}
		}

		// Old session must still be resumable in store with exited plan state.
		list, err := store.List()
		if err != nil {
			t.Fatal(err)
		}
		foundOld := false
		for _, h := range list {
			if h.ID == oldID {
				foundOld = true
			}
		}
		if !foundOld {
			t.Fatalf("old session %q missing from resumable list: %+v", oldID, list)
		}
		if st, ok := cli.LoadPlanState(store, oldID, ""); !ok || st.Mode != internalplan.ModeDefault {
			t.Fatalf("old session plan state should be exited ModeDefault, got ok=%v st=%+v", ok, st)
		}
	})

	t.Run("goal option activates bounded goal", func(t *testing.T) {
		m, _, _ := newPlanModalTestModel(t, pubconfig.PlanSettings{})
		m = simulatePlanDraftRunEnd(t, m, "## Goal Plan Body")
		next, _ := m.Update(tea.KeyPressMsg{Code: '3', Text: "3"})
		m = next.(Model)

		if m.session.work.Plan || m.session.work.State.Snapshot().Status != agenttool.GoalActive {
			t.Fatalf("option 3 did not start goal: plan=%v snap=%+v", m.session.work.Plan, m.session.work.State.Snapshot())
		}
		if !strings.Contains(m.session.work.State.Snapshot().Objective, "Goal Plan Body") {
			t.Fatalf("goal objective missing draft: %q", m.session.work.State.Snapshot().Objective)
		}
		_ = context.Background()
	})
}

func TestPlanClearSyncsStatusBarAndInvalidApproveStaysAtomic(t *testing.T) {
	m, _, _ := newPlanModalTestModel(t, pubconfig.PlanSettings{
		Model:             "claude-opus-4-8",
		ThinkingLevel:     "high",
		ExecThinkingLevel: "invalid-effort",
	})
	next, _ := m.execSlash("/plan on", false)
	m = next.(Model)
	if m.statusBar.model != "claude-opus-4-8" || m.statusBar.thinking != "high" {
		t.Fatalf("status bar mismatch on plan enter: %s/%s", m.statusBar.model, m.statusBar.thinking)
	}

	// Failed /plan goal with invalid exec_thinking_level must not exit Plan or start Goal.
	m = simulatePlanDraftRunEnd(t, m, "## Plan Atomic")
	next, _ = m.execSlash("/plan goal", false)
	m = next.(Model)
	if !m.session.work.Plan || m.session.work.State.Snapshot().Status == agenttool.GoalActive {
		t.Fatalf("invalid exec_thinking_level leaked state: plan=%v goal=%v", m.session.work.Plan, m.session.work.State.Snapshot().Status)
	}

	// /clear exits Plan, restores live config, and syncs status bar back to baseline.
	next, _ = m.execSlash("/clear", false)
	m = next.(Model)
	if m.live.Model != "gpt-4o-mini" || m.live.ThinkingLevel != agentcore.ThinkingLow {
		t.Fatalf("/clear did not restore baseline live config: %s/%s", m.live.Model, m.live.ThinkingLevel)
	}
	if m.statusBar.model != "gpt-4o-mini" || m.statusBar.thinking != "low" {
		t.Fatalf("/clear did not sync status bar: %s/%s", m.statusBar.model, m.statusBar.thinking)
	}
}

func TestResumeWithResumeConfigDoesNotOverwriteTargetModel(t *testing.T) {
	m, store, _ := newPlanModalTestModel(t, pubconfig.PlanSettings{
		Model:         "claude-opus-4-8",
		ThinkingLevel: "high",
	})
	// Save a target session to resume into.
	targetHeader := session.SessionHeader{ID: "target-session-1", Model: "target-model", Provider: "openai"}
	if err := store.Save(targetHeader, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hello target")}},
	}); err != nil {
		t.Fatal(err)
	}

	// Enter Plan mode on the current session (captures gpt-4o-mini as old snapshot).
	next, _ := m.execSlash("/plan on", false)
	m = next.(Model)
	if m.live.Model != "claude-opus-4-8" {
		t.Fatalf("expected plan model, got %q", m.live.Model)
	}

	// Resume target session whose resumeConfig sets live.Model = "target-model".
	m.session.resumeConfig = func(_ session.SessionHeader, live *cli.LiveConfig, _ *provider.CredentialStore) error {
		live.Model = "target-model"
		live.ProviderName = "openai"
		live.ThinkingLevel = agentcore.ThinkingMedium
		return nil
	}
	if _, _, err := m.session.resume("target-session-1"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if m.live.Model != "target-model" || m.live.ThinkingLevel != agentcore.ThinkingMedium {
		t.Fatalf("resume overwrote target session model with old Plan snapshot: %s/%s", m.live.Model, m.live.ThinkingLevel)
	}
	if m.live.PrePlanHeader != nil {
		t.Fatal("resume into default session must clear old PrePlanHeader")
	}
}

func TestPlanFreshFailureRollsBackLiveAndSnapshot(t *testing.T) {
	m, _, home := newPlanModalTestModel(t, pubconfig.PlanSettings{
		Model:             "claude-opus-4-8",
		ThinkingLevel:     "high",
		ExecModel:         "gpt-4o",
		ExecThinkingLevel: "medium",
	})
	next, _ := m.execSlash("/plan on", false)
	m = next.(Model)
	if m.live.Model != "claude-opus-4-8" || m.live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Fatalf("expected plan profile, got %s/%s", m.live.Model, m.live.ThinkingLevel)
	}
	if m.live.PrePlanHeader == nil {
		t.Fatal("expected PrePlanHeader while in Plan mode")
	}

	// Make s.persist() fail deterministically by placing a directory at the session file path.
	m.session.agentCtx.Messages = agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("msg")}},
	}
	blocker := filepath.Join(home, "sessions", m.session.header.ID+".jsonl")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}

	m = simulatePlanDraftRunEnd(t, m, "## Fresh Rollback Plan")
	next, _ = m.execSlash("/plan proceed fresh", false)
	m = next.(Model)

	if !m.session.work.Plan {
		t.Fatal("failed fresh session must keep Plan mode active")
	}
	if m.live.Model != "claude-opus-4-8" || m.live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Fatalf("failed fresh session did not roll back live config: %s/%s", m.live.Model, m.live.ThinkingLevel)
	}
	if m.statusBar.model != "claude-opus-4-8" || m.statusBar.thinking != "high" {
		t.Fatalf("failed fresh session did not roll back status bar: %s/%s", m.statusBar.model, m.statusBar.thinking)
	}
	if m.live.PrePlanHeader == nil {
		t.Fatal("failed fresh session lost PrePlanHeader")
	}

	// Plan exit must still restore the original pre-plan baseline snapshot.
	next, _ = m.execSlash("/plan off", false)
	m = next.(Model)
	if m.live.Model != "gpt-4o-mini" || m.live.ThinkingLevel != agentcore.ThinkingLow {
		t.Fatalf("plan exit after failed fresh did not restore baseline: %s/%s", m.live.Model, m.live.ThinkingLevel)
	}
}

func TestPlanModelPickerTracksThinkingOverride(t *testing.T) {
	m, _, _ := newPlanModalTestModel(t, pubconfig.PlanSettings{
		Model:         "claude-opus-4-8",
		ThinkingLevel: "high",
	})
	m.live.ConfiguredModels = []pubconfig.ModelEntry{
		{
			ID:            "picked-model",
			Provider:      "openai",
			ThinkingLevel: "max",
		},
	}

	next, _ := m.execSlash("/plan on", false)
	m = next.(Model)
	if m.live.Model != "claude-opus-4-8" || m.live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Fatalf("expected plan profile, got %s/%s", m.live.Model, m.live.ThinkingLevel)
	}

	m, _, ok := m.applyModelChoice("picked-model")
	if !ok {
		t.Fatal("applyModelChoice failed")
	}
	if !m.session.work.UserOverrodeModel() || !m.session.work.UserOverrodeThinking() {
		t.Fatalf("expected both model and thinking overrides marked, got model=%v think=%v",
			m.session.work.UserOverrodeModel(), m.session.work.UserOverrodeThinking())
	}
	if m.live.PrePlanHeader == nil || !m.live.PrePlanHeader.OverrideModel || !m.live.PrePlanHeader.OverrideThink {
		t.Fatalf("expected PrePlanHeader overrides set, got %+v", m.live.PrePlanHeader)
	}

	// Exiting Plan mode must preserve the user-selected model AND thinking level.
	next, _ = m.execSlash("/plan off", false)
	m = next.(Model)
	if m.live.Model != "picked-model" || m.live.ThinkingLevel != agentcore.ThinkingMax {
		t.Fatalf("plan exit overwrote picker-selected model/thinking: %s/%s", m.live.Model, m.live.ThinkingLevel)
	}
}

func TestPlanSameValueExplicitOverridesPreservedOnExit(t *testing.T) {
	m, _, _ := newPlanModalTestModel(t, pubconfig.PlanSettings{
		Model:         "claude-opus-4-8",
		ThinkingLevel: "high",
	})
	slash, err := prompts.BuildSlashRegistry(m.live, m.creds, nil, nil, prompts.PromptTemplateSources{})
	if err != nil {
		t.Fatal(err)
	}
	m.slash = slash

	next, _ := m.execSlash("/plan on", false)
	m = next.(Model)
	if m.live.Model != "claude-opus-4-8" || m.live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Fatalf("expected plan profile, got %s/%s", m.live.Model, m.live.ThinkingLevel)
	}

	// Explicitly run /think high and /model claude-opus-4-8 matching current Plan values.
	next, _ = m.execSlash("/think high", false)
	m = next.(Model)
	next, _ = m.execSlash("/model claude-opus-4-8", false)
	m = next.(Model)

	if !m.session.work.UserOverrodeModel() || !m.session.work.UserOverrodeThinking() {
		t.Fatalf("expected explicit same-value /model and /think to mark overrides, got model=%v think=%v",
			m.session.work.UserOverrodeModel(), m.session.work.UserOverrodeThinking())
	}

	// Exiting Plan must keep the explicitly selected model and thinking level.
	next, _ = m.execSlash("/plan off", false)
	m = next.(Model)
	if m.live.Model != "claude-opus-4-8" || m.live.ThinkingLevel != agentcore.ThinkingHigh {
		t.Fatalf("plan exit reverted explicit same-value overrides: %s/%s", m.live.Model, m.live.ThinkingLevel)
	}
}
