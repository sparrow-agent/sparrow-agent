package tui

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
)

// ansiRE strips SGR escape sequences so tests can inspect the raw text the
// transcript stored, independent of the theme's coloring.
var ansiRE = regexp.MustCompile("\x1b\\[[0-9;]*m")

func stripANSI(s string) string { return ansiRE.ReplaceAllString(s, "") }

// apply runs one Update tick and returns the concrete Model, failing on an
// unexpected model type. It keeps the streaming tests terse.
func apply(t *testing.T, m tea.Model, msg tea.Msg) Model {
	t.Helper()
	next, _ := m.Update(msg)
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", next)
	}
	return got
}

// TestTranscriptStreamingConcat feeds a run of text deltas then a turn end and
// asserts the assistant block accumulates the deltas in order and the joined
// text is rendered in the View.
func TestTranscriptStreamingConcat(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})

	m = apply(t, m, turnStartMsg{})
	m = apply(t, m, textDeltaMsg{delta: "Hello "})
	m = apply(t, m, textDeltaMsg{delta: "world"})
	m = apply(t, m, turnEndMsg{msg: agentcore.AssistantMessage{
		Content: agentcore.ContentList{agentcore.NewTextContent("Hello world")},
	}})

	if n := len(m.transcript.blocks); n != 1 {
		t.Fatalf("block count = %d, want 1 assistant block", n)
	}
	if got := m.transcript.blocks[0]; got.role != roleAssistant || got.text != "Hello world" {
		t.Errorf("assistant block = %+v, want role assistant text %q", got, "Hello world")
	}
	if content := stripANSI(m.View().Content); !strings.Contains(content, "Hello world") {
		t.Errorf("rendered View missing streamed text; got:\n%s", content)
	}
	// The turn was finalized, so a fresh delta starts a NEW assistant block.
	if m.transcript.activeAssistant != -1 {
		t.Errorf("activeAssistant = %d after turn end, want -1", m.transcript.activeAssistant)
	}
}

func TestTurnStartBeginsActivityAndKeepsPumpAlive(t *testing.T) {
	m := NewModel(Options{})
	m.running = true
	m.runCh = make(chan tea.Msg)

	next, cmd := m.Update(turnStartMsg{})
	got := next.(Model)
	if got.transcript.activeActivity != 0 {
		t.Fatalf("activeActivity = %d, want 0", got.transcript.activeActivity)
	}
	if cmd == nil {
		t.Fatal("turnStartMsg stopped the event pump")
	}
}

func TestToggleAtRowMatchesRenderedSeparators(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(60, 20)
	tr.addSystem("notice")
	tr.startActivity()
	card1 := &toolCard{name: "bash", response: parseToolResult("out1"), state: cardSuccess}
	tr.addToolCard(card1)
	tr.finalizeActivity(time.Second, "reasoning")

	// renderAll places the second block immediately on row 1: the single
	// separator newline also terminates the preceding one-line block.
	if !tr.toggleAtRow(1) {
		t.Fatal("activity header on row 1 was not toggled")
	}
	if !card1.expanded {
		t.Fatal("tool card should be expanded after toggling its activity header")
	}

	tr.addUser("next prompt")
	tr.startActivity()
	card2 := &toolCard{name: "bash", response: parseToolResult("out2"), state: cardSuccess}
	tr.addToolCard(card2)
	tr.finalizeActivity(time.Second, "more reasoning")
	lines := strings.Split(stripANSI(tr.renderAll()), "\n")
	want := -1
	for i, line := range lines {
		if strings.Contains(line, "Thought for") && i > 1 {
			want = i
		}
	}
	if want < 0 || !tr.toggleAtRow(want) {
		t.Fatalf("later activity header on row %d was not toggled; output:\n%s", want, strings.Join(lines, "\n"))
	}
	if !card2.expanded {
		t.Fatal("second tool card should be expanded after toggling its activity header")
	}
}

// TestTranscriptStreamingRendersBeforeFinalize verifies the builder-backed
// streaming path is visible immediately and survives a finalize that carries no
// authoritative text.
func TestTranscriptStreamingRendersBeforeFinalize(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(40, 12)
	tr.appendDelta("Hello ")
	tr.appendDelta("world")

	if out := stripANSI(tr.renderAll()); !strings.Contains(out, "Hello world") {
		t.Fatalf("streaming text not rendered before finalize:\n%s", out)
	}
	tr.finalizeTurn(agentcore.AssistantMessage{})
	if got := tr.blocks[0].text; got != "Hello world" {
		t.Fatalf("finalized block text = %q, want Hello world", got)
	}
	if out := stripANSI(tr.renderAll()); !strings.Contains(out, "Hello world") {
		t.Fatalf("finalized text missing after empty turn end:\n%s", out)
	}
}

// TestTranscriptSurfacesTurnError verifies a turn that ends with stopReason
// error surfaces the provider's error message as a system block rather than
// finalizing an empty turn and returning silently to the prompt. The loop
// delivers request failures (e.g. a 4xx) this way — as a terminal assistant
// message via TurnEndEvent, not as the run's result error — so without the
// StopReason check in the turnEndMsg handler the TUI would show nothing at all.
func TestTranscriptSurfacesTurnError(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})

	m = apply(t, m, turnEndMsg{msg: agentcore.AssistantMessage{
		StopReason:   agentcore.StopReasonError,
		ErrorMessage: "upstream 401: 无效的令牌",
	}})

	var sys string
	for _, b := range m.transcript.blocks {
		if b.role == roleSystem {
			sys = b.text
		}
	}
	if !strings.Contains(sys, "error:") || !strings.Contains(sys, "upstream 401: 无效的令牌") {
		t.Errorf("turn error not surfaced; system block = %q", sys)
	}
	if content := stripANSI(m.View().Content); !strings.Contains(content, "upstream 401") {
		t.Errorf("rendered View missing the surfaced error; got:\n%s", content)
	}
}

// TestTranscriptSurfacesAbortedTurn verifies a turn that ends with stopReason
// aborted is flagged rather than returning silently.
func TestTranscriptSurfacesAbortedTurn(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})

	m = apply(t, m, turnEndMsg{msg: agentcore.AssistantMessage{
		StopReason: agentcore.StopReasonAborted,
	}})

	var sys string
	for _, b := range m.transcript.blocks {
		if b.role == roleSystem {
			sys = b.text
		}
	}
	if !strings.Contains(sys, "aborted") {
		t.Errorf("aborted turn not surfaced; system block = %q", sys)
	}
}

// TestTranscriptNotesEmptyResponse verifies a clean end_turn that produced no
// content and no tool results is flagged with a note (with a provider-mismatch
// hint) instead of returning silently to the prompt — the shape produced when an
// endpoint accepts the request with a 200 but returns nothing decodable.
func TestTranscriptNotesEmptyResponse(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})

	m = apply(t, m, turnEndMsg{msg: agentcore.AssistantMessage{
		StopReason: agentcore.StopReasonEndTurn,
	}})

	var sys string
	for _, b := range m.transcript.blocks {
		if b.role == roleSystem {
			sys = b.text
		}
	}
	if !strings.Contains(sys, "empty response from the model") {
		t.Errorf("empty response not flagged; system block = %q", sys)
	}
}

