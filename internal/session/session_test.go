package session

// Tests for local JSONL session persistence and resume (US-024, #43). They
// cover the write→read round-trip, listing order, resume into an AgentContext,
// schema-version guarding, and append — driving the real filesystem via
// t.TempDir(), the standard Go pattern for behavior tests.

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// writeFile writes content to path (test helper for hand-crafted fixtures).
func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}

// sampleMessages returns a small multi-turn transcript: user prompt, assistant
// with a tool call, tool result, then a final assistant reply.
func sampleMessages() agentcore.MessageList {
	return agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("read main.go")}},
		agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewTextContent("Reading it."), agentcore.NewToolCallContent("call-1", "read", []byte(`{"path":"main.go"}`))},
			StopReason: agentcore.StopReasonToolUse,
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call-1",
			ToolName:   "read",
			Content:    agentcore.ContentList{agentcore.NewTextContent("package main")},
		},
		agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewTextContent("It is package main.")},
			StopReason: agentcore.StopReasonEndTurn,
		},
	}
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return s
}

// TestSaveLoadRoundTrip is the core acceptance check: a saved session loads
// back with an identical header and message sequence.
func TestSaveLoadRoundTrip(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 10, 14, 25, 30, 0, time.UTC)
	header := SessionHeader{
		ID:           NewID(now),
		CreatedAt:    now,
		UpdatedAt:    now,
		Model:        "anthropic/claude-opus-4",
		Provider:     "anthropic",
		SystemPrompt: "You are sparrow.",
	}
	msgs := sampleMessages()
	if err := s.Save(header, msgs); err != nil {
		t.Fatalf("Save: %v", err)
	}

	gotHeader, gotMsgs, err := s.Load(header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if gotHeader.Version != SchemaVersion {
		t.Errorf("version = %d, want %d", gotHeader.Version, SchemaVersion)
	}
	if gotHeader.Model != header.Model || gotHeader.SystemPrompt != header.SystemPrompt {
		t.Errorf("header mismatch: %+v", gotHeader)
	}
	if len(gotMsgs) != len(msgs) {
		t.Fatalf("message count = %d, want %d", len(gotMsgs), len(msgs))
	}
	// Roles must round-trip in order.
	wantRoles := []string{agentcore.RoleUser, agentcore.RoleAssistant, agentcore.RoleToolResult, agentcore.RoleAssistant}
	for i, m := range gotMsgs {
		if m.Role() != wantRoles[i] {
			t.Errorf("message[%d] role = %q, want %q", i, m.Role(), wantRoles[i])
		}
	}
	// The assistant tool call must survive the round-trip.
	a, ok := gotMsgs[1].(agentcore.AssistantMessage)
	if !ok {
		t.Fatalf("message[1] is not AssistantMessage: %T", gotMsgs[1])
	}
	calls := a.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "read" {
		t.Errorf("tool calls = %+v, want one 'read'", calls)
	}
}

// TestSaveLoadMalformedToolArguments verifies a transcript containing a tool
// call whose arguments are syntactically invalid JSON (as a model can stream)
// still saves and loads, rather than aborting the whole session write. This is
// the regression for the "session save failed: ... invalid character '{' after
// object key:value pair" crash.
func TestSaveLoadMalformedToolArguments(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	h := SessionHeader{ID: "malformed", CreatedAt: now, UpdatedAt: now}
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("go")}},
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content: agentcore.ContentList{
				agentcore.NewToolCallContent("c1", "todo", []byte(`{"todos": []{}"content": ""x"}`)),
			},
			StopReason: agentcore.StopReasonToolUse,
		},
	}
	if err := s.Save(h, msgs); err != nil {
		t.Fatalf("Save with malformed tool args: %v", err)
	}
	_, got, err := s.Load("malformed")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("message count = %d, want 2", len(got))
	}
	a, ok := got[1].(agentcore.AssistantMessage)
	if !ok {
		t.Fatalf("message[1] is not AssistantMessage: %T", got[1])
	}
	if calls := a.ToolCalls(); len(calls) != 1 || calls[0].Name != "todo" {
		t.Errorf("tool calls = %+v, want one 'todo'", calls)
	}
}

// TestSaveOverwrites verifies Save replaces an existing session file (same id)
// atomically rather than appending.
func TestSaveOverwrites(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	h := SessionHeader{ID: "fixed", CreatedAt: now, UpdatedAt: now}
	if err := s.Save(h, sampleMessages()); err != nil {
		t.Fatalf("first Save: %v", err)
	}
	shorter := agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}}}
	if err := s.Save(h, shorter); err != nil {
		t.Fatalf("second Save: %v", err)
	}
	_, msgs, err := s.Load("fixed")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(msgs) != 1 {
		t.Errorf("after overwrite, message count = %d, want 1", len(msgs))
	}
}

// TestListSortedByUpdatedDesc verifies List returns sessions most-recent-first.
func TestListSortedByUpdatedDesc(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"old", "mid", "new"} {
		h := SessionHeader{
			ID:        id,
			CreatedAt: base,
			UpdatedAt: base.Add(time.Duration(i) * time.Hour),
		}
		if err := s.Save(h, sampleMessages()); err != nil {
			t.Fatalf("Save %s: %v", id, err)
		}
	}
	headers, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(headers) != 3 {
		t.Fatalf("List count = %d, want 3", len(headers))
	}
	wantOrder := []string{"new", "mid", "old"}
	for i, h := range headers {
		if h.ID != wantOrder[i] {
			t.Errorf("List[%d].ID = %q, want %q", i, h.ID, wantOrder[i])
		}
	}
}

// TestLoadRejectsNewerSchema verifies a file whose version is newer than the
// binary supports is rejected rather than silently misread.
func TestLoadRejectsNewerSchema(t *testing.T) {
	s := newStore(t)
	// Hand-write a session file with a future version.
	future := `{"version":9999,"id":"future","createdAt":"2026-07-10T00:00:00Z","updatedAt":"2026-07-10T00:00:00Z"}` + "\n"
	path := filepath.Join(s.Dir(), FileName("future"))
	if err := writeFile(path, future); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if _, _, err := s.Load("future"); err == nil {
		t.Error("Load must reject a newer schema version")
	}
}

