package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
)

// TestModelQuitKeys verifies the exit keys: Ctrl+D quits immediately when
// idle with an empty input buffer, and double Ctrl+C within the confirmation
// window quits cleanly.
func TestModelQuitKeys(t *testing.T) {
	// Ctrl+D on idle empty input quits immediately.
	m := NewModel(Options{})
	got, cmd := m.Update(keyPress("ctrl+d"))
	if cmd == nil {
		t.Fatalf("ctrl+d: expected a quit command, got nil")
	}
	if msg := cmd(); msg != (tea.QuitMsg{}) {
		t.Errorf("ctrl+d: cmd produced %T, want tea.QuitMsg", msg)
	}
	if !got.(Model).quitting {
		t.Errorf("ctrl+d: model should be marked quitting")
	}

	// Ctrl+C requires two presses within the confirmation window.
	now := time.Unix(1000, 0)
	m2 := NewModel(Options{})
	m2.nowFn = func() time.Time { return now }
	next, cmd1 := m2.Update(keyPress("ctrl+c"))
	if next.(Model).quitting {
		t.Fatal("first ctrl+c must not quit")
	}
	if cmd1 == nil {
		t.Fatal("first ctrl+c should schedule expiration tick")
	}
	got2, cmd2 := next.Update(keyPress("ctrl+c"))
	if cmd2 == nil {
		t.Fatal("second ctrl+c within window should return quit command")
	}
	if msg := cmd2(); msg != (tea.QuitMsg{}) {
		t.Errorf("second ctrl+c: cmd produced %T, want tea.QuitMsg", msg)
	}
	if !got2.(Model).quitting {
		t.Errorf("second ctrl+c: model should be marked quitting")
	}
}

// TestModelViewShell verifies the empty shell renders on the alt-screen and,
// once a size is known, occupies the full terminal height (empty transcript rows
// + status bar + input line), with the real status bar (#386) painting its
// fields.
func TestModelViewShell(t *testing.T) {
	m := NewModel(Options{Model: "test-model"})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 60, Height: 10})
	view := next.View()
	if !view.AltScreen {
		t.Error("View should request the alt-screen")
	}
	if got := strings.Count(view.Content, "\n"); got != 9 {
		t.Errorf("newline count = %d, want 9 (10 rows)", got)
	}
	if !strings.Contains(view.Content, "test-model") {
		t.Errorf("status bar model field missing from view: %q", view.Content)
	}
	if !strings.Contains(view.Content, "❯") {
		t.Errorf("composer prompt marker missing from view: %q", view.Content)
	}
}

// TestRunEndAddsFinishedSummary verifies a completed run leaves a small ✻
// footer summarizing elapsed time, tool count, and completion clock — a section
// marker matching Claude Code's completion line. Failed runs keep their error
// footer instead of claiming completion.
func TestRunEndAddsFinishedSummary(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true
	m.spinner.begin(time.Now().Add(-3*time.Second), "")
	m.runTools = 2
	m = apply(t, m, runEndMsg{})

	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "Finished in ") || !strings.Contains(joined, "2 tools") || !strings.Contains(joined, "done ") {
		t.Fatalf("completed run missing summary footer: %q", joined)
	}
	if out := stripANSI(m.transcript.renderAll()); !strings.Contains(out, "✻ Finished in ") {
		t.Errorf("summary footer missing ✻ marker:\n%s", out)
	}

	failed := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	failed.running = true
	failed.spinner.begin(time.Now(), "")
	failed = apply(t, failed, runEndMsg{err: errors.New("boom")})
	joined = strings.Join(blockTexts(failed.transcript), "\n")
	if strings.Contains(joined, "Finished in ") {
		t.Errorf("failed run should not show a Finished footer: %q", joined)
	}
	if !strings.Contains(joined, "Run ended: boom") {
		t.Errorf("failed run missing error footer: %q", joined)
	}

	providerFailed := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	providerFailed.running = true
	providerFailed.spinner.begin(time.Now(), "")
	providerFailed = apply(t, providerFailed, turnEndMsg{msg: agentcore.AssistantMessage{
		StopReason:   agentcore.StopReasonError,
		ErrorMessage: "provider failed",
	}})
	providerFailed = apply(t, providerFailed, runEndMsg{})
	joined = strings.Join(blockTexts(providerFailed.transcript), "\n")
	if strings.Contains(joined, "Finished in ") {
		t.Errorf("provider failure should not show a Finished footer: %q", joined)
	}
}

// TestModelNewlineKeys verifies that Shift+Enter inserts a line break at the
// cursor and preserves the already-typed text, rather than submitting. Plain
// Enter still submits, so it does not leave a newline in the buffer. Shift+Enter
// is the primary newline key (reported distinctly by terminals speaking the
// Kitty disambiguate protocol, which Bubble Tea enables by default); Ctrl+J and
// Alt+Enter are fallbacks for terminals that collapse Shift+Enter to a bare CR.
func TestModelNewlineKeys(t *testing.T) {
	var mm tea.Model = NewModel(Options{})
	mm, _ = mm.Update(tea.WindowSizeMsg{Width: 60, Height: 10})
	for _, r := range "abc" {
		mm, _ = mm.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	mm, _ = mm.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	for _, r := range "def" {
		mm, _ = mm.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	if got := mm.(Model).input.Value(); got != "abc\ndef" {
		t.Errorf("input = %q, want %q", got, "abc\ndef")
	}
}

// TestModelSelectionCopy drives a mouse selection over a transcript line and
// asserts Ctrl+C copies the selected text (both OSC52 and native clipboard) and clears the selection.
func TestModelSelectionCopy(t *testing.T) {
	var nativeCopied string
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m.copyNativeFn = func(s string) error {
		nativeCopied = s
		return nil
	}
	m.transcript.addUser("hello world")

	// Locate the rendered screen cell where the text begins so the test does not
	// hard-code the transcript's bottom-stick row.
	rows := strings.Split(m.renderContent(), "\n")
	y, x := -1, -1
	for i, r := range rows {
		plain := stripANSI(r)
		if idx := strings.Index(plain, "hello world"); idx >= 0 {
			y = i
			x = ui.Width(plain[:idx])
			break
		}
	}
	if y < 0 {
		t.Fatal("rendered screen did not contain the transcript text")
	}

	// Select exactly "hello world" (11 display cells) on that row.
	m.sel = selection{active: true, anchor: point{x, y}, cursor: point{x + 11, y}}
	next, cmd := m.Update(keyPress("ctrl+c"))
	got, ok := extractSetClipboard(cmd)
	if !ok {
		t.Fatal("ctrl+c with a selection should emit a clipboard command")
	}
	if got != "hello world" {
		t.Errorf("OSC52 copied %q, want %q", got, "hello world")
	}
	if nativeCopied != "hello world" {
		t.Errorf("native copied %q, want %q", nativeCopied, "hello world")
	}
	if !next.(Model).sel.empty() {
		t.Error("selection should be cleared after Ctrl+C copies it")
	}
}

// TestModelCtrlCFallsBackToQuit verifies Ctrl+C with no selection arms quit on
// the first press (showing the confirmation hint) and quits on the second press
// within the confirmation window.
func TestModelCtrlCFallsBackToQuit(t *testing.T) {
	now := time.Unix(1000, 0)
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 60, Height: 12})
	m.nowFn = func() time.Time { return now }
	next, _ := m.Update(keyPress("ctrl+c"))
	nm := next.(Model)
	if nm.quitting || !nm.quitArmed {
		t.Fatalf("first ctrl+c should arm quit without quitting: quitting=%v armed=%v", nm.quitting, nm.quitArmed)
	}
	if !strings.Contains(nm.statusBar.Render(60), quitConfirmHint) {
		t.Fatalf("status bar missing confirmation hint: %q", nm.statusBar.Render(60))
	}
	next2, cmd := nm.Update(keyPress("ctrl+c"))
	if cmd == nil || cmd() != (tea.QuitMsg{}) {
		t.Fatal("second ctrl+c without a selection should quit when armed")
	}
	if !next2.(Model).quitting {
		t.Error("model should be marked quitting")
	}
}

