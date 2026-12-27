package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

func TestSteerBoundaries(t *testing.T) {
	q := &Steering{}
	reminders := 0
	cfg := runtime.RunConfig{GetFollowUpMessages: func(context.Context, *agentcore.AgentContext) []agentcore.AgentMessage {
		reminders++
		if reminders == 1 {
			return []agentcore.AgentMessage{agentcore.UserMessage{}}
		}
		return nil
	}}
	q.Install(&cfg)
	q.Submit("/steer one")
	q.Submit("/steer two")
	got := cfg.GetSteeringMessages(t.Context())
	if len(got) != 2 || agentcore.ContentToText(got[1].(agentcore.UserMessage).Content) != "two" || len(cfg.GetSteeringMessages(t.Context())) != 0 {
		t.Fatal(got)
	}
	q.Submit("/steer skip")
	q.Submit("/steer clear")
	if len(cfg.GetSteeringMessages(t.Context())) != 0 {
		t.Fatal("clear failed")
	}
	q.Submit("/steer after")
	if len(cfg.GetFollowUpMessages(t.Context(), nil)) != 1 || reminders != 0 {
		t.Fatal("lost steer or reminder")
	}
	if len(cfg.GetFollowUpMessages(t.Context(), nil)) != 1 || reminders != 1 {
		t.Fatal("lost reminder")
	}
	if len(cfg.GetFollowUpMessages(t.Context(), nil)) != 0 || !strings.Contains(q.Submit("/steer late"), "ending") {
		t.Fatal("late acceptance")
	}
}
func TestSteerCancellation(t *testing.T) {
	q := &Steering{}
	q.Submit("/steer cancel")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if len(q.drain(ctx, false)) != 0 || q.Close() != 1 || len(q.drain(t.Context(), false)) != 0 {
		t.Fatal("leaked steering")
	}
}

func TestSteerAfterBlockedStop(t *testing.T) {
	q := &Steering{}
	cfg := runtime.RunConfig{OnStop: func(context.Context, *agentcore.AgentContext) *runtime.StopDecision {
		return &runtime.StopDecision{Block: true}
	}}
	q.Install(&cfg)
	cfg.GetFollowUpMessages(t.Context(), nil)
	if !strings.Contains(q.Submit("/steer late"), "ending") {
		t.Fatal("accepted while settling")
	}
	if !cfg.OnStop(t.Context(), nil).Block {
		t.Fatal("lost stop decision")
	}
	q.Submit("/steer resumed")
	if len(cfg.GetFollowUpMessages(t.Context(), nil)) != 1 {
		t.Fatal("missed continuation")
	}
	cfg.GetFollowUpMessages(t.Context(), nil)
	q.Close()
	cfg.OnStop(t.Context(), nil)
	if !strings.Contains(q.Submit("/steer late"), "ending") {
		t.Fatal("reopened canceled queue")
	}
}