// TestTranscriptCleanTurnNoNote verifies a normal turn with content does NOT add
// a spurious error/empty system note.
func TestTranscriptCleanTurnNoNote(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})

	m = apply(t, m, turnEndMsg{msg: agentcore.AssistantMessage{
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent("the answer")},
	}})

	for _, b := range m.transcript.blocks {
		if b.role == roleSystem {
			t.Errorf("clean turn should add no system note, got %q", b.text)
		}
	}
}

// TestTranscriptAutoStick verifies the stick-to-bottom rule: while the viewport
// is at the bottom, new content keeps it pinned there; once the user scrolls up,
// streamed content no longer forces a jump to the bottom — but submitting a new
// turn (addUser) re-arms follow and snaps back to the newest output.
func TestTranscriptAutoStick(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(20, 3) // 3 visible rows

	for i := 0; i < 6; i++ {
		tr.addUser("line")
	}
	if !tr.vp.AtBottom() {
		t.Fatal("transcript should stick to the bottom while at the bottom")
	}

	// More content while pinned keeps it pinned.
	tr.addUser("more")
	if !tr.vp.AtBottom() {
		t.Fatal("new content should keep a bottom-pinned transcript at the bottom")
	}

	// Simulate a user scroll-up through the viewport's key handling.
	tr.update(tea.KeyPressMsg{Code: tea.KeyUp})
	if tr.vp.AtBottom() {
		t.Fatal("scrolling up should move the viewport off the bottom")
	}

	// Streamed content arriving while scrolled up must NOT yank the view back to
	// the bottom — the user is reading history.
	tr.appendDelta("streamed while reading history\nsecond line\nthird line")
	if tr.vp.AtBottom() {
		t.Error("auto-stick should stay paused after the user scrolls up")
	}

	// Submitting a new turn is an explicit action: it re-arms follow and snaps
	// back to the newest output so the reply is never left off-screen.
	tr.addUser("a brand new prompt")
	if !tr.vp.AtBottom() {
		t.Error("submitting a new turn should re-arm auto-scroll to the bottom")
	}
}

// TestTranscriptCJKWrap feeds a long CJK line into a narrow transcript and
// asserts every wrapped line fits the width in display columns (not bytes) and
// that no rune was dropped or split.
func TestTranscriptCJKWrap(t *testing.T) {
	const width = 10
	tr := newTranscript(DefaultTheme())
	tr.setSize(width, 20)

	line := strings.Repeat("你好世界", 5) // 20 CJK runes = 40 display columns
	tr.addUser(line)

	content := tr.vp.GetContent()
	lines := strings.Split(content, "\n")
	if len(lines) < 2 {
		t.Fatalf("expected the CJK line to wrap onto multiple rows, got %d line(s)", len(lines))
	}
	for i, ln := range lines {
		if w := ui.Width(ln); w > width {
			t.Errorf("wrapped line %d width = %d columns, want <= %d: %q", i, w, width, stripANSI(ln))
		}
	}
	// No rune was cut or dropped: every source rune survives the wrap.
	if got := strings.Count(stripANSI(content), "你"); got != 5 {
		t.Errorf("counted %d 你 runes after wrap, want 5", got)
	}
}

// TestTranscriptSectionMarkers verifies each block kind gets its own leading
// icon so prompt / reply / recap / finish / compaction / error / session
// sections read as visually distinct paragraphs, mirroring Claude Code.
func TestTranscriptSectionMarkers(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(72, 30)
	tr.addUser("first prompt")
	tr.appendDelta("first answer")
	tr.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("first answer")}})
	tr.addSystem("recap: summary of work")
	tr.addSystem("Finished in 5s · 2 tools · done 4:51 PM")
	tr.addSystem("(context compacted)")
	tr.addSystem("error: boom")
	tr.addSystem("resumed session abc (2 messages)")

	out := stripANSI(tr.renderAll())
	for _, want := range []string{
		"❯ first prompt",
		"● first answer",
		"※ recap: summary of work",
		"✻ Finished in 5s · 2 tools · done 4:51 PM",
		"↻ (context compacted)",
		"✗ error: boom",
		"⟳ resumed session abc (2 messages)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered transcript missing %q:\n%s", want, out)
		}
	}
}

func TestTranscriptThoughtIsCollapsedAndToggleable(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(72, 30)
	tr.addThought("first line of reasoning\nsecond line of reasoning")

	collapsed := stripANSI(tr.renderAll())
	if !strings.Contains(collapsed, "✻ first line of reasoning …") {
		t.Fatalf("collapsed thought missing summary:\n%s", collapsed)
	}
	if strings.Contains(collapsed, "second line of reasoning") {
		t.Fatalf("collapsed thought should hide continuation:\n%s", collapsed)
	}

	if !tr.toggleCollapsibles() {
		t.Fatal("toggleCollapsibles should toggle a thought block")
	}
	expanded := stripANSI(tr.renderAll())
	if !strings.Contains(expanded, "✻ first line of reasoning") ||
		!strings.Contains(expanded, "second line of reasoning") {
		t.Fatalf("expanded thought missing full text:\n%s", expanded)
	}
}

func TestTranscriptActivitySummaryAndExpansion(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(96, 40)
	tr.startActivity()
	tr.addToolCard(&toolCard{
		name:     "bash",
		input:    map[string]any{"command": "pwd"},
		response: []respNode{{text: "first"}, {text: "second"}},
		state:    cardSuccess,
	})
	tr.addToolCard(&toolCard{
		name:     "bash",
		input:    map[string]any{"command": "ls"},
		response: []respNode{{text: "third"}},
		state:    cardSuccess,
	})
	tr.finalizeActivity(2*time.Second, "inspect the response\nchoose the next step")

	initial := stripANSI(tr.renderAll())
	for _, want := range []string{
		"Thought for 2s, ran 2 shell commands",
		"inspect the response",
		"choose the next step",
		"bash(pwd)",
		"bash(ls)",
	} {
		if !strings.Contains(initial, want) {
			t.Fatalf("activity should start expanded and include %q:\n%s", want, initial)
		}
	}
	if strings.Contains(initial, "ctrl+o") {
		t.Fatalf("collapsed cards should not carry a Ctrl+O hint row:\n%s", initial)
	}
	for _, hidden := range []string{"first", "second", "third"} {
		if strings.Contains(initial, "  ⎿ "+hidden) {
			t.Fatalf("cards should start collapsed, found output %q:\n%s", hidden, initial)
		}
	}

	// Streaming response text keeps the activity group expanded by default.
	tr.appendDelta("answer")
	afterDelta := stripANSI(tr.renderAll())
	for _, want := range []string{
		"Thought for 2s, ran 2 shell commands",
		"inspect the response",
		"bash(pwd)",
		"● answer",
	} {
		if !strings.Contains(afterDelta, want) {
			t.Fatalf("activity should stay expanded after streaming, missing %q:\n%s", want, afterDelta)
		}
	}

	if !tr.toggleCollapsibles() {
		t.Fatal("toggleCollapsibles should expand the collapsed tool cards")
	}
	expanded := stripANSI(tr.renderAll())
	for _, want := range []string{"  ⎿ first", "    second", "  ⎿ third"} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("expanded tool output missing %q:\n%s", want, expanded)
		}
	}
	if strings.Contains(expanded, "ctrl+o to expand") {
		t.Fatalf("expanded transcript should not show the collapsed hint:\n%s", expanded)
	}

	if !tr.toggleCollapsibles() {
		t.Fatal("second toggleCollapsibles should collapse the tool outputs")
	}
	collapsed := stripANSI(tr.renderAll())
	for _, want := range []string{
		"Thought for 2s, ran 2 shell commands",
		"inspect the response",
		"bash(pwd)",
		"bash(ls)",
	} {
		if !strings.Contains(collapsed, want) {
			t.Fatalf("collapsed transcript should keep the group and headers, missing %q:\n%s", want, collapsed)
		}
	}
	if strings.Contains(collapsed, "ctrl+o") {
		t.Fatalf("collapsed transcript should not carry a Ctrl+O hint row:\n%s", collapsed)
	}
	for _, hidden := range []string{"  ⎿ first", "    second", "  ⎿ third"} {
		if strings.Contains(collapsed, hidden) {
			t.Fatalf("collapsed cards should hide output %q:\n%s", hidden, collapsed)
		}
	}
}

