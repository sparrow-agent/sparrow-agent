package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/config"
	"github.com/sparrow-agent/sparrow-agent/internal/cli/ui"
	"github.com/sparrow-agent/sparrow-agent/internal/dream"
)

func newInlineTestModel(t *testing.T, width, height int) Model {
	t.Helper()
	m := NewModel(Options{
		InlineScroll: true,
		Dream:        dream.NewConfig(nil, 7, 20),
	})
	m.width = width
	m.height = height
	m.cwd = t.TempDir()
	m.transcript.setSize(width, height/2)
	m.relayout()
	return m
}

func TestTranscriptInlineCommittedVsLiveBoundary(t *testing.T) {
	tr := newTranscript(ResolveTheme("dark", false))
	tr.inlineMode = true
	tr.setSize(40, 20)
	tr.addSystem("first notice")
	tr.addUser("hello")
	tr.appendDelta("streaming partial")

	if !tr.hasCommitted() {
		t.Fatal("expected committed prefix before streaming assistant")
	}
	drained := tr.drainCommitted()
	if !strings.Contains(drained, "first notice") || strings.Contains(drained, "streaming partial") {
		t.Fatalf("drained wrong prefix: %q", drained)
	}
	if tr.hasCommitted() {
		t.Fatal("streaming assistant must remain mutable in live region")
	}
	live := tr.liveView(10)
	if !strings.Contains(live, "streaming partial") {
		t.Fatalf("live view missing streaming tail: %q", live)
	}
	// Flushed blocks never reappear in liveView.
	if strings.Contains(live, "first notice") {
		t.Fatalf("already-flushed block duplicated into liveView: %q", live)
	}

	tr.finalizeTurn(agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent("streaming partial final")},
		StopReason: agentcore.StopReasonEndTurn,
	})
	drained2 := tr.drainCommitted()
	if !strings.Contains(drained2, "streaming partial final") || tr.hasLiveContent() {
		t.Fatalf("finalized assistant not drained cleanly: drained=%q live=%q", drained2, tr.liveView(10))
	}
	if tr.flushed != len(tr.blocks) {
		t.Fatalf("flushed=%d len=%d mismatch", tr.flushed, len(tr.blocks))
	}
}

