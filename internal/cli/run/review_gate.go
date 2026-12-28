package run

import (
	"context"
	"sync"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
	"github.com/sparrow-agent/sparrow-agent/internal/review"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// ReviewGateSession binds a review.DeliveryGate to a session's shared snapshot
// recorder and exposes a runtime.OnStop seam. It is safe for concurrent use; UI
// layers must only read DrainNotices/LastSummary after the run goroutine joins
// (never mutate Bubble Tea state from inside the gate callback).
type ReviewGateSession struct {
	gate *review.DeliveryGate

	mu      sync.Mutex
	notices []string
}

// NewReviewGateSession constructs a session-scoped gate. level is normalized by
// review.NewDeliveryGate. isTrusted must gate execution of repository code.
// Returns nil when !enabled or toolRoot is empty.
func NewReviewGateSession(enabled bool, level, toolRoot string, snap *agenttool.FileSnapshotRecorder, isTrusted func() bool) *ReviewGateSession {
	if !enabled || toolRoot == "" {
		return nil
	}
	s := &ReviewGateSession{}
	g := review.NewDeliveryGate(review.GateConfig{
		Cwd:        toolRoot,
		Level:      level,
		MaxRetries: 2,
		IsTrusted:  isTrusted,
		Snap:       snap,
		OnNotice: func(msg string) {
			s.mu.Lock()
			s.notices = append(s.notices, msg)
			s.mu.Unlock()
		},
	})
	s.gate = g
	return s
}

// BeginRun captures the per-run baseline before agent tools execute.
func (s *ReviewGateSession) BeginRun(ctx context.Context) {
	if s == nil || s.gate == nil {
		return
	}
	s.mu.Lock()
	s.notices = nil
	s.mu.Unlock()
	s.gate.BeginRun(ctx)
}

// Install chains the gate onto cfg.OnStop so the gate runs before any previous
// Stop hook (a blocking Stop hook never runs on unverified code, and a blocking
// gate always resets steering's closing state because Steering.Install wraps
// OnStop afterwards).
func (s *ReviewGateSession) Install(cfg *runtime.RunConfig) {
	if s == nil || s.gate == nil || cfg == nil {
		return
	}
	prev := cfg.OnStop
	cfg.OnStop = func(ctx context.Context, ac *agentcore.AgentContext) *runtime.StopDecision {
		if ctx.Err() != nil {
			return nil
		}
		if guidance, block := s.gate.Check(ctx); block && ctx.Err() == nil {
			return &runtime.StopDecision{Block: true, Guidance: guidance}
		}
		if prev != nil {
			return prev(ctx, ac)
		}
		return nil
	}
}

// DrainNotices returns and clears gate bounce notices accumulated so far.
func (s *ReviewGateSession) DrainNotices() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]string(nil), s.notices...)
	s.notices = nil
	return out
}

// LastSummary returns the latest verification summary ("" if none ran).
func (s *ReviewGateSession) LastSummary() string {
	if s == nil || s.gate == nil {
		return ""
	}
	return s.gate.LastSummary()
}

// LastOutcome returns a copy of the latest gate outcome, or nil.
func (s *ReviewGateSession) LastOutcome() *review.GateOutcome {
	if s == nil || s.gate == nil {
		return nil
	}
	return s.gate.LastOutcome()
}

// VerificationFailed reports whether checks actually ran and did not pass.
func (s *ReviewGateSession) VerificationFailed() bool {
	out := s.LastOutcome()
	return out != nil && out.Ran && !out.Passed
}
