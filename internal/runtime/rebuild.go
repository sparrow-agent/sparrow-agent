// Context rebuild for the "infinite context" feature (#482). Where auto-
// compaction (loop.go) collapses history *lossily* on the fly, a rebuild
// reconstructs the working context deterministically from a persisted
// checkpoint: everything before the checkpoint watermark is replaced by the
// distilled checkpoint summary, and everything at/after the watermark is kept
// verbatim. This is what the /rebuild command (REPL + TUI) invokes, and what
// the run loop (#481) will call on resume to reload a collapsed prefix instead
// of replaying the whole transcript.
//
// When no checkpoint exists yet there is nothing to reload, so a rebuild falls
// back to the ordinary lossy compaction path (the same compaction.Compact flow
// runCompaction drives) so /rebuild still shrinks an overgrown context.
//
// This file is deliberately side-effect free with respect to the loop: it never
// mutates the caller's AgentContext. It returns the rebuilt MessageList (plus a
// RebuildResult describing what happened and an equivalent CompactionEvent) so
// the CLI handlers — and, later, #481 — decide when and how to apply it.
package runtime

import (
	"context"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
)

// RebuildResult describes the outcome of a context rebuild. Messages is the
// rebuilt list ready to replace the live context; the remaining fields mirror
// CompactionEvent so a front-end can report the same before/after summary as a
// compaction.
type RebuildResult struct {
	// Messages is the rebuilt context: a single summary/checkpoint message
	// followed by the retained recent tail. When NoOp is true it is the original
	// list, unchanged.
	Messages agentcore.MessageList
	// FromCheckpoint is true when the boundary came from a persisted checkpoint;
	// false when the no-checkpoint fallback ran a lossy compaction.
	FromCheckpoint bool
	// Watermark is the boundary index used: the checkpoint watermark, or the
	// compaction cut point in the fallback path.
	Watermark int
	// SummarizedCount is how many leading messages were collapsed into the summary.
	SummarizedCount int
	// KeptCount is how many recent messages were preserved verbatim.
	KeptCount int
	// TokensBefore / TokensAfter are the estimated context tokens before and after
	// the rebuild (equal when NoOp).
	TokensBefore int
	TokensAfter  int
	// NoOp is true when nothing changed: no checkpoint existed and there was
	// nothing to compact (an empty summarization range).
	NoOp bool
}

// Event renders the rebuild as a CompactionEvent so consumers that already
// handle compaction reporting (the REPL/TUI event surfaces) can present a
// rebuild with the same shape. Reason is "rebuild".
func (r *RebuildResult) Event() agentcore.CompactionEvent {
	return agentcore.CompactionEvent{
		Reason:          "rebuild",
		TokensBefore:    r.TokensBefore,
		TokensAfter:     r.TokensAfter,
		SummarizedCount: r.SummarizedCount,
		KeptCount:       r.KeptCount,
	}
}