// TestModelImagePasteInsertsPlaceholder verifies a clipboard image (already saved
// to a temp file) is stashed and shown in the composer as a compact "[Image #N]"
// placeholder, and that expandImages swaps it for an "@image:<path>" reference at
// submit so BuildUserContent attaches it as multimodal content.
func TestModelImagePasteInsertsPlaceholder(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	next, _ := m.Update(clipboardImageMsg{path: "/tmp/sparrow-clip-1.png", ok: true})
	m = next.(Model)

	if got, want := m.input.Value(), "[Image #1]"; got != want {
		t.Errorf("composer showed %q, want placeholder %q", got, want)
	}
	if got := m.expandImages(m.input.Value()); got != "@image:/tmp/sparrow-clip-1.png" {
		t.Errorf("expandImages = %q, want the @image reference", got)
	}
}

// TestModelImagePasteFallsBackToText verifies an empty clipboard image reply
// (ok=false) falls back to an OSC52 text read rather than inserting anything.
func TestModelImagePasteFallsBackToText(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	next, cmd := m.Update(clipboardImageMsg{ok: false})
	if cmd == nil {
		t.Fatal("no image on the clipboard should fall back to a text read command")
	}
	if got := next.(Model).input.Value(); got != "" {
		t.Errorf("composer should stay empty on fallback, got %q", got)
	}
}

// TestModelExpandImagesUnknownID verifies an unknown image id is left untouched.
func TestModelExpandImagesUnknownID(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, clipboardImageMsg{path: "/tmp/a.png", ok: true})

	got := m.expandImages("see [Image #1] and [Image #7]")
	want := "see @image:/tmp/a.png and [Image #7]"
	if got != want {
		t.Errorf("expandImages = %q, want %q", got, want)
	}
}

// keyPress builds a KeyPressMsg matching String()==s for the simple keys used
// in these tests (ctrl+<letter>, ctrl+shift+<letter>, super+<letter>, tab, ctrl+enter).
func keyPress(s string) tea.KeyPressMsg {
	switch s {
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	case "ctrl+shift+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl | tea.ModShift}
	case "ctrl+d":
		return tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl}
	case "ctrl+y":
		return tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}
	case "ctrl+t":
		return tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case "left":
		return tea.KeyPressMsg{Code: tea.KeyLeft}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "shift+tab":
		return tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "/":
		return tea.KeyPressMsg{Code: '/', Text: "/"}
	case "super+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModSuper}
	case "super+v":
		return tea.KeyPressMsg{Code: 'v', Mod: tea.ModSuper}
	case "ctrl+enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModCtrl}
	default:
		return tea.KeyPressMsg{}
	}
}

// extractSetClipboard runs cmd (unwrapping tea.BatchMsg) with a short per-subcmd
// timeout so blocking tea.Tick timers don't stall tests, while ensuring instant
// SetClipboard and copyNativeFn sub-commands execute.
func extractSetClipboard(cmd tea.Cmd) (string, bool) {
	if cmd == nil {
		return "", false
	}
	var walk func(c tea.Cmd, depth int) (string, bool)
	walk = func(c tea.Cmd, depth int) (string, bool) {
		if c == nil || depth > 4 {
			return "", false
		}
		ch := make(chan tea.Msg, 1)
		go func() {
			ch <- c()
		}()
		var msg tea.Msg
		select {
		case msg = <-ch:
		case <-time.After(30 * time.Millisecond):
			return "", false
		}
		if msg == nil {
			return "", false
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			var found string
			var hasFound bool
			for _, sub := range batch {
				if s, ok := walk(sub, depth+1); ok {
					found = s
					hasFound = true
				}
			}
			return found, hasFound
		}
		if fmt.Sprintf("%T", msg) == "tea.setClipboardMsg" {
			return fmt.Sprintf("%s", msg), true
		}
		return "", false
	}
	return walk(cmd, 0)
}

// TestModelPasteSingleLineInsertsVerbatim verifies a single-line bracketed paste
// is inserted into the editor as-is (no placeholder collapsing).
func TestModelPasteSingleLineInsertsVerbatim(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, tea.PasteMsg{Content: "hello world"})
	if got := m.input.Value(); got != "hello world" {
		t.Errorf("input after paste = %q, want %q", got, "hello world")
	}
}

// TestModelPasteMultilineCollapses verifies a multi-line paste is collapsed to a
// compact "[Pasted text #N +M lines]" placeholder in the composer (Claude Code
// style) while the full body is stashed and expanded back at submit.
func TestModelPasteMultilineCollapses(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, tea.PasteMsg{Content: "line1\nline2\nline3"})

	if got, want := m.input.Value(), "[Pasted text #1 +3 lines]"; got != want {
		t.Errorf("composer showed %q, want placeholder %q", got, want)
	}
	if got := m.expandPastes(m.input.Value()); got != "line1\nline2\nline3" {
		t.Errorf("expandPastes = %q, want the original body", got)
	}
}

// TestModelExpandPastesMultiple verifies several collapsed pastes each expand
// back to their own body, and an unknown id is left untouched.
func TestModelExpandPastesMultiple(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, tea.PasteMsg{Content: "aaa\nbbb"})
	m = apply(t, m, tea.PasteMsg{Content: "ccc\nddd"})

	got := m.expandPastes("x [Pasted text #1 +2 lines] y [Pasted text #2 +2 lines] [Pasted text #9 +9 lines]")
	want := "x aaa\nbbb y ccc\nddd [Pasted text #9 +9 lines]"
	if got != want {
		t.Errorf("expandPastes = %q, want %q", got, want)
	}
}

// TestModelClipboardReadInsertsIntoInput verifies an OSC52 clipboard read reply
// (tea.ClipboardMsg, the response to Ctrl+V) is inserted into the editor.
func TestModelClipboardReadInsertsIntoInput(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m = apply(t, m, tea.ClipboardMsg{Content: "pasted"})
	if got := m.input.Value(); got != "pasted" {
		t.Errorf("input after clipboard read = %q, want %q", got, "pasted")
	}
}

// TestModelCopyToClipboard verifies Ctrl+Y emits both OSC52 SetClipboard and
// native clipboard copy carrying the current buffer, and is a no-op on an empty buffer.
func TestModelCopyToClipboard(t *testing.T) {
	var nativeCopied string
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m.copyNativeFn = func(s string) error {
		nativeCopied = s
		return nil
	}

	// Empty buffer: no command.
	if _, cmd := m.Update(keyPress("ctrl+y")); cmd != nil {
		t.Errorf("ctrl+y on empty buffer should be a no-op, got a command")
	}

	m = apply(t, m, tea.PasteMsg{Content: "copy me"})
	_, cmd := m.Update(keyPress("ctrl+y"))
	got, ok := extractSetClipboard(cmd)
	if !ok {
		t.Fatal("ctrl+y with content should emit a clipboard command")
	}
	if got != "copy me" {
		t.Errorf("clipboard command carried %q, want %q", got, "copy me")
	}
	if nativeCopied != "copy me" {
		t.Errorf("native copied %q, want %q", nativeCopied, "copy me")
	}
}