func TestTranscriptFinalizeTurnWithTextKeepsActivitiesExpanded(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(96, 40)

	tr.startActivity()
	tr.addToolCard(&toolCard{name: "bash", response: []respNode{{text: "first detail"}}, state: cardSuccess})
	tr.finalizeActivity(time.Second, "first thought")
	tr.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewTextContent("intermediate answer"),
	}})

	tr.startActivity()
	tr.addToolCard(&toolCard{name: "read_file", response: []respNode{{text: "second detail"}}, state: cardSuccess})
	tr.finalizeActivity(time.Second, "second thought")
	tr.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewTextContent("final answer"),
	}})

	out := stripANSI(tr.renderAll())
	for _, want := range []string{
		"Thought for 1s, ran 1 shell command",
		"Thought for 1s, ran 1 tool",
		"first thought",
		"second thought",
		"intermediate answer",
		"final answer",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered transcript missing %q:\n%s", want, out)
		}
	}
	for _, hidden := range []string{"first detail", "second detail"} {
		if strings.Contains(out, hidden) {
			t.Fatalf("collapsed tool cards should hide %q:\n%s", hidden, out)
		}
	}
	if !tr.toggleCollapsibles() {
		t.Fatal("toggleCollapsibles should expand the collapsed tool cards")
	}
	if expanded := stripANSI(tr.renderAll()); !strings.Contains(expanded, "first detail") || !strings.Contains(expanded, "second detail") {
		t.Fatalf("expanded transcript should reveal tool output:\n%s", expanded)
	}
}

// TestTranscriptToolOutputsCollapseUntilExpanded verifies tool cards keep their
// output hidden behind a one-line Ctrl+O hint inside an expanded activity and
// reveal their capped output once toggleCollapsibles expands the transcript.
func TestTranscriptToolOutputsCollapseUntilExpanded(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(120, 80)
	tr.startActivity()
	for _, prefix := range []string{"one", "two"} {
		var b strings.Builder
		for i := 0; i < 13; i++ {
			fmt.Fprintf(&b, "%s-line-%02d\n", prefix, i)
		}
		tr.addToolCard(&toolCard{
			name:     "bash",
			input:    map[string]any{"command": prefix},
			response: parseToolResult(b.String()),
			state:    cardSuccess,
		})
	}
	tr.finalizeActivity(time.Second, "check both tools")

	collapsed := stripANSI(tr.renderAll())
	for _, prefix := range []string{"one", "two"} {
		if !strings.Contains(collapsed, "bash("+prefix+")") {
			t.Errorf("expanded activity should show the %q tool header\n%s", prefix, collapsed)
		}
		if strings.Contains(collapsed, prefix+"-line-") {
			t.Errorf("collapsed tool card should hide %q output\n%s", prefix, collapsed)
		}
	}
	if strings.Contains(collapsed, "ctrl+o") {
		t.Errorf("collapsed tool cards should not show a hint row:\n%s", collapsed)
	}

	if !tr.toggleCollapsibles() {
		t.Fatal("toggleCollapsibles should expand every collapsed tool card")
	}
	expanded := stripANSI(tr.renderAll())
	for _, prefix := range []string{"one", "two"} {
		for i := 0; i < maxToolOutputLines-1; i++ {
			want := fmt.Sprintf("%s-line-%02d", prefix, i)
			if !strings.Contains(expanded, want) {
				t.Errorf("expanded transcript missing %q:\n%s", want, expanded)
			}
		}
		hidden := fmt.Sprintf("%s-line-%02d", prefix, maxToolOutputLines-1)
		if strings.Contains(expanded, hidden) {
			t.Errorf("expanded transcript should hide %q past the cap:\n%s", hidden, expanded)
		}
	}
	if got := strings.Count(expanded, "\n    …"); got != 2 {
		t.Errorf("each expanded tool should have its own ellipsis row, got %d:\n%s", got, expanded)
	}
	if strings.Contains(expanded, "ctrl+o to expand") {
		t.Errorf("expanded transcript should not show the collapsed hint:\n%s", expanded)
	}

	if !tr.toggleCollapsibles() {
		t.Fatal("second toggleCollapsibles should collapse the tool outputs")
	}
	reCollapsed := stripANSI(tr.renderAll())
	for _, want := range []string{"bash(one)", "bash(two)"} {
		if !strings.Contains(reCollapsed, want) {
			t.Errorf("collapsed transcript should keep tool headers, missing %q:\n%s", want, reCollapsed)
		}
	}
	if strings.Contains(reCollapsed, "ctrl+o") {
		t.Errorf("re-collapsed transcript should not show a hint row:\n%s", reCollapsed)
	}
	if strings.Contains(reCollapsed, "one-line-") || strings.Contains(reCollapsed, "two-line-") {
		t.Errorf("second toggle should hide tool outputs:\n%s", reCollapsed)
	}
	if !strings.Contains(reCollapsed, "Thought for 1s, ran 2 shell commands") {
		t.Errorf("collapsed transcript missing activity summary:\n%s", reCollapsed)
	}
}

