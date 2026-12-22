package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

func seedTestSession(t *testing.T, store *session.Store, id, title, model, cwd string, updatedAt time.Time, userText string) {
	t.Helper()
	h := session.SessionHeader{
		ID:        id,
		Title:     title,
		Model:     model,
		Provider:  "test",
		Cwd:       cwd,
		CreatedAt: updatedAt,
		UpdatedAt: updatedAt,
	}
	var msgs agentcore.MessageList
	if userText != "" {
		msgs = agentcore.MessageList{
			agentcore.UserMessage{
				RoleField: agentcore.RoleUser,
				Content:   agentcore.ContentList{agentcore.NewTextContent(userText)},
			},
		}
	}
	if err := store.Save(h, msgs); err != nil {
		t.Fatalf("Save(%s): %v", id, err)
	}
}

func TestListSessionSummariesScopingAndFallback(t *testing.T) {
	dir := t.TempDir()
	projA := filepath.Join(dir, "projA")
	projB := filepath.Join(dir, "projB")
	projEmpty := filepath.Join(dir, "projEmpty")

	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	seedTestSession(t, store, "20261222-100001-000001", "Alpha work", "m1", projA, base.Add(1*time.Minute), "alpha")
	seedTestSession(t, store, "20261222-100002-000002", "Beta work", "m2", projB, base.Add(2*time.Minute), "beta")

	// Scoped to projA returns only projA session.
	got, showingAll, err := ListSessionSummaries(store, projA, false)
	if err != nil {
		t.Fatalf("ListSessionSummaries(projA): %v", err)
	}
	if showingAll {
		t.Error("expected showingAll=false for projA")
	}
	if len(got) != 1 || got[0].ID != "20261222-100001-000001" {
		t.Fatalf("unexpected projA sessions: %+v", got)
	}

	// Scoped to projEmpty falls back to all sessions.
	got, showingAll, err = ListSessionSummaries(store, projEmpty, false)
	if err != nil {
		t.Fatalf("ListSessionSummaries(projEmpty): %v", err)
	}
	if !showingAll {
		t.Error("expected showingAll=true fallback for empty cwd")
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 fallback sessions, got %d", len(got))
	}

	// includeAll=true always returns all sessions.
	got, showingAll, err = ListSessionSummaries(store, projA, true)
	if err != nil {
		t.Fatalf("ListSessionSummaries(all): %v", err)
	}
	if !showingAll || len(got) != 2 {
		t.Fatalf("expected showingAll=true and 2 sessions, got showingAll=%v len=%d", showingAll, len(got))
	}

	// Nil store returns error.
	if _, _, err := ListSessionSummaries(nil, projA, false); err == nil {
		t.Error("expected error for nil store")
	}
}

func TestFilterSessionSummaries(t *testing.T) {
	items := []pubsession.Summary{
		{ID: "s1", Title: "Fix login bug", Model: "claude-4", Cwd: "/repo/auth"},
		{ID: "s2", Title: "Add dark mode", Model: "gemini-4", Cwd: "/repo/ui"},
	}

	if got := FilterSessionSummaries(items, "  "); len(got) != 2 {
		t.Fatalf("empty query should return all 2, got %d", len(got))
	}
	if got := FilterSessionSummaries(items, "LOGIN auth"); len(got) != 1 || got[0].ID != "s1" {
		t.Fatalf("multi-token filter failed: %+v", got)
	}
	if got := FilterSessionSummaries(items, "gemini dark"); len(got) != 1 || got[0].ID != "s2" {
		t.Fatalf("model+title filter failed: %+v", got)
	}
	if got := FilterSessionSummaries(items, "nonexistent"); len(got) != 0 {
		t.Fatalf("expected 0 matches, got %d", len(got))
	}
}

