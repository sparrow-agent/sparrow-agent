package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli"
	"github.com/sparrow-agent/sparrow-agent/internal/provider"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
)

func seedTUISession(t *testing.T, store *session.Store, id, title, model, cwd string, updatedAt time.Time, msgs agentcore.MessageList) {
	t.Helper()
	h := session.SessionHeader{
		ID:        id,
		Title:     title,
		Model:     model,
		Provider:  "test-provider",
		Cwd:       cwd,
		CreatedAt: updatedAt,
		UpdatedAt: updatedAt,
	}
	if err := store.Save(h, msgs); err != nil {
		t.Fatalf("Save(%s): %v", id, err)
	}
}

func makeUserAssistant(q, a string) agentcore.MessageList {
	return agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(q)}},
		agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent(a)}},
	}
}

func TestTUIClearAndNewResetSessionAndState(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{
		Model:        "test-model",
		ProviderName: "test-provider",
		SysPrompt:    "base-prompt",
	})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	origID := s.header.ID
	s.agentCtx.Messages = makeUserAssistant("first q", "first a")
	s.agentCtx.SystemPrompt = "mutated-prompt"
	s.telemetry.Fold(agentcore.TelemetryEvent{ContextTokens: 100})

	m := NewModel(Options{Model: "test-model", ProviderName: "test-provider"}).withSession(s, s.agentCtx.Messages)
	m.statusBar.SetTelemetry(telemetryEventView{util: 0.5, window: 1000, tokens: 500})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	gm := next.(Model)

	next, _ = gm.runSlash("/clear")
	gm = next.(Model)
	if gm.session.header.ID == origID {
		t.Fatalf("/clear did not allocate a new session ID (still %q)", origID)
	}
	if gm.session.saved {
		t.Error("/clear should mark the new empty session unsaved")
	}
	if len(gm.session.agentCtx.Messages) != 0 {
		t.Fatalf("expected 0 messages after /clear, got %d", len(gm.session.agentCtx.Messages))
	}
	if gm.session.agentCtx.SystemPrompt != "base-prompt" {
		t.Fatalf("system prompt = %q, want base-prompt", gm.session.agentCtx.SystemPrompt)
	}
	if gm.session.persisted != 0 || gm.session.curLeaf != "" {
		t.Fatalf("expected persisted=0 curLeaf=\"\", got %d %q", gm.session.persisted, gm.session.curLeaf)
	}
	if gm.statusBar.contextPct != -1 || gm.statusBar.tokens != 0 {
		t.Fatalf("expected status bar context reset, got pct=%d tokens=%d", gm.statusBar.contextPct, gm.statusBar.tokens)
	}
	// Previous session must have been persisted.
	_, savedMsgs, err := store.Load(origID)
	if err != nil {
		t.Fatalf("previous session %q was not saved on /clear: %v", origID, err)
	}
	if len(savedMsgs) != 2 {
		t.Fatalf("saved previous messages = %d, want 2", len(savedMsgs))
	}

	// /new alias works identically.
	secondID := gm.session.header.ID
	next, _ = gm.runSlash("/new")
	gm = next.(Model)
	if gm.session.header.ID == secondID {
		t.Fatalf("/new did not allocate a new session ID (still %q)", secondID)
	}
}

