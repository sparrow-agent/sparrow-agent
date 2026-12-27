package cli

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/runtime"
)

// Steering follows the SDK's FIFO policy. Each run owns one instance; its
// closing boundary is serialized with Submit to prevent silent late enqueues.
type Steering struct {
	mu       sync.Mutex
	pending  []agentcore.AgentMessage
	closed   bool
	settling bool
}

func IsSteer(line string) bool { return line == "/steer" || strings.HasPrefix(line, "/steer ") }

func (q *Steering) Submit(line string) string {
	if q == nil {
		return "steer: no running prompt"
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.settling {
		return "steer: run already ending"
	}
	arg := strings.TrimSpace(strings.TrimPrefix(line, "/steer"))
	switch arg {
	case "clear":
		q.pending = nil
		return "steering cleared"
	case "":
	default:
		if len(q.pending) >= 64 {
			return "steering queue full; instruction not queued"
		}
		q.pending = append(q.pending, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(arg)}})
	}
	return fmt.Sprintf("steering pending: %d", len(q.pending))
}

func (q *Steering) Close() int {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	n := len(q.pending)
	q.closed = true
	q.pending = nil
	return n
}

func (q *Steering) drain(ctx context.Context, closing bool) []agentcore.AgentMessage {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ctx.Err() != nil || q.closed {
		return nil
	}
	batch := q.pending
	q.pending = nil
	if closing && len(batch) == 0 {
		q.settling = true
	}
	return batch
}

// Install on both boundaries. Pending steering takes precedence over scheduled
// follow-ups without polling (and therefore consuming) a reminder prematurely.
func (q *Steering) Install(cfg *runtime.RunConfig) {
	cfg.GetSteeringMessages = func(ctx context.Context) []agentcore.AgentMessage { return q.drain(ctx, false) }
	// The follow-up queue settles before Stop runs. Reject late submissions
	// during that decision, but accept them again if Stop forces another turn.
	// Explicit Close remains final, even with a concurrent interrupt.
	if stop := cfg.OnStop; stop != nil {
		cfg.OnStop = func(ctx context.Context, ac *agentcore.AgentContext) *runtime.StopDecision {
			decision := stop(ctx, ac)
			if decision != nil && decision.Block && ctx.Err() == nil {
				q.mu.Lock()
				q.settling = false
				q.mu.Unlock()
			}
			return decision
		}
	}
	follow := cfg.GetFollowUpMessages
	cfg.GetFollowUpMessages = func(ctx context.Context, ac *agentcore.AgentContext) []agentcore.AgentMessage {
		if batch := q.drain(ctx, false); len(batch) > 0 {
			return batch
		}
		if ctx.Err() != nil {
			return nil
		}
		if follow != nil {
			if batch := follow(ctx, ac); len(batch) > 0 {
				return batch
			}
		}
		return q.drain(ctx, true)
	}
}