func TestTranscriptActivityToolOutputCanExpand(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(120, 80)
	tr.startActivity()
	var b strings.Builder
	for i := 0; i < maxToolOutputLines+5; i++ {
		fmt.Fprintf(&b, "line-%02d\n", i)
	}
	card := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "long-output"},
		response: parseToolResult(b.String()),
		state:    cardSuccess,
	}
	tr.addToolCard(card)
	tr.finalizeActivity(time.Second, "inspect output")

	if strings.Contains(stripANSI(tr.renderAll()), "line-00") {
		t.Fatal("tool output should start hidden behind the Ctrl+O hint")
	}
	if !tr.toggleCollapsibles() || !card.expanded {
		t.Fatal("Ctrl+O should expand nested tool cards")
	}
	expanded := stripANSI(tr.renderAll())
	if !strings.Contains(expanded, "line-08") || strings.Contains(expanded, "line-09") {
		t.Fatalf("expanded nested tool card should cap output at %d lines:\n%s", maxToolOutputLines, expanded)
	}

	card.expanded = false
	tr.reflow()
	rows := strings.Split(stripANSI(tr.renderAll()), "\n")
	toolRow := -1
	for i, row := range rows {
		if strings.Contains(row, "bash(long-output)") {
			toolRow = i
			break
		}
	}
	if toolRow < 0 || !tr.toggleAtRow(toolRow) || !card.expanded {
		t.Fatalf("clicking nested tool header should expand it; row=%d", toolRow)
	}
}

func TestTranscriptCtrlOExpandsEveryActivitySummary(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(96, 40)

	tr.startActivity()
	tr.addToolCard(&toolCard{name: "bash", response: []respNode{{text: "first summary detail"}}, state: cardSuccess})
	tr.finalizeActivity(time.Second, "first thought")
	tr.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewTextContent("middle"),
	}})

	tr.startActivity()
	tr.addToolCard(&toolCard{name: "read_file", response: []respNode{{text: "second summary detail"}}, state: cardSuccess})
	tr.finalizeActivity(time.Second, "second thought")
	tr.finalizeTurn(agentcore.AssistantMessage{})
	tr.appendDelta("answer")

	if !tr.toggleCollapsibles() {
		t.Fatal("toggleCollapsibles should toggle all activity summaries")
	}
	expanded := stripANSI(tr.renderAll())
	for _, want := range []string{"first summary detail", "first thought", "second summary detail", "second thought"} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("expanded transcript missing %q:\n%s", want, expanded)
		}
	}
}

func TestTranscriptCtrlOScopesToLatestPrompt(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(96, 40)

	tr.addUser("first")
	tr.startActivity()
	tr.addToolCard(&toolCard{
		name:     "bash",
		input:    map[string]any{"command": "first-cmd"},
		response: parseToolResult("first detail"),
		state:    cardSuccess,
	})
	tr.finalizeActivity(time.Second, "first thought")
	tr.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewTextContent("first answer"),
	}})

	tr.addUser("second")
	tr.startActivity()
	tr.addToolCard(&toolCard{
		name:     "bash",
		input:    map[string]any{"command": "second-cmd"},
		response: parseToolResult("second detail"),
		state:    cardSuccess,
	})
	tr.finalizeActivity(time.Second, "second thought")
	tr.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewTextContent("second answer"),
	}})

	if !tr.toggleCollapsibles() {
		t.Fatal("toggleCollapsibles should expand the latest prompt")
	}
	expanded := stripANSI(tr.renderAll())
	for _, want := range []string{"second thought", "second-cmd", "second detail"} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("expanded latest prompt missing %q:\n%s", want, expanded)
		}
	}
	// Earlier prompt groups stay expanded by default, but Ctrl+O must not
	// expand their collapsed tool cards.
	if !strings.Contains(expanded, "first thought") || !strings.Contains(expanded, "first-cmd") {
		t.Fatalf("earlier prompt group header should remain visible:\n%s", expanded)
	}
	if strings.Contains(expanded, "first detail") {
		t.Fatalf("earlier prompt tool output should stay collapsed:\n%s", expanded)
	}

	if !tr.toggleCollapsibles() {
		t.Fatal("second toggleCollapsibles should collapse the latest prompt's tool output")
	}
	reCollapsed := stripANSI(tr.renderAll())
	if strings.Contains(reCollapsed, "second detail") {
		t.Fatalf("latest prompt tool output should collapse again:\n%s", reCollapsed)
	}
	for _, want := range []string{"second thought", "second-cmd"} {
		if !strings.Contains(reCollapsed, want) {
			t.Fatalf("latest prompt group should stay expanded, missing %q:\n%s", want, reCollapsed)
		}
	}
	if !strings.Contains(reCollapsed, "first thought") {
		t.Fatalf("earlier prompt should be untouched by collapsing the latest prompt:\n%s", reCollapsed)
	}

	// A new prompt starting to stream must not re-collapse an earlier prompt
	// the user explicitly expanded.
	if !tr.toggleCollapsibles() {
		t.Fatal("toggleCollapsibles should expand the latest prompt again")
	}
	tr.addUser("third")
	tr.appendDelta("streaming")
	stillExpanded := stripANSI(tr.renderAll())
	if !strings.Contains(stillExpanded, "second detail") {
		t.Fatalf("streaming a new prompt should leave earlier expanded output alone:\n%s", stillExpanded)
	}
}

// TestTranscriptSteerKeepsCtrlOScope verifies a /steer message added mid-run
// does not split the prompt scope: the activity before the steer echo stays
// expanded by default and Ctrl+O reaches its collapsed tool card.
func TestTranscriptSteerKeepsCtrlOScope(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(96, 40)
	tr.addUser("run tests")
	tr.startActivity()
	tr.addToolCard(&toolCard{
		name:     "bash",
		input:    map[string]any{"command": "ls"},
		response: parseToolResult("hidden detail"),
		state:    cardSuccess,
	})
	tr.addUserMidRun("/steer tighten the loop")
	tr.appendDelta("answer")

	out := stripANSI(tr.renderAll())
	if !strings.Contains(out, "ran 1 shell command") || !strings.Contains(out, "bash(ls)") {
		t.Fatalf("activity group should stay expanded after steer:\n%s", out)
	}
	if strings.Contains(out, "hidden detail") {
		t.Fatalf("tool card output should stay collapsed by default:\n%s", out)
	}
	if !tr.toggleCollapsibles() {
		t.Fatal("Ctrl+O should expand the run that the /steer message was part of")
	}
	if expanded := stripANSI(tr.renderAll()); !strings.Contains(expanded, "hidden detail") {
		t.Fatalf("Ctrl+O should reach the activity preceding the /steer echo:\n%s", expanded)
	}
}

// TestTranscriptConsecutiveToolTurnsMergeIntoOneActivity verifies that multiple
// tool-calling turns with no visible assistant text in between share one
// activity group, producing a single "ran 2 shell commands" summary instead of
// one summary line per turn.
func TestTranscriptConsecutiveToolTurnsMergeIntoOneActivity(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(96, 40)
	tr.addUser("weather")

	for i, cmd := range []string{"curl one", "curl two"} {
		tr.startActivity()
		tr.addToolCard(&toolCard{
			id:       fmt.Sprintf("c%d", i),
			name:     "bash",
			input:    map[string]any{"command": cmd},
			response: parseToolResult(cmd + " output"),
			state:    cardSuccess,
		})
		tr.finalizeActivity(time.Second, "")
		tr.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.NewToolCallContent(fmt.Sprintf("c%d", i), "bash", []byte(`{}`)),
		}})
	}

	// Final turn: the model streams the visible answer and closes the group.
	tr.startActivity()
	tr.finalizeActivity(time.Second, "")
	tr.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewTextContent("final weather answer"),
	}})

	out := stripANSI(tr.renderAll())
	if got := strings.Count(out, "✻ ran 2 shell commands"); got != 1 {
		t.Fatalf("got %d merged activity summaries, want 1:\n%s", got, out)
	}
	if strings.Contains(out, "ran 1 shell command") {
		t.Fatalf("unexpected per-turn summary:\n%s", out)
	}
	if !strings.Contains(out, "final weather answer") {
		t.Fatalf("final answer missing:\n%s", out)
	}
	if got := len(tr.blocks); got != 3 {
		t.Fatalf("blocks = %d, want user + activity + answer:\n%+v", got, tr.blocks)
	}
	if tr.blocks[1].role != roleActivity || len(tr.blocks[1].activity.tools) != 2 {
		t.Fatalf("expected one merged activity with 2 tools, got %+v", tr.blocks[1].activity)
	}
}

