// Package headless drives sparrow's non-interactive run paths: the print /
// stream-json headless run, the session listing/resume helpers, and the
// process-isolated sub-agent JSON-RPC server (--subagent-rpc).
//
// This file gives headless / stream-json runs the same session persistence and
// resume the interactive REPL has (cmd/sparrow/interactive.go). Before this, a
// headless run built an in-memory AgentContext and threw it away on exit, so
// `--output-format stream-json` emitted no session id and `--resume`/`--continue`
// only worked in the REPL.
//
// Now a headless run is backed by a session file: resuming seeds the context
// from a prior session (and re-anchors the branch leaf), a fresh run creates a
// new session, and in both cases the run's newly produced messages are appended
// after it completes. The session id is threaded into the run so it appears in
// the first stream-json event (mirrors pi/Claude Code) and can be passed back via
// --resume to continue the run.
package headless

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// SessionStore returns the session store rooted at ~/.sparrow/sessions (or under
// SPARROW_HOME when set), creating the directory on first use. It is shared by the
// headless run path and the interactive REPL.
func SessionStore() (*session.Store, error) {
	dir := os.Getenv("SPARROW_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home dir: %w", err)
		}
		dir = filepath.Join(home, ".sparrow")
	}
	return session.NewStore(filepath.Join(dir, "sessions"))
}

// PrintSessions prints the stored sessions, most-recent first, to out.
func PrintSessions(out io.Writer) error {
	store, err := SessionStore()
	if err != nil {
		return err
	}
	headers, err := store.List()
	if err != nil {
		return err
	}
	if len(headers) == 0 {
		fmt.Fprintln(out, "no sessions")
		return nil
	}
	for _, h := range headers {
		fmt.Fprintf(out, "%s\t%s\t%s\n", h.ID, h.UpdatedAt.Local().Format("2006-01-02 15:04"), h.Model)
	}
	return nil
}

// MostRecentSessionID returns the id of the most recently updated session, or
// "" if there are none in the current project.
func MostRecentSessionID() (string, error) {
	store, err := SessionStore()
	if err != nil {
		return "", err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	headers, err := store.Public().List(pubsession.ListFilter{Cwd: cwd})
	if err != nil {
		return "", err
	}
	if len(headers) == 0 {
		return "", nil
	}
	return headers[0].ID, nil
}

type pendingCompaction struct {
	preMsgs agentcore.MessageList
	res     *compaction.CompactionResult
	now     int64
}

// headlessSession is the session state backing one headless run: the store, the
// header (whose ID is the session id emitted and used for resume), and the
// branch-tracking cursor (curLeaf/persisted) so the run's messages append as a
// branch descending from the resumed leaf rather than flattening the tree.
type headlessSession struct {
	store   *session.Store
	header  session.SessionHeader
	curLeaf string // active leaf id to descend from; "" for a fresh session
	// persisted is the number of agentCtx.Messages already on disk before the
	// run; persist appends only Messages[persisted:] as a new branch.
	persisted          int
	msgEntryIDs        []string
	persistMu          sync.Mutex
	compactionErr      error
	pendingCompactions []pendingCompaction
	// model/provider are the model and provider the run actually used, refreshed
	// onto the header before persisting so a resumed run does not write back the
	// original session's stale values (matching the REPL, repl.go persistTurn).
	model    string
	provider string
}

// openHeadlessSession resolves the session backing a headless run: it resumes an
// existing session when resumeID is set (seeding priorMsgs and re-anchoring the
// branch leaf) or creates a fresh session header otherwise. It returns the prior
// messages to seed into the context ahead of the new prompt, plus the session
// state used to persist the run afterward.
func openHeadlessSession(resumeID, model, providerName, sysPrompt string) (agentcore.MessageList, headlessSession, error) {
	store, err := SessionStore()
	if err != nil {
		return nil, headlessSession{}, err
	}
	now := time.Now().UTC()

	if resumeID != "" {
		h, msgs, ids, curLeaf, err := store.LoadActiveBranchWithIDs(resumeID, "")
		if err != nil {
			return nil, headlessSession{}, err
		}
		// A resumed header keeps its own SystemPrompt when present so the run is
		// faithful to the original session.
		if h.SystemPrompt == "" {
			h.SystemPrompt = sysPrompt
		}
		return msgs, headlessSession{
			store:       store,
			header:      h,
			curLeaf:     curLeaf,
			persisted:   len(msgs),
			msgEntryIDs: ids,
			model:       model,
			provider:    providerName,
		}, nil
	}

	header := session.SessionHeader{
		ID:           session.NewID(now),
		CreatedAt:    now,
		UpdatedAt:    now,
		Model:        model,
		Provider:     providerName,
		SystemPrompt: sysPrompt,
		Cwd:          headlessCwd(),
	}
	return nil, headlessSession{store: store, header: header, curLeaf: "", persisted: 0, model: model, provider: providerName}, nil
}

// headlessCwd returns the absolute working directory the run executes in, used
// to attribute the session to a project (SessionHeader.Cwd → project id) so a
// later /dream pass can distill this session under the right project scope. An
// unresolvable cwd yields "" (the session stays unattributed) rather than
// aborting the run.
func headlessCwd() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return wd
}

