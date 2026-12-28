package tui

import (
	"context"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/hooks"
)

type sessionObserverProbe struct{ session string }

func (p *sessionObserverProbe) Evaluate(ctx context.Context, _ hooks.HookConfig, in hooks.HookInput) (hooks.HookOutput, error) {
	if ctx.Err() == nil {
		p.session = in.SessionID
	}
	return hooks.HookOutput{}, nil
}
func TestObserverRebindUsesFreshContext(t *testing.T) {
	s := &runSession{cwd: t.TempDir()}
	s.dispatcher = hooks.NewDispatcher(hooks.HookSet{"SessionEnd": {{Hooks: []hooks.HookConfig{{Type: "prompt", Prompt: "cleanup"}}}}, "PreCompact": {{Hooks: []hooks.HookConfig{{Type: "prompt", Prompt: "check"}}}}}, s.cwd, nil)
	probe := &sessionObserverProbe{}
	s.dispatcher.SetEvaluator(probe)
	s.hookDeps.SessionID = "old"
	ctx, cancel := context.WithCancel(t.Context())
	old := s.runObserver(ctx)
	cancel()
	s.header.ID = "fresh"
	s.rebindSessionHooks("resume")
	defer s.subagentTracker.Close()
	old(agentcore.AgentEndEvent{})
	old(agentcore.CompactionEvent{})
	if probe.session != "" {
		t.Fatal(probe.session)
	}
	s.runObserver(t.Context())(agentcore.CompactionEvent{})
	if probe.session != "fresh" {
		t.Fatal(probe.session)
	}
}