// TestModelSuperCCopiesSelection verifies Cmd+C (super+c) copies the mouse
// selection just like Ctrl+C, but with an empty buffer and no selection it is a
// no-op rather than quitting — Cmd+C is "copy" on macOS, never interrupt/quit.
func TestModelSuperCCopiesSelection(t *testing.T) {
	var nativeCopied string
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	m.copyNativeFn = func(s string) error {
		nativeCopied = s
		return nil
	}

	// No selection, empty buffer: no-op, and never a quit command.
	if next, cmd := m.Update(keyPress("super+c")); cmd != nil {
		t.Errorf("super+c with nothing to copy should be a no-op, got a command")
	} else if next.(Model).quitting {
		t.Error("super+c must never quit")
	}

	// No selection, non-empty buffer: copies the whole buffer.
	m = apply(t, m, tea.PasteMsg{Content: "buffer text"})
	_, cmd := m.Update(keyPress("super+c"))
	got, ok := extractSetClipboard(cmd)
	if !ok {
		t.Fatal("super+c with buffer content should emit a clipboard command")
	}
	if got != "buffer text" {
		t.Errorf("super+c copied %q, want %q", got, "buffer text")
	}
	if nativeCopied != "buffer text" {
		t.Errorf("native copied %q, want %q", nativeCopied, "buffer text")
	}
}

// TestModelSuperVPastes verifies Cmd+V (super+v) requests the clipboard over
// OSC52 when idle, like Ctrl+V.
func TestModelSuperVPastes(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 40, Height: 12})
	if _, cmd := m.Update(keyPress("super+v")); cmd == nil {
		t.Fatal("super+v should emit a clipboard read command when idle")
	}
}

// TestModelSubagentPanelLifecycle drives the sub-agent status panel through a
// task tool's lifecycle on the running model: a toolStartMsg(name=="task") opens
// a row, subagentProgressMsg refreshes it and it appears in the rendered View
// above the input, and the task's toolEndMsg retires it (empty panel → no rows).
func TestModelSubagentPanelLifecycle(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true // the panel only renders while a run is in flight
	m.spinner.begin(time.Now(), "")

	m = apply(t, m, toolStartMsg{id: "task-1", name: "task", input: map[string]any{"description": "build parser"}})
	if got := m.subagents.active(); got != 1 {
		t.Fatalf("active after task start = %d, want 1", got)
	}

	m = apply(t, m, subagentProgressMsg{id: "task-1", desc: "build parser", activity: "Editing", tokens: 64})
	if row := m.subagents.byID["task-1"]; row == nil || row.activity != "Editing" {
		t.Fatalf("row after progress = %+v, want activity=Editing", row)
	}
	// The panel line is identified by its live activity text. The compact tool
	// transcript also uses ⏺, so the marker alone is not unique.
	if view := m.View().Content; !strings.Contains(view, "Editing") {
		t.Errorf("view missing panel line: %q", view)
	}

	// A non-task tool must not open a panel row.
	m = apply(t, m, toolStartMsg{id: "read-1", name: "read_file", input: map[string]any{"path": "/x"}})
	if got := m.subagents.active(); got != 1 {
		t.Errorf("active after non-task start = %d, want 1", got)
	}

	m = apply(t, m, toolEndMsg{id: "task-1", ok: true, result: "done"})
	if got := m.subagents.active(); got != 0 {
		t.Errorf("active after task end = %d, want 0", got)
	}
	if view := m.View().Content; strings.Contains(view, "Editing") {
		t.Errorf("view still shows retired panel line: %q", view)
	}
}

// TestModelCompactionIndicator verifies compactionStartMsg pins the spinner to
// "Compacting conversation…" while summarization runs, and compactionMsg clears
// the label and records the "(context compacted)" system note.
func TestModelCompactionIndicator(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true
	m.spinner.begin(time.Now(), "")

	m = apply(t, m, compactionStartMsg{})
	if view := stripANSI(m.spinner.view(120)); !strings.Contains(view, "Compacting conversation…") {
		t.Errorf("spinner view %q should show the compaction label", view)
	}

	m = apply(t, m, compactionMsg{})
	if m.spinner.pinned != "" {
		t.Errorf("compactionMsg should unpin the spinner, got %q", m.spinner.pinned)
	}
	if joined := strings.Join(blockTexts(m.transcript), "\n"); !strings.Contains(joined, "(context compacted)") {
		t.Errorf("transcript should note the compaction, got:\n%s", joined)
	}
}

// TestModelSubagentPanelHeightReservation verifies the panel's rows are reserved
// out of the transcript height so the total shell height is unchanged whether or
// not sub-agents are active.
func TestModelSubagentPanelHeightReservation(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m.relayout()
	base := m.transcript.viewportHeight()

	m = apply(t, m, toolStartMsg{id: "t1", name: "task", input: map[string]any{"description": "a"}})
	m = apply(t, m, toolStartMsg{id: "t2", name: "task", input: map[string]any{"description": "b"}})
	if got := m.transcript.viewportHeight(); got != base-2 {
		t.Errorf("transcript height with 2 panel rows = %d, want %d (base %d - 2)", got, base-2, base)
	}
	// Every rendered frame stays exactly Height rows tall regardless of the panel.
	if got := strings.Count(m.View().Content, "\n"); got != 19 {
		t.Errorf("newline count = %d, want 19 (20 rows)", got)
	}
}

// TestModelSubagentPanelNavigation verifies that while a run streams and the
// composer is empty, ↓/↑ move the panel cursor, Enter expands the selected row's
// accumulated output inline (fed by tool-update deltas), and Esc collapses/clears
// the selection rather than interrupting the run.
func TestModelSubagentPanelNavigation(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, toolStartMsg{id: "a", name: "task", input: map[string]any{"description": "task A"}})
	m = apply(t, m, toolStartMsg{id: "b", name: "task", input: map[string]any{"description": "task B"}})
	// A sub-agent's forwarded text arrives as an incremental tool-update delta.
	m = apply(t, m, toolUpdateMsg{id: "b", partial: "output of B"})

	// ↓ selects the top row, a second ↓ moves to row b.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if !m.subagents.hasSelection() || m.subagents.selected != 0 {
		t.Fatalf("after down: selected=%d hasSel=%v, want 0/true", m.subagents.selected, m.subagents.hasSelection())
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})

	// Enter expands the selected row; its accumulated output shows in the render.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := m.subagents.expandedID(); got != "b" {
		t.Fatalf("expandedID after enter = %q, want b", got)
	}
	if !strings.Contains(m.renderContent(), "output of B") {
		t.Errorf("expanded render missing sub-agent output:\n%s", m.renderContent())
	}

	// Esc collapses/clears the selection and does NOT quit (no quit command).
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if m.subagents.hasSelection() {
		t.Error("esc should clear the panel selection")
	}
	if cmd != nil {
		if _, isQuit := cmd().(tea.QuitMsg); isQuit {
			t.Error("esc with an active selection should not quit the program")
		}
	}
}

// TestModelSubagentEscReturnsToInput verifies the one-key escape ("escape hatch: one key back to the input box"):
// while a sub-agent runs the composer is blurred (no typing), and after arrowing
// into the panel a single Esc both clears the selection and re-focuses the input
// box — so returning to the composer never requires more than one press and never
// interrupts the run.
func TestModelSubagentEscReturnsToInput(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m.input.Blur() // the composer is blurred for the duration of a run (startPrompt)
	m = apply(t, m, toolStartMsg{id: "a", name: "task", input: map[string]any{"description": "task A"}})

	// Arrow into the panel: a selection is now active while the input stays blurred.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if !m.subagents.hasSelection() {
		t.Fatal("down should select a sub-agent row")
	}
	if m.input.Focused() {
		t.Fatal("the composer should be blurred while a sub-agent run streams")
	}

	// One Esc escapes: selection cleared AND the input box re-focused, in a single
	// press, without interrupting the run.
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(Model)
	if m.subagents.hasSelection() {
		t.Error("one Esc should clear the panel selection")
	}
	if !m.input.Focused() {
		t.Error("one Esc should re-focus the input box (return to the composer)")
	}
	if !m.running {
		t.Error("escaping the panel selection must not interrupt the run")
	}
}