// TestLoadV1FileStillReadable verifies the v2 schema bump is backward-compatible:
// an old v1 session file (no compaction lines) loads without error.
func TestLoadV1FileStillReadable(t *testing.T) {
	s := newStore(t)
	v1 := `{"version":1,"id":"old","createdAt":"2026-07-10T00:00:00Z","updatedAt":"2026-07-10T00:00:00Z"}` + "\n" +
		`{"role":"user","content":[{"type":"text","text":"hi"}],"timestamp":0}` + "\n"
	path := filepath.Join(s.Dir(), FileName("old"))
	if err := writeFile(path, v1); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	h, msgs, err := s.Load("old")
	if err != nil {
		t.Fatalf("Load v1: %v", err)
	}
	if h.Version != 1 {
		t.Fatalf("version: got %d, want 1", h.Version)
	}
	if len(msgs) != 1 || msgs[0].Role() != agentcore.RoleUser {
		t.Fatalf("messages: got %+v", msgs)
	}
}

// TestSaveWritesV3TreeEntries verifies Save persists each message as a wrapped
// v3 entry: the file header is version 3, every entry carries a non-empty id,
// the first entry is a root (empty parentId), and each subsequent entry's
// parentId chains to the previous entry's id — a linear tree.
func TestSaveWritesV3TreeEntries(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	header := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now}
	if err := s.Save(header, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	h, entries, err := s.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if h.Version != SchemaVersion {
		t.Fatalf("version = %d, want %d", h.Version, SchemaVersion)
	}
	if len(entries) != 4 {
		t.Fatalf("entry count = %d, want 4", len(entries))
	}
	if entries[0].ParentID != "" {
		t.Errorf("root entry parentId = %q, want empty", entries[0].ParentID)
	}
	seen := map[string]bool{}
	for i, e := range entries {
		if e.ID == "" {
			t.Errorf("entry[%d] has empty id", i)
		}
		if seen[e.ID] {
			t.Errorf("entry[%d] id %q is duplicated", i, e.ID)
		}
		seen[e.ID] = true
		if i > 0 && e.ParentID != entries[i-1].ID {
			t.Errorf("entry[%d] parentId = %q, want %q (previous entry)", i, e.ParentID, entries[i-1].ID)
		}
	}
}

// TestPathToLeaf verifies PathToLeaf walks the parentId chain from a leaf back
// to the root and returns the entries in root→leaf order.
func TestPathToLeaf(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	header := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now}
	if err := s.Save(header, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, entries, err := s.LoadEntries(header.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	leaf := entries[len(entries)-1]
	path := PathToLeaf(entries, leaf.ID)
	if len(path) != len(entries) {
		t.Fatalf("path length = %d, want %d (linear session)", len(path), len(entries))
	}
	for i := range entries {
		if path[i].ID != entries[i].ID {
			t.Errorf("path[%d].ID = %q, want %q", i, path[i].ID, entries[i].ID)
		}
	}
	// A mid-chain leaf yields only its ancestors + itself.
	mid := PathToLeaf(entries, entries[1].ID)
	if len(mid) != 2 || mid[0].ID != entries[0].ID || mid[1].ID != entries[1].ID {
		t.Errorf("PathToLeaf(entries[1]) = %+v, want [root, entries[1]]", mid)
	}
	// Unknown / empty leaf ids yield nil.
	if got := PathToLeaf(entries, "nope"); got != nil {
		t.Errorf("PathToLeaf(unknown) = %+v, want nil", got)
	}
	if got := PathToLeaf(entries, ""); got != nil {
		t.Errorf("PathToLeaf(empty) = %+v, want nil", got)
	}
}

// TestLoadV2FileMigratesToEntries verifies a v2 file (bare message lines, no
// id/parentId) still loads and resumes: readSession back-fills a synthesized id
// per line and chains parentId to the previous entry, so the migrated entries
// form a linear tree while the flat Load view is unchanged.
func TestLoadV2FileMigratesToEntries(t *testing.T) {
	s := newStore(t)
	v2 := `{"version":2,"id":"legacy","createdAt":"2026-07-10T00:00:00Z","updatedAt":"2026-07-10T00:00:00Z"}` + "\n" +
		`{"role":"user","content":[{"type":"text","text":"hi"}]}` + "\n" +
		`{"role":"assistant","content":[{"type":"text","text":"hello"}],"stopReason":"end_turn"}` + "\n"
	path := filepath.Join(s.Dir(), FileName("legacy"))
	if err := writeFile(path, v2); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	// Flat Load view is unchanged by the migration.
	h, msgs, err := s.Load("legacy")
	if err != nil {
		t.Fatalf("Load v2: %v", err)
	}
	if h.Version != 2 {
		t.Fatalf("version = %d, want 2", h.Version)
	}
	if len(msgs) != 2 || msgs[0].Role() != agentcore.RoleUser || msgs[1].Role() != agentcore.RoleAssistant {
		t.Fatalf("messages: got %+v", msgs)
	}
	// Entry view is back-filled into a linear tree.
	_, entries, err := s.LoadEntries("legacy")
	if err != nil {
		t.Fatalf("LoadEntries v2: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entry count = %d, want 2", len(entries))
	}
	if entries[0].ID == "" || entries[0].ParentID != "" {
		t.Errorf("root entry = %+v, want non-empty id and empty parentId", entries[0])
	}
	if entries[1].ParentID != entries[0].ID {
		t.Errorf("entry[1].parentId = %q, want %q", entries[1].ParentID, entries[0].ID)
	}
	// The migrated entries reconstruct the full conversation via PathToLeaf.
	path2 := PathToLeaf(entries, entries[1].ID)
	if len(path2) != 2 {
		t.Errorf("PathToLeaf on migrated v2 = %d entries, want 2", len(path2))
	}
}

// TestAppendPreservesChain verifies Append grows the linear tree: after
// appending, the file still loads with a valid root and an unbroken parentId
// chain across the combined message set.
func TestAppendPreservesChain(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	h := SessionHeader{ID: "grow", CreatedAt: now, UpdatedAt: now}
	if err := s.Save(h, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	extra := agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("more")}}}
	if err := s.Append("grow", now.Add(time.Minute), extra); err != nil {
		t.Fatalf("Append: %v", err)
	}
	_, entries, err := s.LoadEntries("grow")
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) != 5 {
		t.Fatalf("entry count = %d, want 5", len(entries))
	}
	if entries[0].ParentID != "" {
		t.Errorf("root parentId = %q, want empty", entries[0].ParentID)
	}
	for i := 1; i < len(entries); i++ {
		if entries[i].ParentID != entries[i-1].ID {
			t.Errorf("entry[%d] parentId = %q, want %q", i, entries[i].ParentID, entries[i-1].ID)
		}
	}
	if path := PathToLeaf(entries, entries[4].ID); len(path) != 5 {
		t.Errorf("PathToLeaf after append = %d, want 5", len(path))
	}
}

