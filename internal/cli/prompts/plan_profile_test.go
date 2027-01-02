package prompts

import (
	"testing"

	pubconfig "github.com/sparrow-agent/sparrow-agent/config"
	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

func TestPlanDualModelProfileSwitchAndManualOverride(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test-openai-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")

	live := cli.NewLiveConfig(cli.LiveConfigParams{
		Model:                "gpt-4o-mini",
		ProviderName:         "openai",
		ThinkingLevel:        agentcore.ThinkingLow,
		DefaultThinkingLevel: agentcore.ThinkingLow,
		Plan: pubconfig.PlanSettings{
			Model:         "claude-opus-4-8",
			ThinkingLevel: "high",
		},
	})
	creds := provider.NewCredentialStore(nil)
	var sw PlanProfileSwitcher
	if changed, err := sw.ApplyPlanEnter(live, creds, false, false); err != nil || !changed {
		t.Fatalf("ApplyPlanEnter: changed=%v err=%v", changed, err)
	}
	if live.Model != "claude-opus-4-8" || live.ThinkingLevel != agentcore.ThinkingHigh || live.DefaultThinkingLevel != agentcore.ThinkingLow {
		t.Fatalf("unexpected live after enter: model=%q think=%q default=%q", live.Model, live.ThinkingLevel, live.DefaultThinkingLevel)
	}

	// Manual model override in Plan mode preserves model while restoring unmodified thinking.
	live.Model = "gpt-4o"
	if !sw.ApplyPlanExit(live, creds, true, false) {
		t.Fatal("expected ApplyPlanExit to report change")
	}
	if live.Model != "gpt-4o" || live.ThinkingLevel != agentcore.ThinkingLow {
		t.Fatalf("exit did not preserve manual model and restore thinking: model=%q think=%q", live.Model, live.ThinkingLevel)
	}

	// Invalid thinking level fails atomically.
	live.Plan.ThinkingLevel = "invalid-level"
	if _, err := sw.ApplyPlanEnter(live, creds, false, false); err == nil {
		t.Fatal("expected error for invalid thinking_level")
	}
	if live.Model != "gpt-4o" || live.ThinkingLevel != agentcore.ThinkingLow {
		t.Fatalf("failed enter mutated live: model=%q think=%q", live.Model, live.ThinkingLevel)
	}
}

func TestPlanProfileKeepsSessionHeaderOnBaseline(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test-openai-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-key")

	live := cli.NewLiveConfig(cli.LiveConfigParams{
		Model:                "gpt-4o-mini",
		ProviderName:         "openai",
		ThinkingLevel:        agentcore.ThinkingLow,
		DefaultThinkingLevel: agentcore.ThinkingLow,
		Plan: pubconfig.PlanSettings{
			Model:         "claude-opus-4-8",
			ThinkingLevel: "high",
		},
	})
	creds := provider.NewCredentialStore(nil)
	var sw PlanProfileSwitcher
	if _, err := sw.ApplyPlanEnter(live, creds, false, false); err != nil {
		t.Fatal(err)
	}

	var h session.SessionHeader
	cli.SyncSession(&h, live, "sys")
	if h.Model != "gpt-4o-mini" || h.Provider != "openai" || h.ThinkingLevel != "low" {
		t.Fatalf("SyncSession leaked plan model into header: model=%q prov=%q think=%q", h.Model, h.Provider, h.ThinkingLevel)
	}

	// Manual model override updates header model while unmodified thinking stays on baseline.
	live.Model = "gpt-4o"
	live.ProviderName = "openai"
	live.PrePlanHeader.OverrideModel = true
	cli.SyncSession(&h, live, "sys")
	if h.Model != "gpt-4o" || h.ThinkingLevel != "low" {
		t.Fatalf("SyncSession did not reflect manual model override: model=%q think=%q", h.Model, h.ThinkingLevel)
	}

	sw.ApplyPlanExit(live, creds, true, false)
	if live.PrePlanHeader != nil {
		t.Fatal("ApplyPlanExit did not clear PrePlanHeader")
	}
}
