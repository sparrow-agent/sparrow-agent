// This file holds PersistTurn, the session-tree persistence step shared by the
// REPL loop and the /goal autonomous loop. It reads and advances a session's
// mutable cursor state through the Host contract, so a command need not import
// the concrete replDeps aggregate to persist the tail of a turn.
package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

// SyncHeaderModel updates h's Model and Provider to match an active CLI/TUI/
// headless run, clearing ModelAlias whenever the model or provider changed so
// a stale SDK alias cannot leak back on a subsequent agent.Resume.
func SyncHeaderModel(h *session.SessionHeader, model, provider string) {
	if h.Model != model || h.Provider != provider {
		h.ModelAlias = ""
	}
	h.Model = model
	h.Provider = provider
}

// PersistTurn appends the messages produced since the last persist as a new
// branch descending from the host's current leaf, advancing the leaf and the
// persisted-message cursor. Growing the tree with AppendBranch (rather than a
// full linear Save) is what lets a later /tree leaf-switch fork the on-disk
// history instead of clobbering it. If nothing new was produced it is a no-op:
// rewriting the file would regenerate entry ids and flatten the tree.
func PersistTurn(out io.Writer, h Host) {
	agentCtx := h.AgentCtx()
	// Fallback when a manual rebuild or caller replaced Messages without
	// invoking OnCompacted: re-save linearly and reset tree cursors.
	if h.Persisted() > len(agentCtx.Messages) {
		header := h.Header()
		SyncSession(&header, h.Live(), agentCtx.SystemPrompt)
		header.UpdatedAt = time.Now().UTC()
		if err := h.Store().Save(header, agentCtx.Messages); err != nil {
			fmt.Fprintf(out, "sparrow: session save failed: %v\n", err)
			return
		}
		h.SetPersisted(len(agentCtx.Messages))
		h.SetCurLeaf("")
		h.SetMsgEntryIDs(nil)
		if _, _, ids, leaf, err := h.Store().LoadActiveBranchWithIDs(header.ID, ""); err == nil {
			h.SetCurLeaf(leaf)
			h.SetMsgEntryIDs(ids)
		}
		return
	}
	tail := agentCtx.Messages[h.Persisted():]
	if len(tail) == 0 {
		return
	}
	header := h.Header()
	SyncSession(&header, h.Live(), agentCtx.SystemPrompt)
	header.UpdatedAt = time.Now().UTC()
	ids, leaf, err := h.Store().AppendBranchWithIDs(header, h.CurLeaf(), tail)
	if err != nil {
		fmt.Fprintf(out, "sparrow: session save failed: %v\n", err)
		return
	}
	h.SetCurLeaf(leaf)
	existing := h.MsgEntryIDs()
	nextIDs := make([]string, 0, len(existing)+len(ids))
	nextIDs = append(nextIDs, existing...)
	nextIDs = append(nextIDs, ids...)
	h.SetMsgEntryIDs(nextIDs)
	h.SetPersisted(len(agentCtx.Messages))
}

// CompactionHook returns a loop OnCompacted callback that persists unsaved
// pre-compaction messages plus a non-destructive compaction entry descending
// from the host's current leaf, keeping existing branches intact.
func CompactionHook(out io.Writer, h Host) func(preMsgs agentcore.MessageList, res *compaction.CompactionResult, now int64) {
	return func(preMsgs agentcore.MessageList, res *compaction.CompactionResult, now int64) {
		if h == nil || h.Store() == nil || res == nil {
			return
		}
		persisted := h.Persisted()
		if persisted > len(preMsgs) {
			persisted = len(preMsgs)
		}
		ids := append([]string(nil), h.MsgEntryIDs()...)
		if len(ids) < persisted && h.CurLeaf() != "" {
			if _, _, loadedIDs, _, err := h.Store().LoadActiveBranchWithIDs(h.Header().ID, h.CurLeaf()); err == nil {
				ids = loadedIDs
			}
		}

		header := h.Header()
		header.UpdatedAt = time.UnixMilli(now).UTC()
		if live := h.Live(); live != nil {
			SyncSession(&header, live, h.AgentCtx().SystemPrompt)
		}

		curLeaf := h.CurLeaf()
		if persisted < len(preMsgs) {
			tail := preMsgs[persisted:]
			appendedIDs, leaf, err := h.Store().AppendBranchWithIDs(header, curLeaf, tail)
			if err != nil {
				fmt.Fprintf(out, "sparrow: compaction persist failed: %v\n", err)
				return
			}
			ids = append(ids, appendedIDs...)
			curLeaf = leaf
		}

		firstKeptID := ""
		if res.FirstKeptIndex >= 0 && res.FirstKeptIndex < len(ids) {
			firstKeptID = ids[res.FirstKeptIndex]
		}
		var details json.RawMessage
		if b, err := json.Marshal(res.Details); err == nil {
			details = b
		}
		compID, err := h.Store().AppendCompaction(
			header, curLeaf, firstKeptID, res.Summary, res.TokensBefore, details, time.UnixMilli(now).UTC(),
		)
		if err != nil {
			fmt.Fprintf(out, "sparrow: compaction persist failed: %v\n", err)
			return
		}

		nextIDs := make([]string, 0, 1+len(ids))
		nextIDs = append(nextIDs, compID)
		if res.FirstKeptIndex >= 0 && res.FirstKeptIndex < len(ids) {
			nextIDs = append(nextIDs, ids[res.FirstKeptIndex:]...)
		}
		h.SetMsgEntryIDs(nextIDs)
		h.SetCurLeaf(compID)
		h.SetPersisted(len(nextIDs))
	}
}

// ResumeFunc re-resolves launch options against a newly selected session.
type ResumeFunc func(session.SessionHeader, *LiveConfig, *provider.CredentialStore) error

// SyncSession records the non-secret route identity. Connection is the catalog
// entry id before canonicalization. Credentials are looked up again on resume.
func SyncSession(h *session.SessionHeader, live *LiveConfig, prompt string) {
	if live == nil {
		return
	}
	model := live.Model
	prov := live.ProviderName
	thinking := live.ThinkingLevel
	proto := live.Protocol
	baseURL := live.BaseURL
	conn := ""
	if live.ActiveModelEntry != nil {
		conn = live.ActiveModelEntry.ID
	}
	if base := live.PrePlanHeader; base != nil {
		if !base.OverrideModel {
			model = base.Model
			prov = base.ProviderName
			proto = base.Protocol
			baseURL = base.BaseURL
			conn = base.Connection
		}
		if !base.OverrideThink {
			thinking = base.ThinkingLevel
		}
	}
	SyncHeaderModel(h, model, prov)
	h.ThinkingLevel = string(thinking)
	h.SystemPrompt = prompt
	h.Connection = conn
	h.Protocol = proto
	h.BaseURL = ""
	if u, err := url.Parse(baseURL); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		h.BaseURL = baseURL
	}
}