// TestForkClonesFullConversation verifies Fork(sourceID, lastLeaf) — the /clone
// case — copies the entire conversation verbatim into a new, independent session:
// the new header records ParentSession, the copied entries keep their ids, and
// appending to the fork does NOT touch the source (branch isolation).
func TestForkClonesFullConversation(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	src := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now, Model: "m", Provider: "p", SystemPrompt: "sp"}
	if err := s.Save(src, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, srcEntries, err := s.LoadEntries(src.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	leaf := srcEntries[len(srcEntries)-1].ID

	forkHeader, forkEntries, err := s.Fork(src.ID, leaf, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if forkHeader.ID == src.ID {
		t.Fatal("fork must get a new id, got the source id")
	}
	if forkHeader.ParentSession != src.ID {
		t.Errorf("ParentSession = %q, want %q", forkHeader.ParentSession, src.ID)
	}
	// Header metadata is inherited from the source.
	if forkHeader.Model != "m" || forkHeader.Provider != "p" || forkHeader.SystemPrompt != "sp" {
		t.Errorf("fork header did not inherit source metadata: %+v", forkHeader)
	}
	if len(forkEntries) != len(srcEntries) {
		t.Fatalf("fork entry count = %d, want %d (full clone)", len(forkEntries), len(srcEntries))
	}
	// Copied entries keep their ids/parentIds verbatim.
	for i := range srcEntries {
		if forkEntries[i].ID != srcEntries[i].ID || forkEntries[i].ParentID != srcEntries[i].ParentID {
			t.Errorf("entry[%d] id/parent = (%q,%q), want (%q,%q)", i,
				forkEntries[i].ID, forkEntries[i].ParentID, srcEntries[i].ID, srcEntries[i].ParentID)
		}
	}

	// Branch isolation: appending to the fork must not change the source.
	extra := agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("on the fork only")}}}
	if err := s.Append(forkHeader.ID, now.Add(2*time.Hour), extra); err != nil {
		t.Fatalf("Append to fork: %v", err)
	}
	_, srcAfter, err := s.Load(src.ID)
	if err != nil {
		t.Fatalf("Load source: %v", err)
	}
	if len(srcAfter) != len(sampleMessages()) {
		t.Errorf("source message count changed to %d after fork append, want %d (branches must be isolated)", len(srcAfter), len(sampleMessages()))
	}
	_, forkAfter, err := s.Load(forkHeader.ID)
	if err != nil {
		t.Fatalf("Load fork: %v", err)
	}
	if len(forkAfter) != len(sampleMessages())+1 {
		t.Errorf("fork message count = %d, want %d", len(forkAfter), len(sampleMessages())+1)
	}
}

// TestForkBeforeUserMessage verifies Fork(sourceID, parentOfUserMsg) — the
// /fork case — copies only the prefix up to (excluding) a chosen user message,
// so the branch can re-prompt from that point. Forking before the very first
// user message (empty leafID) yields an empty session rooted at the source.
func TestForkBeforeUserMessage(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	src := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now}
	if err := s.Save(src, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, entries, err := s.LoadEntries(src.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	// sampleMessages()[0] is the first user message (a root). Forking before it
	// uses its ParentID (empty) → an empty branch.
	if entries[0].ParentID != "" {
		t.Fatalf("precondition: first entry should be a root")
	}
	emptyHeader, emptyPath, err := s.Fork(src.ID, entries[0].ParentID, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("Fork before first message: %v", err)
	}
	if len(emptyPath) != 0 {
		t.Errorf("fork before first message = %d entries, want 0", len(emptyPath))
	}
	if emptyHeader.ParentSession != src.ID {
		t.Errorf("ParentSession = %q, want %q", emptyHeader.ParentSession, src.ID)
	}
	// Reloading the empty fork yields a valid, empty session.
	_, reload, err := s.LoadEntries(emptyHeader.ID)
	if err != nil {
		t.Fatalf("LoadEntries(empty fork): %v", err)
	}
	if len(reload) != 0 {
		t.Errorf("reloaded empty fork = %d entries, want 0", len(reload))
	}

	// Forking before the SECOND-turn user message (there is only one user message
	// in sampleMessages, so simulate a two-user transcript) — copy just the prefix.
	// Here we fork at the parent of the last entry to get all but the last message.
	lastParent := entries[len(entries)-1].ParentID
	_, prefix, err := s.Fork(src.ID, lastParent, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("Fork at last parent: %v", err)
	}
	if len(prefix) != len(entries)-1 {
		t.Errorf("prefix fork = %d entries, want %d", len(prefix), len(entries)-1)
	}
}

// TestAppendBranchGrowsTree verifies AppendBranch (US-007, #123) preserves all
// existing entries and chains new messages from a chosen parent leaf — so
// switching the active leaf to a historical entry and continuing produces a real
// sibling branch on disk rather than truncating history.
func TestAppendBranchGrowsTree(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	h := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now}
	if err := s.Save(h, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, entries, err := s.LoadEntries(h.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	// Branch from the FIRST entry (the root user message): append a new user turn
	// as its child. The result must keep every original entry plus the new one.
	branchParent := entries[0].ID
	extra := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("a different question")}},
	}
	leaf, err := s.AppendBranch(h, branchParent, extra)
	if err != nil {
		t.Fatalf("AppendBranch: %v", err)
	}
	_, after, err := s.LoadEntries(h.ID)
	if err != nil {
		t.Fatalf("LoadEntries after branch: %v", err)
	}
	if len(after) != len(entries)+1 {
		t.Fatalf("entry count = %d, want %d (nothing dropped, one added)", len(after), len(entries)+1)
	}
	// The new leaf descends from the chosen parent.
	var newLeaf *Entry
	for i := range after {
		if after[i].ID == leaf {
			newLeaf = &after[i]
		}
	}
	if newLeaf == nil {
		t.Fatalf("new leaf %q not found in reloaded entries", leaf)
	}
	if newLeaf.ParentID != branchParent {
		t.Errorf("new leaf parent = %q, want %q", newLeaf.ParentID, branchParent)
	}
	// The root now has two children: the original second entry and the new leaf —
	// a genuine branch point.
	kids := 0
	for _, e := range after {
		if e.ParentID == branchParent {
			kids++
		}
	}
	if kids != 2 {
		t.Errorf("branch point should have 2 children, got %d", kids)
	}
	// PathToLeaf to the new leaf yields exactly [root, newLeaf].
	path := PathToLeaf(after, leaf)
	if len(path) != 2 || path[0].ID != branchParent || path[1].ID != leaf {
		t.Errorf("PathToLeaf(newLeaf) = %v, want [root, newLeaf]", pathIDs(path))
	}
}