// TestTranscriptNewToolCardsInheritCtrlOMode verifies that while a prompt is
// still running, tool cards added after Ctrl+O follow the current expand or
// collapse preference; a new prompt and reset() both reset it to collapsed.
func TestTranscriptNewToolCardsInheritCtrlOMode(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(96, 40)
	tr.addUser("run checks")
	tr.startActivity()

	first := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "one"},
		response: parseToolResult("first output"),
		state:    cardSuccess,
	}
	tr.addToolCard(first)
	if !tr.toggleCollapsibles() {
		t.Fatal("Ctrl+O should expand the first card")
	}
	if !first.expanded {
		t.Fatal("first card should be expanded after Ctrl+O")
	}

	second := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "two"},
		response: parseToolResult("second output"),
		state:    cardSuccess,
	}
	tr.addToolCard(second)
	if !second.expanded {
		t.Fatal("new tool card added while expanded should inherit expanded state")
	}
	if out := stripANSI(tr.renderAll()); !strings.Contains(out, "second output") {
		t.Fatalf("new expanded card should show its output:\n%s", out)
	}

	if !tr.toggleCollapsibles() {
		t.Fatal("Ctrl+O should collapse the prompt's cards")
	}
	third := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "three"},
		response: parseToolResult("third output"),
		state:    cardSuccess,
	}
	tr.addToolCard(third)
	if third.expanded {
		t.Fatal("new tool card added while collapsed should inherit collapsed state")
	}
	if out := stripANSI(tr.renderAll()); strings.Contains(out, "third output") {
		t.Fatalf("new collapsed card should hide its output:\n%s", out)
	}

	// A new prompt resets the preference to collapsed.
	tr.addUser("next prompt")
	next := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "four"},
		response: parseToolResult("fourth output"),
		state:    cardSuccess,
	}
	tr.addToolCard(next)
	if next.expanded {
		t.Fatal("a new prompt should not inherit the previous prompt's expanded state")
	}

	// Expand again, then verify reset() clears cardsExpanded too.
	if !tr.toggleCollapsibles() {
		t.Fatal("Ctrl+O should expand the current prompt's card")
	}
	tr.reset()
	afterReset := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "five"},
		response: parseToolResult("fifth output"),
		state:    cardSuccess,
	}
	tr.addToolCard(afterReset)
	if afterReset.expanded {
		t.Fatal("reset() should clear cardsExpanded so new cards start collapsed")
	}
}

// TestTranscriptCtrlOFallbackDoesNotChangeCurrentPromptMode verifies that when
// Ctrl+O falls back to an earlier prompt (because the new prompt has no
// collapsible content yet), the new prompt still creates its tool cards
// collapsed. It also verifies toggling an earlier prompt's activity or tool
// block via toggleBlock does not mutate cardsExpanded for the current prompt.
func TestTranscriptCtrlOFallbackDoesNotChangeCurrentPromptMode(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(96, 40)
	tr.addUser("first")
	tr.startActivity()
	tr.addToolCard(&toolCard{
		name:     "bash",
		input:    map[string]any{"command": "one"},
		response: parseToolResult("first output"),
		state:    cardSuccess,
	})
	tr.closeActivity()
	tr.addToolCard(&toolCard{
		name:     "read",
		input:    map[string]any{"path": "a.go"},
		response: parseToolResult("standalone output"),
		state:    cardSuccess,
	})

	tr.addUser("second")
	if !tr.toggleCollapsibles() {
		t.Fatal("Ctrl+O should fall back to the previous prompt")
	}
	card := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "two"},
		response: parseToolResult("second output"),
		state:    cardSuccess,
	}
	tr.addToolCard(card)
	if card.expanded {
		t.Fatal("fallback toggle on an earlier prompt must not expand new cards of the current prompt")
	}

	// Toggling the earlier prompt's activity (index 1) or standalone tool (index 2)
	// must not change cardsExpanded for the current prompt.
	if !tr.toggleBlock(1) {
		t.Fatal("expected earlier activity block to toggle")
	}
	if !tr.toggleBlock(2) {
		t.Fatal("expected earlier standalone tool block to toggle")
	}
	tr.addUser("third")
	if !tr.toggleBlock(1) {
		t.Fatal("expected earlier activity block to toggle back to expanded")
	}
	if !tr.toggleBlock(2) {
		t.Fatal("expected earlier standalone tool block to toggle back to expanded")
	}
	thirdCard := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "three"},
		response: parseToolResult("third output"),
		state:    cardSuccess,
	}
	tr.addToolCard(thirdCard)
	if thirdCard.expanded {
		t.Fatal("toggling an earlier prompt block must not change current prompt cardsExpanded")
	}
}

func TestMouseClickTogglesIndividualActivitySummary(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 100, Height: 30})
	m.transcript.startActivity()
	m.transcript.addToolCard(&toolCard{
		name:     "bash",
		response: []respNode{{text: "first detail"}},
		state:    cardSuccess,
	})
	m.transcript.finalizeActivity(time.Second, "first thought")
	m.transcript.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewTextContent("middle"),
	}})
	m.transcript.startActivity()
	m.transcript.addToolCard(&toolCard{
		name:     "bash",
		response: []respNode{{text: "second detail"}},
		state:    cardSuccess,
	})
	m.transcript.finalizeActivity(time.Second, "second thought")
	m.transcript.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewTextContent("done"),
	}})
	m.relayout()

	rows := strings.Split(stripANSI(m.renderContent()), "\n")
	firstSummary := -1
	for i, row := range rows {
		if strings.Contains(row, "Thought for 1s, ran 1 shell command") {
			firstSummary = i
			break
		}
	}
	if firstSummary < 0 {
		t.Fatalf("first activity summary not visible:\n%s", strings.Join(rows, "\n"))
	}

	m = apply(t, m, tea.MouseClickMsg{Button: tea.MouseLeft, X: 3, Y: firstSummary})
	m = apply(t, m, tea.MouseReleaseMsg{Button: tea.MouseLeft, X: 3, Y: firstSummary})
	if !m.transcript.blocks[0].activity.tools[0].expanded {
		t.Fatal("clicking the first summary should expand its tool output")
	}
	if m.transcript.blocks[2].activity.tools[0].expanded {
		t.Fatal("clicking the first summary should not expand the second activity's tool output")
	}

	m = apply(t, m, tea.MouseClickMsg{Button: tea.MouseLeft, X: 3, Y: firstSummary})
	m = apply(t, m, tea.MouseReleaseMsg{Button: tea.MouseLeft, X: 3, Y: firstSummary})
	if m.transcript.blocks[0].activity.tools[0].expanded {
		t.Fatal("second click should collapse the first activity's tool output")
	}
}