// TestModelPromptHistoryNavigation verifies shell-like prompt history: after
// submitting two prompts, ↑ from an empty composer recalls the most recent, a
// second ↑ walks further back, ↓ walks forward again, and a final ↓ restores the
// (empty) live draft. With no run starter wired, submit records history and
// leaves the composer idle/focused, so the arrow keys route to historyPrev /
// historyNext.
func TestModelPromptHistoryNavigation(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})

	submit := func(s string) {
		for _, r := range s {
			m = apply(t, m, runeKey(r))
		}
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	submit("first prompt")
	submit("second prompt")

	if m.input.Value() != "" {
		t.Fatalf("composer should be empty after submit, got %q", m.input.Value())
	}

	// ↑ recalls the newest entry, a second ↑ the older one.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.input.Value(); got != "second prompt" {
		t.Errorf("first ↑ recalled %q, want %q", got, "second prompt")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.input.Value(); got != "first prompt" {
		t.Errorf("second ↑ recalled %q, want %q", got, "first prompt")
	}

	// ↓ walks forward to the newer entry, then past it to restore the live draft.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if got := m.input.Value(); got != "second prompt" {
		t.Errorf("↓ walked to %q, want %q", got, "second prompt")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if got := m.input.Value(); got != "" {
		t.Errorf("↓ past newest should restore the empty draft, got %q", got)
	}
}

// TestModelPromptHistoryDedupsAndStashesDraft verifies two shell-like behaviors:
// a consecutive-duplicate submit is not stored twice, and an in-progress draft is
// stashed when browsing begins so ↓ past the newest entry brings it back.
func TestModelPromptHistoryDedupsAndStashesDraft(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})

	submit := func(s string) {
		for _, r := range s {
			m = apply(t, m, runeKey(r))
		}
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	submit("same")
	submit("same") // consecutive duplicate — must not be stored twice
	if len(m.history) != 1 {
		t.Fatalf("history = %v, want a single deduped entry", m.history)
	}

	// Type a fresh draft, then browse: ↑ stashes the draft and recalls history,
	// ↓ past the newest entry restores the stashed draft verbatim.
	for _, r := range "draft" {
		m = apply(t, m, runeKey(r))
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.input.Value(); got != "same" {
		t.Errorf("↑ recalled %q, want %q", got, "same")
	}
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if got := m.input.Value(); got != "draft" {
		t.Errorf("↓ should restore the stashed draft %q, got %q", "draft", got)
	}
}

func TestModelEscNeverQuitsAndClearsContextualState(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})

	// Idle Esc is a no-op and never quits.
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if next.(Model).quitting || cmd != nil {
		t.Fatalf("idle Esc should be a no-op, got quitting=%v cmd=%v", next.(Model).quitting, cmd)
	}

	// Idle Esc with slash menu open closes menu and does not quit.
	m = typeInto(t, m, "/mo").(Model)
	if !m.menu.active {
		t.Fatal("expected slash menu active")
	}
	next, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if next.(Model).menu.active || next.(Model).quitting || cmd != nil {
		t.Fatalf("Esc should only close slash menu: active=%v quitting=%v", next.(Model).menu.active, next.(Model).quitting)
	}

	// Idle Esc with mouse selection clears selection and does not quit.
	m = next.(Model)
	m.sel = selection{active: true, anchor: point{0, 0}, cursor: point{4, 0}}
	next, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if !next.(Model).sel.empty() || next.(Model).quitting || cmd != nil {
		t.Fatalf("Esc should clear mouse selection without quitting")
	}

	// Running Esc interrupts without arming quit; repeating Esc still does not quit.
	m = next.(Model)
	interrupted := 0
	m.running = true
	m.interruptFn = func() { interrupted++ }
	next, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	nm := next.(Model)
	if interrupted != 1 || nm.quitting || nm.quitArmed || cmd != nil {
		t.Fatalf("running Esc: interrupted=%d quitting=%v armed=%v cmd=%v", interrupted, nm.quitting, nm.quitArmed, cmd)
	}
	next2, cmd2 := nm.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if next2.(Model).quitting || cmd2 != nil {
		t.Fatal("second Esc while running must never quit")
	}
}

func TestModelCtrlCDoublePressWindowTimeoutAndDisarm(t *testing.T) {
	now := time.Unix(1000, 0)
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})
	m.nowFn = func() time.Time { return now }

	// 1st Ctrl+C arms and sets hint.
	next, _ := m.Update(keyPress("ctrl+c"))
	nm := next.(Model)
	if !nm.quitArmed || nm.quitting {
		t.Fatalf("expected armed=true quitting=false, got armed=%v quitting=%v", nm.quitArmed, nm.quitting)
	}
	if !strings.Contains(nm.View().Content, quitConfirmHint) {
		t.Fatalf("expected quit hint in rendered view:\n%s", nm.View().Content)
	}

	// Stale seq expiration message does not disarm.
	next, _ = nm.Update(quitArmExpireMsg{seq: nm.quitArmSeq - 1})
	if !next.(Model).quitArmed {
		t.Fatal("stale quitArmExpireMsg must not disarm")
	}

	// Matching seq expiration message disarms and clears hint.
	next, _ = next.Update(quitArmExpireMsg{seq: nm.quitArmSeq})
	nm = next.(Model)
	if nm.quitArmed || strings.Contains(nm.statusBar.Render(80), quitConfirmHint) {
		t.Fatal("matching quitArmExpireMsg must disarm and clear hint")
	}

	// Clock expiry (even before tick arrives) re-arms instead of quitting.
	next, _ = nm.Update(keyPress("ctrl+c"))
	nm = next.(Model)
	now = now.Add(quitConfirmWindow + time.Millisecond)
	next2, cmd2 := nm.Update(keyPress("ctrl+c"))
	nm2 := next2.(Model)
	if nm2.quitting || !nm2.quitArmed {
		t.Fatalf("ctrl+c after timeout must re-arm, not quit: quitting=%v armed=%v", nm2.quitting, nm2.quitArmed)
	}
	if cmd2 == nil {
		t.Fatal("re-arming should emit a new tick cmd")
	}

	// Any non-ctrl+c key immediately disarms.
	next3, _ := nm2.Update(runeKey('a'))
	nm3 := next3.(Model)
	if nm3.quitArmed || strings.Contains(nm3.statusBar.Render(80), quitConfirmHint) {
		t.Fatal("typing a rune while armed must disarm and hide hint")
	}
}

func TestModelCtrlCClearsNonEmptyDraftBeforeArming(t *testing.T) {
	now := time.Unix(1000, 0)
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})
	m.nowFn = func() time.Time { return now }

	// Seed draft + paste + image + slash menu.
	m.pastes[1] = "multi\nline"
	m.images[1] = "/tmp/x.png"
	m = typeInto(t, m, "/mo").(Model)

	// 1st Ctrl+C clears draft/attachments/menu without arming or quitting.
	next, cmd := m.Update(keyPress("ctrl+c"))
	nm := next.(Model)
	if nm.input.Value() != "" || len(nm.pastes) != 0 || len(nm.images) != 0 || nm.menu.active || nm.quitArmed || nm.quitting || cmd != nil {
		t.Fatalf("1st ctrl+c with draft should clear everything cleanly: val=%q pastes=%d images=%d menu=%v armed=%v quitting=%v",
			nm.input.Value(), len(nm.pastes), len(nm.images), nm.menu.active, nm.quitArmed, nm.quitting)
	}

	// 2nd Ctrl+C arms quit.
	next2, _ := nm.Update(keyPress("ctrl+c"))
	nm2 := next2.(Model)
	if !nm2.quitArmed || nm2.quitting {
		t.Fatalf("2nd ctrl+c on cleared input should arm, not quit")
	}

	// 3rd Ctrl+C within window quits.
	next3, cmd3 := nm2.Update(keyPress("ctrl+c"))
	if !next3.(Model).quitting || cmd3 == nil || cmd3() != (tea.QuitMsg{}) {
		t.Fatal("3rd ctrl+c within window should quit")
	}
}