// TestAppendBranchCreatesFileWhenMissing verifies AppendBranch creates the
// session file on first use (the fresh-session first-turn case) rather than
// erroring like Append does.
func TestAppendBranchCreatesFileWhenMissing(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	h := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now}
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
	}
	leaf, err := s.AppendBranch(h, "", msgs)
	if err != nil {
		t.Fatalf("AppendBranch on missing file: %v", err)
	}
	_, entries, err := s.LoadEntries(h.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) != 1 || entries[0].ID != leaf || entries[0].ParentID != "" {
		t.Errorf("expected one root entry with id=%q, got %v", leaf, entries)
	}
}

// TestRenderTreeLinesMarksCurrentAndBranches verifies the pure-text tree render
// (US-007, #123): every entry gets one numbered-able line in render order, the
// active leaf is tagged "← current", and a branch point produces two child rows.
func TestRenderTreeLinesMarksCurrentAndBranches(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	h := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now}
	if err := s.Save(h, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, entries, err := s.LoadEntries(h.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	// Branch off the root to create a fork point.
	if _, err := s.AppendBranch(h, entries[0].ID, agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("sibling turn")}},
	}); err != nil {
		t.Fatalf("AppendBranch: %v", err)
	}
	_, after, err := s.LoadEntries(h.ID)
	if err != nil {
		t.Fatalf("LoadEntries after branch: %v", err)
	}

	leaf := after[len(after)-1].ID
	lines := RenderTreeLines(after, leaf)
	if len(lines) != len(after) {
		t.Fatalf("render produced %d lines, want %d (one per entry)", len(lines), len(after))
	}
	// Exactly one line is tagged as current, and it is the leaf.
	current := 0
	for _, l := range lines {
		if strings.Contains(l.Text, "← current") {
			current++
			if l.Entry.ID != leaf {
				t.Errorf("current marker on %q, want leaf %q", l.Entry.ID, leaf)
			}
		}
	}
	if current != 1 {
		t.Errorf("expected exactly one ← current line, got %d", current)
	}
	// Connector characters must appear (readable branch structure).
	joined := ""
	for _, l := range lines {
		joined += l.Text + "\n"
	}
	if !strings.Contains(joined, "├─") && !strings.Contains(joined, "└─") {
		t.Errorf("tree render lacks connectors:\n%s", joined)
	}
	// The first line is a root (no connector prefix) rendering the root user msg.
	if !strings.HasPrefix(lines[0].Text, "user:") {
		t.Errorf("first render line should be the root user message, got %q", lines[0].Text)
	}
}

// pathIDs is a small test helper: the ids of a path, for readable failures.
func pathIDs(path []Entry) []string {
	ids := make([]string, len(path))
	for i, e := range path {
		ids[i] = e.ID
	}
	return ids
}