func TestInlineUpdateFlushDeferShrinkAndModal(t *testing.T) {
	m := newInlineTestModel(t, 60, 20)
	// Full-screen model wrapper must not touch inline fields.
	fs := NewModel(Options{})
	fs.width = 60
	fs.height = 20
	fs.transcript.addSystem("plain")
	tm, _ := fs.Update(struct{}{})
	fs = tm.(Model)
	if len(fs.pendingPrint) != 0 || fs.lastFrameHeight != 0 || fs.transcript.flushed != 0 {
		t.Fatal("full-screen mode touched inline flush state")
	}

	m.transcript.addSystem("first system line")
	// Initial frame had lastFrameHeight=0 so flush runs without defer.
	tm, cmd := m.Update(struct{}{})
	m = tm.(Model)
	if m.transcript.flushed != 1 || len(m.pendingPrint) != 0 || cmd == nil {
		t.Fatalf("expected immediate flush of committed block, flushed=%d pending=%d cmdNil=%v", m.transcript.flushed, len(m.pendingPrint), cmd == nil)
	}
	firstFrameH := m.lastFrameHeight

	// Simulate a tall live frame then a shrinking frame with new committed block:
	// feed a WindowSizeMsg that grows input/spinner area or directly seed prior frame.
	m.transcript.appendDelta(strings.Repeat("live streaming content line\n", 10))
	tm, _ = m.Update(struct{}{})
	m = tm.(Model)
	tallFrameH := m.lastFrameHeight
	if tallFrameH <= firstFrameH {
		t.Fatalf("expected frame to grow with live content: %d -> %d", firstFrameH, tallFrameH)
	}
	// Finish the assistant turn so blocks commit while frame height shrinks (live block removed).
	m.transcript.finalizeTurn(agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent("done")},
		StopReason: agentcore.StopReasonEndTurn,
	})
	// Shrink via clearing a multi-line composer draft or finishing streaming (liveView shrinks):
	tm, cmd = m.Update(struct{}{})
	m = tm.(Model)
	// Whether defer timer scheduled or flushed, state must stay consistent (never lose committed block).
	if m.transcript.flushed != len(m.transcript.blocks) && len(m.pendingPrint) == 0 && !m.printDeferred {
		t.Fatalf("committed block lost: flushed=%d len=%d", m.transcript.flushed, len(m.transcript.blocks))
	}
	if m.printDeferred {
		tm, _ = m.Update(flushScrollbackMsg{})
		m = tm.(Model)
		if m.printDeferred {
			t.Fatal("flushScrollbackMsg should clear printDeferred")
		}
	}
	_ = cmd

	// View defaults in inline vs full-screen + modal switch to AltScreen.
	m.themePicker.active = true
	if !m.View().AltScreen {
		t.Fatal("inline modal should temporarily switch to AltScreen")
	}
	m.themePicker.active = false
	v := m.View()
	if v.AltScreen || v.MouseMode != tea.MouseModeNone {
		t.Fatalf("inline main View should have AltScreen=false and MouseModeNone, got Alt=%v Mouse=%v", v.AltScreen, v.MouseMode)
	}

	// Quitting flushes buffered prints without requesting ClearScreen.
	m.pendingClearScreen = true
	m.pendingPrint = []string{"tail before quit"}
	m.quitting = true
	tm, qcmd := m.Update(struct{}{})
	m = tm.(Model)
	if len(m.pendingPrint) != 0 || m.pendingClearScreen || qcmd == nil {
		t.Fatalf("quit should flush prints without screen clear: pending=%v clear=%v cmdNil=%v", m.pendingPrint, m.pendingClearScreen, qcmd == nil)
	}
}

func TestInlineCtrlOResetClearsStalePendingAndInlineHeightCap(t *testing.T) {
	m := newInlineTestModel(t, 30, 8)
	m.transcript.addSystem("one")
	m.transcript.addToolCard(&toolCard{
		name:     "bash",
		input:    map[string]any{"command": "echo hi"},
		response: parseToolResult("hi"),
		state:    cardSuccess,
	})
	tm, _ := m.Update(struct{}{})
	m = tm.(Model)
	if m.transcript.flushed == 0 {
		t.Fatal("expected first system block flushed")
	}
	// Seed stale buffered print that must be dropped on redraw toggle.
	m.pendingPrint = []string{"STALE_BUFFERED_TEXT"}
	key := tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl}
	tm, _ = m.Update(key)
	m = tm.(Model)
	for _, p := range m.pendingPrint {
		if strings.Contains(p, "STALE_BUFFERED_TEXT") {
			t.Fatalf("stale pre-toggle print survived Ctrl+O redraw: %v", m.pendingPrint)
		}
	}

	// Huge streaming tail on tiny terminal must cap inline frame within terminal height.
	m2 := newInlineTestModel(t, 30, 8)
	m2.transcript.appendDelta(strings.Repeat("streaming line with some length\n", 40))
	m2.relayout()
	frame := m2.renderContent()
	lines := strings.Count(frame, "\n") + 1
	if lines > 8 {
		t.Fatalf("inline frame overflowed tiny terminal: got %d lines > 8", lines)
	}
	for _, ln := range strings.Split(frame, "\n") {
		if w := ui.Width(ln); w > 30 {
			t.Fatalf("inline frame line exceeds width 30: w=%d %q", w, ln)
		}
	}

	// Session reset resets flushed index and requests clear.
	m2.transcript.flushed = 3
	m2.resetTranscriptForSession()
	if m2.transcript.flushed != 0 || !m2.pendingClearScreen {
		t.Fatal("resetTranscriptForSession should reset inline flush cursor and request clear")
	}
}

