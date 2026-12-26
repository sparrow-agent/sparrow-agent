package headless

// Tests for headless session persistence and resume (session id in stream-json
// + --resume for headless runs). openHeadlessSession/persist are exercised
// directly against an isolated SPARROW_HOME so a headless run's session round-trips
// without spawning a provider.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/compaction"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

func textUser(s string) agentcore.UserMessage {
	return agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(s)}}
}

func textAssistant(s string) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent(s)}}
}

// TestOpenHeadlessSessionFresh verifies a fresh headless session gets a new id
// and empty prior messages, and that persist writes the run's messages so they
// can be resumed.
func TestOpenHeadlessSessionFresh(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())

	prior, hs, err := openHeadlessSession("", "faux-model", "faux", "sys prompt")
	if err != nil {
		t.Fatalf("openHeadlessSession fresh: %v", err)
	}
	if len(prior) != 0 {
		t.Errorf("fresh session must have no prior messages, got %d", len(prior))
	}
	if hs.header.ID == "" {
		t.Fatal("fresh session must have a non-empty id")
	}
	if hs.header.SystemPrompt != "sys prompt" {
		t.Errorf("header SystemPrompt = %q, want the passed prompt", hs.header.SystemPrompt)
	}

	// Simulate a completed run: prompt + assistant reply.
	agentCtx := &agentcore.AgentContext{Messages: agentcore.MessageList{textUser("1+1=?"), textAssistant("2")}}
	if err := hs.persist(agentCtx); err != nil {
		t.Fatalf("persist: %v", err)
	}

	// The session must now be loadable with both messages.
	_, msgs, err := hs.store.Load(hs.header.ID)
	if err != nil {
		t.Fatalf("Load persisted session: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("persisted session has %d messages, want 2", len(msgs))
	}
}

// TestOpenHeadlessSessionResume verifies that resuming seeds the prior messages
// and that a subsequent run appends only the new tail as a branch, so the
// session grows rather than being rewritten.
func TestOpenHeadlessSessionResume(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())

	// First run: create and persist a session.
	_, hs1, err := openHeadlessSession("", "faux-model", "faux", "sys")
	if err != nil {
		t.Fatalf("first openHeadlessSession: %v", err)
	}
	ctx1 := &agentcore.AgentContext{Messages: agentcore.MessageList{textUser("first"), textAssistant("reply1")}}
	if err := hs1.persist(ctx1); err != nil {
		t.Fatalf("first persist: %v", err)
	}
	sessID := hs1.header.ID

	// Second run: resume the session id.
	prior, hs2, err := openHeadlessSession(sessID, "faux-model", "faux", "sys")
	if err != nil {
		t.Fatalf("resume openHeadlessSession: %v", err)
	}
	if len(prior) != 2 {
		t.Fatalf("resume must seed %d prior messages, got %d", 2, len(prior))
	}
	if hs2.header.ID != sessID {
		t.Errorf("resumed session id = %q, want %q", hs2.header.ID, sessID)
	}
	if hs2.persisted != 2 {
		t.Errorf("resumed persisted cursor = %d, want 2", hs2.persisted)
	}

	// A second turn appends its new tail.
	ctx2 := &agentcore.AgentContext{Messages: append(prior, textUser("second"), textAssistant("reply2"))}
	if err := hs2.persist(ctx2); err != nil {
		t.Fatalf("second persist: %v", err)
	}
	_, msgs, err := hs2.store.Load(sessID)
	if err != nil {
		t.Fatalf("Load after second turn: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("session after two turns has %d messages, want 4", len(msgs))
	}
}

// TestHeadlessPersistNoop verifies persist is a no-op (no error, no growth) when
// the run produced nothing new past what was already persisted.
func TestHeadlessPersistNoop(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	_, hs, err := openHeadlessSession("", "m", "p", "s")
	if err != nil {
		t.Fatalf("openHeadlessSession: %v", err)
	}
	ctx := &agentcore.AgentContext{Messages: agentcore.MessageList{textUser("x"), textAssistant("y")}}
	if err := hs.persist(ctx); err != nil {
		t.Fatalf("first persist: %v", err)
	}
	// Persisting again with no new messages must not error and must not duplicate.
	if err := hs.persist(ctx); err != nil {
		t.Fatalf("noop persist: %v", err)
	}
	_, msgs, err := hs.store.Load(hs.header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("noop persist changed message count to %d, want 2", len(msgs))
	}
}