func TestTranscriptFinalizesThoughtBeforeAnswer(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(72, 30)
	tr.finalizeTurn(agentcore.AssistantMessage{Content: agentcore.ContentList{
		agentcore.NewThinkingContent("inspect the response"),
		agentcore.NewTextContent("final answer"),
	}})

	if len(tr.blocks) != 2 {
		t.Fatalf("block count = %d, want thought and answer", len(tr.blocks))
	}
	if tr.blocks[0].role != roleThought || tr.blocks[0].text != "inspect the response" {
		t.Errorf("thought block = %+v", tr.blocks[0])
	}
	if tr.blocks[1].role != roleAssistant || tr.blocks[1].text != "final answer" {
		t.Errorf("answer block = %+v", tr.blocks[1])
	}
}

// TestTranscriptMarkedBlocksHangingIndent verifies that body text wraps to the
// space left after the marker gutter and continuation lines align under it.
func TestTranscriptMarkedBlocksHangingIndent(t *testing.T) {
	const width = 24
	tr := newTranscript(DefaultTheme())
	tr.setSize(width, 20)
	tr.addUser("this prompt is long enough to wrap onto another line")
	tr.addSystem("recap: this recap is long enough to wrap onto another line too")

	lines := strings.Split(stripANSI(tr.renderAll()), "\n")
	for _, ln := range lines {
		if w := ui.Width(ln); w > width {
			t.Errorf("line width %d > %d: %q", w, width, ln)
		}
	}
	if !strings.HasPrefix(lines[0], "❯ ") {
		t.Fatalf("first line = %q, want ❯ gutter", lines[0])
	}
	if len(lines) < 2 || !strings.HasPrefix(lines[1], "  ") || strings.HasPrefix(lines[1], "   ") {
		t.Errorf("wrapped user continuation line = %q, want two-space indent", lines[1])
	}
	foundRecap := false
	for i, ln := range lines {
		if strings.HasPrefix(ln, "※ ") {
			foundRecap = true
			if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "  ") || strings.HasPrefix(lines[i+1], "   ") {
				t.Errorf("wrapped recap continuation line = %q, want two-space indent", lines[i+1])
			}
			break
		}
	}
	if !foundRecap {
		t.Errorf("recap marker missing from render:\n%s", strings.Join(lines, "\n"))
	}
}

// TestTranscriptScrollbar verifies the scrollbar policy: the gutter is hidden
// while the content fits (nothing to scroll) and appears only once the content
// overflows. When overflowing, a rounded pill thumb (body "█" with half-block
// caps "▄"/"▀") sits alongside the thin groove "│".
func TestTranscriptScrollbar(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(20, 4) // 4 visible rows

	// Two short lines fit in 4 rows: no scrollbar at all — no thumb, no groove.
	tr.addUser("one")
	tr.addUser("two")
	if tr.overflowing() {
		t.Fatal("transcript should not overflow while content fits")
	}
	fit := stripANSI(tr.view())
	if strings.ContainsAny(fit, "█▄▀│") {
		t.Errorf("expected no scrollbar glyphs while content fits; got:\n%q", fit)
	}

	// Enough lines to exceed 4 rows: now it overflows, thumb shrinks and the
	// groove appears.
	for i := 0; i < 10; i++ {
		tr.addUser("line")
	}
	if !tr.overflowing() {
		t.Fatal("transcript should overflow once content exceeds the viewport")
	}
	view := stripANSI(tr.view())
	if !strings.Contains(view, "▄") || !strings.Contains(view, "▀") {
		t.Errorf("expected a rounded pill thumb (▄ top, ▀ bottom) while overflowing; got:\n%q", view)
	}
	if !strings.Contains(view, "│") {
		t.Errorf("expected a groove │ while overflowing; got:\n%q", view)
	}
	if strings.Contains(view, "░") {
		t.Errorf("scrollbar no longer uses the shaded track ░; got:\n%q", view)
	}
}

// TestTranscriptScrollToRow checks the click/drag mapping: pressing the top of
// the gutter scrolls to the top, the bottom scrolls to the bottom, and it is a
// no-op when the content fits.
func TestTranscriptScrollToRow(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(20, 4)

	// Content fits: dragging must not move a non-scrollable viewport.
	tr.addUser("only line")
	tr.scrollToRow(3)
	if tr.vp.YOffset() != 0 {
		t.Errorf("scrollToRow on non-overflowing viewport moved offset to %d, want 0", tr.vp.YOffset())
	}

	for i := 0; i < 20; i++ {
		tr.addUser("line")
	}
	if !tr.overflowing() {
		t.Fatal("expected overflow after filling the transcript")
	}

	tr.scrollToRow(0)
	if !tr.vp.AtTop() {
		t.Errorf("dragging to row 0 should scroll to the top; YOffset=%d", tr.vp.YOffset())
	}

	tr.scrollToRow(tr.viewportHeight() - 1)
	if !tr.vp.AtBottom() {
		t.Errorf("dragging to the last row should scroll to the bottom; YOffset=%d", tr.vp.YOffset())
	}
}

// TestModelScrollbarDrag drives the model with mouse press/motion/release on the
// scrollbar column and asserts the drag state toggles and the viewport scrolls.
func TestModelScrollbarDrag(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 30, Height: 8})
	for i := 0; i < 40; i++ {
		m.transcript.addUser("line")
	}
	if !m.transcript.overflowing() {
		t.Fatal("expected the transcript to overflow")
	}

	col := m.width - 1
	// Press at the top of the gutter: drag begins and the view jumps to the top.
	m = apply(t, m, tea.MouseClickMsg{X: col, Y: 0, Button: tea.MouseLeft})
	if !m.draggingScrollbar {
		t.Fatal("left press on the scrollbar column should start dragging")
	}
	if !m.transcript.vp.AtTop() {
		t.Errorf("press at row 0 should scroll to top; YOffset=%d", m.transcript.vp.YOffset())
	}

	// Motion to the bottom row while held drags the thumb down.
	m = apply(t, m, tea.MouseMotionMsg{X: col, Y: m.transcript.viewportHeight() - 1, Button: tea.MouseLeft})
	if !m.transcript.vp.AtBottom() {
		t.Errorf("motion to the last row while dragging should scroll to bottom; YOffset=%d", m.transcript.vp.YOffset())
	}

	// Release ends the drag.
	m = apply(t, m, tea.MouseReleaseMsg{X: col, Y: 3, Button: tea.MouseLeft})
	if m.draggingScrollbar {
		t.Error("release should end the scrollbar drag")
	}

	// A press away from the gutter column must not start a drag.
	m = apply(t, m, tea.MouseClickMsg{X: 0, Y: 0, Button: tea.MouseLeft})
	if m.draggingScrollbar {
		t.Error("press off the scrollbar column should not start dragging")
	}
}