// through the JSONL store as a first-class message line under schema v2.
func TestSaveLoadCompactionEntry(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	header := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now}
	msgs := agentcore.MessageList{
		agentcore.CompactionMessage{
			RoleField:    agentcore.RoleCompaction,
			Summary:      "## Goal\nship #119",
			TokensBefore: 12345,
			Details:      []byte(`{"readFiles":["a.go"],"modifiedFiles":["b.go"]}`),
			Timestamp:    now.UnixMilli(),
		},
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("continue")}},
	}
	if err := s.Save(header, msgs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, back, err := s.Load(header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Version != SchemaVersion {
		t.Fatalf("version: got %d, want %d", loaded.Version, SchemaVersion)
	}
	if len(back) != 2 || back[0].Role() != agentcore.RoleCompaction {
		t.Fatalf("messages: got %+v", back)
	}
	cm, ok := back[0].(agentcore.CompactionMessage)
	if !ok {
		t.Fatalf("first message is not a CompactionMessage: %T", back[0])
	}
	if cm.Summary != "## Goal\nship #119" || cm.TokensBefore != 12345 {
		t.Fatalf("compaction fields: %+v", cm)
	}
}

// TestContextHeaderFieldsRoundTrip verifies the additive "infinite context"
// header fields (#480) — ContextFrom/ContextWatermark — survive a Save→Load
// round-trip through the real session file path.
func TestContextHeaderFieldsRoundTrip(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)
	header := SessionHeader{
		ID:               NewID(now),
		CreatedAt:        now,
		UpdatedAt:        now,
		ContextFrom:      "parent-sess-123",
		ContextWatermark: 37,
	}
	if err := s.Save(header, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, _, err := s.Load(header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.ContextFrom != "parent-sess-123" {
		t.Errorf("ContextFrom = %q, want %q", got.ContextFrom, "parent-sess-123")
	}
	if got.ContextWatermark != 37 {
		t.Errorf("ContextWatermark = %d, want 37", got.ContextWatermark)
	}
}

// TestContextHeaderFieldsOmittedWhenZero verifies the fields are omitempty: a
// header without them serializes without the keys, keeping v1/v2/v3 files
// byte-compatible for the common no-inherited-context case.
func TestContextHeaderFieldsOmittedWhenZero(t *testing.T) {
	s := newStore(t)
	now := time.Now().UTC()
	header := SessionHeader{ID: "no-ctx", CreatedAt: now, UpdatedAt: now}
	if err := s.Save(header, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(s.Dir(), FileName("no-ctx")))
	if err != nil {
		t.Fatalf("read session file: %v", err)
	}
	headerLine := strings.SplitN(string(raw), "\n", 2)[0]
	if strings.Contains(headerLine, "contextFrom") || strings.Contains(headerLine, "contextWatermark") {
		t.Errorf("zero context fields must be omitted; header line = %s", headerLine)
	}
}

// TestSetContextInheritanceRoundTrips verifies that a session created with
// inheritance set via SetContextInheritance writes both fields and exposes them
// (via the ContextInheritance accessor) when read back.
func TestSetContextInheritanceRoundTrips(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	header := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now}
	SetContextInheritance(&header, "src-sess-42", 12)

	if err := s.Save(header, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, _, err := s.Load(header.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	fromID, watermark, ok := got.ContextInheritance()
	if !ok {
		t.Fatalf("ContextInheritance ok = false, want true")
	}
	if fromID != "src-sess-42" || watermark != 12 {
		t.Errorf("ContextInheritance = (%q, %d), want (%q, 12)", fromID, watermark, "src-sess-42")
	}
	if !got.HasContextInheritance() {
		t.Errorf("HasContextInheritance = false, want true")
	}
}

// TestSetContextInheritanceClears verifies an empty source or non-positive
// watermark clears both fields, so the header round-trips as a no-inheritance
// session (omitempty keeps it byte-compatible with older files).
func TestSetContextInheritanceClears(t *testing.T) {
	cases := []struct {
		name      string
		fromID    string
		watermark int
	}{
		{"empty source", "", 5},
		{"zero watermark", "src", 0},
		{"negative watermark", "src", -3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := SessionHeader{ID: "h", ContextFrom: "stale", ContextWatermark: 99}
			SetContextInheritance(&header, tc.fromID, tc.watermark)
			if header.ContextFrom != "" || header.ContextWatermark != 0 {
				t.Errorf("expected cleared inheritance, got (%q, %d)", header.ContextFrom, header.ContextWatermark)
			}
			if header.HasContextInheritance() {
				t.Errorf("HasContextInheritance = true after clear")
			}
		})
	}
}

// TestContextInheritanceRejectsPartial verifies the accessor treats a header
// with only one of the two fields as "no inheritance" (ok=false) rather than
// reporting a half-configured record.
func TestContextInheritanceRejectsPartial(t *testing.T) {
	onlyFrom := SessionHeader{ContextFrom: "src"}
	if _, _, ok := onlyFrom.ContextInheritance(); ok {
		t.Errorf("ok = true for header with source but no watermark")
	}
	onlyWatermark := SessionHeader{ContextWatermark: 8}
	if _, _, ok := onlyWatermark.ContextInheritance(); ok {
		t.Errorf("ok = true for header with watermark but no source")
	}
}

// TestLoadedSessionsWithoutInheritanceReadZero verifies backward compatibility:
// v1/v2/v3 sessions written without the inheritance fields load with zero-value
// ContextFrom/ContextWatermark and report HasContextInheritance()=false.
func TestLoadedSessionsWithoutInheritanceReadZero(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	// v3 written through the normal path (no inheritance set).
	v3 := SessionHeader{ID: "v3-noctx", CreatedAt: now, UpdatedAt: now}
	if err := s.Save(v3, sampleMessages()); err != nil {
		t.Fatalf("Save v3: %v", err)
	}

	// Hand-crafted v1 and v2 fixtures (bare message lines, no context fields).
	msgLine := `{"role":"user","content":[{"type":"text","text":"hi"}]}`
	if err := writeFile(filepath.Join(s.Dir(), FileName("v1-noctx")),
		`{"version":1,"id":"v1-noctx","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"}`+"\n"+msgLine+"\n"); err != nil {
		t.Fatalf("write v1 fixture: %v", err)
	}
	if err := writeFile(filepath.Join(s.Dir(), FileName("v2-noctx")),
		`{"version":2,"id":"v2-noctx","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"}`+"\n"+msgLine+"\n"); err != nil {
		t.Fatalf("write v2 fixture: %v", err)
	}

	for _, id := range []string{"v3-noctx", "v1-noctx", "v2-noctx"} {
		got, _, err := s.Load(id)
		if err != nil {
			t.Fatalf("Load %s: %v", id, err)
		}
		if got.ContextFrom != "" || got.ContextWatermark != 0 {
			t.Errorf("%s: expected zero inheritance, got (%q, %d)", id, got.ContextFrom, got.ContextWatermark)
		}
		if got.HasContextInheritance() {
			t.Errorf("%s: HasContextInheritance = true, want false", id)
		}
	}
}

func TestLoadV3FileStillReadable(t *testing.T) {
	s := newStore(t)
	v3 := `{"version":3,"id":"legacy-v3","createdAt":"2026-07-17T00:00:00Z","updatedAt":"2026-07-17T00:00:00Z","cwd":"/repo"}` + "\n" +
		`{"id":"e1","timestamp":"2026-07-17T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}` + "\n" +
		`{"id":"e2","parentId":"e1","timestamp":"2026-07-17T00:00:02Z","message":{"role":"compaction","summary":"sum","tokensBefore":1000}}` + "\n"
	if err := writeFile(filepath.Join(s.Dir(), FileName("legacy-v3")), v3); err != nil {
		t.Fatalf("write v3 fixture: %v", err)
	}
	h, entries, err := s.LoadEntries("legacy-v3")
	if err != nil {
		t.Fatalf("LoadEntries v3: %v", err)
	}
	if h.Version != 3 || h.Cwd != "/repo" {
		t.Fatalf("header = %+v", h)
	}
	if len(entries) != 2 || entries[0].ID != "e1" || entries[1].ParentID != "e1" {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[1].Message.Role() != agentcore.RoleCompaction {
		t.Fatalf("entries[1] role = %q, want compaction", entries[1].Message.Role())
	}
}

func TestForkInheritsCwd(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	src := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now, Cwd: "/workspace/proj"}
	if err := s.Save(src, sampleMessages()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	_, entries, err := s.LoadEntries(src.ID)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	forkHeader, _, err := s.Fork(src.ID, entries[len(entries)-1].ID, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if forkHeader.Cwd != "/workspace/proj" {
		t.Errorf("Fork Cwd = %q, want /workspace/proj", forkHeader.Cwd)
	}
}

func TestLoadEntriesFiltersNonMessageV4AndReparents(t *testing.T) {
	s := newStore(t)
	v4 := `{"version":4,"id":"v4-mixed","createdAt":"2026-12-18T00:00:00Z","updatedAt":"2026-12-18T00:00:00Z","cwd":"/repo"}` + "\n" +
		`{"id":"m1","timestamp":"2026-12-18T00:00:01Z","type":"message","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}` + "\n" +
		`{"id":"mc","parentId":"m1","timestamp":"2026-12-18T00:00:02Z","type":"model_change","modelChange":{"provider":"openai","model":"gpt-5.4"}}` + "\n" +
		`{"id":"u1","parentId":"mc","timestamp":"2026-12-18T00:00:03Z","type":"usage","usage":{"source":"subagent","inputTokens":10}}` + "\n" +
		`{"id":"c1","parentId":"u1","timestamp":"2026-12-18T00:00:04Z","type":"compaction","compaction":{"summary":"sum","firstKeptEntryId":"m1","tokensBefore":500}}` + "\n" +
		`{"id":"m2","parentId":"c1","timestamp":"2026-12-18T00:00:05Z","type":"message","message":{"role":"assistant","content":[{"type":"text","text":"hi"}]}}` + "\n"
	if err := writeFile(filepath.Join(s.Dir(), FileName("v4-mixed")), v4); err != nil {
		t.Fatal(err)
	}

	h, entries, err := s.LoadEntries("v4-mixed")
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries len = %d, want 3 (non-message entries filtered)", len(entries))
	}
	for i, e := range entries {
		if e.Message == nil {
			t.Fatalf("entries[%d].Message is nil", i)
		}
		// Ensure Role() does not panic.
		_ = e.Message.Role()
	}
	if entries[1].ID != "c1" || entries[1].ParentID != "m1" {
		t.Errorf("compaction entry reparenting = (%s -> %s), want (c1 -> m1)", entries[1].ID, entries[1].ParentID)
	}
	path := PathToLeaf(entries, "m2")
	if len(path) != 3 {
		t.Errorf("PathToLeaf(m2) = %d, want 3", len(path))
	}

	// Re-saving entries must preserve Compaction.FirstKeptEntryID.
	h.ID = "v4-resaved"
	if err := s.SaveEntries(h, entries); err != nil {
		t.Fatalf("SaveEntries: %v", err)
	}
	tr, err := s.Public().Get("v4-resaved")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Entries[1].Compaction == nil || tr.Entries[1].Compaction.FirstKeptEntryID != "m1" {
		t.Errorf("FirstKeptEntryID lost after SaveEntries: %+v", tr.Entries[1].Compaction)
	}
}

func TestAppendBranchUpdatesChangedModelInList(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	h := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now, Model: "claude-opus-4-8", Provider: "anthropic"}
	leaf, err := s.AppendBranch(h, "", sampleMessages()[:1])
	if err != nil {
		t.Fatal(err)
	}

	h.Model = "gpt-5.4"
	h.Provider = "openai"
	h.UpdatedAt = now.Add(time.Minute)
	if _, err := s.AppendBranch(h, leaf, sampleMessages()[1:2]); err != nil {
		t.Fatal(err)
	}

	list, err := s.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %+v, err=%v", list, err)
	}
	if list[0].Model != "gpt-5.4" || list[0].Provider != "openai" {
		t.Errorf("List header not updated: %+v", list[0])
	}
}

func TestLegacyV2AppendBranchResumesAndPersistsCleanly(t *testing.T) {
	s := newStore(t)
	v2 := `{"version":2,"id":"cli-v2","createdAt":"2026-07-10T00:00:00Z","updatedAt":"2026-07-10T00:00:00Z"}` + "\n" +
		`{"role":"user","content":[{"type":"text","text":"hi"}]}` + "\n" +
		`{"role":"assistant","content":[{"type":"text","text":"hello"}],"stopReason":"end_turn"}` + "\n"
	if err := writeFile(filepath.Join(s.Dir(), FileName("cli-v2")), v2); err != nil {
		t.Fatal(err)
	}

	h, entries, err := s.LoadEntries("cli-v2")
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}
	curLeaf := entries[len(entries)-1].ID
	h.UpdatedAt = time.Date(2026, 7, 10, 1, 0, 0, 0, time.UTC)

	newLeaf, err := s.AppendBranch(h, curLeaf, sampleMessages()[:1])
	if err != nil {
		t.Fatalf("AppendBranch onto v2: %v", err)
	}

	reloadedH, reloadedEntries, err := s.LoadEntries("cli-v2")
	if err != nil {
		t.Fatalf("LoadEntries after AppendBranch: %v", err)
	}
	if len(reloadedEntries) != 3 {
		t.Fatalf("entries len = %d, want 3", len(reloadedEntries))
	}
	if path := PathToLeaf(reloadedEntries, newLeaf); len(path) != 3 {
		t.Errorf("PathToLeaf = %d, want 3", len(path))
	}
	if !reloadedH.UpdatedAt.Equal(h.UpdatedAt) {
		t.Errorf("LoadEntries UpdatedAt = %v, want %v", reloadedH.UpdatedAt, h.UpdatedAt)
	}
}