func TestTUISessionPickerNavigationFilterScopeAndRowInvariant(t *testing.T) {
	store := newTestStore(t)
	dir := t.TempDir()
	projA := filepath.Join(dir, "projA")
	projB := filepath.Join(dir, "projB")
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	seedTUISession(t, store, "20261222-100001-000001", "Alpha 中文", "m1", projA, base.Add(1*time.Minute), makeUserAssistant("a q", "a a"))
	seedTUISession(t, store, "20261222-100002-000002", "Beta fix", "m1", projA, base.Add(2*time.Minute), makeUserAssistant("b q", "b a"))
	seedTUISession(t, store, "20261222-100003-000003", "Gamma remote", "m2", projB, base.Add(3*time.Minute), makeUserAssistant("g q", "g a"))

	s, _, err := newRunSessionWithStore(store, Options{Model: "m1", ProviderName: "p"})
	if err != nil {
		t.Fatalf("newRunSessionWithStore: %v", err)
	}
	s.cwd = projA

	m := NewModel(Options{Model: "m1", ProviderName: "p"}).withSession(s, nil)
	m.cwd = projA
	next, _ := m.Update(tea.WindowSizeMsg{Width: 90, Height: 24})
	gm := next.(Model)

	// Bare /resume opens picker scoped to projA (2 sessions).
	next, _ = gm.runSlash("/resume")
	gm = next.(Model)
	if !gm.sessionPicker.active {
		t.Fatal("expected sessionPicker to open on bare /resume")
	}
	if gm.sessionPicker.showAll {
		t.Fatal("expected default scope to be cwd (showAll=false)")
	}
	if len(gm.sessionPicker.filtered) != 2 {
		t.Fatalf("expected 2 scoped sessions, got %d", len(gm.sessionPicker.filtered))
	}
	assertPickerRowInvariant := func(label string, model Model) {
		t.Helper()
		rendered := model.sessionPicker.view(90)
		gotLines := strings.Count(rendered, "\n") + 1
		if want := model.sessionPicker.rows(); gotLines != want {
			t.Fatalf("%s: view lines=%d != rows()=%d\n%s", label, gotLines, want, rendered)
		}
		fullView := model.View().Content
		if gotFull := strings.Count(fullView, "\n"); gotFull != 23 {
			t.Fatalf("%s: full view newlines=%d, want 23 (24 rows)", label, gotFull)
		}
	}
	assertPickerRowInvariant("initial", gm)

	if !strings.Contains(gm.View().Content, sessionPickerHint) {
		t.Fatalf("expected sessionPickerHint in status bar:\n%s", gm.View().Content)
	}

	// Navigation with Down/Up/Ctrl+N/Ctrl+P.
	next, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	gm = next.(Model)
	if gm.sessionPicker.selected != 1 {
		t.Fatalf("selected after Down = %d, want 1", gm.sessionPicker.selected)
	}
	next, _ = gm.Update(tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	gm = next.(Model)
	if gm.sessionPicker.selected != 0 {
		t.Fatalf("selected after Ctrl+P = %d, want 0", gm.sessionPicker.selected)
	}
	next, _ = gm.Update(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	gm = next.(Model)
	if gm.sessionPicker.selected != 1 {
		t.Fatalf("selected after Ctrl+N = %d, want 1", gm.sessionPicker.selected)
	}

	// Tab toggles to all projects (3 sessions).
	next, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	gm = next.(Model)
	if !gm.sessionPicker.showAll || len(gm.sessionPicker.filtered) != 3 {
		t.Fatalf("after Tab: showAll=%v len=%d, want true, 3", gm.sessionPicker.showAll, len(gm.sessionPicker.filtered))
	}
	assertPickerRowInvariant("all-projects", gm)

	// UTF-8 filter + rune-safe backspace.
	next, _ = gm.Update(tea.KeyPressMsg{Code: '中', Text: "中"})
	next, _ = next.Update(tea.KeyPressMsg{Code: '文', Text: "文"})
	gm = next.(Model)
	if gm.sessionPicker.query != "中文" || len(gm.sessionPicker.filtered) != 1 {
		t.Fatalf("UTF-8 filter failed: query=%q len=%d", gm.sessionPicker.query, len(gm.sessionPicker.filtered))
	}
	next, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	gm = next.(Model)
	if gm.sessionPicker.query != "中" {
		t.Fatalf("UTF-8 backspace failed: query=%q, want %q", gm.sessionPicker.query, "中")
	}

	// Unmatched filter preserves rows() == line count invariant.
	next, _ = gm.Update(tea.KeyPressMsg{Code: 'z', Text: "z"})
	next, _ = next.Update(tea.KeyPressMsg{Code: 'z', Text: "z"})
	next, _ = next.Update(tea.KeyPressMsg{Code: 'z', Text: "z"})
	gm = next.(Model)
	if len(gm.sessionPicker.filtered) != 0 {
		t.Fatalf("expected 0 matches, got %d", len(gm.sessionPicker.filtered))
	}
	assertPickerRowInvariant("empty-filter", gm)
	if !strings.Contains(gm.sessionPicker.view(90), "(no matching sessions)") {
		t.Fatal("expected empty-match message")
	}
	// Enter on empty match is a safe no-op.
	next, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	gm = next.(Model)
	if !gm.sessionPicker.active {
		t.Fatal("Enter on empty filter should keep picker open")
	}

	// Ctrl+U clears filter, then Enter resumes Gamma remote (index 0 in all-projects).
	next, _ = gm.Update(tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
	gm = next.(Model)
	if gm.sessionPicker.query != "" || len(gm.sessionPicker.filtered) != 3 {
		t.Fatalf("Ctrl+U failed: query=%q len=%d", gm.sessionPicker.query, len(gm.sessionPicker.filtered))
	}
	next, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	gm = next.(Model)
	if gm.sessionPicker.active {
		t.Fatal("Enter should close session picker")
	}
	if gm.session.header.ID != "20261222-100003-000003" {
		t.Fatalf("resumed ID = %q, want 20261222-100003-000003", gm.session.header.ID)
	}
	joined := strings.Join(blockTexts(gm.transcript), "\n")
	if !strings.Contains(joined, "g q") || !strings.Contains(joined, "g a") {
		t.Fatalf("expected resumed history replayed in transcript:\n%s", joined)
	}
}

func TestTUIResumeDirectArgAmbiguousAndCancelWithQueue(t *testing.T) {
	store := newTestStore(t)
	dir := t.TempDir()
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	seedTUISession(t, store, "20261222-100001-aa01", "Work alpha", "m1", dir, base.Add(1*time.Minute), makeUserAssistant("q1", "a1"))
	seedTUISession(t, store, "20261222-100002-aa02", "Work beta", "m1", dir, base.Add(2*time.Minute), makeUserAssistant("q2", "a2"))

	s, _, err := newRunSessionWithStore(store, Options{Model: "m1", ProviderName: "p"})
	if err != nil {
		t.Fatal(err)
	}
	s.cwd = dir
	m := NewModel(Options{Model: "m1", ProviderName: "p"}).withSession(s, nil)
	m.cwd = dir
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	gm := next.(Model)

	// Ambiguous query opens picker pre-filtered.
	next, _ = gm.runSlash("/resume Work")
	gm = next.(Model)
	if !gm.sessionPicker.active || gm.sessionPicker.query != "Work" || len(gm.sessionPicker.filtered) != 2 {
		t.Fatalf("ambiguous /resume failed: active=%v query=%q len=%d", gm.sessionPicker.active, gm.sessionPicker.query, len(gm.sessionPicker.filtered))
	}
	// Esc closes picker and does not switch.
	prevID := gm.session.header.ID
	next, _ = gm.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	gm = next.(Model)
	if gm.sessionPicker.active || gm.session.header.ID != prevID {
		t.Fatalf("Esc failed: active=%v id=%q", gm.sessionPicker.active, gm.session.header.ID)
	}

	// Direct unique query resumes directly.
	next, _ = gm.runSlash("/resume alpha")
	gm = next.(Model)
	if gm.session.header.ID != "20261222-100001-aa01" {
		t.Fatalf("direct /resume alpha got %q", gm.session.header.ID)
	}

	// Ctrl+C while sessionPicker is open closes it and restores queued input.
	gm.queued = []queuedInput{{raw: "after cancel", expanded: "after cancel"}}
	next, _ = gm.runSlash("/resume")
	gm = next.(Model)
	if !gm.sessionPicker.active {
		t.Fatal("expected picker open")
	}
	// Ctrl+D while picker active must be a no-op.
	next, _ = gm.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	gm = next.(Model)
	if gm.quitting || !gm.sessionPicker.active {
		t.Fatalf("ctrl+d while session picker active should be a no-op")
	}
	next, _ = gm.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	gm = next.(Model)
	if gm.sessionPicker.active || len(gm.queued) != 0 || gm.input.Value() != "after cancel" {
		t.Fatalf("ctrl+c cancel failed: active=%v queued=%d input=%q", gm.sessionPicker.active, len(gm.queued), gm.input.Value())
	}
}

func TestTUIRenameCompactCopyExportAndAutocomplete(t *testing.T) {
	store := newTestStore(t)
	s, _, err := newRunSessionWithStore(store, Options{Model: "m1", ProviderName: "p"})
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(Options{Model: "m1", ProviderName: "p"}).withSession(s, nil)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	gm := next.(Model)

	// Autocomplete contains /clear, /new, /resume, /rename.
	typed := typeInto(t, gm, "/").(Model)
	if !containsAll(menuNames(typed), "/clear", "/new", "/resume", "/rename", "/memory", "/rebuild") {
		t.Fatalf("slash menu missing expected commands: %v", menuNames(typed))
	}

	// /rename on unsaved session holds title on header and shows in /session.
	next, _ = gm.runSlash("/rename Debug Session")
	gm = next.(Model)
	if gm.session.header.Title != "Debug Session" {
		t.Fatalf("header.Title = %q, want Debug Session", gm.session.header.Title)
	}
	next, _ = gm.runSlash("/session")
	gm = next.(Model)
	if !strings.Contains(strings.Join(blockTexts(gm.transcript), "\n"), "title:        Debug Session") {
		t.Fatalf("/session missing renamed title:\n%s", strings.Join(blockTexts(gm.transcript), "\n"))
	}

	// Add messages, persist, rename again -> persisted on disk.
	gm.session.agentCtx.Messages = makeUserAssistant("hello", "world reply")
	if err := gm.session.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	next, _ = gm.runSlash("/rename Persisted Title")
	gm = next.(Model)
	loaded, _, err := store.Load(gm.session.header.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Title != "Persisted Title" {
		t.Fatalf("persisted title = %q, want Persisted Title", loaded.Title)
	}

	// /copy copies last assistant reply via injected copyNativeFn.
	var copied string
	gm.copyNativeFn = func(text string) error {
		copied = text
		return nil
	}
	next, cmd := gm.runSlash("/copy")
	gm = next.(Model)
	if cmd == nil {
		t.Fatal("expected clipboard cmd from /copy")
	}
	// Run batch sub-cmds synchronously to trigger copyNativeFn.
	if msg := cmd(); msg != nil {
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				if sub != nil {
					_ = sub()
				}
			}
		}
	}
	if copied != "world reply" {
		t.Fatalf("copied = %q, want %q", copied, "world reply")
	}

	// /export writes JSONL file.
	outPath := filepath.Join(t.TempDir(), "exported.jsonl")
	next, _ = gm.runSlash(`/export "` + outPath + `"`)
	gm = next.(Model)
	if _, err := os.Stat(outPath); err != nil {
		t.Fatalf("expected exported file at %q: %v", outPath, err)
	}

	// /compact runs async with spinner and handles compactDoneMsg.
	gm.session.live.Provider = &tuiNoopProvider{}
	next, cmd = gm.runSlash("/compact")
	gm = next.(Model)
	if !gm.running || !gm.rebuilding {
		t.Fatalf("expected running=true rebuilding=true during /compact")
	}
	if cmd == nil {
		t.Fatal("expected compact cmd")
	}
	next, _ = gm.Update(compactDoneMsg{summary: "nothing to compact (10 tokens, 2 messages)"})
	gm = next.(Model)
	if gm.running || gm.rebuilding {
		t.Fatalf("expected idle after compactDoneMsg")
	}
	if !strings.Contains(strings.Join(blockTexts(gm.transcript), "\n"), "nothing to compact") {
		t.Fatalf("expected compact summary in transcript")
	}
}

type tuiNoopProvider struct{}

func (p *tuiNoopProvider) Name() string             { return "noop" }
func (p *tuiNoopProvider) Models() []provider.Model { return nil }
func (p *tuiNoopProvider) StreamCompletion(context.Context, provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	return nil, nil
}

func TestTUIBranchClearNamed(t *testing.T) {
	store := newTestStore(t)
	opts := Options{Start: cli.SessionStartOptions{ID: "source", Name: "original"}}
	s, _, err := newRunSessionWithStore(store, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := newRunSessionWithStore(store, opts); err == nil {
		t.Fatal("duplicate ID")
	}
	s.agentCtx.Messages = makeUserAssistant("q", "a")
	m := NewModel(opts).withSession(s, s.agentCtx.Messages)
	next, _ := m.runSlash("/branch child")
	m = next.(Model)
	if s.header.ID == "source" || s.header.Title != "child" || len(s.agentCtx.Messages) != 2 {
		t.Fatal(s.header)
	}
	child := s.header.ID
	m.runSlash("/clear old child")
	for id, title := range map[string]string{"source": "original", child: "old child"} {
		h, msgs, _, err := store.LoadActiveBranch(id, "")
		if err != nil || h.Title != title || len(msgs) != 2 {
			t.Fatal(err, h)
		}
	}
	if s.header.ID == child || len(s.agentCtx.Messages) > 0 {
		t.Fatal(s.header)
	}
}