// TestTranscriptActivityPartsSeparatedByBlankLines verifies expanded activity
// sections (summary, thought, tool cards) read as separate paragraphs with a
// blank line between them, rather than butting up against each other.
func TestTranscriptActivityPartsSeparatedByBlankLines(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 40)
	tr.startActivity()
	tr.addToolCard(&toolCard{name: "bash", input: map[string]any{"command": "pwd"}, response: []respNode{{text: "/tmp"}}, state: cardSuccess})
	tr.addToolCard(&toolCard{name: "bash", input: map[string]any{"command": "ls"}, response: []respNode{{text: "a.go"}}, state: cardSuccess})
	tr.finalizeActivity(2*time.Second, "inspect the response")

	lines := strings.Split(stripANSI(tr.renderAll()), "\n")
	find := func(sub string) int {
		for i, line := range lines {
			if strings.Contains(line, sub) {
				return i
			}
		}
		t.Fatalf("rendered transcript missing %q:\n%s", sub, strings.Join(lines, "\n"))
		return -1
	}
	summary := find("Thought for 2s")
	thought := find("inspect the response")
	first := find("bash(pwd)")
	second := find("bash(ls)")
	for _, pos := range []int{thought, first, second} {
		if pos == 0 || strings.TrimSpace(lines[pos-1]) != "" {
			t.Errorf("expected a blank line before line %d (%q):\n%s", pos, lines[pos], strings.Join(lines, "\n"))
		}
	}
	if !(summary < thought && thought < first && first < second) {
		t.Errorf("unexpected ordering summary=%d thought=%d first=%d second=%d", summary, thought, first, second)
	}
}

// TestTranscriptSpillKeepsEveryCardVisible is the regression guard for a
// height-bounded live region silently dropping the top of a tall activity group:
// with a dozen finished bash cards, expanding them (Ctrl+O) made the per-card
// output grow until the frame could only show the last few cards, so the group
// appeared to shrink from thirteen cards to three. Spilling the finished prefix
// into scrollback must keep every card reachable.
func TestTranscriptSpillKeepsEveryCardVisible(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(100, 45)
	tr.startActivity()
	// 13 finished bash cards, each with 12 rows of output (wider than the live
	// budget on its own) so an expanded group cannot possibly fit the frame.
	for i := 0; i < 13; i++ {
		rows := make([]respNode, 0, 12)
		for j := 0; j < 12; j++ {
			rows = append(rows, respNode{text: fmt.Sprintf("cmd-%02d row%02d", i, j)})
		}
		tr.addToolCard(&toolCard{
			id:       fmt.Sprintf("c%d", i),
			name:     "bash",
			input:    map[string]any{"command": fmt.Sprintf("cmd-%02d", i)},
			response: rows,
			state:    cardSuccess,
		})
	}
	tr.finalizeActivity(2*time.Second, "inspect the build output")

	const budget = 20
	if got := countRows(tr.liveContent()); got <= budget {
		t.Fatalf("collapsed group is %d rows, want it to overflow the %d-row budget", got, budget)
	}
	// Collapsed: the spilled prefix plus the live remainder must still show every
	// card, and nothing may be left behind the row cap.
	var printed []string
	for i := 0; i < 32; i++ {
		chunk := tr.spillLiveOverflow(budget)
		if chunk == "" {
			break
		}
		printed = append(printed, chunk)
	}
	if rows := countRows(tr.liveContent()); rows > budget {
		t.Fatalf("live region still overflows after spilling: %d rows > %d budget", rows, budget)
	}
	if got, want := countRows(tr.liveView(budget)), countRows(tr.liveContent()); got != want {
		t.Fatalf("liveView clipped the remainder: %d rows shown of %d", got, want)
	}
	visible := stripANSI(strings.Join(printed, "\n") + "\n" + tr.liveView(budget))
	for i := 0; i < 13; i++ {
		if !strings.Contains(visible, fmt.Sprintf("cmd-%02d", i)) {
			t.Errorf("collapsed card cmd-%02d missing from the visible output", i)
		}
	}

	// Now expand every card: the group gets far taller than the frame, so the
	// finished prefix has to be printed rather than clipped, and every card must
	// still be visible with its output.
	if !tr.toggleCollapsibles() {
		t.Fatal("toggleCollapsibles() = false, want the group's cards expanded")
	}
	printed = nil
	for i := 0; i < 32; i++ {
		chunk := tr.spillLiveOverflow(budget)
		if chunk == "" {
			break
		}
		printed = append(printed, chunk)
	}
	if rows := countRows(tr.liveContent()); rows > budget {
		t.Fatalf("expanded live region still overflows: %d rows > %d budget", rows, budget)
	}
	visible = stripANSI(strings.Join(printed, "\n") + "\n" + tr.liveView(budget))
	for i := 0; i < 13; i++ {
		if !strings.Contains(visible, fmt.Sprintf("cmd-%02d", i)) {
			t.Errorf("expanded card cmd-%02d missing from the visible output", i)
		}
		// row08 is the last row inside the card's own maxToolOutputLines cap, so
		// finding it proves the body reached scrollback instead of being clipped
		// away by the live-frame row budget.
		if !strings.Contains(visible, fmt.Sprintf("cmd-%02d row08", i)) {
			t.Errorf("expanded card cmd-%02d lost its output rows", i)
		}
	}
}