func TestStoreLoadActiveBranchAndLosslessImportAndCompaction(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	h := SessionHeader{ID: NewID(now), CreatedAt: now, UpdatedAt: now, Model: "m", Provider: "p", Cwd: "/tmp/proj"}

	// Build branched + v4 metadata session directly via Public store.
	if _, err := s.Public().Create(pubsession.Header{
		Version: SchemaVersion, ID: h.ID, CreatedAt: now, UpdatedAt: now,
		Model: h.Model, Provider: h.Provider, Cwd: h.Cwd,
	}); err != nil {
		t.Fatal(err)
	}
	appended, err := s.Public().Append(h.ID,
		pubsession.Entry{ID: "e1", ParentID: "", Timestamp: now, Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "root"}}}},
		pubsession.Entry{ID: "e2", ParentID: "e1", Timestamp: now.Add(time.Second), Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleAssistant, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "abandoned branch"}}}},
		pubsession.Entry{ID: "mc1", ParentID: "e1", Timestamp: now.Add(2 * time.Second), Type: pubsession.EntryTypeModelChange, ModelChange: &pubsession.ModelChangeData{Provider: "openai", Model: "gpt-5.4"}},
		pubsession.Entry{ID: "bs1", ParentID: "mc1", Timestamp: now.Add(3 * time.Second), Type: pubsession.EntryTypeBranchSummary, BranchSummary: &pubsession.BranchSummaryData{FromID: "e2", Summary: "abandoned summary"}},
		pubsession.Entry{ID: "e3", ParentID: "bs1", Timestamp: now.Add(4 * time.Second), Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "active leaf"}}}},
	)
	if err != nil || len(appended) != 5 {
		t.Fatalf("Append: %v (len=%d)", err, len(appended))
	}

	// Store.Load should return only the active branch (excludes abandoned e2, includes root, branch_summary, active leaf).
	_, activeMsgs, err := s.Load(h.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(activeMsgs) != 3 {
		t.Fatalf("Load active branch len = %d, want 3 (root, branch_summary, active leaf)", len(activeMsgs))
	}

	// AppendCompaction appends non-destructively.
	compID, err := s.AppendCompaction(h, "e3", "bs1", "compacted", 9000, nil, now.Add(5*time.Second))
	if err != nil || compID == "" {
		t.Fatalf("AppendCompaction: id=%q err=%v", compID, err)
	}

	// Export and Import losslessly preserves model_change, branch_summary, and compaction entries.
	exportPath := filepath.Join(t.TempDir(), "v4.jsonl")
	if _, err := s.Export(h.ID, exportPath); err != nil {
		t.Fatalf("Export: %v", err)
	}
	importedH, _, err := s.Import(exportPath, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	importedTr, err := s.Public().Get(importedH.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(importedTr.Entries) != 6 {
		t.Fatalf("imported entries = %d, want 6 (lossless v4)", len(importedTr.Entries))
	}
}

func TestForkPreservesTitleThinkingAndActiveConfigBeforeModelChange(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	if _, err := s.Public().Create(pubsession.Header{
		Version:    SchemaVersion,
		ID:         "fork-meta-src",
		Connection: "primary", BaseURL: "https://primary.example", Protocol: "anthropic",
		CreatedAt:     now,
		UpdatedAt:     now,
		Title:         "Important Refactor",
		Model:         "claude-opus-4-8",
		Provider:      "anthropic",
		ThinkingLevel: "medium",
		Cwd:           "/tmp/work",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Public().Append("fork-meta-src",
		pubsession.Entry{ID: "e1", Timestamp: now, Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "step 1"}}}},
		pubsession.Entry{ID: "mc", ParentID: "e1", Timestamp: now.Add(time.Second), Type: pubsession.EntryTypeModelChange, ModelChange: &pubsession.ModelChangeData{Provider: "openai", Model: "gpt-5.4"}},
		pubsession.Entry{ID: "tc", ParentID: "mc", Timestamp: now.Add(2 * time.Second), Type: pubsession.EntryTypeThinkingLevelChange, ThinkingLevelChange: &pubsession.ThinkingLevelChangeData{Level: "high"}},
		pubsession.Entry{ID: "e2", ParentID: "tc", Timestamp: now.Add(3 * time.Second), Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "step 2"}}}},
	); err != nil {
		t.Fatal(err)
	}

	// Forking at e1 (before model_change/thinking_level_change) must keep initial model/provider/thinking/title.
	hEarly, _, err := s.Fork("fork-meta-src", "e1", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("Fork early: %v", err)
	}
	if hEarly.Connection != "primary" {
		t.Error("lost matching connection")
	}
	if hEarly.Title != "Important Refactor" || hEarly.Model != "claude-opus-4-8" || hEarly.Provider != "anthropic" || hEarly.ThinkingLevel != "medium" {
		t.Errorf("early fork header = %+v", hEarly)
	}

	// Forking at e2 (after model_change/thinking_level_change) must reflect active model/provider/thinking and title.
	hLate, _, err := s.Fork("fork-meta-src", "e2", now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("Fork late: %v", err)
	}
	if hLate.Connection != "" || hLate.Protocol != "" || hLate.BaseURL != "" {
		t.Fatal("stale fork route")
	}
	branch, _, _, err := s.LoadActiveBranch("fork-meta-src", "e2")
	if err != nil || branch.Connection != "" || branch.BaseURL != "" || branch.Protocol != "" {
		t.Fatal("stale branch route", err)
	}
	if hLate.Title != "Important Refactor" || hLate.Model != "gpt-5.4" || hLate.Provider != "openai" || hLate.ThinkingLevel != "high" {
		t.Errorf("late fork header = %+v", hLate)
	}
}

