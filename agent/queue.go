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
	clearedSteer := len(s.steerQueue) > 0
	clearedFollow := len(s.followUpQueue) > 0
	s.steerQueue = nil
	s.followUpQueue = nil
	s.stateMu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.cancelPendingUserInput("aborted")
	if clearedSteer {
		s.emitEvent(QueueUpdateEvent{Kind: "steer", Action: "cleared"})
	}
	if clearedFollow {
		s.emitEvent(QueueUpdateEvent{Kind: "follow_up", Action: "cleared"})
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
		steerCount := len(s.steerQueue)
		followCount := len(s.followUpQueue)
		s.stateMu.Unlock()
		kind := "follow_up"
		if isSteer {
			kind = "steer"
		}
		s.emitEvent(QueueUpdateEvent{
			Kind:          kind,
			Action:        "enqueued",
			SteerCount:    steerCount,
			FollowUpCount: followCount,
		})
		return nil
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
	if s.state != stateRunning || !s.queueOpen || len(s.steerQueue) == 0 {
		s.stateMu.Unlock()
		return nil
	}
	out := s.steerQueue
	s.steerQueue = nil
	followCount := len(s.followUpQueue)
	s.stateMu.Unlock()

	s.emitEvent(QueueUpdateEvent{
		Kind:          "steer",
		Action:        "dequeued",
		SteerCount:    0,
		FollowUpCount: followCount,
	})
	return out
}

// drainFollowUpMessages pops pending steer messages (if a steer arrived during
// a no-tool turn) or follow-up messages in FIFO order. When closeWhenEmpty is
// true and both queues are empty, it atomically closes the queue window under
// stateMu so a concurrent Steer/FollowUp cannot succeed after the run has
// already decided to settle.
func (s *Session) drainFollowUpMessages(ctx context.Context, _ *agentcore.AgentContext, closeWhenEmpty bool) []agentcore.AgentMessage {
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	s.stateMu.Lock()
	if s.state != stateRunning || !s.queueOpen {
		s.stateMu.Unlock()
		return nil
	}
	if len(s.steerQueue) > 0 {
		out := s.steerQueue
		s.steerQueue = nil
		followCount := len(s.followUpQueue)
		s.stateMu.Unlock()
		s.emitEvent(QueueUpdateEvent{
			Kind:          "steer",
			Action:        "dequeued",
			SteerCount:    0,
			FollowUpCount: followCount,
		})
		return out
	}
	if len(s.followUpQueue) > 0 {
		out := s.followUpQueue
		s.followUpQueue = nil
		steerCount := len(s.steerQueue)
		s.stateMu.Unlock()
		s.emitEvent(QueueUpdateEvent{
			Kind:          "follow_up",
			Action:        "dequeued",
			SteerCount:    steerCount,
			FollowUpCount: 0,
		})
		return out
	}
	if closeWhenEmpty {
		s.queueOpen = false
	}
	s.stateMu.Unlock()
	return nil
}

// repairResumedMessages applies RepairUnclosedToolCalls semantics to a resumed
// branch while keeping entryIDs and leafID strictly index-aligned with msgs.
//
//   - Trailing empty aborted assistant messages are trimmed from msgs, entryIDs,
//     and leafID (rewinding leafID to the last surviving entry so the next turn
//     does not attach underneath the discarded placeholder).
//   - Synthetic ToolResultMessages inserted mid-history receive an empty ID
//     slot ("") while shifting all subsequent real entry IDs to their new
//     indices so compaction/branch references remain accurate.
//   - Synthetic ToolResultMessages appended strictly at the tail are left
//     beyond len(entryIDs) so the next Prompt persists them naturally.
func repairResumedMessages(msgs agentcore.MessageList, entryIDs []string, leafID string, now int64) (agentcore.MessageList, []string, string) {
	if len(msgs) == 0 {
		return msgs, entryIDs, leafID
	}
	repaired := agentcore.RepairUnclosedToolCalls(msgs, now)
	if len(entryIDs) != len(msgs) {
		return repaired, entryIDs, leafID
	}

	// 1. Check how many trailing empty aborted assistant messages were trimmed.
	origEnd := len(msgs)
	for origEnd > 0 {
		am, ok := msgs[origEnd-1].(agentcore.AssistantMessage)
		if !ok || am.StopReason != agentcore.StopReasonAborted || len(am.ToolCalls()) > 0 || agentcore.ContentToText(am.Content) != "" || hasNonEmptyAssistantBlock(am) {
			break
		}
		origEnd--
	}
	if origEnd < len(msgs) {
		trimmedIDs := entryIDs[:origEnd]
		if origEnd == 0 {
			leafID = ""
		} else if entryIDs[len(msgs)-1] == leafID {
			leafID = trimmedIDs[len(trimmedIDs)-1]
		}
		entryIDs = trimmedIDs
		msgs = msgs[:origEnd]
	}

	if len(repaired) == len(msgs) {
		return repaired, entryIDs, leafID
	}

	// 2. Align repaired messages with original entryIDs by matching the original
	// slice in order; synthetic mid-history insertions get "", and trailing
	// synthetic tool results are omitted from alignedIDs so they get persisted.
	alignedIDs := make([]string, 0, len(repaired))
	origIdx := 0
	for i := 0; i < len(repaired); i++ {
		if origIdx < len(msgs) && repaired[i].Role() == msgs[origIdx].Role() {
			// Distinguish an original ToolResultMessage from a synthetic aborted one
			// by checking ToolCallID when both are tool results.
			if origTR, ok := msgs[origIdx].(agentcore.ToolResultMessage); ok {
				if repTR, ok2 := repaired[i].(agentcore.ToolResultMessage); ok2 && repTR.ToolCallID == origTR.ToolCallID {
					alignedIDs = append(alignedIDs, entryIDs[origIdx])
					origIdx++
					continue
				}
			} else {
				alignedIDs = append(alignedIDs, entryIDs[origIdx])
				origIdx++
				continue
			}
		}
		// Synthetic message inserted by RepairUnclosedToolCalls.
		if origIdx < len(msgs) {
			// Mid-history insertion: preserve index alignment for later entries.
			alignedIDs = append(alignedIDs, "")
		}
		// Trailing insertion (origIdx == len(msgs)): omit from alignedIDs so
		// the next Prompt persists these repaired tool results.
	}
	return repaired, alignedIDs, leafID
}

func hasNonEmptyAssistantBlock(am agentcore.AssistantMessage) bool {
	for _, b := range am.Content {
		switch v := b.(type) {
		case agentcore.TextContent:
			if v.Text != "" {
				return true
			}
		case agentcore.ThinkingContent:
			if v.Thinking != "" {
				return true
			}
		case agentcore.ToolCallContent:
			return true
		case agentcore.ImageContent:
			if v.Data != "" {
				return true
			}
		}
	}
	return false
}