// TestHeadlessPersistCompactionShrink verifies persist tolerates the context
// being rebuilt to fewer messages than were on disk before the run (mid-run
// compaction replaces agentCtx.Messages). The persisted cursor is clamped so
// the tail slice stays in bounds rather than panicking.
func TestHeadlessPersistCompactionShrink(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	_, hs, err := openHeadlessSession("", "m", "p", "s")
	if err != nil {
		t.Fatalf("openHeadlessSession: %v", err)
	}
	// Persist four messages, advancing the cursor to 4.
	ctx := &agentcore.AgentContext{Messages: agentcore.MessageList{textUser("a"), textAssistant("b"), textUser("c"), textAssistant("d")}}
	if err := hs.persist(ctx); err != nil {
		t.Fatalf("first persist: %v", err)
	}
	if hs.persisted != 4 {
		t.Fatalf("cursor = %d, want 4", hs.persisted)
	}
	// Simulate compaction: the context is rebuilt to fewer messages than the
	// cursor. persist must not panic on the out-of-range slice.
	ctx.Messages = agentcore.MessageList{textAssistant("summary"), textUser("e")}
	if err := hs.persist(ctx); err != nil {
		t.Fatalf("persist after compaction shrink: %v", err)
	}
	if hs.persisted != 2 {
		t.Errorf("cursor after clamp = %d, want 2", hs.persisted)
	}
}

func TestOpenHeadlessSessionResumeActiveBranchOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SPARROW_HOME", home)
	store, err := SessionStore()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := store.Public().Create(pubsession.Header{
		Version: pubsession.SchemaVersion, ID: "branched-hl", CreatedAt: now, UpdatedAt: now, Model: "m", Provider: "p",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Public().Append("branched-hl",
		pubsession.Entry{ID: "r", ParentID: "", Timestamp: now, Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "root"}}}},
		pubsession.Entry{ID: "dead", ParentID: "r", Timestamp: now.Add(time.Second), Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleAssistant, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "abandoned"}}}},
		pubsession.Entry{ID: "live", ParentID: "r", Timestamp: now.Add(2 * time.Second), Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "active"}}}},
	); err != nil {
		t.Fatal(err)
	}

	msgs, hs, err := openHeadlessSession("branched-hl", "m", "p", "sys")
	if err != nil {
		t.Fatalf("openHeadlessSession: %v", err)
	}
	if len(msgs) != 2 || hs.curLeaf != "live" || len(hs.msgEntryIDs) != 2 {
		t.Fatalf("headless resume = len(%d) leaf=%q ids=%v, want len=2 leaf=live", len(msgs), hs.curLeaf, hs.msgEntryIDs)
	}
}

func TestHeadlessHandleCompactedNonDestructive(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	_, hs, err := openHeadlessSession("", "m", "p", "s")
	if err != nil {
		t.Fatal(err)
	}
	ctx := &agentcore.AgentContext{Messages: agentcore.MessageList{textUser("q1"), textAssistant("a1")}}
	if err := hs.persist(ctx); err != nil {
		t.Fatal(err)
	}
	ctx.Messages = append(ctx.Messages, textUser("q2"))
	res := &compaction.CompactionResult{Summary: "hl-compacted", FirstKeptIndex: 2, TokensBefore: 5000}
	now := time.Now().UTC().UnixMilli()
	hs.handleCompacted(ctx.Messages, res, now)
	ctx.Messages = res.RebuildContext(ctx.Messages, now)

	if err := hs.persist(ctx); err != nil {
		t.Fatal(err)
	}
	tr, err := hs.store.Public().Get(hs.header.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Entries) != 4 || tr.Entries[3].Type != pubsession.EntryTypeCompaction {
		t.Fatalf("entries = %d (%v), want 4 ending with compaction", len(tr.Entries), tr.Entries)
	}
	if tr.Entries[3].Compaction.FirstKeptEntryID != tr.Entries[2].ID {
		t.Errorf("FirstKeptEntryID = %q, want %q", tr.Entries[3].Compaction.FirstKeptEntryID, tr.Entries[2].ID)
	}
}

