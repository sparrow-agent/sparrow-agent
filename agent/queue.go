package agent

import (
	"context"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

type sessionState int

const (
	stateIdle sessionState = iota
	stateRunning
	stateAborting
	stateClosed
)

// IsRunning reports whether a run is currently active (including while aborting
// until the run goroutine finishes settling and returns to idle).
func (s *Session) IsRunning() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.state == stateRunning || s.state == stateAborting
}

// Abort cancels the active run (if any) and clears any pending unconsumed steer
// or follow-up messages. Abort is non-blocking and idempotent; calling it on an
// idle or already-closed session is a safe no-op.
func (s *Session) Abort() {
	s.stateMu.Lock()
	if s.state != stateRunning && s.state != stateAborting {
		s.stateMu.Unlock()
		return
	}
	cancel := s.runCancel
	s.state = stateAborting
	s.queueOpen = false
	s.steerQueue = nil
	s.followUpQueue = nil
	s.stateMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

// WaitForIdle blocks until the currently active run settles back to idle (or
// the session closes), or until ctx is canceled. If the session is already idle
// or closed, WaitForIdle returns nil immediately. WaitForIdle returns ctx.Err()
// only when ctx expires before the session becomes idle.
func (s *Session) WaitForIdle(ctx context.Context) error {
	s.stateMu.Lock()
	if s.state == stateIdle || s.state == stateClosed || s.idleCh == nil {
		s.stateMu.Unlock()
		return nil
	}
	ch := s.idleCh
	s.stateMu.Unlock()

	if ctx == nil {
		<-ch
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Steer enqueues a text steering message to be injected into the active run
// after the current assistant turn and its tool calls complete. Returns
// ErrSessionClosed if closed, ErrSessionIdle if no run is active,
// ErrSessionBusy if the run is already aborting/settling, or ctx.Err() if ctx
// is already canceled.
func (s *Session) Steer(ctx context.Context, text string) error {
	return s.SteerContent(ctx, []ContentPart{TextPart(text)})
}

// SteerContent is Steer with structured text/image ContentParts.
func (s *Session) SteerContent(ctx context.Context, parts []ContentPart) error {
	return s.enqueueMessage(ctx, true, parts)
}

// FollowUp enqueues a text follow-up message to run after the active inner turn
// loop settles with no further tool calls. Returns ErrSessionClosed if closed,
// ErrSessionIdle if no run is active, ErrSessionBusy if the run is already
// aborting/settling, or ctx.Err() if ctx is already canceled.
func (s *Session) FollowUp(ctx context.Context, text string) error {
	return s.FollowUpContent(ctx, []ContentPart{TextPart(text)})
}

// FollowUpContent is FollowUp with structured text/image ContentParts.
func (s *Session) FollowUpContent(ctx context.Context, parts []ContentPart) error {
	return s.enqueueMessage(ctx, false, parts)
}

func (s *Session) enqueueMessage(ctx context.Context, isSteer bool, parts []ContentPart) error {
	s.stateMu.Lock()
	switch s.state {
	case stateClosed:
		s.stateMu.Unlock()
		return ErrSessionClosed
	case stateIdle:
		s.stateMu.Unlock()
		return ErrSessionIdle
	case stateAborting:
		s.stateMu.Unlock()
		return ErrSessionBusy
	case stateRunning:
		if s.closing || !s.queueOpen {
			s.stateMu.Unlock()
			return ErrSessionBusy
		}
	}
	s.stateMu.Unlock()

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	content, err := validateUserParts(parts)
	if err != nil {
		return err
	}

	msg := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   content,
		Timestamp: time.Now().UnixMilli(),
	}

	s.stateMu.Lock()
	switch s.state {
	case stateClosed:
		s.stateMu.Unlock()
		return ErrSessionClosed
	case stateIdle:
		s.stateMu.Unlock()
		return ErrSessionIdle
	case stateAborting:
		s.stateMu.Unlock()
		return ErrSessionBusy
	case stateRunning:
		if s.closing || !s.queueOpen {
			s.stateMu.Unlock()
			return ErrSessionBusy
		}
		if isSteer {
			s.steerQueue = append(s.steerQueue, msg)
		} else {
			s.followUpQueue = append(s.followUpQueue, msg)
		}
	}
	s.stateMu.Unlock()
	return nil
}

// drainSteerMessages pops all pending steer messages in FIFO order.
func (s *Session) drainSteerMessages(ctx context.Context) []agentcore.AgentMessage {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.state != stateRunning || !s.queueOpen || len(s.steerQueue) == 0 {
		return nil
	}
	out := s.steerQueue
	s.steerQueue = nil
	return out
}

// drainFollowUpMessages pops pending steer messages (if a steer arrived during
// a no-tool turn) or follow-up messages in FIFO order. If both queues are empty
// it atomically closes the queue window under stateMu so a concurrent
// Steer/FollowUp cannot succeed after the run has already decided to settle.
func (s *Session) drainFollowUpMessages(ctx context.Context, _ *agentcore.AgentContext) []agentcore.AgentMessage {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.state != stateRunning || !s.queueOpen {
		return nil
	}
	if len(s.steerQueue) > 0 {
		out := s.steerQueue
		s.steerQueue = nil
		return out
	}
	if len(s.followUpQueue) > 0 {
		out := s.followUpQueue
		s.followUpQueue = nil
		return out
	}
	s.queueOpen = false
	return nil
}