// TestTranscriptSpillDoesNotRepeatPrintedContent guards the scrollback
// bookkeeping: a group that spilled its head while live must not re-print that
// head or its already-printed cards when it finally closes, a still-running
// card stops the spill prefix, and a thought arriving after the freeze is still
// emitted once.
func TestTranscriptSpillDoesNotRepeatPrintedContent(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(100, 45)
	tr.startActivity()
	for i := 0; i < 6; i++ {
		tr.addToolCard(&toolCard{
			id:       fmt.Sprintf("c%d", i),
			name:     "bash",
			input:    map[string]any{"command": fmt.Sprintf("cmd-%02d", i)},
			response: []respNode{{text: "out1"}, {text: "out2"}, {text: "out3"}, {text: "out4"}},
			state:    cardSuccess,
		})
	}
	tr.finalizeActivity(2*time.Second, "first thought")

	var printed []string
	const budget = 12
	for i := 0; i < 16; i++ {
		chunk := tr.spillLiveOverflow(budget)
		if chunk == "" {
			break
		}
		printed = append(printed, chunk)
	}
	spilled := stripANSI(strings.Join(printed, "\n"))
	if strings.Contains(spilled, "ran 6 shell commands") {
		t.Fatalf("live spill must not freeze a stale summary line in scrollback:\n%s", spilled)
	}
	if !strings.Contains(spilled, "first thought") {
		t.Errorf("spilled prefix dropped the thought body:\n%s", spilled)
	}
	if !strings.Contains(stripANSI(tr.liveContent()), "ran 6 shell commands") {
		t.Errorf("liveContent should keep the live summary line until close:\n%s", tr.liveContent())
	}

	// A still-running card must stop the prefix and remain in liveContent().
	running := &toolCard{
		id:       "late",
		name:     "bash",
		input:    map[string]any{"command": "cmd-late"},
		response: []respNode{{text: "late output"}},
		state:    cardRunning,
	}
	tr.addToolCard(running)
	if chunk := tr.spillLiveOverflow(budget); strings.Contains(stripANSI(chunk), "cmd-late") {
		t.Errorf("still-running card must not be spilled:\n%s", chunk)
	}
	if !strings.Contains(stripANSI(tr.liveContent()), "cmd-late") {
		t.Errorf("still-running card missing from liveContent:\n%s", tr.liveContent())
	}

	// Finish the late card, append a late thought, and close the group: drain
	// must emit only the late card, late thought, and the single accurate final
	// summary, never repeating the earlier thought or cards.
	running.state = cardSuccess
	tr.finalizeActivity(time.Second, "late thought")
	tr.closeActivity()
	drained := stripANSI(tr.drainCommitted())
	if !strings.Contains(drained, "cmd-late") {
		t.Errorf("drain after a late card missed it:\n%s", drained)
	}
	if !strings.Contains(drained, "late thought") {
		t.Errorf("drain missed thought arriving after live spill:\n%s", drained)
	}
	if strings.Contains(drained, "first thought") {
		t.Errorf("drain re-printed the already-spilled thought:\n%s", drained)
	}
	if !strings.Contains(drained, "Thought for 3s, ran 7 shell commands") {
		t.Errorf("drain missing accurate closing summary:\n%s", drained)
	}
	if strings.Contains(drained, "ran 6 shell commands") {
		t.Errorf("drain emitted stale summary count:\n%s", drained)
	}
	for i := 0; i < 6; i++ {
		if strings.Contains(drained, fmt.Sprintf("cmd-%02d", i)) {
			t.Errorf("drain re-printed card cmd-%02d:\n%s", i, drained)
		}
	}
}

func TestTranscriptSpillEmptyActivityDoesNotFreezeHead(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 20)
	tr.startActivity()
	tr.appendDelta(strings.Repeat("streaming output line\n", 15))

	_ = tr.spillLiveOverflow(5)
	if tr.blocks[0].activity.spilledSummary {
		t.Fatal("empty activity must not freeze spilledSummary during live overflow")
	}

	tr.finalizeActivity(2*time.Second, "deep thought")
	tr.finalizeTurn(agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent("done")},
		StopReason: agentcore.StopReasonEndTurn,
	})
	drained := stripANSI(tr.drainCommitted())
	if !strings.Contains(drained, "Thought for 2s") {
		t.Fatalf("drain lost late thought summary after empty-activity spill:\n%s", drained)
	}
	if !strings.Contains(drained, "deep thought") {
		t.Fatalf("drain lost late thought body after empty-activity spill:\n%s", drained)
	}
}

func TestTranscriptCtrlOBlockedByVisibleActivityThought(t *testing.T) {
	cases := []struct {
		name     string
		addTools func(*transcript)
	}{
		{
			name:     "thought and answer only",
			addTools: func(tr *transcript) {},
		},
		{
			name: "thought and no-output tool",
			addTools: func(tr *transcript) {
				tr.addToolCard(&toolCard{
					name:  "bash",
					input: map[string]any{"command": "true"},
					state: cardSuccess,
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := newTranscript(DefaultTheme())
			tr.setSize(96, 40)
			tr.addUser("earlier prompt")
			tr.startActivity()
			prev := &toolCard{
				name:     "bash",
				input:    map[string]any{"command": "echo old"},
				response: parseToolResult("old output"),
				state:    cardSuccess,
			}
			tr.addToolCard(prev)
			tr.closeActivity()

			tr.addUser("current prompt")
			tr.startActivity()
			tc.addTools(&tr)
			tr.finalizeActivity(time.Second, "current reasoning")
			tr.finalizeTurn(agentcore.AssistantMessage{
				RoleField:  agentcore.RoleAssistant,
				Content:    agentcore.ContentList{agentcore.NewTextContent("answer")},
				StopReason: agentcore.StopReasonEndTurn,
			})

			if tr.toggleCollapsibles() {
				t.Fatal("Ctrl+O must not fall back to earlier prompt when current prompt has visible activity thought")
			}
			if prev.expanded {
				t.Fatal("earlier prompt tool card was unexpectedly expanded")
			}
		})
	}
}

func TestTranscriptToggleActivityRowSyncsCardsExpanded(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(96, 40)

	tr.addUser("first")
	tr.startActivity()
	firstCard := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "one"},
		response: parseToolResult("first output"),
		state:    cardSuccess,
	}
	tr.addToolCard(firstCard)
	tr.finalizeActivity(time.Second, "first thought")
	tr.closeActivity()

	tr.addUser("second")
	tr.startActivity()
	secondCard := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "two"},
		response: parseToolResult("second output"),
		state:    cardSuccess,
	}
	tr.addToolCard(secondCard)
	tr.finalizeActivity(time.Second, "second thought")

	findCardRow := func(idx int, substr string) int {
		rendered := stripANSI(tr.renderActivity(tr.blocks[idx].activity))
		for i, line := range strings.Split(rendered, "\n") {
			if strings.Contains(line, substr) {
				return i
			}
		}
		t.Fatalf("card %q not found in activity %d:\n%s", substr, idx, rendered)
		return -1
	}

	// Clicking a nested card in the current prompt updates cardsExpanded.
	curRow := findCardRow(3, "bash(two)")
	if !tr.toggleActivityRow(3, curRow) {
		t.Fatal("expected current activity nested card click to toggle")
	}
	if !secondCard.expanded || !tr.cardsExpanded {
		t.Fatalf("expected secondCard.expanded=true and cardsExpanded=true, got %v/%v", secondCard.expanded, tr.cardsExpanded)
	}
	thirdCard := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "three"},
		response: parseToolResult("third output"),
		state:    cardSuccess,
	}
	tr.addToolCard(thirdCard)
	if !thirdCard.expanded {
		t.Fatal("new tool card should inherit expanded state after clicking current nested card")
	}

	// Clicking a nested card in an earlier prompt must not change cardsExpanded.
	oldRow := findCardRow(1, "bash(one)")
	if !tr.toggleActivityRow(1, oldRow) {
		t.Fatal("expected historical activity nested card click to toggle")
	}
	if !firstCard.expanded {
		t.Fatal("historical card should toggle open")
	}
	if !tr.cardsExpanded {
		t.Fatal("clicking historical nested card must not flip current cardsExpanded")
	}
	// Now click the historical card closed; current cardsExpanded must stay true.
	if !tr.toggleActivityRow(1, oldRow) {
		t.Fatal("expected historical activity nested card second click to collapse")
	}
	if firstCard.expanded || !tr.cardsExpanded {
		t.Fatalf("expected firstCard collapsed and cardsExpanded=true, got %v/%v", firstCard.expanded, tr.cardsExpanded)
	}
}
