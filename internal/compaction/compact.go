// This file (US-003) ties the compaction pieces together: given a message list
// and settings, it finds the cut point, extracts file operations from the
// summarized range, generates the structured summary, and returns a
// CompactionResult ready to be persisted as a session compaction entry and used
// to rebuild the agent context. Mirrors pi's prepareCompaction + compact.
package compaction

import (
	"context"
	"encoding/json"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
)

// CompactionDetails records the files touched in the compacted history, stored
// alongside a compaction entry so a later iterative compaction can seed its
// file lists. Mirrors pi's CompactionDetails.
type CompactionDetails struct {
	// ReadFiles are files read but not modified in the compacted range.
	ReadFiles []string `json:"readFiles"`
	// ModifiedFiles are files written or edited in the compacted range.
	ModifiedFiles []string `json:"modifiedFiles"`
}

// CompactionResult is the outcome of a compaction: the summary text (with file
// metadata appended), the index where retained history begins, the estimated
// tokens before compaction, and the extracted file details. Mirrors pi's
// CompactionResult, adapted to sparrow's flat message list (index vs entry id).
type CompactionResult struct {
	// Summary is the structured summary that replaces the compacted history.
	Summary string
	// FirstKeptIndex is the index of the first retained message.
	FirstKeptIndex int
	// TokensBefore is the estimated context tokens before compaction.
	TokensBefore int
	// Details holds the file operations extracted from the compacted range.
	Details CompactionDetails
	// Usage carries provider-reported token accounting from the summarization
	// call when available.
	Usage *agentcore.Usage
}

// Compact prepares and generates a compaction over msgs. It cuts at
// FindCutPoint(msgs, settings.KeepRecentTokens), summarizes messages in
// [prevCompactionIndex+1, firstKeptIndex) (seeding file ops from a prior
// compaction's details when provided), and appends <read-files>/<modified-files>
// metadata to the summary. previousSummary, when non-empty, switches to the
// iterative update template.
//
// prevCompactionIndex is the index of the last already-applied compaction point
// (-1 when none); summarization starts just after it so each compaction only
// covers the newly accumulated history. prevDetails carries that compaction's
// file lists so long-lived reads/edits survive across successive compactions.
//
// It returns (nil, nil) when there is nothing to compact (no valid cut point or
// an empty summarization range).
func Compact(
	ctx context.Context,
	stream provider.StreamFn,
	model provider.Model,
	msgs []agentcore.Message,
	settings CompactionSettings,
	prevCompactionIndex int,
	prevDetails *CompactionDetails,
	previousSummary string,
	cfg provider.StreamConfig,
) (*CompactionResult, error) {
	return CompactWithInstructions(ctx, stream, model, msgs, settings, prevCompactionIndex, prevDetails, previousSummary, "", cfg)
}

// CompactWithInstructions behaves like Compact and forwards customInstructions
// (when non-empty) to the summarization prompt.
func CompactWithInstructions(
	ctx context.Context,
	stream provider.StreamFn,
	model provider.Model,
	msgs []agentcore.Message,
	settings CompactionSettings,
	prevCompactionIndex int,
	prevDetails *CompactionDetails,
	previousSummary string,
	customInstructions string,
	cfg provider.StreamConfig,
) (*CompactionResult, error) {
	cut := FindCutPoint(msgs, settings.KeepRecentTokens)

	start := prevCompactionIndex + 1
	if start < 0 {
		start = 0
	}
	if start >= cut.FirstKeptIndex {
		// Nothing new to summarize.
		return nil, nil
	}
	toSummarize := msgs[start:cut.FirstKeptIndex]

	// Seed file ops from the previous compaction, then fold in this range.
	ops := NewFileOps()
	if prevDetails != nil {
		for _, f := range prevDetails.ReadFiles {
			ops.Read[f] = struct{}{}
		}
		for _, f := range prevDetails.ModifiedFiles {
			ops.Edited[f] = struct{}{}
		}
	}
	for _, m := range toSummarize {
		extractFileOpsFromMessage(m, ops)
	}
	readFiles, modifiedFiles := computeFileLists(ops)

	summary, usage, err := GenerateSummaryWithInstructions(ctx, stream, model, toSummarize, settings.ReserveTokens, previousSummary, customInstructions, cfg)
	if err != nil {
		return nil, err
	}
	summary += formatFileOperations(readFiles, modifiedFiles)

	return &CompactionResult{
		Summary:        summary,
		FirstKeptIndex: cut.FirstKeptIndex,
		TokensBefore:   EstimateContextTokens(msgs).Tokens,
		Details:        CompactionDetails{ReadFiles: readFiles, ModifiedFiles: modifiedFiles},
		Usage:          usage,
	}, nil
}

// Message builds the CompactionMessage to persist for this result: the summary
// text plus the estimated tokens-before and the file details (as raw JSON).
func (r *CompactionResult) Message(now int64) agentcore.CompactionMessage {
	var details json.RawMessage
	if b, err := json.Marshal(r.Details); err == nil {
		details = b
	}
	return agentcore.CompactionMessage{
		RoleField:    agentcore.RoleCompaction,
		Summary:      r.Summary,
		TokensBefore: r.TokensBefore,
		Details:      details,
		Timestamp:    now,
	}
}

// FindPreviousCompaction scans msgs backwards for the latest CompactionMessage,
// returning its index, unmarshaled Details (when valid JSON), and Summary. When
// no CompactionMessage is present, it returns (-1, nil, "").
func FindPreviousCompaction(msgs []agentcore.Message) (int, *CompactionDetails, string) {
	for i := len(msgs) - 1; i >= 0; i-- {
		cm, ok := msgs[i].(agentcore.CompactionMessage)
		if !ok {
			continue
		}
		var details *CompactionDetails
		if len(cm.Details) > 0 {
			var decoded CompactionDetails
			if err := json.Unmarshal(cm.Details, &decoded); err == nil {
				details = &decoded
			}
		}
		return i, details, cm.Summary
	}
	return -1, nil, ""
}

// RebuildContext returns the post-compaction message list: the compaction
// checkpoint followed by the retained recent messages (msgs[FirstKeptIndex:]).
// The summarized prefix is dropped and replaced by the single checkpoint,
// keeping context continuous while staying within the window. Mirrors pi's
// post-compact context reconstruction (summary entry + retained tail).
func (r *CompactionResult) RebuildContext(msgs []agentcore.Message, now int64) agentcore.MessageList {
	out := make(agentcore.MessageList, 0, len(msgs)-r.FirstKeptIndex+1)
	out = append(out, r.Message(now))
	// Historical usage measured a different prefix. Preserve it only
	// in the original transcript, never in the rebuilt context.
	for _, m := range msgs[r.FirstKeptIndex:] {
		if a, ok := m.(agentcore.AssistantMessage); ok {
			a.Usage = nil
			m = a
		}
		out = append(out, m)
	}
	return out
}