func TestModelCtrlCRunningDoublePressQuitsAcrossTransition(t *testing.T) {
	now := time.Unix(1000, 0)
	interrupted := 0
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})
	m.nowFn = func() time.Time { return now }
	m.running = true
	m.interruptFn = func() { interrupted++ }

	// 1st Ctrl+C interrupts and arms quit.
	next, _ := m.Update(keyPress("ctrl+c"))
	nm := next.(Model)
	if interrupted != 1 || !nm.quitArmed || nm.quitting {
		t.Fatalf("running 1st ctrl+c: interrupted=%d armed=%v quitting=%v", interrupted, nm.quitArmed, nm.quitting)
	}

	// Even if runEndMsg arrives immediately and flips running->false, 2nd Ctrl+C within 2s still quits.
	nextAfterEnd, _ := nm.Update(runEndMsg{})
	nm2 := nextAfterEnd.(Model)
	if nm2.running || !nm2.quitArmed {
		t.Fatalf("expected running=false and quitArmed=true after runEndMsg")
	}
	now = now.Add(time.Second)
	nextQuit, cmd := nm2.Update(keyPress("ctrl+c"))
	if !nextQuit.(Model).quitting || cmd == nil || cmd() != (tea.QuitMsg{}) {
		t.Fatal("2nd ctrl+c within 2s after interrupt should quit")
	}
}

func TestModelCtrlDOnlyQuitsWhenIdleAndEmpty(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 12})

	// Draft non-empty: Ctrl+D is ignored.
	m = typeInto(t, m, "unsent draft").(Model)
	next, cmd := m.Update(keyPress("ctrl+d"))
	if next.(Model).quitting || cmd != nil {
		t.Fatal("ctrl+d with non-empty draft must not quit")
	}

	// Running: Ctrl+D is ignored even if input is empty.
	m2 := NewModel(Options{})
	m2.running = true
	next2, cmd2 := m2.Update(keyPress("ctrl+d"))
	if next2.(Model).quitting || cmd2 != nil {
		t.Fatal("ctrl+d while running must not quit")
	}
}

func TestModelMouseReleaseAutoCopiesSelection(t *testing.T) {
	var nativeCopied string
	now := time.Unix(1000, 0)
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 50, Height: 12})
	m.nowFn = func() time.Time { return now }
	m.copyNativeFn = func(s string) error {
		nativeCopied = s
		return nil
	}
	m.transcript.addUser("copy target line")

	rows := strings.Split(m.renderContent(), "\n")
	y, x := -1, -1
	for i, r := range rows {
		plain := stripANSI(r)
		if idx := strings.Index(plain, "copy target line"); idx >= 0 {
			y = i
			x = ui.Width(plain[:idx])
			break
		}
	}
	if y < 0 {
		t.Fatal("rendered screen missing target line")
	}

	m = apply(t, m, tea.MouseClickMsg{Button: tea.MouseLeft, X: x, Y: y})
	m = apply(t, m, tea.MouseMotionMsg{X: x + 4, Y: y})
	next, cmd := m.Update(tea.MouseReleaseMsg{Button: tea.MouseLeft, X: x + 11, Y: y})
	nm := next.(Model)
	osc, ok := extractSetClipboard(cmd)
	if !ok || osc != "copy target" {
		t.Fatalf("release OSC52 = (%q, %v), want (%q, true)", osc, ok, "copy target")
	}
	if nativeCopied != "copy target" {
		t.Errorf("release nativeCopied = %q, want %q", nativeCopied, "copy target")
	}
	if nm.sel.empty() || nm.sel.dragging {
		t.Errorf("selection should remain highlighted and stop dragging after release: %+v", nm.sel)
	}
	if !nm.copyHintActive || !strings.Contains(nm.statusBar.Render(50), copyHintText) {
		t.Errorf("status bar missing %q hint: %q", copyHintText, nm.statusBar.Render(50))
	}

	// Copy hint expiration clears "Copied" without touching quitArmed.
	nm.quitArmed = true
	nm.quitArmedAt = now
	nm.syncStatusHint()
	next2, _ := nm.Update(copyHintExpireMsg{seq: nm.copyHintSeq})
	nm2 := next2.(Model)
	if nm2.copyHintActive {
		t.Error("copyHintExpireMsg should clear copyHintActive")
	}
	if !strings.Contains(nm2.statusBar.Render(50), quitConfirmHint) {
		t.Errorf("quit hint should remain intact after copyHintExpireMsg: %q", nm2.statusBar.Render(50))
	}
}

func TestModelCtrlShiftCCopiesSelectionAndBuffer(t *testing.T) {
	var nativeCopied string
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 50, Height: 12})
	m.copyNativeFn = func(s string) error {
		nativeCopied = s
		return nil
	}
	m.transcript.addUser("linux copy")

	rows := strings.Split(m.renderContent(), "\n")
	y, x := -1, -1
	for i, r := range rows {
		plain := stripANSI(r)
		if idx := strings.Index(plain, "linux copy"); idx >= 0 {
			y = i
			x = ui.Width(plain[:idx])
			break
		}
	}
	if y < 0 {
		t.Fatal("rendered screen missing target text")
	}

	// Copy selection with ctrl+shift+c.
	m.sel = selection{active: true, anchor: point{x, y}, cursor: point{x + 10, y}}
	next, cmd := m.Update(keyPress("ctrl+shift+c"))
	nm := next.(Model)
	osc, ok := extractSetClipboard(cmd)
	if !ok || osc != "linux copy" || nativeCopied != "linux copy" {
		t.Fatalf("ctrl+shift+c selection copy = (%q, %v, native=%q)", osc, ok, nativeCopied)
	}
	if !nm.sel.empty() || nm.quitting {
		t.Fatal("ctrl+shift+c should clear selection and never quit")
	}

	// Also works on input buffer while running.
	nm.running = true
	nm.input.SetValue("midrun draft")
	nativeCopied = ""
	next2, cmd2 := nm.Update(keyPress("ctrl+shift+c"))
	osc2, ok2 := extractSetClipboard(cmd2)
	if !ok2 || osc2 != "midrun draft" || nativeCopied != "midrun draft" {
		t.Fatalf("ctrl+shift+c running buffer copy = (%q, %v, native=%q)", osc2, ok2, nativeCopied)
	}
	if next2.(Model).quitting {
		t.Fatal("ctrl+shift+c must never quit")
	}
}