func TestInlineConfigRestartEffectiveAndSplitChunks(t *testing.T) {
	m := NewModel(Options{Dream: dream.NewConfig(nil, 7, 20)})
	m.configPath = t.TempDir() + "/config.toml"
	tm, _ := m.runConfigCommand("/config inline_scroll on")
	m = tm.(Model)
	if m.inlineMode || m.transcript.inlineMode {
		t.Fatal("inline_scroll is restart-effective and must not hot-switch running model")
	}
	// Loaded config reflects saved value.
	cfgLoaded := false
	for _, s := range boolConfigSettings {
		if s.Key == "inline_scroll" {
			cfgFile, err := config.LoadFileConfig(m.configPath)
			if err != nil {
				t.Fatal(err)
			}
			cfgLoaded = s.Get(cfgFile)
		}
	}
	if !cfgLoaded {
		t.Fatal("inline_scroll = true not persisted/loaded")
	}

	chunks := splitInlineScrollbackChunks("l1\nl2\nl3\nl4\n", 2)
	if len(chunks) != 2 || chunks[0] != "l1\nl2" || chunks[1] != "l3\nl4" {
		t.Fatalf("unexpected chunk split: %q", chunks)
	}
	for _, c := range chunks {
		if strings.HasSuffix(c, "\n") || strings.Count(c, "\n")+1 > 2 {
			t.Fatalf("chunk trailing newline or exceeds maxLines: %q", c)
		}
	}
	if got := strings.Join(chunks, "\n"); got != "l1\nl2\nl3\nl4" {
		t.Fatalf("chunk reassembly lost content: %q", got)
	}
}

// TestModelCtrlOExpandsTallActivityGroupWithoutClipping is the model-level
// guard for Ctrl+O on a live activity group of many finished tool calls in
// inline scrollback mode: the expanded group is far taller than the inline
// frame, so its finished prefix has to be printed into scrollback instead of
// being cut off at the top. Full-screen mode must stay completely unaffected.
func TestModelCtrlOExpandsTallActivityGroupWithoutClipping(t *testing.T) {
	m := newInlineTestModel(t, 100, 45)
	m.running = true
	m.transcript.startActivity()
	// Collapsed cards are a header row each, so it takes a few more of them for
	// the group to overflow the inline frame and force a spill.
	for i := 0; i < 20; i++ {
		rows := make([]respNode, 0, 12)
		for j := 0; j < 12; j++ {
			rows = append(rows, respNode{text: fmt.Sprintf("cmd-%02d row%02d", i, j)})
		}
		m.transcript.addToolCard(&toolCard{
			id:       fmt.Sprintf("c%d", i),
			name:     "bash",
			input:    map[string]any{"command": fmt.Sprintf("cmd-%02d", i)},
			response: rows,
			state:    cardSuccess,
		})
	}
	m.transcript.finalizeActivity(2*time.Second, "inspect the build output")

	next, _ := m.Update(nil)
	m = next.(Model)
	if !m.transcript.spilledAny {
		t.Fatal("collapsed group overflows the frame and should have been spilled")
	}
	if rows := countRows(m.transcript.liveContent()); rows > m.liveRowBudget() {
		t.Fatalf("live region clipped after the collapsed spill: %d rows > %d budget", rows, m.liveRowBudget())
	}

	next, _ = m.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	m = next.(Model)
	if !m.transcript.spilledAny {
		t.Fatal("expanded group must spill its finished prefix into scrollback")
	}
	if rows := countRows(m.transcript.liveContent()); rows > m.liveRowBudget() {
		t.Fatalf("expanded live region clipped: %d rows > %d budget", rows, m.liveRowBudget())
	}
	if got := countRows(stripANSI(m.renderContent())); got > m.height {
		t.Fatalf("expanded frame is %d rows, taller than the %d-row terminal", got, m.height)
	}
	all := stripANSI(m.transcript.renderAll())
	for i := 0; i < 20; i++ {
		if !strings.Contains(all, fmt.Sprintf("cmd-%02d row08", i)) {
			t.Errorf("expanded card cmd-%02d output missing from the transcript", i)
		}
	}

	// Default full-screen mode must never spill activity groups.
	fs := NewModel(Options{Dream: dream.NewConfig(nil, 7, 20)})
	fs = apply(t, fs, tea.WindowSizeMsg{Width: 100, Height: 45})
	fs.running = true
	fs.transcript.startActivity()
	for i := 0; i < 13; i++ {
		rows := make([]respNode, 0, 12)
		for j := 0; j < 12; j++ {
			rows = append(rows, respNode{text: fmt.Sprintf("cmd-%02d row%02d", i, j)})
		}
		fs.transcript.addToolCard(&toolCard{
			id:       fmt.Sprintf("c%d", i),
			name:     "bash",
			input:    map[string]any{"command": fmt.Sprintf("cmd-%02d", i)},
			response: rows,
			state:    cardSuccess,
		})
	}
	fs.transcript.finalizeActivity(2*time.Second, "inspect the build output")
	next, _ = fs.Update(nil)
	fs = next.(Model)
	if fs.transcript.spilledAny {
		t.Fatal("full-screen mode must not spill activity groups into scrollback")
	}
}