func TestStoreConcurrentForkAndImportSameTimestamp(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	srcHeader := SessionHeader{ID: "conc-src", CreatedAt: now, UpdatedAt: now, Model: "m", Provider: "p"}
	if err := s.Save(srcHeader, sampleMessages()); err != nil {
		t.Fatal(err)
	}
	_, entries, err := s.LoadEntries(srcHeader.ID)
	if err != nil {
		t.Fatal(err)
	}
	leaf := entries[len(entries)-1].ID

	exportPath := filepath.Join(t.TempDir(), "export.jsonl")
	if _, err := s.Export(srcHeader.ID, exportPath); err != nil {
		t.Fatal(err)
	}

	const workers = 16
	var wg sync.WaitGroup
	ids := make(chan string, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fh, _, err := s.Fork(srcHeader.ID, leaf, now)
			if err != nil {
				t.Errorf("concurrent Fork: %v", err)
				return
			}
			ids <- fh.ID

			ih, _, err := s.Import(exportPath, now)
			if err != nil {
				t.Errorf("concurrent Import: %v", err)
				return
			}
			ids <- ih.ID
		}()
	}
	wg.Wait()
	close(ids)

	seen := make(map[string]bool, workers*2)
	for id := range ids {
		if seen[id] {
			t.Errorf("duplicate ID generated under concurrent Fork/Import: %s", id)
		}
		seen[id] = true
	}
	if len(seen) != workers*2 {
		t.Fatalf("got %d unique IDs, want %d", len(seen), workers*2)
	}
}