func TestModelMidRunTypingAndQueueing(t *testing.T) {
	var started []string
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 16})
	m.startRunFn = func(prompt string) (chan tea.Msg, tea.Cmd) {
		started = append(started, prompt)
		return make(chan tea.Msg, 1), nil
	}

	// Start initial run; composer must remain focused.
	m = typeInto(t, m, "first").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.running {
		t.Fatal("model should be running after initial submit")
	}
	if !m.input.Focused() {
		t.Fatal("composer must remain focused while running")
	}

	// Type and multi-line paste while running, then Enter to queue.
	m = typeInto(t, m, "follow up ").(Model)
	m = apply(t, m, tea.PasteMsg{Content: "a\nb"})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})

	if len(m.queued) != 1 || m.queued[0].expanded != "follow up a\nb" {
		t.Fatalf("queued = %+v, want 1 item with expanded paste", m.queued)
	}
	if len(started) != 1 {
		t.Fatalf("started = %v, should not launch queued item before runEndMsg", started)
	}
	view := stripANSI(m.renderContent())
	if !strings.Contains(view, "↳ Queued:") || !strings.Contains(view, "Tab interrupt & send") {
		t.Errorf("view missing queue preview / Tab hint:\n%s", view)
	}
	if got := strings.Count(m.View().Content, "\n"); got != 15 {
		t.Errorf("view newline count = %d, want 15 (16 rows)", got)
	}

	// Normal runEndMsg dispatches queued item.
	m = apply(t, m, runEndMsg{})
	if len(started) != 2 || started[1] != "follow up a\nb" {
		t.Fatalf("after runEndMsg started = %v, want second prompt dispatched", started)
	}
	if !m.running || len(m.queued) != 0 {
		t.Fatalf("expected running=true and queued empty, got running=%v len(queued)=%d", m.running, len(m.queued))
	}
}

func TestModelInterruptAndRedirectFromQueueAndComposer(t *testing.T) {
	for _, keyName := range []string{"tab", "ctrl+enter"} {
		t.Run(keyName, func(t *testing.T) {
			var started []string
			interrupted := 0
			m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 16})
			m.startRunFn = func(prompt string) (chan tea.Msg, tea.Cmd) {
				started = append(started, prompt)
				return make(chan tea.Msg, 1), nil
			}
			m.interruptFn = func() { interrupted++ }

			// Start run 1.
			m = typeInto(t, m, "initial").(Model)
			m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})

			// Empty composer & empty queue -> Tab/Ctrl+Enter is a no-op.
			m = apply(t, m, keyPress(keyName))
			if interrupted != 0 || m.redirectQueued {
				t.Fatalf("empty %s should be a no-op", keyName)
			}

			// Case A: Type directly in composer and press shortcut without Enter.
			m = typeInto(t, m, "pivot now").(Model)
			m = apply(t, m, keyPress(keyName))
			if interrupted != 1 || !m.redirectQueued || len(m.queued) != 1 {
				t.Fatalf("redirect from composer failed: interrupted=%d redirect=%v queued=%d", interrupted, m.redirectQueued, len(m.queued))
			}

			// Cancelled runEndMsg suppresses noisy error and immediately runs new prompt.
			m = apply(t, m, runEndMsg{err: fmt.Errorf("context canceled")})
			if len(started) != 2 || started[1] != "pivot now" {
				t.Fatalf("started = %v, want [initial, pivot now]", started)
			}
			if hasSystemBlockContaining(m.transcript, "Run ended: context canceled") {
				t.Errorf("redirect runEndMsg should suppress context canceled error line; blocks=%v", blockTexts(m.transcript))
			}

			// Case B: Already queued item -> shortcut interrupts and switches.
			m = typeInto(t, m, "queued pivot").(Model)
			m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
			m = apply(t, m, keyPress(keyName))
			if interrupted != 2 || !m.redirectQueued {
				t.Fatalf("redirect from queue failed: interrupted=%d redirect=%v", interrupted, m.redirectQueued)
			}
			m = apply(t, m, runEndMsg{err: fmt.Errorf("context canceled")})
			if len(started) != 3 || started[2] != "queued pivot" {
				t.Fatalf("started = %v, want queued pivot dispatched", started)
			}
		})
	}
}

func TestModelUpRecallsQueuedMessageAndEscRestoresQueue(t *testing.T) {
	var started []string
	interrupted := 0
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 16})
	m.startRunFn = func(prompt string) (chan tea.Msg, tea.Cmd) {
		started = append(started, prompt)
		return make(chan tea.Msg, 1), nil
	}
	m.interruptFn = func() { interrupted++ }

	m = typeInto(t, m, "base").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})

	// Queue two messages.
	m = typeInto(t, m, "first q").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = typeInto(t, m, "second q").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.queued) != 2 {
		t.Fatalf("queued len = %d, want 2", len(m.queued))
	}

	// ↑ on empty composer pops the last queued item back for editing.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if m.input.Value() != "second q" || len(m.queued) != 1 {
		t.Fatalf("after Up: input=%q len(queued)=%d, want %q / 1", m.input.Value(), len(m.queued), "second q")
	}

	// Esc interrupts and merges remaining queue back into composer (preserving draft).
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if interrupted != 1 || len(m.queued) != 0 {
		t.Fatalf("after Esc: interrupted=%d len(queued)=%d, want 1 / 0", interrupted, len(m.queued))
	}
	if !strings.Contains(m.input.Value(), "first q") || !strings.Contains(m.input.Value(), "second q") {
		t.Errorf("composer should hold restored queue + draft, got %q", m.input.Value())
	}

	// runEndMsg must NOT auto-dispatch after Esc restored queue.
	m = apply(t, m, runEndMsg{err: fmt.Errorf("context canceled")})
	if len(started) != 1 {
		t.Fatalf("Esc must prevent auto-dispatch, started=%v", started)
	}
}

func TestModelSpinnerContextualHints(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 100, Height: 16})
	m.running = true
	m.spinner.begin(time.Now(), "")

	if got := stripANSI(m.renderContent()); !strings.Contains(got, "· Esc interrupt") {
		t.Errorf("running empty composer should show Esc interrupt hint:\n%s", got)
	}

	m = typeInto(t, m, "draft").(Model)
	if got := stripANSI(m.renderContent()); !strings.Contains(got, "· Enter queue · Tab interrupt & send") {
		t.Errorf("running with draft should show Enter queue · Tab interrupt & send hint:\n%s", got)
	}

	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := m.spinnerHint(); got != "" {
		t.Errorf("spinnerHint with queued item should be empty (moved to queue preview), got %q", got)
	}
}

func TestModelRunningSlashExitQuitsAndOtherSlashQueues(t *testing.T) {
	interrupted := 0
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 16})
	m.running = true
	m.interruptFn = func() { interrupted++ }

	// Queue /help while running, then complete run -> /help executes on runEndMsg.
	m = typeInto(t, m, "/help").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.quitting || len(m.queued) != 1 || m.queued[0].expanded != "/help" {
		t.Fatalf("expected /help queued, got quitting=%v queued=%+v", m.quitting, m.queued)
	}
	m = apply(t, m, runEndMsg{})
	if len(m.queued) != 0 || !hasSystemBlockContaining(m.transcript, "/help") {
		t.Errorf("expected queued /help executed after runEndMsg; queued=%d blocks=%v", len(m.queued), blockTexts(m.transcript))
	}

	// /rebuild queues input and ignores Tab redirect.
	m.running = true
	m.rebuilding = true
	m = typeInto(t, m, "after rebuild").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, keyPress("tab"))
	if interrupted != 0 || m.redirectQueued {
		t.Fatalf("/rebuild must ignore Tab redirect: interrupted=%d redirect=%v", interrupted, m.redirectQueued)
	}
	m.queued = nil
	m.rebuilding = false

	// /exit while running interrupts and quits immediately.
	m = typeInto(t, m, "/exit").(Model)
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if interrupted != 1 || !next.(Model).quitting || cmd == nil || cmd() != (tea.QuitMsg{}) {
		t.Fatalf("/exit while running should interrupt and quit: interrupted=%d quitting=%v", interrupted, next.(Model).quitting)
	}
}