// RebuildFromCheckpoint reconstructs the working context for sessionID.
//
// If a checkpoint exists under memoryRoot, the compression boundary is inserted
// at checkpoint.Watermark: messages before the watermark collapse to the
// checkpoint summary (rendered as a single compaction message), and messages
// at/after the watermark are retained. An already-applied checkpoint leaves
// history intact. Stale or split boundaries are ignored.
//
// If no usable checkpoint exists and a stream is available, it falls back
// to ordinary compaction — the same
// compaction.Compact flow the loop's auto-compaction uses (runCompaction) — so
// /rebuild still shrinks the context. When there is nothing to compact the
// original list is returned with NoOp set.
//
// It performs no mutation of the caller's context and no checkpoint writes; the
// returned RebuildResult carries the rebuilt list for the caller to apply. When
// waitForCheckpoint is non-nil it is invoked before reading, so a caller that
// has an in-flight checkpoint write can block until it lands (kept as a callback
// so this stays decoupled from the loop's write path).
func RebuildFromCheckpoint(
	ctx context.Context,
	msgs agentcore.MessageList,
	sessionID, memoryRoot string,
	cfg *RunConfig,
	waitForCheckpoint func(),
) (*RebuildResult, error) {
	if waitForCheckpoint != nil {
		waitForCheckpoint()
	}
	now := nowMillis()
	tokensBefore := compaction.EstimateContextTokens(msgs).Tokens

	cp, ok, err := LoadCheckpoint(sessionID, memoryRoot)
	if err != nil {
		return nil, err
	}
	if ok {
		result := rebuildFromLoadedCheckpoint(msgs, cp, tokensBefore, now)
		if !result.NoOp || cfg == nil || (cfg.Stream == nil && cfg.SummaryStream == nil) {
			return result, nil
		}
		if len(msgs) > 0 {
			if head, ok := msgs[0].(agentcore.CompactionMessage); ok && head.Summary == cp.Summary {
				return result, nil
			}
		}
		// An unusable checkpoint cannot anchor this history. Derive
		// a fresh summary from this branch when a stream is available.
	}

	// No usable checkpoint: fall back to the ordinary lossy compaction path.
	res, err := runCompaction(ctx, msgs, cfg, "")
	if err != nil {
		return nil, err
	}
	if res == nil {
		// Nothing to summarize (no valid cut point / empty range): leave as-is.
		return &RebuildResult{
			Messages:     msgs,
			TokensBefore: tokensBefore,
			TokensAfter:  tokensBefore,
			KeptCount:    len(msgs),
			NoOp:         true,
		}, nil
	}
	rebuilt := res.RebuildContext(msgs, now)
	kept := len(rebuilt) - 1
	return &RebuildResult{
		Messages:        rebuilt,
		FromCheckpoint:  false,
		Watermark:       res.FirstKeptIndex,
		SummarizedCount: len(msgs) - kept,
		KeptCount:       kept,
		TokensBefore:    tokensBefore,
		TokensAfter:     compaction.EstimateContextTokens(rebuilt).Tokens,
	}, nil
}

// A stale checkpoint cannot safely replace an unknown prefix. Keep
// the original context intact when the anchor or boundary doesn't match.
func rebuildFromLoadedCheckpoint(msgs agentcore.MessageList, cp *Checkpoint, tokensBefore int, now int64) *RebuildResult {
	unchanged := &RebuildResult{Messages: msgs, NoOp: true, FromCheckpoint: true, KeptCount: len(msgs), TokensBefore: tokensBefore, TokensAfter: tokensBefore}
	w := cp.Watermark
	if w < 0 || w > len(msgs) || strings.TrimSpace(cp.Summary) == "" {
		return unchanged
	}
	if len(msgs) > 0 {
		// Already applied. Older checkpoints have only a positional
		// watermark, which is unsafe on any previously collapsed history.
		if head, ok := msgs[0].(agentcore.CompactionMessage); ok && (head.Summary == cp.Summary || cp.PrefixHash == "") {
			return unchanged
		}
	}
	if cp.PrefixHash != "" {
		anchor, err := checkpointPrefix(msgs[:w])
		if err != nil || anchor != cp.PrefixHash {
			return unchanged
		}
	}
	// Never start a retained tail with a result separated from its
	// assistant call. Leave the complete pair in its original context.
	if w < len(msgs) && msgs[w].Role() == agentcore.RoleToolResult {
		return unchanged
	}
	res := &compaction.CompactionResult{
		Summary:        cp.Summary,
		FirstKeptIndex: w,
		TokensBefore:   tokensBefore,
	}
	rebuilt := res.RebuildContext(msgs, now)
	kept := len(rebuilt) - 1
	return &RebuildResult{
		Messages:        rebuilt,
		FromCheckpoint:  true,
		Watermark:       w,
		SummarizedCount: w,
		KeptCount:       kept,
		TokensBefore:    tokensBefore,
		TokensAfter:     compaction.EstimateContextTokens(rebuilt).Tokens,
	}
}