func TestResolveSessionTarget(t *testing.T) {
	dir := t.TempDir()
	projA := filepath.Join(dir, "projA")
	projB := filepath.Join(dir, "projB")

	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	base := time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)
	seedTestSession(t, store, "20261222-110001-aaaa01", "Refactor parser", "m1", projA, base.Add(1*time.Minute), "refactor")
	seedTestSession(t, store, "20261222-110002-aaaa02", "Refactor lexer", "m1", projA, base.Add(2*time.Minute), "lexer")
	seedTestSession(t, store, "20261222-110003-bbbb03", "Deploy service", "m2", projB, base.Add(3*time.Minute), "deploy")

	// 1. Exact ID match (even outside cwd).
	target, _, matched, err := ResolveSessionTarget(store, projA, "20261222-110002-aaaa02", "20261222-110003-bbbb03")
	if err != nil || !matched || target.ID != "20261222-110003-bbbb03" {
		t.Fatalf("exact match failed: target=%+v matched=%v err=%v", target, matched, err)
	}

	// 2. "last" / "-" picks most recent other session in cwd first.
	for _, kw := range []string{"last", "LAST", "-"} {
		target, _, matched, err = ResolveSessionTarget(store, projA, "20261222-110002-aaaa02", kw)
		if err != nil || !matched || target.ID != "20261222-110001-aaaa01" {
			t.Fatalf("%q match failed: target=%+v matched=%v err=%v", kw, target, matched, err)
		}
	}

	// "last" with no other session returns error.
	soloStore, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTestSession(t, soloStore, "solo-1", "Only one", "m1", projA, base, "only")
	if _, _, _, err := ResolveSessionTarget(soloStore, projA, "solo-1", "last"); err == nil {
		t.Error("expected error when no previous session exists")
	}

	// 3. 1-based index into scoped list (newest first: 1=aaaa02, 2=aaaa01).
	target, _, matched, err = ResolveSessionTarget(store, projA, "", "2")
	if err != nil || !matched || target.ID != "20261222-110001-aaaa01" {
		t.Fatalf("index match failed: target=%+v matched=%v err=%v", target, matched, err)
	}

	// 4. ID prefix: unique vs ambiguous.
	target, _, matched, err = ResolveSessionTarget(store, projA, "", "20261222-110003")
	if err != nil || !matched || target.ID != "20261222-110003-bbbb03" {
		t.Fatalf("unique prefix match failed: target=%+v matched=%v err=%v", target, matched, err)
	}
	_, matches, matched, err := ResolveSessionTarget(store, projA, "", "20261222-11000")
	if err != nil || matched || len(matches) != 3 {
		t.Fatalf("ambiguous prefix failed: len=%d matched=%v err=%v", len(matches), matched, err)
	}

	// 5. Query match: unique in scoped, ambiguous in scoped, fallback to all.
	target, _, matched, err = ResolveSessionTarget(store, projA, "", "lexer")
	if err != nil || !matched || target.ID != "20261222-110002-aaaa02" {
		t.Fatalf("unique query match failed: target=%+v matched=%v err=%v", target, matched, err)
	}
	_, matches, matched, err = ResolveSessionTarget(store, projA, "", "refactor")
	if err != nil || matched || len(matches) != 2 {
		t.Fatalf("ambiguous query match failed: len=%d matched=%v err=%v", len(matches), matched, err)
	}
	target, _, matched, err = ResolveSessionTarget(store, projA, "", "deploy")
	if err != nil || !matched || target.ID != "20261222-110003-bbbb03" {
		t.Fatalf("cross-cwd query fallback failed: target=%+v matched=%v err=%v", target, matched, err)
	}

	// No match.
	_, matches, matched, err = ResolveSessionTarget(store, projA, "", "does-not-exist-xyz")
	if err != nil || matched || len(matches) != 0 {
		t.Fatalf("no-match failed: len=%d matched=%v err=%v", len(matches), matched, err)
	}
}

func TestNextUniqueSessionID(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 12, 0, 0, 1000, time.UTC)
	id0 := session.NewID(now)
	id1 := NextUniqueSessionID(store, id0, now)
	if id1 == id0 {
		t.Fatalf("expected distinct ID from prevID %q", id0)
	}
	// Persist id1 and ensure the next call skips both id0 and id1.
	seedTestSession(t, store, id1, "", "m", "", now, "hi")
	id2 := NextUniqueSessionID(store, id0, now)
	if id2 == id0 || id2 == id1 {
		t.Fatalf("expected ID distinct from %q and %q, got %q", id0, id1, id2)
	}
	// Nil store still avoids prevID.
	if got := NextUniqueSessionID(nil, id0, now); got == id0 {
		t.Fatalf("nil store should still avoid prevID %q", id0)
	}
}

func TestFormatSessionAge(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		t    time.Time
		want string
	}{
		{"zero", time.Time{}, ""},
		{"future clamped", now.Add(5 * time.Second), "just now"},
		{"seconds", now.Add(-30 * time.Second), "just now"},
		{"minutes", now.Add(-12 * time.Minute), "12m ago"},
		{"hours", now.Add(-5 * time.Hour), "5h ago"},
		{"days", now.Add(-3 * 24 * time.Hour), "3d ago"},
		{"older", now.Add(-10 * 24 * time.Hour), now.Add(-10 * 24 * time.Hour).Local().Format("2006-01-02 15:04")},
	}
	for _, tc := range cases {
		if got := FormatSessionAge(tc.t, now); got != tc.want {
			t.Errorf("%s: FormatSessionAge = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPathCommandArg(t *testing.T) {
	cases := []struct {
		line, cmd, want string
	}{
		{"/export", "/export", ""},
		{"/exporter foo", "/export", ""},
		{"/export out.html", "/export", "out.html"},
		{`/export "my session.html"`, "/export", "my session.html"},
		{"/export   spaced.jsonl  ", "/export", "spaced.jsonl"},
		{"/other x", "/export", ""},
	}
	for _, tc := range cases {
		if got := PathCommandArg(tc.line, tc.cmd); got != tc.want {
			t.Errorf("PathCommandArg(%q, %q) = %q, want %q", tc.line, tc.cmd, got, tc.want)
		}
	}
	// Ensure strings import doesn't trigger unused warning if removed; also check no stray quotes.
	if strings.Contains(PathCommandArg(`/export "a b.jsonl"`, "/export"), `"`) {
		t.Error("expected outer quotes stripped")
	}
}