func TestModelRunEndErrorRestoresQueuedToComposer(t *testing.T) {
	var started []string
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 16})
	m.startRunFn = func(prompt string) (chan tea.Msg, tea.Cmd) {
		started = append(started, prompt)
		return make(chan tea.Msg, 1), nil
	}

	m = typeInto(t, m, "initial").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = typeInto(t, m, "queued msg").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.queued) != 1 {
		t.Fatalf("queued len = %d, want 1", len(m.queued))
	}

	// Non-redirect run failure restores queued items into composer instead of stranding them.
	m = apply(t, m, runEndMsg{err: fmt.Errorf("upstream 500")})
	if len(m.queued) != 0 {
		t.Errorf("queued should be empty after error restore, got %d", len(m.queued))
	}
	if m.input.Value() != "queued msg" {
		t.Errorf("composer = %q, want %q", m.input.Value(), "queued msg")
	}
	if len(started) != 1 {
		t.Errorf("started = %v, should not auto-dispatch after errored run", started)
	}
}

func TestModelQueuedSlashPreservesLiveDraft(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 16})
	m.running = true

	// Queue /help, then start typing a new draft before the active run finishes.
	m = typeInto(t, m, "/help").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = typeInto(t, m, "unsent draft").(Model)

	m = apply(t, m, runEndMsg{})
	if len(m.queued) != 0 {
		t.Fatalf("queued len = %d, want 0", len(m.queued))
	}
	if !hasSystemBlockContaining(m.transcript, "/help") {
		t.Errorf("queued /help should have run: %v", blockTexts(m.transcript))
	}
	if m.input.Value() != "unsent draft" {
		t.Errorf("live draft wiped by queued slash command: got %q, want %q", m.input.Value(), "unsent draft")
	}
}

func TestModelQueuedPickerResumesRemainingQueue(t *testing.T) {
	opts := Options{
		Model:        "m1",
		ProviderName: "p",
		Models: []config.ModelConfig{
			{ID: "m1", Provider: "p"},
			{ID: "m2", Provider: "p"},
		},
	}
	for _, closeWith := range []rune{tea.KeyEscape, tea.KeyEnter} {
		var started []string
		m := apply(t, NewModel(opts), tea.WindowSizeMsg{Width: 80, Height: 16})
		m.startRunFn = func(prompt string) (chan tea.Msg, tea.Cmd) {
			started = append(started, prompt)
			return make(chan tea.Msg, 1), nil
		}
		m.running = true

		// Queue bare /model followed by a prompt.
		m = typeInto(t, m, "/model").(Model)
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m = typeInto(t, m, "after picker").(Model)
		m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})

		// runEndMsg opens the model picker and pauses remaining queue items.
		m = apply(t, m, runEndMsg{})
		if !m.picker.active || len(m.queued) != 1 || m.running {
			t.Fatalf("expected picker open with 1 queued item: picker=%v queued=%d running=%v", m.picker.active, len(m.queued), m.running)
		}

		if closeWith == tea.KeyEnter {
			m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
		}
		m = apply(t, m, tea.KeyPressMsg{Code: closeWith})
		if m.picker.active {
			t.Fatal("picker should be closed")
		}
		if !m.running || len(m.queued) != 0 || len(started) != 1 || started[0] != "after picker" {
			t.Fatalf("remaining queue should dispatch after picker closes: running=%v queued=%d started=%v", m.running, len(m.queued), started)
		}
	}
}

func TestModelSubagentAndQueuedUpRecall(t *testing.T) {
	m := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 20})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, toolStartMsg{id: "task-1", name: "task", input: map[string]any{"description": "work"}})

	// Queue a message while sub-agent is active.
	m = typeInto(t, m, "queued item").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.queued) != 1 {
		t.Fatalf("queued len = %d, want 1", len(m.queued))
	}

	// Without subagent selection, Up recalls the queued item back into composer.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if m.input.Value() != "queued item" || len(m.queued) != 0 || m.subagents.hasSelection() {
		t.Fatalf("Up without subagent selection should recall queued item: input=%q queued=%d hasSel=%v",
			m.input.Value(), len(m.queued), m.subagents.hasSelection())
	}

	// Re-queue, then press Down to enter subagent panel: hint switches from ↑ edit to Esc panel.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if !m.subagents.hasSelection() {
		t.Fatal("Down should enter subagent panel selection")
	}
	view := stripANSI(m.renderContent())
	if strings.Contains(view, "↑ edit") || !strings.Contains(view, "Esc panel") {
		t.Errorf("queue preview hint should reflect active subagent selection:\n%s", view)
	}
	// Up now navigates subagent panel instead of recalling queue until Esc clears selection.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if len(m.queued) != 1 || m.input.Value() != "" {
		t.Fatalf("Up while subagent selected should stay in panel: queued=%d input=%q", len(m.queued), m.input.Value())
	}
}

func TestModelQueueRestoredOnPickerCtrlCRebuildQuitArmedAndMenuHint(t *testing.T) {
	// 1. Ctrl+C closing model picker restores queued items instead of stranding them.
	opts := Options{
		Model:        "m1",
		ProviderName: "p",
		Models: []config.ModelConfig{
			{ID: "m1", Provider: "p"},
			{ID: "m2", Provider: "p"},
		},
	}
	m := apply(t, NewModel(opts), tea.WindowSizeMsg{Width: 80, Height: 16})
	m.nowFn = func() time.Time { return time.Unix(1000, 0) }
	m.running = true
	m = typeInto(t, m, "/model").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = typeInto(t, m, "queued after picker").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, runEndMsg{})
	if !m.picker.active || len(m.queued) != 1 {
		t.Fatalf("expected picker open with 1 queued item: picker=%v queued=%d", m.picker.active, len(m.queued))
	}
	m = apply(t, m, keyPress("ctrl+c"))
	if m.picker.active || len(m.queued) != 0 || m.input.Value() != "queued after picker" {
		t.Fatalf("Ctrl+C on picker should close picker and restore queue: picker=%v queued=%d input=%q",
			m.picker.active, len(m.queued), m.input.Value())
	}

	// 2. rebuildDoneMsg while quitArmed restores queued items to composer.
	m2 := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 16})
	m2.nowFn = func() time.Time { return time.Unix(1000, 0) }
	m2.running = true
	m2.rebuilding = true
	m2 = typeInto(t, m2, "after rebuild").(Model)
	m2 = apply(t, m2, tea.KeyPressMsg{Code: tea.KeyEnter})
	m2 = apply(t, m2, keyPress("ctrl+c"))
	m2 = apply(t, m2, rebuildDoneMsg{summary: "rebuilt"})
	if len(m2.queued) != 0 || m2.input.Value() != "after rebuild" {
		t.Fatalf("rebuildDoneMsg with quitArmed should restore queue: queued=%d input=%q",
			len(m2.queued), m2.input.Value())
	}

	// 3. Running slash menu shows Tab complete hint instead of Tab interrupt & send.
	m3 := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 100, Height: 16})
	m3.running = true
	m3.spinner.begin(time.Now(), "")
	m3 = typeInto(t, m3, "/he").(Model)
	if !m3.menu.active {
		t.Fatal("expected slash menu active for /he")
	}
	if got := m3.spinnerHint(); got != "Tab complete · Enter queue" {
		t.Errorf("spinnerHint with active menu = %q, want %q", got, "Tab complete · Enter queue")
	}

	// 4. Queue preview omits ↑ edit when draft is non-empty or slash menu is open.
	m4 := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 100, Height: 16})
	m4.running = true
	m4 = typeInto(t, m4, "queued first").(Model)
	m4 = apply(t, m4, tea.KeyPressMsg{Code: tea.KeyEnter})
	m4 = typeInto(t, m4, "typing draft").(Model)
	viewDraft := stripANSI(m4.renderContent())
	if strings.Contains(viewDraft, "↑ edit") || !strings.Contains(viewDraft, "Tab interrupt & send · Enter queue") {
		t.Errorf("queue preview with non-empty draft = %q", viewDraft)
	}
	m4.input.Clear()
	m4 = typeInto(t, m4, "/he").(Model)
	viewMenu := stripANSI(m4.renderContent())
	if strings.Contains(viewMenu, "Tab interrupt & send") || !strings.Contains(viewMenu, "Tab complete · Enter queue") {
		t.Errorf("queue preview with open menu = %q", viewMenu)
	}

	// 5. Tab redirect with non-empty composer prioritizes the newly typed message ahead of older queued items.
	var started []string
	m5 := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 80, Height: 16})
	m5.startRunFn = func(prompt string) (chan tea.Msg, tea.Cmd) {
		started = append(started, prompt)
		return make(chan tea.Msg, 1), nil
	}
	m5.interruptFn = func() {}
	m5 = typeInto(t, m5, "base").(Model)
	m5 = apply(t, m5, tea.KeyPressMsg{Code: tea.KeyEnter})
	m5 = typeInto(t, m5, "older queued").(Model)
	m5 = apply(t, m5, tea.KeyPressMsg{Code: tea.KeyEnter})
	m5 = typeInto(t, m5, "urgent new").(Model)
	m5 = apply(t, m5, keyPress("tab"))
	m5 = apply(t, m5, runEndMsg{err: fmt.Errorf("context canceled")})
	if len(started) != 2 || started[1] != "urgent new" {
		t.Fatalf("redirect should dispatch urgent new first, started=%v", started)
	}
	if len(m5.queued) != 1 || m5.queued[0].expanded != "older queued" {
		t.Fatalf("older queued should remain in queue for next turn, queued=%+v", m5.queued)
	}
}