func TestInlineAltOExpandsHistoricalToolCardsAndShowsHint(t *testing.T) {
	m := newInlineTestModel(t, 80, 24)

	m.transcript.addUser("first prompt")
	firstCard := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "echo first"},
		response: parseToolResult("first-secret-output"),
		state:    cardSuccess,
	}
	m.transcript.addToolCard(firstCard)

	m.transcript.addUser("second prompt")
	secondCard := &toolCard{
		name:     "bash",
		input:    map[string]any{"command": "echo second"},
		response: parseToolResult("second-secret-output"),
		state:    cardSuccess,
	}
	m.transcript.addToolCard(secondCard)

	rendered := stripANSI(m.transcript.renderAll())
	if strings.Contains(rendered, "ctrl+o") || strings.Contains(rendered, "alt+o") {
		t.Fatalf("collapsed cards should not carry a per-card hint row, got:\n%s", rendered)
	}

	// Flush committed blocks to scrollback.
	next, _ := m.Update(struct{}{})
	m = next.(Model)
	if m.transcript.flushed == 0 {
		t.Fatal("expected historical blocks flushed in inline mode")
	}

	// Alt+O expands both historical and current prompt cards and resets flush for redraw.
	altO := tea.KeyPressMsg{Code: 'o', Mod: tea.ModAlt}
	next, _ = m.Update(altO)
	m = next.(Model)
	if !firstCard.expanded || !secondCard.expanded {
		t.Fatalf("Alt+O should expand all cards, got first=%v second=%v", firstCard.expanded, secondCard.expanded)
	}
	if !strings.Contains(stripANSI(m.transcript.renderAll()), "first-secret-output") {
		t.Fatal("expanded historical card output missing after Alt+O")
	}

	// Second Alt+O collapses all cards again.
	next, _ = m.Update(altO)
	m = next.(Model)
	if firstCard.expanded || secondCard.expanded {
		t.Fatalf("second Alt+O should collapse all cards, got first=%v second=%v", firstCard.expanded, secondCard.expanded)
	}
}