func TestLoadActiveBranchWithIDsReflectsActiveModelAndThinking(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	if _, err := s.Public().Create(pubsession.Header{
		Version:       SchemaVersion,
		ID:            "active-cfg-1",
		CreatedAt:     now,
		UpdatedAt:     now,
		Model:         "claude-opus-4-8",
		Provider:      "anthropic",
		ThinkingLevel: "low",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Public().Append("active-cfg-1",
		pubsession.Entry{ID: "u1", Timestamp: now, Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "early"}}}},
		pubsession.Entry{ID: "mc", ParentID: "u1", Timestamp: now.Add(time.Second), Type: pubsession.EntryTypeModelChange, ModelChange: &pubsession.ModelChangeData{Provider: "openai", Model: "gpt-5.4"}},
		pubsession.Entry{ID: "tc", ParentID: "mc", Timestamp: now.Add(2 * time.Second), Type: pubsession.EntryTypeThinkingLevelChange, ThinkingLevelChange: &pubsession.ThinkingLevelChangeData{Level: "high"}},
		pubsession.Entry{ID: "u2", ParentID: "tc", Timestamp: now.Add(3 * time.Second), Type: pubsession.EntryTypeMessage, Message: &pubsession.Message{Role: pubsession.RoleUser, Content: []pubsession.ContentBlock{{Type: pubsession.ContentTypeText, Text: "late"}}}},
	); err != nil {
		t.Fatal(err)
	}

	listed, err := s.List()
	if err != nil || len(listed) != 1 {
		t.Fatalf("List = %+v, err=%v", listed, err)
	}
	hLoad, msgs, err := s.Load("active-cfg-1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("msgs = %d, want 2", len(msgs))
	}
	if hLoad.Model != listed[0].Model || hLoad.Provider != listed[0].Provider || hLoad.ThinkingLevel != listed[0].ThinkingLevel {
		t.Errorf("Load header = %+v, want List match %+v", hLoad, listed[0])
	}
	if hLoad.Model != "gpt-5.4" || hLoad.Provider != "openai" || hLoad.ThinkingLevel != "high" {
		t.Errorf("Load header active config = %q/%q/%q, want gpt-5.4/openai/high", hLoad.Model, hLoad.Provider, hLoad.ThinkingLevel)
	}

	hEarly, earlyMsgs, _, _, err := s.LoadActiveBranchWithIDs("active-cfg-1", "u1")
	if err != nil {
		t.Fatalf("LoadActiveBranchWithIDs(u1): %v", err)
	}
	if len(earlyMsgs) != 1 {
		t.Fatalf("earlyMsgs = %d, want 1", len(earlyMsgs))
	}
	if hEarly.Model != "claude-opus-4-8" || hEarly.Provider != "anthropic" || hEarly.ThinkingLevel != "low" {
		t.Errorf("early branch header = %+v, want claude-opus-4-8/anthropic/low", hEarly)
	}
}

func TestStoreModelAliasImportAndHeaderSync(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)
	userMsg := func(text string) agentcore.Message {
		return agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
		}
	}

	orig := SessionHeader{
		ID:         "alias-rt",
		Model:      "claude-fable-5-2",
		ModelAlias: "anthropic",
		Provider:   "anthropic",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := s.Save(orig, agentcore.MessageList{userMsg("hi")}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Export + Import preserves ModelAlias on the new session header.
	exportPath := filepath.Join(t.TempDir(), "alias-rt.jsonl")
	if _, err := s.Export("alias-rt", exportPath); err != nil {
		t.Fatalf("Export: %v", err)
	}
	imported, _, err := s.Import(exportPath, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if imported.Model != "claude-fable-5-2" || imported.ModelAlias != "anthropic" {
		t.Fatalf("imported header = (model=%q, alias=%q), want (claude-fable-5-2, anthropic)", imported.Model, imported.ModelAlias)
	}

	// AppendBranchWithIDs with empty model metadata preserves existing ModelAlias.
	_, leaf, err := s.AppendBranchWithIDs(SessionHeader{ID: "alias-rt"}, "", agentcore.MessageList{userMsg("empty-meta")})
	if err != nil {
		t.Fatalf("AppendBranchWithIDs empty meta: %v", err)
	}
	tr, err := s.Public().Get("alias-rt")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Header.ModelAlias != "anthropic" {
		t.Fatalf("empty meta should preserve ModelAlias, got %q", tr.Header.ModelAlias)
	}

	// AppendCompaction with cleared ModelAlias (while Model is set) clears header ModelAlias.
	clearHdr := orig
	clearHdr.ModelAlias = ""
	if _, err := s.AppendCompaction(clearHdr, leaf, "", "summary", 100, nil, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("AppendCompaction clear alias: %v", err)
	}
	tr, err = s.Public().Get("alias-rt")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Header.ModelAlias != "" {
		t.Fatalf("AppendCompaction should clear ModelAlias, got %q", tr.Header.ModelAlias)
	}

	// AppendBranchWithIDs with new alias updates header ModelAlias, and model switch clears it.
	aliasHdr := orig
	aliasHdr.Model = "custom-m"
	aliasHdr.Provider = "minimax-cn"
	aliasHdr.ModelAlias = "minimax-cn/custom-m"
	if _, leaf, err = s.AppendBranchWithIDs(aliasHdr, leaf, agentcore.MessageList{userMsg("alias-switch")}); err != nil {
		t.Fatalf("AppendBranchWithIDs alias: %v", err)
	}
	tr, err = s.Public().Get("alias-rt")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Header.Model != "custom-m" || tr.Header.Provider != "minimax-cn" || tr.Header.ModelAlias != "minimax-cn/custom-m" {
		t.Fatalf("after alias switch header = (%q, %q, %q)", tr.Header.Provider, tr.Header.Model, tr.Header.ModelAlias)
	}

	switchHdr := orig
	switchHdr.Model = "gpt-5.4"
	switchHdr.Provider = "openai"
	switchHdr.ModelAlias = ""
	if _, _, err = s.AppendBranchWithIDs(switchHdr, leaf, agentcore.MessageList{userMsg("canon-switch")}); err != nil {
		t.Fatalf("AppendBranchWithIDs canon: %v", err)
	}
	tr, err = s.Public().Get("alias-rt")
	if err != nil {
		t.Fatal(err)
	}
	if tr.Header.Model != "gpt-5.4" || tr.Header.Provider != "openai" || tr.Header.ModelAlias != "" {
		t.Fatalf("after canon switch header = (%q, %q, %q)", tr.Header.Provider, tr.Header.Model, tr.Header.ModelAlias)
	}
}

func TestDamagedTreeAndUnicodeLabel(t *testing.T) {
	entries := []Entry{{ID: "a", ParentID: "b"}, {ID: "b", ParentID: "a"}, {ID: "c"}, {ID: "c", ParentID: "c"}}
	if got := RenderTreeLines(entries, "a"); len(got) != 3 {
		t.Fatal(got)
	}
	label := strings.Repeat("中文🙂", 24)
	if got := treeOneLine(label + "fin"); got != label+" …" {
		t.Fatal(got)
	}
}