// persist appends the messages produced during the run — everything in
// agentCtx.Messages past what was already on disk — as a branch descending from
// the resumed leaf, matching how the REPL grows a session tree (AppendBranch).
// It is a no-op when the run produced nothing new. Errors are returned for the
// caller to surface; the run's output has already been emitted regardless.
func (hs *headlessSession) persist(agentCtx *agentcore.AgentContext) error {
	hs.persistMu.Lock()
	defer hs.persistMu.Unlock()

	var recoveredCompErr error
	if len(hs.pendingCompactions) > 0 {
		priorErr := hs.compactionErr
		if err := hs.flushPendingCompactionsLocked(); err != nil {
			return err
		}
		hs.compactionErr = nil
		recoveredCompErr = priorErr
	} else if hs.compactionErr != nil {
		return hs.compactionErr
	}

	if hs.persisted > len(agentCtx.Messages) {
		hs.persisted = len(agentCtx.Messages)
	}
	tail := agentCtx.Messages[hs.persisted:]
	if len(tail) > 0 {
		// Refresh the header with the model/provider the run actually used so a
		// resumed session's metadata is not written back stale (matching the REPL).
		cli.SyncHeaderModel(&hs.header, hs.model, hs.provider)
		hs.header.UpdatedAt = time.Now().UTC()
		ids, leaf, err := hs.store.AppendBranchWithIDs(hs.header, hs.curLeaf, tail)
		if err != nil {
			if recoveredCompErr != nil {
				return fmt.Errorf("compaction recovered non-destructively (%w); tail append failed: %w", recoveredCompErr, err)
			}
			return err
		}
		hs.curLeaf = leaf
		hs.msgEntryIDs = append(hs.msgEntryIDs, ids...)
		hs.persisted = len(agentCtx.Messages)
	}
	if recoveredCompErr != nil {
		return fmt.Errorf("compaction persist failed (recovered non-destructively): %w", recoveredCompErr)
	}
	return nil
}

func (hs *headlessSession) handleCompacted(preMsgs agentcore.MessageList, res *compaction.CompactionResult, now int64) {
	if hs == nil || hs.store == nil || res == nil {
		return
	}
	hs.persistMu.Lock()
	defer hs.persistMu.Unlock()

	hs.pendingCompactions = append(hs.pendingCompactions, pendingCompaction{
		preMsgs: append(agentcore.MessageList(nil), preMsgs...),
		res:     res,
		now:     now,
	})
	_ = hs.flushPendingCompactionsLocked()
}

func (hs *headlessSession) flushPendingCompactionsLocked() error {
	for i, pc := range hs.pendingCompactions {
		if err := hs.persistCompactionLocked(pc.preMsgs, pc.res, pc.now); err != nil {
			hs.pendingCompactions = hs.pendingCompactions[i:]
			hs.compactionErr = err
			return err
		}
	}
	hs.pendingCompactions = nil
	hs.compactionErr = nil
	return nil
}

func (hs *headlessSession) persistCompactionLocked(preMsgs agentcore.MessageList, res *compaction.CompactionResult, now int64) error {
	if hs.persisted > len(preMsgs) {
		hs.persisted = len(preMsgs)
	}
	if len(hs.msgEntryIDs) < hs.persisted && hs.curLeaf != "" {
		if _, _, loadedIDs, _, err := hs.store.LoadActiveBranchWithIDs(hs.header.ID, hs.curLeaf); err == nil {
			hs.msgEntryIDs = loadedIDs
		}
	}
	cli.SyncHeaderModel(&hs.header, hs.model, hs.provider)
	hs.header.UpdatedAt = time.UnixMilli(now).UTC()

	if hs.persisted < len(preMsgs) {
		tail := preMsgs[hs.persisted:]
		ids, leaf, err := hs.store.AppendBranchWithIDs(hs.header, hs.curLeaf, tail)
		if err != nil {
			return err
		}
		hs.curLeaf = leaf
		hs.msgEntryIDs = append(hs.msgEntryIDs, ids...)
		hs.persisted = len(preMsgs)
	}

	firstKeptID := ""
	if res.FirstKeptIndex >= 0 && res.FirstKeptIndex < len(hs.msgEntryIDs) {
		firstKeptID = hs.msgEntryIDs[res.FirstKeptIndex]
	}
	var details json.RawMessage
	if b, err := json.Marshal(res.Details); err == nil {
		details = b
	}
	compID, err := hs.store.AppendCompaction(
		hs.header, hs.curLeaf, firstKeptID, res.Summary, res.TokensBefore, details, time.UnixMilli(now).UTC(),
	)
	if err != nil {
		return err
	}
	nextIDs := make([]string, 0, 1+len(hs.msgEntryIDs))
	nextIDs = append(nextIDs, compID)
	if res.FirstKeptIndex >= 0 && res.FirstKeptIndex < len(hs.msgEntryIDs) {
		nextIDs = append(nextIDs, hs.msgEntryIDs[res.FirstKeptIndex:]...)
	}
	hs.msgEntryIDs = nextIDs
	hs.curLeaf = compID
	hs.persisted = len(nextIDs)
	return nil
}