func TestInlineBackgroundColorMsgRepaintsPinnedBanner(t *testing.T) {
	defer SetMarkdownDark(true)
	m := NewModel(Options{InlineScroll: true, Theme: "auto"})
	m.transcript.addBanner("STARTUP BANNER")
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	if !m.awaitingBackground || !m.transcript.bannerPinned {
		t.Fatal("inline auto theme should keep the banner pinned until the OSC 11 reply")
	}
	if m.transcript.flushed != 0 {
		t.Fatalf("pinned banner must not be flushed before the probe resolves, flushed = %d", m.transcript.flushed)
	}
	if !strings.Contains(stripANSI(m.View().Content), "STARTUP BANNER") {
		t.Fatal("pinned banner should render in the live inline view")
	}

	// Flip dark -> light via BackgroundColorMsg (white background).
	next, _ := m.Update(tea.BackgroundColorMsg{Color: lipgloss.Color("#ffffff")})
	m = next.(Model)
	if m.theme.Dark {
		t.Fatal("expected auto theme to switch to light palette")
	}
	if m.awaitingBackground || m.transcript.bannerPinned {
		t.Fatal("background reply must release the banner pin")
	}
	if m.pendingClearScreen {
		t.Fatal("banner repaint must not request a clear screen; inline ClearScreen cannot erase scrollback")
	}
	if m.transcript.flushed != 1 || len(m.pendingPrint) != 1 {
		t.Fatalf("expected the banner drained once after release, flushed=%d pending=%d",
			m.transcript.flushed, len(m.pendingPrint))
	}
	if strings.Contains(stripANSI(m.View().Content), "STARTUP BANNER") {
		t.Fatal("released banner should leave the live inline view")
	}
	if m.printDeferred {
		next, flushCmd := m.Update(flushScrollbackMsg{})
		m = next.(Model)
		if flushCmd == nil {
			t.Fatal("expected deferred banner flush on flushScrollbackMsg")
		}
		if len(m.pendingPrint) != 0 {
			t.Fatalf("expected pendingPrint drained by the flush, got %d chunks", len(m.pendingPrint))
		}
	}
}

func TestInlineBackgroundProbeTimeoutReleasesBanner(t *testing.T) {
	m := NewModel(Options{InlineScroll: true, Theme: "auto"})
	m.transcript.addBanner("STARTUP BANNER")
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	if m.transcript.flushed != 0 {
		t.Fatalf("pinned banner flushed early: flushed = %d", m.transcript.flushed)
	}
	next, _ := m.Update(backgroundProbeTimeoutMsg{})
	m = next.(Model)
	if m.awaitingBackground || m.transcript.bannerPinned {
		t.Fatal("probe timeout must release the banner pin")
	}
	if m.transcript.flushed != 1 || len(m.pendingPrint) != 1 {
		t.Fatalf("expected the banner drained once after timeout, flushed=%d pending=%d",
			m.transcript.flushed, len(m.pendingPrint))
	}
	if m.pendingClearScreen {
		t.Fatal("timeout release must not request a clear screen")
	}
}

func TestInlineLateBackgroundReplyDoesNotReprintBanner(t *testing.T) {
	defer SetMarkdownDark(true)
	m := NewModel(Options{InlineScroll: true, Theme: "auto"})
	m.transcript.addBanner("STARTUP BANNER")
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})

	// Probe timed out; banner flushes once into scrollback.
	next, _ := m.Update(backgroundProbeTimeoutMsg{})
	m = next.(Model)
	if m.transcript.flushed != 1 {
		t.Fatalf("timeout should flush the banner once, flushed = %d", m.transcript.flushed)
	}
	if m.printDeferred {
		next, flushCmd := m.Update(flushScrollbackMsg{})
		m = next.(Model)
		if flushCmd == nil {
			t.Fatal("expected deferred banner flush on flushScrollbackMsg")
		}
	}
	if len(m.pendingPrint) != 0 {
		t.Fatalf("banner should already be printed, pending = %d", len(m.pendingPrint))
	}

	// Slow reply arrives later with a light background.
	next, _ = m.Update(tea.BackgroundColorMsg{Color: lipgloss.Color("#ffffff")})
	m = next.(Model)
	if m.theme.Dark {
		t.Fatal("expected auto theme to flip to light")
	}
	if m.transcript.flushed != 1 || len(m.pendingPrint) != 0 {
		t.Fatalf("late reply must not queue a second banner: flushed=%d pending=%d",
			m.transcript.flushed, len(m.pendingPrint))
	}
	if m.pendingClearScreen {
		t.Fatal("late reply must not request a clear screen")
	}
	if strings.Contains(stripANSI(m.View().Content), "STARTUP BANNER") {
		t.Fatal("late reply must not put the banner back into the live view")
	}
}