func TestHeadlessHandleCompactedFailureSurfacesAndRecovers(t *testing.T) {
	t.Run("transient failure recovers non-destructively preserving history and branches", func(t *testing.T) {
		t.Setenv("SPARROW_HOME", t.TempDir())
		_, hs, err := openHeadlessSession("", "m", "p", "s")
		if err != nil {
			t.Fatal(err)
		}
		ctx := &agentcore.AgentContext{Messages: agentcore.MessageList{textUser("q1"), textAssistant("a1")}}
		if err := hs.persist(ctx); err != nil {
			t.Fatal(err)
		}
		origID := hs.header.ID

		// Add a sibling branch off q1 to verify recovery never overwrites the tree.
		trSeed, err := hs.store.Public().Get(origID)
		if err != nil {
			t.Fatal(err)
		}
		q1ID := trSeed.Entries[0].ID
		if _, err := hs.store.Public().Append(origID, pubsession.Entry{
			ID:        "sibling-leaf",
			ParentID:  q1ID,
			Timestamp: time.Now().UTC(),
			Type:      pubsession.EntryTypeMessage,
			Message: &pubsession.Message{
				Role:    pubsession.RoleUser,
				Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "sibling"}},
			},
		}); err != nil {
			t.Fatal(err)
		}

		ctx.Messages = append(ctx.Messages, textUser("q2"))
		res := &compaction.CompactionResult{Summary: "hl-compacted-recover", FirstKeptIndex: 2, TokensBefore: 5000}
		now := time.Now().UTC().UnixMilli()

		// Force handleCompacted to fail transiently (invalid ID rejects store append).
		hs.header.ID = "bad/id"
		hs.handleCompacted(ctx.Messages, res, now)
		ctx.Messages = append(res.RebuildContext(ctx.Messages, now), textUser("q3"), textAssistant("a3"))

		// Restore valid ID so persist retries pending compaction non-destructively and appends q3/a3.
		hs.header.ID = origID
		perr := hs.persist(ctx)
		if perr == nil || !strings.Contains(perr.Error(), "compaction persist failed") {
			t.Fatalf("persist err = %v, want surfaced compaction persist error", perr)
		}

		// Active view must reflect the compaction summary + kept q2 + post-compaction q3/a3.
		_, loaded, err := hs.store.Load(origID)
		if err != nil {
			t.Fatalf("Load recovered: %v", err)
		}
		if len(loaded) != len(ctx.Messages) {
			t.Fatalf("recovered message count = %d, want %d", len(loaded), len(ctx.Messages))
		}

		// Raw on-disk tree must still preserve q1, a1, the sibling branch, and the compaction entry.
		trAfter, err := hs.store.Public().Get(origID)
		if err != nil {
			t.Fatal(err)
		}
		var sawSibling, sawCompaction, sawQ1 bool
		for _, e := range trAfter.Entries {
			if e.ID == q1ID {
				sawQ1 = true
			}
			if e.ID == "sibling-leaf" {
				sawSibling = true
			}
			if e.Type == pubsession.EntryTypeCompaction && e.Compaction != nil && e.Compaction.Summary == "hl-compacted-recover" {
				sawCompaction = true
			}
		}
		if !sawQ1 || !sawSibling || !sawCompaction {
			t.Errorf("non-destructive recovery missing entries: sawQ1=%v sawSibling=%v sawCompaction=%v (total=%d)",
				sawQ1, sawSibling, sawCompaction, len(trAfter.Entries))
		}
	})

	t.Run("permanent store failure does not silently succeed", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("SPARROW_HOME", home)
		_, hs, err := openHeadlessSession("", "m", "p", "s")
		if err != nil {
			t.Fatal(err)
		}
		ctx := &agentcore.AgentContext{Messages: agentcore.MessageList{textUser("q1"), textAssistant("a1")}}
		if err := hs.persist(ctx); err != nil {
			t.Fatal(err)
		}

		// Replace the session file with a non-empty directory so both Append and Save fail.
		sessPath := filepath.Join(home, "sessions", pubsession.FileName(hs.header.ID))
		if err := os.Remove(sessPath); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(sessPath, "blocker"), 0o755); err != nil {
			t.Fatal(err)
		}

		ctx.Messages = append(ctx.Messages, textUser("q2"))
		res := &compaction.CompactionResult{Summary: "hl-compacted-fail", FirstKeptIndex: 2, TokensBefore: 5000}
		now := time.Now().UTC().UnixMilli()
		hs.handleCompacted(ctx.Messages, res, now)
		ctx.Messages = res.RebuildContext(ctx.Messages, now)

		if err := hs.persist(ctx); err == nil {
			t.Fatal("persist returned nil after permanent compaction persistence failure, want error")
		}
	})
}

func TestContinueOnlyCurrentProject(t *testing.T) {
	t.Setenv("SPARROW_HOME", t.TempDir())
	store, err := SessionStore()
	if err != nil {
		t.Fatal(err)
	}
	first, second := t.TempDir(), t.TempDir()
	for i, dir := range []string{first, second, ""} {
		_, err := store.Public().Create(pubsession.Header{ID: []string{"first", "second", "unknown"}[i], Title: "same", Cwd: dir, UpdatedAt: time.Now().Add(time.Duration(i) * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
	}
	for dir, want := range map[string]string{first: "first", second: "second", t.TempDir(): ""} {
		t.Chdir(dir)
		if got, err := MostRecentSessionID(); err != nil || got != want {
			t.Errorf("cwd %s: %q, %v, want %q", dir, got, err, want)
		}
	}
}