func TestModelPickerQueueCopyCtrlCAndRebuild(t *testing.T) {
	opts := Options{
		Model:        "m1",
		ProviderName: "p",
		Models: []config.ModelConfig{
			{ID: "m1", Provider: "p"},
			{ID: "m2", Provider: "p"},
		},
	}

	// 1. Queue preview while /model picker is open shows "(runs after model selection)" and never "↑ edit".
	m := apply(t, NewModel(opts), tea.WindowSizeMsg{Width: 100, Height: 20})
	m.nowFn = func() time.Time { return time.Unix(1000, 0) }
	m.transcript.addUser("copyable line")
	m.running = true
	m = typeInto(t, m, "/model").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = typeInto(t, m, "queued after picker").(Model)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = apply(t, m, runEndMsg{})
	if !m.picker.active || len(m.queued) != 1 {
		t.Fatalf("expected picker open with 1 queued item: picker=%v queued=%d", m.picker.active, len(m.queued))
	}
	view := stripANSI(m.renderContent())
	if strings.Contains(view, "↑ edit") || !strings.Contains(view, "(runs after model selection)") {
		t.Fatalf("queue preview while picker open should show (runs after model selection) without ↑ edit:\n%s", view)
	}
	if !strings.Contains(view, modelPickerHint) {
		t.Fatalf("status bar missing modelPickerHint:\n%s", view)
	}

	// 2. Cmd+C / Ctrl+Shift+C copies selection while picker is open without closing picker,
	//    and shows "Copied" temporarily then restores modelPickerHint on expiry.
	var nativeCopied string
	m.copyNativeFn = func(s string) error {
		nativeCopied = s
		return nil
	}
	rows := strings.Split(m.renderContent(), "\n")
	y, x := -1, -1
	for i, r := range rows {
		plain := stripANSI(r)
		if idx := strings.Index(plain, "copyable line"); idx >= 0 {
			y = i
			x = ui.Width(plain[:idx])
			break
		}
	}
	if y < 0 {
		t.Fatal("rendered screen missing target text")
	}
	m.sel = selection{active: true, anchor: point{x, y}, cursor: point{x + 13, y}}
	next, cmd := m.Update(keyPress("ctrl+shift+c"))
	m = next.(Model)
	osc, ok := extractSetClipboard(cmd)
	if !ok || osc != "copyable line" || nativeCopied != "copyable line" {
		t.Fatalf("ctrl+shift+c while picker open = (%q, %v, native=%q)", osc, ok, nativeCopied)
	}
	if !m.picker.active {
		t.Fatal("copy shortcut should not close /model picker")
	}
	if !m.copyHintActive || !strings.Contains(stripANSI(m.renderContent()), copyHintText) {
		t.Fatalf("expected Copied hint while active:\n%s", stripANSI(m.renderContent()))
	}
	m = apply(t, m, copyHintExpireMsg{seq: m.copyHintSeq})
	if m.copyHintActive || !strings.Contains(stripANSI(m.renderContent()), modelPickerHint) {
		t.Fatalf("expected modelPickerHint restored after copy expiry:\n%s", stripANSI(m.renderContent()))
	}

	// 3. Ctrl+D must not quit while picker or queue is active.
	m = apply(t, m, keyPress("ctrl+d"))
	if m.quitting || !m.picker.active {
		t.Fatalf("ctrl+d while picker active should be a no-op: quitting=%v picker=%v", m.quitting, m.picker.active)
	}

	// 4. Ctrl+C on picker with queued items restores them to composer and does NOT arm quit.
	m = apply(t, m, keyPress("ctrl+c"))
	if m.picker.active || len(m.queued) != 0 || m.input.Value() != "queued after picker" {
		t.Fatalf("Ctrl+C on picker should close and restore queue: picker=%v queued=%d input=%q",
			m.picker.active, len(m.queued), m.input.Value())
	}
	if m.isQuitArmed() || m.quitting {
		t.Fatalf("Ctrl+C dismissing picker with restored queue must not arm quit: armed=%v quitting=%v",
			m.isQuitArmed(), m.quitting)
	}
	// Next Ctrl+C clears the restored draft instead of quitting.
	m = apply(t, m, keyPress("ctrl+c"))
	if m.quitting || m.input.Value() != "" {
		t.Fatalf("second Ctrl+C should clear restored draft without quitting: quitting=%v input=%q",
			m.quitting, m.input.Value())
	}

	// 5. Ctrl+C on picker with existing composer draft closes picker without clearing draft or arming quit.
	mDraft := apply(t, NewModel(opts), tea.WindowSizeMsg{Width: 100, Height: 20})
	mDraft.nowFn = func() time.Time { return time.Unix(1000, 0) }
	nextDraft, _ := mDraft.runSlash("/model")
	mDraft = nextDraft.(Model)
	mDraft.input.SetValue("keep my draft")
	mDraft = apply(t, mDraft, keyPress("ctrl+c"))
	if mDraft.picker.active || mDraft.input.Value() != "keep my draft" || mDraft.isQuitArmed() {
		t.Fatalf("Ctrl+C on picker should only close picker and preserve draft: picker=%v input=%q armed=%v",
			mDraft.picker.active, mDraft.input.Value(), mDraft.isQuitArmed())
	}

	// 6. Ctrl+C during /rebuild prints "rebuild in progress" rather than "interrupting the current run".
	mRebuild := apply(t, NewModel(Options{}), tea.WindowSizeMsg{Width: 100, Height: 16})
	mRebuild.nowFn = func() time.Time { return time.Unix(1000, 0) }
	mRebuild.running = true
	mRebuild.rebuilding = true
	mRebuild = apply(t, mRebuild, keyPress("ctrl+c"))
	joined := strings.Join(blockTexts(mRebuild.transcript), "\n")
	if strings.Contains(joined, "interrupting the current run") || !strings.Contains(joined, "rebuild in progress") {
		t.Fatalf("Ctrl+C during /rebuild should note rebuild in progress:\n%s", joined)
	}
	if !mRebuild.isQuitArmed() {
		t.Fatal("Ctrl+C during /rebuild should arm quit")
	}
}