func TestInlineFixedThemeDoesNotPinBanner(t *testing.T) {
	m := NewModel(Options{InlineScroll: true, Theme: "dark"})
	if m.awaitingBackground || m.transcript.bannerPinned {
		t.Fatal("fixed theme must not pin the banner")
	}
	m.transcript.addBanner("STARTUP BANNER")
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	if m.transcript.flushed != 1 {
		t.Fatalf("fixed theme banner should flush immediately, flushed = %d", m.transcript.flushed)
	}
}

func TestInlineSessionResetPreservesBannerPin(t *testing.T) {
	m := NewModel(Options{InlineScroll: true, Theme: "auto"})
	if !m.awaitingBackground || !m.transcript.bannerPinned {
		t.Fatal("expected banner pin active before session reset")
	}
	m.resetTranscriptForSession()
	if !m.awaitingBackground || !m.transcript.bannerPinned {
		t.Fatal("session reset must preserve banner pin while awaiting background probe")
	}
}

func TestInlineBackgroundReplyDuringDeferWindowRebuildsBanner(t *testing.T) {
	defer SetMarkdownDark(true)
	m := NewModel(Options{InlineScroll: true, Theme: "auto"})
	darkBanner := renderBanner(m.theme, m.bannerOptions(), m.cwd)
	m.transcript.addBanner(darkBanner)
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})

	// Timeout drains the dark banner into pendingPrint, still deferred (not printed yet).
	next, _ := m.Update(backgroundProbeTimeoutMsg{})
	m = next.(Model)
	if !m.printDeferred || m.scrollbackPrinted || len(m.pendingPrint) != 1 {
		t.Fatalf("expected deferred unprinted banner after timeout, deferred=%v printed=%v pending=%d",
			m.printDeferred, m.scrollbackPrinted, len(m.pendingPrint))
	}
	staleChunk := m.pendingPrint[0]

	// OSC 11 light reply lands before flushScrollbackMsg fires.
	next, flushCmd := m.Update(tea.BackgroundColorMsg{Color: lipgloss.Color("#ffffff")})
	m = next.(Model)
	if m.theme.Dark {
		t.Fatal("expected auto theme to switch to light")
	}
	if m.pendingClearScreen {
		t.Fatal("rebuilding deferred banner must not request ClearScreen")
	}
	if m.transcript.flushed != 1 {
		t.Fatalf("expected banner re-drained once, flushed=%d", m.transcript.flushed)
	}
	lightBanner := renderBanner(m.theme, m.bannerOptions(), m.cwd)
	if lightBanner == darkBanner {
		t.Fatal("test setup expected light and dark banners to differ")
	}
	if got := m.transcript.blocks[0].text; got != lightBanner {
		t.Fatalf("banner block still holds stale text after light flip")
	}
	if m.printDeferred {
		if len(m.pendingPrint) != 1 {
			t.Fatalf("expected 1 rebuilt banner chunk, got %d", len(m.pendingPrint))
		}
		if m.pendingPrint[0] == staleChunk {
			t.Fatal("deferred pendingPrint still contains stale dark banner")
		}
		if !strings.Contains(m.pendingPrint[0], lightBanner) {
			t.Fatal("rebuilt pendingPrint does not contain the light banner")
		}
		next, flushCmd = m.Update(flushScrollbackMsg{})
		m = next.(Model)
		if flushCmd == nil || !m.scrollbackPrinted || len(m.pendingPrint) != 0 {
			t.Fatalf("expected rebuilt banner printed on flush, printed=%v pending=%d cmdNil=%v",
				m.scrollbackPrinted, len(m.pendingPrint), flushCmd == nil)
		}
	} else if !m.scrollbackPrinted || flushCmd == nil || len(m.pendingPrint) != 0 {
		t.Fatalf("expected immediate flush of rebuilt banner, printed=%v pending=%d cmdNil=%v",
			m.scrollbackPrinted, len(m.pendingPrint), flushCmd == nil)
	}
}
