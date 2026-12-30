package tui

import (
	"errors"
	"strings"
	"testing"
)

// TestCompactWithoutSessionUnavailable verifies /compact is intercepted and
// reports when there is no active session to compact.
func TestCompactWithoutSessionUnavailable(t *testing.T) {
	m := typeCommand(t, NewModel(Options{}), "/compact")
	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "compact unavailable: no active session") {
		t.Fatalf("transcript missing unavailable notice:\n%s", joined)
	}
	if m.running {
		t.Fatal("/compact without a session must not enter the running state")
	}
}

// TestCompactStartsOffLoopWork verifies /compact hands off to the session's
// compaction Cmd while keeping the UI responsive.
func TestCompactStartsOffLoopWork(t *testing.T) {
	m := newRecapModel(t, 2, false)
	if rec := m.recap.conversationRev; rec != 0 {
		t.Fatalf("baseline conversationRev = %d, want 0", rec)
	}
	next, cmd := m.runSlash("/compact")
	m = next.(Model)
	if cmd == nil {
		t.Fatal("/compact should start a compaction command")
	}
	if !m.running {
		t.Fatal("/compact should mark the model running until compactDoneMsg arrives")
	}
	if joined := strings.Join(blockTexts(m.transcript), "\n"); !strings.Contains(joined, "/compact") {
		t.Fatalf("transcript should echo the command:\n%s", joined)
	}
	if m.input.Value() != "" {
		t.Fatalf("input after /compact = %q, want cleared", m.input.Value())
	}
}

// TestCompactDoneReportsSummary verifies a successful compaction clears the
// running state, prints the summary, advances conversationRev, and arms auto
// recap when enabled.
func TestCompactDoneReportsSummary(t *testing.T) {
	m := newRecapModel(t, 4, true)
	m.running = true
	m.rebuilding = true
	beforeSeq := m.recap.timerSeq
	next, cmd := m.Update(compactDoneMsg{summary: "compacted: 9000 → 1200 tokens, summarized 6 messages, kept 2"})
	m = next.(Model)
	if m.running || m.rebuilding {
		t.Fatal("compactDoneMsg should clear the running/rebuilding state")
	}
	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "compacted: 9000 → 1200 tokens") {
		t.Fatalf("transcript missing compaction summary:\n%s", joined)
	}
	if m.recap.conversationRev != 1 {
		t.Fatalf("successful compaction should bump conversationRev, got %d", m.recap.conversationRev)
	}
	if m.recap.timerSeq != beforeSeq+1 || cmd == nil {
		t.Fatalf("successful compaction should arm auto recap timer (seq %d -> %d, cmd=%v)", beforeSeq, m.recap.timerSeq, cmd)
	}
}

// TestCompactDoneErrorKeepsContext verifies a failed compaction is reported and
// leaves conversationRev untouched.
func TestCompactDoneErrorKeepsContext(t *testing.T) {
	m := newRecapModel(t, 4, false)
	m.running = true
	m.rebuilding = true
	next, _ := m.Update(compactDoneMsg{err: errors.New("upstream failed")})
	m = next.(Model)
	if m.running || m.rebuilding {
		t.Fatal("compactDoneMsg should clear the running/rebuilding state even on error")
	}
	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "compaction failed: upstream failed (context left unchanged)") {
		t.Fatalf("transcript missing failure notice:\n%s", joined)
	}
	if m.recap.conversationRev != 0 {
		t.Fatalf("failed compaction must not bump conversationRev, got %d", m.recap.conversationRev)
	}
}

// TestCompactDoesNotMatchPrefix verifies /compactfoo falls through to registry
// resolution rather than running a compaction.
func TestCompactDoesNotMatchPrefix(t *testing.T) {
	m := newRecapModel(t, 2, false)
	next, _ := m.runSlash("/compactfoo")
	m = next.(Model)
	if m.running {
		t.Fatal("/compactfoo must not run /compact")
	}
}
